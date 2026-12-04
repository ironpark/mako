package helper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

const (
	hookLimit         = 1 << 20
	checkpointTimeout = 4 * time.Second
	turnWait          = checkpointTimeout + time.Second

	hookRetryMinBackoff = 150 * time.Millisecond
	hookRetryMaxBackoff = time.Second
	hookRetryMaxTotal   = 8 * time.Second
)

var turnHooks = []string{"UserPromptSubmit", "PreInvocation"}

func startsTurn(event string) bool { return slices.Contains(turnHooks, event) }

type hookRetryPolicy struct {
	minBackoff time.Duration
	maxBackoff time.Duration
	maxTotal   time.Duration
}

// RunHook sends an agent hook event on hooks.sock, retrying transient Dial/reset
// errors and HookReply{Retry: true} with jittered backoff (150ms..1s) up to 8s
// while preserving the original seq and payload.
func RunHook(args []string, stdin io.Reader, out io.Writer) {
	runHookWithPolicy(args, stdin, out, hookRetryPolicy{
		minBackoff: hookRetryMinBackoff,
		maxBackoff: hookRetryMaxBackoff,
		maxTotal:   hookRetryMaxTotal,
	})
}

func runHookWithPolicy(args []string, stdin io.Reader, out io.Writer, policy hookRetryPolicy) {
	seq := time.Now().UnixNano()
	session := os.Getenv("MAKO_SESSION")
	if len(args) < 1 || len(args) > 2 || session == "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(stdin, hookLimit))
		return
	}
	input, err := io.ReadAll(io.LimitReader(stdin, hookLimit))
	if err != nil || !json.Valid(input) {
		return
	}
	if len(args) == 2 {
		if input, err = NamedEvent(input, args[1]); err != nil {
			return
		}
	}
	var ev struct {
		Event string `json:"hook_event_name"`
		Seq   string `json:"mako_hook_seq"`
	}
	_ = json.Unmarshal(input, &ev)
	if produced, err := strconv.ParseInt(ev.Seq, 10, 64); err == nil && produced > 0 {
		seq = produced
	}

	if policy.minBackoff <= 0 {
		policy.minBackoff = hookRetryMinBackoff
	}
	if policy.maxBackoff < policy.minBackoff {
		policy.maxBackoff = policy.minBackoff
	}
	if policy.maxTotal <= 0 {
		policy.maxTotal = hookRetryMaxTotal
	}

	socket := args[0]
	deadline := time.Now().Add(policy.maxTotal)
	backoff := policy.minBackoff
	retrying := false
	msg := agentcli.HookMessage{
		Session: session,
		Token:   agentcli.ReadHookToken(socket, session),
		Seq:     seq,
		Input:   input,
	}

	resetRetryWindow := func() {
		if !retrying {
			deadline = time.Now().Add(policy.maxTotal)
			backoff = policy.minBackoff
			retrying = true
		}
	}

	sleepBackoff := func() bool {
		rem := time.Until(deadline)
		if rem <= 0 {
			return false
		}
		jitter := backoff
		if span := policy.maxBackoff - policy.minBackoff; span > 0 {
			// Jitter in [0.75*backoff, min(1.25*backoff, maxBackoff)] clamped to [minBackoff, maxBackoff].
			low := max(policy.minBackoff, backoff*3/4)
			high := min(policy.maxBackoff, backoff*5/4)
			if high > low {
				jitter = low + time.Duration(rand.Int64N(int64(high-low)))
			} else {
				jitter = low
			}
		}
		time.Sleep(min(jitter, rem))
		backoff = min(backoff*2, policy.maxBackoff)
		return true
	}

	for {
		if tok := agentcli.ReadHookToken(socket, session); tok != "" {
			msg.Token = tok
		}
		conn, err := sendHook(socket, msg)
		if err != nil {
			if !isTransientDialErr(err) && !isBrokenConnErr(err) {
				return
			}
			retrying = true
			if !sleepBackoff() {
				return
			}
			continue
		}

		switch {
		case startsTurn(ev.Event):
			_ = conn.SetDeadline(time.Now().Add(turnWait))
			var reply agentcli.HookReply
			decErr := json.NewDecoder(conn).Decode(&reply)
			_ = conn.Close()
			if decErr == nil && reply.Retry {
				resetRetryWindow()
				if !sleepBackoff() {
					return
				}
				continue
			}
			return

		case ev.Event == "PermissionRequest":
			_ = conn.SetDeadline(time.Time{})
			waitStart := time.Now()
			var reply agentcli.HookReply
			decErr := json.NewDecoder(conn).Decode(&reply)
			_ = conn.Close()
			if decErr != nil {
				// Daemon may have been SIGKILLed or closed while waiting for
				// user approval; start a fresh retry window to reattach.
				if errors.Is(decErr, io.EOF) || errors.Is(decErr, io.ErrUnexpectedEOF) || isBrokenConnErr(decErr) {
					if time.Since(waitStart) >= policy.minBackoff {
						retrying = false
					}
					resetRetryWindow()
					if !sleepBackoff() {
						return
					}
					continue
				}
				return
			}
			if reply.Retry {
				// Approval may have waited longer than maxTotal before daemon
				// restart began; if we genuinely waited on the daemon, reset
				// the retry budget even if an earlier dial retry occurred.
				if time.Since(waitStart) >= policy.minBackoff {
					retrying = false
				}
				resetRetryWindow()
				if !sleepBackoff() {
					return
				}
				continue
			}
			if reply.Decision == "" {
				return
			}
			if len(reply.Output) == 0 {
				reply.Output = permissionReply(reply.Decision, reply.Message)
			}
			_, _ = out.Write(reply.Output)
			return

		default:
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			var reply agentcli.HookReply
			decErr := json.NewDecoder(conn).Decode(&reply)
			_ = conn.Close()
			if decErr == nil && reply.Retry {
				resetRetryWindow()
				if !sleepBackoff() {
					return
				}
				continue
			}
			return
		}
	}
}

