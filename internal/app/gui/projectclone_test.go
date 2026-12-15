package gui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestSetProjectDirsPersistsAndRendersInGeneralSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)

	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	m.setProjectDirs([]string{"~/Projects", "/tmp/work"})

	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.ProjectDirs) != 2 || loaded.ProjectDirs[0] != "~/Projects" || loaded.ProjectDirs[1] != "/tmp/work" {
		t.Fatalf("persisted ProjectDirs = %v", loaded.ProjectDirs)
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return generalSettings(m) }, ggui.Sz(1100, 900))
	defer p.Close()
	if _, ok := p.Find(T("Add project location")); !ok {
		t.Fatalf("missing Add project location input:\n%s", p.Semantics().String())
	}
}

func TestCloneProjectDialogClonesBareRepoIntoDefaultProjectDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("MAKO_HOME", t.TempDir())

	bare := filepath.Join(t.TempDir(), "demo-app.git")
	if out, err := exec.Command("git", "init", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, out)
	}
	seed := filepath.Join(t.TempDir(), "seed")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "init")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", "README.md")
	runGit(seed, "commit", "-m", "init")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-u", "origin", "HEAD")

	storeDir := filepath.Join(t.TempDir(), "my-projects")
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	cfg.ProjectDirs = []string{storeDir}
	useTestDaemon(t, cfg)

	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(t.Context(), p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "daemon connected", func() bool { return signal.Peek(m.sessions.Conn).OK && m.link.isLinked() })

	opened := false
	p.Post(func() {
		m.openCloneProject()
		opened = true
	})
	probeUntil(t, p, "clone dialog opened", func() bool { return opened && signal.Peek(m.Proj.Clone.Open) })
	if got := signal.Peek(m.Proj.Clone.BaseDir); got != storeDir {
		t.Fatalf("openCloneProject BaseDir = %q, want %q", got, storeDir)
	}

	dlg := ggui.ProbeBuilder(func() ggui.Widget { return cloneProjectDialog(m) }, ggui.Sz(800, 700))
	defer dlg.Close()
	if _, ok := dlg.Find(T("Git URL")); !ok {
		t.Fatalf("missing Git URL field in clone dialog:\n%s", dlg.Semantics().String())
	}

	started := false
	p.Post(func() {
		signal.Set(m.Proj.Clone.URL, "file://"+bare)
		m.submitCloneProject()
		started = true
	})
	probeUntil(t, p, "clone finished", func() bool { return started && !signal.Peek(m.Proj.Clone.Cloning) })

	if errMsg := signal.Peek(m.Proj.Clone.Err); errMsg != "" {
		t.Fatalf("clone failed with error: %s", errMsg)
	}
	if signal.Peek(m.Proj.Clone.Open) {
		t.Fatal("clone dialog should close after successful clone")
	}
	wantCloned := filepath.Join(storeDir, "demo-app")
	if _, err := os.Stat(filepath.Join(wantCloned, "README.md")); err != nil {
		t.Fatalf("cloned repo missing at %s: %v", wantCloned, err)
	}
	if len(signal.Peek(m.Prefs).Projects) != 1 {
		t.Fatalf("expected 1 project added to sidebar prefs, got %+v", signal.Peek(m.Prefs).Projects)
	}
}

