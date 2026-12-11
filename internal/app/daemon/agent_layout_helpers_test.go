package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// layoutDaemon is a daemon with an agent session whose MCP server the
// test calls, a workspace, and a window watching, until the test closes
// it. keep, sent to, times out a change waiting to be kept.
type layoutDaemon struct {
	d      *Daemon
	s      *session.Session
	cs     *sdk.ClientSession
	keep   chan time.Time
	window func() // closes the window
}

func newLayoutDaemon(t *testing.T) *layoutDaemon {
	t.Helper()
	d, s := projectMCPDaemon(t)
	d.workspace.load(d.dir, "node")
	d.layouts.load(d.dir)
	l := &layoutDaemon{d: d, s: s, cs: projectMCPClient(t, d, s), keep: make(chan time.Time, 1)}
	d.layouts.after = func(wait time.Duration) <-chan time.Time {
		if wait == layoutKeepFor {
			return l.keep
		}
		return nil // the test answers, or nothing does
	}
	l.window = d.layouts.hold()
	return l
}

// call calls a tool and returns its structured result, or the error it
// gave.
func (l *layoutDaemon) call(t *testing.T, name string, args any) (map[string]any, string) {
	t.Helper()
	result, err := l.cs.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if result.IsError {
		var text []string
		for _, c := range result.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				text = append(text, tc.Text)
			}
		}
		return nil, strings.Join(text, " ")
	}
	data, _ := json.Marshal(result.StructuredContent)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out, ""
}

// callLater calls a tool in the background, the result to come on the
// channel it returns.
func (l *layoutDaemon) callLater(t *testing.T, name string, args any) <-chan [2]any {
	done := make(chan [2]any, 1)
	go func() {
		result, err := l.cs.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			done <- [2]any{nil, err.Error()}
			return
		}
		if result.IsError {
			text := ""
			for _, c := range result.Content {
				if tc, ok := c.(*sdk.TextContent); ok {
					text += tc.Text
				}
			}
			done <- [2]any{nil, text}
			return
		}
		data, _ := json.Marshal(result.StructuredContent)
		var out map[string]any
		_ = json.Unmarshal(data, &out)
		done <- [2]any{out, ""}
	}()
	return done
}

// waitStage waits for the change staged to be in phase.
func (l *layoutDaemon) waitStage(t *testing.T, phase string) *protocol.LayoutStage {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := l.d.layouts.current(); st.GetPhase() == phase {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no change staged in phase %s; %v", phase, l.d.layouts.current())
	return nil
}

func result(t *testing.T, done <-chan [2]any) (map[string]any, string) {
	t.Helper()
	select {
	case r := <-done:
		out, _ := r[0].(map[string]any)
		return out, r[1].(string)
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not return")
		return nil, ""
	}
}

// committed is the document of the name in the workspace, and in what the
// peers are sent.
func (l *layoutDaemon) committed(name string) (state, shared []byte) {
	state = workspace.WindowLayout(l.d.workspace.get(false).GetState(), name).GetDoc()
	shared = workspace.WindowLayout(l.d.workspace.shared().GetState(), name).GetDoc()
	return state, shared
}
