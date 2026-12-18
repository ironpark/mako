package uiblock

import (
	"encoding/json"
	"testing"
)

func TestBrowserNodeValidation(t *testing.T) {
	// Valid browser node with URL, tabId, height, and minimal variant.
	tree, err := Read([]byte(`{
		"kind": "column",
		"children": [
			{"kind": "text", "text": "Preview"},
			{"kind": "browser", "key": "preview", "url": "http://localhost:3000/app", "tabId": "web\u0000abc123", "height": 480, "variant": "minimal"}
		]
	}`))
	if err != nil {
		t.Fatalf("valid browser node rejected: %v", err)
	}
	b := tree.Root.GetChildren()[1]
	if b.GetKind() != KindBrowser {
		t.Fatalf("kind = %q, want %q", b.GetKind(), KindBrowser)
	}
	if b.GetValue() != "http://localhost:3000/app" {
		t.Fatalf("url/value = %q", b.GetValue())
	}
	if b.GetPlaceholder() != "web\x00abc123" {
		t.Fatalf("tabId/placeholder = %q", b.GetPlaceholder())
	}
	if b.GetMaxHeight() != 480 {
		t.Fatalf("height = %v, want 480", b.GetMaxHeight())
	}
	if b.GetVariant() != "minimal" {
		t.Fatalf("variant = %q, want minimal", b.GetVariant())
	}

	// Default height applied when omitted.
	tree2, err := Read([]byte(`{"kind":"browser","url":"https://example.com"}`))
	if err != nil {
		t.Fatalf("default browser node rejected: %v", err)
	}
	if tree2.Root.GetMaxHeight() != defaultBrowserHeight {
		t.Fatalf("default height = %v, want %v", tree2.Root.GetMaxHeight(), defaultBrowserHeight)
	}

	// Unsafe schemes, bad heights, events, children, and invalid tabIds must be rejected.
	bad := []string{
		`{"kind":"browser","url":"file:///etc/passwd"}`,
		`{"kind":"browser","url":"javascript:alert(1)"}`,
		`{"kind":"browser","url":"data:text/html,hi"}`,
		`{"kind":"browser","url":"https://"}`,
		`{"kind":"browser","height":50}`,
		`{"kind":"browser","height":5000}`,
		`{"kind":"browser","tabId":"../etc/passwd"}`,
		`{"kind":"browser","onTap":["go"]}`,
		`{"kind":"browser","children":[{"kind":"text","text":"no"}]}`,
		`{"kind":"text","text":"hi","url":"https://example.com"}`,
	}
	for _, raw := range bad {
		if _, err := Read([]byte(raw)); err == nil {
			t.Errorf("expected error for %s, got nil", raw)
		}
	}
}

func FuzzBrowserNodeURL(f *testing.F) {
	f.Add("http://localhost:3000")
	f.Add("https://example.com/a?b=1")
	f.Add("file:///etc/passwd")
	f.Add("javascript:alert(1)")
	f.Fuzz(func(t *testing.T, rawURL string) {
		payload, err := json.Marshal(map[string]any{"kind": "browser", "url": rawURL})
		if err != nil {
			return
		}
		tree, err := Read(payload)
		if err != nil {
			return
		}
		got := tree.Root.GetValue()
		if got == "" {
			return
		}
		if len(got) < 7 || (got[:7] != "http://" && (len(got) < 8 || got[:8] != "https://")) {
			t.Fatalf("non-http(s) URL accepted by browser node: %q", got)
		}
	})
}
