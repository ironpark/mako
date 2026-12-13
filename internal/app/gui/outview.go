package gui

import (
	"bytes"
	"cmp"
	"encoding/json"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// noOutput is what Claude Code says in place of a command's output when it
// printed none.
const noOutput = "(Bash completed with no output)"

// commandOutput is what a command printed, in the form its command says it
// takes (classifyOutput), or that its lines show where the command does
// not say; as written, a toggle away. nil for a command that printed
// nothing. cwd is where it ran, which its relative paths are from.
func commandOutput(m *model, id string, msg *protocol.ChatMessage, cmd, cwd string) ggui.Widget {
	result := strings.TrimRight(msg.GetResult(), "\n")
	if t := strings.TrimSpace(result); t == "" || t == noOutput {
		return nil
	}
	failed := msg.GetError() || msg.GetExitCode() > 0
	lines := strings.Split(result, "\n")
	note := Tf("%d lines", len(lines))
	formatted, label, about := outputView(m, id, classifyOutput(cmd), result, lines, cwd)
	if formatted == nil || failed {
		return widget.Column(workSection(pick(failed, T("Error"), T("Output")), note), outputLines(lines, failed)).Stretch()
	}
	if about != "" {
		note += " · " + about
	}
	view := ggui.State(cmdTable)
	toggle := ui.ToggleGroup(view).Options([]cmdView{cmdTable, cmdRaw}).Format(func(v cmdView) string {
		return pick(v == cmdTable, label, T("As written"))
	}).Name(T("Output"))
	return widget.Column(workSection(T("Output"), note, toggle), ggui.View(view, func(v cmdView) ggui.Widget {
		if v == cmdTable {
			return formatted
		}
		return outputLines(lines, false)
	})).Stretch()
}

// outputView is the output's lines in form f: the view, the name of the
// form for its toggle, and a word about what it found. A nil view where
// the lines do not bear the form out, which shows them as written.
func outputView(m *model, id string, f outForm, result string, lines []string, cwd string) (ggui.Widget, string, string) {
	if f.Kind == outUnknown && sniffJSON(result) {
		f.Kind = outJSON
	}
	switch f.Kind {
	case outCode:
		return codeOutput(m, f, lines), T("Code"), path.Base(f.Path)
	case outGrep:
		g := readGrep(result, f.Mode)
		if !grepBears(g) {
			return nil, "", ""
		}
		searched := f.Path
		if searched != "" && cwd != "" && !path.IsAbs(searched) {
			searched = path.Join(cwd, searched)
		}
		return grepCard(m, id, g, grepPattern(f.Pattern), searched), T("Matches"), Tf("%d matches", g.Hits)
	case outDiff:
		files := gitops.ParseUnifiedDiff(result)
		if len(files) == 0 {
			if d := bareDiff(lines); len(d) > 0 {
				files = []*protocol.Diff{{Lines: d}}
			}
		}
		if len(files) == 0 {
			return nil, "", ""
		}
		return diffOutput(files), T("Diff"), Tf("%d files", len(files))
	case outJSON:
		if !sniffJSON(result) {
			return nil, "", ""
		}
		var b bytes.Buffer
		text := result
		if json.Indent(&b, []byte(strings.TrimSpace(result)), "", "  ") == nil {
			text = b.String()
		}
		return codeOutput(m, outForm{Kind: outCode, Path: "output.json"}, strings.Split(text, "\n")), "JSON", ""
	case outPaths:
		return pathsOutput(m, id, lines, cwd), T("Paths"), ""
	case outTabular, outUnknown:
		if tb, ok := findTable(lines); ok {
			return outputTable(tb, lines), T("Table"), Tf("%d lines read as a table", len(tb.Rows))
		}
	}
	return nil, "", ""
}

// grepBears reports whether a search's lines read as matches: most say
// their line or their file.
func grepBears(g grepOutput) bool {
	said, all := 0, 0
	for _, l := range g.Lines {
		if l.Gap {
			continue
		}
		all++
		if l.Line > 0 || l.File != "" {
			said++
		}
	}
	return all > 0 && said*2 >= all
}

// numberedLine reads a line as cat -n and nl number it: the number, a tab
// or a space, the line; or a blank line nl leaves unnumbered.
var numberedLine = regexp.MustCompile(`^\s*(\d+)(?:\t| )(.*)$`)

// stripNumbers takes the numbers off lines cat -n or nl numbered, where
// nearly all are; ok is false where they are not.
func stripNumbers(lines []string) (nums, text []string, ok bool) {
	nums, text = make([]string, len(lines)), make([]string, len(lines))
	numbered := 0
	for i, l := range lines {
		if m := numberedLine.FindStringSubmatch(l); m != nil {
			nums[i], text[i] = m[1], m[2]
			numbered++
		} else if strings.TrimSpace(l) == "" {
			text[i] = ""
		} else {
			text[i] = l
		}
	}
	return nums, text, numbered*10 >= len(lines)*9
}

// codeOutput is lines of the file f read, in its language, numbered as
// the command says they are; the numbers stay put as the lines scroll.
func codeOutput(m *model, f outForm, lines []string) ggui.Widget {
	var nums []string
	switch {
	case f.Numbered:
		if n, text, ok := stripNumbers(lines); ok {
			nums, lines = n, text
		}
	case f.Start > 0:
		nums = make([]string, len(lines))
		for i := range lines {
			nums[i] = strconv.Itoa(f.Start + i)
		}
	}
	text := strings.Join(lines, "\n")
	l, ok := m.hl.languageFor(cmp.Or(f.Path, "output.txt"), text)
	body := widget.Box(codeText(m, text, l, ok, 12)).Pad(0, 14, 0, 0)
	if nums == nil {
		return scrolled(widget.Box(skin.Scroll(widget.Box(body).Pad(0, 0, 0, 14)).Horizontal()).Pad(2, 0, 10, 0))
	}
	style := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 12, LineHeight: codeLineHeight(m)}
	return scrolled(widget.Box(pinnedLines(nums, style, body)).Pad(2, 0, 10, 0))
}

