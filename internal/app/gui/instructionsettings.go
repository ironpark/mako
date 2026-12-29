package gui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"image/color"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/instructions"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Settings ▸ Agents ▸ Instructions manages built-in and user system prompt
// instructions (~/.mako/instructions/*.md) via the daemon's ListInstructions,
// SaveInstruction, DeleteInstruction, and PreviewInstructions RPCs.

const instructionCheckDebounce = 300 * time.Millisecond

var instructionVarChips = []string{
	"project",
	"agent",
	"profile",
	"mode",
	"os",
	"space",
	"date",
}

// instructionVarHelp documents context variables for chip tooltips, in English for T.
var instructionVarHelp = map[string]string{
	"project": i18n.N("Current project or folder name"),
	"agent":   i18n.N("Agent name (claude, codex, agy, …)"),
	"profile": i18n.N("Profile name, or empty for default"),
	"mode":    i18n.N("Session mode: main or subagent"),
	"os":      i18n.N("Operating system (darwin, linux, windows)"),
	"space":   i18n.N("Current Mako space name"),
	"date":    i18n.N("Session start date (YYYY-MM-DD)"),
}

func equalInstructionInfos(a, b []*protocol.InstructionInfo) bool {
	return slices.EqualFunc(a, b, func(x, y *protocol.InstructionInfo) bool { return proto.Equal(x, y) })
}

func equalInstructionDeliveries(a, b []*protocol.InstructionAgentDelivery) bool {
	return slices.EqualFunc(a, b, func(x, y *protocol.InstructionAgentDelivery) bool { return proto.Equal(x, y) })
}

func defaultInstructionDeliveries() []*protocol.InstructionAgentDelivery {
	return []*protocol.InstructionAgentDelivery{
		{Agent: "claude", Delivery: "system", Detail: "--append-system-prompt-file"},
		{Agent: "codex", Delivery: "system", Detail: "developer_instructions"},
		{Agent: "agy", Delivery: "hook", Detail: "SessionStart hook"},
		{Agent: "pi", Delivery: "system", Detail: "--append-system-prompt"},
		{Agent: "omp", Delivery: "system", Detail: "--append-system-prompt"},
		{Agent: "omo", Delivery: "system", Detail: "--append-system-prompt"},
		{Agent: "opencode", Delivery: "mcp", Detail: "Mako tools (MCP)"},
	}
}

func agentDeliveryInfo(deliveries []*protocol.InstructionAgentDelivery, agentName string) (delivery, detail string) {
	if len(deliveries) == 0 {
		deliveries = defaultInstructionDeliveries()
	}
	for _, d := range deliveries {
		if d.GetAgent() == agentName {
			return d.GetDelivery(), d.GetDetail()
		}
	}
	return "mcp", "Mako tools (MCP)"
}

func formatInstructionDelivery(delivery, detail string) string {
	switch delivery {
	case "system", "hook":
		if detail != "" {
			return Tf("Native (%s)", detail)
		}
		return T("Native")
	default:
		if detail != "" && detail != "Mako tools (MCP)" {
			return Tf("Via %s", detail)
		}
		return T("Via Mako tools (MCP)")
	}
}

func deliveryAgentDisplayName(agentName string) string {
	switch agentName {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	case "agy":
		return "AGY"
	case "pi":
		return "Pi"
	case "omp":
		return "OMP"
	case "omo":
		return "OMO"
	case "opencode":
		return "OpenCode"
	default:
		return agentName
	}
}

func localInstructionsSnapshot() ([]*protocol.InstructionInfo, []*protocol.InstructionAgentDelivery, string) {
	dir, _ := config.InstructionsDir()
	files, broken := instructions.LoadAll(dir)
	items := make([]*protocol.InstructionInfo, 0, len(files)+len(broken))
	for _, inst := range files {
		info := &protocol.InstructionInfo{
			File:            inst.Filename,
			Name:            inst.DisplayName(),
			Description:     inst.Description,
			Enabled:         inst.Enabled,
			Order:           int32(inst.Order),
			Agents:          slices.Clone(inst.Agents),
			ExcludeAgents:   slices.Clone(inst.ExcludeAgents),
			Builtin:         inst.Builtin,
			Overridden:      inst.Overridden,
			Partial:         inst.Partial,
			Path:            inst.Path,
			Content:         slices.Clone(inst.Raw),
			EstimatedTokens: int32(instructions.EstimateTokens(inst.Body)),
		}
		if inst.Builtin {
			info.BuiltinContent = instructions.BuiltinSource(inst.Filename)
		}
		items = append(items, info)
	}
	var readErr string
	for _, b := range broken {
		if b.Filename == "" {
			if readErr == "" && b.Err != nil {
				readErr = b.Err.Error()
			}
			continue
		}
		isBuiltin := instructions.IsBuiltin(b.Filename)
		items = append(items, &protocol.InstructionInfo{
			File:           b.Filename,
			Name:           instructions.Stem(b.Filename),
			Builtin:        isBuiltin,
			Overridden:     isBuiltin,
			Partial:        instructions.IsPartialFilename(b.Filename),
			Path:           b.Path,
			ParseError:     b.Err.Error(),
			BuiltinContent: instructions.BuiltinSource(b.Filename),
		})
	}
	return items, defaultInstructionDeliveries(), readErr
}

// ensureInstructionsLoaded populates the shared instruction snapshot once if
// not yet loaded (or if only an unlinked local snapshot was loaded before the
// daemon link became ready).
func (m *model) ensureInstructionsLoaded() {
	if m == nil || m.settings == nil {
		return
	}
	if signal.Peek(m.settings.InstructionsLoading) {
		return
	}
	linked := m.link != nil && m.link.isLinked()
	if signal.Peek(m.settings.InstructionsLoaded) && (!linked || m.settings.instructionsLoadedLinked) {
		return
	}
	m.loadInstructions(false, nil)
}

// currentInstructionsSnapshot returns the latest cached snapshot on m.settings.
func (m *model) currentInstructionsSnapshot() *protocol.Instructions {
	if m == nil || m.settings == nil {
		return &protocol.Instructions{}
	}
	return &protocol.Instructions{
		Items:      signal.Peek(m.settings.Instructions),
		Deliveries: signal.Peek(m.settings.InstructionDeliveries),
		ReadError:  signal.Peek(m.settings.InstructionsErr),
	}
}

// invalidateInstructions refreshes the shared instruction snapshot when
// daemon config changes or when the daemon link connects/relinks.
func (m *model) invalidateInstructions(resetLoaded bool) {
	if m == nil || m.settings == nil {
		return
	}
	wasLoaded := signal.Peek(m.settings.InstructionsLoaded)
	wasLoading := signal.Peek(m.settings.InstructionsLoading)
	viewing := m.settings.showingSection("agents") || m.settings.showingSection("instructions")
	if resetLoaded {
		m.settings.instructionsLoadedLinked = false
		signal.Set(m.settings.InstructionsLoaded, false)
	}
	if m.link == nil || !m.link.isLinked() {
		if wasLoaded {
			m.settings.instructionsLoadedLinked = false
			signal.Set(m.settings.InstructionsLoaded, false)
		}
		return
	}
	if wasLoaded || wasLoading || viewing {
		m.loadInstructions(true, nil)
	}
}

// unlinkInstructions clears loaded instruction state on daemon disconnect and
// fails any queued callbacks so page loaders are never stranded.
func (m *model) unlinkInstructions() {
	if m == nil || m.settings == nil {
		return
	}
	m.settings.instructionsGen++
	m.settings.instructionsLoadedLinked = false
	signal.Set(m.settings.InstructionsLoaded, false)
	signal.Set(m.settings.InstructionsLoading, false)
	if waiters := m.settings.instructionsWaiters; len(waiters) > 0 {
		m.settings.instructionsWaiters = nil
		err := errors.New(T("Daemon link is unavailable"))
		for _, fn := range waiters {
			fn(nil, err)
		}
	}
}

// loadInstructions refreshes the shared instruction snapshot from the daemon
// (or falls back to local disk off the UI goroutine when not linked).
// Callbacks passed as onDone are coalesced across overlapping refreshes so a
// newer forced refresh never strands earlier callers.
func (m *model) loadInstructions(force bool, onDone func(*protocol.Instructions, error)) {
	if m == nil || m.settings == nil {
		return
	}
	if onDone != nil {
		m.settings.instructionsWaiters = append(m.settings.instructionsWaiters, onDone)
	}
	if !force && signal.Peek(m.settings.InstructionsLoading) {
		return
	}

	m.settings.instructionsGen++
	gen := m.settings.instructionsGen
	linked := m.link != nil && m.link.isLinked()
	signal.Set(m.settings.InstructionsLoading, true)
	signal.Set(m.settings.InstructionsErr, "")

	apply := func(res *protocol.Instructions, err error) {
		if m.settings.instructionsGen != gen {
			return
		}
		waiters := m.settings.instructionsWaiters
		m.settings.instructionsWaiters = nil
		signal.Set(m.settings.InstructionsLoading, false)
		if err != nil {
			signal.Set(m.settings.InstructionsErr, err.Error())
			for _, fn := range waiters {
				fn(nil, err)
			}
			return
		}
		m.settings.instructionsSeqVal++
		seq := m.settings.instructionsSeqVal
		signal.Set(m.settings.Instructions, res.GetItems())
		signal.Set(m.settings.InstructionDeliveries, res.GetDeliveries())
		signal.Set(m.settings.InstructionsLoaded, true)
		m.settings.instructionsLoadedLinked = linked
		signal.Set(m.settings.InstructionsErr, res.GetReadError())
		for _, fn := range waiters {
			fn(res, nil)
		}
		signal.Set(m.settings.InstructionsSeq, seq)
	}

	if !linked {
		if m.post == nil {
			items, deliveries, readErr := localInstructionsSnapshot()
			apply(&protocol.Instructions{
				Items:      items,
				Deliveries: deliveries,
				ReadError:  readErr,
			}, nil)
			return
		}
		post := m.post
		go func() {
			items, deliveries, readErr := localInstructionsSnapshot()
			res := &protocol.Instructions{
				Items:      items,
				Deliveries: deliveries,
				ReadError:  readErr,
			}
			post(func() {
				apply(res, nil)
			})
		}()
		return
	}

	req := &protocol.ListInstructions{IncludeContent: true}
	if m.post == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			apply(nil, err)
			return
		}
		res, err := c.ListInstructions(ctx, req)
		apply(res, err)
		return
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Instructions, error) {
		return c.ListInstructions(ctx, req)
	}, apply)
}

