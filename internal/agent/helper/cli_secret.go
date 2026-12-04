package helper

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	secretAskpassEnv      = "MAKO_SECRET_ASKPASS"
	secretAskpassTokenEnv = "MAKO_SECRET_ASKPASS_TOKEN"
	Redacted              = "[REDACTED]"
	redacted              = Redacted
	minScrubbed           = 4
	maxAskpassPrompt      = 1024
	maxAskpassUser        = 256
	askpassAnswer         = '='
	askpassRefused        = '!'
	SecretFileDirPrefix   = "mako-secret-"
	secretFileDirPrefix   = SecretFileDirPrefix
)

const agentSecretUsage = `usage:
  mako-secret request --name <what> [--prompt <why>] [--env <NAME>] [--ttl <seconds>] [--single-use]
  mako-secret exec [--stdin <id> [--no-newline]] [--askpass <id> [--askpass-user <name>]] [--file NAME=<id>]... [--env NAME=<id>]... -- <command> [args...]
  mako-secret drop <id>
`

var (
	secretEnvPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	secretEnvDenied  = map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true,
		"TMP": true, "TEMP": true, "PWD": true, "OLDPWD": true, "IFS": true, "ENV": true,
		"BASH_ENV": true, "PROMPT_COMMAND": true, "GIT_ASKPASS": true, "GIT_EXEC_PATH": true,
	}
	secretEnvDeniedPrefixes = []string{"LD_", "DYLD_", "SSH_", "GIT_SSH", "GIT_CONFIG", "SUDO_", "MAKO_", "AGENT_MAKO_", "BASH_FUNC_"}

	sessionScopedEnvKeys = map[string]bool{
		"MAKO_SESSION":                  true,
		"MAKO_SCOPE":                    true,
		"MAKO_LIVE_SOCKET":              true,
		"MAKO_LIVE_TOKEN":               true,
		"MAKO_AGENT_MCP_TOKEN":          true,
		"MAKO_CODEX_WS_TOKEN":           true,
		"AGENT_MAKO_SESSION":            true,
		"AGENT_MAKO_PROJECT":            true,
		"AGENT_MAKO_MODE":               true,
		"AGENT_MAKO_NODE":               true,
		"AGENT_MAKO_PROFILE":            true,
		"AGENT_MAKO_PARENT":             true,
		"AGENT_MAKO_PARENT_NODE":        true,
		"AGENT_MAKO_SOCKET":             true,
		"CODEX_THREAD_ID":               true,
		"CLAUDECODE":                    true,
		"CLAUDE_CODE_ENTRYPOINT":        true,
		"CLAUDE_CODE_SESSION_ID":        true,
		"CLAUDE_SESSION_ID":             true,
		"CLAUDE_CODE_PARENT_SESSION_ID": true,
		"CLAUDE_CODE_SSE_PORT":          true,
		"ANTIGRAVITY_AGENT":             true,
		"ANTIGRAVITY_AGENTAPI_EXE":      true,
		"ANTIGRAVITY_APP_DATA_DIR":      true,
		"ANTIGRAVITY_CONVERSATION_ID":   true,
		"ANTIGRAVITY_CSRF_TOKEN":        true,
		"ANTIGRAVITY_LS_ADDRESS":        true,
		"ANTIGRAVITY_LS_VERSION":        true,
		"ANTIGRAVITY_PROJECT_ID":        true,
		"ANTIGRAVITY_SOURCE_METADATA":   true,
		"ANTIGRAVITY_TRAJECTORY_ID":     true,
	}
)

func isSessionScopedEnv(key string) bool {
	if key == "" {
		return false
	}
	upper := strings.ToUpper(key)
	if sessionScopedEnvKeys[upper] {
		return true
	}
	const prefix = "MAKO_MCP_TOKEN_"
	return strings.HasPrefix(upper, prefix) && len(upper) > len(prefix)
}

func checkSecretEnvName(name string) error {
	if !secretEnvPattern.MatchString(name) {
		return fmt.Errorf("%q is not a variable a secret may be put in: letters, digits and _, not beginning with a digit, at most 64", name)
	}
	upper := strings.ToUpper(name)
	denied := secretEnvDenied[upper] || isSessionScopedEnv(name)
	for _, p := range secretEnvDeniedPrefixes {
		denied = denied || strings.HasPrefix(upper, p)
	}
	if denied {
		return fmt.Errorf("a secret may not be put in %s, which changes how programs run or whose they are", name)
	}
	return nil
}

