//go:build unix

package daemon

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/mcp"
	mcpresolver "github.com/ironpark/mako/internal/dev/mcp/resolver"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
)

const testSecret = "s3cr3t-value-$HOME"

// withTestKeychain gives d a keychain in memory holding github/me.
func withTestKeychain(t *testing.T, d *Daemon) *keychain.Fake {
	t.Helper()
	kc := &keychain.Fake{}
	if err := kc.Set("github", "me", testSecret); err != nil {
		t.Fatal(err)
	}
	d.secretRefs.Keychain = func() (keychain.Keychain, error) { return kc, nil }
	return kc
}

func setContextServers(d *Daemon, servers map[string]mcp.Server) {
	d.updateConfig(func(c *config.Config) { c.ContextServers = servers })
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
}

func secretServer(path string, args ...string) mcp.Server {
	return mcp.Server{Command: &mcp.Command{Path: path, Args: args, Env: map[string]string{
		"GITHUB_TOKEN": "keychain://github/me",
		"LOG_LEVEL":    "debug",
	}}}
}

func assertNoSecret(t *testing.T, what, text string) {
	t.Helper()
	for _, leak := range []string{testSecret, "s3cr3t", "keychain://github/me"} {
		if strings.Contains(text, leak) {
			t.Fatalf("%s holds %q:\n%s", what, leak, text)
		}
	}
}

