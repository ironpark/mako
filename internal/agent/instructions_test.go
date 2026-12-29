package agent

import "testing"

type stubDriver struct{}

func (stubDriver) Info() Info { return Info{Name: "stub"} }

type stubDeliverer struct {
	stubDriver
	delivery InstructionDelivery
	detail   string
	guidance string
}

func (s stubDeliverer) InstructionDelivery() InstructionDelivery { return s.delivery }
func (s stubDeliverer) InstructionDeliveryDetail() string        { return s.detail }
func (s stubDeliverer) WithInstructions(_ *Launch, _, _ string) bool {
	return s.delivery != DeliveryNone
}
func (s stubDeliverer) WaitGuidance(tools WaitGuidanceTools) string {
	if s.guidance == "" {
		return ""
	}
	return s.guidance + ":" + tools.Watch
}

func TestInstructionDelivery(t *testing.T) {
	cases := []struct {
		d    InstructionDelivery
		want string
	}{
		{DeliveryNone, "mcp"},
		{DeliverySystemAppend, "system"},
		{DeliverySessionHook, "hook"},
		{InstructionDelivery(99), "mcp"},
	}
	for _, tc := range cases {
		if got := tc.d.String(); got != tc.want {
			t.Errorf("InstructionDelivery(%d).String() = %q, want %q", tc.d, got, tc.want)
		}
	}

	if InstructionMarker != "<!-- mako:instructions -->" {
		t.Fatalf("InstructionMarker = %q", InstructionMarker)
	}

	if got := InstructionDeliveryOf(nil); got != DeliveryNone {
		t.Errorf("InstructionDeliveryOf(nil) = %v, want DeliveryNone", got)
	}
	if got := InstructionDeliveryOf(stubDriver{}); got != DeliveryNone {
		t.Errorf("InstructionDeliveryOf(stubDriver) = %v, want DeliveryNone", got)
	}
	if got := InstructionDeliveryOf(stubDeliverer{delivery: DeliverySystemAppend}); got != DeliverySystemAppend {
		t.Errorf("InstructionDeliveryOf(system) = %v, want DeliverySystemAppend", got)
	}
	if got := InstructionDeliveryOf(stubDeliverer{delivery: DeliverySessionHook}); got != DeliverySessionHook {
		t.Errorf("InstructionDeliveryOf(hook) = %v, want DeliverySessionHook", got)
	}

	if got := InstructionDeliveryDetailOf(nil); got != DefaultInstructionDeliveryDetail {
		t.Errorf("InstructionDeliveryDetailOf(nil) = %q, want %q", got, DefaultInstructionDeliveryDetail)
	}
	if got := InstructionDeliveryDetailOf(stubDriver{}); got != DefaultInstructionDeliveryDetail {
		t.Errorf("InstructionDeliveryDetailOf(stubDriver) = %q, want %q", got, DefaultInstructionDeliveryDetail)
	}
	if got := InstructionDeliveryDetailOf(stubDeliverer{delivery: DeliveryNone, detail: "ignored"}); got != DefaultInstructionDeliveryDetail {
		t.Errorf("InstructionDeliveryDetailOf(none) = %q, want %q", got, DefaultInstructionDeliveryDetail)
	}
	if got := InstructionDeliveryDetailOf(stubDeliverer{delivery: DeliverySystemAppend, detail: "--flag"}); got != "--flag" {
		t.Errorf("InstructionDeliveryDetailOf(system) = %q, want %q", got, "--flag")
	}
	if got := InstructionDeliveryDetailOf(stubDeliverer{delivery: DeliverySystemAppend}); got != "system prompt" {
		t.Errorf("InstructionDeliveryDetailOf(system empty) = %q, want %q", got, "system prompt")
	}
	if got := InstructionDeliveryDetailOf(stubDeliverer{delivery: DeliverySessionHook}); got != "SessionStart hook" {
		t.Errorf("InstructionDeliveryDetailOf(hook empty) = %q, want %q", got, "SessionStart hook")
	}

	tools := WaitGuidanceTools{Watch: "watch_agent", ReadMessage: "read_messages", ReadHistory: "read_messages(include_history=true)"}
	if got := WaitGuidanceOf(nil, tools); got != "" {
		t.Errorf("WaitGuidanceOf(nil) = %q, want empty", got)
	}
	if got := WaitGuidanceOf(stubDriver{}, tools); got != "" {
		t.Errorf("WaitGuidanceOf(stubDriver) = %q, want empty", got)
	}
	if got := WaitGuidanceOf(stubDeliverer{guidance: "custom"}, tools); got != "custom:watch_agent" {
		t.Errorf("WaitGuidanceOf(stubDeliverer) = %q, want %q", got, "custom:watch_agent")
	}
}
