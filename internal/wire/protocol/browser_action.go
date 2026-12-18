package protocol

// ClientActionBrowser is an internal client action dispatched over the
// WatchClientActions stream exclusively by daemon-side browser_* MCP tools
// with server-verified session_id and origin_node metadata. It is intentionally
// excluded from SupportedClientActions() so trigger_client_action cannot invoke
// it directly with spoofed session metadata.
const ClientActionBrowser = "browser_action"

// BrowserActionRequest is JSON-encoded as Args[0] of a ClientActionBrowser request.
type BrowserActionRequest struct {
	Op            string `json:"op"`                       // tabs, navigate, snapshot, click, type, press_key, evaluate, screenshot, console_messages
	SessionID     string `json:"session_id"`               // server-verified owning agent session ID
	OriginNode    string `json:"origin_node"`              // server-verified node ID where the agent runs
	TabID         string `json:"tab_id,omitempty"`         // optional target browser tab ID (web\x00...)
	Action        string `json:"action,omitempty"`         // sub-action (tabs: list/open/select/close; navigate: goto/back/forward/reload)
	URL           string `json:"url,omitempty"`            // target URL for navigate / tabs(open)
	Ref           string `json:"ref,omitempty"`            // element ref from browser_snapshot (e.g. "e14")
	Selector      string `json:"selector,omitempty"`       // optional CSS selector fallback
	Text          string `json:"text,omitempty"`           // text to type
	Key           string `json:"key,omitempty"`            // key name for press_key (e.g. "Enter", "Escape", "Tab")
	Script        string `json:"script,omitempty"`         // JS source for evaluate
	Clear         bool   `json:"clear,omitempty"`          // clear field before typing or clear console buffer
	Submit        bool   `json:"submit,omitempty"`         // submit form / press Enter after typing
	Level         string `json:"level,omitempty"`          // console filter: "", "all", "error", "warn", "info", "log"
	MaxElements   int    `json:"max_elements,omitempty"`   // max interactive/semantic nodes in snapshot
	AllowExternal bool   `json:"allow_external,omitempty"` // allow external http(s) egress for explicit navigation
}

// BrowserTabSummary describes one agent-owned browser tab.
type BrowserTabSummary struct {
	TabID      string `json:"tab_id"`
	URL        string `json:"url"`
	Title      string `json:"title,omitempty"`
	OriginNode string `json:"origin_node,omitempty"`
	Loading    bool   `json:"loading,omitempty"`
	Active     bool   `json:"active,omitempty"`
}

// BrowserConsoleEntry is one captured console message or page error.
type BrowserConsoleEntry struct {
	Level     string `json:"level"`
	Text      string `json:"text"`
	Timestamp int64  `json:"timestamp,omitempty"`
}

// BrowserActionResponse is JSON-encoded into ClientActionReply.Message.
type BrowserActionResponse struct {
	TabID       string                `json:"tab_id,omitempty"`
	URL         string                `json:"url,omitempty"`
	Title       string                `json:"title,omitempty"`
	Loading     bool                  `json:"loading,omitempty"`
	Tabs        []BrowserTabSummary   `json:"tabs,omitempty"`
	Snapshot    string                `json:"snapshot,omitempty"`
	Result      string                `json:"result,omitempty"`       // JSON-encoded evaluation result or action summary
	ImageBase64 string                `json:"image_base64,omitempty"` // PNG screenshot bytes (base64)
	Width       int                   `json:"width,omitempty"`
	Height      int                   `json:"height,omitempty"`
	Messages    []BrowserConsoleEntry `json:"messages,omitempty"`
	Note        string                `json:"note,omitempty"`
}
