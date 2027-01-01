package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

// LaunchCapabilities declares Codex's structured startup options.
func (*Agent) LaunchCapabilities() agent.LaunchCapabilities {
	return agent.LaunchCapabilities{
		Yolo:            true,
		YoloFlags:       []string{"--dangerously-bypass-approvals-and-sandbox", "--yolo"},
		PermissionModes: []string{"readOnly", "acceptEdits", "auto"},
		Fast:            true,
	}
}

// NormalizeModelEffort leaves Codex model and effort selections as-is.
func (*Agent) NormalizeModelEffort(model, effort string) (string, string) {
	return model, effort
}

// ConfigureLaunch applies Codex's startup permission, YOLO, and fast-tier flags.
func (a *Agent) ConfigureLaunch(l *agent.Launch, opts agent.LaunchOptions) []string {
	if opts.Yolo {
		a.WithYolo(l)
	} else if opts.Permission != "" {
		a.WithPermission(l, opts.Permission)
	}
	if opts.Fast != nil {
		a.WithFast(l, *opts.Fast)
	}
	return opts.RequestArgs
}

// RunsUnasked implements agent.UnaskedDetector.
func (*Agent) RunsUnasked(l agent.Launch) bool { return appserver.RunsUnasked(l.Command) }

// WithYolo adds the CLI flag that bypasses approvals and sandboxing.
func (*Agent) WithYolo(l *agent.Launch) {
	if slices.Contains(l.Command, "--dangerously-bypass-approvals-and-sandbox") || slices.Contains(l.Command, "--yolo") {
		return
	}
	l.Command = append(l.Command, "--dangerously-bypass-approvals-and-sandbox")
}

// WithPermission applies Codex's startup approval and sandbox flags for mode.
func (*Agent) WithPermission(l *agent.Launch, mode string) {
	switch mode {
	case "readOnly":
		l.Command = append(slices.Clone(l.Command), "-a", "on-request", "-s", "read-only")
	case "acceptEdits":
		l.Command = append(slices.Clone(l.Command), "-a", "on-request", "-s", "workspace-write")
	case "auto":
		l.Command = append(slices.Clone(l.Command), "--approve-for-me")
	}
}

// PrepareOneShot configures Codex for a single non-interactive exec run.
func (*Agent) PrepareOneShot(l *agent.Launch, req agent.OneShotRequest, _, tempDir string) (agent.OneShotPrepared, error) {
	if req.NoTools {
		return agent.OneShotPrepared{}, fmt.Errorf("codex: %w", agent.ErrNoToolsUnsupported)
	}
	ownDir := false
	if tempDir == "" {
		var err error
		tempDir, err = os.MkdirTemp("", "mako-codex-oneshot-*")
		if err != nil {
			return agent.OneShotPrepared{}, err
		}
		ownDir = true
	}
	outPath := filepath.Join(tempDir, "codex-out.txt")
	var schemaPath string
	prompt := req.Prompt
	cmd := append(slices.Clone(l.Command), "exec", "--ephemeral", "--skip-git-repo-check", "-o", outPath)
	if req.Format == "json" {
		if schema := strings.TrimSpace(req.JSONSchema); schema != "" {
			schemaPath = filepath.Join(tempDir, "codex-schema.json")
			if err := os.WriteFile(schemaPath, []byte(schema), 0o600); err != nil {
				if ownDir {
					_ = os.RemoveAll(tempDir)
				}
				return agent.OneShotPrepared{}, err
			}
			cmd = append(cmd, "--output-schema", schemaPath)
		} else {
			prompt = agent.JSONPromptSuffix(prompt, "json", "")
		}
	}
	cmd = append(cmd, "-")
	l.Command = cmd
	cleanup := func() {
		_ = os.Remove(outPath)
		if schemaPath != "" {
			_ = os.Remove(schemaPath)
		}
		if ownDir {
			_ = os.RemoveAll(tempDir)
		}
	}
	return agent.OneShotPrepared{
		Stdin:   prompt,
		Cleanup: cleanup,
		Parse: func(stdout, _ []byte) (string, error) {
			// Read in its folder, which in the workspace sandbox the run
			// could write a link in to a file it may not read.
			raw, err := readIn(tempDir, filepath.Base(outPath))
			text := strings.TrimSpace(string(raw))
			if err != nil || text == "" {
				text = strings.TrimSpace(string(stdout))
			}
			if req.Format == "json" {
				return agent.ExtractJSON(text)
			}
			return text, nil
		},
	}, nil
}

// readIn reads the file name in dir, following no link out of dir.
func readIn(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(name)
}
