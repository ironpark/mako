package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/sys/homefs"
)

var _ agent.MessageDeliverer = (*Agent)(nil)

var sidecarMu sync.Mutex

// DeliverMessage pushes a message natively into an active agy conversation via
// verified `agentapi` delivery, only returning nil when the target language
// server is confirmed to host and accept/wake the conversation.
func (*Agent) DeliverMessage(ctx context.Context, conversationID, title, text string, env map[string]string) error {
	var targetHome string
	if env != nil {
		targetHome = env["HOME"]
	}
	err := helper.DeliverAgyMessage(ctx, helper.AgyDeliverOptions{
		ConversationID:    conversationID,
		Title:             title,
		Text:              text,
		TargetHome:        targetHome,
		Env:               env,
		InheritProcessEnv: false,
	})
	if err == nil {
		return nil
	}
	if errors.Is(err, helper.ErrSidecarDeliveryUnsupported) {
		return fmt.Errorf("%w: %w", agent.ErrDeliveryUnsupported, err)
	}
	if errors.Is(err, helper.ErrSidecarDeliveryUncertain) {
		return fmt.Errorf("%w: %w", agent.ErrDeliveryUncertain, err)
	}
	return err
}

// sidecarFile is Mako's managed agy sidecar manifest path, honoring HOME in env.
func sidecarFile(env map[string]string) (string, error) {
	if home := env["HOME"]; home != "" {
		return filepath.Join(home, ".gemini", "config", "sidecars", "mako-bridge", "sidecar.json"), nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "config", "sidecars", "mako-bridge", "sidecar.json"), err
}

// EnsureSidecar implements agent.SidecarInstaller for agy.
func (*Agent) EnsureSidecar(env map[string]string, binary string, args []string) error {
	return EnsureSidecar(env, binary, args)
}

// RefreshSidecar implements agent.SidecarInstaller for agy.
func (*Agent) RefreshSidecar(env map[string]string, binary string, args []string) error {
	return RefreshSidecar(env, binary, args)
}

// EnsureSidecar writes Mako's sidecar.json manifest under agy's sidecars
// directory so Antigravity's sidecar supervisor can run Mako's native
// message/event bridge alongside agy sessions.
func EnsureSidecar(env map[string]string, command string, args []string) error {
	return writeSidecar(env, command, args, true)
}

// RefreshSidecar rewrites Mako's sidecar manifest to command and args when
// one is installed, and installs none: the supervisor runs what it names,
// ever again, so one a previous release wrote must not outlive it.
func RefreshSidecar(env map[string]string, command string, args []string) error {
	return writeSidecar(env, command, args, false)
}

func writeSidecar(env map[string]string, command string, args []string, install bool) error {
	if command == "" {
		return nil
	}
	path, err := sidecarFile(env)
	if err != nil {
		return err
	}
	sidecarMu.Lock()
	defer sidecarMu.Unlock()

	doc := map[string]any{
		"display_name":   "Mako Agent Bridge",
		"description":    "Bridges Mako multi-agent messages and notifications directly into Antigravity conversations via agentapi.",
		"command":        command,
		"args":           args,
		"restart_policy": "always",
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	configDir := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	existing, err := homefs.ReadFile(path)
	switch {
	case err == nil:
		var was bytes.Buffer
		if json.Compact(&was, bytes.TrimPrefix(existing, []byte("\xef\xbb\xbf"))) == nil && bytes.Equal(was.Bytes(), encoded) {
			if !install {
				return nil
			}
			return enableSidecarConfig(configDir, "mako-bridge")
		}
	case !install:
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	pretty, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := homefs.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := homefs.Write(path, append(pretty, '\n')); err != nil {
		return err
	}
	if !install {
		return nil
	}
	return enableSidecarConfig(configDir, "mako-bridge")
}

// enableSidecarConfig ensures ~/.gemini/config/config.json enables sidecarID
// unless the user already configured an entry for it.
func enableSidecarConfig(configDir, sidecarID string) error {
	path := filepath.Join(configDir, "config.json")
	doc := map[string]any{}
	if existing, err := homefs.ReadFile(path); err == nil {
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(existing, []byte("\xef\xbb\xbf")))
		if len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				return nil // leave user's malformed config untouched
			}
		}
	}
	sidecars, ok := doc["sidecars"].(map[string]any)
	if !ok || sidecars == nil {
		sidecars = map[string]any{}
		doc["sidecars"] = sidecars
	}
	if _, exists := sidecars[sidecarID]; exists {
		return nil
	}
	sidecars[sidecarID] = map[string]any{"enabled": true}
	pretty, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return homefs.Write(path, append(pretty, '\n'))
}
