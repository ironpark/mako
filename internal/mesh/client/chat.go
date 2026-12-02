package client

import (
	"context"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// ReadChat reads a session's conversation from the daemon as sent on the wire.
// Callers that may talk to an older daemon upgrade the reply with
// transcript.Upgrade before presenting it.
func (c *Client) ReadChat(ctx context.Context, req *protocol.ReadChat) (*protocol.Chat, error) {
	return request[*protocol.Chat](ctx, c, protocol.TypeReadChat, req)
}
