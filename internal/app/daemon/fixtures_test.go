package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func writeAgyTurnLine(step int, role, text, meta string) string {
	switch role {
	case "user":
		content := "<USER_REQUEST>\n" + text + "\n</USER_REQUEST>"
		if meta != "" {
			content += "\n<ADDITIONAL_METADATA>\n" + meta + "\n</ADDITIONAL_METADATA>"
		}
		b, _ := json.Marshal(map[string]any{
			"step_index": step,
			"source":     "USER_EXPLICIT",
			"type":       "USER_INPUT",
			"status":     "DONE",
			"created_at": time.Date(2026, 12, 7, 1, step, 0, 0, time.UTC).Format(time.RFC3339),
			"content":    content,
		})
		return string(b) + "\n"
	default:
		b, _ := json.Marshal(map[string]any{
			"step_index": step,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": time.Date(2026, 12, 7, 1, step, 0, 0, time.UTC).Format(time.RFC3339),
			"content":    text,
		})
		return string(b) + "\n"
	}
}

func waitForEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), "__ENV_DONE__") {
			out := map[string]string{}
			for line := range strings.Lines(string(data)) {
				line = strings.TrimRight(line, "\r\n")
				if line == "__ENV_DONE__" {
					break
				}
				if k, v, ok := strings.Cut(line, "="); ok {
					out[k] = v
				}
			}
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, _ := os.ReadFile(path)
	t.Fatalf("timed out waiting for env capture at %s (got %q)", path, string(data))
	return nil
}

func suggestionBlock(blocks []*protocol.LiveBlock) string {
	for _, b := range blocks {
		if b.GetKind() == protocol.LiveKindSuggestion {
			return b.GetText()
		}
	}
	return ""
}

func gatedACPAgentSpec(gateDir string) (agentspec.Agent, map[string]string, string, string) {
	ready := filepath.Join(gateDir, "ready")
	release := filepath.Join(gateDir, "release")
	env := map[string]string{
		"MAKO_TEST_ACP_INIT_READY":   ready,
		"MAKO_TEST_ACP_INIT_RELEASE": release,
	}
	a := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Command:  []string{os.Args[0]},
		Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
		ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
	}
	return a, env, ready, release
}