// RunAgentSecret implements the `mako-secret` CLI (`request`, `exec`, `drop`).
func RunAgentSecret(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 2 || slices.Contains([]string{"help", "-h", "--help"}, args[1]) {
		fmt.Fprint(stderr, agentSecretUsage)
		return 2
	}
	socket, sub, rest := args[0], args[1], args[2:]
	session, token := agentCLICredentials(socket)
	if session == "" || token == "" {
		fmt.Fprintln(stderr, "mako-secret: missing AGENT_MAKO_SESSION or session token")
		return 1
	}
	call := func(req agentcli.Request) (agentcli.Response, error) {
		req.Session, req.Token = session, token
		resp, err := dialAgentCLI(socket, req)
		if err == nil && !resp.OK {
			err = errors.New(cmp.Or(resp.Error, "the daemon refused"))
		}
		return resp, err
	}
	switch sub {
	case "request":
		fs := flag.NewFlagSet("mako-secret request", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var in agentcli.RequestSecretArgs
		fs.StringVar(&in.Name, "name", "", "what the secret is, shown to the user")
		fs.StringVar(&in.Prompt, "prompt", "", "why it is needed, shown to the user")
		fs.StringVar(&in.Env, "env", "", "the variable the command reads it from, as a hint")
		fs.IntVar(&in.TTLSeconds, "ttl", 0, "seconds mako holds it: 300 by default, at most 1800")
		fs.BoolVar(&in.SingleUse, "single-use", false, "drop it once one mako-secret exec reads it")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if fs.NArg() > 0 {
			fmt.Fprint(stderr, agentSecretUsage)
			return 2
		}
		resp, err := call(agentcli.Request{Op: "secret_request", SecretRequest: &in})
		if err != nil {
			fmt.Fprintln(stderr, "mako-secret request:", err)
			return 1
		}
		out, _ := json.MarshalIndent(resp.Secret, "", "  ")
		fmt.Fprintln(stdout, string(out))
		return 0

	case "drop":
		if len(rest) != 1 {
			fmt.Fprint(stderr, agentSecretUsage)
			return 2
		}
		if _, err := call(agentcli.Request{Op: "secret_drop", SecretID: rest[0]}); err != nil {
			fmt.Fprintln(stderr, "mako-secret drop:", err)
			return 1
		}
		return 0

	case "exec":
		return RunSecretExec(rest, stdin, stdout, stderr, func(id string) ([]byte, error) {
			resp, err := call(agentcli.Request{Op: "secret_get", SecretID: id})
			return resp.SecretValue, err
		})
	}
	fmt.Fprint(stderr, agentSecretUsage)
	return 2
}

type secretBinding struct{ name, id string }

type secretBindings []secretBinding

func (b *secretBindings) String() string { return "" }

func (b *secretBindings) Set(v string) error {
	name, id, ok := strings.Cut(v, "=")
	if !ok || name == "" || id == "" {
		return fmt.Errorf("%q is not NAME=<id>", v)
	}
	if err := checkSecretEnvName(name); err != nil {
		return err
	}
	*b = append(*b, secretBinding{name, id})
	return nil
}

// RunSecretExec implements `mako-secret exec`, exposed for test harnesses.
func RunSecretExec(args []string, stdin io.Reader, stdout, stderr io.Writer, get func(id string) ([]byte, error)) int {
	fs := flag.NewFlagSet("mako-secret exec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stdinID := fs.String("stdin", "", "give the secret <id> on the command's stdin")
	noNewline := fs.Bool("no-newline", false, "with --stdin, end the secret with no newline")
	askpassID := fs.String("askpass", "", "answer the command's sudo -A, git and ssh password prompts with the secret <id>")
	askpassUser := fs.String("askpass-user", "", "with --askpass, answer a prompt for a user name (git's \"Username for ...\") with <name>, which is not secret; without it, such a prompt is refused")
	var files, envs secretBindings
	fs.Var(&files, "file", "NAME=<id>: NAME holds the path of a file, only yours to read, with the secret while the command runs")
	fs.Var(&envs, "env", "NAME=<id>: NAME holds the secret (other processes of yours may read it)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	argv := fs.Args()
	if len(argv) == 0 || (*stdinID == "" && *askpassID == "" && len(files) == 0 && len(envs) == 0) {
		fmt.Fprint(stderr, agentSecretUsage)
		return 2
	}
	if *askpassUser != "" {
		if *askpassID == "" {
			fmt.Fprintln(stderr, "mako-secret exec: --askpass-user goes with --askpass")
			return 2
		}
		if err := checkAskpassUser(*askpassUser); err != nil {
			fmt.Fprintln(stderr, "mako-secret exec: --askpass-user:", err)
			return 2
		}
	}

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, secretExecSignals...)
	defer signal.Stop(sigs)

	values := map[string][]byte{}
	defer func() {
		for _, v := range values {
			clear(v)
		}
	}()
	read := func(id string) ([]byte, bool) {
		if v, ok := values[id]; ok {
			return v, true
		}
		v, err := get(id)
		if err != nil {
			fmt.Fprintf(stderr, "mako-secret exec: %s: %v\n", id, err)
			return nil, false
		}
		values[id] = v
		return v, true
	}
	ids := []string{*stdinID, *askpassID}
	for _, b := range slices.Concat(files, envs) {
		ids = append(ids, b.id)
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := read(id); !ok {
			return 1
		}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	env := os.Environ()
	for _, b := range envs {
		env = setEnv(env, b.name, string(values[b.id]))
	}
	if len(files) > 0 {
		dir, err := makeSecretFileDir()
		if err != nil {
			fmt.Fprintln(stderr, "mako-secret exec: --file:", err)
			return 1
		}
		defer os.RemoveAll(dir)
		for _, b := range files {
			path, err := writeSecretFile(dir, values[b.id])
			if err != nil {
				fmt.Fprintln(stderr, "mako-secret exec: --file:", err)
				return 1
			}
			env = setEnv(env, b.name, path)
		}
	}
	if *askpassID != "" {
		ask, err := startAskpass(values[*askpassID], *askpassUser)
		if err != nil {
			fmt.Fprintln(stderr, "mako-secret exec: --askpass:", err, "(try --stdin)")
			return 1
		}
		defer ask.close()
		for k, v := range ask.env {
			env = setEnv(env, k, v)
		}
		env = withoutGitCredentialHelpers(env)
	}
	cmd.Env = env

	var stdinValue []byte
	if *stdinID != "" {
		stdinValue = append([]byte(nil), values[*stdinID]...)
		if !*noNewline && !bytes.HasSuffix(stdinValue, []byte("\n")) {
			stdinValue = append(stdinValue, '\n')
		}
		defer clear(stdinValue)
		cmd.Stdin = bytes.NewReader(stdinValue)
	} else {
		cmd.Stdin = stdin
	}
	var secrets [][]byte
	for _, v := range values {
		secrets = append(secrets, v)
	}
	out, errOut := newScrubWriter(stdout, secrets), newScrubWriter(stderr, secrets)
	defer out.wipe()
	defer errOut.wipe()
	cmd.Stdout, cmd.Stderr = out, errOut

	select {
	case sig := <-sigs:
		fmt.Fprintln(stderr, "mako-secret exec:", sig)
		return 1
	default:
	}
	if err := safeexec.Preflight(cmd); err != nil {
		fmt.Fprintln(stderr, "mako-secret exec:", err)
		return 127
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, "mako-secret exec:", err)
		return 127
	}
	stopSigs := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigs:
				if err := cmd.Process.Signal(sig); err != nil {
					_ = cmd.Process.Kill()
				}
			case <-stopSigs:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(stopSigs)
	_ = out.Flush()
	_ = errOut.Flush()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		if code := exit.ExitCode(); code >= 0 {
			return code
		}
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "mako-secret exec:", err)
		return 1
	}
	return 0
}

