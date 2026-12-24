package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/dev/mcp"
)

var _ agent.FollowUpKeys = (*Agent)(nil)

// cliConfigEnv is the variable OpenCode reads its terminal's configuration
// from, merged over the user's cli.json.
const cliConfigEnv = "OPENCODE_CLI_CONFIG_CONTENT"

// configPlace is where OpenCode keeps its terminal's configuration.
var configPlace = agent.Place{RootEnv: "XDG_CONFIG_HOME", HomeDir: ".config"}

// submitKeybinds are the names of the submit and queue keys, those of
// cli.json first and then those of the tui.json it is made from.
var submitKeybinds = []string{"input.submit", "prompt.queue", "input_submit", "prompt_queue"}

func bindsSubmit(keys map[string]any) bool {
	for _, name := range submitKeybinds {
		if keys[name] != nil {
			return true
		}
	}
	return false
}

// userBindsSubmit reports whether the user's configuration, which the
// variable would override, binds the submit or queue key. OpenCode reads
// tui.json only while there is no cli.json.
func userBindsSubmit(l *agent.Launch) (bool, error) {
	env := map[string]string{}
	for _, k := range []string{"HOME", configPlace.RootEnv} {
		env[k] = os.Getenv(k)
	}
	maps.Copy(env, l.Env)
	for _, name := range []string{"cli.json", "tui.json"} {
		path := filepath.Join(configPlace.Root(env), "opencode", name)
		text, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		raw, err := mcp.ParseSettings(string(text)) // JSON with comments
		if err != nil {
			return false, fmt.Errorf("%s: %w", path, err)
		}
		var doc struct {
			Keybinds map[string]any `json:"keybinds"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &doc); err != nil {
				return false, fmt.Errorf("%s: %w", path, err)
			}
		}
		return bindsSubmit(doc.Keybinds), nil
	}
	return false, nil
}

// WithFollowUp has Enter queue by swapping OpenCode's submit and queue
// keys for this launch; it steers as it is.
func (*Agent) WithFollowUp(l *agent.Launch, mode agent.SubmitMode) error {
	if mode != agent.SubmitQueue {
		return nil
	}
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
	if bindsSubmit(keys) {
		return nil
	}
	if bound, err := userBindsSubmit(l); err != nil || bound {
		return err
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
