package skills

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

func TestBuiltinSkillsHaveFrontmatterFoldersAndMarker(t *testing.T) {
	t.Parallel()
	list := Builtin()
	wantNames := []string{"mako"}
	if got := Names(); !slices.Equal(got, wantNames) {
		t.Fatalf("Names() = %v, want %v", got, wantNames)
	}
	sk := list[0]
	text := string(sk.Content)
	if !strings.HasPrefix(text, "---\nname: "+sk.Name+"\n") {
		t.Errorf("%s missing expected YAML frontmatter name", sk.Name)
	}
	if sk.Description == "" || strings.HasPrefix(sk.Description, ">") {
		t.Errorf("%s frontmatter folded description not parsed: %q", sk.Name, sk.Description)
	}
	if !strings.Contains(text, ManagedMarker) {
		t.Errorf("%s missing ManagedMarker %q", sk.Name, ManagedMarker)
	}
	wantFiles := []string{
		"SKILL.md",
		"cli/projects-and-agents.md",
		"meta-prompts/scripting.md",
		"meta-prompts/syntax.md",
		"plugins/authoring.md",
		"plugins/ui-components.md",
	}
	var gotFiles []string
	for _, f := range sk.Files {
		gotFiles = append(gotFiles, f.Path)
		if !strings.Contains(string(f.Content), ManagedMarker) {
			t.Errorf("%s/%s missing ManagedMarker", sk.Name, f.Path)
		}
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("mako skill files = %v, want %v", gotFiles, wantFiles)
	}
}