func setEnv(env []string, k, v string) []string {
	out := env[:0:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == k || (runtime.GOOS == "windows" && strings.EqualFold(name, k)) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, k+"="+v)
}

func makeSecretFileDir() (string, error) {
	prefix := secretFileDirPrefix
	if id := os.Getenv("AGENT_MAKO_SESSION"); isSecretFileSession(id) {
		prefix += id + "-"
	}
	return os.MkdirTemp(os.TempDir(), prefix)
}

func isSecretFileSession(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f' || 'A' <= r && r <= 'F') {
			return false
		}
	}
	return true
}

// RemoveSessionSecretFiles removes leftover temporary --file secret directories
// for session id after an unclean termination.
func RemoveSessionSecretFiles(id string) {
	if !isSecretFileSession(id) {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), secretFileDirPrefix+id+"-*"))
	for _, p := range matches {
		_ = os.RemoveAll(p)
	}
}

func writeSecretFile(dir string, value []byte) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "secret-"+hex.EncodeToString(b[:]))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|secretFileNoFollow, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(value); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

func withoutGitCredentialHelpers(env []string) []string {
	n := 0
	for _, kv := range env {
		if name, v, _ := strings.Cut(kv, "="); name == "GIT_CONFIG_COUNT" {
			if c, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && c > 0 {
				n = c
			}
		}
	}
	env = setEnv(env, fmt.Sprintf("GIT_CONFIG_KEY_%d", n), "credential.helper")
	env = setEnv(env, fmt.Sprintf("GIT_CONFIG_VALUE_%d", n), "")
	return setEnv(env, "GIT_CONFIG_COUNT", strconv.Itoa(n+1))
}

