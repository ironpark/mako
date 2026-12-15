package gui

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Offsets in the editor and the draft are both UTF-8 byte offsets.
type mentionQuery struct {
	input        *widget.TextInputWidget
	text, prefix string
	start, end   int
}

func mentionAt(st widget.TextInputState) (mentionQuery, bool) {
	if st.Composing || st.Anchor != st.Caret || st.Caret == 0 || strings.HasPrefix(st.Text, "//") {
		return mentionQuery{}, false
	}
	before := st.Text[:st.Caret]
	start := strings.LastIndexByte(before, '@')
	if start < 0 {
		return mentionQuery{}, false
	}
	if start > 0 {
		prev, _ := utf8.DecodeLastRuneInString(before[:start])
		if !unicode.IsSpace(prev) && !strings.ContainsRune("([{", prev) {
			return mentionQuery{}, false
		}
	}
	stop := func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("()[]{},;!?\"'", r) }
	prefix := before[start+1:]
	if strings.IndexFunc(prefix, stop) >= 0 {
		return mentionQuery{}, false
	}
	end := len(st.Text)
	if i := strings.IndexFunc(st.Text[st.Caret:], stop); i >= 0 {
		end = st.Caret + i
	}
	return mentionQuery{text: st.Text, prefix: prefix, start: start, end: end}, true
}

type mentionMenu struct {
	refs    mentionRefs
	query   *ggui.StateValue[mentionQuery]
	paths   *ggui.StateValue[*quickFiles]
	matches ggui.Readable[[]rankedFile]
	read    time.Time
}

func newMentionMenu() *mentionMenu {
	return &mentionMenu{query: ggui.State(mentionQuery{}), paths: ggui.State[*quickFiles](nil)}
}

func (f *mentionMenu) followCaret(input *widget.TextInputWidget) {
	st := input.EditingState()
	if !st.Focused {
		return
	}
	for _, ref := range f.refs.ranges {
		if st.Caret > ref.start && st.Caret <= ref.end {
			signal.Set(f.query, mentionQuery{})
			return
		}
	}
	q, ok := mentionAt(st)
	if ok {
		q.input = input
	}
	signal.Set(f.query, q)
}

func (m *model) followMentions(id string, state *chatState, input *widget.TextInputWidget) {
	f := state.menu.files
	// The session outlives individual views. Own the ranking computation
	// here so a remounted editor always observes the current file list.
	// Ranking can scan the whole project. Moving the highlight must not repeat it.
	f.matches = ggui.Derived(func(read ggui.Read) []rankedFile {
		q := read.Get(f.query)
		paths := read.Get(f.paths)
		if q.input == nil || paths == nil {
			return nil
		}
		return rankFiles(paths.Files, strings.TrimPrefix(q.prefix, "./"), 6)
	})
	signal.OnCleanup(func() {
		if q := signal.Peek(f.query); q.input == input || q.input == nil {
			signal.Set(f.query, mentionQuery{})
			signal.Set(f.paths, nil)
		}
	})
	// A status update for the same session must not reset the selected row.
	project := ggui.Derived(func(read ggui.Read) fileRoot {
		s, _ := sessionIn(m.sessions.list(), id)
		return fileRoot{Node: s.GetNodeId(), Path: s.GetProject()}
	})
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		q := read.Get(f.query)
		if q.input != input || read.Get(state.draft) == read.Get(state.menu.closed) {
			return nil
		}
		signal.Set(state.menu.pick, 0)
		root := read.Get(project)
		if root.Path == "" || m.post == nil {
			signal.Set(f.paths, nil)
			return nil
		}
		cur := signal.Peek(f.paths)
		if cur != nil && cur.Root == root && (cur.Loading || time.Since(f.read) < metaFilesStale) {
			return nil
		}
		pending := &quickFiles{Root: root, Loading: true}
		signal.Set(f.paths, pending)
		m.listProjectFiles(root, func(r *protocol.SearchResult, err error) {
			if signal.Peek(f.paths) != pending {
				return
			}
			next := &quickFiles{Root: root}
			if err != nil {
				next.Err = nodeErr(err)
			} else {
				next.Files = mentionPaths(r.GetFiles())
			}
			f.read = time.Now()
			signal.Set(f.paths, next)
		})
		return nil
	})
}

