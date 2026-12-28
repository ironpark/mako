package blockview

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/protocol"
)

type recordedEvent struct {
	id, kind, value string
}

func TestLogNodeRenderFilterAndCopy(t *testing.T) {
	lines := make([]*protocol.UiLogLine, 0, 1200)
	for i := range 1200 {
		tone := ""
		if i%10 == 0 {
			tone = "danger"
		}
		lines = append(lines, &protocol.UiLogLine{
			Id:     fmt.Sprintf("l-%d", i),
			Ts:     "12:00:00",
			Prefix: "build",
			Text:   fmt.Sprintf("step %d output line", i),
			Tone:   tone,
		})
	}
	tree := &protocol.UiNode{
		Id:          "root",
		Kind:        "log",
		Text:        "Build Output",
		Description: "1200 lines",
		Variant:     "follow",
		MaxHeight:   260,
		LogLines:    lines,
	}
	p := NewUiTreeProbe(tree, nil, ggui.Sz(640, 400))
	defer p.Close()

	if _, ok := p.Find("Copy log"); !ok {
		t.Fatal("expected Copy log button in semantics tree")
	}
	p.Tap("Copy log")
	clip := p.Clipboard().Read()
	if !strings.Contains(clip, "12:00:00 build step 0 output line") || !strings.Contains(clip, "step 1199 output line") {
		t.Fatalf("clipboard text missing expected log lines (len=%d)", len(clip))
	}

	if filter, ok := p.Find("Filter log"); !ok {
		t.Fatal("expected Filter log input in semantics tree")
	} else {
		p.Click(filter.Rect.Center())
		p.Text("step 42")
		p.Frame()
	}
}

