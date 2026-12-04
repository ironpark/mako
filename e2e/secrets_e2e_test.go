//go:build unix

package e2e_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The secret reference the canary MCP server's command env names, which
// the fake op on the daemon's PATH reads as the canary.
const canaryRef = "op://e2e-vault/canary-item/password"

// TestSecretsNoPlaintext is docs/plans/secrets-plan.md's Phase 4 check against
// a real makod: a distinctive canary secret, given the two ways the plan
// adds, is never left in plain text, nor base64 or URL-encoded, in what
// the agents are handed, what the daemon logs or sends, or any file under
// the node's configuration, run, state and home folders.
//
//  1. request_secret: a front-end that takes secrets answers the agent's
//     two requests with the canary sealed to each approval's key, once
//     as the desktop does (AnswerApproval) and once through the session's
//     host (SessionAction, which makes a HostApprovalAnswered event). The
//     tool results, the host's events, the session's chat and terminal
//     hold no canary; mako-secret exec hands it to a command whose output
//     shows [REDACTED] in its place.
//  2. op:// in an MCP server's command.env: claude's run/mcp-*.json,
//     codex's -c argv and agy's mcp_config.json hold only the
//     agent-mcp-exec launcher, which hands the server the canary; the
//     configuration holds only the reference. keychain:// is left to
//     internal/secretref's tests: makod has no keychain to stand in for
//     the system's, which a test must not touch.
//
// The agents are stand-ins (testdata/secretagent) installed under the
// real agents' program names, so the daemon gives them the real drivers'
// launches; each starts the server as its driver's configuration says,
// and claude calls request_secret on mako's MCP server over HTTP.
func TestSecretsNoPlaintext(t *testing.T) {
	canary := newCanary(t)
	env := newTestEnv(t, func(o *testConfigOpts) {
		o.NodeID = "secrets-node"
		o.Name = "secrets-daemon"
	})
	fakeBin := t.TempDir()
	outDir := t.TempDir()
	projDir := t.TempDir()

	fake := filepath.Join(fakeBin, "secretagent")
	if err := buildBinary(repoRootDir, "./e2e/testdata/secretagent", fake); err != nil {
		t.Fatalf("build secretagent: %v", err)
	}
	for _, name := range []string{"claude", "codex", "agy"} {
		if err := os.Symlink(fake, filepath.Join(fakeBin, name)); err != nil {
			t.Fatal(err)
		}
	}
	// 1Password's CLI, as secretref runs it: op read --no-newline -- <ref>.
	opScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1 $2 $3 $4\" = 'read --no-newline -- %s' ]; then printf '%%s' '%s'; exit 0; fi\necho \"op: unexpected $*\" >&2\nexit 1\n", canaryRef, canary)
	if err := os.WriteFile(filepath.Join(fakeBin, "op"), []byte(opScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	agentConf := func(name string) map[string]any {
		return map[string]any{
			"command": []string{filepath.Join(fakeBin, name)},
			"enabled": true,
			"env":     map[string]string{"MAKO_E2E_OUT": outDir},
		}
	}
	patchConfig(t, env, map[string]any{
		"agents": map[string]any{"claude": agentConf("claude"), "codex": agentConf("codex"), "agy": agentConf("agy")},
		"context_servers": map[string]any{
			"canary-srv": map[string]any{"command": map[string]any{
				"path": fake,
				"args": []string{"mcp-server"},
				"env":  map[string]string{"E2E_TOKEN": canaryRef, "PLAIN": "1"},
			}},
		},
	})

	d := startDaemon(t, env)
	c := d.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	open := func(agent string) *protocol.SessionInfo {
		t.Helper()
		info, err := c.Open(ctx, &protocol.OpenSession{Agent: agent, Project: projDir, Cols: 120, Rows: 40})
		if err != nil {
			t.Fatalf("open %s: %v\nlogs:\n%s", agent, err, d.output.String())
		}
		return info
	}

	// --- 1. request_secret, answered sealed, and mako-secret exec ---
	claude := open("claude")
	sid := claude.GetId()

	var term syncBuffer
	att, err := c.AttachStream(ctx, &protocol.Attach{SessionId: sid, Replay: true})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	go func() {
		for {
			ev, err := att.Recv()
			if err != nil {
				return
			}
			switch ev.Kind {
			case protocol.EventOutput:
				_, _ = term.Write(ev.Data)
			case protocol.EventSnapshot:
				b, _ := protojson.Marshal(ev.Snapshot)
				_, _ = term.Write(b)
			}
		}
	}()

	var events syncBuffer
	subscribed := make(chan struct{})
	approvals := make(chan *protocol.Approval, 4)
	go func() {
		var once bool
		seen := map[string]bool{}
		_, _ = c.FollowSession(ctx, &protocol.SubscribeSession{
			SessionId: sid, ClientId: "e2e-secrets", ClientName: "e2e", Approvals: true, Secrets: true,
		}, nil, func(st *protocol.HostState, ev *protocol.HostEvent) {
			if ev != nil {
				b, _ := protojson.Marshal(ev)
				_, _ = events.Write(append(b, '\n'))
			} else {
				b, _ := protojson.Marshal(st)
				_, _ = events.Write(append(b, '\n'))
			}
			if !once {
				once = true
				close(subscribed)
			}
			if a := st.GetInfo().GetApproval(); a.GetKind() == protocol.ToolSecret && !seen[a.GetId()] {
				seen[a.GetId()] = true
				approvals <- proto.CloneOf(a)
			}
		})
	}()
	select {
	case <-subscribed:
	case <-ctx.Done():
		t.Fatalf("no host state for the session\nlogs:\n%s", d.output.String())
	}
	// The window watches: the agent may ask.
	if err := os.WriteFile(filepath.Join(outDir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// The agent asks twice: the first is answered as the desktop answers,
	// the second through the session's host, as AHP's bridge does.
	for i := 1; i <= 2; i++ {
		var a *protocol.Approval
		select {
		case a = <-approvals:
		case <-time.After(30 * time.Second):
			t.Fatalf("the agent asked for no secret #%d\nagent: %s\nlogs:\n%s", i, readOut(outDir, "claude-error.txt"), d.output.String())
		}
		if a.GetTool() != "request_secret" || len(a.GetSecretPub()) == 0 {
			t.Fatalf("approval %v", a)
		}
		sealed, err := secretseal.Seal(a.GetSecretPub(), sid, a.GetId(), []byte(canary))
		if err != nil {
			t.Fatal(err)
		}
		answer := &protocol.AnswerApproval{SessionId: sid, ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Secret: sealed}
		if i == 1 {
			_, err = c.AnswerApproval(ctx, answer)
		} else {
			_, err = c.SessionAction(ctx, &protocol.SessionAction{
				SessionId: sid, ClientId: "e2e-secrets", ClientSeq: 1,
				Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: answer},
			})
		}
		if err != nil {
			t.Fatalf("answer approval #%d: %v", i, err)
		}
	}
	waitOut(t, d, outDir, "claude")

	for i := 1; i <= 2; i++ {
		name := fmt.Sprintf("claude-tool-result-%d.json", i)
		var result struct {
			StructuredContent struct {
				ID string `json:"id"`
			} `json:"structuredContent"`
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal([]byte(readOut(outDir, name)), &result); err != nil || result.IsError || !strings.HasPrefix(result.StructuredContent.ID, "sec_") {
			t.Fatalf("request_secret result %s (%v)", readOut(outDir, name), err)
		}
	}
	execOut := readOut(outDir, "claude-exec.txt")
	for _, want := range []string{"raw: [REDACTED]", "b64: [REDACTED]", "url: [REDACTED]", "stderr: [REDACTED]"} {
		if strings.Count(execOut, want) != 2 {
			t.Errorf("mako-secret exec output lacks %q:\n%s", want, execOut)
		}
	}
	// What the command was handed is the canary, not a value of another
	// kind that the mask would hide as well.
	sum := sha256.Sum256([]byte(canary))
	for i := 1; i <= 2; i++ {
		var echoed struct {
			SHA256 string `json:"sha256"`
		}
		name := fmt.Sprintf("echo-%d.json", i)
		if err := json.Unmarshal([]byte(readOut(outDir, name)), &echoed); err != nil || echoed.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("mako-secret exec #%d did not hand the command the secret given (%v): %s", i, err, readOut(outDir, name))
		}
	}
	waitFor(t, 10*time.Second, "the terminal to show the masked output", func() bool {
		return strings.Contains(term.String(), "raw: [REDACTED]")
	})
	waitFor(t, 5*time.Second, "the host's HostApprovalAnswered event", func() bool {
		return strings.Contains(events.String(), `"approvalAnswered"`)
	})

	// --- 2. op:// in an MCP server's command.env, through each driver ---
	codexInfo := open("codex")
	agyInfo := open("agy")
	waitOut(t, d, outDir, "codex")
	waitOut(t, d, outDir, "agy")

	for _, agent := range []string{"claude", "codex", "agy"} {
		var server struct {
			SHA256 string `json:"sha256"`
		}
		if err := json.Unmarshal([]byte(readOut(outDir, agent+"-server.json")), &server); err != nil || server.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: the canary server was not given the secret its reference names (%v): %s", agent, err, readOut(outDir, agent+"-server.json"))
		}
		var servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		}
		if err := json.Unmarshal([]byte(readOut(outDir, agent+"-servers.json")), &servers); err != nil {
			t.Fatalf("%s: servers given: %v", agent, err)
		}
		srv := servers["canary-srv"]
		base := filepath.Base(srv.Command)
		if (base != "makod" && base != "mako-core" && !strings.HasPrefix(base, "mako-core-")) || len(srv.Args) != 3 || srv.Args[0] != "agent-mcp-exec" || srv.Args[2] != "canary-srv" {
			t.Errorf("%s: canary-srv is given as %q %q, not the agent-mcp-exec launcher", agent, srv.Command, srv.Args)
		}
		if _, leaked := srv.Env["E2E_TOKEN"]; leaked {
			t.Errorf("%s: canary-srv's env is handed on: %v", agent, srv.Env)
		}
	}

	// What each driver hands its agent, read where the agent reads it.
	var claudeArgv []string
	if err := json.Unmarshal([]byte(readOut(outDir, "claude-argv.json")), &claudeArgv); err != nil {
		t.Fatal(err)
	}
	var mcpConfig string
	for _, arg := range claudeArgv {
		if p, ok := strings.CutPrefix(arg, "--mcp-config="); ok {
			mcpConfig = p
		}
	}
	handed := map[string]string{
		"claude --mcp-config":  readFile(t, mcpConfig),
		"claude argv":          readOut(outDir, "claude-argv.json"),
		"codex argv":           readOut(outDir, "codex-argv.json"),
		"agy argv":             readOut(outDir, "agy-argv.json"),
		"agy mcp_config.json":  readFile(t, filepath.Join(env.home, ".gemini", "config", "mcp_config.json")),
		"claude env":           readOut(outDir, "claude-env.json"),
		"codex env":            readOut(outDir, "codex-env.json"),
		"agy env":              readOut(outDir, "agy-env.json"),
		"request_secret #1":    readOut(outDir, "claude-tool-result-1.json"),
		"request_secret #2":    readOut(outDir, "claude-tool-result-2.json"),
		"mako-secret exec":     execOut,
		"claude servers given": readOut(outDir, "claude-servers.json"),
	}
	for what, text := range handed {
		if form := leakedForm(text, canary); form != "" {
			t.Errorf("%s holds the canary (%s):\n%s", what, form, text)
		}
		if strings.Contains(text, canaryRef) {
			t.Errorf("%s holds the secret reference unread:\n%s", what, text)
		}
	}
	if !strings.Contains(handed["codex argv"], `mcp_servers.canary-srv.args=[\"agent-mcp-exec\"`) {
		t.Errorf("codex is not given the launcher on its command line:\n%s", handed["codex argv"])
	}

	cfg := readFile(t, filepath.Join(env.makoHome, "config.json"))
	if !strings.Contains(cfg, canaryRef) {
		t.Errorf("config.json lost the reference:\n%s", cfg)
	}

	// What a front-end reads of the session.
	chat, err := c.ReadChat(ctx, &protocol.ReadChat{SessionId: sid})
	if err != nil {
		t.Fatalf("read the session's chat: %v", err)
	}
	if b, _ := protojson.Marshal(chat); leakedForm(string(b), canary) != "" {
		t.Errorf("the session's chat holds the canary (%s)", leakedForm(string(b), canary))
	}
	sessions, err := c.ListSessions(ctx, &protocol.ListSessions{Approvals: true, Secrets: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		b, _ := protojson.Marshal(s)
		if form := leakedForm(string(b), canary); form != "" {
			t.Errorf("session %s's info holds the canary (%s)", s.GetId(), form)
		}
	}

	for _, id := range []string{sid, codexInfo.GetId(), agyInfo.GetId()} {
		if err := c.Kill(ctx, &protocol.CloseSession{SessionId: id}); err != nil {
			t.Errorf("close %s: %v", id, err)
		}
	}
	cancel()
	_ = att.Close()
	d.stop(t)

	if mcpConfig != "" {
		if _, err := os.Stat(mcpConfig); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("claude's MCP configuration %s outlived its session (%v)", mcpConfig, err)
		}
	}
	for what, text := range map[string]string{
		"the daemon's log":     d.output.String(),
		"the host's events":    events.String(),
		"the session terminal": term.String(),
	} {
		if form := leakedForm(text, canary); form != "" {
			t.Errorf("%s holds the canary (%s)", what, form)
		}
	}
	for _, dir := range []string{env.makoHome, env.home, env.tmpDir, projDir, outDir} {
		scanTree(t, dir, canary)
	}
}

