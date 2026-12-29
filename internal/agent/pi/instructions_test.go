package pi

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestPiAndOMPInstructionDelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		drv  agent.Driver
	}{
		{"pi", New()},
		{"omo", NewOMO()},
		{"omp", NewOMP()},
	} {
		if got := agent.InstructionDeliveryOf(tc.drv); got != agent.DeliverySystemAppend {
			t.Errorf("%s InstructionDeliveryOf = %v, want %v", tc.name, got, agent.DeliverySystemAppend)
		}
	}
}

func TestPiAndOMPWithInstructions(t *testing.T) {
	for _, tc := range []struct {
		name string
		drv  agent.InstructionDeliverer
		bin  string
	}{
		{"pi", New(), "pi"},
		{"omo", NewOMO(), "omo"},
		{"omp", NewOMP(), "omp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Empty text no-op.
			lEmpty := agent.Launch{Command: []string{tc.bin, "--model", "m"}}
			if tc.drv.WithInstructions(&lEmpty, "  \n ", "") {
				t.Fatal("empty text returned true")
			}
			if !slices.Equal(lEmpty.Command, []string{tc.bin, "--model", "m"}) {
				t.Fatalf("empty text mutated command: %q", lEmpty.Command)
			}

			// Fresh launch inserts --append-system-prompt right after binary.
			lFresh := agent.Launch{Command: []string{tc.bin, "--model", "m", "hello"}}
			if !tc.drv.WithInstructions(&lFresh, "mako rule", "") {
				t.Fatal("fresh WithInstructions returned false")
			}
			wantFresh := []string{tc.bin, "--append-system-prompt", "mako rule", "--model", "m", "hello"}
			if !slices.Equal(lFresh.Command, wantFresh) {
				t.Fatalf("fresh command = %q, want %q", lFresh.Command, wantFresh)
			}

			// Existing user flags (both separate and = forms): last user value wins
			// and merges ahead of Mako text, collapsing duplicates and preserving "--".
			lMerge := agent.Launch{Command: []string{
				tc.bin,
				"--model", "m",
				"--append-system-prompt", "older user rule",
				"--system-prompt", "--append-system-prompt",
				"--append-system-prompt=latest user rule\n",
				"--", "--append-system-prompt", "positional",
			}}
			if !tc.drv.WithInstructions(&lMerge, "mako rule", "") {
				t.Fatal("merge WithInstructions returned false")
			}
			wantMerge := []string{
				tc.bin,
				"--model", "m",
				"--append-system-prompt", "latest user rule\n\nmako rule",
				"--system-prompt", "--append-system-prompt",
				"--", "--append-system-prompt", "positional",
			}
			if !slices.Equal(lMerge.Command, wantMerge) {
				t.Fatalf("merged command = %q, want %q", lMerge.Command, wantMerge)
			}

			// Dangling flag fails closed without mutating l.Command.
			origDangling := []string{tc.bin, "--model", "m", "--append-system-prompt"}
			lDangling := agent.Launch{Command: slices.Clone(origDangling)}
			if tc.drv.WithInstructions(&lDangling, "mako rule", "") {
				t.Fatal("dangling flag returned true")
			}
			if !slices.Equal(lDangling.Command, origDangling) {
				t.Fatalf("dangling flag mutated command: %q", lDangling.Command)
			}
		})
	}
}

func FuzzPiWithInstructions(f *testing.F) {
	f.Add("--append-system-prompt\x00user\x00--model\x00m", "mako")
	f.Add("--system-prompt\x00--append-system-prompt\x00--\x00--append-system-prompt\x00pos", "mako")
	f.Add("--append-system-prompt=a\x00--append-system-prompt=b", "mako")

	a := NewOMP()
	f.Fuzz(func(t *testing.T, rawArgs, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		var args []string
		if rawArgs != "" {
			args = strings.Split(rawArgs, "\x00")
		}
		orig := append([]string{"omp"}, args...)
		l := agent.Launch{Command: slices.Clone(orig)}
		ok := a.WithInstructions(&l, text, "")
		if !ok {
			if !slices.Equal(l.Command, orig) {
				t.Fatalf("failed WithInstructions mutated command: %q vs %q", l.Command, orig)
			}
			return
		}
		// Exactly one --append-system-prompt before "--", ending with text.
		found := 0
		for i := 1; i < len(l.Command); i++ {
			if l.Command[i] == "--" {
				break
			}
			if l.Command[i] == appendSystemPromptFlag && i+1 < len(l.Command) {
				found++
				if !strings.HasSuffix(l.Command[i+1], text) {
					t.Fatalf("flag value %q does not end with %q", l.Command[i+1], text)
				}
				i++
				continue
			}
			if strings.HasPrefix(l.Command[i], "-") && !strings.Contains(l.Command[i], "=") && a.takesNextValue(l.Command[i]) {
				i++
			}
		}
		if found != 1 {
			t.Fatalf("expected 1 %s before --, got %d in %q", appendSystemPromptFlag, found, l.Command)
		}
	})
}
