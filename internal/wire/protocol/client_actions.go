package protocol

import (
	"fmt"
	"slices"
	"strings"
)

// Envelope body types for connected client listing and opt-in remote actions.
const (
	TypeWatchClientActions        Type = "watch_client_actions"
	TypeClientActionRequest       Type = "client_action_request"
	TypeClientActionReply         Type = "client_action_reply"
	TypeListConnectedClients      Type = "list_connected_clients"
	TypeConnectedClients          Type = "connected_clients"
	TypeTriggerClientAction       Type = "trigger_client_action"
	TypeTriggerClientActionResult Type = "trigger_client_action_result"
	TypeClientActionRegistered    Type = "client_action_registered"
)

// Error codes returned by remote client action RPCs.
const (
	CodeRemoteControlDisabled = "remote_control_disabled"
	CodeNoConnectedClient     = "no_connected_client"
	CodeAmbiguousClient       = "ambiguous_client"
	CodeInvalidClientAction   = "invalid_client_action"
)

// ClientKindDesktop identifies a connected Mako desktop GUI client.
const ClientKindDesktop = "desktop"

// Canonical remote UI actions supported on opt-in desktop clients.
const (
	ClientActionFocusSession = "focus_session"
	ClientActionZoomPane     = "zoom_pane"
	ClientActionUnzoomPane   = "unzoom_pane"
	ClientActionToggleZoom   = "toggle_zoom"
	ClientActionSwitchSpace  = "switch_space"
	ClientActionOpenSettings = "open_settings"
	ClientActionOpenPalette  = "open_palette"
	ClientActionFocusWindow  = "focus_window"
)

var supportedClientActions = []string{
	ClientActionFocusSession,
	ClientActionZoomPane,
	ClientActionUnzoomPane,
	ClientActionToggleZoom,
	ClientActionSwitchSpace,
	ClientActionOpenSettings,
	ClientActionOpenPalette,
	ClientActionFocusWindow,
}

// SupportedClientActions returns the canonical remote client action names.
func SupportedClientActions() []string {
	return slices.Clone(supportedClientActions)
}

// NormalizeClientAction canonicalizes an action token (accepting snake_case or
// kebab-case) to its snake_case protocol name.
func NormalizeClientAction(action string) string {
	s := strings.ToLower(strings.TrimSpace(action))
	return strings.ReplaceAll(s, "-", "_")
}

// ValidateClientAction normalizes action and checks its argument arity against
// the supported remote client actions.
func ValidateClientAction(action string, args []string) (string, error) {
	canon := NormalizeClientAction(action)
	switch canon {
	case ClientActionFocusSession:
		if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
			return "", &CodedError{
				Code:    CodeInvalidClientAction,
				Message: "focus_session requires a <session-id> argument",
			}
		}
	case ClientActionZoomPane, ClientActionUnzoomPane, ClientActionToggleZoom, ClientActionFocusWindow:
		if len(args) > 0 {
			return "", &CodedError{
				Code:    CodeInvalidClientAction,
				Message: fmt.Sprintf("%s takes no arguments", canon),
			}
		}
	case ClientActionSwitchSpace:
		if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
			return "", &CodedError{
				Code:    CodeInvalidClientAction,
				Message: "switch_space requires a <space> argument",
			}
		}
	case ClientActionOpenSettings:
		if len(args) > 1 {
			return "", &CodedError{
				Code:    CodeInvalidClientAction,
				Message: "open_settings takes at most one optional [section] argument",
			}
		}
	case ClientActionOpenPalette:
		if len(args) > 1 {
			return "", &CodedError{
				Code:    CodeInvalidClientAction,
				Message: "open_palette takes at most one optional [query] argument",
			}
		}
	default:
		return "", &CodedError{
			Code:    CodeInvalidClientAction,
			Message: fmt.Sprintf("unsupported client action %q (supported: %s)", action, strings.Join(supportedClientActions, ", ")),
		}
	}
	return canon, nil
}
