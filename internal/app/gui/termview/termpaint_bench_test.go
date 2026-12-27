package termview

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// BenchmarkTerminalPaint paints a screen of a TUI: coloured ASCII, box
// drawing, blocks and Hangul.
func BenchmarkTerminalPaint(b *testing.B) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		b.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(800, 500))
	defer func() { p.Close(); close(link.in); conn.Close() }()
	var s strings.Builder
	s.WriteString("\x1b[2J\x1b[H╭" + strings.Repeat("─", 60) + "╮\r\n")
	for i := range 20 {
		s.WriteString("│ \x1b[3" + string(rune('1'+i%6)) + "mline " + strings.Repeat("ab ", 5) + "\x1b[0m 안녕하세요 ▌▐ ✻ ❯ │\r\n")
	}
	s.WriteString("╰" + strings.Repeat("─", 60) + "╯")
	link.in <- &protocol.StreamEvent{Kind: protocol.EventOutput, Data: []byte(s.String())}
	img := ggfx.NewImage(800, 500)
	for range 50 {
		p.Draw(img)
		if strings.Contains(screenText(conn), "╰") {
			break
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		p.Draw(img) // a probe paints each frame whole
	}
}

// BenchmarkHoldInPieces is a line redrawn inside a render hold, as an
// agent's spinner is, whose output comes whole or in two pieces with a
// frame between.
func BenchmarkHoldInPieces(b *testing.B) {
	for _, split := range []bool{false, true} {
		b.Run(fmt.Sprintf("split=%v", split), func(b *testing.B) {
			link := newFakeLink()
			conn, err := New("s1", link, 100, 50, func() {})
			if err != nil {
				b.Fatal(err)
			}
			view := NewView(conn, defaultStyle, false)
			w := ggui.NewWindowProbe(func() ggui.Widget { return surface.Widget(view) }, ggui.Sz(1000, 1000))
			b.Cleanup(func() { view.Release(); w.Close(); close(link.in); conn.Close() })
			feed := func(s string) {
				conn.mu.Lock()
				conn.feedOutputLocked([]byte(s))
				conn.mu.Unlock()
				conn.paintOutput()
			}
			w.Run(16*time.Millisecond, 10)
			for y := range 45 {
				feed(fmt.Sprintf("\x1b[%d;1H%s", y+1, strings.Repeat("some text ", 9)))
			}
			w.Run(16*time.Millisecond, 10)
			area, i := 0.0, 0
			step := func() {
				for _, r := range w.Step(16 * time.Millisecond).Damage {
					area += r.Size.W * r.Size.H
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				i++
				begin, end := "\x1b[?2026h\x1b[40;1H", fmt.Sprintf("tick%d\x1b[?2026l", i%10)
				if split {
					feed(begin)
					step()
					feed(end)
				} else {
					feed(begin + end)
				}
				step()
			}
			b.ReportMetric(area/1e6/float64(b.N), "windows/op")
		})
	}
}
