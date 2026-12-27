package gui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func intOrEmpty(v int) string {
	if v <= 0 {
		return ""
	}
	return strconv.Itoa(v)
}

func parseOptionalPositiveInt(label, raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a positive integer", label)
	}
	return n, nil
}

type jsBudgetFields struct {
	mem  *ggui.StateValue[string]
	stk  *ggui.StateValue[string]
	cpu  *ggui.StateValue[string]
	wall *ggui.StateValue[string]
	conc *ggui.StateValue[string]
}

func newJSBudgetFields(b config.JSRuntimeBudget, withConc bool) jsBudgetFields {
	f := jsBudgetFields{
		mem:  ggui.State(intOrEmpty(b.MemoryMiB)),
		stk:  ggui.State(intOrEmpty(b.StackKiB)),
		cpu:  ggui.State(intOrEmpty(b.CPUTimeoutSec)),
		wall: ggui.State(intOrEmpty(b.WallTimeoutSec)),
	}
	if withConc {
		f.conc = ggui.State(intOrEmpty(b.MaxConcurrentCalls))
	}
	return f
}

func (f jsBudgetFields) parse(prefix string) (config.JSRuntimeBudget, error) {
	var out config.JSRuntimeBudget
	var err error
	if out.MemoryMiB, err = parseOptionalPositiveInt(prefix+" memory", signal.Peek(f.mem)); err != nil {
		return out, err
	}
	if out.StackKiB, err = parseOptionalPositiveInt(prefix+" stack", signal.Peek(f.stk)); err != nil {
		return out, err
	}
	if out.CPUTimeoutSec, err = parseOptionalPositiveInt(prefix+" CPU timeout", signal.Peek(f.cpu)); err != nil {
		return out, err
	}
	if out.WallTimeoutSec, err = parseOptionalPositiveInt(prefix+" wall timeout", signal.Peek(f.wall)); err != nil {
		return out, err
	}
	if f.conc != nil {
		if out.MaxConcurrentCalls, err = parseOptionalPositiveInt(prefix+" max concurrent", signal.Peek(f.conc)); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (f jsBudgetFields) clear() {
	signal.Set(f.mem, "")
	signal.Set(f.stk, "")
	signal.Set(f.cpu, "")
	signal.Set(f.wall, "")
	if f.conc != nil {
		signal.Set(f.conc, "")
	}
}

// jsLimit is one of the limits of a runtime: what it is called, its unit,
// what it is unless set, and where it is typed.
type jsLimit struct {
	title string
	unit  string // a format of the number
	def   int
	value *ggui.StateValue[string]
}

func (l jsLimit) now() string {
	n, err := strconv.Atoi(strings.TrimSpace(signal.Get(l.value)))
	if err != nil || n <= 0 {
		n = l.def
	}
	return Tf(l.unit, n)
}

// limits are those f holds, by the defaults of def.
func (f jsBudgetFields) limits(def config.JSRuntimeBudget) []jsLimit {
	out := []jsLimit{
		{T("Memory"), "%d MiB", def.MemoryMiB, f.mem},
		{T("Stack"), "%d KiB", def.StackKiB, f.stk},
		{T("CPU time"), "%d s CPU", def.CPUTimeoutSec, f.cpu},
		{T("Total time"), "%d s total", def.WallTimeoutSec, f.wall},
	}
	if f.conc != nil {
		out = append(out, jsLimit{T("Calls at once"), "%d at once", def.MaxConcurrentCalls, f.conc})
	}
	return out
}

// jsBudgetFold is the limits of one runtime, summed up until it is opened.
func jsBudgetFold(title string, f jsBudgetFields, def config.JSRuntimeBudget, clearStatus func(), apply func() ggui.Widget) ggui.Widget {
	limits := f.limits(def)
	return foldRow(ggui.State(false), title, func() string {
		parts := make([]string, len(limits))
		for i, l := range limits {
			parts[i] = l.now()
		}
		return strings.Join(parts, " · ")
	}, func() ggui.Widget {
		rows := make([]ggui.Widget, 0, len(limits)+1)
		for _, l := range limits {
			bind := signal.Bind(signal.Getter(l.value), func(v string) {
				signal.Set(l.value, v)
				clearStatus()
			})
			rows = append(rows, row(l.title, Tf("Empty is %s.", Tf(l.unit, l.def)),
				widget.Box(ui.TextField(bind).Placeholder(strconv.Itoa(l.def)).Name(title+" · "+l.title)).Width(numberWidth)))
		}
		return ruled(append(rows, widget.Box(widget.Row(widget.Spacer(), apply())).Pad(12, 16))...)
	})
}

func jsRuntimeSettingsCard(m *model) ggui.Widget {
	cur := m.cfg.JSRuntime
	pluginFields := newJSBudgetFields(cur.Plugin, false)
	codeFields := newJSBudgetFields(cur.CodeMode, true)
	metaFields := newJSBudgetFields(cur.MetaPrompt, true)

	errMsg := ggui.State("")
	infoMsg := ggui.State("")
	clearStatus := func() {
		signal.Set(errMsg, "")
		signal.Set(infoMsg, "")
	}

	saveBudgets := func(next config.JSRuntimeConfig, msg string) {
		if err := next.Validate(); err != nil {
			signal.Set(errMsg, err.Error())
			signal.Set(infoMsg, "")
			return
		}
		m.editConfig("js_runtime", func(doc *config.Document) (config.MergeReport, error) {
			next.CacheEpoch = doc.Config.JSRuntime.CacheEpoch
			doc.Config.JSRuntime = next
			doc.MarkSection("js_runtime")
			return config.MergeReport{}, nil
		}, func(dst, saved *config.Config) { dst.JSRuntime = saved.JSRuntime }, func(_ config.EditResult, err error) {
			if err != nil {
				signal.Set(errMsg, err.Error())
				signal.Set(infoMsg, "")
				return
			}
			signal.Set(errMsg, "")
			signal.Set(infoMsg, msg)
		})
	}

	apply := func(ggui.UI) {
		pl, err := pluginFields.parse("plugin")
		if err != nil {
			signal.Set(errMsg, err.Error())
			return
		}
		cm, err := codeFields.parse("code_mode")
		if err != nil {
			signal.Set(errMsg, err.Error())
			return
		}
		mp, err := metaFields.parse("meta_prompt")
		if err != nil {
			signal.Set(errMsg, err.Error())
			return
		}
		saveBudgets(config.JSRuntimeConfig{
			Plugin:     pl,
			CodeMode:   cm,
			MetaPrompt: mp,
		}, T("Saved. Applies to the next run."))
	}
	applyBtn := func() ggui.Widget { return ui.Button(T("Apply"), apply).Outline() }

	resetBtn := ui.Button(T("Reset to defaults"), func(ggui.UI) {
		pluginFields.clear()
		codeFields.clear()
		metaFields.clear()
		saveBudgets(config.JSRuntimeConfig{}, T("Reset to built-in defaults."))
	}).Outline()

	cacheSize := ggui.State("—")
	cacheBusy := ggui.State(false)
	refreshCache := func(clear bool) {
		if signal.Peek(cacheBusy) {
			return
		}
		if m.sessions.peekConn().Self.GetRevision() < protocol.RevisionJSCache {
			signal.Set(cacheSize, "—")
			if clear {
				signal.Set(errMsg, T("Compiled JS cache unavailable."))
				signal.Set(infoMsg, "")
			}
			return
		}
		signal.Set(cacheBusy, true)
		if clear {
			clearStatus()
		}
		signal.Async(func() (*protocol.JSCacheResult, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c, err := m.link.client(ctx)
			if err != nil {
				return nil, err
			}
			return c.JSCache(ctx, clear)
		}, func(result *protocol.JSCacheResult, err error) {
			signal.Set(cacheBusy, false)
			if err != nil {
				signal.Set(cacheSize, "—")
				if clear {
					signal.Set(errMsg, err.Error())
				}
				return
			}
			signal.Set(cacheSize, byteSize(result.GetSizeBytes()))
			if clear {
				signal.Set(infoMsg, Tf("Cleared compiled JS cache (%s).", byteSize(result.GetFreedBytes())))
			}
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		measure := func() { refreshCache(false) }
		measure()
		return m.every(5*time.Second, measure)
	})
	clearCacheBtn := ui.Button(T("Clear cache"), func(ggui.UI) { refreshCache(true) }).Outline().BindDisabled(cacheBusy)
	cacheSizeLabel := ggui.View(cacheSize, func(size string) ggui.Widget {
		return muted(widget.Text(size).Size(12.5).NoWrap())
	})

	type statusState struct {
		err  string
		info string
	}
	stSig := ggui.Derived(func(read ggui.Read) statusState {
		return statusState{err: read.Get(errMsg), info: read.Get(infoMsg)}
	})
	statusView := ggui.View(stSig, func(st statusState) ggui.Widget {
		if st.err != "" {
			return widget.Text(st.err).Size(12).Color(skin.DotDown)
		}
		if st.info != "" {
			return muted(widget.Text(st.info).Size(12))
		}
		return muted(widget.Text(T("Apply to the next run.")).Size(12))
	})

	return widget.Column(card(
		jsBudgetFold(T("Plugins"), pluginFields, config.JSRuntimeBudget{MemoryMiB: 64, StackKiB: 1024, CPUTimeoutSec: 5, WallTimeoutSec: 30}, clearStatus, applyBtn),
		jsBudgetFold(T("Code Mode"), codeFields, config.JSRuntimeBudget{MemoryMiB: 128, StackKiB: 2048, CPUTimeoutSec: 10, WallTimeoutSec: 30, MaxConcurrentCalls: 16}, clearStatus, applyBtn),
		jsBudgetFold(T("Meta prompts"), metaFields, config.JSRuntimeBudget{MemoryMiB: 128, StackKiB: 2048, CPUTimeoutSec: 10, WallTimeoutSec: 300, MaxConcurrentCalls: 16}, clearStatus, applyBtn),
		row(T("All limits"), "", resetBtn),
		row(T("Compiled script cache"), T("Shared by plugins, Code Mode and meta prompts."),
			widget.Row(cacheSizeLabel, clearCacheBtn).Gap(12).Align(widget.AlignCenter)),
	), statusView).Gap(sectionGap).Stretch()
}
