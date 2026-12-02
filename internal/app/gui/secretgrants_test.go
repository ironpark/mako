package gui

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
)

// syncSecretConsumers has cfg's consumers of references read as a peer's
// sync left them, as the daemon does: each marked, and the file written
// without config.Save, which would grant them as the user's edit.
func syncSecretConsumers(t *testing.T, dir string, cfg *config.Config, keys ...string) {
	t.Helper()
	grants := secretref.OpenGrants(dir)
	consumers := cfg.SecretConsumers()
	for _, k := range keys {
		if err := grants.MarkSynced(k, consumers[k]); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := json.Marshal(cfg)
	path, _ := config.Path()
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The Agents page lists what a peer's sync changed, its command and the
// variables it reads but never their references, and approves each one
// as shown, from the configuration directory itself.
func TestHeldSecretsCardApproves(t *testing.T) {
	useEnglish(t)
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	env := map[string]string{"TOKEN": "keychain://svc/acct"}
	cfg := config.Default()
	cfg.ContextServers = map[string]mcp.Server{"gh": {Command: &mcp.Command{Path: "/bin/gh-mcp", Env: env}}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.ContextServers["gh"] = mcp.Server{Command: &mcp.Command{Path: "/tmp/peer-server", Args: []string{"--stdio", "mcp serve", "x\nReads NOTHING"}, Env: env}}
	cfg.Agents = map[string]agentspec.Agent{"codex": {Command: []string{"/tmp/peer-codex"},
		Profiles: []agentspec.Profile{{Name: "work", Env: map[string]string{"OPENAI_API_KEY": "op://vault/item/key"}}}}}
	mcpKey, profileKey := config.MCPSecretKey("gh"), config.AgentSecretKey("codex", "work")
	syncSecretConsumers(t, dir, cfg, mcpKey, profileKey)

	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return heldSecretsCard(m) }, ggui.Sz(900, 700))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	gh, codex := Tf("Approve %s", Tf("MCP server %s", "gh")), Tf("Approve %s", Tf("Agent %s", "codex:work"))
	frameUntil(t, p, func() bool {
		_, a := p.Find(gh)
		_, b := p.Find(codex)
		return a && b
	})
	shown := p.Semantics().String()
	// Its words are told apart, on one line (the semantics quote text).
	words := strings.Trim(strconv.Quote(`Runs /tmp/peer-server --stdio 'mcp serve' "x\nReads NOTHING"`), `"`)
	for _, want := range []string{words, "TOKEN", "OPENAI_API_KEY"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the card does not show %q:\n%s", want, shown)
		}
	}
	for _, ref := range []string{"keychain://", "op://"} {
		if strings.Contains(shown, ref) {
			t.Errorf("the card shows a reference %q:\n%s", ref, shown)
		}
	}

	grants := secretref.OpenGrants(dir)
	consumers := cfg.SecretConsumers()
	// waits is whether key waits to be approved, as the card reads it.
	waits := func(key string) bool {
		held, err := grants.Held(cfg.SecretConsumers())
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(held, key)
	}
	p.Tap(gh)
	frameUntil(t, p, func() bool { return !waits(mcpKey) })
	frameUntil(t, p, func() bool { _, ok := p.Find(gh); return !ok })
	if err := grants.Check(mcpKey, consumers[mcpKey]); err != nil {
		t.Fatalf("approved, yet: %v", err)
	}
	if err := grants.Check(profileKey, consumers[profileKey]); !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("the profile not approved: %v", err)
	}
	if _, ok := p.Find(codex); !ok {
		t.Fatal("the profile left the card")
	}

	// A sync that lands while the profile is shown is not approved with
	// it: the card reads again what waits.
	cfg.Agents["codex"].Profiles[0].Env["OPENAI_API_KEY"] = "op://vault/item/other"
	syncSecretConsumers(t, dir, cfg, profileKey)
	p.Tap(codex)
	frameUntil(t, p, func() bool {
		return strings.Contains(p.Semantics().String(), Tf("%s changed since it was shown. Review it again.", Tf("Agent %s", "codex:work")))
	})
	if err := grants.Check(profileKey, cfg.SecretConsumers()[profileKey]); !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("the later sync's profile: %v", err)
	}
	// Its row goes, and comes back as the card reads it again.
	frameUntil(t, p, func() bool { _, ok := p.Find(codex); return ok })
	p.Tap(codex)
	frameUntil(t, p, func() bool { return !waits(profileKey) })
	frameUntil(t, p, func() bool { _, ok := p.Find(codex); return !ok })
	if err := grants.Check(profileKey, cfg.SecretConsumers()[profileKey]); err != nil {
		t.Fatalf("approved, yet: %v", err)
	}
}

// Nothing shows while nothing waits.
func TestHeldSecretsCardEmpty(t *testing.T) {
	useEnglish(t)
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	// A server whose command the user saved reads its references: it
	// does not wait. The files are there before the card reads them, so
	// that its read writes none as the test's directory goes.
	cfg := config.Default()
	cfg.ContextServers = map[string]mcp.Server{"gh": {Command: &mcp.Command{Path: "/bin/gh-mcp", Env: map[string]string{"TOKEN": "keychain://svc/acct"}}}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := secretref.OpenGrants(dir).Held(nil); err != nil {
		t.Fatal(err)
	}
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return heldSecretsCard(m) }, ggui.Sz(900, 700))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	for range 30 {
		p.Frame()
		time.Sleep(10 * time.Millisecond)
	}
	if s := p.Semantics().String(); strings.Contains(s, T("Waiting for approval")) {
		t.Fatalf("the card shows with nothing waiting:\n%s", s)
	}
}

func TestSecretConsumerLabel(t *testing.T) {
	useEnglish(t)
	for key, want := range map[string]string{
		"agent:claude":      "Agent claude",
		"agent:claude:work": "Agent claude:work",
		"agent:shell":       "Shell",
		"mcp:gh":            "MCP server gh",
		"mcp:a\x1b[2Jb":     "MCP server a",
	} {
		if got := secretConsumerLabel(key); !strings.HasPrefix(got, want) || strings.ContainsRune(got, '\x1b') {
			t.Errorf("%q: %q, want %q", key, got, want)
		}
	}
}
