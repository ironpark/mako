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

mako.on("session.done", (ev) => {});
mako.every("5m", () => {});
`
	res := spec.ValidateSource(goodJS)
	if !res.OK() {
		t.Fatalf("expected valid actions.js, got errors: %v", res.Errors)
	}
	if len(res.Actions) != 1 || res.Actions[0].ID != "deploy" || res.Actions[0].Shortcut != "shift+cmd+d" {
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

	// Valid gui.json with built-in and action:<id> shortcuts
	goodGUI := []byte(`{
  "theme": "dark",
  "daemon_mode": "auto",
  "shortcuts": {
    "command_palette": "cmd+k",
    "action:deploy": "cmd+shift+y"
  }
}`)
	if diags := spec.CheckGUIJSON(goodGUI); len(diags) != 0 {
		t.Fatalf("expected valid gui.json, got %v", diags)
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