// openInstruction navigates to Settings ▸ Agents ▸ Instructions and focuses file.
func (m *model) openInstruction(file string) {
	if m == nil || m.settings == nil {
		return
	}
	signal.Set(m.settings.InstructionSelect, file)
	m.settings.show("instructions", "")
}

func activeLocalProjectDir(m *model) string {
	if m == nil || m.layout == nil {
		return ""
	}
	if sel := m.layout.peekActiveTab(); sel != "" {
		if s, ok := m.session(sel); ok && s.GetProject() != "" && m.remoteID(s.GetNodeId()) == "" {
			return s.GetProject()
		}
	}
	return ""
}

func instructionInfoByFile(items []*protocol.InstructionInfo, file string) *protocol.InstructionInfo {
	for _, it := range items {
		if it.GetFile() == file {
			return it
		}
	}
	return nil
}

func matchingActiveInstructions(items []*protocol.InstructionInfo, agentName, profile string) []*protocol.InstructionInfo {
	var out []*protocol.InstructionInfo
	for _, it := range items {
		if it.GetPartial() || !it.GetEnabled() || it.GetParseError() != "" {
			continue
		}
		probe := &instructions.Instruction{
			Agents:        it.GetAgents(),
			ExcludeAgents: it.GetExcludeAgents(),
		}
		if probe.Matches(agentName, profile) {
			out = append(out, it)
		}
	}
	return out
}

func activeUserInstructionCount(items []*protocol.InstructionInfo) int {
	n := 0
	for _, it := range items {
		if !it.GetBuiltin() && !it.GetPartial() && it.GetEnabled() && it.GetParseError() == "" {
			n++
		}
	}
	return n
}

func chatTexBroken(items []*protocol.InstructionInfo) bool {
	if it := instructionInfoByFile(items, instructions.BuiltinChatTex); it != nil {
		return it.GetParseError() != ""
	}
	return false
}

func chatTexEnabled(items []*protocol.InstructionInfo) bool {
	if it := instructionInfoByFile(items, instructions.BuiltinChatTex); it != nil {
		if it.GetParseError() != "" {
			return false
		}
		return it.GetEnabled()
	}
	return true
}

func normalizeInstructionBody(s string) string {
	return strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
}

// builtinFieldsMatchDefault reports whether fields (ignoring Enabled) are
// identical to the embedded built-in instruction for file.
func builtinFieldsMatchDefault(file string, f instructionFields) bool {
	b := instructions.Builtin(file)
	if b == nil {
		return false
	}
	wantName := strings.TrimSpace(b.Name)
	gotName := strings.TrimSpace(f.Name)
	if gotName != "" && gotName != wantName && gotName != b.DisplayName() {
		return false
	}
	if strings.TrimSpace(f.Description) != strings.TrimSpace(b.Description) {
		return false
	}
	if f.Order != b.Order {
		return false
	}
	if !slices.Equal(splitList(f.Agents), b.Agents) {
		return false
	}
	if !slices.Equal(splitList(f.ExcludeAgents), b.ExcludeAgents) {
		return false
	}
	return normalizeInstructionBody(f.Body) == normalizeInstructionBody(b.Body)
}

// setBuiltinInstructionEnabled toggles a built-in instruction ON or OFF via the
// daemon's atomic SaveInstruction(SetEnabled) RPC.
func (m *model) setBuiltinInstructionEnabled(file string, enabled bool, onDone func(error)) {
	if m == nil || m.link == nil || !m.link.isLinked() {
		err := errors.New(T("Daemon link is unavailable"))
		if onDone != nil {
			onDone(err)
		}
		return
	}
	if !instructions.IsBuiltin(file) {
		err := fmt.Errorf("unknown built-in instruction %q", file)
		if onDone != nil {
			onDone(err)
		}
		return
	}

	req := &protocol.SaveInstruction{
		File:       file,
		SetEnabled: proto.Bool(enabled),
	}

	work := func(ctx context.Context, c *client.Client) error {
		_, err := c.SaveInstruction(ctx, req)
		return err
	}

	finish := func(err error) {
		if err != nil {
			if m.toaster != nil {
				m.toaster.Push(ui.Toast(T("Could not update instruction"), err.Error()).Destructive())
			}
			if onDone != nil {
				onDone(err)
			}
			return
		}
		m.loadInstructions(true, func(_ *protocol.Instructions, loadErr error) {
			if onDone != nil {
				onDone(loadErr)
			}
		})
	}

	if m.post == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			finish(err)
			return
		}
		finish(work(ctx, c))
		return
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (struct{}, error) {
		return struct{}{}, work(ctx, c)
	}, func(_ struct{}, err error) {
		finish(err)
	})
}

// Every agent quick card ------------------------------------------------------

// instructionsSummaryCard is the compact instructions card on Settings ▸ Agents ▸ Every agent.
func instructionsSummaryCard(m *model) ggui.Widget {
	m.ensureInstructionsLoaded()
	texDisabled := ggui.Derived(func(read ggui.Read) bool {
		if !read.Get(m.settings.InstructionsLoaded) {
			return true
		}
		return chatTexBroken(read.Get(m.settings.Instructions))
	})
	texOn := ggui.Bind(
		func(read ggui.Read) bool {
			return chatTexEnabled(read.Get(m.settings.Instructions))
		},
		func(_ ggui.UI, v bool) {
			if !signal.Peek(m.settings.InstructionsLoaded) || chatTexBroken(signal.Peek(m.settings.Instructions)) {
				return
			}
			m.setBuiltinInstructionEnabled(instructions.BuiltinChatTex, v, nil)
		},
	)
	summary := ggui.Reactive(func() ggui.Widget {
		n := activeUserInstructionCount(signal.Get(m.settings.Instructions))
		label := T("No custom templates")
		if n > 0 {
			label = Tf("%d active", n)
		}
		return muted(widget.Text(label).Size(12.5).NoWrap())
	})
	return card(
		row(
			T("TeX math in Chat"),
			T("Tell agents Mako's Chat view typesets TeX math instead of Unicode."),
			ui.Switch(texOn, "").BindDisabled(texDisabled).Name(T("TeX math in Chat")),
		),
		row(
			T("Agent instructions"),
			T("System prompt templates automatically applied to new sessions."),
			widget.Row(
				summary,
				ui.Button(T("Manage instructions"), func(ggui.UI) {
					m.settings.show("instructions", "")
				}).Outline().Name(T("Manage instructions")),
			).Gap(10).Align(widget.AlignCenter),
		),
	)
}

// Per-agent / profile Instructions fold ---------------------------------------

// agentInstructionsSection renders the expanded Instructions fold inside an
// individual agent or profile card on Settings ▸ Agents ▸ Agents & profiles.
func agentInstructionsSection(m *model, agentName, profile, target string) ggui.Widget {
	m.ensureInstructionsLoaded()
	preview := newInstructionPreviewState(target)
	body := ggui.Reactive(func() ggui.Widget {
		items := signal.Get(m.settings.Instructions)
		deliveries := signal.Get(m.settings.InstructionDeliveries)
		deliv, detail := agentDeliveryInfo(deliveries, agentName)
		delivLabel := formatInstructionDelivery(deliv, detail)
		delivTone := color.Color(skin.DotDone)
		if deliv == "mcp" || deliv == "" {
			delivTone = skin.Muted
		}

		matched := matchingActiveInstructions(items, agentName, profile)
		var chipsWidget ggui.Widget
		if len(matched) == 0 {
			chipsWidget = muted(widget.Text(T("No active instructions match this agent.")).Size(12))
		} else {
			chips := make([]ggui.Widget, 0, len(matched))
			for _, it := range matched {
				file := it.GetFile()
				label := cmp.Or(it.GetName(), instructions.Stem(file))
				glyph := "file-text"
				if it.GetBuiltin() {
					glyph = "sparkles"
				}
				btn := ui.ButtonWith(
					widget.Row(
						icon(glyph).Size(12).Color(skin.Muted),
						widget.Text(label).Size(12).NoWrap(),
					).Gap(5).Align(widget.AlignCenter),
					func(ggui.UI) { m.openInstruction(file) },
				).Ghost().Pad(4, 8).Radius(6).Name(Tf("Open %s instruction", label))
				chips = append(chips, widget.Box(btn).Border(1, skin.Border).Radius(6).Fill(skin.Surface0))
			}
			chipsWidget = widget.Wrap(chips...).Gap(6).RunGap(6)
		}

		return widget.Box(widget.Column(
			widget.Row(
				muted(widget.Text(T("Delivery")).Size(12).NoWrap()),
				badge(delivLabel, delivTone),
				widget.Spacer(),
				ui.Button(T("Preview assembled"), func(ggui.UI) {
					preview.openFor(m, target, "", "")
				}).Outline().Name(Tf("Preview assembled for %s", target)),
			).Gap(8).Align(widget.AlignCenter),
			widget.Column(
				muted(widget.Text(T("Active instructions")).Size(12)),
				chipsWidget,
			).Gap(6).Stretch(),
		).Gap(10).Stretch()).Pad(12, 16)
	})
	return widget.Stack(body, instructionPreviewDialog(m, preview))
}

// Preview Modal ---------------------------------------------------------------

type instructionPreviewState struct {
	open        *ggui.StateValue[bool]
	target      *ggui.StateValue[string]
	draftFile   *ggui.StateValue[string]
	draftBody   *ggui.StateValue[string]
	replaceFile *ggui.StateValue[string]
	loading     *ggui.StateValue[bool]
	result      *ggui.StateValue[*protocol.InstructionPreview]
	err         *ggui.StateValue[string]
	seq         uint64
}

func newInstructionPreviewState(initialTarget string) *instructionPreviewState {
	return &instructionPreviewState{
		open:        ggui.State(false),
		target:      ggui.State(initialTarget),
		draftFile:   ggui.State(""),
		draftBody:   ggui.State(""),
		replaceFile: ggui.State(""),
		loading:     ggui.State(false),
		result:      ggui.State((*protocol.InstructionPreview)(nil)).WithEqual(func(a, b *protocol.InstructionPreview) bool { return proto.Equal(a, b) }),
		err:         ggui.State(""),
	}
}

func defaultPreviewTarget(m *model) string {
	if m != nil && m.sessions != nil {
		if agents := signal.Peek(m.sessions.Agents); len(agents) > 0 {
			return agents[0]
		}
	}
	return "claude"
}

func (ps *instructionPreviewState) openFor(m *model, target, draftFile, draftBody string) {
	ps.openForDraft(m, target, draftFile, draftBody, "")
}

