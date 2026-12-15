package gui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Settings ▸ Meta Prompts manages Meta Prompts (v2) via the daemon's
// ListMetaPrompts, SaveMetaPrompt, DeleteMetaPrompt, and dry-run RunMetaPrompt
// RPCs. It edits front matter (name, description, agents, tags, mode, typed
// arguments) and body markup/scripts, offers debounced dry-run previews with
// host call traces, lists built-in meta prompts with Copy to edit, and surfaces
// 1-click "Migrate with Agent" actions for legacy v1 templates that need
// agent-assisted migration.

// metaPromptDraft is one editable meta prompt on the Settings page.
type metaPromptDraft struct {
	ID int
	// File is the saved name on the daemon, "" until saved.
	File string
	// Scope is "user" (default) or "project".
	Scope spec.Scope
	// ProjectDir is set for project-scoped meta prompts.
	ProjectDir string
	// From is the built-in name this draft stands in for, "" for none.
	From string
	// ShadowedBy is set if a higher-priority scope shadows this item.
	ShadowedBy string
	metaPromptFields
	// Saved is the last saved/loaded snapshot, for dirty detection & revert.
	Saved  metaPromptFields
	Err    string
	Saving bool
}

// metaPromptFields are the editable fields of a meta prompt.
type metaPromptFields struct {
	Name        string
	Description string
	Agents      string // comma/space-separated targets (agent or agent:profile)
	Tags        string // comma-separated tags
	Mode        spec.Mode
	Body        string
	Args        []argDraft
}

// argDraft is one editable argument of a meta prompt.
type argDraft struct {
	ID                               int
	Name, Default, Options, Describe string
	Type                             spec.Type
	Required, Rest                   bool
}

// brokenMetaPrompt records a file the daemon could not parse.
type brokenMetaPrompt struct {
	Name  string
	Scope spec.Scope
	Path  string
	Err   string
}

// metaPromptTypeLabels name every v2 argument type, in English for T.
var metaPromptTypeLabels = map[string]string{
	"string":  "Text, one line",
	"text":    "Text, several lines",
	"integer": "Whole number",
	"number":  "Number",
	"boolean": "True or false",
	"select":  "Select",
	"file":    "File path",
	"files":   "File paths",
	"branch":  "Git branch",
	"agent":   "Agent target",
	"list":    "List of items",
}

// metaPromptModeLabels name the execution modes, in English for T.
var metaPromptModeLabels = map[string]string{
	"prompt":   "Prompt",
	"workflow": "Workflow",
}

// metaPromptPage holds the state of Settings ▸ Meta Prompts while mounted.
type metaPromptPage struct {
	m              *model
	drafts         *ggui.StateValue[[]metaPromptDraft]
	builtins       []builtinLine
	broken         *ggui.StateValue[[]brokenMetaPrompt]
	migrationItems *ggui.StateValue[[]*protocol.MigrationItemInfo]
	loading        *ggui.StateValue[bool]
	loadErr        *ggui.StateValue[string]
	open           *ggui.StateValue[int]  // the draft or built-in unfolded, 0 for none
	help           *ggui.StateValue[bool] // language reference dialog open
	onChange       func()
	hl             *highlighter
	palette        func() skin.Palette
	wake           func()
	nextID         int
	reloadGen      uint64
}

// builtinLine is a built-in meta prompt listed on the Settings page.
type builtinLine struct {
	ID int
	MP *spec.MetaPrompt
}

func newMetaPromptPage(m *model) *metaPromptPage {
	pg := &metaPromptPage{
		m:              m,
		drafts:         ggui.State[[]metaPromptDraft](nil),
		broken:         ggui.State[[]brokenMetaPrompt](nil).WithEqual(deepEqual),
		migrationItems: ggui.State[[]*protocol.MigrationItemInfo](nil).WithEqual(deepEqual),
		loading:        ggui.State(false),
		loadErr:        ggui.State(""),
		open:           ggui.State(0),
		help:           ggui.State(false),
	}
	if m != nil {
		pg.onChange = m.invalidateSessionMetaPrompts
		pg.hl = m.hl
		pg.palette = m.themePalette
		pg.wake = m.wake
	}
	for _, b := range spec.BuiltinMetaPrompts() {
		pg.builtins = append(pg.builtins, builtinLine{ID: pg.id(), MP: b})
	}
	pg.load(false)
	return pg
}

// shownBuiltins returns built-in meta prompts not overridden by a user draft or
// broken user file. Reactive.
func (pg *metaPromptPage) shownBuiltins() []builtinLine {
	drafts, broken := signal.Get(pg.drafts), signal.Get(pg.broken)
	var out []builtinLine
	for _, b := range pg.builtins {
		name := b.MP.Name
		overriddenByDraft := slices.ContainsFunc(drafts, func(d metaPromptDraft) bool {
			return d.Scope == spec.ScopeUser && (d.File == name || d.From == name)
		})
		overriddenByBroken := slices.ContainsFunc(broken, func(x brokenMetaPrompt) bool {
			return x.Scope == spec.ScopeUser && x.Name == name
		})
		if !overriddenByDraft && !overriddenByBroken {
			out = append(out, b)
		}
	}
	return out
}

func (pg *metaPromptPage) builtin(id int) *spec.MetaPrompt {
	for _, b := range pg.builtins {
		if b.ID == id {
			return b.MP
		}
	}
	return nil
}

// copyBuiltin starts an unsaved user-scoped copy of built-in mp and opens it.
func (pg *metaPromptPage) copyBuiltin(mp *spec.MetaPrompt) {
	d := pg.draftOf(mp, spec.ScopeUser, "")
	d.File, d.From = "", mp.Name
	signal.Set(pg.drafts, append(slices.Clone(signal.Peek(pg.drafts)), d))
	signal.Set(pg.open, d.ID)
}

func (pg *metaPromptPage) id() int { pg.nextID++; return pg.nextID }

func (pg *metaPromptPage) activeProjectDir() string {
	if pg.m == nil {
		return ""
	}
	if sel := pg.m.layout.peekActiveTab(); sel != "" {
		if s, ok := pg.m.session(sel); ok && s.GetProject() != "" && pg.m.remoteID(s.GetNodeId()) == "" {
			return s.GetProject()
		}
	}
	return ""
}

// reload fetches all meta prompts from the local daemon, dropping unsaved edits.
func (pg *metaPromptPage) reload() {
	pg.load(true)
}

