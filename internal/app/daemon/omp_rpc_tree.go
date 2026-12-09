package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const ompTreeTimeout = 165 * time.Second

func (b *ompRPCBridge) ompTreeAction(ctx context.Context, op string, input json.RawMessage) (any, error) {
	switch op {
	case "list":
		tree, err := b.readOMPTree(ctx)
		if err != nil {
			return nil, err
		}
		return tree.view(), nil
	case "navigate":
		var req ompview.TreeNavigate
		if err := decodeOMPTreeInput(input, &req, &req.TreeTarget); err != nil {
			return nil, err
		}
		if !req.Summarize && req.Instructions != "" {
			return nil, errors.New("summary instructions require a branch summary")
		}
		command := omprpc.NavigateTreeCommand{EntryID: req.EntryID, Summarize: &req.Summarize}
		if req.Instructions != "" {
			command.CustomInstructions = &req.Instructions
		}
		raw, err := b.Call(ctx, "navigate_tree", command, ompTreeTimeout)
		if err != nil {
			return nil, err
		}
		var result omprpc.NavigateTreeResult
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		if !result.Cancelled {
			b.ompTreeRefreshChat()
		}
		return ompview.TreeNavigation{Cancelled: result.Cancelled, Aborted: ompRPCValue(result.Aborted), EditorText: result.EditorText}, nil
	case "cancel_summary":
		return struct{}{}, b.commands.AbortBranchSummary(ctx)
	case "label":
		var req ompview.TreeLabel
		if err := decodeOMPTreeInput(input, &req, &req.TreeTarget); err != nil {
			return nil, err
		}
		command := omprpc.SetLabelCommand{EntryID: req.EntryID}
		if label := strings.TrimSpace(req.Label); label != "" {
			command.Label = &label
		}
		return struct{}{}, b.commands.SetLabel(ctx, command)
	case "fork":
		var req ompview.TreeTarget
		if err := decodeOMPTreeInput(input, &req, &req); err != nil {
			return nil, err
		}
		return b.ompTreeFork(ctx, req.EntryID)
	default:
		return nil, fmt.Errorf("unknown OMP tree action %q", op)
	}
}

func (b *ompRPCBridge) ompTreeRefreshChat() {
	d := b.d
	d.conversations.mu.Lock()
	conv := d.conversations.sessions[b.session]
	d.conversations.mu.Unlock()
	if conv == nil {
		return
	}
	conv.treeRefreshMu.Lock()
	defer conv.treeRefreshMu.Unlock()
	stat, err := os.Stat(b.sessionFile)
	if err != nil {
		return
	}
	tree, err := b.readOMPTree(b.ctx)
	if err != nil {
		d.log.Warn("could not refresh OMP tree leaf", "session", b.session.ID(), "err", err)
		return
	}
	conv.chat.SetOMPTreeLeaf(tree.Leaf, stat)
	conv.sent.forget()
	d.live.mu.Lock()
	if live := d.live.chats[liveKey(b.session.ID(), "")]; live != nil {
		live.tell(live.live(true))
	}
	d.live.mu.Unlock()
}

func decodeOMPTreeInput(input json.RawMessage, dst any, target *ompview.TreeTarget) error {
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tree action: %w", err)
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF || target.EntryID == "" || strings.TrimSpace(target.EntryID) != target.EntryID {
		return errors.New("tree action requires an exact entry ID")
	}
	return nil
}

type ompTreeEntry struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Summary string `json:"summary"`
	Message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Tool    string          `json:"toolName"`
		Command string          `json:"command"`
	} `json:"message"`
}

type ompTreeNode struct {
	Entry    ompTreeEntry  `json:"entry"`
	Label    string        `json:"label"`
	Children []ompTreeNode `json:"children"`
}

type ompTreeSnapshot struct {
	Roots []ompTreeNode `json:"tree"`
	Leaf  string        `json:"leafId"`
}

func (b *ompRPCBridge) readOMPTree(ctx context.Context) (ompTreeSnapshot, error) {
	var tree ompTreeSnapshot
	raw, err := b.Call(ctx, "get_tree", nil, 0)
	if err == nil {
		err = json.Unmarshal(raw, &tree)
	}
	return tree, err
}

func (tree ompTreeSnapshot) view() ompview.Tree {
	out := ompview.Tree{LeafID: tree.Leaf}
	var walk func([]ompTreeNode, int) bool
	walk = func(nodes []ompTreeNode, depth int) bool {
		active := false
		for _, node := range nodes {
			e := node.Entry
			i := len(out.Entries)
			kind, preview := e.Type, ompTreeOneLine(e.Summary)
			if e.Type == "message" {
				kind, preview = e.Message.Role, ompTreePreview(e)
			}
			out.Entries = append(out.Entries, ompview.TreeEntry{
				ID: e.ID, Depth: depth, Kind: kind, Preview: preview,
				Label: node.Label, Forkable: e.Type == "message",
			})
			childDepth := depth
			if len(node.Children) > 1 {
				childDepth++
			}
			out.Entries[i].Active = walk(node.Children, childDepth) || e.ID == tree.Leaf
			active = active || out.Entries[i].Active
		}
		return active
	}
	walk(tree.Roots, 0)
	return out
}