func (ps *instructionPreviewState) openForDraft(m *model, target, draftFile, draftBody, replaceFile string) {
	if strings.TrimSpace(target) == "" {
		target = defaultPreviewTarget(m)
	}
	signal.Set(ps.target, target)
	signal.Set(ps.draftFile, draftFile)
	signal.Set(ps.draftBody, draftBody)
	signal.Set(ps.replaceFile, replaceFile)
	signal.Set(ps.open, true)
	ps.run(m)
}

func (ps *instructionPreviewState) run(m *model) {
	target := strings.TrimSpace(signal.Peek(ps.target))
	if target == "" {
		target = defaultPreviewTarget(m)
		signal.Set(ps.target, target)
	}
	if m == nil || m.link == nil || !m.link.isLinked() {
		signal.Set(ps.loading, false)
		signal.Set(ps.result, nil)
		signal.Set(ps.err, T("Connect to a daemon to preview assembled instructions."))
		return
	}
	agentName, profile := agentspec.SplitTarget(target)
	req := &protocol.PreviewInstructions{
		Agent:       agentName,
		Profile:     profile,
		Project:     activeLocalProjectDir(m),
		Mode:        "main",
		DraftFile:   strings.TrimSpace(signal.Peek(ps.draftFile)),
		DraftBody:   []byte(signal.Peek(ps.draftBody)),
		ReplaceFile: strings.TrimSpace(signal.Peek(ps.replaceFile)),
	}
	ps.seq++
	seq := ps.seq
	signal.Set(ps.loading, true)
	signal.Set(ps.err, "")

	apply := func(res *protocol.InstructionPreview, err error) {
		if ps.seq != seq {
			return
		}
		signal.Set(ps.loading, false)
		if err != nil {
			signal.Set(ps.result, nil)
			signal.Set(ps.err, err.Error())
			return
		}
		signal.Set(ps.result, res)
		signal.Set(ps.err, "")
	}

	if m.post == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			apply(nil, err)
			return
		}
		res, err := c.PreviewInstructions(ctx, req)
		apply(res, err)
		return
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.InstructionPreview, error) {
		return c.PreviewInstructions(ctx, req)
	}, apply)
}

func instructionPreviewLayerLabel(layer string) string {
	switch layer {
	case "core":
		return T("Layer 1 · Mako Core")
	case "builtin":
		return T("Layer 2 · Built-in")
	default:
		return T("Layer 3 · User")
	}
}

func instructionPreviewLayerColor(layer string) color.Color {
	switch layer {
	case "core":
		return skin.AccentBright
	case "builtin":
		return skin.DotDone
	default:
		return skin.Muted
	}
}

func instructionTargetOptions(m *model, current string) []string {
	var opts []string
	if m != nil && m.sessions != nil {
		opts = slices.Clone(signal.Get(m.sessions.Agents))
	}
	if len(opts) == 0 {
		opts = []string{"claude", "codex", "agy", "pi"}
	}
	if current != "" && !slices.Contains(opts, current) {
		opts = append([]string{current}, opts...)
	}
	return opts
}

func instructionPreviewDialog(m *model, ps *instructionPreviewState) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	content := ggui.If(ps.open, func() ggui.Widget {
		targetBind := ggui.Bind(
			func(read ggui.Read) string { return read.Get(ps.target) },
			func(_ ggui.UI, v string) {
				signal.Set(ps.target, v)
				ps.run(m)
			},
		)
		toolbar := ggui.Reactive(func() ggui.Widget {
			opts := instructionTargetOptions(m, signal.Get(ps.target))
			sel := widget.Box(ui.Select(targetBind).Options(opts).Format(targetLabel).Name(T("Preview target"))).Width(200)
			return widget.Row(
				muted(widget.Text(T("Preview for")).Size(12.5).NoWrap()),
				sel,
				widget.Spacer(),
				ui.Button(T("Refresh"), func(ggui.UI) { ps.run(m) }).Ghost().Name(T("Refresh preview")),
			).Gap(8).Align(widget.AlignCenter)
		})

		body := ggui.Reactive(func() ggui.Widget {
			if signal.Get(ps.loading) {
				return widget.Box(widget.Row(
					ui.Spinner().Size(14),
					muted(widget.Text(T("Rendering assembled instructions…")).Size(13)),
				).Gap(8).Align(widget.AlignCenter)).Pad(20, 0)
			}
			if errMsg := signal.Get(ps.err); errMsg != "" {
				return widget.Box(warnLine("triangle-alert", uitheme.Destructive, errMsg)).Pad(12).Radius(8).Fill(skin.Surface1).Border(1, skin.Border)
			}
			res := signal.Get(ps.result)
			if res == nil {
				return widget.EmptyBox()
			}

			delivText := formatInstructionDelivery(res.GetDelivery(), res.GetDeliveryDetail())
			delivColor := color.Color(skin.DotDone)
			if res.GetDelivery() == "mcp" || res.GetDelivery() == "" {
				delivColor = skin.Muted
			}
			metaBadges := []ggui.Widget{
				badge(delivText, delivColor),
				badge(Tf("~%d tokens", res.GetEstimatedTokens()), skin.Muted),
			}
			if int(res.GetEstimatedTokens()) > instructions.TokenWarningThreshold {
				metaBadges = append(metaBadges, badge(T("Large context (>2,000 tokens)"), skin.DotWaiting))
			}
			if res.GetTruncated() {
				metaBadges = append(metaBadges, badge(T("Truncated (64 KiB limit)"), uitheme.Destructive))
			}

			parts := []ggui.Widget{
				widget.Wrap(metaBadges...).Gap(6).RunGap(6),
			}
			if errs := res.GetErrors(); len(errs) > 0 {
				errRows := make([]ggui.Widget, 0, len(errs))
				for _, fe := range errs {
					errRows = append(errRows, warnLine("triangle-alert", uitheme.Destructive, fmt.Sprintf("%s: %s", fe.GetFile(), fe.GetMessage())))
				}
				parts = append(parts, widget.Box(widget.Column(errRows...).Gap(4).Stretch()).Pad(10, 12).Radius(8).Fill(skin.Surface1).Border(1, uitheme.Destructive))
			}

			sections := res.GetSections()
			if len(sections) == 0 {
				parts = append(parts, widget.Box(muted(widget.Text(T("No instructions are active for this agent.")).Size(12.5))).Pad(16, 12).Radius(8).Fill(skin.Surface1).Border(1, skin.Border))
			} else {
				for _, sec := range sections {
					title := cmp.Or(sec.GetName(), sec.GetId())
					head := widget.Row(
						badge(instructionPreviewLayerLabel(sec.GetLayer()), instructionPreviewLayerColor(sec.GetLayer())),
						widget.Expanded(widget.Text(title).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
						muted(widget.Text(Tf("~%d tokens", sec.GetEstimatedTokens())).Size(11.5).NoWrap()),
					).Gap(8).Align(widget.AlignCenter)
					secText := strings.TrimSpace(sec.GetText())
					if secText == "" {
						secText = T("(empty)")
					}
					parts = append(parts, widget.Box(widget.Column(
						head,
						hline(),
						widget.Text(secText).Size(12).Style(mono).Selectable(),
					).Gap(8).Stretch()).Pad(10, 12).Radius(8).Fill(skin.Surface1).Border(1, skin.Border))
				}
			}
			return widget.Column(parts...).Gap(10).Stretch()
		})

		scroll := skin.Scroll(body).Gutter()
		return widget.Column(
			toolbar,
			widget.Box(widget.SelectionArea(scroll)).Height(520),
		).Gap(10).Stretch()
	})

	return surface.Present(ps.open, ui.Dialog(T("Assembled instructions preview"), skin.ScrollControls(content)).
		Description(T("Final Layer 1 (Mako Core), Layer 2 (Built-in), and Layer 3 (User) instructions delivered to the selected agent.")).
		Width(820))
}

// Instructions Settings Page --------------------------------------------------

type instructionFields struct {
	Stem          string
	Name          string
	Description   string
	Enabled       bool
	Order         int
	Agents        string
	ExcludeAgents string
	Body          string
}

type instructionDraft struct {
	ID             int
	File           string // saved filename on daemon (e.g. "korean.md"), "" until saved
	Builtin        bool
	Overridden     bool
	Customizing    bool // true while editing a built-in (either customized or clicked "Customize copy")
	BuiltinContent string
	Path           string
	AutoStem       bool // true for brand-new unsaved drafts until the user edits File directly
	instructionFields
	Saved  instructionFields
	Err    string
	Saving bool
}

type brokenInstruction struct {
	File    string
	Path    string
	Builtin bool
	Err     string
}

func instructionFieldsFromInst(inst *instructions.Instruction) instructionFields {
	return instructionFields{
		Stem:          instructions.Stem(inst.Filename),
		Name:          inst.Name,
		Description:   inst.Description,
		Enabled:       inst.Enabled,
		Order:         inst.Order,
		Agents:        strings.Join(inst.Agents, ", "),
		ExcludeAgents: strings.Join(inst.ExcludeAgents, ", "),
		Body:          inst.Body,
	}
}

func (f instructionFields) filename() string {
	stem := strings.TrimSpace(f.Stem)
	stem = strings.TrimSuffix(stem, ".md")
	if stem == "" {
		return ""
	}
	return stem + ".md"
}

func (f instructionFields) isPartial() bool {
	return strings.HasPrefix(strings.TrimSpace(f.Stem), "_")
}

func (f instructionFields) displayName() string {
	if s := strings.TrimSpace(f.Name); s != "" {
		return s
	}
	return cmp.Or(strings.TrimSpace(f.Stem), T("Untitled instruction"))
}

func (f instructionFields) toInstruction() *instructions.Instruction {
	file := f.filename()
	return &instructions.Instruction{
		Filename:      file,
		Partial:       strings.HasPrefix(file, "_"),
		Name:          strings.TrimSpace(f.Name),
		Description:   strings.TrimSpace(f.Description),
		Enabled:       f.Enabled,
		Order:         f.Order,
		Agents:        splitList(f.Agents),
		ExcludeAgents: splitList(f.ExcludeAgents),
		Body:          f.Body,
	}
}

func (d instructionDraft) edited() bool {
	if d.File == "" {
		return true
	}
	return d.instructionFields != d.Saved
}

func (d instructionDraft) isPartial() bool {
	return d.instructionFields.isPartial()
}

func (d instructionDraft) showReadOnlyBuiltin() bool {
	return d.Builtin && !d.Customizing
}

