package spec_test

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/customactions/spec"
)

func TestValidateSourceAndGUIJSON(t *testing.T) {
	t.Parallel()

	goodJS := `
mako.action("deploy", {
  title: "Deploy",
  description: "Ship current branch",
  shortcut: "Cmd+Shift+D",
}, async (ctx) => {
  const b = await mako.input("Branch?");
  return b;
});

if (true) {
  mako.action("branched", () => 1);
} else {
  mako.action("branched", () => 2);
}

const base = { run: () => 3 };
mako.action("spread-meta", { ...base, title: "Spread" });
mako.action(...["spread-args", () => 4]);

mako.on("session.done", (ev) => {});
mako.every("5m", () => {});
`
	res := spec.ValidateSource(goodJS)
	if !res.OK() {
		t.Fatalf("expected valid actions.js, got errors: %v", res.Errors)
	}
	if len(res.Actions) < 3 || res.Actions[0].ID != "deploy" || res.Actions[0].Shortcut != "shift+cmd+d" {
		t.Fatalf("unexpected ActionDecl: %+v", res.Actions)
	}
	if len(res.Events) != 1 || res.Events[0].Event != spec.EventSessionDone {
		t.Fatalf("unexpected EventDecl: %+v", res.Events)
	}
	if len(res.Timers) != 1 {
		t.Fatalf("unexpected TimerDecl: %+v", res.Timers)
	}

	badCases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "duplicate action id",
			src:  `mako.action("dup", () => {}); mako.action("dup", () => {});`,
			want: "duplicate mako.action id",
		},
		{
			name: "invalid event",
			src:  `mako.on("session.invalid", () => {});`,
			want: "unknown mako.on event",
		},
		{
			name: "short interval",
			src:  `mako.every("200ms", () => {});`,
			want: "must be at least 1s",
		},
		{
			name: "invalid shortcut chord",
			src:  `mako.action("a", { shortcut: "a" }, () => {});`,
			want: "modifier key",
		},
		{
			name: "unclosed brace",
			src:  `mako.action("a", () => {`,
			want: "unclosed",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			r := spec.ValidateSource(tc.src)
			if r.OK() {
				t.Fatalf("expected error containing %q, got OK", tc.want)
			}
			if !strings.Contains(r.Errors[0].Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", r.Errors[0].Error(), tc.want)
			}
		})
	}

	// Valid gui.json with built-in, action:<id>, and forward-compatible keymap fields.
	goodGUI := []byte(`{
  "theme": "dark",
  "daemon_mode": "embedded",
  "open_links_in": "in-app",
  "shortcuts": {
    "command_palette": "cmd+k",
    "action:deploy": "cmd+shift+y"
  },
  "key_sequences": {
    "g g": "command_palette"
  },
  "key_modes": {
    "normal": {}
  },
  "sequence_timeout_ms": 500
}`)
	if diags := spec.CheckGUIJSON(goodGUI); len(diags) != 0 {
		t.Fatalf("expected valid gui.json, got %v", diags)
	}

	if diags := spec.CheckGUIJSON([]byte(`{"open_links_in":"bogus"}`)); len(diags) != 1 || diags[0].Field != "open_links_in" {
		t.Fatalf("expected open_links_in error, got %v", diags)
	}

	badDaemonMode := []byte(`{"daemon_mode": "bogus"}`)
	if diags := spec.CheckGUIJSON(badDaemonMode); len(diags) == 0 || !strings.Contains(diags[0].Error(), "want auto, embedded, or external") {
		t.Fatalf("expected daemon_mode error mentioning embedded, got %v", diags)
	}

	badGUI := []byte(`{
  "theme": "dark",
  "unknown_typo_field": true
}`)
	if diags := spec.CheckGUIJSON(badGUI); len(diags) == 0 || !strings.Contains(diags[0].Error(), "unknown field") {
		t.Fatalf("expected unknown field diagnostic, got %v", diags)
	}

	badShortcutGUI := []byte(`{
  "shortcuts": {
    "not_an_action": "cmd+y"
  }
}`)
	if diags := spec.CheckGUIJSON(badShortcutGUI); len(diags) == 0 || !strings.Contains(diags[0].Error(), "unknown shortcut action") {
		t.Fatalf("expected unknown shortcut action diagnostic, got %v", diags)
	}
}

func FuzzValidateSource(f *testing.F) {
	seeds := []string{
		`mako.action("a", () => {});`,
		`mako.action("a", { title: "T", shortcut: "cmd+shift+y" }, async () => {});`,
		`if (x) { mako.action("a", f1); } else { mako.action("a", f2); }`,
		`mako.action("a", { ...base, title: "X" });`,
		`mako.action(...defs);`,
		`mako.on("session.done", () => {});`,
		`mako.every("10s", () => {});`,
		`mako.every(500, () => {});`,
		`mako.action("bad", { shortcut: "+++" }, 123);`,
		"/* unclosed",
		"`template ${1 + 2}`",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		_ = spec.ValidateSource(src)
	})
}

func FuzzValidateChord(f *testing.F) {
	for _, s := range []string{
		"cmd+k",
		"Cmd+Shift+Y",
		"ctrl+alt+delete",
		"cmd++",
		"f12",
		"a",
		"",
		"+++",
		"cmd+numpadadd",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		canon, err := spec.ValidateChord(raw)
		if err == nil {
			canon2, err2 := spec.ValidateChord(canon)
			if err2 != nil || canon2 != canon {
				t.Fatalf("ValidateChord(%q) = %q is not idempotent: (%q, %v)", raw, canon, canon2, err2)
			}
		}
	})
}
