package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"
)

// An image a message holds inline is kept as a file, once for its
// contents, and the message names it by its path; prose beside it folds
// in with it.
func TestImagesInlineAreKeptAsFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	png := []byte("\x89PNG\r\n\x1a\nimage")
	data := base64.StdEncoding.EncodeToString(png)
	raw, _ := json.Marshal(map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": data}},
		map[string]any{"type": "text", "text": "what is this?"},
		map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + data},
	}})
	msgs := ParseMessage(raw, nil)
	if len(msgs) != 1 || msgs[0].GetText() != "what is this?" || len(msgs[0].GetImages()) != 2 {
		t.Fatalf("parsed %v", msgs)
	}
	if a, b := msgs[0].GetImages()[0], msgs[0].GetImages()[1]; a != b {
		t.Fatalf("one image kept twice: %s, %s", a, b)
	}
	if got, err := os.ReadFile(msgs[0].GetImages()[0]); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("kept %q, %v", got, err)
	}
	if _, err := KeepImage("image/svg+xml", data); err == nil {
		t.Fatal("kept an image of a type mako does not show")
	}
}

// A tool's result gives its images back inside its content, each API in a
// form of its own: they are kept beside its text, and one mako does not
// show takes nothing else with it.
func TestImagesInResultsAreKept(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	png := []byte("\x89PNG\r\n\x1a\nscreenshot")
	data := base64.StdEncoding.EncodeToString(png)
	text := map[string]any{"type": "text", "text": "Took a screenshot"}
	svg := map[string]any{"type": "image", "data": data, "mimeType": "image/svg+xml"}
	source := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": data}}
	for name, record := range map[string]map[string]any{
		"messages": {"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{text, svg, source}}}},
		"mcp": {"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{text, svg,
				map[string]any{"type": "image", "data": data, "mimeType": "image/png"}}}}},
		"responses": {"type": "function_call_output", "call_id": "t1", "output": []any{text, svg,
			map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + data}}},
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(record)
			msgs := ParseMessage(raw, nil)
			if len(msgs) != 1 || !msgs[0].GetOutput() || msgs[0].GetId() != "t1" || msgs[0].GetText() != "Took a screenshot" || len(msgs[0].GetImages()) != 1 {
				t.Fatalf("parsed %v", msgs)
			}
			if got, err := os.ReadFile(msgs[0].GetImages()[0]); err != nil || !bytes.Equal(got, png) {
				t.Fatalf("kept %q, %v", got, err)
			}
		})
	}
}