func ompTreePreview(e ompTreeEntry) string {
	if e.Message.Tool != "" {
		return e.Message.Tool
	}
	if e.Message.Command != "" {
		return ompTreeOneLine(e.Message.Command)
	}
	var text string
	if json.Unmarshal(e.Message.Content, &text) == nil && text != "" {
		return ompTreeOneLine(text)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"name"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) == nil {
		for _, block := range blocks {
			switch block.Type {
			case "text":
				if text := ompTreeOneLine(block.Text); text != "" {
					return text
				}
			case "toolCall":
				if block.Name != "" {
					return block.Name
				}
			}
		}
	}
	return ""
}

func ompTreeOneLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	for i := range line {
		if i >= 160 {
			return strings.TrimSpace(line[:i]) + "…"
		}
	}
	return strings.TrimSpace(line)
}

func (b *ompRPCBridge) ompTreeFork(ctx context.Context, entryID string) (ompview.TreeFork, error) {
	ctx, cancel := context.WithTimeout(ctx, ompTreeTimeout)
	defer cancel()
	var out ompview.TreeFork
	source, ok := b.d.savedRecord(b.session.ID())
	if !ok || source.Def.Request == nil || !recordIsOMPRPC(source) || source.Conv.TranscriptPath != b.sessionFile || source.Conv.ConversationID != b.sessionID {
		return out, errors.New("OMP source conversation no longer belongs to this session")
	}
	file := b.sessionFile
	if err := transcript.Verify(sessionstore.SynthesizeStoppedInfo(source, b.d.config().NodeID), file); err != nil {
		return out, fmt.Errorf("verify OMP source conversation: %w", err)
	}
	tree, stamp, err := b.ompTreeForkSource(ctx)
	if err != nil {
		return out, err
	}
	if !ompTreeHasMessage(tree.Roots, entryID) {
		return out, fmt.Errorf("cannot branch from OMP entry %q: select a message", entryID)
	}

	// --fork reads the source journal, but acquires a lease only for its new ID.
	// The entry-specific RPC fork may then switch the sidecar, never the source.
	stage, err := os.MkdirTemp(filepath.Dir(file), "mako-tree-")
	if err != nil {
		return out, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(stage)
		}
	}()
	forked, cloneFile, err := b.d.ompTreeForkSidecar(ctx, source, stage, entryID)
	if err != nil {
		return out, err
	}
	after, afterStamp, err := b.ompTreeForkSource(ctx)
	if err != nil {
		return out, err
	}
	if tree.Leaf != after.Leaf || !os.SameFile(stamp, afterStamp) || stamp.Size() != afterStamp.Size() || !stamp.ModTime().Equal(afterStamp.ModTime()) {
		return out, errors.New("OMP source changed while branching; refresh the tree and try again")
	}
	forkFile := ompRPCValue(forked.SessionFile)
	if err := ompTreeVerifyArtifacts(ctx, file, forkFile); err != nil {
		return out, fmt.Errorf("verify forked OMP artifacts: %w", err)
	}
	if err := os.Remove(cloneFile); err != nil {
		return out, err
	}
	if err := os.RemoveAll(strings.TrimSuffix(cloneFile, ".jsonl")); err != nil {
		return out, err
	}
	s, err := b.d.openOMPTreeFork(ctx, source, forked.SessionID, forkFile)
	if err != nil {
		return out, err
	}
	keep = true
	out.Session = b.d.withHead(s.Info())
	return out, nil
}

func ompTreeHasMessage(nodes []ompTreeNode, id string) bool {
	for _, node := range nodes {
		if node.Entry.ID == id {
			return node.Entry.Type == "message"
		}
		if ompTreeHasMessage(node.Children, id) {
			return true
		}
	}
	return false
}

func (b *ompRPCBridge) ompTreeForkSource(ctx context.Context) (ompTreeSnapshot, os.FileInfo, error) {
	state, err := b.getState(ctx)
	if err != nil {
		return ompTreeSnapshot{}, nil, err
	}
	sessionFile := ompRPCValue(state.SessionFile)
	if state.SessionID != b.sessionID || sessionFile != b.sessionFile || b.closing.Load() {
		return ompTreeSnapshot{}, nil, errors.New("OMP source conversation changed")
	}
	status := b.session.Info().GetStatus()
	if ompRPCUnsettledReason(state.SessionState) != "" || protocol.AtWork(status) || status == protocol.AgentWaiting {
		return ompTreeSnapshot{}, nil, errors.New("wait for OMP to finish before branching")
	}
	tree, err := b.readOMPTree(ctx)
	if err != nil {
		return ompTreeSnapshot{}, nil, err
	}
	stamp, err := os.Stat(sessionFile)
	return tree, stamp, err
}

