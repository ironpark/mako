package daemon

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestAdaptiveTitlesFollowTheTopic(t *testing.T) {
	isolateAutoNameTestEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		title := "Fix login redirect"
		if strings.Contains(string(body), "Current title: Fix login redirect") && strings.Contains(string(body), "barber pole") {
			title = "Repair barber pole shader"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"` + title + `"}}]}`))
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.AdaptiveTitles = true
	cfg.TextModel = config.TextModel{Provider: textgen.ProviderOpenAICompatible, BaseURL: srv.URL + "/v1", Model: "mini"}
	cfg.Agents = map[string]agentspec.Agent{"plain": {Command: []string{"/bin/sh", "-c", "sleep 30"}}}
	d := New(cfg, nil)
	d.ctx = t.Context()
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "plain", Project: t.TempDir(), Prompt: "The login page redirects in a loop"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	send := func(text string) {
		t.Helper()
		if err := d.sendToSession(t.Context(), s, text, []byte("\r")); err != nil {
			t.Fatal(err)
		}
	}
	waitName := func(want string) {
		t.Helper()
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if s.Info().GetName() == want {
				return
			}
		}
		t.Fatalf("Name = %q, want %q", s.Info().GetName(), want)
	}

	waitName("Fix login redirect")
	send("Now the barber pole shader has a broken uniform")
	waitName("Repair barber pole shader")

	if _, err := d.renameSession(s.ID(), "My own name"); err != nil {
		t.Fatal(err)
	}
	send("Back to the login page redirect loop")
	time.Sleep(200 * time.Millisecond)
	waitName("My own name")
}

func TestAdaptiveTitlesAskClaudeWithoutATextModel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent is a shell script")
	}
	isolateAutoNameTestEnv(t)
	claude := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\ncase \"$(cat)\" in *'Latest message:'*'boil eggs'*) echo 'Boiling eggs';; *) echo 'Centering a div';; esac\n"
	if err := os.WriteFile(claude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.AdaptiveTitles = true
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {Command: []string{claude}},
		"plain":  {Command: []string{"/bin/sh", "-c", "sleep 30"}},
	}
	d := New(cfg, nil)
	d.ctx = t.Context()
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "plain", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, step := range []struct{ prompt, want string }{
		{"How do I center a div?", "Centering a div"},
		{"How long should I boil eggs?", "Boiling eggs"},
	} {
		if err := d.sendToSession(t.Context(), s, step.prompt, []byte("\r")); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(5 * time.Second); s.Info().GetName() != step.want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("after %q Name = %q, want %q", step.prompt, s.Info().GetName(), step.want)
			}
		}
	}
}

func TestAdaptiveTitlesLetTheAgentRenameAgain(t *testing.T) {
	isolateAutoNameTestEnv(t)
	cfg := config.Default()
	cfg.P2P.Disabled = true
	d := New(cfg, nil)
	d.ctx = t.Context()
	if d.sessionAutoNameEnabled("any") {
		t.Fatal("automatic naming is on by default")
	}
	if err := d.updateConfigFile(func(c *config.Config) { c.AdaptiveTitles = true }); err != nil {
		t.Fatal(err)
	}
	if !d.sessionAutoNameEnabled("any") {
		t.Fatal("adaptive titles left automatic naming, and so rename_session, off")
	}
}

func TestPromptCarriesTopic(t *testing.T) {
	for prompt, want := range map[string]bool{
		"":                                  false,
		"Yes, go ahead!":                    false,
		"ok let's continue":                 false,
		"2":                                 false,
		"👍":                                 false,
		"/clear":                            false,
		"//review":                          false,
		"fix login":                         true,
		"/plan the billing page":            true,
		"/Users/me/app.go does not compile": true,
		"로그인 오류 수정":                         true,
		"أصلح صفحة الدخول":                  true,
	} {
		if got := promptCarriesTopic(prompt); got != want {
			t.Errorf("promptCarriesTopic(%q) = %v, want %v", prompt, got, want)
		}
	}
}
