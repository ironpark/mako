package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

const deliverTimeout = 10 * time.Second

var _ agent.SidecarDeliverer = (*Agent)(nil)

var sidecarMu sync.Mutex

// DeliverMessage pushes a message natively into an active agy conversation via
// `agy agentapi send-message`, waking the conversation reactively without
// typing into its PTY.
func (*Agent) DeliverMessage(ctx context.Context, conversationID, title, text string, env map[string]string) error {
	if strings.TrimSpace(conversationID) == "" {
		return errors.New("agy: missing conversation ID")
	}
	bin := resolveAgentAPI(env)
	var args []string
	if filepath.Base(bin) == "agentapi" {
		args = append(args, "send-message")
	} else {
		args = append(args, "agentapi", "send-message")
	}
	if title != "" {
		args = append(args, "--title="+title)
	}
	args = append(args, conversationID, text)

	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	tctx, cancel := context.WithTimeout(ctx, deliverTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, args...)
	if len(env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), env)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := safeexec.Start(cmd); err != nil {
		return fmt.Errorf("agy agentapi send-message: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(out.String())
		// Once the child process started, a timeout or cancellation means
		// agentapi may already have accepted the message before it was killed.
		if tctx.Err() != nil {
			if msg != "" {
				return fmt.Errorf("agy agentapi send-message: %w: %w: %s", agent.ErrDeliveryUncertain, tctx.Err(), msg)
			}
			return fmt.Errorf("agy agentapi send-message: %w: %w", agent.ErrDeliveryUncertain, tctx.Err())
		}
		if msg != "" {
			return fmt.Errorf("agy agentapi send-message: %w: %s", err, msg)
		}
		return fmt.Errorf("agy agentapi send-message: %w", err)
	}
	return nil
}

func resolveAgentAPI(env map[string]string) string {
	home := env["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		wrapper := filepath.Join(home, ".gemini", "antigravity-cli", "bin", "agentapi")
		if fi, err := os.Stat(wrapper); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return wrapper
		}
	}
	if p, err := agent.Find("agy"); err == nil {
		return p
	}
	return "agy"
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