func (d *Daemon) ompTreeForkSidecar(ctx context.Context, source *sessionstore.Record, stage, entryID string) (forked omprpc.SessionState, cloneFile string, err error) {
	req := source.Def.Request
	configured := d.agents()
	launch, err := recordResolveLaunch(source, req, req.GetEnv(), configured)
	if err != nil {
		return forked, "", err
	}
	if len(launch.Command) == 0 || !isNative("omp", launch.Command[0]) {
		return forked, "", errors.New("OMP tree branching requires a native omp command")
	}
	launch.Sandbox = source.Def.Sandbox
	id := conversationUUID()
	dir := source.Place.Project
	if source.Restore.WorkDir != "" {
		dir = source.Restore.WorkDir
	}
	home, err := d.withSandboxHome("omp", &launch)
	if err != nil {
		return forked, "", err
	}
	if err := d.resolveLaunchSecretsWith(ctx, "omp", req.GetProfile(), req.GetEnv(), configured, &launch); err != nil {
		return forked, "", err
	}
	argv := ompTreeSidecarArgs(launch.Command)
	argv = append(argv, "--mode", "rpc", "--no-ui", "--no-skills", "--no-rules", "--no-context-files", "--no-lsp",
		"--session-dir", stage, "--session-id", id, "--fork", source.Conv.TranscriptPath)
	if launch.Sandbox != "" {
		box, cleanup, err := d.newSandbox(id, "omp", launch.Sandbox, sandboxRoots(dir, d.projectDirs(dir)), home, &launch.Launch)
		if err != nil {
			return forked, "", err
		}
		defer cleanup()
		argv, err = d.workspaceSandbox().Command(*box, argv)
		if err != nil {
			return forked, "", err
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	for name, value := range transcript.Env(agent.SanitizeEnv(os.Environ()), launch.Env) {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	if err := safeexec.Preflight(cmd); err != nil {
		return forked, "", err
	}
	safeexec.HideConsole(cmd)
	startup, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	client, err := omprpc.Start(startup, cmd)
	if err != nil {
		return forked, "", fmt.Errorf("start OMP fork sidecar: %w", err)
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	stopCancel := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stopCancel()
	go func() {
		for range client.Frames() {
		}
	}()
	stopStartup := context.AfterFunc(startup, func() { _ = client.Close() })
	state, err := client.Commands.GetState(startup)
	stopStartup()
	if err != nil {
		return forked, "", err
	}
	cloneFile = ompRPCValue(state.SessionFile)
	if state.SessionID != id || !ompTreeForkFile(stage, cloneFile, id) {
		return forked, "", errors.New("OMP fork sidecar did not open its isolated clone")
	}
	var result omprpc.CancellationResult
	raw, err := client.Call(ctx, "fork", omprpc.ForkCommand{EntryID: &entryID}, ompTreeTimeout)
	if err != nil {
		return forked, "", err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return forked, "", err
	}
	if result.Cancelled {
		return forked, "", errors.New("OMP cancelled the branch")
	}
	forked, err = client.Commands.GetState(ctx)
	if err != nil {
		return forked, "", err
	}
	if forked.SessionID == "" || forked.SessionID == id || !ompTreeForkFile(stage, ompRPCValue(forked.SessionFile), forked.SessionID) {
		return forked, "", errors.New("OMP did not open a new isolated branch")
	}
	return forked, cloneFile, nil
}

func ompTreeSidecarArgs(command []string) []string {
	// Keep provider and configuration discovery, but not source-session selectors
	// or any flags that dispatch work at startup.
	argv := []string{command[0]}
	for i := 1; i < len(command); i++ {
		arg := command[i]
		if arg == "--" {
			break
		}
		name, _, inline := strings.Cut(arg, "=")
		switch name {
		case "--offline", "--no-extensions", "--no-tools":
			argv = append(argv, arg)
		case "--profile", "--config", "--plugin-dir", "--extension", "-e", "--trusted-extension":
			if inline {
				argv = append(argv, arg)
			} else if i+1 < len(command) && !strings.HasPrefix(command[i+1], "-") {
				argv = append(argv, arg, command[i+1])
				i++
			}
		}
	}
	return argv
}

func ompTreeForkFile(stage, file, id string) bool {
	return filepath.IsAbs(file) && cleanPath(filepath.Dir(file)) == cleanPath(stage) && strings.HasSuffix(filepath.Base(file), "_"+id+".jsonl")
}

func ompTreeVerifyArtifacts(ctx context.Context, source, fork string) error {
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	source, fork = strings.TrimSuffix(source, ".jsonl"), strings.TrimSuffix(fork, ".jsonl")
	if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		original, err := entry.Info()
		if err != nil {
			return err
		}
		copied, err := os.Lstat(filepath.Join(fork, rel))
		if err != nil {
			return fmt.Errorf("fork is missing artifact %q: %w", rel, err)
		}
		if original.Mode().Type() != copied.Mode().Type() || original.Mode().IsRegular() && original.Size() != copied.Size() {
			return fmt.Errorf("fork artifact %q differs from the source", rel)
		}
		if copied.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(filepath.Join(fork, rel))
			if err != nil {
				return err
			}
			dest, err := filepath.Rel(fork, target)
			if err != nil || dest == ".." || strings.HasPrefix(dest, ".."+string(filepath.Separator)) {
				return fmt.Errorf("fork artifact %q links outside the new branch", rel)
			}
		}
		return nil
	})
}
