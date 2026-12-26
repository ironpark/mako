package botavatar

import (
	"bytes"
	"encoding/xml"
	"image"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/svgx"
)

func TestTimelineInfiniteOnlyForWorkingAndThinking(t *testing.T) {
	defs := []string{"mug", "cat", "cloud"}
	for _, id := range defs {
		def, ok := Lookup(id)
		if !ok {
			t.Fatalf("missing builtin avatar %q", id)
		}
		for _, st := range AllStates {
			wantInfinite := st == StateWorking || st == StateThinking
			for _, mood := range AllMoods {
				src := RenderAnimatedSVG(def, Options{
					State: st,
					Mood:  mood,
					Color: "#ff6a1a",
					Seed:  HashString(id),
				})
				doc, err := svgx.Parse(strings.NewReader(src))
				if err != nil {
					t.Fatalf("svgx.Parse(%s, state=%s, mood=%s) failed: %v\n%s", id, st, mood, err, src)
				}
				tl := doc.Timeline()
				if tl.Infinite != wantInfinite {
					t.Errorf("%s state=%s mood=%s: Timeline().Infinite = %v, want %v (span=%v, end=%v)",
						id, st, mood, tl.Infinite, wantInfinite, tl.Span, tl.End)
				}
				if !wantInfinite {
					if strings.Contains(src, `repeatCount="indefinite"`) {
						t.Errorf("%s state=%s mood=%s: emitted repeatCount=\"indefinite\" in finite state", id, st, mood)
					}
					if tl.Span <= 0 || tl.End <= 0 {
						t.Errorf("%s state=%s mood=%s: expected positive finite timeline, got span=%v end=%v",
							id, st, mood, tl.Span, tl.End)
					}
				}
			}
		}
	}
}

func TestFiniteStatesSettleCleanlyToRestingPose(t *testing.T) {
	def, ok := Lookup("mug")
	if !ok {
		t.Fatal("missing mug avatar")
	}

	raster := func(doc *svgx.Document, ts time.Duration) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 64, 64))
		vb := doc.ViewBox()
		var m svgx.Matrix
		m.Translate(-vb.X, -vb.Y)
		m.Scale(64.0/vb.W, 64.0/vb.H)
		if err := doc.Draw(img, m, &svgx.DrawOptions{Time: ts}); err != nil {
			t.Fatalf("doc.Draw(%v): %v", ts, err)
		}
		return img.Pix
	}

	finiteStates := []State{StateIdle, StateWaiting, StateDone, StateBlocked}
	for _, st := range finiteStates {
		for _, mood := range AllMoods {
			opts := Options{
				State: st,
				Mood:  mood,
				Color: "#ff6a1a",
				Seed:  HashString("mug"),
			}
			animDoc, err := svgx.Parse(strings.NewReader(RenderAnimatedSVG(def, opts)))
			if err != nil {
				t.Fatalf("parse animated state=%s mood=%s: %v", st, mood, err)
			}
			stillDoc, err := svgx.Parse(strings.NewReader(RenderStillSVG(def, opts)))
			if err != nil {
				t.Fatalf("parse still state=%s mood=%s: %v", st, mood, err)
			}

			tl := animDoc.Timeline()
			if tl.Infinite {
				t.Fatalf("state=%s mood=%s unexpectedly infinite", st, mood)
			}

			// After all finite tracks complete (SMIL removes animations), the
			// settled frame must match the static resting pose pixel-for-pixel
			// with zero snap jump and zero frozen StateDone ribbons.
			settled := raster(animDoc, tl.Span+time.Second)
			resting := raster(stillDoc, 0)
			if !bytes.Equal(settled, resting) {
				t.Errorf("state=%s mood=%s: settled pixels at t=%v do not match RenderStillSVG resting pose",
					st, mood, tl.Span+time.Second)
			}
		}
	}
}