// newCanary is a secret no file holds by chance, with characters that
// base64, URL and JSON encodings each write their own way.
func newCanary(t *testing.T) string {
	t.Helper()
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "mkcanary-" + hex.EncodeToString(b[:]) + "/+=&<x"
}

// canaryForms are the ways the canary may be written down: as it is,
// and encoded.
func canaryForms(canary string) map[string]string {
	j, _ := json.Marshal(canary)
	forms := map[string]string{
		"plain":         canary,
		"json":          strings.Trim(string(j), `"`),
		"base64":        base64.StdEncoding.EncodeToString([]byte(canary)),
		"base64 raw":    base64.RawStdEncoding.EncodeToString([]byte(canary)),
		"base64url":     base64.URLEncoding.EncodeToString([]byte(canary)),
		"base64url raw": base64.RawURLEncoding.EncodeToString([]byte(canary)),
		"query escape":  url.QueryEscape(canary),
		"path escape":   url.PathEscape(canary),
		"hex":           hex.EncodeToString([]byte(canary)),
	}
	// The canary's random part alone, in case a form not listed wraps it.
	forms["random part"] = strings.TrimSuffix(strings.TrimPrefix(canary, "mkcanary-"), "/+=&<x")
	return forms
}

// leakedForm is the name of the first form of canary text holds, "" for
// none.
func leakedForm(text, canary string) string {
	forms := canaryForms(canary)
	for _, name := range slices.Sorted(maps.Keys(forms)) {
		if strings.Contains(text, forms[name]) {
			return name
		}
	}
	return ""
}

