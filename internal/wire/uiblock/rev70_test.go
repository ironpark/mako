package uiblock

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestRev70LogKVComboboxAndDataTable(t *testing.T) {
	t.Run("log valid and bounds", func(t *testing.T) {
		raw := `{
			"kind": "log",
			"key": "build-log",
			"variant": "follow",
			"text": "Build Output",
			"description": "Streaming compiler output",
			"maxHeight": 320,
			"fill": true,
			"logLines": [
				{"id": "l1", "ts": "10:00:01", "prefix": "INFO", "tone": "muted", "text": "starting build"},
				{"id": "l2", "ts": "10:00:02", "prefix": "WARN", "tone": "warning", "text": "deprecated symbol\tfoo"},
				{"id": "l3", "ts": "10:00:03", "prefix": "ERR", "tone": "danger", "text": "build failed"}
			]
		}`
		tree, err := Read([]byte(raw))
		if err != nil {
			t.Fatalf("Parse log: %v", err)
		}
		if got := len(tree.Root.GetLogLines()); got != 3 {
			t.Fatalf("logLines = %d, want 3", got)
		}
		if tree.Root.GetVariant() != "follow" || tree.Root.GetDescription() != "Streaming compiler output" {
			t.Fatalf("unexpected log metadata: variant=%q desc=%q", tree.Root.GetVariant(), tree.Root.GetDescription())
		}

		// Duplicate log line ID must be rejected.
		if _, err := Read([]byte(`{"kind":"log","logLines":[{"id":"a","text":"1"},{"id":"a","text":"2"}]}`)); err == nil {
			t.Fatal("expected duplicate log line id error")
		}
		// Control chars in log line text must be rejected.
		if _, err := Read([]byte(`{"kind":"log","logLines":[{"text":"bad\u0007bell"}]}`)); err == nil {
			t.Fatal("expected spoofing error on log line text")
		}
		// Messages on log must be rejected.
		if _, err := Read([]byte(`{"kind":"log","onTap":["click"]}`)); err == nil {
			t.Fatal("expected log onTap rejection")
		}
	})

	t.Run("kv valid and bounds", func(t *testing.T) {
		raw := `{
			"kind": "kv",
			"key": "meta",
			"variant": "striped",
			"description": "Session properties",
			"kvItems": [
				{"key": "Session", "value": "sess-123", "mono": true, "copyable": true, "icon": "terminal"},
				{"key": "Status", "value": "running", "tone": "success"}
			]
		}`
		tree, err := Read([]byte(raw))
		if err != nil {
			t.Fatalf("Parse kv: %v", err)
		}
		if len(tree.Root.GetKvItems()) != 2 || !tree.Root.GetKvItems()[0].GetCopyable() || !tree.Root.GetKvItems()[0].GetMono() {
			t.Fatalf("unexpected kv items: %+v", tree.Root.GetKvItems())
		}
		if _, err := Read([]byte(`{"kind":"kv","kvItems":[{"key":"","value":"x"}]}`)); err == nil {
			t.Fatal("expected empty kv key error")
		}
		if _, err := Read([]byte(`{"kind":"kv","kvItems":[{"key":"k","value":"v","icon":"BAD ICON!"}]}`)); err == nil {
			t.Fatal("expected invalid kv icon error")
		}
	})

	t.Run("combobox supports up to 500 options and focus/debounce", func(t *testing.T) {
		opts := make([]string, 200)
		for i := range opts {
			opts[i] = fmt.Sprintf("branch-%03d", i)
		}
		payload, _ := json.Marshal(map[string]any{
			"kind":        "combobox",
			"key":         "branch",
			"value":       "branch-042",
			"options":     opts,
			"placeholder": "Pick a branch…",
			"autoFocus":   true,
			"debounceMs":  250,
			"onChange":    []string{"pickBranch"},
			"onSubmit":    []string{"submitBranch"},
		})
		tree, err := Read(payload)
		if err != nil {
			t.Fatalf("Parse combobox: %v", err)
		}
		if !tree.Root.GetAutoFocus() || tree.Root.GetDebounceMs() != 250 || len(tree.Root.GetOptions()) != 200 {
			t.Fatalf("unexpected combobox fields: autoFocus=%v debounce=%d opts=%d", tree.Root.GetAutoFocus(), tree.Root.GetDebounceMs(), len(tree.Root.GetOptions()))
		}
		msg, err := tree.Message(&protocol.BlockEvent{Block: "b", Node: tree.Root.GetId(), Kind: protocol.UiChange, Value: "branch-199"})
		if err != nil || msg.Name != "pickBranch" {
			t.Fatalf("combobox change msg=%+v err=%v", msg, err)
		}

		// >500 options rejected.
		tooMany := make([]string, maxComboboxOpts+1)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("o%d", i)
		}
		bad, _ := json.Marshal(map[string]any{"kind": "combobox", "options": tooMany})
		if _, err := Read(bad); err == nil {
			t.Fatal("expected >500 combobox options to fail")
		}
	})

	t.Run("data-driven table rows with sort, tap, and context menu", func(t *testing.T) {
		raw := `{
			"kind": "column",
			"children": [
				{
					"kind": "menu",
					"key": "row-menu",
					"variant": "context",
					"children": [
						{"kind": "menu_item", "key": "inspect", "text": "Inspect", "shortcut": "mod+i", "onTap": ["inspectRow"]}
					]
				},
				{
					"kind": "table",
					"key": "jobs",
					"variant": "striped",
					"labels": ["ID", "Kind", "Status"],
					"value": "ID:asc",
					"maxHeight": 300,
					"contextMenu": "row-menu",
					"onChange": ["sortJobs"],
					"onTap": ["openJob"],
					"tableRows": [
						{"id": "j1", "cells": ["j1", "git", "running"], "tone": "accent", "badges": [{"text": "live", "tone": "success"}]},
						{"id": "j2", "cells": ["j2", "forge", "failed"], "tone": "danger"}
					]
				}
			]
		}`
		tree, err := Read([]byte(raw))
		if err != nil {
			t.Fatalf("Parse data table: %v", err)
		}
		tableNode := tree.Root.GetChildren()[1]
		if len(tableNode.GetTableRows()) != 2 {
			t.Fatalf("tableRows = %d, want 2", len(tableNode.GetTableRows()))
		}
		// Sort onChange works.
		if msg, err := tree.Message(&protocol.BlockEvent{Block: "b", Node: tableNode.GetId(), Kind: protocol.UiChange, Value: "Status:desc"}); err != nil || msg.Name != "sortJobs" {
			t.Fatalf("table sort msg=%+v err=%v", msg, err)
		}
		// Row tap works and validates row ID.
		if msg, err := tree.Message(&protocol.BlockEvent{Block: "b", Node: tableNode.GetId(), Kind: protocol.UiTap, Value: "j2"}); err != nil || msg.Name != "openJob" || string(msg.Args[0]) != `"j2"` {
			t.Fatalf("table row tap msg=%+v err=%v", msg, err)
		}
		if _, err := tree.Message(&protocol.BlockEvent{Block: "b", Node: tableNode.GetId(), Kind: protocol.UiTap, Value: "unknown-row"}); err == nil {
			t.Fatal("expected unknown table row tap to fail")
		}
		// Context menu accepts table row ID.
		menuItem := tree.Root.GetChildren()[0].GetChildren()[0]
		if _, err := tree.Message(&protocol.BlockEvent{Block: "b", Node: menuItem.GetId(), Kind: protocol.UiTap, Value: "j1"}); err != nil {
			t.Fatalf("context menu tap on table row failed: %v", err)
		}
		// Mixing children and tableRows is forbidden.
		mixed := `{"kind":"table","labels":["A"],"children":[{"kind":"row","children":[{"kind":"text","text":"x"}]}],"tableRows":[{"id":"r1","cells":["x"]}]}`
		if _, err := Read([]byte(mixed)); err == nil {
			t.Fatal("expected mixed table children + tableRows error")
		}
	})
}

