package client

import (
	"context"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Plugins lists the daemon's plugins; see protocol.ListPlugins.
func (c *Client) Plugins(ctx context.Context) (*protocol.Plugins, error) {
	return request[*protocol.Plugins](ctx, c, protocol.TypeListPlugins, &protocol.ListPlugins{})
}

// InspectPlugin returns a snapshot of the local plugin's state and activity.
func (c *Client) InspectPlugin(ctx context.Context, id string) (*protocol.PluginInspection, error) {
	return request[*protocol.PluginInspection](ctx, c, protocol.TypeInspectPlugin, &protocol.InspectPluginRequest{PluginId: id})
}

// PluginAction acts on a plugin for the user: allows what it asks for,
// runs a command, sets a setting, ...; see protocol.PluginAction.
func (c *Client) PluginAction(ctx context.Context, req *protocol.PluginAction) (*protocol.PluginDone, error) {
	return request[*protocol.PluginDone](ctx, c, protocol.TypePluginAction, req)
}

// BlockEvent tells a plugin of the user acting on a node of its block.
func (c *Client) BlockEvent(ctx context.Context, req *protocol.BlockEvent) (*protocol.PluginDone, error) {
	return request[*protocol.PluginDone](ctx, c, protocol.TypeBlockEvent, req)
}

// WatchBlock follows a plugin's block in the global scope, calling fn with
// each update until ctx ends or the stream does; see protocol.WatchBlock.
func (c *Client) WatchBlock(ctx context.Context, block string, fn func(*protocol.BlockUpdate)) error {
	return c.WatchBlockScoped(ctx, block, "", fn)
}

// WatchBlockScoped follows a plugin's block in the given canonical scope
// ("" for global, "space:<id>", "project:<id>", or "session:<id>"), calling fn
// with each update until ctx ends or the stream does; see protocol.WatchBlock.
func (c *Client) WatchBlockScoped(ctx context.Context, block, scope string, fn func(*protocol.BlockUpdate)) error {
	return c.WatchBlockWithLocale(ctx, block, scope, "", fn)
}

// WatchBlockWithLocale follows a plugin's block in the given canonical scope
// and optional BCP-47 locale (empty defaults to "en"), calling fn with each
// update until ctx ends or the stream does; see protocol.WatchBlock.
func (c *Client) WatchBlockWithLocale(ctx context.Context, block, scope, locale string, fn func(*protocol.BlockUpdate)) error {
	return c.WatchBlockView(ctx, block, scope, locale, false, fn)
}

// WatchBlockView follows a plugin's block in the given canonical scope,
// optional BCP-47 locale (empty defaults to "en"), and standalone view flag,
// calling fn with each update until ctx ends or the stream does; see protocol.WatchBlock.
func (c *Client) WatchBlockView(ctx context.Context, block, scope, locale string, standalone bool, fn func(*protocol.BlockUpdate)) error {
	return c.WatchBlockRequest(ctx, &protocol.WatchBlock{Block: block, Scope: scope, Locale: locale, Standalone: standalone}, fn)
}

// WatchBlockRequest follows a plugin's block using an explicit WatchBlock
// request (supporting custom tab instance keys and params, revision 49).
func (c *Client) WatchBlockRequest(ctx context.Context, req *protocol.WatchBlock, fn func(*protocol.BlockUpdate)) error {
	return follow(ctx, c, protocol.TypeWatchBlock, req, fn)
}

// AgentBlocks lists the blocks the daemon's agents show; see
// protocol.ListAgentBlocks.
func (c *Client) AgentBlocks(ctx context.Context) (*protocol.AgentBlocks, error) {
	return request[*protocol.AgentBlocks](ctx, c, protocol.TypeListAgentBlocks, &protocol.ListAgentBlocks{})
}

// JSCache reports the daemon's compiled JS cache size after optionally clearing it.
func (c *Client) JSCache(ctx context.Context, clear bool) (*protocol.JSCacheResult, error) {
	return request[*protocol.JSCacheResult](ctx, c, protocol.TypeJSCacheRequest, &protocol.JSCacheRequest{Clear: clear})
}
