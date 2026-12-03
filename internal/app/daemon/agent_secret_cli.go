package daemon

import (
	"bytes"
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

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// mako-secret, in every session's PATH, is how an agent asks the user for
// a secret from its shell and hands one it was given to a command
// (docs/agent-mcp.md). It runs in the session, in its sandbox if it has
// one, and reads the secret on agent-cli.sock with the session's token:
// the command it runs is its own child, never the daemon's.

const (
	agentSecretArg        = protocol.ArgAgentSecret
	agentSecretAskpassArg = protocol.ArgAgentSecretAskpass
	// secretAskpassEnv and secretAskpassTokenEnv tell the askpass
	// mako-secret exec gives its command where to ask, and with what.
	secretAskpassEnv      = "MAKO_SECRET_ASKPASS"
	secretAskpassTokenEnv = "MAKO_SECRET_ASKPASS_TOKEN"
	// redacted stands in a command's output for a secret it handed on.
	redacted = "[REDACTED]"
	// minScrubbed is the shortest secret masked in output: a shorter one
	// would mask what is not it.
	minScrubbed = 4
	// maxAskpassPrompt is the most of a prompt the askpass passes on, and
	// maxAskpassUser the longest --askpass-user.
	maxAskpassPrompt = 1024
	maxAskpassUser   = 256
	// askpassAnswer and askpassRefused begin the askpass socket's reply:
	// the answer follows the one, why the prompt is not answered the
	// other.
	askpassAnswer  = '='
	askpassRefused = '!'
)

const agentSecretUsage = `usage:
  mako-secret request --name <what> [--prompt <why>] [--env <NAME>] [--ttl <seconds>] [--single-use]
  mako-secret exec [--stdin <id> [--no-newline]] [--askpass <id> [--askpass-user <name>]] [--file NAME=<id>]... [--env NAME=<id>]... -- <command> [args...]
  mako-secret drop <id>
`

// writeAgentSecretTool writes the `mako-secret` helper script into dir,
// beside mako-msg.
func writeAgentSecretTool(dir, program, socket string) error {
	if dir == "" || program == "" || socket == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		script := fmt.Sprintf("@echo off\r\n\"%s\" %s \"%s\" %%*\r\n", program, agentSecretArg, socket)
		return fsutil.WriteMode(filepath.Join(dir, "mako-secret.cmd"), []byte(script), 0o700)
	}
	script := "#!/bin/sh\nexec " + agentspec.JoinArgs([]string{program, agentSecretArg, socket}) + " \"$@\"\n"
	return fsutil.WriteMode(filepath.Join(dir, "mako-secret"), []byte(script), 0o700)
}