func (pg *metaPromptPage) load(dropUnsaved bool) {
	if pg.m == nil || pg.m.link == nil || !pg.m.link.isLinked() {
		signal.Set(pg.loading, false)
		signal.Set(pg.loadErr, "")
		return
	}
	pg.reloadGen++
	gen := pg.reloadGen
	projectDir := pg.activeProjectDir()
	req := &protocol.ListMetaPrompts{
		ProjectDir:       projectDir,
		IncludeContent:   true,
		IncludeShadowed:  true,
		IncludeMigration: true,
	}
	signal.Set(pg.loading, true)
	signal.Set(pg.loadErr, "")
	apply := func(res *protocol.MetaPrompts, err error) {
		if pg.reloadGen != gen {
			return
		}
		signal.Set(pg.loading, false)
		if err != nil {
			signal.Set(pg.loadErr, err.Error())
			return
		}
		var drafts []metaPromptDraft
		var broken []brokenMetaPrompt
		for _, info := range res.GetItems() {
			scope := spec.Scope(info.GetScope())
			if scope == spec.ScopeBuiltin {
				continue
			}
			if info.GetParseError() != "" {
				broken = append(broken, brokenMetaPrompt{
					Name:  info.GetName(),
					Scope: scope,
					Path:  info.GetPath(),
					Err:   info.GetParseError(),
				})
				continue
			}
			mp, perr := spec.ParseMetadata(info.GetName(), info.GetContent())
			if perr != nil {
				broken = append(broken, brokenMetaPrompt{
					Name:  info.GetName(),
					Scope: scope,
					Path:  info.GetPath(),
					Err:   perr.Error(),
				})
				continue
			}
			mp.Scope = scope
			mp.Path = info.GetPath()
			pDir := ""
			if scope == spec.ScopeProject {
				pDir = cmp.Or(info.GetRepoRoot(), projectDir)
			}
			d := pg.draftOf(mp, scope, pDir)
			d.ShadowedBy = info.GetShadowedBy()
			drafts = append(drafts, d)
		}
		// On initial background load, preserve any unsaved drafts the user
		// started (via Add or Copy to edit) before the RPC returned.
		if !dropUnsaved {
			for _, existing := range signal.Peek(pg.drafts) {
				if existing.File == "" {
					drafts = append(drafts, existing)
				}
			}
		}
		signal.Set(pg.drafts, drafts)
		signal.Set(pg.broken, broken)
		signal.Set(pg.migrationItems, res.GetMigrationItems())
	}
	if pg.m.post == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := pg.m.link.client(ctx)
		if err != nil {
			apply(nil, err)
			return
		}
		res, err := c.ListMetaPrompts(ctx, req)
		apply(res, err)
		return
	}
	fetch(pg.m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.MetaPrompts, error) {
		return c.ListMetaPrompts(ctx, req)
	}, apply)
}

func (pg *metaPromptPage) draftOf(mp *spec.MetaPrompt, scope spec.Scope, projectDir string) metaPromptDraft {
	if scope == "" {
		scope = spec.ScopeUser
	}
	mode := mp.Mode
	if mode == "" {
		mode = spec.ModePrompt
	}
	d := metaPromptDraft{
		ID:          pg.id(),
		File:        mp.Name,
		Scope:       scope,
		ProjectDir:  projectDir,
		Name:        mp.Name,
		Description: mp.Description,
		Agents:      strings.Join(mp.Agents, ", "),
		Tags:        strings.Join(mp.Tags, ", "),
		Mode:        mode,
		Body:        mp.Body,
	}
	if scope == spec.ScopeUser && spec.BuiltinMetaPrompt(mp.Name) != nil {
		d.From = mp.Name
	}
	for _, a := range mp.Args {
		ad := argDraft{
			ID:       pg.id(),
			Name:     a.Name,
			Type:     a.Type,
			Options:  strings.Join(a.Options, ", "),
			Describe: a.Description,
			Required: a.Required,
			Rest:     a.Rest,
		}
		if a.Default != nil {
			ad.Default = *a.Default
		}
		d.Args = append(d.Args, ad)
	}
	d.Saved = d.metaPromptFields
	return d
}

// metaPrompt converts draft fields into an unchecked spec.MetaPrompt.
func (d metaPromptFields) metaPrompt() *spec.MetaPrompt {
	mode := d.Mode
	if mode == "" {
		mode = spec.ModePrompt
	}
	mp := &spec.MetaPrompt{
		Name:        strings.TrimSpace(d.Name),
		Description: strings.TrimSpace(d.Description),
		Agents:      splitList(d.Agents),
		Tags:        splitTags(d.Tags),
		Mode:        mode,
		Body:        d.Body,
	}
	for _, a := range d.Args {
		t := a.Type
		if t == "" {
			t = spec.String
		}
		canRest := t == spec.String || t == spec.Text || t == spec.Files || t == spec.List
		arg := spec.Arg{
			Name:        strings.TrimSpace(a.Name),
			Type:        t,
			Description: strings.TrimSpace(a.Describe),
			Required:    a.Required,
			Rest:        a.Rest && canRest,
		}
		if arg.Type.HasOptions() {
			arg.Options = splitOptions(a.Options)
		}
		if v := a.Default; strings.TrimSpace(v) != "" && !a.Required {
			arg.Default = &v
		}
		mp.Args = append(mp.Args, arg)
	}
	return mp
}

func (d metaPromptDraft) edited() bool {
	return d.File == "" || !deepEqual(d.metaPromptFields, d.Saved)
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
}

func splitTags(s string) []string {
	var out []string
	for _, part := range splitList(s) {
		part = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), "#"))
		if part != "" && !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return out
}