func TestRev70NodeFieldsAndDiffRoundtrip(t *testing.T) {
	v1Raw := `{
		"kind": "column",
		"children": [
			{"kind": "button", "key": "save", "text": "Save", "tooltip": "Save changes", "shortcut": "Mod+S", "onTap": ["save"]},
			{"kind": "input", "key": "q", "value": "", "autoFocus": true, "debounceMs": 200, "onChange": ["search"]},
			{"kind": "card", "key": "f", "dragFile": "/tmp/example/report.md", "children": [{"kind": "text", "text": "report.md"}]},
			{"kind": "alert", "key": "a", "text": "Heads up", "description": "Explicit description text"}
		]
	}`
	t1, err := Read([]byte(v1Raw))
	if err != nil {
		t.Fatalf("Parse v1: %v", err)
	}
	btn := t1.Root.GetChildren()[0]
	if btn.GetTooltip() != "Save changes" || btn.GetShortcut() != "mod+s" {
		t.Fatalf("unexpected button tooltip/shortcut: %q / %q", btn.GetTooltip(), btn.GetShortcut())
	}
	card := t1.Root.GetChildren()[2]
	if card.GetDragFile() != "/tmp/example/report.md" {
		t.Fatalf("unexpected dragFile: %q", card.GetDragFile())
	}

	// Update fields and verify DiffUi + ApplyUi roundtrip.
	v2Raw := strings.Replace(v1Raw, `"Save changes"`, `"Save immediately"`, 1)
	v2Raw = strings.Replace(v2Raw, `"debounceMs": 200`, `"debounceMs": 350`, 1)
	t2, err := Read([]byte(v2Raw))
	if err != nil {
		t.Fatalf("Parse v2: %v", err)
	}
	ops := protocol.DiffUi(t1.Root, t2.Root)
	if len(ops) == 0 {
		t.Fatal("expected non-empty diff ops")
	}
	applied, err := protocol.ApplyUi(t1.Root, ops)
	if err != nil {
		t.Fatalf("ApplyUi: %v", err)
	}
	if !proto.Equal(applied, t2.Root) {
		t.Fatalf("ApplyUi result does not match t2")
	}

	// Invalid cases.
	badCases := []struct {
		name string
		json string
	}{
		{"invalid shortcut", `{"kind":"button","text":"Go","shortcut":"mod+invalid_key"}`},
		{"shortcut on text", `{"kind":"text","text":"Hi","shortcut":"mod+k"}`},
		{"autoFocus on button", `{"kind":"button","text":"Hi","autoFocus":true}`},
		{"debounce on select", `{"kind":"select","options":["a"],"debounceMs":100}`},
		{"negative debounce", `{"kind":"input","debounceMs":-1}`},
		{"excessive debounce", `{"kind":"input","debounceMs":9999}`},
		{"relative dragFile", `{"kind":"card","dragFile":"relative/file.txt"}`},
		{"traversal dragFile", `{"kind":"card","dragFile":"/tmp/../etc/passwd"}`},
		{"drag and dragFile", `{"kind":"card","drag":"x","dragFile":"/tmp/a"}`},
		{"dragFile on input", `{"kind":"input","dragFile":"/tmp/a"}`},
		{"description on text", `{"kind":"text","text":"a","description":"b"}`},
		{"spoofing tooltip", `{"kind":"button","text":"a","tooltip":"bad\u202ehidden"}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Read([]byte(tc.json)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func FuzzParseRev70Fields(f *testing.F) {
	f.Add("mod+k", "/tmp/a.txt", "INFO", "hello", "k", "v")
	f.Add("ctrl+shift+enter", `C:\work\file.go`, "WARN", "line\ttab", "Key", "Val")
	f.Add("../etc/passwd", "/tmp/../x", "", "", "", "")
	f.Add("mod+\x00", "\u202e/tmp/a", "ERR", "x\u0007y", "k\n", "v\r")

	f.Fuzz(func(t *testing.T, shortcut, dragFile, prefix, logText, kvKey, kvVal string) {
		doc, err := json.Marshal(map[string]any{
			"kind": "column",
			"children": []any{
				map[string]any{"kind": "button", "key": "b", "text": "B", "shortcut": shortcut, "tooltip": kvVal},
				map[string]any{"kind": "card", "key": "c", "dragFile": dragFile},
				map[string]any{"kind": "log", "key": "l", "logLines": []any{map[string]any{"prefix": prefix, "text": logText}}},
				map[string]any{"kind": "kv", "key": "k", "kvItems": []any{map[string]any{"key": kvKey, "value": kvVal}}},
			},
		})
		if err != nil {
			return
		}
		tree, err := Read(doc)
		if err != nil {
			return
		}
		// Invariants on accepted trees: no traversal in dragFile, valid shortcut.
		if df := tree.Root.GetChildren()[1].GetDragFile(); df != "" && strings.Contains(df, "..") {
			t.Fatalf("accepted dragFile with traversal: %q", df)
		}
		if sc := tree.Root.GetChildren()[0].GetShortcut(); sc != "" && !shortcutSpec.MatchString(sc) {
			t.Fatalf("accepted invalid shortcut: %q", sc)
		}
	})
}
