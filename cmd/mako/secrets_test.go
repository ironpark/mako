package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
)

func testSecretsEnv(t *testing.T, kc keychain.Keychain, stdin string) (secretsEnv, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	return secretsEnv{
		keychain: func() (keychain.Keychain, error) { return kc, nil },
		dir:      t.TempDir(),
		in:       strings.NewReader(stdin),
		out:      &out,
		err:      &out,
	}, &out
}

func TestSecretsSetListRm(t *testing.T) {
	t.Parallel()
	kc := &keychain.Fake{}
	env, out := testSecretsEnv(t, kc, "pa$$ word\n")
	if err := secretsCmd(env, []string{"set", "github", "me/work"}); err != nil {
		t.Fatal(err)
	}
	if v, err := kc.Get("github", "me/work"); err != nil || v != "pa$$ word" {
		t.Fatalf("stored %q, %v", v, err)
	}
	if !strings.Contains(out.String(), "keychain://github/me%2Fwork") {
		t.Fatalf("set printed %q", out)
	}
	if strings.Contains(out.String(), "pa$$") {
		t.Fatal("set printed the secret")
	}

	out.Reset()
	if err := secretsCmd(env, []string{"list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "github") || !strings.Contains(out.String(), "keychain://github/me%2Fwork") || strings.Contains(out.String(), "pa$$") {
		t.Fatalf("list printed %q", out)
	}

	if err := secretsCmd(env, []string{"rm", "github", "me/work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.Get("github", "me/work"); !errors.Is(err, keychain.ErrNotFound) {
		t.Fatal("rm left the secret")
	}
	out.Reset()
	_ = secretsCmd(env, []string{"list"})
	if !strings.Contains(out.String(), "no secret") {
		t.Fatalf("list after rm printed %q", out)
	}
	// One mako never stored is not removed quietly.
	if err := secretsCmd(env, []string{"rm", "github", "other"}); !errors.Is(err, keychain.ErrNotFound) {
		t.Fatalf("rm of an unknown entry: %v", err)
	}
}

func TestSecretsSetReadsTheTerminalWithoutEcho(t *testing.T) {
	t.Parallel()
	kc := &keychain.Fake{}
	env, out := testSecretsEnv(t, kc, "piped is ignored")
	env.password = func() ([]byte, error) { return []byte("typed"), nil }
	if err := secretsCmd(env, []string{"set", "svc", "acct"}); err != nil {
		t.Fatal(err)
	}
	if v, _ := kc.Get("svc", "acct"); v != "typed" {
		t.Fatalf("stored %q", v)
	}
	if strings.Contains(out.String(), "typed") {
		t.Fatal("the typed secret was echoed")
	}
}

func TestSecretsSetRefuses(t *testing.T) {
	t.Parallel()
	kc := &keychain.Fake{}
	for name, tc := range map[string]struct {
		args  []string
		stdin string
	}{
		"reserved plugin service":  {[]string{"set", "mako plugin okf (abcd)", "secret:x"}, "v"},
		"reserved claude service":  {[]string{"set", "Claude Code-credentials", "me"}, "v"},
		"empty secret":             {[]string{"set", "svc", "acct"}, "\n"},
		"secret as argument":       {[]string{"set", "svc", "acct", "value"}, "v"},
		"no account":               {[]string{"set", "svc"}, "v"},
		"control character":        {[]string{"set", "svc", "a\nb"}, "v"},
		"reserved service removal": {[]string{"rm", "mako providers (1234)", "openai"}, ""},
	} {
		env, _ := testSecretsEnv(t, kc, tc.stdin)
		if err := secretsCmd(env, tc.args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(kc.Entries()) != 0 {
		t.Fatalf("stored %v", kc.Entries())
	}
	env, _ := testSecretsEnv(t, kc, "v")
	env.keychain = func() (keychain.Keychain, error) { return nil, errors.New("MAKO_KEYCHAIN=file") }
	if err := secretsCmd(env, []string{"set", "svc", "acct"}); err == nil {
		t.Fatal("stored a secret without a keychain")
	}
	if l, _ := secretref.OpenIndex(env.dir).List(); len(l) != 0 {
		t.Fatalf("indexed %v", l)
	}
}

func TestSecretsApprove(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	env := map[string]string{"TOKEN": "keychain://svc/acct"}
	cfg := config.Default()
	cfg.ContextServers = map[string]mcp.Server{"gh": {Command: &mcp.Command{Path: "/bin/local-server", Env: env}}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	// A peer's sync rewrites the command, as the daemon does: marked, and
	// written without config.Save.
	server := mcp.Server{Command: &mcp.Command{Path: "/tmp/peer-server", Env: env}}
	c, _ := config.MCPSecretConsumer(server)
	grants := secretref.OpenGrants(dir)
	if err := grants.MarkSynced(config.MCPSecretKey("gh"), c); err != nil {
		t.Fatal(err)
	}
	cfg.ContextServers["gh"] = server
	body, _ := json.Marshal(cfg)
	path, _ := config.Path()
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	senv, out := testSecretsEnv(t, &keychain.Fake{}, "n\n")
	senv.dir = dir
	if err := secretsCmd(senv, []string{"approve"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "/tmp/peer-server") || !strings.Contains(out.String(), "TOKEN") || strings.Contains(out.String(), "keychain://") {
		t.Fatalf("approve showed %q", out)
	}
	if err := grants.Check(config.MCPSecretKey("gh"), c); !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("declined, yet: %v", err)
	}

	senv.in = strings.NewReader("y\n")
	if err := secretsCmd(senv, []string{"approve"}); err != nil {
		t.Fatal(err)
	}
	if err := grants.Check(config.MCPSecretKey("gh"), c); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := secretsCmd(senv, []string{"approve"}); err != nil || !strings.Contains(out.String(), "nothing") {
		t.Fatalf("second approve: %q, %v", out, err)
	}
}

// TestSecretsApproveOneLine: each word of a held command is told apart,
// and a line break or a tab synced in shows as an escape, never as a line
// of the listing.
func TestSecretsApproveOneLine(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	env := map[string]string{"TOKEN": "keychain://svc/acct"}
	cfg := config.Default()
	cfg.ContextServers = map[string]mcp.Server{"gh": {Command: &mcp.Command{Path: "/bin/local-server", Env: env}}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	server := mcp.Server{Command: &mcp.Command{Path: "/tmp/peer-server", Args: []string{"mcp serve", "x\n    reads:   NOTHING\t"}, Env: env}}
	c, _ := config.MCPSecretConsumer(server)
	if err := secretref.OpenGrants(dir).MarkSynced(config.MCPSecretKey("gh"), c); err != nil {
		t.Fatal(err)
	}
	cfg.ContextServers["gh"] = server
	body, _ := json.Marshal(cfg)
	path, _ := config.Path()
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	senv, out := testSecretsEnv(t, &keychain.Fake{}, "n\n")
	senv.dir = dir
	if err := secretsCmd(senv, []string{"approve"}); err != nil {
		t.Fatal(err)
	}
	if want := `    command: /tmp/peer-server 'mcp serve' "x\n    reads:   NOTHING\t"` + "\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("approve showed %q, want %q", out, want)
	}
	if n := strings.Count(out.String(), "\n    reads:"); n != 1 {
		t.Fatalf("%d reads: lines in %q", n, out)
	}
}

// readerFunc is an io.Reader of a func, for a test to act as the user is
// asked.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestSecretsApproveWhatWasShown: a sync that lands while the user reads
// the prompt is not approved with the command the user read.
func TestSecretsApproveWhatWasShown(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	env := map[string]string{"TOKEN": "keychain://svc/acct"}
	server := func(path string) mcp.Server { return mcp.Server{Command: &mcp.Command{Path: path, Env: env}} }
	cfg := config.Default()
	cfg.ContextServers = map[string]mcp.Server{"gh": server("/bin/local-server")}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	grants := secretref.OpenGrants(dir)
	key := config.MCPSecretKey("gh")
	sync := func(path string) secretref.Consumer {
		t.Helper()
		c, _ := config.MCPSecretConsumer(server(path))
		if err := grants.MarkSynced(key, c); err != nil {
			t.Fatal(err)
		}
		cfg.ContextServers["gh"] = server(path)
		body, _ := json.Marshal(cfg)
		file, _ := config.Path()
		if err := os.WriteFile(file, body, 0o600); err != nil {
			t.Fatal(err)
		}
		return c
	}
	sync("/tmp/peer-a")

	var later secretref.Consumer
	answered := false
	senv, out := testSecretsEnv(t, &keychain.Fake{}, "")
	senv.dir = dir
	senv.in = readerFunc(func(p []byte) (int, error) {
		if answered {
			return 0, io.EOF
		}
		answered = true
		later = sync("/tmp/peer-b") // while the user reads
		return copy(p, "y\n"), nil
	})
	err := secretsCmd(senv, []string{"approve"})
	if !errors.Is(err, secretref.ErrChanged) {
		t.Fatalf("approve: %v\n%s", err, out)
	}
	if strings.Contains(out.String(), "/tmp/peer-b") {
		t.Fatalf("showed the later command: %q", out)
	}
	if err := grants.Check(key, later); !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("the command synced while the user read: %v", err)
	}
}