func splitOptions(s string) []string {
	var out []string
	for part := range strings.FieldsFuncSeq(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if part = strings.TrimSpace(part); part != "" && !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return out
}

func (pg *metaPromptPage) update(id int, f func(*metaPromptDraft)) {
	drafts := slices.Clone(signal.Peek(pg.drafts))
	for i := range drafts {
		if drafts[i].ID == id {
			drafts[i].Args = slices.Clone(drafts[i].Args)
			f(&drafts[i])
		}
	}
	signal.Set(pg.drafts, drafts)
}

func (pg *metaPromptPage) draft(id int) metaPromptDraft {
	for _, d := range signal.Get(pg.drafts) {
		if d.ID == id {
			return d
		}
	}
	return metaPromptDraft{}
}

func (pg *metaPromptPage) field(id int, f func(*metaPromptDraft) *string) ggui.Binding[string] {
	return ggui.Bind(func(read ggui.Read) string { d := pg.draft(id); return *f(&d) },
		func(turn ggui.UI, v string) { pg.update(id, func(d *metaPromptDraft) { *f(d) = v }) })
}

func argField[T any](pg *metaPromptPage, id, arg int, f func(*argDraft) *T) ggui.Binding[T] {
	return ggui.Bind(func(read ggui.Read) T {
		var zero T
		for _, a := range pg.draft(id).Args {
			if a.ID == arg {
				return *f(&a)
			}
		}
		return zero
	}, func(turn ggui.UI, v T) {
		pg.update(id, func(d *metaPromptDraft) {
			for i := range d.Args {
				if d.Args[i].ID == arg {
					*f(&d.Args[i]) = v
				}
			}
		})
	})
}

func (pg *metaPromptPage) add(name string) error {
	name = strings.TrimSpace(name)
	if err := pg.checkName(0, spec.ScopeUser, name); err != nil {
		return err
	}
	d := metaPromptDraft{
		ID:    pg.id(),
		Scope: spec.ScopeUser,
		Name:  name,
		Mode:  spec.ModePrompt,
	}
	signal.Set(pg.drafts, append(slices.Clone(signal.Peek(pg.drafts)), d))
	signal.Set(pg.open, d.ID)
	return nil
}

func (pg *metaPromptPage) checkName(id int, scope spec.Scope, name string) error {
	if !spec.ValidName(name) {
		return errors.New(T("A meta prompt's name has no spaces, slashes or colons"))
	}
	if scope == "" {
		scope = spec.ScopeUser
	}
	if scope == spec.ScopeUser && spec.BuiltinMetaPrompt(name) != nil && !slices.ContainsFunc(signal.Peek(pg.drafts), func(d metaPromptDraft) bool {
		return d.ID == id && d.From == name
	}) {
		return fmt.Errorf(T("There is a built-in meta prompt named %s; copy it to edit it"), name)
	}
	for _, d := range signal.Peek(pg.drafts) {
		if d.ID != id && d.Scope == scope && (strings.TrimSpace(d.Name) == name || d.File == name) {
			return fmt.Errorf(T("There is already a meta prompt named %s"), name)
		}
	}
	return nil
}

// save validates draft id statically and writes it through the daemon's
// SaveMetaPrompt RPC (removing the old name via DeleteMetaPrompt on rename).
func (pg *metaPromptPage) save(id int) {
	d := signal.Untrack(func() metaPromptDraft { return pg.draft(id) })
	if d.Saving {
		return
	}
	scope := d.Scope
	if scope == "" {
		scope = spec.ScopeUser
	}
	mp := d.metaPrompt()
	fail := func(err error) {
		pg.update(id, func(d *metaPromptDraft) {
			d.Saving = false
			d.Err = err.Error()
		})
	}
	if err := pg.checkName(id, scope, mp.Name); err != nil {
		fail(err)
		return
	}
	data := spec.Format(mp)
	if _, err := spec.ParseStatic(mp.Name, data); err != nil {
		fail(err)
		return
	}
	if pg.m == nil || pg.m.link == nil || !pg.m.link.isLinked() {
		fail(errors.New(T("Daemon link is unavailable")))
		return
	}
	replace := d.File == mp.Name || d.From == mp.Name
	oldFile := d.File
	saveReq := &protocol.SaveMetaPrompt{
		ProjectDir: d.ProjectDir,
		Scope:      string(scope),
		Name:       mp.Name,
		Content:    data,
		Replace:    replace,
	}
	pg.update(id, func(cur *metaPromptDraft) {
		cur.Saving = true
		cur.Err = ""
	})
	work := func(ctx context.Context, c *client.Client) (*protocol.MetaPromptSaved, error) {
		saved, err := c.SaveMetaPrompt(ctx, saveReq)
		if err != nil {
			return nil, err
		}
		if oldFile != "" && oldFile != mp.Name {
			if _, derr := c.DeleteMetaPrompt(ctx, &protocol.DeleteMetaPrompt{
				ProjectDir: d.ProjectDir,
				Scope:      string(scope),
				Name:       oldFile,
			}); derr != nil {
				// Best-effort cleanup; ignore already-missing errors.
				if !strings.Contains(strings.ToLower(derr.Error()), "no such file") && !strings.Contains(strings.ToLower(derr.Error()), "not exist") {
					return saved, derr
				}
			}
		}
		return saved, nil
	}
	finish := func(_ *protocol.MetaPromptSaved, err error) {
		if err != nil {
			fail(err)
			return
		}
		pg.update(id, func(cur *metaPromptDraft) {
			cur.Saving = false
			cur.File = mp.Name
			cur.Name = mp.Name
			cur.Err = ""
			if cur.From != mp.Name {
				cur.From = ""
			}
			cur.Saved = cur.metaPromptFields
		})
		if pg.onChange != nil {
			pg.onChange()
		}
	}
	if pg.m.post == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := pg.m.link.client(ctx)
		if err != nil {
			finish(nil, err)
			return
		}
		res, err := work(ctx, c)
		finish(res, err)
		return
	}
	fetch(pg.m, 10*time.Second, work, finish)
}

func (pg *metaPromptPage) revert(id int) {
	pg.update(id, func(d *metaPromptDraft) {
		d.metaPromptFields = d.Saved
		d.Err = ""
	})
}

// remove deletes draft id on the daemon (via DeleteMetaPrompt when saved) and
// removes it from the list.
func (pg *metaPromptPage) remove(m *model, id int) {
	d := signal.Untrack(func() metaPromptDraft { return pg.draft(id) })
	finish := func(err error) {
		if err != nil {
			if m != nil && m.toaster != nil {
				m.toaster.Push(ui.Toast(T("Could not delete the meta prompt"), err.Error()).Destructive())
			}
			return
		}
		signal.Set(pg.drafts, slices.DeleteFunc(slices.Clone(signal.Peek(pg.drafts)), func(x metaPromptDraft) bool { return x.ID == id }))
		if m != nil {
			m.invalidateSessionMetaPrompts()
		}
		if pg.onChange != nil {
			pg.onChange()
		}
	}
	if d.File == "" {
		finish(nil)
		return
	}
	if m == nil || m.link == nil || !m.link.isLinked() {
		finish(errors.New(T("Daemon link is unavailable")))
		return
	}
	scope := d.Scope
	if scope == "" {
		scope = spec.ScopeUser
	}
	req := &protocol.DeleteMetaPrompt{
		ProjectDir: d.ProjectDir,
		Scope:      string(scope),
		Name:       d.File,
	}
	if m.post == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			finish(err)
			return
		}
		_, err = c.DeleteMetaPrompt(ctx, req)
		finish(err)
		return
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.MetaPromptDeleted, error) {
		return c.DeleteMetaPrompt(ctx, req)
	}, func(_ *protocol.MetaPromptDeleted, err error) {
		finish(err)
	})
}

func (pg *metaPromptPage) addArg(id int) {
	pg.update(id, func(d *metaPromptDraft) {
		name := "arg"
		for n := 2; slices.ContainsFunc(d.Args, func(a argDraft) bool { return a.Name == name }); n++ {
			name = "arg" + strconv.Itoa(n)
		}
		d.Args = append(d.Args, argDraft{ID: pg.id(), Name: name, Type: spec.String})
	})
}

func (pg *metaPromptPage) removeArg(id, arg int) {
	pg.update(id, func(d *metaPromptDraft) {
		d.Args = slices.DeleteFunc(d.Args, func(a argDraft) bool { return a.ID == arg })
	})
}

func (pg *metaPromptPage) moveArg(id, arg, delta int) {
	pg.update(id, func(d *metaPromptDraft) {
		i := slices.IndexFunc(d.Args, func(a argDraft) bool { return a.ID == arg })
		j := i + delta
		if i >= 0 && j >= 0 && j < len(d.Args) {
			d.Args[i], d.Args[j] = d.Args[j], d.Args[i]
		}
	})
}

// Page ------------------------------------------------------------------------

