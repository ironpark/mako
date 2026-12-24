package opencode

import (
	"encoding/json"
	"os"

	"github.com/ironpark/mako/internal/agent"
)

var _ agent.FollowUpKeys = (*Agent)(nil)

// cliConfigEnv is the variable OpenCode reads its terminal's configuration
// from, merged over the user's cli.json.
const cliConfigEnv = "OPENCODE_CLI_CONFIG_CONTENT"

// QueueOnEnter swaps OpenCode's submit and queue keys for this launch.
func (*Agent) QueueOnEnter(l *agent.Launch) error {
	content, ok := l.Env[cliConfigEnv]
	if !ok {
		content = os.Getenv(cliConfigEnv)
	}
	doc := map[string]any{}
	if content != "" {
		if err := json.Unmarshal([]byte(content), &doc); err != nil {
			return err
		}
	}
	keys, _ := doc["keybinds"].(map[string]any)
	if keys == nil {
		keys = map[string]any{}
	}
	if keys["input.submit"] != nil || keys["prompt.queue"] != nil {
		return nil
	}
	keys["input.submit"], keys["prompt.queue"] = "<leader>return", "return"
	doc["keybinds"] = keys
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	l.SetEnv(cliConfigEnv, string(b))
	return nil
}
