package gui

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A project's panels show each of its folders: a session in a subfolder
// resolves back to its root's folder (so sibling files stay visible under the
// root's label), while an external worktree keeps its own folder; the other
// roots show on own's node, else on a node the window reaches, named with that
// node; a lone folder shows alone.
func TestPanelsShowTheProjectsFolders(t *testing.T) {
	defs := []project{
		{ID: "product", Name: "Product", Roots: []projectRoot{
			{Label: "server", Locations: []fileRoot{{"mac", "/src/server"}}},
			{Locations: []fileRoot{{"box", "/home/me/web"}}},
			{Locations: []fileRoot{{"far", "/docs"}}},
		}},
		{ID: "solo", Name: "Solo", Roots: []projectRoot{
			{Locations: []fileRoot{{"mac", "/src/solo"}}},
		}},
	}
	nodes := []*protocol.Node{{Id: "mac", Name: "Mac"}, {Id: "box", Name: "Box"}}
	reach := func(id string) bool { return id != "far" }

	// Subfolder inside a multi-root project's root resolves to the root folder.
	own := fileRoot{"mac", "/src/server/api"}
	got := projectRoots(defs, nodes, own, placeIn(defs, own.Node, own.Path, "", ""), reach)
	want := panelRoots{Name: "Product", Own: 0, Roots: []panelRoot{
		{fileRoot{"mac", "/src/server"}, "server"},
		{fileRoot{"box", "/home/me/web"}, "web · Box"},
	}}
	if !deepEqual(got, want) {
		t.Fatalf("subfolder got %+v, want %+v", got, want)
	}

	// External git worktree placed at the root via its repo keeps its own worktree folder.
	wt := fileRoot{"mac", "/src/server-wt"}
	gotWT := projectRoots(defs, nodes, wt, placeIn(defs, wt.Node, wt.Path, "/src/server", ""), reach)
	wantWT := panelRoots{Name: "Product", Own: 0, Roots: []panelRoot{
		{wt, "server"},
		{fileRoot{"box", "/home/me/web"}, "web · Box"},
	}}
	if !deepEqual(gotWT, wantWT) {
		t.Fatalf("worktree got %+v, want %+v", gotWT, wantWT)
	}

	// Single-root project with a subfolder session also resolves to its root folder.
	soloSub := fileRoot{"mac", "/src/solo/.github/workflows"}
	if got := projectRoots(defs, nodes, soloSub, placeIn(defs, soloSub.Node, soloSub.Path, "", ""), reach); got.multi() || got.Roots[0].fileRoot != (fileRoot{"mac", "/src/solo"}) {
		t.Fatalf("single-root subfolder: %+v", got)
	}

	// Standalone folder outside any project stays itself.
	lone := fileRoot{"mac", "/elsewhere"}
	if got := projectRoots(defs, nodes, lone, placeIn(defs, lone.Node, lone.Path, "", ""), reach); got.multi() || got.Roots[0].fileRoot != lone {
		t.Fatalf("a lone folder: %+v", got)
	}

	// sessionProjectRoot lifts repo subfolders to the repo root while leaving worktrees intact.
	if p := sessionProjectRoot(&protocol.SessionInfo{Project: "/src/mako/.github/workflows", Repo: "/src/mako"}); p != "/src/mako" {
		t.Fatalf("sessionProjectRoot(subfolder) = %q, want /src/mako", p)
	}
	if p := sessionProjectRoot(&protocol.SessionInfo{Project: "/tmp/mako-wt", Repo: "/src/mako"}); p != "/tmp/mako-wt" {
		t.Fatalf("sessionProjectRoot(worktree) = %q, want /tmp/mako-wt", p)
	}
}

// A folder shows once though it is placed at one root and is another's:
// the Files tree keys its rows by folder, and a folder twice crashes it.
func TestPanelsShowAFolderOnce(t *testing.T) {
	defs := []project{{ID: "gg", Name: "GG", Roots: []projectRoot{
		{Locations: []fileRoot{{"mac", "/src/ggui"}}},
		{Locations: []fileRoot{{"mac", "/src/mako"}}},
		{Locations: []fileRoot{{"mac", "/src/ggui"}}},
	}}}
	reach := func(string) bool { return true }
	own := fileRoot{"mac", "/src/ggui"}
	// Placed at mako's root, as a session's placement would, it still
	// shows only once.
	got := projectRoots(defs, nil, own, placement{At: 0, Root: 1}, reach)
	seen := map[fileRoot]bool{}
	for _, r := range got.Roots {
		if seen[r.fileRoot] {
			t.Fatalf("%v shows twice: %+v", r.fileRoot, got.Roots)
		}
		seen[r.fileRoot] = true
	}
	if got.own() != own {
		t.Fatalf("own is %+v", got.own())
	}
}