func metaPromptSettings(m *model) ggui.Widget {
	pg := newMetaPromptPage(m)
	shape := ggui.Derived(func(read ggui.Read) string {
		var b strings.Builder
		for _, d := range read.Get(pg.drafts) {
			fmt.Fprintf(&b, "%d(%s:", d.ID, d.Scope)
			for _, a := range d.Args {
				fmt.Fprintf(&b, "%d,", a.ID)
			}
			b.WriteString(")")
		}
		for _, l := range pg.shownBuiltins() {
			fmt.Fprintf(&b, "b%d", l.ID)
		}
		return b.String()
	})
	shown := ggui.Derived(func(read ggui.Read) int {
		drafts, builtins, o := read.Get(pg.drafts), pg.shownBuiltins(), read.Get(pg.open)
		switch {
		case slices.ContainsFunc(drafts, func(d metaPromptDraft) bool { return d.ID == o }),
			slices.ContainsFunc(builtins, func(l builtinLine) bool { return l.ID == o }):
			return o
		case len(drafts) > 0:
			return drafts[0].ID
		case len(builtins) > 0:
			return builtins[0].ID
		}
		return o
	})

	migrationBanner := ggui.View(pg.migrationItems, func(items []*protocol.MigrationItemInfo) ggui.Widget {
		var needing []*protocol.MigrationItemInfo
		for _, it := range items {
			if it.GetKind() == "meta-prompt" && it.GetStatus() == "needs_agent" {
				needing = append(needing, it)
			}
		}
		if len(needing) == 0 {
			return widget.EmptyBox()
		}
		rows := []ggui.Widget{
			widget.Box(widget.Row(
				icon("sparkles").Size(16).Color(skin.DotWaiting),
				widget.Expanded(widget.Column(
					widget.Text(T("Legacy templates need agent migration")).Size(13.5).Weight(ggui.WeightMedium),
					muted(widget.Text(T("These v1 prompt templates could not be converted deterministically. Let an agent upgrade them to Meta Prompts v2 and propose saving the result.")).Size(12)),
				).Gap(3).Stretch()),
				ui.Button(T("Migrate all with Agent"), func(ggui.UI) {
					m.startMigrationWithAgent("meta-prompt", "")
				}).Outline(),
			).Gap(12).Align(widget.AlignCenter)).Pad(12, 16),
		}
		for _, item := range needing {
			it := item
			var diagLines []ggui.Widget
			diagLines = append(diagLines, widget.Row(
				widget.Text("//"+it.GetName()).Size(13).Font(ggui.DefaultMonoFont()).Weight(ggui.WeightMedium),
				muted(widget.Text(prettyPath(it.GetPath())).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis()),
			).Gap(8).Align(widget.AlignCenter))
			for _, diag := range it.GetDiagnostics() {
				diagLines = append(diagLines, widget.Text("• "+diag).Size(12).Color(uitheme.Destructive))
			}
			rows = append(rows, widget.Box(widget.Row(
				widget.Expanded(widget.Column(diagLines...).Gap(3).Stretch()),
				ui.Button(T("Migrate with Agent"), func(ggui.UI) {
					m.startMigrationWithAgent("meta-prompt", it.GetName())
				}).Name(Tf("Migrate %s with Agent", it.GetName())),
			).Gap(12).Align(widget.AlignCenter)).Pad(10, 16))
		}
		return card(rows...)
	})

	broken := ggui.View(pg.broken, func(broken []brokenMetaPrompt) ggui.Widget {
		if len(broken) == 0 {
			return widget.EmptyBox()
		}
		rows := make([]ggui.Widget, len(broken))
		for i, b := range broken {
			rows[i] = row(b.Name+".md", b.Err, scopeTag(b.Scope))
		}
		return section(T("Could not read"), card(rows...))
	})

	loadErrBanner := ggui.View(pg.loadErr, func(errText string) ggui.Widget {
		if errText == "" {
			return widget.EmptyBox()
		}
		return card(widget.Box(warnLine("alert-triangle", uitheme.Destructive, errText)).Pad(10, 14))
	})

	name := ggui.State("")
	note := ggui.State("")
	add := func() {
		if err := pg.add(signal.Peek(name)); err != nil {
			signal.Set(note, err.Error())
			return
		}
		signal.Set(name, "")
		signal.Set(note, "")
	}
	addCard := func(compact bool) ggui.Widget {
		files := widget.Wrap(
			ui.Button(T("Open folder"), signal.Action(openFolder(config.MetaPromptsDir))).Ghost(),
			ui.Button(T("Reload"), signal.Action(pg.reload)).Ghost(),
			ui.Button(T("Language reference"), func(turn ggui.UI) { turn.Set(pg.help, true) }).Ghost(),
		).Gap(6).RunGap(4)
		hint := T("Each meta prompt is a Markdown file in ~/.mako/meta-prompts (user) or <repo>/.mako/meta-prompts (project).")
		var folder ggui.Widget = stackedRow(T("Meta prompt files"), hint, files)
		if compact {
			folder = widget.Box(ui.Tooltip(files, hint)).Pad(6, 8)
		}
		return card(
			addField(T("Add a meta prompt"), T("Called in Chat by its name after two slashes."), "review", T("New meta prompt name"), name, note, add, compact),
			folder,
		)
	}
	list := ggui.Remount(shape, func(ggui.Build, string) ggui.Widget {
		drafts := signal.Peek(pg.drafts)
		builtins := signal.Untrack(pg.shownBuiltins)
		items := func(inline bool) ggui.Widget {
			var items []ggui.Widget
			if len(drafts) == 0 {
				items = append(items, widget.Box(muted(widget.Text(T("No meta prompts of yours yet. Add one below.")).Size(13))).Pad(14, 16))
			}
			for _, d := range drafts {
				items = append(items, metaPromptItem(m, pg, shown, d, inline))
			}
			for _, l := range builtins {
				items = append(items, builtinItem(m, pg, shown, l, inline))
			}
			return card(items...)
		}
		detail := ggui.Remount(shown, func(_ ggui.Build, id int) ggui.Widget {
			if b := pg.builtin(id); b != nil {
				return builtinDetail(m, pg, b)
			}
			if id == 0 {
				return widget.EmptyBox()
			}
			return metaPromptDetail(m, pg, pg.draft(id))
		})
		return listBeside(
			widget.Column(items(false), broken, addCard(true)).Gap(20).Stretch(),
			detail,
			widget.Column(items(true), broken, addCard(false)).Gap(pageGap).Stretch(),
		)
	})
	return listPage(
		T("Meta Prompts"),
		T("Prompts and workflows invoked in Chat with //name, resolved across project, user, and built-in scopes. Use {{name}} for arguments or built-in variables (agent, profile, model, project, branch, repo, date), Svelte-style control flow, {@use}, and sandboxed JavaScript."),
		widget.Stack(
			widget.Column(migrationBanner, loadErrBanner, list).Gap(16).Stretch(),
			metaPromptReference(m, pg.help),
		),
	)
}