func TestSyncToDirInstallsUpdatesPreservesUserOverridesAndPrunesLegacy(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	root := t.TempDir()

	// Seed a legacy managed mako-plugin skill (should be pruned) and a
	// manually-authored legacy mako-template skill without ManagedMarker (must stay).
	legacyPlugin := filepath.Join(root, "mako-plugin", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(legacyPlugin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPlugin, []byte("old managed\n"+ManagedMarker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	legacyTmpl := filepath.Join(root, "mako-template", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(legacyTmpl), 0o755); err != nil {
		t.Fatal(err)
	}
	manualLegacy := "---\nname: mako-template\ndescription: custom\n---\nUser custom legacy skill\n"
	if err := os.WriteFile(legacyTmpl, []byte(manualLegacy), 0o644); err != nil {
		t.Fatal(err)
	}

	// Initial install creates the unified multi-folder mako skill and prunes managed legacy.
	if err := SyncToDir(root); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"SKILL.md", "cli/projects-and-agents.md", "meta-prompts/scripting.md", "meta-prompts/syntax.md", "plugins/authoring.md", "plugins/ui-components.md"} {
		b, err := os.ReadFile(filepath.Join(root, "mako", filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("missing installed file mako/%s: %v", rel, err)
		}
		if !strings.Contains(string(b), ManagedMarker) {
			t.Fatalf("installed file mako/%s missing marker", rel)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "mako-plugin")); !os.IsNotExist(err) {
		t.Fatalf("managed legacy mako-plugin should have been pruned, stat err=%v", err)
	}
	gotManual, err := os.ReadFile(legacyTmpl)
	if err != nil || string(gotManual) != manualLegacy {
		t.Fatalf("manually placed legacy mako-template was altered: (%q, %v)", string(gotManual), err)
	}

	// An older managed file inside mako/ is refreshed on sync, while a user-edited
	// file without ManagedMarker is preserved untouched.
	managedSub := filepath.Join(root, "mako", "plugins", "authoring.md")
	wantManaged, err := os.ReadFile(managedSub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedSub, []byte("old managed\n"+ManagedMarker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userSub := filepath.Join(root, "mako", "cli", "projects-and-agents.md")
	customCLI := "# My custom CLI notes\n"
	if err := os.WriteFile(userSub, []byte(customCLI), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SyncToDir(root); err != nil {
		t.Fatal(err)
	}
	gotManaged, _ := os.ReadFile(managedSub)
	if !bytes.Equal(gotManaged, wantManaged) {
		t.Fatalf("managed plugins/authoring.md was not refreshed: %s", string(gotManaged))
	}
	gotUser, _ := os.ReadFile(userSub)
	if string(gotUser) != customCLI {
		t.Fatalf("user-customized cli/projects-and-agents.md was overwritten:\n%s", string(gotUser))
	}
}

func TestEnsureAgentSkillsResolvesPerAgentEnv(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	// opencode reads XDG_CONFIG_HOME first, from the session or the
	// daemon's own environment (set on CI runners): clear it so the HOME
	// cases below hold everywhere.
	t.Setenv("XDG_CONFIG_HOME", "")
	agyHome := t.TempDir()
	claudeDir := t.TempDir()
	codexDir := t.TempDir()

	if err := EnsureAgentSkills("agy", map[string]string{"HOME": agyHome}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("claude", map[string]string{"CLAUDE_CONFIG_DIR": claudeDir}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("codex", map[string]string{"CODEX_HOME": codexDir}); err != nil {
		t.Fatal(err)
	}
	piDir := t.TempDir()
	piHome := t.TempDir()
	ompDir := t.TempDir()
	ompHome := t.TempDir()
	omoDir := t.TempDir()
	omoHome := t.TempDir()
	openCodeHome := t.TempDir()

	for _, name := range []string{"omp", "omo"} {
		if !slices.Contains(SupportedAgents, name) {
			t.Fatalf("SupportedAgents missing %q: %v", name, SupportedAgents)
		}
	}
	if err := EnsureAgentSkills("pi", map[string]string{"PI_CODING_AGENT_DIR": piDir}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("pi", map[string]string{"HOME": piHome, "PI_CODING_AGENT_DIR": ""}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("omp", map[string]string{"PI_CODING_AGENT_DIR": ompDir}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("omp", map[string]string{"HOME": ompHome, "PI_CODING_AGENT_DIR": ""}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("omo", map[string]string{"OMO_CODING_AGENT_DIR": omoDir}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("omo", map[string]string{"HOME": omoHome, "OMO_CODING_AGENT_DIR": ""}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("opencode", map[string]string{"HOME": openCodeHome}); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{
		filepath.Join(agyHome, ".gemini", "config", "skills", "mako", "SKILL.md"),
		filepath.Join(agyHome, ".gemini", "config", "skills", "mako", "cli", "projects-and-agents.md"),
		filepath.Join(claudeDir, "skills", "mako", "SKILL.md"),
		filepath.Join(claudeDir, "skills", "mako", "plugins", "authoring.md"),
		filepath.Join(codexDir, "skills", "mako", "SKILL.md"),
		filepath.Join(codexDir, "skills", "mako", "meta-prompts", "syntax.md"),
		filepath.Join(piDir, "skills", "mako", "SKILL.md"),
		filepath.Join(piHome, ".pi", "agent", "skills", "mako", "SKILL.md"),
		filepath.Join(ompDir, "skills", "mako", "SKILL.md"),
		filepath.Join(ompHome, ".omp", "agent", "skills", "mako", "SKILL.md"),
		filepath.Join(omoDir, "skills", "mako", "SKILL.md"),
		filepath.Join(omoHome, ".omo", "agent", "skills", "mako", "SKILL.md"),
		filepath.Join(openCodeHome, ".config", "opencode", "skills", "mako", "SKILL.md"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected skill at %s: %v", p, err)
		}
	}
}

func TestSaveAndResetOverrideSyncsToAgents(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	agentDir := t.TempDir()

	// Initial sync writes the embedded default.
	if err := SyncToDir(agentDir); err != nil {
		t.Fatal(err)
	}
	sk, ok := EffectiveByName("mako")
	if !ok || sk.Customized {
		t.Fatalf("initial EffectiveByName = (%+v, %v), want not customized", sk, ok)
	}

	// Saving an override on SKILL.md and a subfolder file updates Effective() and syncs.
	custom := "---\nname: mako\ndescription: Custom workflow\n---\nEdited body\n"
	if err := SaveOverride("mako", []byte(custom)); err != nil {
		t.Fatalf("SaveOverride: %v", err)
	}
	customCLI := "# Custom CLI guide\n"
	if err := SaveOverrideFile("mako", "cli/projects-and-agents.md", []byte(customCLI)); err != nil {
		t.Fatalf("SaveOverrideFile: %v", err)
	}
	sk, ok = EffectiveByName("mako")
	if !ok || !sk.Customized || sk.Description != "Custom workflow" || string(sk.Content) != custom {
		t.Fatalf("after SaveOverride: %+v", sk)
	}
	cliFile, ok := sk.File("cli/projects-and-agents.md")
	if !ok || !cliFile.Customized || string(cliFile.Content) != customCLI {
		t.Fatalf("after SaveOverrideFile: %+v", cliFile)
	}
	if err := SyncToDir(agentDir); err != nil {
		t.Fatal(err)
	}
	synced, err := os.ReadFile(filepath.Join(agentDir, "mako", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(synced), "Edited body") || !strings.Contains(string(synced), ManagedMarker) {
		t.Fatalf("synced agent skill missing edited body or marker:\n%s", string(synced))
	}
	syncedCLI, err := os.ReadFile(filepath.Join(agentDir, "mako", "cli", "projects-and-agents.md"))
	if err != nil || !strings.Contains(string(syncedCLI), "Custom CLI guide") {
		t.Fatalf("synced subfile missing custom body: (%q, %v)", string(syncedCLI), err)
	}

	// Resetting removes all overrides and restores embedded defaults on next sync.
	if err := ResetOverride("mako"); err != nil {
		t.Fatalf("ResetOverride: %v", err)
	}
	sk, ok = EffectiveByName("mako")
	if !ok || sk.Customized {
		t.Fatalf("after ResetOverride: %+v, want not customized", sk)
	}
	if err := SyncToDir(agentDir); err != nil {
		t.Fatal(err)
	}
	restored, _ := os.ReadFile(filepath.Join(agentDir, "mako", "SKILL.md"))
	if strings.Contains(string(restored), "Edited body") {
		t.Fatalf("expected built-in content restored, got:\n%s", string(restored))
	}
	restoredCLI, _ := os.ReadFile(filepath.Join(agentDir, "mako", "cli", "projects-and-agents.md"))
	if strings.Contains(string(restoredCLI), "Custom CLI guide") {
		t.Fatalf("expected built-in subfile restored, got:\n%s", string(restoredCLI))
	}
}

func TestSyncAndSaveOverrideConcurrent(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	agentDir := t.TempDir()

	const workers = 8
	errs := make(chan error, workers*2)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			content := []byte("---\nname: mako\ndescription: concurrent\n---\nBody " + string(rune('A'+i)) + "\n")
			errs <- SaveOverride("mako", content)
		}(i)
		go func() {
			defer wg.Done()
			errs <- SyncToDir(agentDir)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent skill operation failed: %v", err)
		}
	}
	if err := SyncToDir(agentDir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(makoHome, "skills", "mako"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "SKILL.md" {
			t.Fatalf("unexpected leftover temp file %q", e.Name())
		}
	}
}

// A selector the agent's env sets empty (CLAUDE_CONFIG_DIR=$MISSING, say)
// is empty for the agent, so its skills are under its HOME, not under the
// daemon's own selector.
func TestAgentSkillsDirsTakeAnEmptyOverrideAsTheAgentDoes(t *testing.T) {
	ambient, home := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", ambient)
	t.Setenv("CODEX_HOME", ambient)
	for agentName, want := range map[string]string{
		"claude": filepath.Join(home, ".claude", "skills"),
		"codex":  filepath.Join(home, ".codex", "skills"),
	} {
		env := map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": "", "CODEX_HOME": ""}
		if got := AgentSkillsDirs(agentName, env); len(got) != 1 || got[0] != want {
			t.Errorf("%s: dirs = %v, want [%s]", agentName, got, want)
		}
	}
	if got := AgentSkillsDirs("claude", map[string]string{"HOME": home}); len(got) != 1 || got[0] != filepath.Join(ambient, "skills") {
		t.Errorf("an unset selector: dirs = %v, want the daemon's %s", got, ambient)
	}
}

// opencode's skills go under XDG_CONFIG_HOME when it is set, from the
// session's environment first and then the daemon's, as opencode reads it.
func TestOpenCodeSkillsFollowXDGConfigHome(t *testing.T) {
	home, xdg, sessionXDG := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	want := filepath.Join(xdg, "opencode", "skills")
	if got := AgentSkillsDirs("opencode", map[string]string{"HOME": home}); len(got) != 1 || got[0] != want {
		t.Fatalf("daemon XDG_CONFIG_HOME: dirs = %v, want [%s]", got, want)
	}
	want = filepath.Join(sessionXDG, "opencode", "skills")
	if got := AgentSkillsDirs("opencode", map[string]string{"HOME": home, "XDG_CONFIG_HOME": sessionXDG}); len(got) != 1 || got[0] != want {
		t.Fatalf("session XDG_CONFIG_HOME: dirs = %v, want [%s]", got, want)
	}
}

func TestBuiltinCacheImmutabilityAndLookup(t *testing.T) {
	pristine := Builtin()
	if len(pristine) == 0 {
		t.Fatal("expected built-in skills")
	}
	wantName := pristine[0].Name
	wantDesc := pristine[0].Description
	wantRoot := bytes.Clone(pristine[0].Content)
	wantFileCount := len(pristine[0].Files)
	wantSubPath := pristine[0].Files[1].Path
	wantSubContent := bytes.Clone(pristine[0].Files[1].Content)

	// Verify O(1) lookup and path normalization on BuiltinByName / BuiltinFile.
	if _, ok := BuiltinByName("does-not-exist"); ok {
		t.Fatal("expected unknown skill lookup to return false")
	}
	for _, rel := range []string{"", ".", "SKILL.md", "./SKILL.md"} {
		f, ok := BuiltinFile(wantName, rel)
		if !ok || f.Path != "SKILL.md" || !bytes.Equal(f.Content, wantRoot) {
			t.Fatalf("BuiltinFile(%q, %q) = (%q, %v), want SKILL.md", wantName, rel, f.Path, ok)
		}
	}
	backslashPath := "./" + strings.ReplaceAll(wantSubPath, "/", `\`)
	if f, ok := BuiltinFile(wantName, backslashPath); !ok || f.Path != wantSubPath || !bytes.Equal(f.Content, wantSubContent) {
		t.Fatalf("BuiltinFile(%q, %q) = (%q, %v), want %q", wantName, backslashPath, f.Path, ok, wantSubPath)
	}
	if _, ok := BuiltinFile(wantName, "nonexistent.md"); ok {
		t.Fatal("expected nonexistent BuiltinFile to return false")
	}
	if _, ok := BuiltinFile("does-not-exist", "SKILL.md"); ok {
		t.Fatal("expected unknown skill BuiltinFile to return false")
	}

	// Mutate every returned slice and byte buffer across all public entry points.
	mutList := Builtin()
	mutList[0].Name = "mutated"
	mutList[0].Description = "mutated"
	mutList[0].Content[0] ^= 0xff
	mutList[0].Files[0].Path = "mutated"
	mutList[0].Files[0].Content[0] ^= 0xff
	mutList[0].Files[1].Content[0] ^= 0xff
	mutList[0].Files = nil

	mutSk, ok := BuiltinByName(wantName)
	if !ok {
		t.Fatalf("BuiltinByName(%q) failed", wantName)
	}
	mutSk.Content[0] ^= 0xff
	mutSk.Files[0].Content[0] ^= 0xff
	mutSk.Files[1].Content[0] ^= 0xff

	mutFile, ok := BuiltinFile(wantName, wantSubPath)
	if !ok {
		t.Fatalf("BuiltinFile(%q, %q) failed", wantName, wantSubPath)
	}
	mutFile.Content[0] ^= 0xff

	mutNames := Names()
	mutNames[0] = "mutated"

	mutEff := EffectiveFrom("")
	mutEff[0].Content[0] ^= 0xff
	mutEff[0].Files[0].Content[0] ^= 0xff
	mutEff[0].Files[1].Content[0] ^= 0xff

	// Verify the cached built-in catalog remained completely untouched.
	after := Builtin()
	if len(after) != len(pristine) || after[0].Name != wantName || after[0].Description != wantDesc {
		t.Fatalf("cached skill metadata mutated: %+v", after[0])
	}
	if !bytes.Equal(after[0].Content, wantRoot) {
		t.Fatal("cached SKILL.md Content mutated")
	}
	if len(after[0].Files) != wantFileCount || after[0].Files[0].Path != "SKILL.md" || !bytes.Equal(after[0].Files[0].Content, wantRoot) {
		t.Fatal("cached Files[0] mutated")
	}
	if after[0].Files[1].Path != wantSubPath || !bytes.Equal(after[0].Files[1].Content, wantSubContent) {
		t.Fatalf("cached Files[1] (%s) mutated", wantSubPath)
	}
	if gotNames := Names(); !slices.Equal(gotNames, []string{wantName}) {
		t.Fatalf("Names() mutated: got %v, want [%s]", gotNames, wantName)
	}

	// Verify unknown built-in lookup (as done for LegacyBuiltinNames in
	// SyncFromOverridesDir) performs zero allocations.
	if allocs := testing.AllocsPerRun(100, func() {
		if _, ok := BuiltinByName("mako-plugin"); ok {
			t.Fatal("unexpected legacy builtin match")
		}
	}); allocs != 0 {
		t.Errorf("BuiltinByName(miss) allocated %v times, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if loadBuiltinCatalog().hasFile(wantName, "SKILL.md") != true {
			t.Fatal("expected hasFile hit")
		}
	}); allocs != 0 {
		t.Errorf("hasFile(hit) allocated %v times, want 0", allocs)
	}
}

func TestBuildBuiltinCatalogFilteringAndSorting(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"builtin/z-skill/SKILL.md":    {Data: []byte("---\nname: z-skill\ndescription: Z desc\n---\nbody\n")},
		"builtin/z-skill/.hidden.md":  {Data: []byte("hidden")},
		"builtin/z-skill/sub/b.md":    {Data: []byte("b")},
		"builtin/z-skill/sub/a.md":    {Data: []byte("a")},
		"builtin/a-skill/SKILL.md":    {Data: []byte("---\nname: a-skill\ndescription: A desc\n---\n" + ManagedMarker + "\n")},
		"builtin/no-root/other.md":    {Data: []byte("ignored without SKILL.md")},
		"builtin/empty-root/SKILL.md": {Data: nil},
		"builtin/stray-file.txt":      {Data: []byte("ignored")},
	}
	cat := buildBuiltinCatalog(fsys)
	if !slices.Equal(cat.names, []string{"a-skill", "z-skill"}) {
		t.Fatalf("names = %v, want [a-skill z-skill]", cat.names)
	}
	z := cat.byName["z-skill"]
	var gotPaths []string
	for _, f := range z.skill.Files {
		gotPaths = append(gotPaths, f.Path)
	}
	if !slices.Equal(gotPaths, []string{"SKILL.md", "sub/a.md", "sub/b.md"}) {
		t.Fatalf("z-skill files = %v, want [SKILL.md sub/a.md sub/b.md]", gotPaths)
	}
	if !bytes.Contains(z.files[0].managedContent, managedMarkerBytes) {
		t.Fatal("expected precomputed managedContent to include ManagedMarker")
	}
}

func TestBuiltinConcurrentAccessAndMutation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	wantRoot, ok := BuiltinFile("mako", "SKILL.md")
	if !ok {
		t.Fatal("missing built-in mako/SKILL.md")
	}

	const goroutines = 16
	const iters = 32
	var wg sync.WaitGroup
	errs := make(chan string, goroutines)
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iters {
				list := Builtin()
				if len(list) == 0 || !bytes.Equal(list[0].Content, wantRoot.Content) {
					errs <- "Builtin() content mismatch"
					return
				}
				list[0].Content[0] ^= 0xff
				list[0].Files[0].Content[0] ^= 0xff

				sk, ok := BuiltinByName("mako")
				if !ok || !bytes.Equal(sk.Content, wantRoot.Content) {
					errs <- "BuiltinByName() content mismatch"
					return
				}
				sk.Content[0] ^= 0xff

				f, ok := BuiltinFile("mako", "SKILL.md")
				if !ok || !bytes.Equal(f.Content, wantRoot.Content) {
					errs <- "BuiltinFile() content mismatch"
					return
				}
				f.Content[0] ^= 0xff

				names := Names()
				if len(names) == 0 || names[0] != "mako" {
					errs <- "Names() mismatch"
					return
				}
				names[0] = "corrupted"

				eff, ok := EffectiveByName("mako")
				if !ok || !bytes.Equal(eff.Content, wantRoot.Content) {
					errs <- "EffectiveByName() content mismatch"
					return
				}
				eff.Content[0] ^= 0xff
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}
