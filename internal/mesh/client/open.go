package client

import (
	"context"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// OpenTarget asks the daemon to forward a URL or file open request to any
// connected watching front-ends (mako-gui, mako attach, or mako open --listen).
func (c *Client) OpenTarget(ctx context.Context, req *protocol.OpenTarget) (*protocol.OpenTargetResult, error) {
	return request[*protocol.OpenTargetResult](ctx, c, protocol.TypeOpenTarget, req)
}

// WatchOpenTargets subscribes to OpenTargetEvent frames from the daemon until
// ctx ends or the stream breaks. The initial ready ack frame is passed to
// onReady (when non-nil) and regular open events are passed to fn.
func (c *Client) WatchOpenTargets(ctx context.Context, req *protocol.WatchOpenTargets, onReady func(), fn func(*protocol.OpenTargetEvent)) error {
	if req == nil {
		req = &protocol.WatchOpenTargets{}
	}
	return follow(ctx, c, protocol.TypeWatchOpenTargets, req, func(ev *protocol.OpenTargetEvent) {
		if ev.GetReady() {
			if onReady != nil {
				onReady()
			}
			return
		}
		if fn != nil {
			fn(ev)
		}
	})
}
