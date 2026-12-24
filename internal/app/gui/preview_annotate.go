package gui

import (
	"path/filepath"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// annotatePreview is a draft the image at path is attached to, for
// MAKO_PREVIEW_ANNOTATE.
func annotatePreview(m *model, state *chatState, path string) ggui.Widget {
	m.cachedImage("\x00"+path, func(done func(decodedImage, error)) {
		data, err := readLocalImage(path)
		if err != nil {
			done(decodedImage{}, err)
			return
		}
		done(decodeImage(data, ggui.Size{}, false, m.svgDrawOptions()))
	})
	signal.Set(state.attached, []string{path})
	strip := widget.Box(attachmentStrip(m, m.attachments("preview", state))).Pad(12)
	return m.themed(widget.Stack(widget.Box(widget.Column(widget.Spacer(), strip)).Fill(skin.Surface0), imageViewer(m)).Expand())
}

// annotateSteps draws on the image with each tool, as the pointer and the
// keys do.
func annotateSteps(m *model, state *chatState, probe func() *ggui.Probe, path, dir string, do func(func()) previewStep, frames func(int) previewStep, shot func(string) previewStep, setTheme func(string) func()) []previewStep {
	at := func(x, y float64) ggui.Point { // in thousandths of the image
		v := signal.Peek(m.files.Viewer).view
		return v.To(ggui.Pt(x*v.Size.W/1000, y*v.Size.H/1000))
	}
	drag := func(key string, points ...float64) previewStep {
		return do(func() {
			p := probe()
			p.Key(key)
			p.Press(at(points[0], points[1]))
			for i := 2; i < len(points); i += 2 {
				p.Move(at(points[i], points[i+1]))
			}
			p.Release(at(points[len(points)-2], points[len(points)-1]))
		})
	}
	write := func(text string) previewStep { return do(func() { probe().Text(text) }) }
	enter := do(func() { probe().Key("enter") })
	open := do(func() {
		if pic, ok := probe().Semantics().Find(ggui.RoleImage, baseName(path)); ok {
			probe().Click(pic.Rect.Center())
		}
	})
	ready := func() (bool, error) {
		v := signal.Peek(m.files.Viewer)
		return v != nil && v.annotator != nil && v.annotator.ready, nil
	}
	return []previewStep{
		do(setTheme("dark")), frames(5), shot("annotate-attached"),
		open, ready, frames(5), shot("annotate-open"),
		drag("c", 300, 300, 300, 300), frames(3), write("이 버튼 간격이 너무 좁아요"), frames(3), shot("annotate-comment"),
		enter, frames(2),
		drag("c", 550, 550, 850, 800), frames(2), write("Align this block with the header"), enter, frames(2),
		drag("p", 100, 500, 130, 450, 170, 540, 210, 440, 260, 520), frames(2),
		drag("h", 100, 650, 250, 655, 400, 650), frames(2),
		drag("a", 480, 200, 640, 330), frames(2),
		drag("r", 700, 100, 900, 250), frames(2),
		drag("o", 100, 100, 260, 200), frames(2),
		drag("t", 420, 420, 420, 420), frames(2), write("여기 Text"), frames(3), shot("annotate-text"), enter, frames(3),
		shot("annotate-marks"),
		do(setTheme("light")), frames(5), shot("annotate-marks-light"),
		do(func() { m.setViewer(nil) }), frames(5), shot("annotate-attached-light"),
		func() (bool, error) {
			img := state.marks.of(path)
			data, err := readLocalImage(path)
			if err != nil {
				return true, err
			}
			d, err := decodeImage(data, ggui.Size{}, false, m.svgDrawOptions())
			if err != nil {
				return true, err
			}
			out := annotate.Flatten(d.Img, annotate.Render(img.items(), img.size))
			return true, writePNG(filepath.Join(dir, "annotate-sent.png"), ggfx.NewImageFromImage(out))
		},
	}
}
