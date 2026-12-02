package crdtwire

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

func TestHLCRoundTrip(t *testing.T) {
	if got := ToHLC(nil); !got.IsZero() {
		t.Fatalf("ToHLC(nil) = %+v, want zero", got)
	}
	if got := FromHLC(crdt.HLC{}); got != nil {
		t.Fatalf("FromHLC(zero) = %+v, want nil", got)
	}
	in := crdt.HLC{WallTime: 123456, Logical: 7, NodeID: "node-a"}
	pb := FromHLC(in)
	if pb == nil {
		t.Fatal("FromHLC returned nil for non-zero HLC")
	}
	if got := ToHLC(&protocol.HLC{WallTime: pb.GetWallTime(), Logical: pb.GetLogical(), NodeId: pb.GetNodeId()}); got != in {
		t.Fatalf("round-trip = %+v, want %+v", got, in)
	}
}
