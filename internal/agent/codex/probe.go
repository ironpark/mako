package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

const (
	codexProbeTimeout       = 3 * time.Second
	maxCodexConfigHashBytes = 1 << 20 // 1 MiB
)

// ProbeSpecs declares Codex's runtime CLI capability probes.
func (a *Agent) ProbeSpecs() []agent.ProbeSpec {
	return []agent.ProbeSpec{
		{
			ID:          agent.ProbeCodexHooks,
			Description: "Codex CLI `features list` enables `hooks`",
			GateHook:    true,
			CacheKey:    codexHooksCacheKey,
			Run:         probeCodexHooks,
		},
		{
			ID:          agent.ProbeAppServer,
			Description: "Codex CLI supports managed `app-server --listen` and `--remote`",
			Run:         probeCodexAppServer,
		},
	}
}

// codexHooksCacheKey fingerprints Codex's effective config.toml (resolved from
// CODEX_HOME or HOME in req.Env / ambient env) so toggling `codex_hooks` in
// config.toml immediately invalidates cached ProbeCodexHooks results.
func codexHooksCacheKey(req agent.ProbeRequest) string {
	path, err := configFile(req.Env)
	if err != nil || path == "" {
		return "no-config"
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if realPath, err := filepath.EvalSymlinks(path); err == nil {
		path = realPath
	}
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing:" + path
		}
		return "stat-err:" + path + ":" + err.Error()
	}
	var digest string
	if !fi.IsDir() && fi.Size() <= maxCodexConfigHashBytes {
		if f, err := os.Open(path); err == nil {
			h := sha256.New()
			n, copyErr := io.Copy(h, io.LimitReader(f, maxCodexConfigHashBytes+1))
			_ = f.Close()
			if copyErr == nil && n <= maxCodexConfigHashBytes {
				digest = hex.EncodeToString(h.Sum(nil))
			}
		}
	}
	return fmt.Sprintf("file:%s:%d:%d:%s", path, fi.ModTime().UnixNano(), fi.Size(), digest)
}

func probeCodexHooks(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	out := runner.Run(ctx, req.Program, []string{"features", "list"}, codexProbeTimeout, req.Env)
	if out.StartOrTimeout() {
		return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedUnknown, Detail: out.Err.Error()}
	}
	if out.Err != nil {
		if agent.IndicatesUnsupportedCLI(out.Combined()) {
			return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedFalse, Detail: "codex features list unsupported: " + out.Err.Error()}
		}
		return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedUnknown, Detail: "codex features list failed unexpectedly: " + out.Err.Error()}
	}
	listing := out.Stdout
	if strings.TrimSpace(listing) == "" {
		listing = out.Combined()
	}
	if enabled, found := agent.ParseFeatureEnabled(listing, "hooks"); found {
		if enabled {
			return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedTrue, Detail: "hooks feature enabled"}
		}
		return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedFalse, Detail: "hooks feature disabled"}
	}
	return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedFalse, Detail: "hooks feature not listed"}
}

func probeCodexAppServer(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	listenRes := agent.ProbeSubcommandHelp(ctx, runner, req, agent.ProbeAppServer, "app-server", "--listen", false, codexProbeTimeout)
	if listenRes.Status != agent.SupportedTrue {
		return listenRes
	}
	remoteRes := agent.ProbeHelpContains(ctx, runner, req, agent.ProbeAppServer, []string{"--help"}, "--remote", codexProbeTimeout)
	if remoteRes.Status != agent.SupportedTrue {
		return remoteRes
	}
	return agent.ProbeResult{
		ID:     agent.ProbeAppServer,
		Status: agent.SupportedTrue,
		Detail: "app-server --listen and --remote supported",
	}
}
