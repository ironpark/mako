package agentspec

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestSupportsHomeIsolation(t *testing.T) {
	if !SupportsHomeIsolation("claude") {
		t.Fatal("claude should support home isolation")
	}
	if !SupportsHomeIsolation("codex") {
		t.Fatal("codex should support home isolation")
	}
	if SupportsHomeIsolation("agy") != (runtime.GOOS != "windows") {
		t.Fatalf("agy isolation mismatch for OS %s", runtime.GOOS)
	}
	if SupportsHomeIsolation("shell") {
		t.Fatal("shell should not support home isolation")
	}
}

func TestResolveWithIsolateHome(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	if err := os.WriteFile(filepath.Join(realHome, ".gitconfig"), []byte("[user]\nname = Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realHome, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realHome, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	for _, bin := range []string{"claude", "codex", "agy"} {
		p := filepath.Join(binDir, bin)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	agents := map[string]Agent{
		"claude": {},
		"codex":  {},
		"agy":    {},
	}

	lc, err := Resolve("claude", "", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyIsolatedHome("claude", &lc); err != nil {
		t.Fatal(err)
	}
	wantClaude := filepath.Join(makoHome, "home", "claude")
	if lc.Env["CLAUDE_CONFIG_DIR"] != wantClaude {
		t.Fatalf("claude CLAUDE_CONFIG_DIR = %q, want %q", lc.Env["CLAUDE_CONFIG_DIR"], wantClaude)
	}

	lx, err := Resolve("codex", "", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyIsolatedHome("codex", &lx); err != nil {
		t.Fatal(err)
	}
	wantCodex := filepath.Join(makoHome, "home", "codex")
	if lx.Env["CODEX_HOME"] != wantCodex {
		t.Fatalf("codex CODEX_HOME = %q, want %q", lx.Env["CODEX_HOME"], wantCodex)
	}

	if runtime.GOOS != "windows" {
		la, err := Resolve("agy", "", nil, nil, agents)
		if err != nil {
			t.Fatal(err)
		}
		if err := ApplyIsolatedHome("agy", &la); err != nil {
			t.Fatal(err)
		}
		wantAgy := filepath.Join(makoHome, "home", "agy")
		if la.Env["HOME"] != wantAgy {
			t.Fatalf("agy HOME = %q, want %q", la.Env["HOME"], wantAgy)
		}
		// .gitconfig should be symlinked; .ssh must NOT be symlinked; .gemini must be a real isolated directory.
		gitLink, err := os.Readlink(filepath.Join(wantAgy, ".gitconfig"))
		if err != nil || gitLink != filepath.Join(realHome, ".gitconfig") {
			t.Fatalf("expected symlink for .gitconfig, got %q (err=%v)", gitLink, err)
		}
		if _, err := os.Lstat(filepath.Join(wantAgy, ".ssh")); !os.IsNotExist(err) {
			t.Fatalf("expected .ssh not to be symlinked into isolated home, err=%v", err)
		}
		geminiInfo, err := os.Lstat(filepath.Join(wantAgy, ".gemini"))
		if err != nil || geminiInfo.Mode()&os.ModeSymlink != 0 || !geminiInfo.IsDir() {
			t.Fatalf("expected isolated .gemini dir, got mode=%v err=%v", geminiInfo, err)
		}
		// Dangling symlink cleanup check: remove .gitconfig from realHome and re-ensure.
		_ = os.Remove(filepath.Join(realHome, ".gitconfig"))
		if err := EnsureAgyIsolatedHome(wantAgy); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(wantAgy, ".gitconfig")); !os.IsNotExist(err) {
			t.Fatalf("expected dangling symlink to be cleaned up, err=%v", err)
		}
	}

	// Explicit env override takes precedence over IsolateHome.
	agents["claude"] = Agent{Env: map[string]string{"CLAUDE_CONFIG_DIR": "/custom/claude"}}
	override, err := Resolve("claude", "", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyIsolatedHome("claude", &override); err != nil {
		t.Fatal(err)
	}
	if override.Env["CLAUDE_CONFIG_DIR"] != "/custom/claude" {
		t.Fatalf("explicit env was overwritten: %q", override.Env["CLAUDE_CONFIG_DIR"])
	}
}

func TestResolveSandboxAndItsHome(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)
	binDir := t.TempDir()
	for _, bin := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(binDir, bin), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	agents := map[string]Agent{
		"claude": {Sandbox: SandboxWorkspace, Env: map[string]string{"CLAUDE_CONFIG_DIR": "~/.claude-work"}, Profiles: []Profile{
			{Name: "inherits"},
			{Name: "open", Sandbox: SandboxOff},
			{Name: "typo", Sandbox: "worksapce"},
		}},
		"codex": {Profiles: []Profile{{Name: "boxed", Sandbox: SandboxWorkspace}}},
	}
	for _, c := range []struct{ agent, profile, want string }{
		{"claude", "", SandboxWorkspace},
		{"claude", "inherits", SandboxWorkspace},
		{"claude", "open", ""},
		{"codex", "", ""},
		{"codex", "boxed", SandboxWorkspace},
	} {
		l, err := Resolve(c.agent, c.profile, nil, nil, agents)
		if err != nil {
			t.Fatal(err)
		}
		if l.Sandbox != c.want {
			t.Errorf("%s: sandbox = %q, want %q", Target(c.agent, c.profile), l.Sandbox, c.want)
		}
	}
	if _, err := Resolve("claude", "typo", nil, nil, agents); err == nil {
		t.Fatal("an unknown sandbox resolved, which would run the session without one")
	}

	// A sandboxed session's agent keeps its settings in a home of its own,
	// even where the profile names another.
	l, err := Resolve("claude", "", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	home, err := ApplySandboxHome("claude", &l)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(makoHome, "sandbox", "claude"); home != want || l.Env["CLAUDE_CONFIG_DIR"] != want {
		t.Fatalf("sandbox home = %q, CLAUDE_CONFIG_DIR = %q, want %q", home, l.Env["CLAUDE_CONFIG_DIR"], want)
	}
	lx, err := Resolve("codex", "boxed", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if home, err := ApplySandboxHome("codex", &lx); err != nil || lx.Env["CODEX_HOME"] != home || home != filepath.Join(makoHome, "sandbox", "codex") {
		t.Fatalf("codex sandbox home = %q, CODEX_HOME = %q, err %v", home, lx.Env["CODEX_HOME"], err)
	}
	if home, err := ApplySandboxHome("custom-agent", &lx); err != nil || home != "" {
		t.Fatalf("an agent Mako cannot move got sandbox home %q, %v", home, err)
	}
}

func TestEnsureAgyIsolatedHomeAllowlistAndPurge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("agy home isolation is not used on windows")
	}
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	// Populate allowlisted files and sensitive directories/files in realHome.
	for _, f := range []string{".gitconfig", ".gitignore_global", ".gitignore", ".editorconfig", ".netrc", ".npmrc"} {
		if err := os.WriteFile(filepath.Join(realHome, f), []byte("data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{".ssh", ".aws", ".gnupg", ".kube", ".claude", ".codex", ".config"} {
		if err := os.MkdirAll(filepath.Join(realHome, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	isoDir := filepath.Join(makoHome, "sandbox", "agy")
	if err := os.MkdirAll(isoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Plant pre-existing legacy symlinks from older Mako versions pointing into realHome.
	for _, stale := range []string{".ssh", ".aws", ".claude", ".config", ".netrc"} {
		if err := os.Symlink(filepath.Join(realHome, stale), filepath.Join(isoDir, stale)); err != nil {
			t.Fatal(err)
		}
	}
	// Also keep an unrelated non-symlink file owned by the isolated home; EnsureAgyIsolatedHome must preserve it.
	if err := os.WriteFile(filepath.Join(isoDir, "local.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAgyIsolatedHome(isoDir); err != nil {
		t.Fatalf("EnsureAgyIsolatedHome: %v", err)
	}

	// Minimal allowlist entries are symlinked to realHome.
	for _, allow := range []string{".gitconfig", ".gitignore_global", ".gitignore", ".editorconfig"} {
		target, err := os.Readlink(filepath.Join(isoDir, allow))
		want := filepath.Join(realHome, allow)
		if err != nil || target != want {
			t.Errorf("%s symlink = %q (err=%v), want %q", allow, target, err, want)
		}
	}
	// Sensitive entries are neither newly symlinked nor left behind as stale symlinks.
	for _, blocked := range []string{".ssh", ".aws", ".gnupg", ".kube", ".claude", ".codex", ".config", ".netrc", ".npmrc"} {
		if _, err := os.Lstat(filepath.Join(isoDir, blocked)); !os.IsNotExist(err) {
			t.Errorf("%s should not exist in isolatedDir (err=%v)", blocked, err)
		}
	}
	// Local non-symlink files remain intact.
	if b, err := os.ReadFile(filepath.Join(isoDir, "local.txt")); err != nil || string(b) != "keep\n" {
		t.Errorf("local.txt = %q, %v", b, err)
	}
}

func TestEnsureAgyIsolatedHomePurgesExternalAndMismatchedSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("agy home isolation is not used on windows")
	}
	realHome := t.TempDir()
	makoHome := t.TempDir()
	externalDir := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	realGitConfig := filepath.Join(realHome, ".gitconfig")
	if err := os.WriteFile(realGitConfig, []byte("[user]\nname = Real\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	externalSecret := filepath.Join(externalDir, "secret.txt")
	if err := os.WriteFile(externalSecret, []byte("SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create an alternate path alias (like macOS /System/Volumes/Data/...) pointing to realHome.
	aliasRoot := filepath.Join(externalDir, "home-alias")
	if err := os.Symlink(realHome, aliasRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realHome, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}

	isoDir := filepath.Join(makoHome, "sandbox", "agy")
	if err := os.MkdirAll(isoDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Non-allowlisted symlinks pointing to an external dir, an aliased home
	//    prefix (not lexically starting with realHome), a relative path, and a
	//    dangling path must all be purged.
	planted := map[string]string{
		".ssh":          filepath.Join(aliasRoot, ".ssh"),
		"ext-link":      externalSecret,
		"rel-link":      filepath.Join("..", "..", "outside"),
		"dead-link":     filepath.Join(externalDir, "does-not-exist"),
		".gitconfig":    externalSecret,                               // allowlisted name but pointing to wrong target!
		".editorconfig": filepath.Join(externalDir, "does-not-exist"), // allowlisted name, dangling, and absent in realHome!
	}
	for name, target := range planted {
		if err := os.Symlink(target, filepath.Join(isoDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := EnsureAgyIsolatedHome(isoDir); err != nil {
		t.Fatalf("EnsureAgyIsolatedHome: %v", err)
	}

	// All non-allowlisted symlinks and the absent allowlisted dangling symlink must be purged.
	for _, gone := range []string{".ssh", "ext-link", "rel-link", "dead-link", ".editorconfig"} {
		if _, err := os.Lstat(filepath.Join(isoDir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s should have been purged (err=%v)", gone, err)
		}
	}

	// .gitconfig must have been replaced with a symlink pointing to realHome/.gitconfig.
	target, err := os.Readlink(filepath.Join(isoDir, ".gitconfig"))
	if err != nil || target != realGitConfig {
		t.Fatalf(".gitconfig symlink = %q (err=%v), want %q", target, err, realGitConfig)
	}
}

// An agent's configured env reaches the readers of its account (usage,
// model catalogs, skills) as a launch would give it to the agent: expanded,
// an unset variable to empty.
func TestIsolatedHomeEnvForAgentExpandsAsLaunch(t *testing.T) {
	t.Setenv("MAKO_TEST_KEY", "sk-test")
	t.Setenv("MAKO_TEST_UNSET", "")
	agents := map[string]Agent{"claude": {
		Command: []string{"claude"},
		Env: map[string]string{
			"ANTHROPIC_API_KEY":    "$MAKO_TEST_KEY",
			"ANTHROPIC_AUTH_TOKEN": "${MAKO_TEST_UNSET}",
			"CLAUDE_CONFIG_DIR":    "/cfg/$$literal",
		},
	}}
	got := IsolatedHomeEnvForAgent("claude", false, agents)
	want := map[string]string{
		"ANTHROPIC_API_KEY":    "sk-test",
		"ANTHROPIC_AUTH_TOKEN": "",
		"CLAUDE_CONFIG_DIR":    "/cfg/$literal",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestLinkUserKeychains(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory symlinks need privileges on Windows, where nothing is linked")
	}
	realHome, iso := t.TempDir(), t.TempDir()
	src := filepath.Join(realHome, "Library", "Keychains")
	dst := filepath.Join(iso, "Library", "Keychains")
	resolves := func() {
		t.Helper()
		got, err := filepath.EvalSymlinks(dst)
		want, _ := filepath.EvalSymlinks(src)
		if err != nil || got != want {
			t.Fatalf("Keychains resolves to %q (%v), want %q", got, err, want)
		}
	}

	// No keychains to point at: nothing is made.
	linkUserKeychains(iso, realHome)
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("linked keychains the user does not have: %v", err)
	}

	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	linkUserKeychains(iso, realHome)
	resolves()
	before, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	linkUserKeychains(iso, realHome)
	if after, err := os.Lstat(dst); err != nil || !os.SameFile(before, after) {
		t.Fatalf("a right link was remade: %v", err)
	}

	// A link elsewhere, and the empty directory macOS leaves after a failed
	// lookup, give way.
	for _, stale := range []func() error{
		func() error { return os.Symlink(t.TempDir(), dst) },
		func() error { return os.Mkdir(dst, 0o700) },
	} {
		if err := os.Remove(dst); err != nil {
			t.Fatal(err)
		}
		if err := stale(); err != nil {
			t.Fatal(err)
		}
		linkUserKeychains(iso, realHome)
		resolves()
	}

	// Launches racing to repair a stale link all settle on the right one.
	for range 32 {
		if err := os.Remove(dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(t.TempDir(), dst); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { linkUserKeychains(iso, realHome) })
		}
		wg.Wait()
		resolves()
	}

	// A directory with a keychain in it is someone's, and stays.
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dst, "made-here.keychain-db")
	if err := os.WriteFile(kept, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	linkUserKeychains(iso, realHome)
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("a keychain made in the isolated home was removed: %v", err)
	}

	// A relative HOME still links to the absolute keychains.
	t.Chdir(filepath.Dir(realHome))
	relIso := t.TempDir()
	linkUserKeychains(relIso, filepath.Base(realHome))
	if got, err := os.Readlink(filepath.Join(relIso, "Library", "Keychains")); err != nil || got != src {
		t.Fatalf("relative HOME linked %q (%v), want %q", got, err, src)
	}
}

func TestLinkUserKeychainsLeavesTheUsersOwnHomeAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory symlinks need privileges on Windows, where nothing is linked")
	}
	home := t.TempDir()
	keychains := filepath.Join(home, "Library", "Keychains")
	if err := os.MkdirAll(keychains, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	for _, iso := range []string{home, alias} {
		linkUserKeychains(iso, home)
		if info, err := os.Lstat(keychains); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("the user's own Keychains (as %s) was replaced: %v %v", iso, info, err)
		}
	}
}

func TestAgyIsolatedHomeFindsTheUsersKeychainsOnMacOSOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory symlinks need privileges on Windows")
	}
	realHome, makoHome := t.TempDir(), t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)
	src := filepath.Join(realHome, "Library", "Keychains")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}

	env, err := IsolatedHomeEnv("agy", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Readlink(filepath.Join(env["HOME"], "Library", "Keychains"))
	if runtime.GOOS != "darwin" {
		if err == nil {
			t.Fatalf("linked keychains on %s: %q", runtime.GOOS, got)
		}
		return
	}
	if err != nil || got != src {
		t.Fatalf("isolated agy HOME Keychains -> %q, %v; want %q", got, err, src)
	}

	var l Launch
	home, err := ApplySandboxHome("agy", &l)
	if err != nil {
		t.Fatal(err)
	}
	if l.Env["HOME"] != home {
		t.Fatalf("sandboxed agy HOME = %q, want its sandbox home %q", l.Env["HOME"], home)
	}
	if _, err := os.Lstat(filepath.Join(home, "Library", "Keychains")); !os.IsNotExist(err) {
		t.Fatalf("a sandbox home reaches the user's keychains: %v", err)
	}
}

func TestAgyIsolatedHomeLaunchesWhenItsKeychainsCannotBeLinked(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychains are linked on macOS only")
	}
	for _, c := range []struct {
		name  string
		block func(t *testing.T, lib string) error
	}{
		{"read-only Library", func(t *testing.T, lib string) error {
			if err := os.Mkdir(lib, 0o700); err != nil {
				return err
			}
			t.Cleanup(func() { _ = os.Chmod(lib, 0o700) })
			return os.Chmod(lib, 0o500)
		}},
		{"a file at Library", func(_ *testing.T, lib string) error { return os.WriteFile(lib, nil, 0o600) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			realHome, makoHome := t.TempDir(), t.TempDir()
			t.Setenv("HOME", realHome)
			t.Setenv("MAKO_HOME", makoHome)
			if err := os.MkdirAll(filepath.Join(realHome, "Library", "Keychains"), 0o700); err != nil {
				t.Fatal(err)
			}
			iso, err := IsolatedHomeDir("agy")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(iso, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := c.block(t, filepath.Join(iso, "Library")); err != nil {
				t.Fatal(err)
			}
			env, err := IsolatedHomeEnv("agy", nil)
			if err != nil || env["HOME"] != iso {
				t.Fatalf("agy env = %v, %v; want HOME %q as before", env, err, iso)
			}
		})
	}
}

func TestLinkUserKeychainsKeepsWhatAlreadyReachesThem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory symlinks need privileges on Windows, where nothing is linked")
	}
	keychainsOf := func(home string) string { return filepath.Join(home, "Library", "Keychains") }

	// A home whose Library is the user's, through a link.
	realHome, iso := filepath.Join(t.TempDir(), "home"), t.TempDir()
	if err := os.MkdirAll(keychainsOf(realHome), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(realHome, "Library"), filepath.Join(iso, "Library")); err != nil {
		t.Fatal(err)
	}
	linkUserKeychains(iso, realHome)
	if info, err := os.Lstat(keychainsOf(realHome)); err != nil || !info.IsDir() {
		t.Fatalf("the user's Keychains, reached through a shared Library, was replaced: %v %v", info, err)
	}

	// The same home spelled in another case, where the file system ignores case.
	upper := filepath.Join(filepath.Dir(realHome), strings.ToUpper(filepath.Base(realHome)))
	if upper == realHome || !sameFile(upper, realHome) {
		t.Log("file system is case-sensitive; skipping the case alias")
		return
	}
	linkUserKeychains(upper, realHome)
	if info, err := os.Lstat(keychainsOf(realHome)); err != nil || !info.IsDir() {
		t.Fatalf("the user's Keychains, named in another case, was replaced: %v %v", info, err)
	}
}

func TestIsolatedHomeEnvCacheAndInvalidation(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("ZDOTDIR", "")
	t.Setenv("BASH_ENV", "")

	if err := os.WriteFile(filepath.Join(realHome, ".gitconfig"), []byte("[user]\nname = Test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		if err := os.MkdirAll(filepath.Join(realHome, "Library", "Keychains"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Non-agy agent (codex): ensures once, then hits cache without re-ensuring.
	before := sharedIsoHomeCache.ensures.Load()
	codexEnv, err := IsolatedHomeEnv("codex", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantCodex := filepath.Join(makoHome, "home", "codex")
	if codexEnv["CODEX_HOME"] != wantCodex {
		t.Fatalf("CODEX_HOME = %q, want %q", codexEnv["CODEX_HOME"], wantCodex)
	}
	if got := sharedIsoHomeCache.ensures.Load() - before; got != 1 {
		t.Fatalf("codex initial ensures = %d, want 1", got)
	}
	// Mutating caller's returned map must not poison subsequent calls.
	codexEnv["CODEX_HOME"] = "/mutated"
	for range 10 {
		got := IsolatedHomeEnvForAgent("codex", true, nil)
		if got["CODEX_HOME"] != wantCodex {
			t.Fatalf("cached CODEX_HOME = %q, want %q", got["CODEX_HOME"], wantCodex)
		}
	}
	if got := sharedIsoHomeCache.ensures.Load() - before; got != 1 {
		t.Fatalf("codex ensures across 10 cached calls = %d, want 1", got)
	}

	// Removing codex isolated home invalidates cache and recreates it immediately.
	if err := os.RemoveAll(wantCodex); err != nil {
		t.Fatal(err)
	}
	if _, err := IsolatedHomeEnv("codex", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wantCodex); err != nil {
		t.Fatalf("codex isolated home was not recreated after removal: %v", err)
	}
	if got := sharedIsoHomeCache.ensures.Load() - before; got != 2 {
		t.Fatalf("codex ensures after removal = %d, want 2", got)
	}

	// 2. agy isolated home: ensures once, hits cache, and invalidates on disk edits.
	if runtime.GOOS == "windows" {
		return
	}
	beforeAgy := sharedIsoHomeCache.ensures.Load()
	agyEnv, err := IsolatedHomeEnv("agy", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantAgy := filepath.Join(makoHome, "home", "agy")
	if agyEnv["HOME"] != wantAgy {
		t.Fatalf("agy HOME = %q, want %q", agyEnv["HOME"], wantAgy)
	}
	if got := sharedIsoHomeCache.ensures.Load() - beforeAgy; got != 1 {
		t.Fatalf("agy initial ensures = %d, want 1", got)
	}
	// Repeated calls with varying existing ZDOTDIR/BASH_ENV hit cache while
	// still reflecting each caller's ZDOTDIR/BASH_ENV accurately.
	for i := range 10 {
		existing := map[string]string{"ZDOTDIR": filepath.Join(realHome, "z"), "BASH_ENV": filepath.Join(realHome, "b")}
		if i%2 == 0 {
			existing = nil
		}
		env, err := IsolatedHomeEnv("agy", existing)
		if err != nil {
			t.Fatal(err)
		}
		if env["HOME"] != wantAgy {
			t.Fatalf("cached agy HOME = %q, want %q", env["HOME"], wantAgy)
		}
		if existing != nil && (env[userZdotdirVar] != existing["ZDOTDIR"] || env[userBashEnvVar] != existing["BASH_ENV"]) {
			t.Fatalf("cached agy env dropped existing shell vars: %+v", env)
		}
		if existing == nil && (env[userZdotdirVar] != "" || env[userBashEnvVar] != "") {
			t.Fatalf("cached agy env leaked shell vars: %+v", env)
		}
	}
	if got := sharedIsoHomeCache.ensures.Load() - beforeAgy; got != 1 {
		t.Fatalf("agy ensures across 10 cached calls = %d, want 1", got)
	}

	// Removing .gitconfig from realHome invalidates cache and cleans up dangling symlink.
	if err := os.Remove(filepath.Join(realHome, ".gitconfig")); err != nil {
		t.Fatal(err)
	}
	if _, err := IsolatedHomeEnv("agy", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(wantAgy, ".gitconfig")); !os.IsNotExist(err) {
		t.Fatalf("dangling .gitconfig symlink remained after realHome removal: %v", err)
	}
	if got := sharedIsoHomeCache.ensures.Load() - beforeAgy; got != 2 {
		t.Fatalf("agy ensures after .gitconfig removal = %d, want 2", got)
	}

	// Tampering with .agy-shell/.zshenv invalidates cache and restores managed content.
	zshenvPath := filepath.Join(makoHome, "home", ".agy-shell", ".zshenv")
	if err := os.WriteFile(zshenvPath, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := IsolatedHomeEnv("agy", nil); err != nil {
		t.Fatal(err)
	}
	gotZsh, err := os.ReadFile(zshenvPath)
	if err != nil || string(gotZsh) != agyZshenv {
		t.Fatalf(".zshenv was not restored after tampering: %q (%v)", gotZsh, err)
	}
	if got := sharedIsoHomeCache.ensures.Load() - beforeAgy; got != 3 {
		t.Fatalf("agy ensures after .zshenv tamper = %d, want 3", got)
	}

	// Planting a non-allowlisted symlink inside agy's isolated home invalidates cache and purges it.
	if err := os.Symlink(realHome, filepath.Join(wantAgy, ".ssh")); err != nil {
		t.Fatal(err)
	}
	if _, err := IsolatedHomeEnv("agy", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(wantAgy, ".ssh")); !os.IsNotExist(err) {
		t.Fatalf("planted .ssh symlink was not purged: %v", err)
	}

	// Concurrent reads across agents remain race-free.
	var wg sync.WaitGroup
	for _, agentName := range []string{"codex", "claude", "agy"} {
		wg.Go(func() {
			for range 50 {
				env := IsolatedHomeEnvForAgent(agentName, true, nil)
				if len(env) == 0 {
					t.Errorf("empty isolated env for %s", agentName)
					return
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkIsolatedHomeEnvForAgent(b *testing.B) {
	realHome := b.TempDir()
	makoHome := b.TempDir()
	b.Setenv("HOME", realHome)
	b.Setenv("MAKO_HOME", makoHome)
	if err := os.WriteFile(filepath.Join(realHome, ".gitconfig"), []byte("[user]\nname = Bench\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	for _, name := range []string{"codex", "claude", "agy"} {
		if name == "agy" && runtime.GOOS == "windows" {
			continue
		}
		b.Run(name, func(b *testing.B) {
			// Warm cache.
			_ = IsolatedHomeEnvForAgent(name, true, nil)
			b.ReportAllocs()
			for b.Loop() {
				env := IsolatedHomeEnvForAgent(name, true, nil)
				if len(env) == 0 {
					b.Fatal("empty env")
				}
			}
		})
	}
}