// scanTree fails t for every regular file under dir that holds the
// canary in any form.
func scanTree(t *testing.T, dir, canary string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, de fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				return nil
			}
			return err
		}
		if !de.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		if form := leakedForm(string(b), canary); form != "" {
			t.Errorf("%s holds the canary (%s)", path, form)
		}
		return nil
	})
	if err != nil {
		t.Errorf("scan %s: %v", dir, err)
	}
}

// patchConfig sets top-level keys of env's config.json.
func patchConfig(t *testing.T, env *testEnv, set map[string]any) {
	t.Helper()
	path := filepath.Join(env.makoHome, "config.json")
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(readFile(t, path)), &cfg); err != nil {
		t.Fatal(err)
	}
	maps.Copy(cfg, set)
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitOut waits for the stand-in agent to be done, failing with what it
// said went wrong.
func waitOut(t *testing.T, d *daemonHandle, outDir, agent string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(outDir, agent+"-done")); err == nil {
			if msg := readOut(outDir, agent+"-error.txt"); msg != "" {
				t.Fatalf("%s: %s\nlogs:\n%s", agent, msg, d.output.String())
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("%s never finished\nlogs:\n%s", agent, d.output.String())
}

func waitFor(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func readOut(outDir, name string) string {
	b, _ := os.ReadFile(filepath.Join(outDir, name))
	return string(b)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}