func TestLogKVCodeNodesUseZeroLayersAndOffloadFilterCaret(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	img := ggfx.NewImage(520, 340)
	defer img.Deallocate()
	for name, tree := range map[string]*protocol.UiNode{
		"log": {
			Id: "root", Kind: "log", Text: "Build", MaxHeight: 200,
			LogLines: []*protocol.UiLogLine{{Id: "1", Text: "ok"}},
		},
		"kv": {
			Id: "root", Kind: "kv", Text: "Meta", Variant: "striped",
			KvItems: []*protocol.UiKVItem{
				{Key: "A", Value: "1"},
				{Key: "B", Value: "2"},
			},
		},
		"code": {
			Id: "root", Kind: "code", Language: "go", Text: "package main\n",
		},
	} {
		p := NewUiTreeProbe(tree, nil, ggui.Sz(520, 340))
		p.Draw(img)
		if got := p.Layers(); got != 0 {
			p.Close()
			t.Fatalf("%s node used %d offscreen layers, want 0", name, got)
		}
		p.Close()
	}

	logTree := &protocol.UiNode{
		Id: "root", Kind: "log", Text: "Build", MaxHeight: 200,
		LogLines: []*protocol.UiLogLine{{Id: "1", Text: "ok"}},
	}
	form := newBlockForm()
	wp := ggui.NewWindowProbe(func() ggui.Widget {
		form.redraw()
		return newTreeView(nil, "plugin:p/b", "", form, logTree).Node(logTree, false)
	}, ggui.Sz(520, 340))
	defer wp.Close()
	wp.SetMotionCaps(ggui.MotionCaps{Tracks: true, Frames: true, ClipFade: true, ResidentSprites: true})
	var layers []ggui.MotionLayer
	wp.SetMotionHook(func(l []ggui.MotionLayer) bool { layers = slices.Clone(l); return true })
	wp.Step(0)
	filter, ok := wp.Find("Filter log")
	if !ok {
		t.Fatal("missing Filter log input")
	}
	wp.Click(filter.Rect.Center())
	// Advance past the TextField focus-ring transition; the blinking caret
	// stays offloaded in the compositor and asks for zero frames.
	var fr ggui.WindowFrame
	for range 20 {
		now = now.Add(16 * time.Millisecond)
		fr = wp.Step(16 * time.Millisecond)
	}
	if len(layers) == 0 {
		t.Fatal("Filter log caret did not offload to compositor")
	}
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("offloaded Filter log caret requested Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
}

func TestKVNodeRenderAndCopyable(t *testing.T) {
	tree := &protocol.UiNode{
		Id:          "kv",
		Kind:        "kv",
		Text:        "Deployment Metadata",
		Description: "Production cluster",
		Variant:     "striped",
		KvItems: []*protocol.UiKVItem{
			{Key: "Commit", Value: "a1b2c3d4e5f6", Mono: true, Copyable: true, Icon: "git-commit"},
			{Key: "Status", Value: "Healthy", Tone: "success"},
		},
	}
	p := NewUiTreeProbe(tree, nil, ggui.Sz(520, 320))
	defer p.Close()

	if _, ok := p.Find("Copy"); !ok {
		t.Fatal("expected Copy button for copyable kv item")
	}
	p.Tap("Copy")
	clip := p.Clipboard().Read()
	if clip != "a1b2c3d4e5f6" {
		t.Fatalf("clipboard = %q, want %q", clip, "a1b2c3d4e5f6")
	}
}

func TestComboboxNodeToggleFilterAndSubmit(t *testing.T) {
	var mu sync.Mutex
	var events []recordedEvent
	tree := &protocol.UiNode{
		Id:   "root",
		Kind: "column",
		Children: []*protocol.UiNode{
			{
				Id:          "root/model",
				Kind:        "combobox",
				Placeholder: "Pick model",
				Options:     []string{"claude-sonnet", "gemini-pro", "gpt-5"},
				Change:      true,
				AutoFocus:   true,
			},
		},
	}
	p := NewUiTreeProbe(tree, func(id, kind, value string) {
		mu.Lock()
		events = append(events, recordedEvent{id, kind, value})
		mu.Unlock()
	}, ggui.Sz(500, 360))
	defer p.Close()

	// Toggle options open and click an item.
	p.Tap("Toggle options")
	p.Frame()
	if _, ok := p.Find("gemini-pro"); !ok {
		t.Fatal("expected gemini-pro option when combobox is open")
	}
	p.Tap("gemini-pro")

	mu.Lock()
	got := append([]recordedEvent(nil), events...)
	mu.Unlock()
	if len(got) != 1 || got[0].id != "root/model" || got[0].kind != protocol.UiChange || got[0].value != "gemini-pro" {
		t.Fatalf("events after option click = %+v, want single change=gemini-pro", got)
	}

	// Filter by prefix and press Enter to snap + submit.
	box, ok := p.Find("Pick model")
	if !ok {
		t.Fatal("expected combobox input")
	}
	p.Click(box.Rect.Center())
	p.Key("cmd+a")
	p.Text("clau")
	p.Key("enter")

	mu.Lock()
	got = append([]recordedEvent(nil), events...)
	mu.Unlock()
	last := got[len(got)-1]
	if last.kind != protocol.UiSubmit || last.value != "claude-sonnet" {
		t.Fatalf("last event after Enter = %+v, want submit=claude-sonnet", last)
	}
}

func TestDataTableNodeSortAndRowTap(t *testing.T) {
	rows := make([]*protocol.UiTableRow, 0, 150)
	for i := range 150 {
		rows = append(rows, &protocol.UiTableRow{
			Id:    fmt.Sprintf("job-%d", i),
			Cells: []string{fmt.Sprintf("Job #%d", i), "passed", "12s"},
		})
	}
	var mu sync.Mutex
	var events []recordedEvent
	tree := &protocol.UiNode{
		Id:        "tbl",
		Kind:      "table",
		Labels:    []string{"Name", "Status", "Duration"},
		Value:     "Name:asc",
		Change:    true,
		Tap:       true,
		MaxHeight: 280,
		TableRows: rows,
	}
	p := NewUiTreeProbe(tree, func(id, kind, value string) {
		mu.Lock()
		events = append(events, recordedEvent{id, kind, value})
		mu.Unlock()
	}, ggui.Sz(640, 400))
	defer p.Close()

	// Click Name column header -> sends UiChange with column name.
	p.Tap("Sort by Name")
	mu.Lock()
	got := append([]recordedEvent(nil), events...)
	mu.Unlock()
	if len(got) != 1 || got[0].id != "tbl" || got[0].kind != protocol.UiChange || got[0].value != "Name" {
		t.Fatalf("sort events = %+v, want change Name", got)
	}

	// Click first data row -> sends UiTap with row id "job-0".
	if _, ok := p.Find("Job #0 passed 12s"); !ok {
		btns := p.FindAll(ggui.RoleButton)
		names := make([]string, len(btns))
		for i, b := range btns {
			names[i] = fmt.Sprintf("%+v", b)
		}
		t.Fatalf("missing row button; found buttons: %v", names)
	}
	p.Tap("Job #0 passed 12s")
	mu.Lock()
	got = append([]recordedEvent(nil), events...)
	mu.Unlock()
	if len(got) != 2 || got[1].id != "tbl" || got[1].kind != protocol.UiTap || got[1].value != "job-0" {
		t.Fatalf("row tap events = %+v, want tap value=job-0", got)
	}
}

func TestShortcutDispatchesButtonTap(t *testing.T) {
	var mu sync.Mutex
	var events []recordedEvent
	tree := &protocol.UiNode{
		Id:   "root",
		Kind: "row",
		Children: []*protocol.UiNode{
			{
				Id:       "root/run",
				Kind:     "button",
				Text:     "Run",
				Tap:      true,
				Shortcut: "mod+k",
			},
			{
				Id:       "root/disabled",
				Kind:     "button",
				Text:     "Disabled",
				Tap:      true,
				Disabled: true,
				Shortcut: "mod+d",
			},
		},
	}
	p := NewUiTreeProbe(tree, func(id, kind, value string) {
		mu.Lock()
		events = append(events, recordedEvent{id, kind, value})
		mu.Unlock()
	}, ggui.Sz(400, 120))
	defer p.Close()

	p.Key("cmd+k")
	p.Key("cmd+d") // disabled -> ignored

	mu.Lock()
	got := append([]recordedEvent(nil), events...)
	mu.Unlock()
	if len(got) != 1 || got[0].id != "root/run" || got[0].kind != protocol.UiTap {
		t.Fatalf("shortcut events = %+v, want single tap on root/run", got)
	}
}

func TestAutoFocusAndDebounceInput(t *testing.T) {
	var mu sync.Mutex
	var events []recordedEvent
	tree := &protocol.UiNode{
		Id:   "root",
		Kind: "column",
		Children: []*protocol.UiNode{
			{
				Id:          "root/q",
				Kind:        "input",
				Placeholder: "Search",
				Change:      true,
				AutoFocus:   true,
				DebounceMs:  40,
			},
		},
	}
	p := NewUiTreeProbe(tree, func(id, kind, value string) {
		mu.Lock()
		events = append(events, recordedEvent{id, kind, value})
		mu.Unlock()
	}, ggui.Sz(400, 120))
	defer p.Close()

	// Typing immediately without clicking should go into the auto-focused input.
	p.Text("h")
	p.Text("e")
	p.Text("l")
	p.Text("l")
	p.Text("o")

	ok := p.WaitFor(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 1
	}, 500*time.Millisecond)
	if !ok {
		t.Fatal("timed out waiting for debounced change event")
	}

	mu.Lock()
	got := append([]recordedEvent(nil), events...)
	mu.Unlock()
	if len(got) != 1 || got[0].kind != protocol.UiChange || got[0].value != "hello" {
		t.Fatalf("debounced events = %+v, want single coalesced change=hello", got)
	}

	// Typing another char and immediately pressing Enter cancels pending debounce
	// and fires only UiSubmit.
	p.Text("!")
	p.Key("enter")
	time.Sleep(80 * time.Millisecond)
	p.Frame()

	mu.Lock()
	got = append([]recordedEvent(nil), events...)
	mu.Unlock()
	if len(got) != 2 || got[1].kind != protocol.UiSubmit || got[1].value != "hello!" {
		t.Fatalf("post-submit events = %+v, want submit=hello! without trailing debounced change", got)
	}
}