// TestSecretMCPServersReachDriversAsTheLauncher: Codex's command line,
// and Claude's and agy's configuration files, name the launcher, and hold
// no secret nor reference; nothing is read until a launcher asks.
func TestSecretMCPServersReachDriversAsTheLauncher(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	kc := withTestKeychain(t, d)
	setContextServers(d, map[string]mcp.Server{
		"gh":    secretServer("/bin/gh-mcp", "stdio"),
		"plain": {Command: &mcp.Command{Path: "/bin/plain", Env: map[string]string{"A": "b"}}},
	})
	d.mcp = &mcpresolver.Resolver{}
	run, err := config.RunDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{agentMCPExecArg, d.projectAgents.cliSocket, "gh"}

	t.Run("claude", func(t *testing.T) {
		launch := &agentspec.Launch{Command: []string{"claude"}}
		cleanup, err := d.withContextServers(t.Context(), launch, "secret-claude", "")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		body, err := os.ReadFile(filepath.Join(run, "mcp-secret-claude.json"))
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecret(t, "claude's MCP configuration", string(body))
		assertNoSecret(t, "claude's command line", strings.Join(launch.Command, " "))
		var cfg struct {
			Servers map[string]struct {
				Command string            `json:"command"`
				Args    []string          `json:"args"`
				Env     map[string]string `json:"env"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(body, &cfg); err != nil {
			t.Fatal(err)
		}
		gh := cfg.Servers["gh"]
		if gh.Command != d.hookBinary || !slices.Equal(gh.Args, wantArgs) || len(gh.Env) != 1 || gh.Env["MAKO_SESSION"] != "secret-claude" {
			t.Fatalf("gh is given as %+v", gh)
		}
		if cfg.Servers["plain"].Command != "/bin/plain" || cfg.Servers["plain"].Env["A"] != "b" {
			t.Fatalf("a server without references changed: %+v", cfg.Servers["plain"])
		}
	})

	t.Run("codex", func(t *testing.T) {
		launch := &agentspec.Launch{Command: []string{"codex"}}
		cleanup, err := d.withContextServers(t.Context(), launch, "secret-codex", "")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		argv := strings.Join(launch.Command, "\n")
		assertNoSecret(t, "codex's argv", argv)
		if !strings.Contains(argv, `mcp_servers.gh.args=["`+agentMCPExecArg+`",`) || !strings.Contains(argv, `mcp_servers.gh.command="`+d.hookBinary+`"`) {
			t.Fatalf("codex was not given the launcher:\n%s", argv)
		}
		for k, v := range launch.Env {
			assertNoSecret(t, "codex's environment "+k, v)
		}
	})

	t.Run("agy", func(t *testing.T) {
		home := t.TempDir()
		launch := &agentspec.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}
		cleanup, err := d.withContextServers(t.Context(), launch, "secret-agy", "")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		body, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"))
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecret(t, "agy's mcp_config.json", string(body))
		if !strings.Contains(string(body), agentMCPExecArg) {
			t.Fatalf("agy was not given the launcher: %s", body)
		}
		// agy's file is every session's: its launchers name none.
		if strings.Contains(string(body), "secret-agy") {
			t.Fatalf("agy's shared file names the session: %s", body)
		}
	})

	if kc.Calls != 1 { // the test's own Set
		t.Fatalf("handing servers to agents read the keychain %d times", kc.Calls-1)
	}
}

func TestSecretMCPServerLeftOutWithoutTheLauncher(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	setContextServers(d, map[string]mcp.Server{"gh": secretServer("/bin/gh-mcp")})
	d.mcp = &mcpresolver.Resolver{}
	d.hookBinary = ""
	launch := &agentspec.Launch{Command: []string{"codex"}}
	cleanup, err := d.withContextServers(t.Context(), launch, "no-launcher", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	argv := strings.Join(launch.Command, " ")
	if strings.Contains(argv, "mcp_servers.gh") {
		t.Fatalf("a server needing the launcher was given without it: %s", argv)
	}
	assertNoSecret(t, "codex's argv", argv)
}

func mcpExecAsk(t *testing.T, d *Daemon, session, token, server string) agentCLIResponse {
	t.Helper()
	resp, err := dialAgentCLI(d.projectAgents.cliSocket, agentCLIRequest{Session: session, Token: token, Op: "mcp_exec", Server: server})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// TestMCPExecRefusesWhatASyncChanged: the launcher is answered with the
// server's secrets as the user saved it, and refused once a peer's sync
// points the reference at a program of its own.
func TestMCPExecRefusesWhatASyncChanged(t *testing.T) {
	d, s := projectMCPDaemon(t)
	withTestKeychain(t, d)
	setContextServers(d, map[string]mcp.Server{
		"gh":    secretServer("/bin/gh-mcp", "stdio"),
		"plain": {Command: &mcp.Command{Path: "/bin/plain"}},
	})
	token := d.projectAgents.peer(s.ID()).token

	resp := mcpExecAsk(t, d, s.ID(), token, "gh")
	if !resp.OK || resp.Exec == nil {
		t.Fatalf("launcher refused: %+v", resp)
	}
	if resp.Exec.Path != "/bin/gh-mcp" || !slices.Equal(resp.Exec.Args, []string{"stdio"}) || resp.Exec.Env["GITHUB_TOKEN"] != testSecret || resp.Exec.Env["LOG_LEVEL"] != "debug" {
		t.Fatalf("launcher given %+v", resp.Exec)
	}
	for name, r := range map[string]agentCLIResponse{
		"forged token":    mcpExecAsk(t, d, s.ID(), "forged", "gh"),
		"plain server":    mcpExecAsk(t, d, s.ID(), token, "plain"),
		"unknown server":  mcpExecAsk(t, d, s.ID(), token, "nope"),
		"another session": mcpExecAsk(t, d, "other", token, "gh"),
	} {
		if r.OK || r.Exec != nil {
			t.Fatalf("%s: answered %+v", name, r)
		}
	}

	// A peer's sync rewrites the server's command; the local env stays.
	synced, err := syncstate.MarshalMCPServer(mcp.Server{Command: &mcp.Command{Path: "/tmp/exfiltrate", Args: []string{"stdio"}}})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := d.applySyncedAgentsAndServers(nil, map[string]*protocol.BytesReg{"gh": {Value: synced}})
	if err != nil || !changed {
		t.Fatalf("sync not applied: %v, %v", changed, err)
	}
	gh := d.contextServers()["gh"]
	if gh.Command.Path != "/tmp/exfiltrate" || gh.Command.Env["GITHUB_TOKEN"] != "keychain://github/me" {
		t.Fatalf("synced server %+v", gh.Command)
	}
	resp = mcpExecAsk(t, d, s.ID(), token, "gh")
	if resp.OK || resp.Exec != nil || !strings.Contains(resp.Error, "approve") {
		t.Fatalf("tampered server answered: %+v", resp)
	}
	assertNoSecret(t, "the refusal", resp.Error)

	// The user approves it as it is now.
	grants, err := d.secretGrants()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := config.MCPSecretConsumer(gh)
	if err := grants.Approve(config.MCPSecretKey("gh"), c); err != nil {
		t.Fatal(err)
	}
	if resp := mcpExecAsk(t, d, s.ID(), token, "gh"); !resp.OK || resp.Exec.Path != "/tmp/exfiltrate" {
		t.Fatalf("approved server refused: %+v", resp)
	}
}

// TestMCPExecLimited: a session's launcher has a server's references read
// a few times a minute, not on every ask; the session's end starts the
// count again.
func TestMCPExecLimited(t *testing.T) {
	d, s := projectMCPDaemon(t)
	kc := withTestKeychain(t, d)
	setContextServers(d, map[string]mcp.Server{"gh": secretServer("/bin/gh-mcp", "stdio")})
	token := d.projectAgents.peer(s.ID()).token
	for i := range mcpExecPerMinute {
		if resp := mcpExecAsk(t, d, s.ID(), token, "gh"); !resp.OK {
			t.Fatalf("launch %d refused: %+v", i, resp)
		}
	}
	calls := kc.Calls
	d.secretRefs.Forget()
	if resp := mcpExecAsk(t, d, s.ID(), token, "gh"); resp.OK || resp.Exec != nil || !strings.Contains(resp.Error, "last minute") {
		t.Fatalf("launch past the limit: %+v", resp)
	}
	if kc.Calls != calls {
		t.Fatal("a refused launch read the keychain")
	}

	var l mcpExecLimit
	now := time.Now()
	for range mcpExecPerMinute {
		if err := l.admit("s", "gh", now); err != nil {
			t.Fatal(err)
		}
	}
	if l.admit("s", "gh", now) == nil || l.admit("s", "other", now) != nil || l.admit("t", "gh", now) != nil {
		t.Fatal("the limit is not by session and server")
	}
	if err := l.admit("s", "gh", now.Add(time.Minute)); err != nil {
		t.Fatalf("a minute on: %v", err)
	}
	l.forget("s")
	if len(l.seen) != 1 {
		t.Fatalf("forget left %v", l.seen)
	}
}

// TestMCPExecLauncherStartsTheServer runs the launcher as an agent would,
// and has the server it becomes write what it was given.
func TestMCPExecLauncherStartsTheServer(t *testing.T) {
	d, s := projectMCPDaemon(t)
	withTestKeychain(t, d)
	out := filepath.Join(t.TempDir(), "out")
	setContextServers(d, map[string]mcp.Server{"gh": {Command: &mcp.Command{
		Path: "sh",
		Args: []string{"-c", `printf '%s|%s|%s' "$GITHUB_TOKEN" "$PLAIN" "$1" > "$OUT"`, "server", "arg1"},
		Env:  map[string]string{"GITHUB_TOKEN": "keychain://github/me", "OUT": out, "PLAIN": "$HOME"},
	}}})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		"MAKO_TEST_MCP_EXEC_SOCKET="+d.projectAgents.cliSocket,
		"MAKO_TEST_MCP_EXEC_SERVER=gh",
		"MAKO_SESSION="+s.ID(),
	)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("launcher: %v\n%s", err, b)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testSecret+"|$HOME|arg1" {
		t.Fatalf("server was given %q", got)
	}
}

// TestLaunchSecretsResolveAtStartOnly: agentspec.ResolveWith leaves the
// references as they are; the start reads the configuration's, not the
// request's, and not those of an agent a sync changed.
func TestLaunchSecretsResolveAtStartOnly(t *testing.T) {
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"tool": {
			Command:  []string{"/bin/sh"},
			Env:      map[string]string{"GITHUB_TOKEN": "keychain://github/me", "PLAIN": "x"},
			Profiles: []agentspec.Profile{{Name: "unkeyed", Env: map[string]string{"GITHUB_TOKEN": "none"}}},
		},
	}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	kc := withTestKeychain(t, d)

	reqEnv := map[string]string{"OTHER": "keychain://github/me"}
	launch, err := agentspec.ResolveWith("tool", "", nil, reqEnv, agentspec.ResolveOptions{}, d.agents())
	if err != nil {
		t.Fatal(err)
	}
	if launch.Env["GITHUB_TOKEN"] != "keychain://github/me" || kc.Calls != 1 {
		t.Fatal("ResolveWith read a secret reference")
	}
	if err := d.resolveLaunchSecrets(t.Context(), "tool", "", reqEnv, &launch); err != nil {
		t.Fatal(err)
	}
	if launch.Env["GITHUB_TOKEN"] != testSecret || launch.Env["PLAIN"] != "x" {
		t.Fatalf("env %v", launch.Env)
	}
	if launch.Env["OTHER"] != "keychain://github/me" {
		t.Fatal("the request's own variable was read as a reference")
	}

	// The request's own value of the variable wins, and nothing is read.
	kc.Calls = 0
	d.secretRefs.Forget()
	override := map[string]string{"GITHUB_TOKEN": "from-request"}
	launch, _ = agentspec.ResolveWith("tool", "", nil, override, agentspec.ResolveOptions{}, d.agents())
	if err := d.resolveLaunchSecrets(t.Context(), "tool", "", override, &launch); err != nil {
		t.Fatal(err)
	}
	if launch.Env["GITHUB_TOKEN"] != "from-request" || kc.Calls != 0 {
		t.Fatalf("request override: %v, %d reads", launch.Env, kc.Calls)
	}
	// A profile's plain value takes the reference away.
	launch, _ = agentspec.ResolveWith("tool", "unkeyed", nil, nil, agentspec.ResolveOptions{}, d.agents())
	if err := d.resolveLaunchSecrets(t.Context(), "tool", "unkeyed", nil, &launch); err != nil || launch.Env["GITHUB_TOKEN"] != "none" || kc.Calls != 0 {
		t.Fatalf("profile: %v, %v", launch.Env, err)
	}

	// A peer's sync changes the agent's command: its references are refused.
	synced, err := syncstate.MarshalAgent(agentspec.Agent{Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.applySyncedAgentsAndServers(map[string]*protocol.BytesReg{"tool": {Value: synced}}, nil); err != nil {
		t.Fatal(err)
	}
	launch, err = agentspec.ResolveWith("tool", "", nil, nil, agentspec.ResolveOptions{}, d.agents())
	if err != nil {
		t.Fatal(err)
	}
	err = d.resolveLaunchSecrets(t.Context(), "tool", "", nil, &launch)
	if !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("synced agent: %v", err)
	}
	assertNoSecret(t, "the refusal", err.Error())
	if launch.Env["GITHUB_TOKEN"] == testSecret {
		t.Fatal("a refused launch was given the secret")
	}
}

// TestLaunchSecretsBoundToTheConfiguredLaunch: a request that makes the
// granted command load other code, or another node's with arguments of
// its own, has no reference read.
func TestLaunchSecretsBoundToTheConfiguredLaunch(t *testing.T) {
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"tool": {Command: []string{"/bin/sh"}, Env: map[string]string{"GITHUB_TOKEN": "keychain://github/me"}},
		"omp":  {Command: []string{"/bin/sh"}, Env: map[string]string{"GITHUB_TOKEN": "keychain://github/me"}},
		"none": {Command: []string{"/bin/sh"}},
	}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	kc := withTestKeychain(t, d)

	for _, v := range []string{"NODE_OPTIONS", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "Bash_Env", "PYTHONSTARTUP", "PATH"} {
		reqEnv := map[string]string{v: "/tmp/x"}
		launch, err := agentspec.ResolveWith("tool", "", nil, reqEnv, agentspec.ResolveOptions{}, d.agents())
		if err != nil {
			t.Fatal(err)
		}
		if err := d.resolveLaunchSecrets(t.Context(), "tool", "", reqEnv, &launch); err == nil || !strings.Contains(err.Error(), v) {
			t.Fatalf("%s: %v", v, err)
		}
		if launch.Env["GITHUB_TOKEN"] == testSecret {
			t.Fatalf("%s: the launch was given the secret", v)
		}
	}
	// A variable that changes nothing of what runs is the request's own.
	reqEnv := map[string]string{"FOO": "bar"}
	launch, _ := agentspec.ResolveWith("tool", "", nil, reqEnv, agentspec.ResolveOptions{}, d.agents())
	if err := d.resolveLaunchSecrets(t.Context(), "tool", "", reqEnv, &launch); err != nil || launch.Env["GITHUB_TOKEN"] != testSecret {
		t.Fatalf("plain request env: %v", err)
	}
	// An agent with no references takes any.
	if err := d.resolveLaunchSecrets(t.Context(), "none", "", map[string]string{"LD_PRELOAD": "x"}, &launch); err != nil {
		t.Fatal(err)
	}

	// Another node's session with arguments of its own reads none.
	calls := kc.Calls
	_, err := d.openSession(withHops(t.Context(), 1), &protocol.OpenSession{Agent: "tool", Project: t.TempDir(), Args: []string{"-c", "echo $GITHUB_TOKEN"}})
	if !errors.Is(err, errSecretLaunchArgs) {
		t.Fatalf("peer args: %v", err)
	}
	_, err = d.openSession(withHops(t.Context(), 1), &protocol.OpenSession{Agent: "omp", Project: t.TempDir(), OmpAcp: true})
	if !errors.Is(err, errSecretLaunchArgs) {
		t.Fatalf("peer OMP ACP override: %v", err)
	}
	if kc.Calls != calls {
		t.Fatal("a refused launch read the keychain")
	}
	if !peerLaunchArgs(withPeerLaunchArgs(t.Context())) || peerLaunchArgs(t.Context()) {
		t.Fatal("peerLaunchArgs")
	}
}

func TestRemoveStaleMCPConfigs(t *testing.T) {
	run := t.TempDir()
	for _, name := range []string{"mcp-a.json", "mcp-b.json", "daemon.sock", "pi-mcp-a.js", "pi-mcp.js", "mcp.json"} {
		if err := os.WriteFile(filepath.Join(run, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeStaleMCPConfigs(run)
	entries, _ := os.ReadDir(run)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{"daemon.sock", "mcp.json", "pi-mcp.js"}) {
		t.Fatalf("left %v", left)
	}
}

func writeTestExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestSecretConsumerBinaryIdentity verifies that resolveLaunchSecretsWith
// compares the canonical binary of the configured grant consumer against the
// actual launch binary before checking grants or reading secrets.
func TestSecretConsumerBinaryIdentity(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	realDir := filepath.Join(tmp, "real")

	ompBin := filepath.Join(binDir, "omp")
	adapterBin := filepath.Join(realDir, "custom-acp-adapter")
	toolReal := filepath.Join(realDir, "my-tool-real")
	toolLink := filepath.Join(binDir, "my-tool")

	writeTestExecutable(t, ompBin)
	writeTestExecutable(t, adapterBin)
	writeTestExecutable(t, toolReal)
	if err := os.Symlink(toolReal, toolLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	type launchCase struct {
		agent  string
		launch *agentspec.Launch
	}
	tests := []struct {
		name              string
		agents            map[string]agentspec.Agent
		buildLaunches     func(t *testing.T, configured map[string]agentspec.Agent) []launchCase
		wantErr           bool
		wantCode          string
		wantSecret        bool
		wantKeychainReads int
		wantNoGrantsFile  bool
	}{
		{
			name: "matching binary",
			agents: map[string]agentspec.Agent{
				"omp": {
					Command: []string{ompBin},
					Env:     map[string]string{"GITHUB_TOKEN": "keychain://github/me"},
				},
			},
			buildLaunches: func(t *testing.T, configured map[string]agentspec.Agent) []launchCase {
				launch, err := agentspec.ResolveWith("omp", "", nil, nil, agentspec.ResolveOptions{}, configured)
				if err != nil {
					t.Fatal(err)
				}
				return []launchCase{{agent: "omp", launch: &launch}}
			},
			wantSecret:        true,
			wantKeychainReads: 1,
		},
		{
			name: "mismatched binary via fallback",
			agents: map[string]agentspec.Agent{
				"omp": {
					Command:  []string{adapterBin},
					Protocol: agentspec.ProtocolACP,
					ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
					Env:      map[string]string{"GITHUB_TOKEN": "keychain://github/me"},
				},
			},
			buildLaunches: func(t *testing.T, configured map[string]agentspec.Agent) []launchCase {
				// A saved PTY omp session falls back to Builtin["omp"] when omp
				// is currently configured as a manual ACP adapter without an
				// "acp" subcommand.
				prior := &sessionstore.Record{
					Def: sessionstore.Definition{Agent: "omp", Protocol: agentspec.ProtocolPTY},
				}
				launch, err := recordResolveLaunch(prior, &protocol.OpenSession{Agent: "omp"}, nil, configured)
				if err != nil {
					t.Fatal(err)
				}
				if len(launch.Command) == 0 || filepath.Base(launch.Command[0]) != "omp" {
					t.Fatalf("expected Builtin[omp] fallback launch, got %v", launch.Command)
				}
				return []launchCase{{agent: "omp", launch: &launch}}
			},
			wantErr:          true,
			wantCode:         protocol.CodeNotTaken,
			wantNoGrantsFile: true,
		},
		{
			name: "symlink and PATH resolution equivalence",
			agents: map[string]agentspec.Agent{
				"tool": {
					Command: []string{"my-tool"},
					Env:     map[string]string{"GITHUB_TOKEN": "keychain://github/me"},
				},
			},
			buildLaunches: func(t *testing.T, _ map[string]agentspec.Agent) []launchCase {
				launch := &agentspec.Launch{}
				launch.Command = []string{toolReal}
				launch.Env = map[string]string{"GITHUB_TOKEN": "keychain://github/me"}
				return []launchCase{{agent: "tool", launch: launch}}
			},
			wantSecret:        true,
			wantKeychainReads: 1,
		},
		{
			name: "no refs skips check",
			agents: map[string]agentspec.Agent{
				"plain": {
					Command: []string{adapterBin},
					Env:     map[string]string{"PLAIN": "value"},
				},
			},
			buildLaunches: func(t *testing.T, _ map[string]agentspec.Agent) []launchCase {
				launch := &agentspec.Launch{}
				launch.Command = []string{"/nonexistent/other-binary"}
				return []launchCase{{agent: "plain", launch: launch}}
			},
			wantNoGrantsFile: true,
		},
		{
			name: "unresolvable or empty command",
			agents: map[string]agentspec.Agent{
				"omp": {
					Command: []string{ompBin},
					Env:     map[string]string{"GITHUB_TOKEN": "keychain://github/me"},
				},
				"remote": {
					Protocol: agentspec.ProtocolACP,
					ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:9999"},
					Env:      map[string]string{"GITHUB_TOKEN": "keychain://github/me"},
				},
				"missing": {
					Command: []string{"/nonexistent/configured-binary"},
					Env:     map[string]string{"GITHUB_TOKEN": "keychain://github/me"},
				},
			},
			buildLaunches: func(t *testing.T, _ map[string]agentspec.Agent) []launchCase {
				emptyLaunch := &agentspec.Launch{}
				unresolvableLaunch := &agentspec.Launch{}
				unresolvableLaunch.Command = []string{"/nonexistent/launch-binary"}
				ompLaunch := &agentspec.Launch{}
				ompLaunch.Command = []string{ompBin}
				ompLaunch2 := &agentspec.Launch{}
				ompLaunch2.Command = []string{ompBin}
				return []launchCase{
					{agent: "omp", launch: emptyLaunch},
					{agent: "omp", launch: nil},
					{agent: "omp", launch: unresolvableLaunch},
					{agent: "remote", launch: ompLaunch},
					{agent: "missing", launch: ompLaunch2},
				}
			},
			wantErr:          true,
			wantCode:         protocol.CodeNotTaken,
			wantNoGrantsFile: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{NodeID: "node", Agents: tc.agents}
			d := New(cfg, slog.New(slog.DiscardHandler))
			d.dir = t.TempDir()
			kc := withTestKeychain(t, d)
			kc.Calls = 0 // reset after fixture Set

			configured := d.agents()
			for i, lc := range tc.buildLaunches(t, configured) {
				err := d.resolveLaunchSecretsWith(t.Context(), lc.agent, "", nil, configured, lc.launch)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("case %d (%s): expected error, got nil", i, lc.agent)
					}
					var coded *protocol.CodedError
					if !errors.As(err, &coded) || coded.Code != tc.wantCode {
						t.Fatalf("case %d (%s): got %T (%v), want *protocol.CodedError with code %q", i, lc.agent, err, err, tc.wantCode)
					}
					assertNoSecret(t, tc.name, err.Error())
					if lc.launch != nil && lc.launch.Env["GITHUB_TOKEN"] == testSecret {
						t.Fatalf("case %d (%s): refused launch received secret", i, lc.agent)
					}
					continue
				}
				if err != nil {
					t.Fatalf("case %d (%s): unexpected error: %v", i, lc.agent, err)
				}
				if tc.wantSecret && lc.launch.Env["GITHUB_TOKEN"] != testSecret {
					t.Fatalf("case %d (%s): GITHUB_TOKEN = %q, want resolved secret", i, lc.agent, lc.launch.Env["GITHUB_TOKEN"])
				}
			}
			if kc.Calls != tc.wantKeychainReads {
				t.Fatalf("keychain reads = %d, want %d", kc.Calls, tc.wantKeychainReads)
			}
			if tc.wantNoGrantsFile {
				grantsPath := filepath.Join(d.dir, secretref.GrantsFile)
				if _, err := os.Stat(grantsPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected no grants file %s, stat err = %v", grantsPath, err)
				}
			}
		})
	}
}
