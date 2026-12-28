package codexbridge

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
)

// A prompt that Codex queues and does not get to, though it idles, is taken
// back and starts a turn, once. It is not where a turn took it unheard, where
// the user stopped a turn meanwhile, or where Codex cannot say.
func TestDeliverPromptStuckInTheQueue(t *testing.T) {
	for name, tt := range map[string]struct {
		deleted any // what queue/delete says, nil for a version without it
		stopped bool
		calls   []string
		began   bool
	}{
		"stuck":              {deleted: true, calls: []string{"thread/queue/add", "thread/queue/delete", "turn/start"}, began: true},
		"taken unheard":      {deleted: false, calls: []string{"thread/queue/add", "thread/queue/delete"}, began: true},
		"stopped meanwhile":  {deleted: true, stopped: true, calls: []string{"thread/queue/add"}},
		"without the delete": {calls: []string{"thread/queue/add", "thread/queue/delete"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var calls []string
			mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
				var p appserver.TurnStartParams
				_ = json.Unmarshal(params, &p)
				result := map[string]any{}
				switch method {
				case "thread/queue/add":
					result["queuedSubmission"] = map[string]any{"id": "q"}
				case "thread/queue/delete":
					result["deleted"] = tt.deleted
				case "turn/start":
					result["turn"] = map[string]any{"id": "turn"}
				default:
					reply(map[string]any{"id": id, "result": result})
					return
				}
				mu.Lock()
				calls = append(calls, method)
				mu.Unlock()
				if method == "thread/queue/delete" && tt.deleted == nil {
					reply(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": "unknown"}})
					return
				}
				reply(map[string]any{"id": id, "result": result})
				if method == "turn/start" {
					reply(map[string]any{"method": "item/started", "params": map[string]any{"threadId": "th", "turnId": "turn", "item": map[string]any{
						"type": "userMessage", "id": "m", "clientId": p.ClientUserMessageID, "content": p.Input,
					}}})
				}
			})
			client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
			if err != nil {
				t.Fatal(err)
			}
			s, err := session.StartHeadless(session.Spec{ID: "prompt", NodeID: "node", Agent: "codex", Project: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			b := NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
			b.SetThread("th", true)
			newTestManager().Attach(s, b)
			defer b.Close()
			if tt.stopped {
				time.AfterFunc(time.Second, func() {
					turn := map[string]any{"threadId": "th", "turn": map[string]any{"id": "other", "status": "interrupted"}}
					mock.sendNotification(t, "turn/started", turn)
					mock.sendNotification(t, "turn/completed", turn)
				})
			}
			began, st, _ := b.DeliverPrompt(context.Background(), "note")
			mu.Lock()
			defer mu.Unlock()
			if began != tt.began || st != bridgehost.DeliveryAccepted || !slices.Equal(calls, tt.calls) {
				t.Fatalf("began %v, status %v, calls %q", began, st, calls)
			}
		})
	}
}