type instructionPage struct {
	m             *model
	drafts        *ggui.StateValue[[]instructionDraft]
	broken        *ggui.StateValue[[]brokenInstruction]
	deliveries    *ggui.StateValue[[]*protocol.InstructionAgentDelivery]
	loading       *ggui.StateValue[bool]
	loadErr       *ggui.StateValue[string]
	open          *ggui.StateValue[int]
	help          *ggui.StateValue[bool]
	previewTarget *ggui.StateValue[string]
	preview       *instructionPreviewState
	nextID        int
	appliedSeq    uint64
}

func newInstructionPage(m *model) *instructionPage {
	defTarget := defaultPreviewTarget(m)
	pg := &instructionPage{
		m:             m,
		drafts:        ggui.State[[]instructionDraft](nil),
		broken:        ggui.State[[]brokenInstruction](nil).WithEqual(deepEqual),
		deliveries:    ggui.State([]*protocol.InstructionAgentDelivery(nil)).WithEqual(equalInstructionDeliveries),
		loading:       ggui.State(false),
		loadErr:       ggui.State(""),
		open:          ggui.State(0),
		help:          ggui.State(false),
		previewTarget: ggui.State(defTarget),
		preview:       newInstructionPreviewState(defTarget),
	}
	pg.load(false)
	return pg
}

func (pg *instructionPage) id() int { pg.nextID++; return pg.nextID }

func (pg *instructionPage) draft(id int) instructionDraft {
	for _, d := range signal.Get(pg.drafts) {
		if d.ID == id {
			return d
		}
	}
	return instructionDraft{}
}

func (pg *instructionPage) peekDraft(id int) instructionDraft {
	for _, d := range signal.Peek(pg.drafts) {
		if d.ID == id {
			return d
		}
	}
	return instructionDraft{}
}

func (pg *instructionPage) update(id int, fn func(*instructionDraft)) {
	list := slices.Clone(signal.Peek(pg.drafts))
	for i := range list {
		if list[i].ID == id {
			fn(&list[i])
			signal.Set(pg.drafts, list)
			return
		}
	}
}

func (pg *instructionPage) field(id int, f func(*instructionDraft) *string) ggui.Binding[string] {
	return ggui.Bind(
		func(ggui.Read) string { d := pg.draft(id); return *f(&d) },
		func(_ ggui.UI, v string) { pg.update(id, func(d *instructionDraft) { *f(d) = v; d.Err = "" }) },
	)
}

func (pg *instructionPage) selectByFile(file string) bool {
	if file == "" {
		return false
	}
	for _, d := range signal.Peek(pg.drafts) {
		if d.File == file || d.filename() == file {
			signal.Set(pg.open, d.ID)
			return true
		}
	}
	return false
}

func (pg *instructionPage) load(dropUnsaved bool) {
	if pg.m == nil {
		return
	}
	signal.Set(pg.loading, true)
	signal.Set(pg.loadErr, "")

	pg.m.loadInstructions(true, func(res *protocol.Instructions, err error) {
		signal.Set(pg.loading, false)
		if err != nil {
			signal.Set(pg.loadErr, err.Error())
			return
		}
		if pg.m != nil && pg.m.settings != nil {
			pg.appliedSeq = pg.m.settings.instructionsSeqVal
		}
		pg.applySnapshot(res, dropUnsaved)
	})
}

func (pg *instructionPage) applySnapshot(res *protocol.Instructions, dropUnsaved bool) {
	signal.Set(pg.loadErr, res.GetReadError())
	signal.Set(pg.deliveries, res.GetDeliveries())

	prevDrafts := signal.Peek(pg.drafts)
	prevByFile := map[string]instructionDraft{}
	prevOpenID := signal.Peek(pg.open)
	prevOpenFile := ""
	for _, old := range prevDrafts {
		if old.File != "" {
			prevByFile[old.File] = old
		}
		if old.ID == prevOpenID {
			prevOpenFile = cmp.Or(old.File, old.filename())
		}
	}

	var drafts []instructionDraft
	var broken []brokenInstruction
	seenFiles := map[string]bool{}
	brokenFiles := map[string]bool{}
	for _, info := range res.GetItems() {
		if info.GetParseError() != "" {
			broken = append(broken, brokenInstruction{
				File:    info.GetFile(),
				Path:    info.GetPath(),
				Builtin: info.GetBuiltin(),
				Err:     info.GetParseError(),
			})
			brokenFiles[info.GetFile()] = true
			continue
		}
		var fields instructionFields
		if len(info.GetContent()) > 0 {
			if parsed, perr := instructions.ParseStatic(info.GetFile(), info.GetContent()); perr == nil {
				fields = instructionFieldsFromInst(parsed)
			} else {
				broken = append(broken, brokenInstruction{
					File:    info.GetFile(),
					Path:    info.GetPath(),
					Builtin: info.GetBuiltin(),
					Err:     perr.Error(),
				})
				brokenFiles[info.GetFile()] = true
				continue
			}
		} else {
			fields = instructionFields{
				Stem:          instructions.Stem(info.GetFile()),
				Name:          info.GetName(),
				Description:   info.GetDescription(),
				Enabled:       info.GetEnabled(),
				Order:         int(info.GetOrder()),
				Agents:        strings.Join(info.GetAgents(), ", "),
				ExcludeAgents: strings.Join(info.GetExcludeAgents(), ", "),
			}
		}

		d := instructionDraft{
			ID:                pg.id(),
			File:              info.GetFile(),
			Builtin:           info.GetBuiltin(),
			Overridden:        info.GetOverridden(),
			BuiltinContent:    string(info.GetBuiltinContent()),
			Path:              info.GetPath(),
			instructionFields: fields,
			Saved:             fields,
		}
		if prev, ok := prevByFile[d.File]; ok {
			d.ID = prev.ID
			if !dropUnsaved && (prev.edited() || prev.Saving) {
				d.Customizing = prev.Customizing
				d.instructionFields = prev.instructionFields
				d.Err = prev.Err
				d.Saving = prev.Saving
				d.AutoStem = prev.AutoStem
				if prev.Saving {
					d.Saved = prev.Saved
				}
			} else if d.Builtin && prev.Overridden && !d.Overridden {
				d.Customizing = false
			} else {
				d.Customizing = prev.Customizing
			}
		}
		if d.Builtin && d.Overridden && !builtinFieldsMatchDefault(d.File, d.Saved) {
			d.Customizing = true
		}
		seenFiles[d.File] = true
		drafts = append(drafts, d)
	}

	if !dropUnsaved {
		for _, old := range prevDrafts {
			if old.File == "" {
				drafts = append(drafts, old)
				continue
			}
			if !seenFiles[old.File] && (old.Saving || (old.edited() && !brokenFiles[old.File])) {
				if !old.Saving {
					old.File = ""
				}
				drafts = append(drafts, old)
			}
		}
	}
	sortInstructionDrafts(drafts)
	signal.Set(pg.drafts, drafts)
	signal.Set(pg.broken, broken)

	// Honor pending navigation jump from an agent/profile chip once drafts are loaded.
	if pg.m != nil && pg.m.settings != nil {
		if want := signal.Peek(pg.m.settings.InstructionSelect); want != "" {
			if pg.selectByFile(want) || !signal.Peek(pg.loading) {
				signal.Set(pg.m.settings.InstructionSelect, "")
			}
			return
		}
	}
	if !slices.ContainsFunc(drafts, func(d instructionDraft) bool { return d.ID == prevOpenID }) && prevOpenFile != "" {
		pg.selectByFile(prevOpenFile)
	}
}

func sortInstructionDrafts(drafts []instructionDraft) {
	tier := func(d instructionDraft) int {
		if d.Builtin {
			return 0
		}
		if d.isPartial() {
			return 2
		}
		return 1
	}
	slices.SortStableFunc(drafts, func(a, b instructionDraft) int {
		return cmp.Or(
			cmp.Compare(tier(a), tier(b)),
			cmp.Compare(a.Order, b.Order),
			strings.Compare(cmp.Or(a.File, a.filename()), cmp.Or(b.File, b.filename())),
		)
	})
}

func (pg *instructionPage) nextUniqueStem(base string) string {
	taken := map[string]bool{}
	for _, d := range signal.Peek(pg.drafts) {
		taken[strings.TrimSuffix(d.File, ".md")] = true
		taken[strings.TrimSpace(d.Stem)] = true
	}
	for _, b := range signal.Peek(pg.broken) {
		taken[strings.TrimSuffix(b.File, ".md")] = true
	}
	if !taken[base] {
		return base
	}
	for n := 2; ; n++ {
		cand := base + "-" + strconv.Itoa(n)
		if !taken[cand] {
			return cand
		}
	}
}

func slugifyInstructionName(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case r == '_' && b.Len() == 0:
			b.WriteRune('_')
			lastDash = true
		case r == '-' || r == '.' || r == ' ' || r == '_' || r == '/' || r == '&':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	s := strings.TrimRight(b.String(), "-")
	if len(s) > 64 {
		s = strings.TrimRight(s[:64], "-")
	}
	if !instructions.ValidName(s) {
		return ""
	}
	return s
}

func (pg *instructionPage) addNew() int {
	stem := pg.nextUniqueStem("new-instruction")
	nextOrder := 10
	for _, d := range signal.Peek(pg.drafts) {
		if !d.Builtin && !d.isPartial() && d.Order >= nextOrder {
			nextOrder = d.Order + 10
		}
	}
	fields := instructionFields{
		Stem:    stem,
		Name:    "",
		Enabled: true,
		Order:   nextOrder,
	}
	d := instructionDraft{
		ID:                pg.id(),
		AutoStem:          true,
		instructionFields: fields,
		Saved:             fields,
	}
	list := append(slices.Clone(signal.Peek(pg.drafts)), d)
	sortInstructionDrafts(list)
	signal.Set(pg.drafts, list)
	signal.Set(pg.open, d.ID)
	return d.ID
}

func (pg *instructionPage) customizeBuiltin(id int) {
	pg.update(id, func(d *instructionDraft) {
		d.Customizing = true
		d.Err = ""
	})
}

func (pg *instructionPage) isBrokenFile(file string) bool {
	if file == "" {
		return false
	}
	for _, b := range signal.Peek(pg.broken) {
		if strings.EqualFold(b.File, file) {
			return true
		}
	}
	if pg.m != nil && pg.m.settings != nil {
		if info := instructionInfoByFile(signal.Peek(pg.m.settings.Instructions), file); info != nil && info.GetParseError() != "" {
			return true
		}
	}
	return false
}

