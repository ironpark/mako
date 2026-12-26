package icon

import (
	"image"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/svgx"
)

const ns = ` xmlns="http://www.w3.org/2000/svg"`

func doc(body string) string { return root(` viewBox="0 0 24 24"`, body) }

func root(attrs, body string) string { return `<svg` + ns + attrs + `>` + body + `</svg>` }

func TestCheckTakesTheBundledIcons(t *testing.T) {
	files, err := filepath.Glob("../../app/gui/iconset/icons/*.svg")
	if err != nil || len(files) < 100 {
		t.Fatalf("found %d icons, %v", len(files), err)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := Check(data); err != nil {
			t.Errorf("%s: %v", filepath.Base(f), err)
		}
	}
}

func TestCheckRefuses(t *testing.T) {
	shape := `<path d="M0 0h9v9z"/>`
	for name, tc := range map[string]struct{ svg, want string }{
		"nothing":           {"", "draws nothing"},
		"text":              {"an icon", "draws nothing"},
		"cut short":         {"<svg" + ns + ` viewBox="0 0 9 9">` + shape, "XML"},
		"too big":           {doc(shape + "<!--" + strings.Repeat("x", MaxBytes) + "-->"), "16 KiB"},
		"not UTF-8":         {doc(shape + "<!--\xff-->"), "UTF-8"},
		"a doctype":         {`<!DOCTYPE svg [<!ENTITY a "b">]>` + doc(shape), "DOCTYPE"},
		"no namespace":      {`<svg viewBox="0 0 9 9">` + shape + `</svg>`, "namespace"},
		"no viewBox":        {`<svg` + ns + `>` + shape + `</svg>`, "viewBox"},
		"a tiny viewBox":    {`<svg` + ns + ` viewBox="0 0 .001 .001">` + shape + `</svg>`, "viewBox"},
		"a viewBox far off": {`<svg` + ns + ` viewBox="1e9 0 9 9">` + shape + `</svg>`, "viewBox"},
		"no shape":          {doc(`<g/>`), "draws nothing"},
		"use":               {doc(shape + `<use href="#a"/>`), "<use> is not allowed"},
		"defs":              {doc(`<defs>` + shape + `</defs>`), "<defs> is not allowed"},
		"image":             {doc(`<image href="data:image/png;base64,AA"/>`), "<image> is not allowed"},
		"filter":            {doc(`<filter/>` + shape), "<filter> is not allowed"},
		"mask":              {doc(`<mask/>` + shape), "<mask> is not allowed"},
		"pattern":           {doc(`<pattern/>` + shape), "<pattern> is not allowed"},
		"text element":      {doc(`<text>a</text>`), "<text> is not allowed"},
		"style element":     {doc(`<style>*{}</style>` + shape), "<style> is not allowed"},
		"animation":         {doc(`<circle r="4"><animate/></circle>`), "<animate> is not allowed"},
		"nested svg":        {doc(doc(shape)), "<svg> is not allowed"},
		"style attribute":   {doc(`<circle r="4" style="stroke-dasharray:.001"/>`), "not allowed"},
		"dashes":            {doc(`<circle r="4" stroke-dasharray=".001"/>`), "not allowed"},
		"a transform":       {doc(`<g transform="scale(1e6)">` + shape + `</g>`), "not allowed"},
		// The renderer reads some attributes by their name in any case and
		// whatever their namespace, and the last of those repeated.
		"a transform as a namespace": {doc(`<g xmlns:TRANSFORM="scale(1e6)">` + shape + `</g>`), "not allowed"},
		"a style as a namespace":     {doc(`<g xmlns:STYLE="transform:scale(1e6)">` + shape + `</g>`), "not allowed"},
		"dashes as a namespace":      {root(` viewBox="0 0 9 9" xmlns:stroke-dasharray=".001"`, shape), "not allowed"},
		"an editor's namespace":      {root(` viewBox="0 0 9 9" xmlns:serif="http://www.serif.com/"`, shape), "not allowed"},
		"a foreign attribute":        {root(` viewBox="0 0 9 9" xmlns:xlink="a" xlink:STYLE="b"`, shape), "not allowed"},
		"a foreign space":            {root(` viewBox="0 0 9 9" a:space="preserve"`, shape), "not allowed"},
		"a foreign aria":             {root(` viewBox="0 0 9 9" a:aria-label="b"`, shape), "not allowed"},
		"a foreign data":             {root(` viewBox="0 0 9 9" a:data-b="c"`, shape), "not allowed"},
		"a second viewBox":           {root(` viewBox="0 0 24 24" viewBox="0 0 1e-5 1e-5"`, shape), "more than once"},
		"a second path":              {doc(`<path d="M0 0h9" d="M0 0v9"/>`), "more than once"},
		"a paint server":             {doc(`<circle r="4" fill="url(#a)"/>`), "url(#a)"},
		"a far coordinate":           {doc(`<path d="M0 0L1e6 0"/>`), "over 192"},
		"a huge arc":                 {doc(`<path d="M0 0a1e6 1e6 0 1 1 1 0"/>`), "over"},
		"an infinite one":            {doc(`<circle r="1e999"/>`), "out of range"},
		"a wide stroke":              {doc(`<circle r="4" stroke-width="1000"/>`), "over 192"},
		"a path unread":              {doc(`<path d="M0 0 x"/>`), "command"},
		"too many segments":          {doc(`<path d="M0 0` + strings.Repeat("h1", maxSegments) + `"/>`), "segments"},
		"too many points":            {doc(`<polyline points="` + strings.Repeat("1 1 ", maxSegments+1) + `"/>`), "segments"},
		"too many shapes":            {doc(strings.Repeat(`<circle r="4"/>`, maxSegments/4+1)), "segments"},
		"too deep":                   {doc(strings.Repeat("<g>", maxDepth) + shape + strings.Repeat("</g>", maxDepth)), "deeper"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Check([]byte(tc.svg)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestCheckTakesHarmlessAttributes(t *testing.T) {
	svg := root(` xmlns:xlink="http://www.w3.org/1999/xlink" xml:space="preserve" viewBox="0 0 24 24" role="img" aria-label="Ring" data-name="ring"`, `<circle r="4"/>`)
	if err := Check([]byte(svg)); err != nil {
		t.Error(err)
	}
}

// maxAlloc is far over what drawing any icon the check takes allocates, and
// under what those it is there to refuse do. Unlike the time, it is the same
// on a busy machine.
const maxAlloc = 64 << 20

// draw draws an icon as a window does, at its largest usual size.
func draw(t testing.TB, svg string) time.Duration {
	t.Helper()
	d, err := svgx.Parse(strings.NewReader(strings.ReplaceAll(svg, "currentColor", "#ffffff")))
	if err != nil {
		t.Fatalf("the check takes what does not parse: %v\n%s", err, svg)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	if err := d.Draw(image.NewRGBA(image.Rect(0, 0, 56, 56)), d.FitMatrix(56, 56), &svgx.DrawOptions{Static: true}); err != nil {
		t.Fatalf("the check takes what does not draw: %v\n%s", err, svg)
	}
	took := time.Since(start)
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > maxAlloc {
		t.Errorf("drawing allocates %d MiB:\n%.200s", n>>20, svg)
	}
	return took
}

// slow is far over what any icon the check takes needs, and far under what
// those it is there to refuse do.
const slow = 500 * time.Millisecond

func TestTheCostliestIconsDrawFast(t *testing.T) {
	stroke := `<g fill="none" stroke="#000" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">`
	for name, body := range map[string]string{
		"arcs":        `<path d="M0 0` + strings.Repeat("a192 192 0 1 1 1 0", 900) + `"/>`,
		"far curves":  `<path d="M0 0` + strings.Repeat("c192 192-192 192 192 192", 620) + `"/>`,
		"far, back":   `<path d="M0 0` + strings.Repeat("c192 192-192 192 192 192", 500) + strings.Repeat("A1 1 0 1 1 0 0m192 192", 100) + `"/>`,
		"circles":     strings.Repeat(`<circle r="192"/>`, 250),
		"wide":        `<g stroke-width="192">` + strings.Repeat(`<circle r="192"/>`, 240) + `</g>`,
		"see-through": strings.Repeat(`<g opacity=".9">`, 13) + strings.Repeat(`<circle r="9" opacity=".5"/>`, 200) + strings.Repeat(`</g>`, 13),
	} {
		svg := doc(stroke + body + `</g>`)
		if err := Check([]byte(svg)); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		took := draw(t, svg)
		t.Logf("%s: %v", name, took)
		if took > slow {
			t.Errorf("%s takes %v to draw", name, took)
		}
	}
}

func TestCollectKeepsWithinItsBounds(t *testing.T) {
	big := doc(`<path d="M0 0h9v9z"/><!--` + strings.Repeat("x", 15<<10) + `-->`)
	read := func(string) ([]byte, error) { return []byte(big), nil }
	icons, problems := Collect([]string{"a.svg", "b.svg", "c.svg", "d.svg", "z.svg", "README.md"}, []string{"z"}, read)
	if len(icons) != 4 || icons["z"] == "" || len(problems) != 1 || !strings.Contains(problems[0].Error(), "icons/d.svg: a plugin's icons are at most 64 KiB") {
		t.Errorf("took %d icons, the block's own %v, with %v", len(icons), icons["z"] != "", problems)
	}

	small := func(string) ([]byte, error) { return []byte(doc(`<circle r="4"/>`)), nil }
	var many []string
	for i := range MaxCount + 1 {
		many = append(many, "i"+strings.Repeat("x", i)+".svg")
	}
	if icons, problems := Collect(many, nil, small); len(icons) != MaxCount || len(problems) != 1 {
		t.Errorf("took %d icons of %d, with %v", len(icons), len(many), problems)
	}

	// A disk that takes Ring.svg for ring.svg does not make it an icon here.
	icons, problems = Collect([]string{"Ring.svg", "bell.SVG", "ok.svg"}, []string{"ring", "bell"}, small)
	if len(icons) != 1 || icons["ok"] == "" || len(problems) != 2 {
		t.Errorf("took %v, with %v", slices.Collect(maps.Keys(icons)), problems)
	}
}

// What the check takes, the window's renderer reads and draws, in time.
func FuzzCheck(f *testing.F) {
	// Cheap as they are, and not once something enlarges them.
	arcs := `<path fill="none" stroke="#000" d="M0 0` + strings.Repeat("a9 9 0 1 1 1 0", 900) + `"/>`
	for _, body := range []string{
		arcs,
		`<path d="M5 12h14M12 5v14" fill="none" stroke="currentColor" stroke-width="2"/>`,
		`<path d="m1 1a1 1 0 011-1.5.5t1-2z" fill-rule="evenodd"/>`,
		`<g opacity=".5"><rect x="1" y="2" width="9" height="9" rx="2"/><circle r="4"/></g>`,
		`<polygon points="1,2 3,4 5-6"/><ellipse rx="3" ry="4"/><line x1="1" y2="9" stroke="#fff"/>`,
		`<g xmlns:TRANSFORM="scale(1e4)">` + arcs + `</g>`,
		`<g xmlns:STYLE="transform:scale(1e4)">` + arcs + `</g>`,
	} {
		f.Add(doc(body))
	}
	const ring = `<circle r="4" stroke="#000"/>`
	f.Add(root(` viewBox="0 0 24 24" viewBox="0 0 .001 .001"`, arcs))
	f.Add(root(` viewBox="-1,-1 2.5e1 24." width="24px" height="24" fill="none" stroke-width="2" preserveAspectRatio="xMidYMid slice"`, ring))
	f.Add(root(` xmlns:xlink="http://www.w3.org/1999/xlink" xml:space="preserve" viewBox="0 0 24 24" aria-label="a" data-b="c"`, ring))
	f.Fuzz(func(t *testing.T, svg string) {
		// One that never ends would only look like a fuzzer that finds nothing.
		hung := time.AfterFunc(10*slow, func() { panic("does not finish:\n" + svg) })
		defer hung.Stop()
		if Check([]byte(svg)) != nil {
			return
		}
		if took := draw(t, svg); took > slow {
			t.Errorf("takes %v to draw:\n%s", took, svg)
		}
	})
}
