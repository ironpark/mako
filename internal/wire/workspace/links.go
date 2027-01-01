package workspace

import (
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents of two projects message each other, and those of one start agents
// in another, once the user allows it: the one apart from the other. What they
// allow for good is of the pair, whichever agent asked, and so is kept here,
// for every node that shares the workspace.

// messageLinkPrefix starts the key of a pair of projects whose agents may
// message each other.
const messageLinkPrefix = "message\x00"

// MessageLink is the key of agent_links for the projects a and b, the same in
// either order.
func MessageLink(a, b string) string {
	return messageLinkPrefix + min(a, b) + "\x00" + max(a, b)
}

// startLinkPrefix starts the key of a pair of projects of which the agents of
// the first may start agents in the second.
const startLinkPrefix = "start\x00"

// StartLink is the key of agent_links for agents of from starting agents in to.
func StartLink(from, to string) string { return startLinkPrefix + from + "\x00" + to }

// IsLink reports whether key is one of agent_links that this build makes.
func IsLink(key string) bool {
	pair, message := strings.CutPrefix(key, messageLinkPrefix)
	if !message {
		var start bool
		if pair, start = strings.CutPrefix(key, startLinkPrefix); !start {
			return false
		}
	}
	a, b, _ := strings.Cut(pair, "\x00")
	return a != "" && b != "" && a != b && !strings.Contains(b, "\x00") && (!message || a < b)
}

// MessageLinks are the pairs of projects whose agents may message each other,
// in order.
func MessageLinks(st *protocol.WorkspaceState) [][2]string {
	return links(st, messageLinkPrefix)
}

// StartLinks are the pairs of projects of which the agents of the first may
// start agents in the second, in order.
func StartLinks(st *protocol.WorkspaceState) [][2]string {
	return links(st, startLinkPrefix)
}

// links are the pairs st holds by keys that start with prefix.
func links(st *protocol.WorkspaceState, prefix string) [][2]string {
	var out [][2]string
	keys := Members(st.GetAgentLinks())
	slices.Sort(keys)
	for _, k := range keys {
		pair, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue // of another kind, or one a later build knows
		}
		if a, b, ok := strings.Cut(pair, "\x00"); ok && IsLink(k) {
			out = append(out, [2]string{a, b})
		}
	}
	return out
}

// MayMessage reports whether the agents of projects a and b may message each
// other for good.
func MayMessage(st *protocol.WorkspaceState, a, b string) bool { return HasLink(st, MessageLink(a, b)) }

// HasLink reports whether the user allows for good what key names.
func HasLink(st *protocol.WorkspaceState, key string) bool {
	e, ok := st.GetAgentLinks()[key]
	return ok && len(Members(map[string]*protocol.ElementMeta{key: e})) > 0
}
