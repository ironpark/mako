package helper

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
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

	// reportWait is how long a hook that only reports waits for the daemon
	// to take the report, and injectWait one that prints what the daemon
	// answers with. The agent stands still meanwhile, at each call of its
	// model, so such a call looks for a daemon that is not there only for
	// injectRetry.
	reportWait  = time.Second
	injectWait  = 1500 * time.Millisecond
	injectRetry = time.Second

	// PreToolProbeFlag is passed as `mako-core hook --probe-pretool` by the
	// daemon to verify that the helper binary supports --reply, --timeout-ms,
	// --fallback-b64, and --agent before launching a PreToolHooks session.
	PreToolProbeFlag  = "--probe-pretool"
	PreToolProbeReply = "pretool-v1"

	malformedHookArgsReply = "{\"decision\":\"deny\",\"reason\":\"Blocked by Mako: malformed hook arguments\"}\n"
	hookTokenMaxBytes      = 256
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

type hookOptions struct {
	socket   string
	event    string
	agent    string
	external bool
	reply    bool
	inject   bool
	timeout  time.Duration
	fallback []byte
	nonMako  []byte
}

func rawArgsExpectPreToolReply(args []string) bool {
	for _, a := range args {
		if a == "--reply" || strings.HasPrefix(a, "--reply=") || a == "PreToolUse" {
			return true
		}
	}
	return false
}

func isNotExistErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "no such file or directory")
}

// readHookTokenBounded performs a bounded, nonblocking regular-file read of
// session's hook token file within deadline. It returns os.ErrNotExist when
// the token file is absent, and a non-ENOENT error for FIFOs, directories,
// permission failures, or deadline expiry.
func readHookTokenBounded(socket, session string, deadline time.Time) (string, error) {
	if socket == "" || session == "" {
		return "", os.ErrNotExist
	}
	if !deadline.IsZero() && time.Until(deadline) <= 0 {
		return "", os.ErrDeadlineExceeded
	}
	path := agentcli.HookTokenFile(filepath.Dir(socket), session)
	f, err := os.OpenFile(path, os.O_RDONLY|hookOpenNonblock, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("hook token is not a regular file")
	}
	b, err := readLimitedWithDeadline(f, hookTokenMaxBytes, deadline)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func decodeBase64URL(raw string) ([]byte, error) {
	if raw == "" {
		return nil, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(raw)
}

// parseHookArgs parses:
//
//	<socket> [event] [--agent <name>] [--inject] [--reply] [--timeout-ms <ms>] [--fallback-b64 <base64url>] [--non-mako-b64 <base64url>]
func parseHookArgs(args []string) (hookOptions, bool) {
	var opts hookOptions
	i := 0
	for i < len(args) && !strings.HasPrefix(args[i], "-") {
		switch i {
		case 0:
			opts.socket = args[i]
		case 1:
			opts.event = args[i]
		default:
			return hookOptions{}, false
		}
		i++
	}
	if opts.socket == "" {
		return hookOptions{}, false
	}
	for ; i < len(args); i++ {
		arg := args[i]
		name, val, hasEq := strings.Cut(arg, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return val, true
			}
			if i+1 >= len(args) {
				return "", false
			}
			i++
			return args[i], true
		}
		switch name {
		case "--agent":
			raw, ok := nextVal()
			if !ok || strings.TrimSpace(raw) == "" {
				return hookOptions{}, false
			}
			opts.agent = strings.TrimSpace(raw)
		case "--external":
			if hasEq {
				b, err := strconv.ParseBool(val)
				if err != nil {
					return hookOptions{}, false
				}
				opts.external = b
			} else {
				opts.external = true
			}
		case "--reply":
			if hasEq {
				b, err := strconv.ParseBool(val)
				if err != nil {
					return hookOptions{}, false
				}
				opts.reply = b
			} else {
				opts.reply = true
			}
		case "--inject":
			if hasEq {
				return hookOptions{}, false
			}
			opts.inject = true
		case "--timeout-ms":
			raw, ok := nextVal()
			if !ok {
				return hookOptions{}, false
			}
			ms, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || ms <= 0 || ms > math.MaxInt64/int64(time.Millisecond) {
				return hookOptions{}, false
			}
			opts.timeout = time.Duration(ms) * time.Millisecond
		case "--fallback-b64":
			raw, ok := nextVal()
			if !ok {
				return hookOptions{}, false
			}
			b, err := decodeBase64URL(raw)
			if err != nil {
				return hookOptions{}, false
			}
			opts.fallback = b
		case "--non-mako-b64":
			raw, ok := nextVal()
			if !ok {
				return hookOptions{}, false
			}
			b, err := decodeBase64URL(raw)
			if err != nil {
				return hookOptions{}, false
			}
			opts.nonMako = b
		default:
			return hookOptions{}, false
		}
	}
	return opts, true
}

func readLimitedWithDeadline(r io.Reader, limit int64, deadline time.Time) ([]byte, error) {
	if deadline.IsZero() {
		return io.ReadAll(io.LimitReader(r, limit))
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return nil, os.ErrDeadlineExceeded
	}
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(r, limit))
		ch <- result{data: data, err: err}
	}()
	timer := time.NewTimer(rem)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.data, res.err
	case <-timer.C:
		return nil, os.ErrDeadlineExceeded
	}
}