func TestDragFileStartsOutboundFileDrag(t *testing.T) {
	file := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(file, []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := &protocol.UiNode{
		Id:   "root",
		Kind: "column",
		Children: []*protocol.UiNode{
			{
				Id:       "root/file",
				Kind:     "button",
				Text:     "Drag Report",
				DragFile: file,
			},
		},
	}
	p := NewUiTreeProbe(tree, nil, ggui.Sz(400, 120))
	defer p.Close()

	btn, ok := p.Find("Drag Report")
	if !ok {
		t.Fatal("expected Drag Report button")
	}
	start := btn.Rect.Center()
	p.Press(start)
	p.Move(ggui.Pt(start.X+40, start.Y+20))
	p.Release(ggui.Pt(start.X+40, start.Y+20))

	drags := p.FileDrags()
	if len(drags) != 1 || len(drags[0].Paths) != 1 || drags[0].Paths[0] != file {
		t.Fatalf("FileDrags = %+v, want [%s]", drags, file)
	}
}

func TestTooltipAndDescriptionRendering(t *testing.T) {
	tree := &protocol.UiNode{
		Id:   "root",
		Kind: "column",
		Children: []*protocol.UiNode{
			{Id: "root/t", Kind: "text", Text: "Label", Tooltip: "Helpful hover tip"},
			{Id: "root/a", Kind: "alert", Text: "Warning", Description: "Explicit description text", Tone: "warning"},
			{Id: "root/e", Kind: "empty", Text: "Nothing here", Description: "Try another filter"},
			{Id: "root/s", Kind: "stat", Text: "Latency", Value: "12ms", Description: "p95 over 5m"},
		},
	}
	p := NewUiTreeProbe(tree, nil, ggui.Sz(500, 400))
	defer p.Close()
	if p.Frame().H <= 0 {
		t.Fatal("expected non-zero rendered height")
	}
}
