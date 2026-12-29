package agent

import "testing"

type stubDriver struct{}

func (stubDriver) Info() Info { return Info{Name: "stub"} }

type stubDeliverer struct {
	stubDriver
	delivery InstructionDelivery
}

func (s stubDeliverer) InstructionDelivery() InstructionDelivery { return s.delivery }
func (s stubDeliverer) WithInstructions(_ *Launch, _, _ string) bool {
	return s.delivery != DeliveryNone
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
}