type askpass struct {
	dir   string
	ln    net.Listener
	env   map[string]string
	value []byte
	user  string
	wg    sync.WaitGroup
}

func startAskpass(value []byte, user string) (*askpass, error) {
	program, err := os.Executable()
	if err != nil {
		return nil, err
	}
	base := os.TempDir()
	if runtime.GOOS != "windows" && len(base) > 84 {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "ms-")
	if err != nil {
		return nil, err
	}
	a := &askpass{dir: dir, value: value, user: user}
	sock := filepath.Join(dir, "s")
	if a.ln, err = net.Listen("unix", sock); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	var tok [32]byte
	if _, err := rand.Read(tok[:]); err != nil {
		a.close()
		return nil, err
	}
	token := hex.EncodeToString(tok[:])
	tokFile := filepath.Join(dir, "t")
	if err := os.WriteFile(tokFile, []byte(token), 0o600); err != nil {
		a.close()
		return nil, err
	}
	script := filepath.Join(dir, "askpass")
	body := "#!/bin/sh\nexec " + spec.JoinArgs([]string{program, protocol.ArgAgentSecretAskpass, sock, tokFile}) + " \"$@\"\n"
	if runtime.GOOS == "windows" {
		script += ".cmd"
		body = fmt.Sprintf("@echo off\r\n\"%s\" %s \"%s\" \"%s\" %%*\r\n", program, protocol.ArgAgentSecretAskpass, sock, tokFile)
	}
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		a.close()
		return nil, err
	}
	a.env = map[string]string{
		"SUDO_ASKPASS": script, "GIT_ASKPASS": script, "SSH_ASKPASS": script,
		"SSH_ASKPASS_REQUIRE": "force",
		"GIT_TERMINAL_PROMPT": "0",
	}
	a.wg.Go(func() {
		for {
			conn, err := a.ln.Accept()
			if err != nil {
				return
			}
			a.serve(conn, token)
		}
	})
	return a, nil
}

func (a *askpass) serve(conn net.Conn, token string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	line, _ := readAskpassLine(conn, 128)
	if subtle.ConstantTimeCompare(line, []byte(token)) != 1 {
		return
	}
	prompt, ok := readAskpassLine(conn, maxAskpassPrompt)
	if !ok {
		return
	}
	switch askpassPromptKind(string(prompt)) {
	case askpassForUser:
		if a.user == "" {
			_, _ = fmt.Fprintf(conn, "%c%q asks for a user name, and the run was given none: the secret is not sent as one; give it with mako-secret exec --askpass-user <name>, or in the command's URL (https://<name>@host/...)", askpassRefused, prompt)
			return
		}
		_, _ = fmt.Fprintf(conn, "%c%s", askpassAnswer, a.user)
	case askpassForConfirm:
		_, _ = fmt.Fprintf(conn, "%c%q asks a yes/no question, which the secret does not answer: answer it beforehand (as ssh's -o StrictHostKeyChecking=accept-new does a new host key)", askpassRefused, prompt)
	default:
		if _, err := conn.Write([]byte{askpassAnswer}); err == nil {
			_, _ = conn.Write(a.value)
		}
	}
}

func readAskpassLine(conn net.Conn, max int) ([]byte, bool) {
	line := make([]byte, 0, 80)
	var b [1]byte
	for {
		if _, err := conn.Read(b[:]); err != nil {
			return line, errors.Is(err, io.EOF)
		}
		if b[0] == '\n' {
			return line, true
		}
		if len(line) == max {
			return line, false
		}
		line = append(line, b[0])
	}
}