func metaPromptReference(m *model, open *ggui.StateValue[bool]) ggui.Widget {
	content := ggui.If(open, func() ggui.Widget {
		var page ggui.Widget
		if m != nil {
			page = markdownText(m, spec.Reference())
		} else {
			page = mdview.Column(mdview.Base{}, spec.Reference())
		}
		scroll := skin.Scroll(page).Gutter()
		return widget.Box(widget.SelectionArea(scroll)).Height(600)
	})
	return surface.Present(open, ui.Dialog(T("Meta prompt language"), skin.ScrollControls(content)).Description(T("Front matter, variables, blocks, {@use}, shared-scope scripts, and the mako object, as the built-in //meta teaches agents.")).Width(820))
}

func metaPromptItem(m *model, pg *metaPromptPage, shown ggui.Readable[int], d metaPromptDraft, inline bool) ggui.Widget {
	id := d.ID
	summary := ggui.Reactive(func() ggui.Widget {
		cur := pg.draft(id)
		text := cur.metaPrompt().Usage()
		if cur.Description != "" {
			text = strings.TrimSpace(cur.Description + "  " + text)
		}
		if cur.edited() {
			text = T("Not saved") + " · " + text
		}
		return widget.Text(text).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
	})
	title := ggui.Reactive(func() ggui.Widget {
		return widget.Text("//" + pg.draft(id).Name).Size(13.5).Weight(ggui.WeightMedium).NoWrap()
	})
	label := []ggui.Widget{icon("file-text").Size(15).Color(skin.Muted), title}
	if d.Scope == spec.ScopeProject {
		label = append(label, scopeTag(d.Scope))
	}
	if d.Mode == spec.ModeWorkflow {
		label = append(label, pill(T("Workflow"), skin.AccentBright))
	}
	label = append(label, widget.Expanded(summary))
	if !inline {
		chosen := ggui.Map(shown, func(s int) bool { return s == id })
		return widget.Box(listItem(widget.Row(label...).Gap(10).Align(widget.AlignCenter), chosen,
			func() { signal.Set(pg.open, id) }, Tf("%s meta prompt", d.Name))).Pad(4, 8)
	}
	isOpen := ggui.Map(pg.open, func(o int) bool { return o == id })
	head := ui.ButtonWith(widget.Row(append(label, chevron(isOpen, 13, skin.ExtraMuted))...).Gap(10).Align(widget.AlignCenter),
		func(turn ggui.UI) { turn.Set(pg.open, pick(turn.Peek(pg.open) == id, 0, id)) }).
		Ghost().Pad(8, 10).Radius(7).Name(Tf("%s meta prompt", d.Name))
	return widget.Box(widget.Column(
		head,
		reveal(isOpen, func() ggui.Widget { return widget.Padding(metaPromptEditor(m, pg, d), 6, 10, 10, 35) }),
	).Stretch()).Pad(4, 8)
}

func metaPromptDetail(m *model, pg *metaPromptPage, d metaPromptDraft) ggui.Widget {
	id := d.ID
	return detailCard(widget.Row(
		icon("file-text").Size(18).Color(skin.Muted),
		ggui.Reactive(func() ggui.Widget {
			return widget.Text("//" + pg.draft(id).Name).Size(16).Weight(ggui.WeightSemibold).NoWrap()
		}),
		scopeTag(d.Scope),
	).Gap(10).Align(widget.AlignCenter), metaPromptEditor(m, pg, d))
}

func metaPromptEditor(m *model, pg *metaPromptPage, d metaPromptDraft) ggui.Widget {
	id := d.ID
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	previewOpen := ggui.State(false)
	metaBar := ggui.Reactive(func() ggui.Widget {
		cur := pg.draft(id)
		usage := strings.TrimSpace("//" + cur.Name + " " + cur.metaPrompt().Usage())
		badges := []ggui.Widget{
			widget.Expanded(widget.Text(usage).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.Muted).NoWrap().Ellipsis()),
		}
		if cur.Mode == spec.ModeWorkflow {
			badges = append(badges, pill(T("Workflow"), skin.AccentBright))
		}
		if cur.Body != "" && (len(spec.Scripts(cur.Body)) > 0 || strings.Contains(cur.Body, "{#") || strings.Contains(cur.Body, "{@")) {
			badges = append(badges, pill(T("Script"), skin.DotDone))
		}
		if strings.Contains(cur.Body, "mako.") && m != nil {
			badges = append(badges, ui.Button(T("API keys…"), func(turn ggui.UI) { turn.Set(m.settings.Section, "apikeys") }).Ghost().Pad(4, 8).Name(T("Open API keys settings")))
		}
		badges = append(badges, iconButton("book-open", T("Language reference"), func() { signal.Set(pg.help, true) }))
		return widget.Box(widget.Row(badges...).Gap(8).Align(widget.AlignCenter)).
			Fill(skin.Surface0).Border(1, skin.Border).Radius(7).Pad(6, 10)
	})

	modeBind := ggui.Bind(
		func(read ggui.Read) string {
			mode := pg.draft(id).Mode
			if mode == "" {
				return string(spec.ModePrompt)
			}
			return string(mode)
		},
		func(turn ggui.UI, v string) {
			pg.update(id, func(cur *metaPromptDraft) { cur.Mode = spec.Mode(v) })
		},
	)

	children := []ggui.Widget{
		metaBar,
		widget.Row(
			widget.Expanded(compactField(T("Name"), T("Called as //name. Renaming it renames its file."),
				ui.TextField(pg.field(id, func(d *metaPromptDraft) *string { return &d.Name })).Style(mono).Name(T("Meta prompt name")))),
			widget.Expanded(compactField(T("Agents"), T("The agents and profiles it is offered to; none checked for every agent."),
				metaPromptAgents(m, pg.field(id, func(d *metaPromptDraft) *string { return &d.Agents })))),
		).Gap(10),
		widget.Row(
			widget.Expanded(compactField(T("Description"), T("Shown beside its name in Chat's list."),
				ui.TextField(pg.field(id, func(d *metaPromptDraft) *string { return &d.Description })).Name(T("Meta prompt description")))),
			compactField(T("Mode"), T("Prompt sends rendered text; Workflow runs scripts without sending an empty turn."),
				ui.ToggleGroup(modeBind).Options([]string{string(spec.ModePrompt), string(spec.ModeWorkflow)}).
					Format(func(s string) string { return T(metaPromptModeLabels[s]) }).Name(T("Meta prompt mode"))),
		).Gap(10),
		compactField(T("Tags"), T("Optional lowercase tags separated by commas, shown in the // menu."),
			ui.TextField(pg.field(id, func(d *metaPromptDraft) *string { return &d.Tags })).Style(mono).Placeholder("review, security").Name(T("Meta prompt tags"))),
	}
	if d.From != "" {
		children = append(children, muted(widget.Text(Tf("Stands in for the built-in //%s; deleting it brings the built-in back.", d.From)).Size(12)))
	}
	if d.ShadowedBy != "" {
		children = append(children, muted(widget.Text(Tf("Currently shadowed by a %s-scope meta prompt of the same name.", d.ShadowedBy)).Size(12)))
	}
	for i, a := range d.Args {
		children = append(children, argCard(pg, id, a, i == 0, i == len(d.Args)-1, mono))
	}
	children = append(children,
		widget.Row(ui.ButtonWith(widget.Row(icon("plus").Size(14), widget.Text(T("Add argument")).Size(13)).Gap(6),
			func(ggui.UI) { pg.addArg(id) }).Ghost().Pad(6, 10).Radius(7).Name(T("Add argument"))),
		compactField(T("Prompt"), T("What it sends, written as Svelte-style markup: {{name}} or {{expression}}, {#if}, {#each}, {#match}, {#snippet}, {@const}, {@render}, and {@use}; type {{ or { to pick. A ```js run block shares top-level const/let declarations with later markup and blocks; a ```js block returns its value into the output."),
			metaPromptBody(pg, id, mono)),
		metaPromptPreviewCard(m, pg, id, previewOpen, mono),
		ggui.Reactive(func() ggui.Widget {
			if e := pg.draft(id).Err; e != "" {
				return widget.Text(e).Size(12).Color(uitheme.Destructive)
			}
			return widget.EmptyBox()
		}),
	)
	edited := ggui.Derived(func(read ggui.Read) bool { return pg.draft(id).edited() })
	saving := ggui.Derived(func(read ggui.Read) bool { return pg.draft(id).Saving })
	canSave := ggui.Derived(func(read ggui.Read) bool { return read.Get(edited) && !read.Get(saving) })
	revertable := ggui.Derived(func(read ggui.Read) bool { return read.Get(edited) && pg.draft(id).File != "" && !read.Get(saving) })
	children = append(children, widget.Row(
		ui.Button(T("Save"), func(ggui.UI) { pg.save(id) }).BindDisabled(not(canSave)),
		ui.Button(T("Revert"), func(ggui.UI) { pg.revert(id) }).Ghost().BindDisabled(not(revertable)),
		widget.Spacer(),
		ui.Button(T("Delete meta prompt"), func(ggui.UI) {
			cur := signal.Untrack(func() metaPromptDraft { return pg.draft(id) })
			body := T("Its file is deleted from the meta prompts folder.")
			if cur.From != "" {
				body = Tf("Its file is deleted from the meta prompts folder, and the built-in //%s is used again.", cur.From)
			}
			m.askConfirm(confirmation{
				Title:  Tf("Delete //%s?", cur.Name),
				Body:   body,
				Action: T("Delete"),
				Run:    func() { pg.remove(m, id) },
			})
		}).Ghost(),
	).Gap(8).Align(widget.AlignCenter))
	return widget.Column(children...).Gap(10).Stretch()
}

