package plugin

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/uiblock"
)

// docs/plugins.md lists every method of the Host API and every kind of
// node, so that it cannot fall behind the schema.
func TestDocsListTheAPI(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../docs/plugins.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	for _, m := range hostapi.Methods() {
		if !strings.Contains(doc, "`"+m.Name) {
			t.Errorf("docs/plugins.md does not list %s", m.Name)
		}
	}
	for _, k := range uiblock.Kinds {
		if !strings.Contains(doc, "`"+k+"`") {
			t.Errorf("docs/plugins.md does not list the kind %s", k)
		}
	}
	for _, p := range hostapi.Permissions {
		if !strings.Contains(doc, "`"+p) {
			t.Errorf("docs/plugins.md does not list the permission %s", p)
		}
	}
}

// Its limits are those a plugin runs under.
func TestDocsGiveTheLimits(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../docs/plugins.md")
	if err != nil {
		t.Fatal(err)
	}
	doc, l := string(data), DefaultLimits
	for _, want := range []string{
		fmt.Sprintf("| Memory | %d MiB ", l.Memory>>20),
		fmt.Sprintf("limiter (%d MiB by default)", l.Memory>>20),
		fmt.Sprintf("| Time | %.0f s ", l.CPU.Seconds()),
		fmt.Sprintf("(%.0f s CPU / %.0f s wall by default)", l.CPU.Seconds(), l.Wall.Seconds()),
		fmt.Sprintf("a call takes %.0f s at most", l.Wall.Seconds()),
		fmt.Sprintf("| Failures | %d calls ", l.Failures),
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/plugins.md does not say %q", want)
		}
	}
}