func (pg *instructionPage) toggleBuiltin(id int, enabled bool) {
	d := pg.peekDraft(id)
	if !d.Builtin || d.File == "" || d.Saving {
		return
	}
	if pg.m == nil || pg.m.settings == nil || !signal.Peek(pg.m.settings.InstructionsLoaded) || pg.isBrokenFile(d.File) {
		return
	}
	pg.update(id, func(cur *instructionDraft) {
		cur.Saving = true
		cur.Err = ""
	})
	pg.m.setBuiltinInstructionEnabled(d.File, enabled, func(err error) {
		if err != nil {
			pg.update(id, func(cur *instructionDraft) {
				cur.Saving = false
				cur.Err = err.Error()
			})
			return
		}
		pg.update(id, func(cur *instructionDraft) {
			cur.Saving = false
			cur.Err = ""
		})
		if pg.m != nil && pg.m.settings != nil {
			pg.appliedSeq = pg.m.settings.instructionsSeqVal
			pg.applySnapshot(pg.m.currentInstructionsSnapshot(), false)
		}
	})
}

func (pg *instructionPage) checkFilename(id int, stem string, isBuiltin bool) (string, error) {
	stem = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(stem), ".md"))
	if !instructions.ValidName(stem) {
		return "", errors.New(T("Filename must use lowercase letters, digits, dots, dashes, or underscores (optional leading _ for partials)."))
	}
	file := stem + ".md"
	if !isBuiltin && instructions.IsBuiltin(file) {
		return "", fmt.Errorf(T("%s is a built-in instruction; customize it instead."), file)
	}
	for _, other := range signal.Peek(pg.drafts) {
		if other.ID != id && (other.File == file || other.filename() == file) {
			return "", fmt.Errorf(T("There is already an instruction file named %s."), file)
		}
	}
	for _, b := range signal.Peek(pg.broken) {
		if strings.EqualFold(b.File, file) {
			return "", fmt.Errorf(T("There is already an instruction file named %s."), file)
		}
	}
	return file, nil
}

func (pg *instructionPage) save(id int) {
	d := pg.peekDraft(id)
	if d.Saving {
		return
	}
	fail := func(err error) {
		pg.update(id, func(cur *instructionDraft) {
			cur.Saving = false
			cur.Err = err.Error()
		})
	}
	file, err := pg.checkFilename(id, d.Stem, d.Builtin)
	if err != nil {
		fail(err)
		return
	}
	d.Stem = instructions.Stem(file)
	submitted := d.instructionFields
	inst := submitted.toInstruction()
	data := instructions.Format(inst)
	if len(data) > instructions.MaxFileBytes {
		fail(fmt.Errorf(T("Instruction is %d bytes; maximum allowed is %d bytes."), len(data), instructions.MaxFileBytes))
		return
	}
	if _, err := instructions.ParseStatic(file, data); err != nil {
		fail(err)
		return
	}
	if pg.m == nil || pg.m.link == nil || !pg.m.link.isLinked() {
		fail(errors.New(T("Daemon link is unavailable")))
		return
	}

	oldFile := d.File
	renameFrom := ""
	if oldFile != "" && oldFile != file && !d.Builtin {
		renameFrom = oldFile
	}
	createOnly := oldFile == "" || oldFile != file

	pg.update(id, func(cur *instructionDraft) {
		cur.Saving = true
		cur.Err = ""
		cur.Stem = submitted.Stem
		cur.AutoStem = false
	})

	work := func(ctx context.Context, c *client.Client) (*protocol.InstructionSaved, error) {
		return c.SaveInstruction(ctx, &protocol.SaveInstruction{
			File:        file,
			Content:     data,
			CreateOnly:  createOnly,
			ReplaceFile: renameFrom,
		})
	}

	finish := func(saved *protocol.InstructionSaved, err error) {
		if err != nil {
			fail(err)
			return
		}
		pg.update(id, func(cur *instructionDraft) {
			cur.Saving = false
			cur.File = file
			cur.AutoStem = false
			cur.Err = ""
			cur.Saved = submitted
			if cur.Builtin {
				if item := saved.GetItem(); item != nil {
					cur.Overridden = item.GetOverridden()
				} else {
					cur.Overridden = true
				}
				if !cur.edited() && builtinFieldsMatchDefault(cur.File, submitted) && submitted.Enabled {
					cur.Customizing = false
				}
			}
			if item := saved.GetItem(); item != nil && item.GetPath() != "" {
				cur.Path = item.GetPath()
			}
		})
		list := slices.Clone(signal.Peek(pg.drafts))
		sortInstructionDrafts(list)
		signal.Set(pg.drafts, list)
		pg.m.loadInstructions(true, nil)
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

func (pg *instructionPage) revert(id int) {
	pg.update(id, func(d *instructionDraft) {
		d.instructionFields = d.Saved
		d.Err = ""
	})
}

func (pg *instructionPage) resetBuiltin(id int) {
	d := pg.peekDraft(id)
	if !d.Builtin {
		return
	}
	if !d.Overridden {
		b := instructions.Builtin(d.File)
		pg.update(id, func(cur *instructionDraft) {
			if b != nil {
				fields := instructionFieldsFromInst(b)
				cur.instructionFields = fields
				cur.Saved = fields
			}
			cur.Customizing = false
			cur.Err = ""
		})
		return
	}
	pg.deleteFile(d.File, func(err error) {
		if err != nil {
			pg.update(id, func(cur *instructionDraft) { cur.Err = err.Error() })
			return
		}
		b := instructions.Builtin(d.File)
		pg.update(id, func(cur *instructionDraft) {
			if b != nil {
				fields := instructionFieldsFromInst(b)
				cur.instructionFields = fields
				cur.Saved = fields
			} else {
				cur.instructionFields = cur.Saved
			}
			cur.Customizing = false
			cur.Overridden = false
			cur.Saving = false
			cur.Err = ""
		})
		pg.load(false)
	})
}

func (pg *instructionPage) remove(id int) {
	d := pg.peekDraft(id)
	if d.File == "" {
		signal.Set(pg.drafts, slices.DeleteFunc(slices.Clone(signal.Peek(pg.drafts)), func(x instructionDraft) bool { return x.ID == id }))
		return
	}
	pg.deleteFile(d.File, func(err error) {
		if err != nil {
			if pg.m != nil && pg.m.toaster != nil {
				pg.m.toaster.Push(ui.Toast(T("Could not delete instruction"), err.Error()).Destructive())
			}
			pg.update(id, func(cur *instructionDraft) { cur.Err = err.Error() })
			return
		}
		signal.Set(pg.drafts, slices.DeleteFunc(slices.Clone(signal.Peek(pg.drafts)), func(x instructionDraft) bool { return x.ID == id }))
		pg.m.loadInstructions(true, nil)
	})
}

func (pg *instructionPage) deleteFile(file string, done func(error)) {
	if pg.m == nil || pg.m.link == nil || !pg.m.link.isLinked() {
		done(errors.New(T("Daemon link is unavailable")))
		return
	}
	req := &protocol.DeleteInstruction{File: file}
	if pg.m.post == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := pg.m.link.client(ctx)
		if err != nil {
			done(err)
			return
		}
		_, err = c.DeleteInstruction(ctx, req)
		done(err)
		return
	}
	fetch(pg.m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.InstructionDeleted, error) {
		return c.DeleteInstruction(ctx, req)
	}, func(_ *protocol.InstructionDeleted, err error) {
		done(err)
	})
}

// View ------------------------------------------------------------------------

func instructionSettings(m *model) ggui.Widget {
	pg := newInstructionPage(m)

	// Re-check InstructionSelect once drafts are loaded or when updated while mounted.
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if m == nil || m.settings == nil {
			return nil
		}
		want := read.Get(m.settings.InstructionSelect)
		if want == "" {
			return nil
		}
		if read.Get(pg.loading) || len(read.Get(pg.drafts)) == 0 {
			return nil
		}
		signal.Set(m.settings.InstructionSelect, "")
		pg.selectByFile(want)
		return nil
	})

	// Mirror external snapshot refreshes (Changed.Config P2P sync, relink, Every agent toggle)
	// into the open Instructions tab while preserving unsaved local edits.
	if m != nil && m.settings != nil {
		signal.Watch(m.settings.InstructionsSeq, func(seq uint64) {
			if seq == 0 || seq == pg.appliedSeq {
				return
			}
			pg.appliedSeq = seq
			pg.applySnapshot(m.currentInstructionsSnapshot(), false)
		})
	}

	shape := ggui.Derived(func(read ggui.Read) string {
		var b strings.Builder
		for _, d := range read.Get(pg.drafts) {
			fmt.Fprintf(&b, "%d:%v:%v:%v:%d,", d.ID, d.Builtin, d.isPartial(), d.Customizing, d.Order)
		}
		return b.String()
	})

	shown := ggui.Derived(func(read ggui.Read) int {
		drafts, o := read.Get(pg.drafts), read.Get(pg.open)
		if slices.ContainsFunc(drafts, func(d instructionDraft) bool { return d.ID == o }) {
			return o
		}
		if len(drafts) > 0 {
			return drafts[0].ID
		}
		return 0
	})

	brokenCard := ggui.View(pg.broken, func(broken []brokenInstruction) ggui.Widget {
		if len(broken) == 0 {
			return widget.EmptyBox()
		}
		rows := make([]ggui.Widget, 0, len(broken))
		for _, b := range broken {
			file := b.File
			action := ui.Button(T("Delete"), func(ggui.UI) {
				pg.deleteFile(file, func(err error) {
					if err != nil && m != nil && m.toaster != nil {
						m.toaster.Push(ui.Toast(T("Could not delete instruction"), err.Error()).Destructive())
						return
					}
					pg.load(false)
				})
			}).Ghost().Name(Tf("Delete broken %s", file))
			if b.Builtin {
				action = ui.Button(T("Reset to default"), func(ggui.UI) {
					pg.deleteFile(file, func(err error) {
						if err != nil && m != nil && m.toaster != nil {
							m.toaster.Push(ui.Toast(T("Could not reset instruction"), err.Error()).Destructive())
							return
						}
						pg.load(false)
					})
				}).Outline().Name(Tf("Reset broken %s", file))
			}
			label := file
			if b.Path != "" {
				label = fmt.Sprintf("%s (%s)", file, prettyPath(b.Path))
			}
			rows = append(rows, widget.Box(widget.Row(
				icon("triangle-alert").Size(15).Color(uitheme.Destructive),
				widget.Expanded(widget.Column(
					widget.Text(label).Size(13).Weight(ggui.WeightMedium),
					widget.Text(b.Err).Size(12).Color(uitheme.Destructive),
				).Gap(2).Stretch()),
				action,
			).Gap(10).Align(widget.AlignCenter)).Pad(10, 14))
		}
		return section(T("Broken instruction files"), card(rows...))
	})

	loadErrBanner := ggui.View(pg.loadErr, func(errText string) ggui.Widget {
		if errText == "" {
			return widget.EmptyBox()
		}
		return card(widget.Box(warnLine("triangle-alert", uitheme.Destructive, errText)).Pad(10, 14))
	})

	toolsCard := func(compact bool) ggui.Widget {
		newBtn := ui.ButtonWith(
			widget.Row(
				icon("plus").Size(14).Color(skin.Fg),
				widget.Text(T("New instruction")).Size(13).Weight(ggui.WeightMedium),
			).Gap(6).Align(widget.AlignCenter),
			func(ggui.UI) { pg.addNew() },
		).Outline().Name(T("New instruction"))

		files := widget.Wrap(
			ui.Button(T("Open folder"), signal.Action(openFolder(config.InstructionsDir))).Ghost(),
			ui.Button(T("Reload"), func(ggui.UI) { pg.load(true) }).Ghost(),
			ui.Button(T("Syntax help"), func(turn ggui.UI) { turn.Set(pg.help, true) }).Ghost(),
		).Gap(6).RunGap(4)
		if compact {
			return widget.Column(newBtn, ui.Tooltip(files, T("Markdown system prompt templates stored in ~/.mako/instructions and synced with trusted devices."))).Gap(8).Stretch()
		}
		return card(
			widget.Box(widget.Row(newBtn).Align(widget.AlignCenter)).Pad(10, 16),
			stackedRow(T("Instruction files"), T("Markdown system prompt templates stored in ~/.mako/instructions and synced with trusted devices."), files),
		)
	}

	list := ggui.Remount(shape, func(ggui.Build, string) ggui.Widget {
		drafts := signal.Peek(pg.drafts)
		items := func(inline bool) ggui.Widget {
			var builtins, templates, partials []ggui.Widget
			for _, d := range drafts {
				item := instructionListItem(m, pg, shown, d.ID, inline)
				switch {
				case d.Builtin:
					builtins = append(builtins, item)
				case d.isPartial():
					partials = append(partials, item)
				default:
					templates = append(templates, item)
				}
			}
			var all []ggui.Widget
			for _, g := range []struct {
				title string
				items []ggui.Widget
			}{
				{T("Built-in"), builtins},
				{T("Templates"), templates},
				{T("Partials (@use)"), partials},
			} {
				if len(g.items) > 0 {
					all = append(append(all, listGroup(g.title)), g.items...)
				}
			}
			return widget.Column(all...).Gap(2).Stretch()
		}
		chosen := ggui.Remount(shown, func(_ ggui.Build, id int) ggui.Widget {
			if id == 0 {
				return widget.EmptyBox()
			}
			d := pg.peekDraft(id)
			if d.ID == 0 {
				return widget.EmptyBox()
			}
			if d.showReadOnlyBuiltin() {
				return builtinInstructionDetail(m, pg, id)
			}
			return instructionEditorDetail(m, pg, id)
		})
		return listBeside(
			widget.Column(items(false), toolsCard(true)).Gap(12).Stretch(),
			chosen,
			widget.Column(items(true), toolsCard(false)).Gap(pageGap).Stretch(),
		)
	})

	return page(
		loadErrBanner,
		brokenCard,
		widget.Stack(
			list,
			instructionSyntaxHelpDialog(m, pg.help),
			instructionPreviewDialog(m, pg.preview),
		),
	)
}

