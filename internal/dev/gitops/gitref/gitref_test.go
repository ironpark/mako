package gitref

import (
	"testing"
)

func TestURLParsingAndConfigRemote(t *testing.T) {
	for raw, want := range map[string]string{
		"git@github.com:ironpark/mako.git":                 "github.com/ironpark/mako",
		"https://github.com/IronPark/Mako":                 "github.com/ironpark/mako",
		"ssh://git@Codeberg.org:2222/forgejo/forgejo.git":  "codeberg.org/forgejo/forgejo",
		"https://user:token@git.example.com:3000/team/app": "git.example.com/team/app",
		"file:///srv/git/team/app.git":                     "",
		"/srv/git/team/app.git":                            "",
	} {
		if got := URLRemote(raw); got != want {
			t.Errorf("URLRemote(%q) = %q, want %q", raw, got, want)
		}
	}
	for raw, want := range map[string]string{
		"git@github.com:ironpark/mako.git":                 "github.com/ironpark",
		"ssh://git@Codeberg.org:2222/forgejo/forgejo.git":  "codeberg.org/forgejo",
		"https://user:token@git.example.com:3000/team/app": "git.example.com/team",
		"file:///srv/git/team/app.git":                     "team",
		`C:\repos\team\app`:                                "team",
		"https://example.com/lonely.git":                   "",
	} {
		if got := URLOwner(raw); got != want {
			t.Errorf("URLOwner(%q) = %q, want %q", raw, got, want)
		}
	}

	cfg := []byte("[core]\n\tworktree = ../wt\n[remote \"upstream\"]\n\turl = https://github.com/golang/go.git\n[remote \"origin\"]\n\turl = git@github.com:ironpark/mako.git\n")
	owner, remote := ConfigRemote(cfg)
	if owner != "github.com/ironpark" || remote != "github.com/ironpark/mako" {
		t.Fatalf("ConfigRemote = (%q, %q)", owner, remote)
	}
	if wt := ConfigOption(cfg, "core", "", "worktree"); wt != "../wt" {
		t.Fatalf("ConfigOption(core.worktree) = %q, want ../wt", wt)
	}
}

func TestTextDiffAndCountLineChanges(t *testing.T) {
	lines := TextDiff("a\nb\nc\n", "a\nB\nc\n")
	if len(lines) < 4 || lines[0].GetOp() != "@" {
		t.Fatalf("TextDiff = %+v", lines)
	}
	add, del := CountLineChanges("a\nb\n", "a\nB\nd\n")
	if add != 2 || del != 1 {
		t.Fatalf("CountLineChanges = (%d, %d), want (2, 1)", add, del)
	}
}
