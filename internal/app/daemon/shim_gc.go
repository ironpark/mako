package daemon

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

// shimGCPlan holds the retention sets for selective Stage 4 shim artifact GC.
type shimGCPlan struct {
	currentBuildHash string
	keepSessionIDs   map[string]bool
	keepRunKeys      map[string]bool
	keepBuilds       map[string]bool
}

// newShimGCPlan builds a selective GC plan from live session IDs and live or
// quarantined shim metadata records, always preserving currentBuildHash.
func newShimGCPlan(currentBuildHash string, liveIDs []string, live, quarantined []shimwire.Metadata) shimGCPlan {
	plan := shimGCPlan{
		currentBuildHash: currentBuildHash,
		keepSessionIDs:   make(map[string]bool, len(liveIDs)+len(live)+len(quarantined)),
		keepRunKeys:      make(map[string]bool, len(live)+len(quarantined)),
		keepBuilds:       make(map[string]bool, len(live)+len(quarantined)+1),
	}
	for _, id := range liveIDs {
		if id != "" {
			plan.keepSessionIDs[id] = true
		}
	}
	for _, list := range [][]shimwire.Metadata{live, quarantined} {
		for _, meta := range list {
			if meta.SessionID != "" {
				plan.keepSessionIDs[meta.SessionID] = true
			}
			if key, err := shimwire.FileKey(meta.SessionID, meta.RunID); err == nil {
				plan.keepRunKeys[key] = true
			}
			if meta.ShimBuild != "" {
				plan.keepBuilds[meta.ShimBuild] = true
			}
		}
	}
	if currentBuildHash != "" {
		plan.keepBuilds[currentBuildHash] = true
	}
	return plan
}

// run executes the GC plan against runDir.
func (p shimGCPlan) run(runDir string) error {
	return gcShimArtifacts(runDir, p.currentBuildHash, p.keepSessionIDs, p.keepRunKeys, p.keepBuilds)
}

// gcShimArtifacts selectively removes unreferenced per-session configs, token
// files, shim metadata/sockets, and old staged mako-core binaries under runDir
// while preserving live/quarantined entries, currentBuildHash, sidecar.token,
// live daemon sockets, and the run/shims/bin directory itself.
func gcShimArtifacts(runDir, currentBuildHash string, keepSessionIDs, keepRunKeys, keepBuilds map[string]bool) error {
	if runDir == "" {
		return nil
	}
	cleanRun := filepath.Clean(runDir)
	builds := maps.Clone(keepBuilds)
	if builds == nil {
		builds = make(map[string]bool, 1)
	}
	if currentBuildHash != "" {
		builds[currentBuildHash] = true
	}

	var errs []error
	errs = append(errs, gcRunSessionFiles(cleanRun, keepSessionIDs))
	for _, subdir := range []string{hookTokenDir, liveTokenDir, agentTokenDir} {
		errs = append(errs, gcTokenDir(cleanRun, subdir, keepSessionIDs))
	}
	shimsDir := filepath.Join(cleanRun, "shims")
	errs = append(errs, gcShimMetadataDir(shimsDir, keepRunKeys))
	errs = append(errs, gcShimSocketDir(makoenv.ShimSocketDir(cleanRun), keepRunKeys))
	errs = append(errs, gcShimBinDir(filepath.Join(shimsDir, "bin"), builds))
	return errors.Join(errs...)
}

func gcRunSessionFiles(runDir string, keepSessionIDs map[string]bool) error {
	entries, err := os.ReadDir(runDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		sessionID, matched := matchRunSessionArtifact(name)
		if !matched || keepSessionIDs[sessionID] {
			continue
		}
		if err := os.Remove(filepath.Join(runDir, name)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func matchRunSessionArtifact(name string) (string, bool) {
	for _, spec := range []struct {
		prefix string
		suffix string
	}{
		{prefix: "mcp-", suffix: ".json"},
		{prefix: "pi-mcp-", suffix: ".js"},
		{prefix: "codex-", suffix: ".tok"},
	} {
		if id, ok := trimAffix(name, spec.prefix, spec.suffix); ok {
			return id, true
		}
	}
	return "", false
}

func gcShimMetadataDir(shimsDir string, keepRunKeys map[string]bool) error {
	return errors.Join(
		gcKeyedFiles(shimsDir, ".json", keepRunKeys),
		gcKeyedFiles(shimsDir, ".acp-state", keepRunKeys),
	)
}

func gcShimSocketDir(sockDir string, keepRunKeys map[string]bool) error {
	return gcKeyedFiles(sockDir, ".sock", keepRunKeys)
}

func gcKeyedFiles(dir, suffix string, keepKeys map[string]bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		key, ok := trimAffix(e.Name(), "", suffix)
		if !ok || keepKeys[key] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func gcShimBinDir(binDir string, keepBuilds map[string]bool) error {
	entries, err := os.ReadDir(binDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "mako-core-") {
			continue
		}
		buildHash := strings.TrimSuffix(strings.TrimPrefix(name, "mako-core-"), ".exe")
		if buildHash != "" && keepBuilds[buildHash] {
			continue
		}
		if err := os.Remove(filepath.Join(binDir, name)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func trimAffix(name, prefix, suffix string) (string, bool) {
	if len(name) <= len(prefix)+len(suffix) {
		return "", false
	}
	if prefix != "" && !strings.HasPrefix(name, prefix) {
		return "", false
	}
	if suffix != "" && !strings.HasSuffix(name, suffix) {
		return "", false
	}
	return name[len(prefix) : len(name)-len(suffix)], true
}