func instructionStatusDot(enabled bool) ggui.Widget {
	if enabled {
		return icon("circle-dot").Size(12).Color(skin.DotRunning)
	}
	return icon("circle").Size(12).Color(skin.ExtraMuted)
}

func instructionListItem(m *model, pg *instructionPage, shown ggui.Readable[int], id int, inline bool) ggui.Widget {
	d0 := pg.peekDraft(id)
	called := Tf("%s instruction", d0.displayName())

	content := ggui.Reactive(func() ggui.Widget {
		cur := pg.draft(id)
		nameText := widget.Text(cur.displayName()).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()
		if !cur.isPartial() && !cur.Enabled {
			nameText = nameText.Color(skin.Muted)
		}
		var marks []ggui.Widget
		if cur.edited() {
			marks = append(marks, badge(T("Not saved"), skin.DotWaiting))
		} else if cur.Builtin && cur.Overridden && cur.Customizing {
			marks = append(marks, badge(T("Customized"), skin.DotRunning))
		}
		titleRow := []ggui.Widget{}
		if !cur.isPartial() {
			titleRow = append(titleRow, instructionStatusDot(cur.Enabled))
		}
		titleRow = append(titleRow, widget.Shrinkable(nameText))
		titleRow = append(titleRow, marks...)
		lines := []ggui.Widget{widget.Row(titleRow...).Gap(6).Align(widget.AlignCenter)}
		if cur.Description != "" {
			lines = append(lines, muted(widget.Text(cur.Description).Size(12)).MaxLines(1).Ellipsis())
		} else if cur.isPartial() {
			lines = append(lines, muted(widget.Text(cur.filename()).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap()))
		}
		return widget.Column(lines...).Gap(2).Stretch()
	})

	if !inline {
		return listItem(content, ggui.Map(shown, func(s int) bool { return s == id }), func() { signal.Set(pg.open, id) }, called)
	}
	return openingItem(content, ggui.Map(pg.open, func(o int) bool { return o == id }),
		func(turn ggui.UI) { turn.Set(pg.open, pick(turn.Peek(pg.open) == id, 0, id)) }, called,
		func() ggui.Widget {
			if pg.peekDraft(id).showReadOnlyBuiltin() {
				return builtinInstructionBody(m, pg, id)
			}
			return instructionEditor(m, pg, id)
		})
}

// Built-in Read-Only Detail View ----------------------------------------------

func builtinInstructionDetail(m *model, pg *instructionPage, id int) ggui.Widget {
	enabledBind := ggui.Bind(
		func(ggui.Read) bool { return pg.draft(id).Enabled },
		func(_ ggui.UI, v bool) { pg.toggleBuiltin(id, v) },
	)
	disabled := ggui.Derived(func(read ggui.Read) bool {
		cur := pg.draft(id)
		if cur.Saving {
			return true
		}
		if m != nil && m.settings != nil {
			if !read.Get(m.settings.InstructionsLoaded) {
				return true
			}
			if info := instructionInfoByFile(read.Get(m.settings.Instructions), cur.File); info != nil && info.GetParseError() != "" {
				return true
			}
		}
		for _, b := range read.Get(pg.broken) {
			if strings.EqualFold(b.File, cur.File) {
				return true
			}
		}
		return false
	})
	head := ggui.Reactive(func() ggui.Widget {
		cur := pg.draft(id)
		return widget.Row(
			widget.Text(cur.displayName()).Size(16).Weight(ggui.WeightSemibold).NoWrap(),
			builtinTag(),
			widget.Spacer(),
			ui.Switch(enabledBind, "").BindDisabled(disabled).Name(Tf("Toggle %s", cur.displayName())),
		).Gap(10).Align(widget.AlignCenter)
	})
	return detail(head, builtinInstructionBody(m, pg, id))
}

func builtinInstructionBody(m *model, pg *instructionPage, id int) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	info := ggui.Reactive(func() ggui.Widget {
		cur := pg.draft(id)
		var rows []ggui.Widget
		rows = append(rows, muted(widget.Text(T("Built-in · Applies to every agent")).Size(12.5)))
		if cur.Description != "" {
			rows = append(rows, widget.Text(cur.Description).Size(13))
		}
		rows = append(rows, muted(widget.Text(T("Changes apply to sessions started afterwards.")).Size(12)))

		bodyBox := widget.Box(widget.Column(
			muted(widget.Text(T("Instructions (read-only built-in)")).Size(12)),
			widget.Text(strings.TrimSpace(cur.Body)).Size(12.5).Style(mono).Selectable(),
		).Gap(6).Stretch()).Pad(12, 14).Radius(8).Fill(skin.Surface1).Border(1, skin.Border)
		rows = append(rows, bodyBox)

		if cur.Err != "" {
			rows = append(rows, widget.Text(cur.Err).Size(12).Color(uitheme.Destructive))
		}

		rows = append(rows, widget.Row(
			ui.Button(T("Customize copy"), func(ggui.UI) { pg.customizeBuiltin(id) }).Outline().Name(T("Customize copy")),
			ui.Button(T("Preview assembled…"), func(ggui.UI) {
				pg.preview.openFor(m, signal.Peek(pg.previewTarget), "", "")
			}).Ghost().Name(T("Preview assembled…")),
		).Gap(8).Align(widget.AlignCenter))

		return widget.Column(rows...).Gap(10).Stretch()
	})

	deliveryCard := ggui.Reactive(func() ggui.Widget {
		deliveries := signal.Get(pg.deliveries)
		if len(deliveries) == 0 {
			deliveries = defaultInstructionDeliveries()
		}
		rows := make([]ggui.Widget, 0, len(deliveries)+1)
		for _, d := range deliveries {
			delivLabel := formatInstructionDelivery(d.GetDelivery(), d.GetDetail())
			tone := color.Color(skin.DotDone)
			if d.GetDelivery() == "mcp" || d.GetDelivery() == "" {
				tone = skin.Muted
			}
			rows = append(rows, widget.Box(widget.Row(
				widget.Expanded(widget.Text(deliveryAgentDisplayName(d.GetAgent())).Size(13).Weight(ggui.WeightMedium)),
				badge(delivLabel, tone),
			).Gap(10).Align(widget.AlignCenter)).Pad(8, 14))
		}
		rows = append(rows, widget.Box(widget.Row(
			widget.Expanded(muted(widget.Text(T("Other agents")).Size(13))),
			badge(T("Via Mako tools (MCP)"), skin.Muted),
		).Gap(10).Align(widget.AlignCenter)).Pad(8, 14))
		return section(T("Delivery by agent"), card(rows...))
	})

	return widget.Column(info, deliveryCard).Gap(16).Stretch()
}

// Editable User Template / Customized Built-in Editor -------------------------

