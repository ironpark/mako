package plugin

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestRev70UIBuildersAndEvents exercises all Revision 70 JS prelude builders,
// fluent modifiers, wire validation, and event roundtrips end-to-end in the
// real plugin runtime.
func TestRev70UIBuildersAndEvents(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("rev70-demo", map[string]string{
		ManifestName: `
id = "rev70-demo"
version = "0.1.0"
publisher = "test"
api = 2
entry = "main.ts"

[[contributes.block]]
id = "main"
title = "Rev70"
slots = ["right"]
`,
		"main.ts": `
import type { Plugin } from "@mako/plugin";

interface DemoState {
  selectedModel: string;
  sortCol: string;
  lastRow: string;
  runCount: number;
}

const plugin: Plugin = {
  activate(mako) {
    mako.blocks.register<DemoState>("main", {
      state: {
        selectedModel: "claude-sonnet",
        sortCol: "Name:asc",
        lastRow: "",
        runCount: 0,
      },
      render(s, ui) {
        return ui.column([
          ui.row([
            ui.input("", {
              key: "search",
              placeholder: "Filter…",
              autoFocus: true,
              debounceMs: 150,
              onChange: ["search"],
            }),
            ui.combobox(s.selectedModel, ["claude-sonnet", "gemini-pro", "gpt-5"], {
              key: "model",
              placeholder: "Model",
              debounceMs: 100,
              onChange: ["pickModel"],
            }),
            ui.button("Run", {
              key: "run",
              variant: "primary",
              tooltip: "Execute task",
              shortcut: "mod+k",
              onTap: ["run"],
            }),
            ui.button("Artifact", {
              key: "artifact",
              dragFile: "/tmp/mako-artifact.log",
            }),
          ], { gap: 6 }),
          ui.alert("Build queued", {
            tone: "accent",
            description: "Runs=" + s.runCount + " Row=" + s.lastRow + " Model=" + s.selectedModel,
          }),
          ui.kv([
            { key: "Commit", value: "deadbeef", mono: true, copyable: true, icon: "git-commit" },
            { key: "Model", value: s.selectedModel, tone: "accent" },
          ], {
            key: "meta",
            text: "Metadata",
            description: "Runtime info",
            variant: "striped",
          }),
          ui.log([
            { id: "l1", ts: "12:00:01", prefix: "build", text: "compiled ok", tone: "success" },
            { id: "l2", ts: "12:00:02", prefix: "test", text: "1 error", tone: "danger" },
          ], {
            key: "logs",
            text: "Build Log",
            description: "Streaming output",
            variant: "follow",
            maxHeight: 240,
          }),
          ui.table(["Name", "Status"], [
            { id: "row-1", cells: ["alpha", "ok"], tone: "success", badges: [{ text: "v1" }] },
            { id: "row-2", cells: ["beta", "fail"], tone: "danger" },
          ], {
            key: "jobs",
            value: s.sortCol,
            variant: "compact",
            description: "Virtualised rows",
            onChange: ["sort"],
            onTap: ["openRow"],
          }),
        ], { gap: 8 });
      },
      on: {
        search() {},
        pickModel(s, _ctx, val: string) {
          s.selectedModel = val;
        },
        run(s) {
          s.runCount++;
        },
        sort(s, _ctx, col: string) {
          s.sortCol = col + ":desc";
        },
        openRow(s, _ctx, rowId: string) {
          s.lastRow = rowId;
        },
      },
    });
  },
};

export default plugin;
`,
	})
	r.state("rev70-demo", protocol.PluginReady)

	w := r.watch("plugin:rev70-demo/main")
	tree := w.until("initial tree", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKind(n, "log") != nil && findByKind(n, "kv") != nil && findByKind(n, "combobox") != nil
	})

	search := findBySuffix(tree, "search")
	if search == nil || !search.GetAutoFocus() || search.GetDebounceMs() != 150 {
		t.Fatalf("search node mismatch: %+v", search)
	}
	model := findBySuffix(tree, "model")
	if model == nil || model.GetKind() != "combobox" || len(model.GetOptions()) != 3 || model.GetDebounceMs() != 100 {
		t.Fatalf("combobox node mismatch: %+v", model)
	}
	runBtn := findBySuffix(tree, "run")
	if runBtn == nil || runBtn.GetShortcut() != "mod+k" || runBtn.GetTooltip() != "Execute task" {
		t.Fatalf("run button mismatch: %+v", runBtn)
	}
	artBtn := findBySuffix(tree, "artifact")
	if artBtn == nil || artBtn.GetDragFile() != "/tmp/mako-artifact.log" {
		t.Fatalf("artifact dragFile mismatch: %+v", artBtn)
	}
	kv := findBySuffix(tree, "meta")
	if kv == nil || kv.GetKind() != "kv" || len(kv.GetKvItems()) != 2 || !kv.GetKvItems()[0].GetCopyable() || kv.GetDescription() != "Runtime info" {
		t.Fatalf("kv node mismatch: %+v", kv)
	}
	logN := findBySuffix(tree, "logs")
	if logN == nil || logN.GetKind() != "log" || logN.GetVariant() != "follow" || len(logN.GetLogLines()) != 2 {
		t.Fatalf("log node mismatch: %+v", logN)
	}
	tbl := findBySuffix(tree, "jobs")
	if tbl == nil || tbl.GetKind() != "table" || len(tbl.GetTableRows()) != 2 || tbl.GetTableRows()[0].GetId() != "row-1" {
		t.Fatalf("data table node mismatch: %+v", tbl)
	}

	// Dispatch events: combobox change, shortcut/button tap, data table sort, and data table row tap.
	for _, ev := range []*protocol.BlockEvent{
		{Block: "plugin:rev70-demo/main", Node: model.GetId(), Kind: protocol.UiChange, Value: "gemini-pro"},
		{Block: "plugin:rev70-demo/main", Node: runBtn.GetId(), Kind: protocol.UiTap},
		{Block: "plugin:rev70-demo/main", Node: tbl.GetId(), Kind: protocol.UiChange, Value: "Status"},
		{Block: "plugin:rev70-demo/main", Node: tbl.GetId(), Kind: protocol.UiTap, Value: "row-2"},
	} {
		if _, err := r.m.Event(t.Context(), ev); err != nil {
			t.Fatalf("event %+v: %v", ev, err)
		}
	}

	updated := w.until("updated state after events", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		a := findByKind(n, "alert")
		return a != nil && a.GetDescription() == "Runs=1 Row=row-2 Model=gemini-pro"
	})
	if got := findBySuffix(updated, "jobs").GetValue(); got != "Status:desc" {
		t.Fatalf("table sort value = %q, want Status:desc", got)
	}
}