func not(b ggui.Readable[bool]) ggui.Readable[bool] {
	return ggui.Map(b, func(v bool) bool { return !v })
}

func argCard(pg *metaPromptPage, id int, a argDraft, first, last bool, mono ggui.TextStyle) ggui.Widget {
	arg := a.ID
	kind := argField(pg, id, arg, func(a *argDraft) *spec.Type { return &a.Type })
	required := argField(pg, id, arg, func(a *argDraft) *bool { return &a.Required })
	optionsBind := argField(pg, id, arg, func(a *argDraft) *string { return &a.Options })
	defaultBind := argField(pg, id, arg, func(a *argDraft) *string { return &a.Default })

	typeSelect := widget.Box(ui.Select(kind).Options(spec.Types).Format(func(t spec.Type) string {
		if label := metaPromptTypeLabels[string(t)]; label != "" {
			return T(label)
		}
		return string(t)
	}).Name(T("Argument type"))).Width(170)

	head := widget.Row(
		icon("type").Size(14).Color(skin.Muted),
		widget.Box(ui.TextField(argField(pg, id, arg, func(a *argDraft) *string { return &a.Name })).
			Style(mono).Name(T("Argument name"))).Width(150),
		typeSelect,
		ui.Switch(required, T("Required")).Name(T("Required")),
		widget.Spacer(),
		ui.Tooltip(ui.ButtonWith(icon("chevron-up").Size(14), func(ggui.UI) { pg.moveArg(id, arg, -1) }).
			Ghost().Pad(4).Radius(6).BindDisabled(ggui.Const(first)).Name(T("Move argument up")), T("Move up")),
		ui.Tooltip(ui.ButtonWith(icon("chevron-down").Size(14), func(ggui.UI) { pg.moveArg(id, arg, 1) }).
			Ghost().Pad(4).Radius(6).BindDisabled(ggui.Const(last)).Name(T("Move argument down")), T("Move down")),
		ui.ButtonWith(icon("trash-2").Size(14), func(ggui.UI) { pg.removeArg(id, arg) }).Ghost().Pad(6).Radius(6).
			Name(T("Remove argument")),
	).Gap(6).Align(widget.AlignCenter)

	hasOptions := ggui.Map(kind, func(k spec.Type) bool { return k.HasOptions() })
	canRest := ggui.Map(kind, func(k spec.Type) bool {
		return last && (k == spec.String || k == spec.Text || k == spec.Files || k == spec.List || k == "")
	})

	optionChips := ggui.Reactive(func() ggui.Widget {
		opts := splitOptions(signal.Get(optionsBind))
		if len(opts) == 0 {
			return widget.EmptyBox()
		}
		chips := make([]ggui.Widget, 0, len(opts))
		for _, opt := range opts {
			val := opt
			rm := ui.ButtonWith(icon("x").Size(11).Color(skin.Muted), func(turn ggui.UI) {
				next := slices.DeleteFunc(splitOptions(turn.Peek(optionsBind)), func(x string) bool { return x == val })
				turn.Set(optionsBind, strings.Join(next, ", "))
			}).Ghost().Pad(2).Radius(4).Name(Tf("Remove option %s", val))
			chips = append(chips, widget.Box(widget.Row(
				widget.Text(val).Size(12).Font(mono.Font).NoWrap(),
				rm,
			).Gap(4).Align(widget.AlignCenter)).Pad(2, 6).Radius(5).Fill(skin.Surface2).Border(1, skin.Border))
		}
		return widget.Wrap(chips...).Gap(6).RunGap(6)
	})

	defaultControl := ggui.Reactive(func() ggui.Widget {
		k := signal.Get(kind)
		req := signal.Get(required)
		switch {
		case k.HasOptions():
			opts := append([]string{""}, splitOptions(signal.Get(optionsBind))...)
			if cur := signal.Get(defaultBind); cur != "" && !slices.Contains(opts, cur) {
				opts = append(opts, cur)
			}
			return ui.Select(defaultBind).Options(opts).Format(func(v string) string {
				if v == "" {
					return T("None")
				}
				return v
			}).BindDisabled(ggui.Const(req)).Name(T("Argument default"))
		case k == spec.Boolean:
			return ui.Select(defaultBind).Options([]string{"", "true", "false"}).Format(func(v string) string {
				if v == "" {
					return T("None")
				}
				return v
			}).BindDisabled(ggui.Const(req)).Name(T("Argument default"))
		default:
			return ui.TextField(defaultBind).Style(mono).Name(T("Argument default")).BindDisabled(ggui.Const(req))
		}
	})

	return widget.Box(widget.Column(
		head,
		ggui.If(canRest, func() ggui.Widget {
			return ui.Switch(argField(pg, id, arg, func(a *argDraft) *bool { return &a.Rest }),
				T("Takes the rest of the call as typed, unquoted")).Name(T("Takes the rest"))
		}),
		ggui.If(hasOptions, func() ggui.Widget {
			return compactField(T("Options"), T("Predefined choices separated by commas."),
				widget.Column(
					optionChips,
					ui.TextField(optionsBind).Style(mono).Placeholder("dev, staging, prod").Name(T("Argument options")),
				).Gap(6).Stretch())
		}),
		widget.Row(
			widget.Expanded(compactField(T("Default"), T("Its value when a call leaves it out; a required argument has none."), defaultControl)),
			widget.Expanded(compactField(T("Description"), T("What it is, for you to remember."),
				ui.TextField(argField(pg, id, arg, func(a *argDraft) *string { return &a.Describe })).
					Name(T("Argument description")))),
		).Gap(10),
	).Gap(8).Stretch()).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

type dryRunPreviewState struct {
	key     string
	loading bool
	output  string
	trace   []*protocol.MetaPromptTrace
	err     string
}

func samplePreviewArgs(parsed *spec.MetaPrompt) (values map[string]any, argLine string) {
	values = make(map[string]any, len(parsed.Args))
	parts := make([]string, 0, len(parsed.Args))
	for _, a := range parsed.Args {
		var s string
		switch {
		case a.Default != nil:
			s = *a.Default
		case a.Type.HasOptions() && len(a.Options) > 0:
			s = a.Options[0]
		case a.Type == spec.Boolean:
			s = "false"
		case a.Type == spec.Integer, a.Type == spec.Number:
			s = "1"
		case a.Type == spec.Branch:
			s = "main"
		case a.Type == spec.Agent:
			s = "claude"
		case a.Type == spec.File:
			s = "README.md"
		case a.Type == spec.Files:
			s = "README.md"
		case a.Type == spec.List:
			s = "item1,item2"
		default:
			s = "<" + a.Name + ">"
		}
		if a.Type.IsMulti() {
			vals, _ := spec.ParseMultiValue(s)
			values[a.Name] = vals
		} else {
			values[a.Name] = s
		}
		if a.Rest {
			parts = append(parts, s)
		} else {
			parts = append(parts, a.Name+"="+formatArgWord(s))
		}
	}
	return values, strings.Join(parts, " ")
}

func samplePreviewBuiltins(projectDir string) map[string]string {
	if projectDir == "" {
		projectDir = "/path/to/project"
	}
	return map[string]string{
		"agent":   "claude",
		"profile": "default",
		"model":   "sonnet",
		"project": projectDir,
		"branch":  "main",
		"repo":    "mako",
		"date":    time.Now().Format(time.DateOnly),
	}
}

const dryRunPreviewDebounce = 300 * time.Millisecond

type dryRunPreviewInput struct {
	open       bool
	name       string
	projectDir string
	source     string
}

func dryRunPreviewKey(projectDir string, source []byte) string {
	return projectDir + "\x00" + string(source)
}

// metaPromptPreviewCard renders the live preview section in the Settings
// editor: plain meta prompts render immediately in pure Go, while scripted or
// dynamic meta prompts debounce a daemon RunMetaPrompt(dry_run: true) call and
// render both the output and the MetaPromptTrace entries.
func metaPromptPreviewCard(m *model, pg *metaPromptPage, id int, open *ggui.StateValue[bool], mono ggui.TextStyle) ggui.Widget {
	dryState := ggui.State(dryRunPreviewState{}).WithEqual(deepEqual)
	previewInput := ggui.Derived(func(read ggui.Read) dryRunPreviewInput {
		if !read.Get(open) {
			return dryRunPreviewInput{}
		}
		cur := pg.draft(id)
		mp := cur.metaPrompt()
		return dryRunPreviewInput{
			open:       true,
			name:       cmp.Or(mp.Name, "preview"),
			projectDir: cmp.Or(cur.ProjectDir, pg.activeProjectDir()),
			source:     string(spec.Format(mp)),
		}
	})
	var (
		debounceTimer *time.Timer
		cancelRun     context.CancelFunc
		runSeq        uint64
	)

	cancelPending := func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
			debounceTimer = nil
		}
		if cancelRun != nil {
			cancel := cancelRun
			cancelRun = nil
			cancel()
		}
		runSeq++
		if st := signal.Peek(dryState); st.loading {
			signal.Set(dryState, dryRunPreviewState{})
		}
	}

	triggerDryRun := func(name, projectDir string, source []byte, argsLine string, builtins map[string]string, immediate bool) {
		key := dryRunPreviewKey(projectDir, source)
		if m == nil || m.link == nil || !m.link.isLinked() {
			signal.Set(dryState, dryRunPreviewState{
				key: key,
				err: T("Connect to a daemon to run a dry-run preview of scripted meta prompts."),
			})
			return
		}
		if debounceTimer != nil {
			debounceTimer.Stop()
			debounceTimer = nil
		}
		if cancelRun != nil {
			cancel := cancelRun
			cancelRun = nil
			cancel()
		}
		runSeq++
		seq := runSeq
		signal.Set(dryState, dryRunPreviewState{key: key, loading: true})

		execDry := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			cancelRun = cancel
			req := &protocol.RunMetaPrompt{
				Name:       cmp.Or(name, "preview"),
				ProjectDir: projectDir,
				Source:     source,
				Args:       argsLine,
				Builtins:   builtins,
				DryRun:     true,
			}
			post := m.post
			dispatch := func(fn func()) {
				if post != nil {
					post(fn)
				} else {
					fn()
				}
			}
			work := func() (*protocol.MetaPromptEvent, error) {
				c, err := m.link.client(ctx)
				if err != nil {
					return nil, err
				}
				return c.RunMetaPrompt(ctx, req, nil)
			}
			apply := func(ev *protocol.MetaPromptEvent, err error) {
				if runSeq != seq {
					return
				}
				if cancelRun != nil {
					c := cancelRun
					cancelRun = nil
					c()
				}
				if err != nil {
					if errors.Is(err, context.Canceled) {
						if st := signal.Peek(dryState); st.loading && st.key == key {
							signal.Set(dryState, dryRunPreviewState{})
						}
						return
					}
					signal.Set(dryState, dryRunPreviewState{key: key, err: err.Error()})
					return
				}
				signal.Set(dryState, dryRunPreviewState{
					key:    key,
					output: ev.GetOutput(),
					trace:  ev.GetTrace(),
				})
			}
			if post == nil {
				ev, err := work()
				apply(ev, err)
				return
			}
			go func() {
				ev, err := work()
				dispatch(func() { apply(ev, err) })
			}()
		}

		if immediate || m.post == nil {
			execDry()
			return
		}
		post := m.post
		debounceTimer = time.AfterFunc(dryRunPreviewDebounce, func() {
			post(func() {
				if runSeq == seq {
					debounceTimer = nil
					execDry()
				}
			})
		})
	}

	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		in := read.Get(previewInput)
		if !in.open {
			return nil
		}
		data := []byte(in.source)
		parsed, err := spec.ParseStatic(in.name, data)
		if err != nil || !parsed.HasScripts() {
			return nil
		}
		_, argLine := samplePreviewArgs(parsed)
		builtins := samplePreviewBuiltins(in.projectDir)
		key := dryRunPreviewKey(in.projectDir, data)
		if st := signal.Peek(dryState); st.key != key || st.loading {
			triggerDryRun(in.name, in.projectDir, data, argLine, builtins, false)
		}
		return cancelPending
	})

	toggle := ui.ButtonWith(
		widget.Row(
			icon("flask-conical").Size(14).Color(skin.Muted),
			widget.Expanded(widget.Text(T("Preview")).Size(13).Weight(ggui.WeightMedium)),
			chevron(open, 14, skin.Muted),
		).Gap(8).Align(widget.AlignCenter),
		func(turn ggui.UI) { turn.Set(open, !turn.Peek(open)) },
	).Ghost().Pad(6, 10).Radius(7).Name(T("Toggle meta prompt preview"))

	body := reveal(open, func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			cur := pg.draft(id)
			mp := cur.metaPrompt()
			data := spec.Format(mp)
			parsed, err := spec.ParseStatic(cmp.Or(mp.Name, "preview"), data)
			if err != nil {
				return widget.Box(widget.Text(err.Error()).Size(12).Color(uitheme.Destructive)).
					Pad(10, 12).Radius(7).Fill(skin.Surface0).Border(1, skin.Border)
			}
			vals, argLine := samplePreviewArgs(parsed)
			projDir := cmp.Or(cur.ProjectDir, pg.activeProjectDir())
			builtins := samplePreviewBuiltins(projDir)

			if !parsed.HasScripts() {
				out, ferr := parsed.FillPlain(vals, builtins)
				if ferr != nil {
					return widget.Box(widget.Text(ferr.Error()).Size(12).Color(uitheme.Destructive)).
						Pad(10, 12).Radius(7).Fill(skin.Surface0).Border(1, skin.Border)
				}
				return widget.Box(widget.Text(out).Size(12).Style(mono)).
					Pad(10, 12).Radius(7).Fill(skin.Surface0).Border(1, skin.Border)
			}

			st := signal.Get(dryState)
			header := widget.Row(
				pill(T("Dry run"), skin.DotDone),
				widget.Expanded(muted(widget.Text(T("Read-only calls run live; side effects are stubbed.")).Size(11.5).NoWrap().Ellipsis())),
				ui.Button(T("Re-run"), func(ggui.UI) {
					triggerDryRun(mp.Name, projDir, data, argLine, builtins, true)
				}).Ghost().Pad(3, 8).Radius(6).Name(T("Re-run dry-run preview")),
			).Gap(8).Align(widget.AlignCenter)

			parts := []ggui.Widget{header}
			switch {
			case st.loading:
				parts = append(parts, widget.Row(ui.Spinner().Size(12), muted(widget.Text(T("Running dry-run preview…")).Size(12))).Gap(6).Align(widget.AlignCenter))
			case st.err != "":
				parts = append(parts, widget.Text(st.err).Size(12).Color(uitheme.Destructive))
			default:
				if strings.TrimSpace(st.output) == "" {
					parts = append(parts, muted(widget.Text(T("(empty output)")).Size(12).Style(mono)))
				} else {
					parts = append(parts, widget.Text(st.output).Size(12).Style(mono).Selectable())
				}
				if len(st.trace) > 0 {
					traceRows := make([]ggui.Widget, 0, len(st.trace)+1)
					traceRows = append(traceRows, widget.Text(T("Trace")).Size(11.5).Weight(ggui.WeightMedium).Color(skin.Muted))
					for _, tr := range st.trace {
						traceRows = append(traceRows, dryRunTraceRow(tr, mono))
					}
					parts = append(parts, hline(), widget.Column(traceRows...).Gap(4).Stretch())
				}
			}
			return widget.Box(widget.Column(parts...).Gap(8).Stretch()).
				Pad(10, 12).Radius(7).Fill(skin.Surface0).Border(1, skin.Border)
		})
	})

	return widget.Column(toggle, body).Gap(4).Stretch()
}