// NamedEvent injects hook_event_name into a JSON hook payload.
func NamedEvent(input []byte, event string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	fields["hook_event_name"], _ = json.Marshal(event)
	return json.Marshal(fields)
}

func permissionReply(decision, message string) []byte {
	d := map[string]any{"behavior": decision}
	if decision == agentcli.DecisionDeny {
		d["message"] = message
	}
	out, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PermissionRequest",
		"decision":      d,
	}})
	return append(out, '\n')
}

func sendHook(socket string, msg agentcli.HookMessage) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if err := json.NewEncoder(conn).Encode(msg); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// RunStatusLine forwards an agent's status line payload on hooks.sock and runs
// the user's own configured status line command if present.
func RunStatusLine(args []string, stdin io.Reader, out io.Writer) {
	name := "claude"
	if len(args) > 1 {
		name, args = args[1], args[:1]
	}
	input, err := io.ReadAll(io.LimitReader(stdin, hookLimit))
	if err != nil {
		return
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		session := os.Getenv("MAKO_SESSION")
		if len(args) != 1 || session == "" || !json.Valid(input) {
			return
		}
		if conn, err := sendHook(args[0], agentcli.HookMessage{
			Session: session,
			Token:   agentcli.ReadHookToken(args[0], session),
			Seq:     time.Now().UnixNano(),
			Kind:    agentcli.ArgStatusLine,
			Input:   input,
		}); err == nil {
			_ = conn.Close()
		}
	}()
	if command := userStatusLine(name, input); command != "" {
		cmd := shellCommand(command)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), out, os.Stderr
		_ = safeexec.Run(cmd)
	}
	<-sent
}

// userStatusLine returns the custom status line command configured in the
// agent's own settings without importing agent drivers or gostty.
func userStatusLine(agentName string, input []byte) string {
	switch agentName {
	case "claude":
		return claudeUserStatusLine(input)
	case "agy":
		return agyUserStatusLine()
	default:
		return ""
	}
}

