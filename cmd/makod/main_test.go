package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestMain(m *testing.M) {
	if os.Getenv("MAKOD_TEST_HELPER") == "1" {
		_ = os.Unsetenv("MAKOD_TEST_HELPER")
		if raw := os.Getenv("MAKOD_TEST_ARGS"); raw != "" {
			var args []string
			if err := json.Unmarshal([]byte(raw), &args); err != nil {
				_, _ = os.Stderr.WriteString("unmarshal MAKOD_TEST_ARGS: " + err.Error() + "\n")
				os.Exit(2)
			}
			os.Args = args
		}
		if os.Getenv("MAKOD_TEST_CLOSE_STDIN") == "1" {
			if r, w, err := os.Pipe(); err == nil {
				_ = w.Close()
				os.Stdin = r
			}
		}
		main()
		os.Exit(0)
	}
	os.Exit(runTestMain(m))
}

func runTestMain(m *testing.M) int {
	if os.Getenv("MAKO_CORE_BIN") == "" {
		tmpDir, err := os.MkdirTemp("", "makod-test-core-")
		if err != nil {
			fmt.Fprintln(os.Stderr, "mkdtemp for mako-core:", err)
			return 1
		}
		defer os.RemoveAll(tmpDir)
		exeSuffix := ""
		if runtime.GOOS == "windows" {
			exeSuffix = ".exe"
		}
		coreBin := filepath.Join(tmpDir, "mako-core"+exeSuffix)
		cmd := exec.Command("go", "build", "-o", coreBin, "../mako-core")
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build mako-core: %v\n%s\n", err, string(out))
			return 1
		}
		_ = os.Setenv("MAKO_CORE_BIN", coreBin)
	}
	return m.Run()
}

type makodEnv struct {
	home     string
	makoHome string
	runDir   string
	sockPath string
}

func setupMakodEnv(t *testing.T, configJSON string) makodEnv {
	t.Helper()
	home := t.TempDir()
	makoHome := t.TempDir()

	if configJSON != "" {
		if err := os.WriteFile(filepath.Join(makoHome, "config.json"), []byte(configJSON), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
	}

	runDir, err := config.RunDir(makoHome)
	if err != nil {
		t.Fatalf("config.RunDir: %v", err)
	}
	sockPath, err := config.SocketPath(makoHome)
	if err != nil {
		t.Fatalf("config.SocketPath: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(runDir)
	})

	return makodEnv{
		home:     home,
		makoHome: makoHome,
		runDir:   runDir,
		sockPath: sockPath,
	}
}

func helperEnv(env makodEnv, args []string, closeStdin bool) ([]string, error) {
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{
		"HOME":                   true,
		"USERPROFILE":            true,
		"XDG_CONFIG_HOME":        true,
		"MAKO_HOME":              true,
		"SSH_AUTH_SOCK":          true,
		"TERM":                   true,
		"MAKO_SESSION":           true,
		"MAKOD_TEST_HELPER":      true,
		"MAKOD_TEST_ARGS":        true,
		"MAKOD_TEST_CLOSE_STDIN": true,
	}
	var out []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if ok && skip[k] {
			continue
		}
		out = append(out, entry)
	}
	out = append(out,
		"HOME="+env.home,
		"USERPROFILE="+env.home,
		"XDG_CONFIG_HOME="+filepath.Join(env.home, ".config"),
		"MAKO_HOME="+env.makoHome,
		"SSH_AUTH_SOCK=",
		"TERM=dumb",
		"MAKO_SESSION=",
		"MAKOD_TEST_HELPER=1",
		"MAKOD_TEST_ARGS="+string(rawArgs),
	)
	if closeStdin {
		out = append(out, "MAKOD_TEST_CLOSE_STDIN=1")
	}
	return out, nil
}

func runMakodHelper(t *testing.T, env makodEnv, args []string, closeStdin bool) (stdout, stderr string, exitCode int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmdEnv, err := helperEnv(env, args, closeStdin)
	if err != nil {
		t.Fatalf("helperEnv: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = cmdEnv
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	err = cmd.Run()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return outBuf.String(), errBuf.String(), exitErr.ExitCode()
		}
		t.Fatalf("run helper %v: %v (stderr=%q)", args, err, errBuf.String())
	}
	return outBuf.String(), errBuf.String(), 0
}

