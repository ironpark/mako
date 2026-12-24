package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestLiveFollowUpFollowsTheSettingAndTheChosenMode(t *testing.T) {
	d := meshDaemon(t, "follow-up")
	s, err := session.Start(session.Spec{
		ID: "s", NodeID: d.config().NodeID, Agent: "claude", Project: t.TempDir(),
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 80, Rows: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)

	ask := func(token string, other bool) (int, bool) {
		t.Helper()
		body, _ := json.Marshal(liveFollowUpReq{Session: "s", Token: token, Other: other})
		w := httptest.NewRecorder()
		d.serveLiveFollowUp(w, httptest.NewRequest(http.MethodPost, "/follow-up", bytes.NewReader(body)))
		var resp liveFollowUpResp
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return w.Code, resp.Queue
	}
	if code, _ := ask("forged", false); code != http.StatusForbidden {
		t.Fatalf("a forged token got %d", code)
	}
	token := d.liveToken("s")
	for _, setting := range []string{config.FollowUpSteer, config.FollowUpQueue} {
		if err := d.updateConfigFile(func(c *config.Config) { c.FollowUp = setting }); err != nil {
			t.Fatal(err)
		}
		queues := setting == config.FollowUpQueue
		for _, c := range []struct {
			name        string
			chosen      agent.SubmitMode
			other, want bool
		}{
			{"Enter", agent.SubmitDefault, false, queues},
			{"the other key", agent.SubmitDefault, true, !queues},
			{"Queue in the composer", agent.SubmitQueue, true, true},
			{"Steer in the composer", agent.SubmitSteer, false, false},
		} {
			if c.chosen != agent.SubmitDefault {
				d.followUps.choose("s", c.chosen)
			}
			if code, got := ask(token, c.other); code != http.StatusOK || got != c.want {
				t.Errorf("%s, %s: queue = %v (%d), want %v", setting, c.name, got, code, c.want)
			}
		}
	}

	d.followUps.chosen["s"] = chosenFollowUp{agent.SubmitSteer, time.Now().Add(-2 * followUpModeTTL)}
	if _, got := ask(token, false); !got {
		t.Error("a mode chosen long ago still applied")
	}
}