// codeLineHeight is the line height codeText sets its lines at.
func codeLineHeight(m *model) float64 {
	if m != nil && m.Prefs != nil {
		return max(ggui.Peek(m.Prefs).LineHeight, 1.2)
	}
	return 1.2
}

// bareDiff reads a unified diff of one file that names none, as diff -u
// prints one, into its lines.
func bareDiff(lines []string) []*protocol.DiffLine {
	var out []*protocol.DiffLine
	in := false
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "@@"):
			in = true
			out = append(out, &protocol.DiffLine{Op: "@", Text: l})
		case !in:
		case strings.HasPrefix(l, "+"), strings.HasPrefix(l, "-"), strings.HasPrefix(l, " "):
			out = append(out, &protocol.DiffLine{Op: l[:1], Text: l[1:]})
		case l == "":
			out = append(out, &protocol.DiffLine{Op: " "})
		default:
			in = false
		}
	}
	return out
}

// diffOutput is a diff's files, each under its path and how much it adds
// and takes away.
func diffOutput(files []*protocol.Diff) ggui.Widget {
	var rows []ggui.Widget
	for i, d := range files {
		if i > 0 {
			rows = append(rows, hline())
		}
		if d.GetPath() != "" {
			added, removed := 0, 0
			for _, l := range d.GetLines() {
				switch l.GetOp() {
				case "+":
					added++
				case "-":
					removed++
				}
			}
			mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}
			rows = append(rows, widget.Box(widget.Row(
				widget.Expanded(workPath(d.GetPath(), 12).NoWrap()),
				widget.Text("+"+strconv.Itoa(added)).Style(mono).Color(skin.DiffAdded).NoWrap(),
				widget.Text("−"+strconv.Itoa(removed)).Style(mono).Color(skin.DiffRemoved).NoWrap(),
			).Gap(8).Align(widget.AlignCenter)).Pad(5, 14).Fill(skin.Surface2.Alpha(0.5)))
		}
		if d.GetBinary() {
			rows = append(rows, widget.Box(muted(widget.Text(T("Binary file")).Size(12))).Pad(4, 14))
			continue
		}
		rows = append(rows, diffColumn(d.GetLines()))
	}
	return scrolled(widget.Box(widget.Column(rows...).Stretch()).Pad(0, 0, 6, 0))
}

// gitStatusLine reads git status --short's line: its two letters of state
// and the path, a rename's new one.
var gitStatusLine = regexp.MustCompile(`^([ MADRCUT?!]{2}) (.+)$`)

// pathsOutput is a path a line, each opening its file; a path git status
// gives its state beside it.
func pathsOutput(m *model, id string, lines []string, cwd string) ggui.Widget {
	host := sessionPageHost(m, id, "")
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 12}
	var rows []ggui.Widget
	for i, l := range lines {
		if i == maxToolLines {
			rows = append(rows, widget.Box(muted(widget.Text(Tf("%d more lines", len(lines)-maxToolLines)).Size(11.5))).Pad(4, 14))
			break
		}
		if strings.TrimSpace(l) == "" {
			continue
		}
		state, p := "", strings.TrimSpace(l)
		if sm := gitStatusLine.FindStringSubmatch(l); sm != nil {
			state, p = sm[1], sm[2]
			if _, to, ok := strings.Cut(p, " -> "); ok {
				p = to
			}
		}
		face := []ggui.Widget{}
		if state != "" {
			face = append(face, widget.Box(widget.Text(state).Style(mono).Color(skin.HueYellow).NoWrap()).Width(22))
		}
		face = append(face, workPath(p, 12).NoWrap())
		row := widget.Box(widget.Row(face...).Gap(6).Align(widget.AlignCenter)).Pad(2, 14)
		open := p
		if cwd != "" && !path.IsAbs(open) {
			open = path.Join(cwd, open)
		}
		rows = append(rows, widget.Tap(row, func() { host.openLiteralPath(open, 0) }).Cursor(ggui.CursorShapePointer))
	}
	return scrolled(widget.Box(skin.Scroll(widget.Column(rows...).Stretch()).Horizontal()).Pad(4, 0, 8, 0))
}