func startMakodHelper(t *testing.T, env makodEnv, args []string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer, <-chan error, <-chan struct{}) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmdEnv, err := helperEnv(env, args, false)
	if err != nil {
		t.Fatalf("helperEnv: %v", err)
	}

	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(exe)
	cmd.Env = cmdEnv
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper %v: %v", args, err)
	}

	waitCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		waitCh <- cmd.Wait()
		close(done)
	}()

	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		_ = cmd.Process.Kill()
		<-done
	})

	return cmd, &outBuf, &errBuf, waitCh, done
}

func dialUntilReady(t *testing.T, sockPath string, done <-chan struct{}, waitCh <-chan error, stderr *bytes.Buffer) *client.Client {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			err := <-waitCh
			t.Fatalf("makod exited early (%v), stderr:\n%s", err, stderr.String())
		default:
		}
		if _, err := os.Stat(sockPath); err == nil {
			dialCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			c, err := client.Dial(dialCtx, sockPath)
			cancel()
			if err == nil {
				return c
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for daemon socket %q", sockPath)
	return nil
}

func TestMakodVersionFlag(t *testing.T) {
	env := setupMakodEnv(t, "")
	stdout, stderr, code := runMakodHelper(t, env, []string{"makod", "-version"}, false)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	want := "makod " + config.Version + "\n"
	if stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
}

func TestMakodHelpAndUnknownFlag(t *testing.T) {
	env := setupMakodEnv(t, "")

	stdout, stderr, code := runMakodHelper(t, env, []string{"makod", "-h"}, false)
	if code != 0 {
		t.Fatalf("-h exit code = %d, want 0 (stdout=%q stderr=%q)", code, stdout, stderr)
	}
	for _, wantFlag := range []string{"-listen", "-name", "-v", "-version"} {
		if !strings.Contains(stderr, wantFlag) {
			t.Fatalf("-h stderr missing %q:\n%s", wantFlag, stderr)
		}
	}

	_, stderr, code = runMakodHelper(t, env, []string{"makod", "-unknown-flag"}, false)
	if code == 0 {
		t.Fatal("-unknown-flag exited 0, want non-zero")
	}
	if !strings.Contains(stderr, "unknown-flag") {
		t.Fatalf("-unknown-flag stderr missing diagnostic:\n%s", stderr)
	}
}

func TestMakodMalformedConfig(t *testing.T) {
	env := setupMakodEnv(t, "{")
	_, stderr, code := runMakodHelper(t, env, []string{"makod"}, false)
	if code == 0 {
		t.Fatal("malformed config exited 0, want non-zero")
	}
	if !strings.Contains(stderr, "load config") {
		t.Fatalf("malformed config stderr missing %q:\n%s", "load config", stderr)
	}
}

func TestMakodStartupNameVerboseAndInterrupt(t *testing.T) {
	cfgJSON := `{"node_id":"makod-test-node","name":"orig","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	env := setupMakodEnv(t, cfgJSON)

	cmd, _, errBuf, waitCh, done := startMakodHelper(t, env, []string{"makod", "-name", "override-name", "-v"})
	c := dialUntilReady(t, env.sockPath, done, waitCh, errBuf)
	node := c.Node()
	_ = c.Close()

	if node.GetId() != "makod-test-node" {
		t.Fatalf("node.Id = %q, want %q", node.GetId(), "makod-test-node")
	}
	if node.GetName() != "override-name" {
		t.Fatalf("node.Name = %q, want %q", node.GetName(), "override-name")
	}

	// Send a malformed frame so serveStream logs a debug message before closing the connection.
	uc, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: env.sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	_, _ = uc.Write([]byte{0, 0, 0, 1, 0xff})
	_ = uc.CloseWrite()
	_, _ = io.ReadAll(uc)
	_ = uc.Close()

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal interrupt: %v", err)
	}
	select {
	case <-done:
		if err := <-waitCh; err != nil {
			t.Fatalf("makod exit after Interrupt = %v\nstderr:\n%s", err, errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for makod clean shutdown")
	}

	stderr := errBuf.String()
	if !strings.Contains(stderr, "daemon listening") {
		t.Fatalf("stderr missing %q:\n%s", "daemon listening", stderr)
	}
	if !strings.Contains(stderr, "level=DEBUG") {
		t.Fatalf("stderr missing %q:\n%s", "level=DEBUG", stderr)
	}
}

func TestMakodListenFlagStartsP2P(t *testing.T) {
	cfgJSON := `{"node_id":"makod-p2p-node","name":"p2p-node","p2p":{"disabled":false},"discovery":{"mdns":false,"tailscale":false}}`
	env := setupMakodEnv(t, cfgJSON)

	cmd, _, errBuf, waitCh, done := startMakodHelper(t, env, []string{"makod", "-listen", "127.0.0.1:0"})
	c := dialUntilReady(t, env.sockPath, done, waitCh, errBuf)
	node := c.Node()
	_ = c.Close()

	if node.GetPeerId() == "" {
		t.Fatal("node.PeerId is empty with P2P enabled")
	}
	if !strings.HasPrefix(node.GetAddr(), "127.0.0.1:") {
		t.Fatalf("node.Addr = %q, want prefix %q", node.GetAddr(), "127.0.0.1:")
	}

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal interrupt: %v", err)
	}
	select {
	case <-done:
		if err := <-waitCh; err != nil {
			t.Fatalf("makod exit after Interrupt = %v\nstderr:\n%s", err, errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for makod P2P clean shutdown")
	}
}

func TestMakodHookDispatch(t *testing.T) {
	env := setupMakodEnv(t, "")
	stdout, stderr, code := runMakodHelper(t, env, []string{"makod", "hook"}, true)
	if code != 0 {
		t.Fatalf("makod hook exit code = %d, want 0 (stdout=%q stderr=%q)", code, stdout, stderr)
	}
	if _, err := os.Stat(env.sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no daemon socket %q to be created, stat err = %v", env.sockPath, err)
	}
}

func TestMakodSanitizesInheritedSessionEnvOnStartup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}
	outFile := filepath.Join(t.TempDir(), "env.txt")
	cfgJSON := `{"node_id":"makod-sanitize-node","name":"sanitize","shell":{"command":["/bin/sh"]},"p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	env := setupMakodEnv(t, cfgJSON)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmdEnv, err := helperEnv(env, []string{"makod"}, false)
	if err != nil {
		t.Fatalf("helperEnv: %v", err)
	}
	cmdEnv = append(cmdEnv,
		"CODEX_THREAD_ID=leaked-parent-thread",
		"CLAUDECODE=1",
		"ANTIGRAVITY_CONVERSATION_ID=leaked-parent-agy",
		"MAKO_AGENT_MCP_TOKEN=leaked-parent-token",
		"MAKO_KEEP_AMBIENT=preserved",
	)

	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(exe)
	cmd.Env = cmdEnv
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start makod: %v", err)
	}
	waitCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		waitCh <- cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		_ = cmd.Process.Kill()
		<-done
	})

	c := dialUntilReady(t, env.sockPath, done, waitCh, &errBuf)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = c.Open(ctx, &protocol.OpenSession{
		Agent:   "shell",
		Project: t.TempDir(),
		Args: []string{"-c",
			`printf 'codex=%s\ncc=%s\nagy=%s\ntok=%s\nkeep=%s\n' "$CODEX_THREAD_ID" "$CLAUDECODE" "$ANTIGRAVITY_CONVERSATION_ID" "$MAKO_AGENT_MCP_TOKEN" "$MAKO_KEEP_AMBIENT" > ` + outFile + `.tmp && mv ` + outFile + `.tmp ` + outFile,
		},
	})
	if err != nil {
		t.Fatalf("Open shell session: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var body []byte
	for time.Now().Before(deadline) {
		body, err = os.ReadFile(outFile)
		if err == nil && len(body) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	want := "codex=\ncc=\nagy=\ntok=\nkeep=preserved\n"
	if string(body) != want {
		t.Fatalf("session env output = %q, want %q", string(body), want)
	}

	_ = cmd.Process.Signal(os.Interrupt)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for makod shutdown")
	}
}

func TestMakodDuplicateInstanceExitsImmediatelyEvenWithoutSocket(t *testing.T) {
	cfgJSON := `{"node_id":"makod-singleton","name":"singleton","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	env := setupMakodEnv(t, cfgJSON)

	cmd1, _, errBuf1, waitCh1, done1 := startMakodHelper(t, env, []string{"makod"})
	c := dialUntilReady(t, env.sockPath, done1, waitCh1, errBuf1)
	_ = c.Close()

	// Unlink daemon.sock while the first makod still holds MAKO_HOME/makod.lock.
	_ = os.Remove(env.sockPath)

	start := time.Now()
	_, stderr2, code2 := runMakodHelper(t, env, []string{"makod"}, false)
	elapsed := time.Since(start)
	if code2 == 0 {
		t.Fatal("second makod exited 0 while first makod still held MAKO_HOME lock")
	}
	if !strings.Contains(stderr2, "a daemon already listens there") {
		t.Fatalf("second makod stderr = %q, want lock-in-use error", stderr2)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("second makod took %v to fail, expected immediate lock rejection", elapsed)
	}

	_ = cmd1.Process.Signal(os.Interrupt)
	select {
	case <-done1:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for first makod shutdown")
	}

	// Clean exit must prune the active session stub so no false crash report remains.
	crashes, err := crashdump.List(env.makoHome, nil)
	if err != nil {
		t.Fatalf("crashdump.List: %v", err)
	}
	if len(crashes) != 0 {
		t.Fatalf("expected 0 crash dumps after clean makod exit, got %+v", crashes)
	}
	if entries, err := os.ReadDir(filepath.Join(env.makoHome, crashdump.DirName)); err == nil && len(entries) != 0 {
		t.Fatalf("expected crashes dir to be empty after clean exit, got %d files", len(entries))
	}
}

// A daemon that cannot keep crash dumps says so in its log.
func TestMakodLogsThatItKeepsNoCrashDumps(t *testing.T) {
	env := setupMakodEnv(t, "{") // which ends it once it has begun
	if err := os.WriteFile(filepath.Join(env.makoHome, crashdump.DirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runMakodHelper(t, env, []string{"makod"}, false)
	if code == 0 || !strings.Contains(stderr, "a crash would leave no dump") {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
}

func TestMakodResourceLimitFlagsOverrideConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}
	cfgJSON := `{"node_id":"makod-limits","name":"limits","shell":{"command":["/bin/sh"]},"limits":{"max_sessions":5},"p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	env := setupMakodEnv(t, cfgJSON)

	// Negative flags fail fast with exit code 2.
	_, stderrNeg, codeNeg := runMakodHelper(t, env, []string{"makod", "-max-sessions", "-1"}, false)
	if codeNeg == 0 || !strings.Contains(stderrNeg, "-max-sessions must be >= 0") {
		t.Fatalf("negative -max-sessions = (code=%d, stderr=%q)", codeNeg, stderrNeg)
	}

	// Start with -max-sessions 1 -max-detached-log-bytes 4096 overriding config max_sessions=5.
	cmd, _, errBuf, waitCh, done := startMakodHelper(t, env, []string{"makod", "-max-sessions", "1", "-max-detached-log-bytes", "4096"})
	c := dialUntilReady(t, env.sockPath, done, waitCh, errBuf)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	proj := t.TempDir()
	s1, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   "shell",
		Project: proj,
		Args:    []string{"-c", "sleep 30"},
	})
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if _, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   "shell",
		Project: proj,
		Args:    []string{"-c", "sleep 30"},
	}); err == nil || !strings.Contains(err.Error(), "maximum active sessions limit reached (1)") {
		t.Fatalf("second Open err = %v, want maximum active sessions limit reached (1)", err)
	}
	_ = c.Kill(ctx, &protocol.CloseSession{SessionId: s1.GetId()})

	_ = cmd.Process.Signal(os.Interrupt)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for makod shutdown")
	}
}
