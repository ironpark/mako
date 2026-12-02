// Package crdtwire converts between protocol protobuf HLC messages and
// pkg/crdt HLC timestamps without coupling workspace and syncstate merge rules.
package crdtwire

import (
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// ToHLC converts a protocol HLC message to a crdt.HLC (nil becomes the zero HLC).
func ToHLC(p *protocol.HLC) crdt.HLC {
	if p == nil {
		return crdt.HLC{}
	}
	return crdt.HLC{WallTime: p.GetWallTime(), Logical: p.GetLogical(), NodeID: p.GetNodeId()}
}

// FromHLC converts a crdt.HLC to a protocol HLC message (zero becomes nil).
func FromHLC(h crdt.HLC) *protocol.HLC {
	if h.IsZero() {
		return nil
	}
	return &protocol.HLC{WallTime: h.WallTime, Logical: h.Logical, NodeId: h.NodeID}
}