func writeHookReplyOutput(out io.Writer, event string, reply agentcli.HookReply) {
	if len(reply.Output) > 0 {
		_, _ = out.Write(reply.Output)
		if !bytes.HasSuffix(reply.Output, []byte("\n")) {
			_, _ = out.Write([]byte("\n"))
		}
		return
	}
	if event == "PermissionRequest" && reply.Decision != "" {
		_, _ = out.Write(permissionReply(reply.Decision, reply.Message))
	}
}

func runHookWithPolicy(args []string, stdin io.Reader, out io.Writer, policy hookRetryPolicy) {
	if len(args) == 1 && args[0] == PreToolProbeFlag {
		_, _ = io.WriteString(out, PreToolProbeReply+"\n")
		return
	}
	start := time.Now()
	seq := start.UnixNano()
	opts, ok := parseHookArgs(args)
	if !ok {
		if rawArgsExpectPreToolReply(args) {
			_, _ = io.WriteString(out, malformedHookArgsReply)
		}
		return
	}
	session := cmp.Or(os.Getenv("MAKO_SESSION"), os.Getenv("AGENT_MAKO_SESSION"))
	if session == "" {
		if len(opts.nonMako) > 0 {
			_, _ = out.Write(opts.nonMako)
		}
		return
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

	emitFallback := func() {
		if opts.reply && len(opts.fallback) > 0 {
			_, _ = out.Write(opts.fallback)
		}
	}

	var readDeadline time.Time
	var deadline time.Time
	if opts.reply {
		total := opts.timeout
		if total <= 0 {
			total = policy.maxTotal
		}
		deadline = start.Add(total)
		readDeadline = deadline
	} else {
		deadline = start.Add(policy.maxTotal)
	}

	input, err := readLimitedWithDeadline(stdin, hookLimit+1, readDeadline)
	if err != nil || len(input) > hookLimit || !json.Valid(input) {
		emitFallback()
		return
	}
	if opts.event != "" {
		if input, err = NamedEvent(input, opts.event); err != nil {
			emitFallback()
			return
		}
	}
	var ev struct {
		Event string `json:"hook_event_name"`
		Seq   string `json:"mako_hook_seq"`
		// InvocationNum is which call of the model within its turn a
		// PreInvocation of agy's comes before: only the first starts one.
		InvocationNum int `json:"invocationNum"`
	}
	_ = json.Unmarshal(input, &ev)
	turnStarts := startsTurn(ev.Event) && ev.InvocationNum == 0
	if opts.inject && startsTurn(ev.Event) {
		policy.maxTotal = min(policy.maxTotal, injectRetry)
		deadline = start.Add(policy.maxTotal)
	}
	if produced, err := strconv.ParseInt(ev.Seq, 10, 64); err == nil && produced > 0 {
		seq = produced
	}

	socket := opts.socket
	backoff := policy.minBackoff
	retrying := false
	tok, tokErr := readHookTokenBounded(socket, session, readDeadline)
	if opts.external && (tokErr != nil || tok == "") {
		return
	}
	msg := agentcli.HookMessage{
		Session:  session,
		Token:    tok,
		Agent:    opts.agent,
		External: opts.external,
		Inject:   opts.inject,
		Seq:      seq,
		Input:    input,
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
		return time.Until(deadline) > 0
	}

	if opts.reply {
		// Bounded reply mode: enforce one monotonic absolute deadline across
		// dial, write, decode, and retry backoff. Any failure emits fallback,
		// except when BOTH the session's token file and the hook socket are
		// absent (os.ErrNotExist), indicating a stale MAKO_SESSION from a
		// long-closed session with no live mako-core.
		consecutiveEOF := 0
		for {
			if time.Until(deadline) <= 0 {
				emitFallback()
				return
			}
			tok, tokErr := readHookTokenBounded(socket, session, deadline)
			if tokErr == nil && tok != "" {
				msg.Token = tok
			} else if tokErr != nil {
				msg.Token = ""
			}
			conn, err := sendHookWithDeadline(socket, msg, deadline)
			if err != nil {
				if errors.Is(tokErr, os.ErrNotExist) && isNotExistErr(err) {
					if len(opts.nonMako) > 0 {
						_, _ = out.Write(opts.nonMako)
					}
					return
				}
				consecutiveEOF = 0
				if (!isTransientDialErr(err) && !isBrokenConnErr(err)) || !sleepBackoff() {
					emitFallback()
					return
				}
				continue
			}
			attemptStart := time.Now()
			_ = conn.SetDeadline(deadline)
			var reply agentcli.HookReply
			decErr := json.NewDecoder(conn).Decode(&reply)
			_ = conn.Close()
			if decErr != nil {
				if errors.Is(decErr, io.EOF) && time.Since(attemptStart) < 50*time.Millisecond {
					consecutiveEOF++
					if consecutiveEOF >= 3 {
						emitFallback()
						return
					}
				} else {
					consecutiveEOF = 0
				}
				if (errors.Is(decErr, io.EOF) || errors.Is(decErr, io.ErrUnexpectedEOF) || isBrokenConnErr(decErr)) && sleepBackoff() {
					continue
				}
				emitFallback()
				return
			}
			consecutiveEOF = 0
			if reply.Retry {
				if !sleepBackoff() {
					emitFallback()
					return
				}
				continue
			}
			writeHookReplyOutput(out, ev.Event, reply)
			return
		}
	}

	for {
		if tok, err := readHookTokenBounded(socket, session, time.Time{}); err == nil && tok != "" {
			msg.Token = tok
		}
		conn, err := sendHook(socket, msg)
		if err != nil {
			if opts.external || (!isTransientDialErr(err) && !isBrokenConnErr(err)) {
				return
			}
			retrying = true
			if !sleepBackoff() {
				return
			}
			continue
		}

		switch {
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
			writeHookReplyOutput(out, ev.Event, reply)
			return

		default:
			wait := reportWait
			switch {
			case turnStarts:
				wait = turnWait
			case opts.inject:
				wait = injectWait
			}
			_ = conn.SetDeadline(time.Now().Add(wait))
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
			if decErr == nil && opts.inject {
				writeHookReplyOutput(out, ev.Event, reply)
			}
			return
		}
	}
}

// NamedEvent injects hook_event_name into a JSON hook payload without HTML
// escaping (<, >, &) and enforces hookLimit on the resulting bytes.
func NamedEvent(input []byte, event string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	var evBuf bytes.Buffer
	evEnc := json.NewEncoder(&evBuf)
	evEnc.SetEscapeHTML(false)
	if err := evEnc.Encode(event); err != nil {
		return nil, err
	}
	fields["hook_event_name"] = json.RawMessage(bytes.TrimRight(evBuf.Bytes(), "\n"))
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return nil, err
	}
	out := bytes.TrimRight(buf.Bytes(), "\n")
	if len(out) > hookLimit {
		return nil, errors.New("hook event payload exceeds size limit")
	}
	return out, nil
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
	enc := json.NewEncoder(conn)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(msg); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func sendHookWithDeadline(socket string, msg agentcli.HookMessage, deadline time.Time) (net.Conn, error) {
	rem := time.Until(deadline)
	if rem <= 0 {
		return nil, os.ErrDeadlineExceeded
	}
	conn, err := net.DialTimeout("unix", socket, min(time.Second, rem))
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(deadline)
	enc := json.NewEncoder(conn)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(msg); err != nil {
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