const (
	askpassForSecret = iota
	askpassForUser
	askpassForConfirm
)

var (
	askpassUserWords      = regexp.MustCompile(`(?i)user[ _-]?name`)
	askpassLocalUserWords = regexp.MustCompile(`(?i)사용자|ユーザー|benutzername|nom d'utilisateur|nombre de usuario|nome de usuário|nome utente|имя пользователя|用户名|使用者名稱`)
	askpassUserPrompts    = regexp.MustCompile(`(?i)^\s*(user|login)( ?id)?\s*:\s*$`)
	askpassURLNoUser      = regexp.MustCompile(`(?i)'https?://[^'@\s]+'`)
	askpassSecretWords    = regexp.MustCompile(`(?i)pass(word|phrase|code)|\bpin\b|token|secret`)
	askpassConfirms       = regexp.MustCompile(`(?i)\(yes/no\b`)
)

func askpassPromptKind(prompt string) int {
	if askpassConfirms.MatchString(prompt) {
		return askpassForConfirm
	}
	if askpassUserPrompts.MatchString(prompt) {
		return askpassForUser
	}
	u := askpassUserWords.FindStringIndex(prompt)
	if u == nil {
		u = askpassLocalUserWords.FindStringIndex(prompt)
	}
	if u != nil {
		if s := askpassSecretWords.FindStringIndex(prompt); s != nil && s[0] < u[0] {
			return askpassForSecret
		}
		return askpassForUser
	}
	if askpassURLNoUser.MatchString(prompt) && !askpassSecretWords.MatchString(prompt) {
		return askpassForUser
	}
	return askpassForSecret
}

func checkAskpassUser(name string) error {
	if len(name) > maxAskpassUser {
		return fmt.Errorf("longer than %d bytes", maxAskpassUser)
	}
	for _, r := range name {
		if r < ' ' || r == 0x7f {
			return errors.New("it holds a control character")
		}
	}
	return nil
}

func (a *askpass) close() {
	if a.ln != nil {
		_ = a.ln.Close()
		a.wg.Wait()
	}
	_ = os.RemoveAll(a.dir)
}

// RunAgentSecretAskpass implements the askpass helper invoked by `mako-secret exec --askpass`.
func RunAgentSecretAskpass(args []string, stdout, stderr io.Writer) int {
	var sock, token string
	if len(args) >= 2 {
		sock = args[0]
		tokBytes, err := os.ReadFile(args[1])
		if err != nil {
			fmt.Fprintln(stderr, "mako-secret askpass:", err)
			return 1
		}
		token = strings.TrimSpace(string(tokBytes))
		clear(tokBytes)
		args = args[2:]
	} else {
		sock, token = os.Getenv(secretAskpassEnv), os.Getenv(secretAskpassTokenEnv)
	}
	if sock == "" || token == "" {
		fmt.Fprintln(stderr, "mako-secret askpass: not run by mako-secret exec --askpass")
		return 1
	}
	conn, err := net.DialTimeout("unix", sock, 3*time.Second)
	if err != nil {
		fmt.Fprintln(stderr, "mako-secret askpass:", err)
		return 1
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	prompt := strings.Join(args, " ")
	prompt = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(prompt)
	if len(prompt) > maxAskpassPrompt {
		prompt = strings.ToValidUTF8(prompt[:maxAskpassPrompt], "")
	}
	if _, err := io.WriteString(conn, token+"\n"+prompt+"\n"); err != nil {
		fmt.Fprintln(stderr, "mako-secret askpass:", err)
		return 1
	}
	reply, _ := io.ReadAll(io.LimitReader(conn, 1+secretseal.MaxSecret+1))
	defer clear(reply)
	switch {
	case len(reply) == 0:
		fmt.Fprintln(stderr, "mako-secret askpass: the secret is gone")
		return 1
	case reply[0] == askpassRefused:
		fmt.Fprintf(stderr, "mako-secret askpass: %s\n", reply[1:])
		return 1
	case reply[0] != askpassAnswer || len(reply) == 1:
		fmt.Fprintln(stderr, "mako-secret askpass: no answer")
		return 1
	}
	_, _ = stdout.Write(reply[1:])
	_, _ = io.WriteString(stdout, "\n")
	return 0
}

// ScrubWriter masks secrets written to an underlying io.Writer.
type ScrubWriter = scrubWriter

type scrubWriter struct {
	mu       sync.Mutex
	w        io.Writer
	patterns [][]byte
	held     []byte
	covered  int
}

// NewScrubWriter returns a ScrubWriter that masks secrets in w.
func NewScrubWriter(w io.Writer, secrets [][]byte) *ScrubWriter {
	return &scrubWriter{w: w, patterns: scrubPatterns(secrets)}
}

func newScrubWriter(w io.Writer, secrets [][]byte) *scrubWriter {
	return NewScrubWriter(w, secrets)
}

func scrubPatterns(secrets [][]byte) [][]byte {
	var out [][]byte
	add := func(p []byte) {
		if len(p) >= minScrubbed && !slices.ContainsFunc(out, func(q []byte) bool { return bytes.Equal(p, q) }) {
			out = append(out, bytes.Clone(p))
		}
	}
	for _, s := range secrets {
		for _, v := range [][]byte{s, bytes.TrimSpace(s)} {
			if len(v) < minScrubbed {
				continue
			}
			add(v)
			for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
				add([]byte(enc.EncodeToString(v)))
			}
			add([]byte(url.QueryEscape(string(v))))
			add([]byte(url.PathEscape(string(v))))
		}
	}
	slices.SortStableFunc(out, func(a, b []byte) int { return len(b) - len(a) })
	return out
}

