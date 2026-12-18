//go:generate homun gen

package uiblock_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock"
	"google.golang.org/protobuf/proto"
)

type synthUINode struct {
	Kind     string         `json:"kind"`
	Key      string         `json:"key,omitempty"`
	Text     string         `json:"text,omitempty"`
	Tone     string         `json:"tone,omitempty"`
	Variant  string         `json:"variant,omitempty"`
	URL      string         `json:"url,omitempty"`
	Height   float64        `json:"height,omitempty"`
	Checked  bool           `json:"checked,omitempty"`
	Disabled bool           `json:"disabled,omitempty"`
	Children []*synthUINode `json:"children,omitempty"`
}

func genSynthText() homun.Gen[string] {
	return gen.OneOf("hello", "status ok", "build passed", "line 1", "item", "a\u202eb")
}

func genSynthURL() homun.Gen[string] {
	return gen.OneOf(
		"https://example.com/docs",
		"http://localhost:3000/app",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"",
	)
}

func _(n *synthUINode) {
	spec.Struct(n, spec.Name("SynthUINode"))
	spec.OneOf(&n.Kind, "column", "column", "row", "row", "text", "button", "pill", "checkbox", "divider", "browser")
	spec.Len(&n.Key, 0, 8)
	spec.Custom(&n.Text, genSynthText)
	spec.OneOf(&n.Tone, "", "muted", "accent", "success", "danger")
	spec.OneOf(&n.Variant, "", "minimal", "primary", "invalid-variant")
	spec.Custom(&n.URL, genSynthURL)
	spec.Range(&n.Height, 0.0, 1400.0)
	spec.Len(&n.Children, 0, 3)
}

func normalizeSynthNode(n *synthUINode, idx *int, allowInvalid bool) *synthUINode {
	if n == nil {
		return nil
	}
	*idx++
	cp := &synthUINode{
		Kind: n.Kind,
		Key:  "k" + string(rune('a'+(*idx%26))) + string(rune('0'+(*idx%10))),
	}
	safeText := strings.ReplaceAll(n.Text, "\u202e", "")
	if allowInvalid {
		safeText = n.Text
	}
	switch n.Kind {
	case "column", "row":
		for _, ch := range n.Children {
			if norm := normalizeSynthNode(ch, idx, allowInvalid); norm != nil {
				cp.Children = append(cp.Children, norm)
			}
		}
	case "text":
		cp.Text = safeText
		cp.Tone = n.Tone
	case "button":
		cp.Text = safeText
		if cp.Text == "" {
			cp.Text = "Run"
		}
		cp.Disabled = n.Disabled
	case "pill":
		cp.Text = safeText
		if cp.Text == "" {
			cp.Text = "OK"
		}
		cp.Tone = n.Tone
	case "checkbox":
		cp.Text = safeText
		cp.Checked = n.Checked
		cp.Disabled = n.Disabled
	case "divider":
	case "browser":
		if allowInvalid {
			cp.URL = n.URL
			cp.Height = n.Height
			cp.Variant = n.Variant
		} else {
			cp.URL = "https://example.com/view"
			cp.Height = 320
			if n.Variant == "minimal" {
				cp.Variant = "minimal"
			}
		}
	}
	return cp
}

func checkUIBlockRoundTrip(t *homun.T) {
	nodeGen := DefaultSynthUINodeGens()
	nodeGen.MaxDepth = 3
	g := nodeGen.Gen()

	rawA := t.Draw("node_a", g)
	rawB := t.Draw("node_b", g)

	// 1. Valid normalized trees MUST parse deterministically and survive DiffUi -> ApplyUi exact round-trip.
	idxA, idxB := 0, 100
	a := normalizeSynthNode(&rawA, &idxA, false)
	b := normalizeSynthNode(&rawB, &idxB, false)

	bytesA, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal a: %v", err)
	}
	bytesB, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal b: %v", err)
	}

	treeA1, err := uiblock.Read(bytesA)
	if err != nil {
		t.Fatalf("Read(a) failed on valid normalized tree: %v\njson=%s", err, bytesA)
	}
	treeA2, err := uiblock.Read(bytesA)
	if err != nil {
		t.Fatalf("second Read(a) failed: %v", err)
	}
	if !proto.Equal(treeA1.Root, treeA2.Root) {
		t.Fatalf("Read(a) is not deterministic")
	}

	treeB, err := uiblock.Read(bytesB)
	if err != nil {
		t.Fatalf("Read(b) failed on valid normalized tree: %v\njson=%s", err, bytesB)
	}

	// DiffUi -> ApplyUi must reproduce treeB.Root identically without mutating treeA1.Root.
	snapA := proto.CloneOf(treeA1.Root)
	ops := protocol.DiffUi(treeA1.Root, treeB.Root)
	applied, err := protocol.ApplyUi(treeA1.Root, ops)
	if err != nil {
		t.Fatalf("ApplyUi(a, DiffUi(a, b)) failed: %v", err)
	}
	if !proto.Equal(applied, treeB.Root) {
		t.Fatalf("ApplyUi(a, DiffUi(a, b)) diverged from b")
	}
	if !proto.Equal(treeA1.Root, snapA) {
		t.Fatalf("ApplyUi mutated original root a")
	}

	// 2. Unsanitized generated tree: bidi spoofing or non-http browser URL MUST fail closed.
	idxRaw := 200
	dirty := normalizeSynthNode(&rawA, &idxRaw, true)
	dirtyBytes, err := json.Marshal(dirty)
	if err != nil {
		t.Fatalf("marshal dirty: %v", err)
	}
	_, dirtyErr := uiblock.Read(dirtyBytes)
	hasBidi := strings.Contains(string(dirtyBytes), `\u202e`) || strings.ContainsRune(string(dirtyBytes), '\u202e')
	hasBadBrowserScheme := strings.Contains(string(dirtyBytes), `"javascript:`) || strings.Contains(string(dirtyBytes), `"file:///`)
	if (hasBidi || hasBadBrowserScheme) && dirtyErr == nil {
		t.Fatalf("Read failed to reject dirty tree (bidi=%v badScheme=%v): %s", hasBidi, hasBadBrowserScheme, dirtyBytes)
	}

	t.Cover("uiblock:has_children", 20, len(a.Children) > 0 || len(b.Children) > 0)
	t.Cover("uiblock:has_browser", 15, a.Kind == "browser" || b.Kind == "browser")
	t.Cover("uiblock:rejected_dirty", 20, dirtyErr != nil)
}

func TestUIBlockReadAndDiffRoundTripHomun(t *testing.T) {
	homun.Check(t, checkUIBlockRoundTrip,
		homun.WithChecks(200),
		homun.WithPropID("uiblock_read_diff_roundtrip"),
	)
}

func FuzzUIBlockReadAndDiff(f *testing.F) {
	homun.Fuzz(f, checkUIBlockRoundTrip, homun.WithPropID("uiblock_read_diff_roundtrip"))
}
