package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const actionCmdUsage = `Usage:
  mako action [list] [--reload] [--json]
  mako action run <id> [--input <val>...] [--project <dir>] [--session <id>] [--json] [key=value...]
`

type repeatableStringFlag []string

func (f *repeatableStringFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *repeatableStringFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func actionCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return actionListCmd(ctx, c, nodeID, nil, stdout)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		_, err := io.WriteString(stdout, actionCmdUsage)
		return err
	case "list", "ls":
		return actionListCmd(ctx, c, nodeID, rest, stdout)
	case "run":
		return actionRunCmd(ctx, c, nodeID, defaultProject, rest, stdout, stderr)
	default:
		if strings.HasPrefix(sub, "-") {
			return actionListCmd(ctx, c, nodeID, args, stdout)
		}
		return fmt.Errorf("unknown action command %q (expected list or run)", sub)
	}
}

type customActionItemJSON struct {
	ID          string `json:"id"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Shortcut    string `json:"shortcut,omitempty"`
}

type customActionListJSON struct {
	Present    bool                   `json:"present"`
	LoadError  string                 `json:"load_error,omitempty"`
	Actions    []customActionItemJSON `json:"actions"`
	Events     []string               `json:"events,omitempty"`
	TimerCount uint32                 `json:"timer_count,omitempty"`
}

func actionListCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("action list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	reload := fs.Bool("reload", false, "re-read actions.js from disk before listing")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako action [list] [--reload] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("action list takes no positional arguments (got %q)", pos[0])
	}

	res, err := c.ListCustomActions(ctx, &protocol.ListCustomActions{
		NodeId: nodeID,
		Reload: *reload,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		items := make([]customActionItemJSON, 0, len(res.GetActions()))
		for _, a := range res.GetActions() {
			items = append(items, customActionItemJSON{
				ID:          a.GetId(),
				Title:       a.GetTitle(),
				Description: a.GetDescription(),
				Shortcut:    a.GetShortcut(),
			})
		}
		out := customActionListJSON{
			Present:    res.GetPresent(),
			LoadError:  res.GetLoadError(),
			Actions:    items,
			Events:     res.GetEvents(),
			TimerCount: res.GetTimerCount(),
		}
		return writeIndentedJSON(stdout, out)
	}

	if res.GetLoadError() != "" {
		return fmt.Errorf("actions.js: %s", res.GetLoadError())
	}
	if !res.GetPresent() || len(res.GetActions()) == 0 {
		fmt.Fprintln(stdout, "no custom actions")
		return nil
	}

	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTITLE\tSHORTCUT\tDESCRIPTION")
	for _, a := range res.GetActions() {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			a.GetId(),
			cmp.Or(a.GetTitle(), a.GetId()),
			cmp.Or(a.GetShortcut(), "-"),
			cmp.Or(a.GetDescription(), "-"),
		)
	}
	return w.Flush()
}

type customActionRunJSON struct {
	ActionID string   `json:"action_id"`
	RunID    string   `json:"run_id"`
	Value    any      `json:"value"`
	Logs     []string `json:"logs,omitempty"`
}

func randomActionRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "cli-run-" + hex.EncodeToString(b[:])
}

func resolvePickInput(p *protocol.ActionPrompt, val string) string {
	if p == nil || p.GetKind() != protocol.ActionPromptKindPick {
		return val
	}
	for _, it := range p.GetItems() {
		if it.GetId() == val {
			return val
		}
	}
	for _, it := range p.GetItems() {
		if strings.EqualFold(it.GetLabel(), val) || strings.EqualFold(it.GetId(), val) {
			return cmp.Or(it.GetId(), it.GetLabel())
		}
	}
	return val
}

func actionRunCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("action run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var inputs repeatableStringFlag
	fs.Var(&inputs, "input", "pre-supplied answer for interactive prompts (repeatable)")
	project := fs.String("project", "", "project directory")
	sessionID := fs.String("session", "", "session ID context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako action run <id> [--input <val>...] [--project <dir>] [--session <id>] [--json] [key=value...]", fs)
		}
		return err
	}
	if len(pos) == 0 || strings.TrimSpace(pos[0]) == "" {
		return errors.New("action run needs an action ID")
	}
	actionID := strings.TrimSpace(pos[0])

	kvArgs := map[string]string{}
	for _, kv := range pos[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return fmt.Errorf("invalid action argument %q (expected key=value)", kv)
		}
		kvArgs[strings.TrimSpace(k)] = v
	}

	projDir := strings.TrimSpace(*project)
	if projDir == "" {
		projDir = strings.TrimSpace(defaultProject)
	}
	if projDir != "" {
		resolved, _, rerr := resolveProjectPath(projDir, "", isRemoteTargetNode(c, nodeID))
		if rerr != nil {
			return rerr
		}
		projDir = resolved
	} else if !isRemoteTargetNode(c, nodeID) {
		if cwd, cerr := os.Getwd(); cerr == nil {
			projDir = filepath.Clean(cwd)
		}
	}

	runID := randomActionRunID()
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var (
		watchCancel context.CancelFunc
		watchWG     sync.WaitGroup
		errMu       sync.Mutex
		asyncErr    error
	)
	recordAsyncErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		if asyncErr == nil {
			asyncErr = e
		}
		errMu.Unlock()
		cancelRun()
	}
	getAsyncErr := func() error {
		errMu.Lock()
		defer errMu.Unlock()
		return asyncErr
	}

	if len(inputs) > 0 {
		wctx, wcancel := context.WithCancel(runCtx)
		watchCancel = wcancel
		var mu sync.Mutex
		nextIdx := 0
		seenPrompts := map[string]bool{}
		watchWG.Go(func() {
			werr := c.WatchActionPrompts(wctx, &protocol.WatchActionPrompts{
				NodeId:    nodeID,
				LocalOnly: nodeID == "",
			}, func(ev *protocol.ActionPromptEvent) {
				if !ev.GetOpened() || ev.GetPrompt() == nil || ev.GetPrompt().GetRunId() != runID {
					return
				}
				pid := ev.GetPromptId()
				if pid == "" {
					pid = ev.GetPrompt().GetPromptId()
				}
				targetNode := cmp.Or(ev.GetNodeId(), nodeID)

				mu.Lock()
				if seenPrompts[pid] {
					mu.Unlock()
					return
				}
				seenPrompts[pid] = true
				if nextIdx >= len(inputs) {
					mu.Unlock()
					promptName := cmp.Or(ev.GetPrompt().GetPrompt(), ev.GetPrompt().GetTitle(), pid)
					_, _ = c.AnswerActionPrompt(wctx, &protocol.AnswerActionPrompt{
						NodeId:    targetNode,
						PromptId:  pid,
						Cancelled: true,
					})
					recordAsyncErr(fmt.Errorf("action %q requested prompt %q (%s), but only %d --input value(s) were supplied", actionID, promptName, ev.GetPrompt().GetKind(), len(inputs)))
					return
				}
				rawVal := inputs[nextIdx]
				nextIdx++
				mu.Unlock()

				val := resolvePickInput(ev.GetPrompt(), rawVal)
				if _, aerr := c.AnswerActionPrompt(wctx, &protocol.AnswerActionPrompt{
					NodeId:   targetNode,
					PromptId: pid,
					Value:    val,
				}); aerr != nil && wctx.Err() == nil {
					_, _ = c.AnswerActionPrompt(wctx, &protocol.AnswerActionPrompt{
						NodeId:    targetNode,
						PromptId:  pid,
						Cancelled: true,
					})
					recordAsyncErr(aerr)
				}
			})
			if werr != nil && wctx.Err() == nil && !errors.Is(werr, context.Canceled) {
				recordAsyncErr(fmt.Errorf("watch action prompts: %w", werr))
			}
		})
	}
	defer func() {
		if watchCancel != nil {
			watchCancel()
			watchWG.Wait()
		}
	}()

	res, err := c.RunCustomAction(runCtx, &protocol.RunCustomAction{
		NodeId:    nodeID,
		ActionId:  actionID,
		Args:      kvArgs,
		SessionId: strings.TrimSpace(*sessionID),
		Project:   projDir,
		RunId:     runID,
	})
	if watchCancel != nil {
		watchCancel()
		watchWG.Wait()
	}
	if aerr := getAsyncErr(); aerr != nil {
		return aerr
	}
	if err != nil {
		return err
	}

	if *asJSON {
		var val any
		if vj := res.GetValueJson(); vj != "" {
			if uerr := json.Unmarshal([]byte(vj), &val); uerr != nil {
				val = vj
			}
		}
		return writeIndentedJSON(stdout, customActionRunJSON{
			ActionID: res.GetActionId(),
			RunID:    res.GetRunId(),
			Value:    val,
			Logs:     res.GetLogs(),
		})
	}

	for _, line := range res.GetLogs() {
		fmt.Fprintln(stderr, protocol.Printable(line))
	}
	if vj := res.GetValueJson(); vj != "" {
		var strVal string
		if json.Unmarshal([]byte(vj), &strVal) == nil {
			fmt.Fprintln(stdout, strVal)
		} else {
			fmt.Fprintln(stdout, vj)
		}
	}
	return nil
}