func dryRunTraceRow(tr *protocol.MetaPromptTrace, mono ggui.TextStyle) ggui.Widget {
	badge := pill(T("live"), skin.DotDone)
	if tr.GetStubbed() {
		badge = pill(T("stubbed"), skin.DotWaiting)
	}
	label := tr.GetMethod()
	if tr.GetSummary() != "" {
		label += "(" + tr.GetSummary() + ")"
	}
	cells := []ggui.Widget{
		badge,
		widget.Expanded(widget.Text(label).Size(11.5).Style(mono).Color(skin.Fg).NoWrap().Ellipsis()),
	}
	if ms := tr.GetDurationMs(); ms > 0 {
		cells = append(cells, muted(widget.Text(fmt.Sprintf("%dms", ms)).Size(11).Style(mono).NoWrap()))
	}
	return widget.Row(cells...).Gap(6).Align(widget.AlignCenter)
}

func metaPromptAgents(m *model, agents ggui.Binding[string]) ggui.Widget {
	picked := func() []string {
		var out []string
		for _, a := range splitList(signal.Get(agents)) {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
		return out
	}
	set := func(list []string) { signal.Set(agents, strings.Join(list, ", ")) }
	face := widget.Row(
		widget.Expanded(ggui.Reactive(func() ggui.Widget {
			list := picked()
			if len(list) == 0 {
				return muted(widget.Text(T("every agent")).Size(13).NoWrap())
			}
			return widget.Text(strings.Join(list, ", ")).Size(13).NoWrap().Ellipsis()
		})),
		icon("chevron-down").Size(14).Color(skin.Muted),
	).Gap(8).Align(widget.AlignCenter)
	return ggui.View(m.sessions.Agents, func(targets []string) ggui.Widget {
		targets = slices.Clone(targets)
		for _, a := range picked() {
			if !slices.Contains(targets, a) {
				targets = append(targets, a)
			}
		}
		every := ggui.Bind(func(read ggui.Read) bool { return len(picked()) == 0 }, func(ggui.UI, bool) { set(nil) })
		items := []ui.MenuEntry{ui.MenuCheck(T("Every agent"), every), ui.MenuSeparator()}
		for _, target := range targets {
			on := ggui.Bind(func(read ggui.Read) bool { return slices.Contains(picked(), target) }, func(turn ggui.UI, v bool) {
				list := slices.DeleteFunc(picked(), func(a string) bool { return a == target })
				if v {
					list = append(list, target)
				}
				set(list)
			})
			items = append(items, ui.MenuCheck(targetLabel(target), on))
		}
		return ui.MenuWith(face, items...).Name(T("Meta prompt agents"))
	})
}