func (s *scrubWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.patterns) == 0 {
		return s.w.Write(p)
	}
	buf := append(s.held, p...)
	out, rest, covered := scrubCovered(buf, s.covered, s.patterns, false)
	s.held = append([]byte(nil), rest...)
	s.covered = covered
	clear(buf)
	if len(out) > 0 {
		if _, err := s.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *scrubWriter) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) == 0 {
		return nil
	}
	out, _, _ := scrubCovered(s.held, s.covered, s.patterns, true)
	clear(s.held)
	s.held, s.covered = nil, 0
	if len(out) == 0 {
		return nil
	}
	_, err := s.w.Write(out)
	return err
}

// Wipe zeroes any held secret material and patterns.
func (s *scrubWriter) Wipe() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.held)
	for _, p := range s.patterns {
		clear(p)
	}
	s.held, s.patterns, s.covered = nil, nil, 0
}

func (s *scrubWriter) wipe() { s.Wipe() }

type scrubSpan struct{ start, end int }

func scrubCovered(buf []byte, covered int, patterns [][]byte, final bool) (out, held []byte, nextCovered int) {
	if covered < 0 {
		covered = 0
	}
	if covered > len(buf) {
		covered = len(buf)
	}
	var spans []scrubSpan
	for _, p := range patterns {
		if len(p) == 0 || len(p) > len(buf) {
			continue
		}
		for off := 0; off <= len(buf)-len(p); {
			i := bytes.Index(buf[off:], p)
			if i < 0 {
				break
			}
			spans = append(spans, scrubSpan{start: off + i, end: off + i + len(p)})
			off += i + 1
		}
	}
	slices.SortFunc(spans, func(a, b scrubSpan) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return b.end - a.end
	})
	var merged []scrubSpan
	for _, sp := range spans {
		if n := len(merged); n > 0 && sp.start < merged[n-1].end {
			if sp.end > merged[n-1].end {
				merged[n-1].end = sp.end
			}
			continue
		}
		merged = append(merged, sp)
	}
	holdAt := len(buf)
	if !final {
		for _, p := range patterns {
			for k := min(len(p)-1, len(buf)); k > 0; k-- {
				if len(buf)-k < holdAt && bytes.HasSuffix(buf, p[:k]) {
					holdAt = len(buf) - k
					break
				}
			}
		}
	}
	pos := covered
	for _, sp := range merged {
		if sp.start >= holdAt {
			break
		}
		if sp.start > pos {
			out = append(out, buf[pos:sp.start]...)
		}
		if sp.start >= covered {
			out = append(out, redacted...)
		}
		if sp.end > pos {
			pos = sp.end
		}
	}
	if pos < holdAt {
		out = append(out, buf[pos:holdAt]...)
	}
	if final || holdAt >= len(buf) {
		return out, nil, 0
	}
	if pos > holdAt {
		nextCovered = pos - holdAt
	}
	return out, buf[holdAt:], nextCovered
}
