package client

import (
	"context"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// ListCustomActions lists the custom actions declared in a node's actions.js.
func (c *Client) ListCustomActions(ctx context.Context, req *protocol.ListCustomActions) (*protocol.CustomActions, error) {
	if req == nil {
		req = &protocol.ListCustomActions{}
	}
	return request[*protocol.CustomActions](ctx, c, protocol.TypeListCustomActions, req)
}

// RunCustomAction executes a custom action on a node and returns its result.
func (c *Client) RunCustomAction(ctx context.Context, req *protocol.RunCustomAction) (*protocol.CustomActionResult, error) {
	return request[*protocol.CustomActionResult](ctx, c, protocol.TypeRunCustomAction, req)
}

// WatchActionPrompts subscribes to interactive mako.input / mako.pick prompts
// across the target node (or across the trusted mesh when req.NodeId is empty).
func (c *Client) WatchActionPrompts(ctx context.Context, req *protocol.WatchActionPrompts, fn func(*protocol.ActionPromptEvent)) error {
	if req == nil {
		req = &protocol.WatchActionPrompts{}
	}
	return follow(ctx, c, protocol.TypeWatchActionPrompts, req, fn)
}

// AnswerActionPrompt submits a user's answer or cancellation for an active
// custom-action prompt. The first device to answer wins.
func (c *Client) AnswerActionPrompt(ctx context.Context, req *protocol.AnswerActionPrompt) (*protocol.AnswerActionPromptResult, error) {
	return request[*protocol.AnswerActionPromptResult](ctx, c, protocol.TypeAnswerActionPrompt, req)
}