func TestCloneProjectDialogHTTPSAuthAutoExpandAndClear(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))

	serveRoot := t.TempDir()
	bare := filepath.Join(serveRoot, "private-app.git")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if out, err := exec.Command("git", "init", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, out)
	}
	seed := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "init")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("private\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", "README.md")
	runGit(seed, "commit", "-m", "init")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-u", "origin", "HEAD")
	runGit(bare, "update-server-info")

	const wantToken = "gui-clone-secret-77"
	fs := http.FileServer(http.Dir(serveRoot))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "x-access-token" || p != wantToken {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		fs.ServeHTTP(w, r)
	}))
	defer srv.Close()

	repoURL := srv.URL + "/private-app.git"
	t.Cleanup(func() { gitops.ClearHTTPSCredential(repoURL) })

	storeDir := filepath.Join(t.TempDir(), "projects")
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	cfg.ProjectDirs = []string{storeDir}
	useTestDaemon(t, cfg)

	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(t.Context(), p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "daemon connected", func() bool { return signal.Peek(m.sessions.Conn).OK && m.link.isLinked() })

	opened := false
	p.Post(func() {
		m.openCloneProject()
		signal.Set(m.Proj.Clone.URL, repoURL)
		signal.Set(m.Proj.Clone.SaveCreds, false)
		opened = true
	})
	probeUntil(t, p, "clone dialog ready", func() bool { return opened && signal.Peek(m.Proj.Clone.Open) })

	dlg := ggui.ProbeBuilder(func() ggui.Widget { return cloneProjectDialog(m) }, ggui.Sz(800, 760))
	defer dlg.Close()
	if _, ok := dlg.Find(T("HTTPS authentication")); !ok {
		t.Fatalf("missing HTTPS authentication toggle for HTTP(S) URL:\n%s", dlg.Semantics().String())
	}

	// 1. Submitting without credentials fails and auto-expands HTTPS authentication.
	submitted := false
	p.Post(func() {
		m.submitCloneProject()
		submitted = true
	})
	probeUntil(t, p, "unauthenticated clone failed", func() bool { return submitted && !signal.Peek(m.Proj.Clone.Cloning) })
	if !signal.Peek(m.Proj.Clone.AuthOpen) {
		t.Fatalf("expected AuthOpen=true after HTTPS auth failure, err=%q", signal.Peek(m.Proj.Clone.Err))
	}
	if !signal.Peek(m.Proj.Clone.Open) {
		t.Fatal("dialog should stay open after auth failure")
	}

	// 2. Entering token succeeds, clears secrets, closes dialog, and keeps .git/config clean.
	submitted2 := false
	p.Post(func() {
		signal.Set(m.Proj.Clone.Password, wantToken)
		m.submitCloneProject()
		submitted2 = true
	})
	probeUntil(t, p, "authenticated clone finished", func() bool { return submitted2 && !signal.Peek(m.Proj.Clone.Cloning) })
	if errMsg := signal.Peek(m.Proj.Clone.Err); errMsg != "" {
		t.Fatalf("authenticated clone failed: %s", errMsg)
	}
	if signal.Peek(m.Proj.Clone.Open) {
		t.Fatal("clone dialog should close on success")
	}
	if got := signal.Peek(m.Proj.Clone.Password); got != "" {
		t.Fatalf("password was not cleared after clone: %q", got)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(storeDir, "private-app", ".git", "config"))
	if err != nil {
		t.Fatalf("read .git/config: %v", err)
	}
	if strings.Contains(string(cfgBytes), wantToken) {
		t.Fatalf(".git/config leaked token:\n%s", cfgBytes)
	}
}

func TestCloneProjectDialogUsesDaemonRPCWhenLinked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("MAKO_HOME", t.TempDir())

	bare := filepath.Join(t.TempDir(), "rpc-app.git")
	if out, err := exec.Command("git", "init", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, out)
	}
	seed := filepath.Join(t.TempDir(), "seed")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "init")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("via-daemon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", "README.md")
	runGit(seed, "commit", "-m", "init")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-u", "origin", "HEAD")

	storeDir := filepath.Join(t.TempDir(), "projects")
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	cfg.ProjectDirs = []string{storeDir}
	useTestDaemon(t, cfg)

	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(t.Context(), p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "daemon connected", func() bool { return signal.Peek(m.sessions.Conn).OK && m.link.isLinked() })

	started := false
	p.Post(func() {
		m.openCloneProject()
		signal.Set(m.Proj.Clone.URL, "file://"+bare)
		m.submitCloneProject()
		started = true
	})

	probeUntil(t, p, "clone completed via daemon RPC", func() bool {
		return started && !signal.Peek(m.Proj.Clone.Cloning)
	})
	if errMsg := signal.Peek(m.Proj.Clone.Err); errMsg != "" {
		t.Fatalf("clone via daemon RPC failed: %s", errMsg)
	}
	wantCloned := filepath.Join(storeDir, "rpc-app")
	if _, err := os.Stat(filepath.Join(wantCloned, "README.md")); err != nil {
		t.Fatalf("cloned repo missing at %s: %v", wantCloned, err)
	}
}