func instructionEditorDetail(m *model, pg *instructionPage, id int) ggui.Widget {
	enabledBind := ggui.Bind(
		func(ggui.Read) bool { return pg.draft(id).Enabled },
		func(_ ggui.UI, v bool) {
			pg.update(id, func(d *instructionDraft) { d.Enabled = v; d.Err = "" })
		},
	)
	head := ggui.Reactive(func() ggui.Widget {
		cur := pg.draft(id)
		items := []ggui.Widget{
			widget.Text(cur.displayName()).Size(16).Weight(ggui.WeightSemibold).NoWrap().Ellipsis(),
			muted(widget.Text("(" + cmp.Or(cur.filename(), "new.md") + ")").Size(12.5).Font(ggui.DefaultMonoFont()).NoWrap()),
		}
		if cur.Builtin {
			items = append(items, badge(T("Customized"), skin.DotRunning))
		} else if cur.isPartial() {
			items = append(items, badge(T("Partial (@use)"), skin.Muted))
		}
		items = append(items, widget.Spacer())
		if !cur.isPartial() {
			items = append(items, ui.Switch(enabledBind, "").Name(T("Enabled")))
		}
		return widget.Row(items...).Gap(8).Align(widget.AlignCenter)
	})
	return detail(head, instructionEditor(m, pg, id))
}

func instructionEditor(m *model, pg *instructionPage, id int) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	d0 := pg.peekDraft(id)

	nameBind := ggui.Bind(
		func(ggui.Read) string { return pg.draft(id).Name },
		func(_ ggui.UI, v string) {
			pg.update(id, func(cur *instructionDraft) {
				cur.Name = v
				cur.Err = ""
				if cur.AutoStem && cur.File == "" && !cur.Builtin {
					if slug := slugifyInstructionName(v); slug != "" {
						cur.Stem = slug
					}
				}
			})
		},
	)
	stemBind := ggui.Bind(
		func(ggui.Read) string { return pg.draft(id).Stem },
		func(_ ggui.UI, v string) {
			pg.update(id, func(cur *instructionDraft) {
				cur.Stem = v
				cur.AutoStem = false
				cur.Err = ""
			})
		},
	)
	descBind := pg.field(id, func(d *instructionDraft) *string { return &d.Description })
	agentsBind := pg.field(id, func(d *instructionDraft) *string { return &d.Agents })
	excludeBind := pg.field(id, func(d *instructionDraft) *string { return &d.ExcludeAgents })
	bodyBind := pg.field(id, func(d *instructionDraft) *string { return &d.Body })
	orderBind := ggui.Bind(
		func(ggui.Read) float64 { return float64(pg.draft(id).Order) },
		func(_ ggui.UI, v float64) {
			pg.update(id, func(cur *instructionDraft) { cur.Order = int(v); cur.Err = "" })
		},
	)

	isPartial := ggui.Derived(func(ggui.Read) bool { return pg.draft(id).isPartial() })

	// Metadata rows.
	nameRow := widget.Row(
		widget.Expanded(compactField(T("Name"), T("Display title shown in Settings and previews."),
			ui.TextField(nameBind).Placeholder(T("Korean & concise")).Name(T("Instruction name")))),
		widget.Box(compactField(T("File"), T("Lowercase filename stem (.md added automatically). Prefix with _ for a {@use}-only partial."),
			ui.TextField(stemBind).Style(mono).Placeholder("korean-concise").BindDisabled(ggui.Const(d0.Builtin)).Name(T("Instruction filename")))).Width(220),
	).Gap(10)

	descRow := compactField(T("Description"), T("Short summary of what these instructions do."),
		ui.TextField(descBind).Placeholder(T("Concise replies and project conventions")).Name(T("Instruction description")))

	orderControl := widget.Row(
		widget.Box(ui.NumberInput(orderBind).Range(-1000, 1000).Step(1).Name(T("Order"))).Width(100),
		ui.Tooltip(ui.ButtonWith(icon("chevron-up").Size(14), func(ggui.UI) {
			pg.update(id, func(cur *instructionDraft) { cur.Order--; cur.Err = "" })
		}).Ghost().Pad(4).Radius(6).Name(T("Move earlier")), T("Move earlier (lower order number)")),
		ui.Tooltip(ui.ButtonWith(icon("chevron-down").Size(14), func(ggui.UI) {
			pg.update(id, func(cur *instructionDraft) { cur.Order++; cur.Err = "" })
		}).Ghost().Pad(4).Radius(6).Name(T("Move later")), T("Move later (higher order number)")),
	).Gap(4).Align(widget.AlignCenter)

	targetingRow := ggui.If(ggui.Not(isPartial), func() ggui.Widget {
		return widget.Row(
			widget.Expanded(compactField(T("Applies to"), T("Agents and profiles that receive this instruction. Empty means every agent."),
				instructionTargetsMenu(m, agentsBind, T("Every agent"), T("Applies to"), true))),
			widget.Expanded(compactField(T("Exclude"), T("Agents or profiles excluded even when matched above."),
				instructionTargetsMenu(m, excludeBind, T("None"), T("Exclude agents"), false))),
			compactField(T("Order"), T("Lower numbers are placed earlier in the assembled prompt."), orderControl),
		).Gap(10)
	}).Else(func() ggui.Widget {
		return widget.Box(muted(widget.Text(T("Files starting with _ are {@use}-only partials and are not injected directly into sessions.")).Size(12))).
			Pad(8, 12).Radius(7).Fill(skin.Surface1).Border(1, skin.Border)
	})

	// Live debounced validation (local ParseStatic + daemon SaveInstruction(CheckOnly: true)).
	checkErr := instructionLiveValidation(m, pg, id)

	bodyHeader := ggui.Reactive(func() ggui.Widget {
		cur := pg.draft(id)
		tokens := instructions.EstimateTokens(cur.Body)
		liveErr := signal.Get(checkErr)
		statusWidgets := []ggui.Widget{
			widget.Text(T("Template body")).Size(12).Color(skin.Muted),
			widget.Spacer(),
			muted(widget.Text(Tf("~%d tokens", tokens)).Size(11.5).NoWrap()),
		}
		if tokens > instructions.TokenWarningThreshold {
			statusWidgets = append(statusWidgets, badge(T(">2,000 tokens"), skin.DotWaiting))
		}
		if liveErr != "" {
			statusWidgets = append(statusWidgets, badge(T("Error"), uitheme.Destructive))
		} else {
			statusWidgets = append(statusWidgets, badge(T("OK"), skin.DotDone))
		}
		return widget.Row(statusWidgets...).Gap(8).Align(widget.AlignCenter)
	})

	bodyField := ui.TextField(bodyBind).
		Multiline().Lines(10).Style(mono).
		Placeholder(T("Always reply concisely.\n{#if project}\nCurrent project: `{{project}}` ({{os}}).\n{/if}")).
		Name(T("Template body"))
	bodyInput := bodyField.Input()

	insertVar := func(name string) {
		tok := "{{" + name + "}}"
		pg.update(id, func(cur *instructionDraft) {
			st := bodyInput.EditingState()
			if st.Text == cur.Body && st.Caret >= 0 && st.Caret <= len(cur.Body) && st.Anchor >= 0 && st.Anchor <= len(cur.Body) {
				lo, hi := min(st.Caret, st.Anchor), max(st.Caret, st.Anchor)
				cur.Body = cur.Body[:lo] + tok + cur.Body[hi:]
				cur.Err = ""
				return
			}
			cur.Body += tok
			cur.Err = ""
		})
	}

	varChipButtons := make([]ggui.Widget, 0, len(instructionVarChips)+2)
	varChipButtons = append(varChipButtons, muted(widget.Text(T("Variables:")).Size(12).NoWrap()))
	for _, v := range instructionVarChips {
		varName := v
		tok := "{{" + varName + "}}"
		btn := ui.ButtonWith(
			widget.Text(tok).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.AccentBright).NoWrap(),
			func(ggui.UI) { insertVar(varName) },
		).Ghost().Pad(3, 7).Radius(5).Name(Tf("Insert %s", tok))
		varChipButtons = append(varChipButtons, ui.Tooltip(widget.Box(btn).Border(1, skin.Border).Radius(5).Fill(skin.Surface0), T(instructionVarHelp[varName])))
	}
	varChipButtons = append(varChipButtons,
		ui.ButtonWith(
			widget.Row(icon("info").Size(12).Color(skin.Muted), muted(widget.Text(T("Syntax help")).Size(12).NoWrap())).Gap(4).Align(widget.AlignCenter),
			func(turn ggui.UI) { turn.Set(pg.help, true) },
		).Ghost().Pad(3, 8).Radius(5).Name(T("Syntax help")),
	)

	errLines := ggui.Reactive(func() ggui.Widget {
		var msgs []ggui.Widget
		if liveErr := signal.Get(checkErr); liveErr != "" {
			msgs = append(msgs, warnLine("triangle-alert", uitheme.Destructive, liveErr))
		}
		if saveErr := pg.draft(id).Err; saveErr != "" && saveErr != signal.Get(checkErr) {
			msgs = append(msgs, warnLine("triangle-alert", uitheme.Destructive, saveErr))
		}
		if len(msgs) == 0 {
			return widget.EmptyBox()
		}
		return widget.Column(msgs...).Gap(4).Stretch()
	})

	previewControls := ggui.Reactive(func() ggui.Widget {
		opts := instructionTargetOptions(m, signal.Get(pg.previewTarget))
		targetBind := ggui.Bind(
			func(read ggui.Read) string { return read.Get(pg.previewTarget) },
			func(_ ggui.UI, v string) { signal.Set(pg.previewTarget, v) },
		)
		return widget.Row(
			ui.Button(T("Preview for:"), func(ggui.UI) {
				cur := pg.peekDraft(id)
				file := cmp.Or(cur.filename(), cur.File, "draft.md")
				body := string(instructions.Format(cur.toInstruction()))
				replaceFile := ""
				if cur.File != "" && cur.File != file {
					replaceFile = cur.File
				}
				pg.preview.openForDraft(m, signal.Peek(pg.previewTarget), file, body, replaceFile)
			}).Outline().Name(T("Preview assembled")),
			widget.Box(ui.Select(targetBind).Options(opts).Format(targetLabel).Name(T("Preview agent"))).Width(160),
		).Gap(6).Align(widget.AlignCenter)
	})

	edited := ggui.Derived(func(ggui.Read) bool { return pg.draft(id).edited() })
	saving := ggui.Derived(func(ggui.Read) bool { return pg.draft(id).Saving })
	canSave := ggui.Derived(func(read ggui.Read) bool { return read.Get(edited) && !read.Get(saving) })
	revertable := ggui.Derived(func(read ggui.Read) bool { return read.Get(edited) && pg.draft(id).File != "" && !read.Get(saving) })

	var removeBtn ggui.Widget
	if d0.Builtin {
		removeBtn = ui.Button(T("Reset to default"), func(ggui.UI) {
			cur := pg.peekDraft(id)
			if !cur.Overridden || m == nil {
				pg.resetBuiltin(id)
				return
			}
			m.askConfirm(confirmation{
				Title:  Tf("Reset %s to default?", cur.displayName()),
				Body:   T("Your customized file will be deleted and the built-in default will be restored."),
				Action: T("Reset to default"),
				Run:    func() { pg.resetBuiltin(id) },
			})
		}).Outline().Name(T("Reset to default"))
	} else {
		removeBtn = ui.Button(T("Delete"), func(ggui.UI) {
			cur := pg.peekDraft(id)
			if cur.File == "" || m == nil {
				pg.remove(id)
				return
			}
			m.askConfirm(confirmation{
				Title:  Tf("Delete %s?", cur.displayName()),
				Body:   T("Its file is deleted from the instructions folder."),
				Action: T("Delete"),
				Run:    func() { pg.remove(id) },
			})
		}).Ghost().Name(T("Delete instruction"))
	}

	children := []ggui.Widget{
		nameRow,
		descRow,
		targetingRow,
	}
	if d0.Builtin {
		children = append(children, muted(widget.Text(T("Overrides the built-in default until you reset it.")).Size(12)))
	}
	children = append(children,
		widget.Column(bodyHeader, bodyField).Gap(4).Stretch(),
		widget.Wrap(varChipButtons...).Gap(6).RunGap(6),
		errLines,
		widget.Row(
			previewControls,
			widget.Spacer(),
			ui.Button(T("Revert"), func(ggui.UI) { pg.revert(id) }).Ghost().BindDisabled(not(revertable)),
			removeBtn,
			ui.Button(T("Save"), func(ggui.UI) { pg.save(id) }).BindDisabled(not(canSave)),
		).Gap(8).Align(widget.AlignCenter),
	)

	return widget.Column(children...).Gap(10).Stretch()
}

