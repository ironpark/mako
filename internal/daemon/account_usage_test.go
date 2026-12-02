package daemon

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
)

func TestBuildAccountUsageSpecsPopulatesAgySignInNote(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "/dev/pts/9")

	configured := map[string]agentspec.Agent{
		"claude": {Command: []string{"claude"}},
		"codex":  {Command: []string{"codex"}},
		"agy":    {Command: []string{"agy"}},
	}
	specs := buildAccountUsageSpecs(configured, false)
	if len(specs) != 3 {
		t.Fatalf("specs len = %d, want 3", len(specs))
	}
	for _, s := range specs {
		switch s.Name {
		case "agy":
			if !strings.Contains(s.SignInNote, "SSH_TTY") {
				t.Fatalf("agy SignInNote = %q, want mention of SSH_TTY", s.SignInNote)
			}
		case "claude", "codex":
			if s.SignInNote != "" {
				t.Fatalf("%s SignInNote = %q, want empty", s.Name, s.SignInNote)
			}
		}
	}
}
