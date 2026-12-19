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

func jsBudgetInput(label, placeholder string, sig *ggui.StateValue[string], clearStatus func()) ggui.Widget {
	bind := signal.Bind(
		signal.Getter(sig),
		func(v string) {
			signal.Set(sig, v)
			clearStatus()
		},
	)
	return widget.Column(
		muted(widget.Text(label).Size(11)),
		widget.Box(ui.TextField(bind).Placeholder(placeholder).Name(label)).Width(84),
	).Gap(4)
}

func jsBudgetRow(title, hint string, f jsBudgetFields, defMem, defStk, defCPU, defWall, defConc string, clearStatus func()) ggui.Widget {
	inputs := []ggui.Widget{
		jsBudgetInput(T("Memory (MiB)"), defMem, f.mem, clearStatus),
		jsBudgetInput(T("Stack (KiB)"), defStk, f.stk, clearStatus),
		jsBudgetInput(T("CPU (s)"), defCPU, f.cpu, clearStatus),
		jsBudgetInput(T("Wall (s)"), defWall, f.wall, clearStatus),
	}
	if f.conc != nil {
		inputs = append(inputs, jsBudgetInput(T("Concurrency"), defConc, f.conc, clearStatus))
	}
	return row(title, hint, widget.Row(inputs...).Gap(8).Align(widget.AlignEnd))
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
		res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
			next.CacheEpoch = doc.Config.JSRuntime.CacheEpoch
			doc.Config.JSRuntime = next
			doc.MarkSection("js_runtime")
			return config.MergeReport{}, nil
		})
		if err != nil {
			signal.Set(errMsg, err.Error())
			signal.Set(infoMsg, "")
			return
		}
		m.applyImmediateSave(res)
		signal.Set(errMsg, "")
		signal.Set(infoMsg, msg)
	}

	applyBtn := ui.Button(T("Apply"), func(ggui.UI) {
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
		}, T("Saved. Applies immediately to subsequent JS runtime runs."))
	}).Outline()

	resetBtn := ui.Button(T("Reset defaults"), func(ggui.UI) {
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
		return muted(widget.Text(T("Leave blank to use built-in defaults. Applies immediately without restarting.")).Size(12))
	})

	return card(
		jsBudgetRow(
			T("Plugin API v2"),
			T("Defaults: 64 MiB heap, 1024 KiB stack, 5s CPU, 30s wall."),
			pluginFields, "64", "1024", "5", "30", "", clearStatus,
		),
		jsBudgetRow(
			T("Code Mode"),
			T("Defaults: 128 MiB heap, 2048 KiB stack, 10s CPU, 30s wall, 16 concurrent."),
			codeFields, "128", "2048", "10", "30", "16", clearStatus,
		),
		jsBudgetRow(
			T("Meta Prompts v2"),
			T("Defaults: 128 MiB heap, 2048 KiB stack, 10s CPU, 300s wall, 16 concurrent."),
			metaFields, "128", "2048", "10", "300", "16", clearStatus,
		),
		row(T("Budget actions"), "", widget.Row(applyBtn, resetBtn).Gap(8).Align(widget.AlignCenter)),
		row(T("Compiled JS cache"), T("Shared on-disk AOT cache for QuickJS runtimes (plugins, Code Mode, Meta Prompts, actions.js)."),
			widget.Row(cacheSizeLabel, clearCacheBtn).Gap(12).Align(widget.AlignCenter)),
		row(T("Status"), "", statusView),
	)
}