func TestStateDoneRibbonsBaseOpacityZero(t *testing.T) {
	def, ok := Lookup("cat")
	if !ok {
		t.Fatal("missing cat avatar")
	}
	src := RenderAnimatedSVG(def, Options{State: StateDone, Color: "#ff6a1a", Seed: 42})

	type xmlAnim struct {
		Attr        string `xml:"attributeName,attr"`
		RepeatCount string `xml:"repeatCount,attr"`
	}
	type xmlPath struct {
		Opacity string    `xml:"opacity,attr"`
		Anims   []xmlAnim `xml:"animate"`
	}
	type xmlGroup struct {
		ID     string     `xml:"id,attr"`
		Groups []xmlGroup `xml:"g"`
		Paths  []xmlPath  `xml:"path"`
	}
	type xmlSVG struct {
		Groups []xmlGroup `xml:"g"`
	}

	var parsed xmlSVG
	if err := xml.Unmarshal([]byte(src), &parsed); err != nil {
		t.Fatalf("xml.Unmarshal(StateDone): %v", err)
	}

	ribbonPaths := 0
	var walk func(g xmlGroup, inRibbon bool)
	walk = func(g xmlGroup, inRibbon bool) {
		if g.ID == "oba-ribbons-back" || g.ID == "oba-ribbons-front" {
			inRibbon = true
		}
		if inRibbon {
			for _, p := range g.Paths {
				ribbonPaths++
				if p.Opacity != "0" {
					t.Errorf("StateDone ribbon path opacity = %q, want \"0\"", p.Opacity)
				}
				if len(p.Anims) != 2 {
					t.Errorf("StateDone ribbon path animate count = %d, want 2", len(p.Anims))
				}
				for _, a := range p.Anims {
					if a.RepeatCount != "2" {
						t.Errorf("StateDone ribbon %s repeatCount = %q, want \"2\"", a.Attr, a.RepeatCount)
					}
				}
			}
		}
		for _, child := range g.Groups {
			walk(child, inRibbon)
		}
	}
	for _, g := range parsed.Groups {
		walk(g, false)
	}
	if ribbonPaths == 0 {
		t.Fatal("expected ribbon paths in StateDone SVG, found 0")
	}
}

func TestFiniteAvatarStopsWakingWindowAfterSpan(t *testing.T) {
	def, ok := Lookup("mug")
	if !ok {
		t.Fatal("missing mug avatar")
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	for _, st := range []State{StateIdle, StateWaiting, StateDone, StateBlocked} {
		doc, err := Document(def, Options{State: st, Mood: MoodNeutral, Color: "#ff6a1a"})
		if err != nil {
			t.Fatalf("Document(%s): %v", st, err)
		}
		tl := doc.Timeline()
		p := ggui.NewWindowProbe(func() ggui.Widget {
			return widget.SVG(doc).Size(28, 28).MaxFPS(15).Key("test:" + string(st))
		}, ggui.Sz(48, 48))

		fr := p.Step(0)
		if fr.Wake.IsZero() {
			p.Close()
			t.Fatalf("state=%s: expected initial finite animation wake", st)
		}

		// Step past Timeline().Span so the finite intro finishes and stops waking.
		step := time.Second / 15
		steps := int(tl.Span/step) + 4
		for range steps {
			now = now.Add(step)
			fr = p.Step(step)
		}
		p.Close()

		if fr.Next || !fr.Wake.IsZero() {
			t.Errorf("state=%s: after span (%v) still asked Next=%v Wake=%v, want idle",
				st, tl.Span, fr.Next, fr.Wake)
		}
	}
}

func TestRibbonStatesCollapseIntoTwoFlipbookLayers(t *testing.T) {
	def, ok := Lookup("cat")
	if !ok {
		t.Fatal("missing cat avatar")
	}
	for _, st := range []State{StateWorking, StateDone} {
		src := RenderAnimatedSVG(def, Options{State: st, Color: "#ff6a1a", Seed: 42})
		doc, err := svgx.Parse(strings.NewReader(src))
		if err != nil {
			t.Fatalf("svgx.Parse(%s): %v", st, err)
		}
		m, err := doc.Motion(0, nil)
		if err != nil {
			t.Fatalf("doc.Motion(%s): %v", st, err)
		}
		flipLayers := 0
		for _, l := range m.Layers() {
			if l.Frames {
				flipLayers++
			}
		}
		if flipLayers != 2 {
			t.Errorf("state=%s: motion flipbook layers = %d, want 2 (back + front ribbons)", st, flipLayers)
		}
	}
}
