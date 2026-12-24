package gui

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/plugin/registry"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestForgeMarkdownImages(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	posted := make(chan func(), 8)
	m.post = func(fn func()) { posted <- fn }
	host := guiBlockHost{m: m}
	signal.Set(m.plugins.List, []*protocol.PluginInfo{{Id: sourceControlPlugin}})
	if _, ok := host.MarkdownHost(gitPluginBlock, nil).(forgePage); ok {
		t.Fatal("non-bundled plugin gained image access")
	}
	signal.Set(m.plugins.List, []*protocol.PluginInfo{{Id: sourceControlPlugin, Bundled: true}})
	page := host.MarkdownHost(gitPluginBlock, nil).(forgePage)
	for _, src := range []string{"/tmp/a.png", "file:///tmp/a.png", "http://example.com/a.png", "https://127.0.0.1/a.png"} {
		if page.Image(src) != nil {
			t.Fatalf("accepted %q", src)
		}
	}
	var pic bytes.Buffer
	if err := png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 320, 160))); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(pic.Bytes())
	}))
	defer srv.Close()
	page.fetcher = registry.NewFetcher(true)
	src := "Before **fix** ![before](" + srv.URL + "/before) after\n\nScreenshot:\n<img width=\"320\" alt=\"after\" src=\"" + srv.URL + "/after\" />\n\n![result](" + srv.URL + "/result)"
	mdview.Column(page, src)
	themeKey := svgThemeKey(m.svgDrawOptions())
	for _, path := range []string{"/before", "/after", "/result"} {
		state, ok := m.sessions.chatImages.get("forge\x00" + themeKey + "\x00" + srv.URL + path)
		if !ok {
			t.Fatalf("no image requested for %s", path)
		}
		for signal.Peek(state).Loading {
			select {
			case fn := <-posted:
				fn()
			case <-time.After(4 * time.Second):
				t.Fatalf("loading %s timed out", path)
			}
		}
		if got := signal.Peek(state); got.Img == nil || got.Size != ggui.Sz(320, 160) {
			t.Fatalf("%s: %+v", path, got)
		}
		if page.Image(srv.URL+path) != state {
			t.Fatal("image not cached")
		}
	}
}