// A linked git worktree nested inside the main repository (such as
// <repo>/.claude/worktrees/<name>) keeps its own worktree root rather than
// collapsing back to the main repository folder.
func TestNestedWorktreeKeepsItsOwnRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-q", "-m", "init")

	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	nestedWT := filepath.Join(repo, ".claude", "worktrees", "feat-x")
	runGit("worktree", "add", "-q", "-b", "feat/x", nestedWT, "main")
	nestedSub := filepath.Join(nestedWT, "pkg")
	if err := os.MkdirAll(nestedSub, 0o755); err != nil {
		t.Fatal(err)
	}

	realRepo, _ := filepath.EvalSymlinks(repo)
	realWT, _ := filepath.EvalSymlinks(nestedWT)

	// Plain subfolder collapses to the main repository root.
	if got := sessionProjectRoot(&protocol.SessionInfo{Project: sub, Repo: realRepo}); got != realRepo {
		t.Fatalf("sessionProjectRoot(sub) = %q, want %q", got, realRepo)
	}
	// Nested linked worktree (and its subfolder) resolves to the worktree root.
	if got := sessionProjectRoot(&protocol.SessionInfo{Project: nestedWT, Repo: realRepo}); got != realWT {
		t.Fatalf("sessionProjectRoot(nestedWT) = %q, want %q", got, realWT)
	}
	if got := sessionProjectRoot(&protocol.SessionInfo{Project: nestedSub, Repo: realRepo}); got != realWT {
		t.Fatalf("sessionProjectRoot(nestedSub) = %q, want %q", got, realWT)
	}
	// Explicit Worktree metadata keeps its path even for remote sessions (local=false).
	remoteNested := &protocol.SessionInfo{
		NodeId:   "remote",
		Project:  "/srv/mako/.worktrees/feat-y",
		Repo:     "/srv/mako",
		Worktree: &protocol.Worktree{Repo: "/srv/mako", Path: "/srv/mako/.worktrees/feat-y", Branch: "feat/y"},
	}
	if got := sessionProjectRootFor(remoteNested, false); got != "/srv/mako/.worktrees/feat-y" {
		t.Fatalf("sessionProjectRootFor(remote nested worktree) = %q", got)
	}

	// projectRoots also keeps the nested linked worktree rather than collapsing to the project location.
	defs := []project{{ID: "mako", Name: "Mako", Roots: []projectRoot{
		{Locations: []fileRoot{{"mac", realRepo}}},
	}}}
	pl := placeIn(defs, "mac", nestedWT, realRepo, "")
	got := projectRoots(defs, nil, fileRoot{"mac", nestedWT}, pl, func(string) bool { return true })
	if got.own() != (fileRoot{"mac", realWT}) {
		t.Fatalf("projectRoots(nestedWT).own() = %+v, want %+v", got.own(), fileRoot{"mac", realWT})
	}
	gotSub := projectRoots(defs, nil, fileRoot{"mac", sub}, placeIn(defs, "mac", sub, realRepo, ""), func(string) bool { return true })
	if gotSub.own() != (fileRoot{"mac", realRepo}) {
		t.Fatalf("projectRoots(sub).own() = %+v, want %+v", gotSub.own(), fileRoot{"mac", realRepo})
	}
}

func TestMonorepoSubfolderProjectRootDoesNotEscape(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	mono := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", mono}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	webSrc := filepath.Join(mono, "web", "src")
	if err := os.MkdirAll(webSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webSrc, "index.ts"), []byte("export {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")

	webRoot := filepath.Join(mono, "web")
	realWeb, _ := filepath.EvalSymlinks(webRoot)
	realWebSrc := filepath.Join(realWeb, "src")

	// nestedWorkTreeRoot must not escape upward to the monorepo ancestor.
	if wt := nestedWorkTreeRoot(realWebSrc, realWeb); wt != "" {
		t.Fatalf("nestedWorkTreeRoot(%s, %s) = %q, want empty", realWebSrc, realWeb, wt)
	}

	defs := []project{{ID: "web", Name: "Web", Roots: []projectRoot{
		{Locations: []fileRoot{{"mac", realWeb}}},
	}}}
	got := projectRoots(defs, nil, fileRoot{"mac", realWebSrc}, placeIn(defs, "mac", realWebSrc, "", ""), func(string) bool { return true })
	if got.own() != (fileRoot{"mac", realWeb}) {
		t.Fatalf("projectRoots(monorepo subfolder).own() = %+v, want %+v", got.own(), fileRoot{"mac", realWeb})
	}

	// A linked worktree genuinely nested beneath the monorepo subfolder still resolves to itself.
	nestedWT := filepath.Join(webRoot, ".worktrees", "feat-web")
	runGit("worktree", "add", "-q", "-b", "feat/web", nestedWT, "main")
	realNestedWT, _ := filepath.EvalSymlinks(nestedWT)
	if wt := nestedWorkTreeRoot(nestedWT, realWeb); wt != realNestedWT {
		t.Fatalf("nestedWorkTreeRoot(nestedWT, web) = %q, want %q", wt, realNestedWT)
	}
}

func TestSameRealOrCleanRespectsLocalFlag(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skip("symlinks unavailable:", err)
	}

	if !sameRealOrClean(linkDir, realDir, true) {
		t.Fatal("sameRealOrClean(local=true) should resolve local symlink")
	}
	if sameRealOrClean(linkDir, realDir, false) {
		t.Fatal("sameRealOrClean(local=false) must not run local EvalSymlinks on remote paths")
	}
	if !sameRealOrClean(realDir+"/.", realDir, false) {
		t.Fatal("sameRealOrClean(local=false) should still match cleaned identical paths")
	}
}