// runAgentSecret is `mako-secret`: <socket> <request|exec|drop> ...
func runAgentSecret(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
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
	call := func(req agentCLIRequest) (agentCLIResponse, error) {
		req.Session, req.Token = session, token
		resp, err := dialAgentCLI(socket, req)
		if err == nil && !resp.OK {
			err = errors.New(cmpStr(resp.Error, "the daemon refused"))
		}
		return resp, err
	}
	switch sub {
	case "request":
		fs := flag.NewFlagSet("mako-secret request", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var in requestSecretArgs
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
		resp, err := call(agentCLIRequest{Op: "secret_request", SecretRequest: &in})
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
		if _, err := call(agentCLIRequest{Op: "secret_drop", SecretID: rest[0]}); err != nil {
			fmt.Fprintln(stderr, "mako-secret drop:", err)
			return 1
		}
		return 0

	case "exec":
		return runSecretExec(rest, stdin, stdout, stderr, func(id string) ([]byte, error) {
			resp, err := call(agentCLIRequest{Op: "secret_get", SecretID: id})
			return resp.SecretValue, err
		})
	}
	fmt.Fprint(stderr, agentSecretUsage)
	return 2
}

func cmpStr(s, or string) string {
	if s != "" {
		return s
	}
	return or
}

// secretBinding is NAME=<id>, as --file and --env take it.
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

// runSecretExec is `mako-secret exec`: it reads each secret named with
// get, once, and runs the command with them, its output masked.
func runSecretExec(args []string, stdin io.Reader, stdout, stderr io.Writer, get func(id string) ([]byte, error)) int {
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

	// A signal that would end mako-secret goes to the command instead, or
	// ends it before the command starts, so that what it was given is
	// cleaned up after: a hang-up's default would leave a --file behind.
	// Stopped last, once every cleanup has run.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, secretExecSignals...)
	defer signal.Stop(sigs)

	// Each secret is read once, for a single-use one gives itself once.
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
	// mako-secret exec is a foreground CLI helper run inside an interactive
	// terminal/PTY: preflight the command without setting CREATE_NO_WINDOW so
	// Windows console Ctrl+C signals still reach the child cleanly.
	if err := safeexec.Preflight(cmd); err != nil {
		fmt.Fprintln(stderr, "mako-secret exec:", err)
		return 127
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, "mako-secret exec:", err)
		return 127
	}
	// A signal goes to the command, which ends first: what it was given
	// is cleaned up after. On Windows, Process.Signal(os.Interrupt) is
	// unsupported, so fall back to Kill so cancellation still tears down
	// the child and releases temporary secret files / askpass services.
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

// setEnv is env with k set to v, in place of any it had.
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

// secretFileDirPrefix begins the name of the folder, in the session's
// temporary folder, of one mako-secret exec's --file secrets: followed by
// the session's id, which the daemon removes what a killed run left of
// by when the session ends (removeSessionSecretFiles).
const secretFileDirPrefix = "mako-secret-"

// makeSecretFileDir makes the folder of one run's --file secrets, only
// the user's, in the session's temporary folder; the caller removes it
// with all it holds.
func makeSecretFileDir() (string, error) {
	prefix := secretFileDirPrefix
	if id := os.Getenv("AGENT_MAKO_SESSION"); isSecretFileSession(id) {
		prefix += id + "-"
	}
	// os.MkdirTemp makes it 0700, under a name of its own.
	return os.MkdirTemp(os.TempDir(), prefix)
}

// isSecretFileSession is whether id may name a folder: a session's id is
// hex.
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

// removeSessionSecretFiles removes what a mako-secret exec of session id
// that was killed left of its --file secrets in this node's temporary
// folder, which an unsandboxed session shares; a sandboxed session's
// temporary folder goes whole.
func removeSessionSecretFiles(id string) {
	if !isSecretFileSession(id) {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), secretFileDirPrefix+id+"-*"))
	for _, p := range matches {
		_ = os.RemoveAll(p)
	}
}

// writeSecretFile writes value to a new file of a random name in dir,
// only the user's to read, and returns its path.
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

// withoutGitCredentialHelpers adds to env a git configuration of the
// command's that empties credential.helper, after the entries
// GIT_CONFIG_COUNT already has: git, when its askpass's answer lets it in,
// would otherwise hand the user name and the secret to every helper it is
// configured with (Apple's git has osxkeychain, system-wide; store writes
// ~/.git-credentials) to keep past the run, and read what one keeps in its
// place. An empty value resets git's list of helpers. A -c the command
// itself gives is read after it, as the command asked.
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

// askpass answers the password prompts of one mako-secret exec's command
// (sudo -A, git, ssh) with its secret: on a socket in a folder of its own,
// to an askpass that brings the token made for this run and the prompt,
// until the command ends. A prompt for a user name is answered with the
// user name the run was given, or refused, never with the secret
// (askpassPromptKind).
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
	// A socket's path is short (103 bytes on macOS): keep it inside TMPDIR
	// (including macOS Seatbelt's ~78-byte sandbox TMPDIR) by using a short
	// prefix, falling back to /tmp only when base+/ms-XXXXXXXXXX/s would
	// exceed sun_path.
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
	// Keep the bearer token in a 0600 file inside the 0700 folder and pass
	// its path in the 0700 wrapper script rather than exporting it in
	// cmd.Env, where same-user processes or child env dumps could read it.
	tokFile := filepath.Join(dir, "t")
	if err := os.WriteFile(tokFile, []byte(token), 0o600); err != nil {
		a.close()
		return nil, err
	}
	script := filepath.Join(dir, "askpass")
	body := "#!/bin/sh\nexec " + agentspec.JoinArgs([]string{program, agentSecretAskpassArg, sock, tokFile}) + " \"$@\"\n"
	if runtime.GOOS == "windows" {
		script += ".cmd"
		body = fmt.Sprintf("@echo off\r\n\"%s\" %s \"%s\" \"%s\" %%*\r\n", program, agentSecretAskpassArg, sock, tokFile)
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

// serve answers one askpass: its token, then the prompt it was run
// with, each a line. What the prompt asks is decided here, where the
// secret is, so that no askpass is given the secret for a prompt it may
// not have.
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
		// Two writes, not one of a copy, which the run would not wipe.
		if _, err := conn.Write([]byte{askpassAnswer}); err == nil {
			_, _ = conn.Write(a.value)
		}
	}
}