func claudeUserStatusLine(input []byte) string {
	var state struct {
		Cwd       string `json:"cwd"`
		Workspace struct {
			ProjectDir string `json:"project_dir"`
		} `json:"workspace"`
	}
	_ = json.Unmarshal(input, &state)
	project := state.Workspace.ProjectDir
	if project == "" {
		project = state.Cwd
	}
	configDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if configDir == "" {
		home := os.Getenv("HOME")
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		configDir = filepath.Join(home, ".claude")
	}
	var files []string
	if project != "" {
		files = append(files,
			filepath.Join(project, ".claude", "settings.local.json"),
			filepath.Join(project, ".claude", "settings.json"),
		)
	}
	files = append(files, filepath.Join(configDir, "settings.json"))
	for _, path := range files {
		body, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var settings struct {
			StatusLine *struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"statusLine"`
		}
		if json.Unmarshal(body, &settings) != nil || settings.StatusLine == nil {
			continue
		}
		if settings.StatusLine.Type != "command" {
			return ""
		}
		return settings.StatusLine.Command
	}
	return ""
}

func agyUserStatusLine() string {
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	body, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"))
	if err != nil {
		return ""
	}
	var settings struct {
		StatusLine *struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Enabled *bool  `json:"enabled"`
		} `json:"statusLine"`
	}
	if json.Unmarshal(body, &settings) != nil || settings.StatusLine == nil {
		return ""
	}
	if settings.StatusLine.Enabled != nil && !*settings.StatusLine.Enabled {
		return ""
	}
	if settings.StatusLine.Type != "" && settings.StatusLine.Type != "command" {
		return ""
	}
	return settings.StatusLine.Command
}

// RunClip runs a wrapped clipboard tool (pbcopy, xclip, xsel, wl-copy) and
// forwards copied text to hooks.sock.
func RunClip(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		return 2
	}
	socket, self, toolArgs := args[0], args[1], args[2:]
	tool := filepath.Base(self)
	realTool := lookPathBut(tool, filepath.Dir(self))
	text, copying := ClipInput(tool, toolArgs, stdin)
	if !copying {
		if realTool == "" {
			fmt.Fprintf(stderr, "%s: command not found\n", tool)
			return 127
		}
		return runClipExec(realTool, toolArgs, stdin, stdout, stderr)
	}
	code := 0
	if realTool != "" {
		code = runClipExec(realTool, toolArgs, bytes.NewReader(text), stdout, io.Discard)
	}
	session := os.Getenv("MAKO_SESSION")
	if session != "" {
		input, _ := json.Marshal(string(text))
		if conn, err := dialClipAndSend(socket, agentcli.HookMessage{
			Session: session,
			Token:   agentcli.ReadHookToken(socket, session),
			Seq:     time.Now().UnixNano(),
			Kind:    agentcli.ArgClip,
			Input:   input,
		}); err == nil {
			_ = conn.Close()
			return 0
		}
	}
	return code
}

func dialClipAndSend(socket string, msg agentcli.HookMessage) (net.Conn, error) {
	conn, err := dialUnixWithRetry(socket, time.Second, 2*time.Second)
	if err != nil {
		return nil, err
	}
	if tok := agentcli.ReadHookToken(socket, msg.Session); tok != "" {
		msg.Token = tok
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if err := json.NewEncoder(conn).Encode(msg); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func runClipExec(path string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd := exec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := safeexec.Run(cmd)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		return 1
	}
	return 0
}

func lookPathBut(tool, skip string) string {
	skip = filepath.Clean(skip)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || filepath.Clean(dir) == skip {
			continue
		}
		path := filepath.Join(dir, tool)
		if fi, err := os.Stat(path); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return path
		}
	}
	return ""
}

// ClipInput parses a clipboard tool's arguments and stdin to determine the text
// being copied to the clipboard, if any.
func ClipInput(tool string, args []string, stdin io.Reader) (text []byte, copying bool) {
	read := func(files []string) ([]byte, bool) {
		if len(files) == 0 {
			b, err := io.ReadAll(io.LimitReader(stdin, hookLimit))
			return b, err == nil
		}
		var out []byte
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, false
			}
			out = append(out, b...)
		}
		return out, true
	}
	switch tool {
	case "pbcopy":
		return read(nil)
	case "wl-copy":
		var words []string
		for i := 0; i < len(args); i++ {
			switch a := args[i]; {
			case a == "--":
				words = append(words, args[i+1:]...)
				i = len(args)
			case a == "-c" || a == "--clear" || a == "-p" || a == "--primary":
				return nil, false
			case a == "-t" || a == "--type" || a == "-s" || a == "--seat":
				i++
			case strings.HasPrefix(a, "-"):
			default:
				words = append(words, a)
			}
		}
		if len(words) > 0 {
			return []byte(strings.Join(words, " ")), true
		}
		return read(nil)
	case "xclip":
		clipboard, out := false, false
		var files []string
		for i := 0; i < len(args); i++ {
			a := strings.TrimLeft(args[i], "-")
			switch {
			case args[i] == a:
				files = append(files, args[i])
			case a == "selection" || a == "sel" || a == "se":
				if i+1 < len(args) {
					i++
					clipboard = strings.HasPrefix(args[i], "c")
				}
			case a == "o" || a == "out" || a == "output":
				out = true
			case a == "t" || a == "target" || a == "d" || a == "display" || a == "l" || a == "loops":
				i++
			}
		}
		if !clipboard || out {
			return nil, false
		}
		return read(files)
	case "xsel":
		clipboard, in, other := false, false, false
		for _, a := range args {
			switch {
			case a == "--clipboard":
				clipboard = true
			case a == "--input":
				in = true
			case a == "--output" || a == "--clear" || a == "--delete" || a == "--append":
				other = true
			case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--"):
				clipboard = clipboard || strings.ContainsRune(a, 'b')
				in = in || strings.ContainsRune(a, 'i')
				other = other || strings.ContainsAny(a, "ocda")
			}
		}
		if !clipboard || other || !in && !piped(stdin) {
			return nil, false
		}
		return read(nil)
	}
	return nil, false
}

func piped(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return true
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice == 0
}
