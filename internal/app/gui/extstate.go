package gui

import (
	"encoding/json"
	"maps"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/config"
)

// extState is the Zed extensions' and the MCP servers': those installed,
// the store's search, and the settings page's. Its fields are the UI
// goroutine's.
type extState struct {
	// Installed are the extensions installed; langGen counts the changes
	// to the languages they give highlighting.
	Installed *ggui.StateValue[[]zed.Extension]
	langGen   int
	Results   *ggui.StateValue[extSearch]
	Busy      *ggui.StateValue[map[string]bool] // extensions being installed
	Err       *ggui.StateValue[string]
	// MCPServers mirrors cfg.ContextServers for the settings page, and
	// MCPInfo is what the extensions say about setting each up.
	MCPServers  *ggui.StateValue[map[string]mcp.Server]
	MCPInfo     *ggui.StateValue[map[string]mcpInfo]
	MCPNote     *ggui.StateValue[string]
	mcpTexts    map[string]*ggui.StateValue[string]
	mcpTextBase map[string]json.RawMessage
}

func newExtState(cfg *config.Config) *extState {
	return &extState{
		Installed:   ggui.State([]zed.Extension(nil)).WithEqual(deepEqual),
		Results:     ggui.State(extSearch{}).WithEqual(deepEqual),
		Busy:        ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		Err:         ggui.State(""),
		MCPServers:  ggui.State(maps.Clone(cfg.ContextServers)).WithEqual(deepEqual),
		MCPInfo:     ggui.State(map[string]mcpInfo(nil)).WithEqual(deepEqual),
		MCPNote:     ggui.State(""),
		mcpTexts:    map[string]*ggui.StateValue[string]{},
		mcpTextBase: map[string]json.RawMessage{},
	}
}