// readAskpassLine reads a line of at most max bytes from conn, a byte at
// a time so as to read no further: whether it ended, by a newline or the
// connection's end, within max.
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

// What an askpass's prompt asks for, as askpassPromptKind tells it.
const (
	askpassForSecret = iota
	askpassForUser
	askpassForConfirm
)

var (
	// askpassUserWords name a user name, as git's "Username for
	// 'https://host': " does; askpassUserPrompts are prompts that are one
	// ("User:", "Login:").
	askpassUserWords      = regexp.MustCompile(`(?i)user[ _-]?name`)
	askpassLocalUserWords = regexp.MustCompile(`(?i)사용자|ユーザー|benutzername|nom d'utilisateur|nombre de usuario|nome de usuário|nome utente|имя пользователя|用户名|使用者名稱`)
	askpassUserPrompts    = regexp.MustCompile(`(?i)^\s*(user|login)( ?id)?\s*:\s*$`)
	// askpassURLNoUser matches git's quoted HTTP(S) URL prompt when no
	// user name is embedded in the URL, catching localized git username
	// prompts that do not contain English "username".
	askpassURLNoUser = regexp.MustCompile(`(?i)'https?://[^'@\s]+'`)
	// askpassSecretWords name what the secret answers.
	askpassSecretWords = regexp.MustCompile(`(?i)pass(word|phrase|code)|\bpin\b|token|secret`)
	// askpassConfirms are the yes/no questions ssh asks its askpass, as
	// of a new host's key: the secret, no answer to one, would be asked
	// for again and again.
	askpassConfirms = regexp.MustCompile(`(?i)\(yes/no\b`)
)

// askpassPromptKind is what prompt asks for: a user name when it names
// one before, or without, a password, passphrase or the like, which a
// prompt for the password of a user names after it ("Password for
// 'https://user@host'"); a yes/no question; or else the secret.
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

// checkAskpassUser refuses a user name that would not pass as one line.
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

// runAgentSecretAskpass is the askpass of a mako-secret exec, run with the
// prompt in args: it asks the socket the run gave it to answer the prompt
// and prints the answer, as sudo, git and ssh read an askpass's, or
// fails, which ends the command's asking, when the run does not answer it
// (askpass.serve).
func runAgentSecretAskpass(args []string, stdout, stderr io.Writer) int {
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
	// The prompt on a line of its own, cut short: ssh's may have several.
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
	// Two writes, not append(reply, '\n'), which may copy the secret
	// where the clear above does not reach.
	_, _ = stdout.Write(reply[1:])
	_, _ = io.WriteString(stdout, "\n")
	return 0
}

// scrubWriter passes on what a command writes with each secret, and its
// base64 and URL encodings, masked. A write that ends in what may begin
// one is held back until the next shows whether it does.
type scrubWriter struct {
	mu       sync.Mutex
	w        io.Writer
	patterns [][]byte // longest first
	held     []byte
	covered  int // leading bytes of held already covered by an emitted [REDACTED]
}

// newScrubWriter masks secrets, those at least minScrubbed long, in what
// it passes on to w.
func newScrubWriter(w io.Writer, secrets [][]byte) *scrubWriter {
	return &scrubWriter{w: w, patterns: scrubPatterns(secrets)}
}

// scrubPatterns are the forms of each secret a command may print.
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

// Flush passes on what is held back: the command ended without it
// becoming a secret.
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

// wipe forgets what is held back, and the patterns.
func (s *scrubWriter) wipe() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.held)
	for _, p := range s.patterns {
		clear(p)
	}
	s.held, s.patterns, s.covered = nil, nil, 0
}

type scrubSpan struct{ start, end int }

// scrubCovered masks all (including overlapping) matches of patterns in buf.
// covered is the number of leading bytes of buf already covered by a
// previously emitted [REDACTED]; those bytes remain available for matching
// overlapping patterns across chunks, but are never emitted as plaintext.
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
