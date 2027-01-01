package workspace

import (
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents of two projects message each other once the user allows it. What
// they allow for good is of the pair, whichever agent asked, and so is kept
// here, for every node that shares the workspace.

// messageLinkPrefix starts the key of a pair of projects whose agents may
// message each other.
const messageLinkPrefix = "message\x00"

// MessageLink is the key of agent_links for the projects a and b, the same in
// either order.
func MessageLink(a, b string) string {
	return messageLinkPrefix + min(a, b) + "\x00" + max(a, b)
}

// IsLink reports whether key is one of agent_links that this build makes.
func IsLink(key string) bool {
	pair, ok := strings.CutPrefix(key, messageLinkPrefix)
	a, b, two := strings.Cut(pair, "\x00")
	return ok && two && a != "" && a < b && !strings.Contains(b, "\x00")
}

// MessageLinks are the pairs of projects whose agents may message each other,
// in order.
func MessageLinks(st *protocol.WorkspaceState) [][2]string {
	var out [][2]string
	keys := Members(st.GetAgentLinks())
	slices.Sort(keys)
	for _, key := range keys {
		pair, ok := strings.CutPrefix(key, messageLinkPrefix)
		if !ok {
			continue // of a kind a later build knows
		}
		if a, b, ok := strings.Cut(pair, "\x00"); ok && key == MessageLink(a, b) {
			out = append(out, [2]string{a, b})
		}
	}
	return out
}

// MayMessage reports whether the agents of projects a and b may message each
// other for good.
func MayMessage(st *protocol.WorkspaceState, a, b string) bool {
	key := MessageLink(a, b)
	e, ok := st.GetAgentLinks()[key]
	return ok && len(Members(map[string]*protocol.ElementMeta{key: e})) > 0
}