// Include each directory once, ahead of its first file.
func mentionPaths(files []string) []string {
	paths := make([]string, 0, len(files))
	dirs := map[string]bool{}
	for _, p := range files {
		for i := 0; i < len(p); i++ {
			if p[i] == '/' && !dirs[p[:i+1]] {
				dirs[p[:i+1]] = true
				paths = append(paths, p[:i+1])
			}
		}
		paths = append(paths, p)
	}
	return paths
}

func (f *mentionMenu) active(state *chatState) *quickFiles {
	q := signal.Get(f.query)
	draft := signal.Get(state.draft)
	if q.input == nil || q.text != f.refs.display(draft) || draft == signal.Get(state.menu.closed) {
		return nil
	}
	return signal.Get(f.paths)
}

func (f *mentionMenu) note(state *chatState) string {
	paths := f.active(state)
	if paths == nil {
		return ""
	}
	if paths.Loading {
		return T("Loading…")
	}
	if paths.Err != "" {
		return paths.Err
	}
	return T("No files match")
}

func (f *mentionMenu) items(state *chatState, q mentionQuery) []menuItem {
	var items []menuItem
	for _, file := range signal.Get(f.matches) {
		items = append(items, menuItem{name: file.Path, file: &file, take: func() {
			if q.input.EditingState().Text != q.text {
				return
			}
			token := mentionLabel(file.Path)
			text := token
			end := q.end
			if end == len(q.text) || q.text[end] == ' ' {
				text += " "
				end = min(end+1, len(q.text))
			}
			ref := mentionRef{start: q.start, end: q.start + len(token), path: file.Path}
			if q.text[q.start:end] == text {
				// No text change means the editor won't call the binding setter.
				f.refs.add(ref)
				f.refs.draft = f.refs.expand()
				signal.Set(state.draft, f.refs.draft)
				q.input.Select(end, end)
			} else {
				q.input.Select(q.start, end)
				f.refs.pending = &ref
				q.input.Replace(text)
				f.refs.pending = nil
			}
			signal.Set(f.query, mentionQuery{})
			signal.Set(state.menu.closed, signal.Peek(state.draft))
			state.composerFocus.Focus()
		}})
	}
	return items
}

// Paint the nonmodal popup against the caret after the editor has scrolled
// it into view. Only the editor participates in the composer's layout.
func (m *model) mentionEditor(id string, state *chatState, input *widget.TextInputWidget, editor ggui.Widget) ggui.Widget {
	m.followMentions(id, state, input)
	f := state.menu.files
	content := ggui.Reactive(func() ggui.Widget {
		items := m.menuItems(id, state)
		if len(items) == 0 {
			return widget.Padding(muted(widget.Text(f.note(state)).Size(12).NoWrap().Ellipsis()), 6, 10)
		}
		pick := min(signal.Get(state.menu.pick), len(items)-1)
		rows := make([]ggui.Widget, len(items))
		for i, item := range items {
			rows[i] = menuRow(item, i == pick)
		}
		return widget.Column(rows...).Gap(2).Stretch()
	})
	panel := widget.Box(menuPanel(widget.HugY(skin.Scroll(content)))).Width(360).Shadow(uitheme.Default().PanelShadow).Radius(10)
	open := ggui.Bind(func(read ggui.Read) bool { return read.Get(f.query).input == input && f.active(state) != nil }, func(turn ggui.UI, show bool) {
		if !show {
			turn.Set(state.menu.closed, turn.Peek(state.draft))
		}
	})
	popup := widget.Popup(widget.EmptyBox(), panel).BindOpen(open).Modal(false).FocusOnOpen(false).Animated(false).
		Side(widget.PopupTop).Gap(6).CollisionPadding(8).Owner(input).Keys(input)
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		popup.Layout(ggui.Constraints{}, env)
		return ggui.MeasureWidget(editor, c, env)
	}, func(dst *ggui.Canvas, r ggui.Rect) {
		dst.Paint(editor, r)
		f.followCaret(input)
		if caret, ok := input.CaretRect(); ok {
			dst.Paint(popup, caret)
		}
	})
}