type instructionCheckInput struct {
	file    string
	content string
}

// instructionLiveValidation runs immediate static validation plus debounced
// daemon SaveInstruction(CheckOnly: true) validation for draft id.
func instructionLiveValidation(m *model, pg *instructionPage, id int) *ggui.StateValue[string] {
	checkErr := ggui.State("")
	input := ggui.Derived(func(ggui.Read) instructionCheckInput {
		d := pg.draft(id)
		if d.ID == 0 {
			return instructionCheckInput{}
		}
		file := d.filename()
		if file == "" {
			return instructionCheckInput{}
		}
		return instructionCheckInput{
			file:    file,
			content: string(instructions.Format(d.toInstruction())),
		}
	})

	var (
		timer  *time.Timer
		cancel context.CancelFunc
		seq    uint64
	)
	stopPending := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		if cancel != nil {
			c := cancel
			cancel = nil
			c()
		}
		seq++
	}

	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		in := read.Get(input)
		stopPending()
		if in.file == "" {
			signal.Set(checkErr, "")
			return nil
		}
		if !instructions.ValidFilename(in.file) {
			signal.Set(checkErr, T("Filename must use lowercase letters, digits, dots, dashes, or underscores (optional leading _ for partials)."))
			return nil
		}
		data := []byte(in.content)
		if len(data) > instructions.MaxFileBytes {
			signal.Set(checkErr, fmt.Errorf(T("Instruction is %d bytes; maximum allowed is %d bytes."), len(data), instructions.MaxFileBytes).Error())
			return nil
		}
		if _, err := instructions.ParseStatic(in.file, data); err != nil {
			signal.Set(checkErr, err.Error())
			return nil
		}
		if m == nil || m.link == nil || !m.link.isLinked() {
			signal.Set(checkErr, "")
			return nil
		}

		seq++
		mySeq := seq
		runCheck := func() {
			ctx, cfn := context.WithTimeout(context.Background(), 5*time.Second)
			cancel = cfn
			req := &protocol.SaveInstruction{
				File:      in.file,
				Content:   data,
				CheckOnly: true,
			}
			apply := func(err error) {
				if seq != mySeq {
					return
				}
				if cancel != nil {
					c := cancel
					cancel = nil
					c()
				}
				if err != nil {
					if errors.Is(err, context.Canceled) {
						return
					}
					signal.Set(checkErr, err.Error())
					return
				}
				signal.Set(checkErr, "")
			}
			if m.post == nil {
				c, err := m.link.client(ctx)
				if err != nil {
					apply(err)
					return
				}
				_, err = c.SaveInstruction(ctx, req)
				apply(err)
				return
			}
			post := m.post
			go func() {
				c, err := m.link.client(ctx)
				if err == nil {
					_, err = c.SaveInstruction(ctx, req)
				}
				post(func() { apply(err) })
			}()
		}

		if m.post == nil {
			runCheck()
			return stopPending
		}
		post := m.post
		timer = time.AfterFunc(instructionCheckDebounce, func() {
			post(func() {
				if seq == mySeq {
					timer = nil
					runCheck()
				}
			})
		})
		return stopPending
	})

	return checkErr
}

// instructionTargetsMenu mirrors metaPromptAgents for Applies to / Exclude target selection.
func instructionTargetsMenu(m *model, targetsBind ggui.Binding[string], emptyLabel, menuName string, includeEvery bool) ggui.Widget {
	parsePicked := func(raw string) []string {
		var out []string
		for _, a := range splitList(raw) {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
		return out
	}
	picked := func() []string { return parsePicked(signal.Get(targetsBind)) }
	peekPicked := func() []string { return parsePicked(signal.Peek(targetsBind)) }
	set := func(list []string) { signal.Set(targetsBind, strings.Join(list, ", ")) }
	face := widget.Row(
		widget.Expanded(ggui.Reactive(func() ggui.Widget {
			list := picked()
			if len(list) == 0 {
				return muted(widget.Text(emptyLabel).Size(13).NoWrap())
			}
			return widget.Text(strings.Join(list, ", ")).Size(13).NoWrap().Ellipsis()
		})),
		icon("chevron-down").Size(14).Color(skin.Muted),
	).Gap(8).Align(widget.AlignCenter)

	return ggui.Reactive(func() ggui.Widget {
		targets := instructionTargetOptions(m, "")
		for _, a := range peekPicked() {
			if !slices.Contains(targets, a) {
				targets = append(targets, a)
			}
		}
		clearBind := ggui.Bind(func(read ggui.Read) bool { return len(parsePicked(read.Get(targetsBind))) == 0 }, func(ggui.UI, bool) { set(nil) })
		clearLabel := emptyLabel
		if includeEvery {
			clearLabel = T("Every agent")
		}
		items := []ui.MenuEntry{ui.MenuCheck(clearLabel, clearBind), ui.MenuSeparator()}
		for _, target := range targets {
			tgt := target
			on := ggui.Bind(func(read ggui.Read) bool { return slices.Contains(parsePicked(read.Get(targetsBind)), tgt) }, func(_ ggui.UI, v bool) {
				list := slices.DeleteFunc(peekPicked(), func(a string) bool { return a == tgt })
				if v {
					list = append(list, tgt)
				}
				set(list)
			})
			items = append(items, ui.MenuCheck(targetLabel(tgt), on))
		}
		return ui.MenuWith(face, items...).Name(menuName)
	})
}

// Syntax Help Dialog ----------------------------------------------------------

const instructionSyntaxReferenceMD = `## Template syntax (pure rendering)

Agent instructions reuse Mako's Svelte-style template syntax in **pure, side-effect-free** mode (no ` + "`js`/`ts`" + ` script blocks or ` + "`mako.*`" + ` host calls).

- **Interpolation**: ` + "`{{project}}`" + `, ` + "`{{agent}}`" + `, ` + "`{{profile || \"default\"}}`" + `
- **Conditionals**: ` + "`{#if project}...{:else if space}...{:else}...{/if}`" + `
- **Pattern matching**: ` + "`{#match agent}{:\"claude\"}...{:\"codex\"}...{:else}...{/match}`" + `
- **Loops & locals**: ` + "`{#each list as item}...{/each}`" + `, ` + "`{@const x = ...}`" + `
- **Snippets**: ` + "`{#snippet s()}...{/snippet}`" + ` and ` + "`{@render s()}`" + `
- **Raw text**: ` + "`{#raw}$x^2${/raw}`" + ` (keeps literal ` + "`{{...}}`" + ` or ` + "`{#...}`" + `; single braces like ` + "`\\frac{a}{b}`" + ` pass through untouched)
- **Partials**: ` + "`{@use _common}`" + ` includes ` + "`~/.mako/instructions/_common.md`" + `. Files starting with ` + "`_`" + ` are only included via ` + "`{@use}`" + `.

## Context variables (read-only)

| Variable | Description |
|---|---|
| ` + "`agent`" + ` | Agent name (` + "`claude`" + `, ` + "`codex`" + `, ` + "`agy`" + `, ` + "`pi`" + `, …) |
| ` + "`profile`" + ` | Profile name (empty for default agent) |
| ` + "`target`" + ` | ` + "`agent`" + ` or ` + "`agent:profile`" + ` |
| ` + "`mode`" + ` | ` + "`main`" + ` or ` + "`subagent`" + ` |
| ` + "`project`" + ` | Project or working folder display name |
| ` + "`project_path`" + ` | Working directory absolute path |
| ` + "`space`" + ` | Current Mako Space name |
| ` + "`node`" + ` | Current node name |
| ` + "`os`" + ` | Operating system (` + "`darwin`" + `, ` + "`linux`" + `, ` + "`windows`" + `) |
| ` + "`arch`" + ` | CPU architecture (` + "`arm64`" + `, ` + "`amd64`" + `) |
| ` + "`date`" + ` | Session start date (` + "`YYYY-MM-DD`" + `) |
| ` + "`mcp_enabled`" + ` | Whether Mako tools (MCP) are enabled |
| ` + "`mcp_mode`" + ` | ` + "`tools`" + `, ` + "`hybrid`" + `, ` + "`code`" + `, or empty |
| ` + "`delivery`" + ` | ` + "`system`" + `, ` + "`hook`" + `, or ` + "`mcp`" + ` |
`

func instructionSyntaxHelpDialog(m *model, open *ggui.StateValue[bool]) ggui.Widget {
	content := ggui.If(open, func() ggui.Widget {
		var doc ggui.Widget
		if m != nil {
			doc = markdownText(m, instructionSyntaxReferenceMD)
		} else {
			doc = mdview.Column(mdview.Base{}, instructionSyntaxReferenceMD)
		}
		scroll := skin.Scroll(doc).Gutter()
		return widget.Box(widget.SelectionArea(scroll)).Height(520)
	})
	return surface.Present(open, ui.Dialog(T("Instruction template syntax"), skin.ScrollControls(content)).
		Description(T("Pure Svelte-style template syntax and read-only session variables available in Agent Instructions.")).
		Width(760))
}
