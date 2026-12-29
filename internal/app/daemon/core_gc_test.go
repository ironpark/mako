package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/corewire"
)

func mustFileKey(t *testing.T, sessionID, runID string) string {
	t.Helper()
	key, err := corewire.FileKey(sessionID, runID)
	if err != nil {
		t.Fatalf("FileKey(%q, %q): %v", sessionID, runID, err)
	}
	return key
}

func mustWriteTestFile(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("x"), mode); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected %s to remain, got err: %v", path, err)
	}
}

func assertRemoved(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected %s to be removed, got err: %v", path, err)
	}
}

func TestCoreGCPlanSelectiveCleanup(t *testing.T) {
	runDir, err := os.MkdirTemp("/tmp", "mako-gc-short-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	liveID := "sess-live"
	quarantinedID := "sess-quarantined"
	deadID := "sess-dead"

	liveKey := mustFileKey(t, liveID, "1111111111111111")
	quarantinedKey := mustFileKey(t, quarantinedID, "2222222222222222")
	deadKey := mustFileKey(t, deadID, "3333333333333333")
	orphanSockKey := mustFileKey(t, "sess-orphan", "4444444444444444")

	const (
		currentHash     = "currenthash1"
		liveOldHash     = "liveoldhash2"
		quarantinedHash = "quarantineh3"
		deadHash        = "deadhash0004"
	)

	// Per-session artifacts directly under runDir.
	keptRunFiles := []string{
		filepath.Join(runDir, "mcp-"+liveID+".json"),
		filepath.Join(runDir, "mcp-"+quarantinedID+".json"),
		filepath.Join(runDir, "pi-mcp-"+liveID+".js"),
		filepath.Join(runDir, "pi-mcp-"+quarantinedID+".js"),
		filepath.Join(runDir, "codex-"+liveID+".tok"),
		filepath.Join(runDir, "codex-"+quarantinedID+".tok"),
		// Non-session / daemon control files must never be removed.
		filepath.Join(runDir, "daemon.sock"),
		filepath.Join(runDir, "hooks.sock"),
		filepath.Join(runDir, "live.sock"),
		filepath.Join(runDir, "agents.sock"),
		filepath.Join(runDir, agentCLISock),
		filepath.Join(runDir, "mcp.json"),
		filepath.Join(runDir, "pi-mcp.js"),
		filepath.Join(runDir, "codex-.tok"),
		filepath.Join(runDir, "codex-"+deadID+".sock"),
		filepath.Join(runDir, "opencode-mako-0a1b2c.js"),
	}
	removedRunFiles := []string{
		filepath.Join(runDir, "mcp-"+deadID+".json"),
		filepath.Join(runDir, "pi-mcp-"+deadID+".js"),
		filepath.Join(runDir, "codex-"+deadID+".tok"),
		filepath.Join(runDir, legacySidecarToken),
	}
	for _, p := range append(keptRunFiles, removedRunFiles...) {
		mustWriteTestFile(t, p, 0o600)
	}

	// Token directories: hook-tokens, live-tokens, agent-tokens.
	var keptTokens, removedTokens []string
	for _, tokenFn := range []func(string, string) string{hookTokenFile, liveTokenFile, agentTokenFile} {
		keptTokens = append(keptTokens, tokenFn(runDir, liveID), tokenFn(runDir, quarantinedID))
		removedTokens = append(removedTokens, tokenFn(runDir, deadID))
	}
	for _, p := range append(keptTokens, removedTokens...) {
		mustWriteTestFile(t, p, 0o600)
	}

	// Per-session instructions directories: run/instructions/<id>/.
	keptInstFiles := []string{
		filepath.Join(runDir, "instructions", liveID, "instructions.md"),
		filepath.Join(runDir, "instructions", liveID, sessionNativeMarkerFile),
		filepath.Join(runDir, "instructions", quarantinedID, sessionNativeMarkerFile),
	}
	removedInstDirs := []string{
		filepath.Join(runDir, "instructions", deadID),
	}
	for _, p := range keptInstFiles {
		mustWriteTestFile(t, p, 0o600)
	}
	mustWriteTestFile(t, filepath.Join(runDir, "instructions", deadID, "instructions.md"), 0o600)
	mustWriteTestFile(t, filepath.Join(runDir, "instructions", deadID, sessionNativeMarkerFile), 0o600)

	// Core metadata & sockets.
	coresDir := filepath.Join(runDir, "cores")
	sockDir := makoenv.CoreSocketDir(runDir)
	if sockDir != coresDir {
		t.Fatalf("expected non-fallback CoreSocketDir %q, got %q", coresDir, sockDir)
	}
	keptCoreFiles := []string{
		filepath.Join(coresDir, liveKey+".json"),
		filepath.Join(coresDir, quarantinedKey+".json"),
		filepath.Join(coresDir, liveKey+".acp-state"),
		filepath.Join(coresDir, quarantinedKey+".acp-state"),
		filepath.Join(sockDir, liveKey+".sock"),
		filepath.Join(sockDir, quarantinedKey+".sock"),
	}
	removedCoreFiles := []string{
		filepath.Join(coresDir, deadKey+".json"),
		filepath.Join(coresDir, deadKey+".acp-state"),
		filepath.Join(coresDir, orphanSockKey+".acp-state"),
		filepath.Join(sockDir, deadKey+".sock"),
		filepath.Join(sockDir, orphanSockKey+".sock"),
	}
	for _, p := range append(keptCoreFiles, removedCoreFiles...) {
		mustWriteTestFile(t, p, 0o600)
	}

	// Staged binaries (including Windows .exe variants).
	binDir := filepath.Join(coresDir, "bin")
	keptBins := []string{
		filepath.Join(binDir, "mako-core-"+currentHash),
		filepath.Join(binDir, "mako-core-"+currentHash+".exe"),
		filepath.Join(binDir, "mako-core-"+liveOldHash),
		filepath.Join(binDir, "mako-core-"+quarantinedHash),
		filepath.Join(binDir, "mako-core-"+quarantinedHash+".exe"),
	}
	removedBins := []string{
		filepath.Join(binDir, "mako-core-"+deadHash),
		filepath.Join(binDir, "mako-core-"+deadHash+".exe"),
		filepath.Join(binDir, "mako-core-"),
		filepath.Join(binDir, "mako-core-.exe"),
	}
	for _, p := range append(keptBins, removedBins...) {
		mustWriteTestFile(t, p, 0o700)
	}

	liveMetas := []corewire.Metadata{{
		SessionID: liveID,
		RunID:     "1111111111111111",
		CoreBuild: liveOldHash,
	}}
	quarantinedMetas := []corewire.Metadata{{
		SessionID: quarantinedID,
		RunID:     "2222222222222222",
		CoreBuild: quarantinedHash,
	}}

	plan := newCoreGCPlan(currentHash, []string{liveID}, liveMetas, quarantinedMetas)
	if err := plan.run(runDir); err != nil {
		t.Fatalf("plan.run: %v", err)
	}

	for _, p := range append(append(keptRunFiles, keptTokens...), append(append(keptCoreFiles, keptBins...), keptInstFiles...)...) {
		assertExists(t, p)
	}
	assertExists(t, binDir)
	for _, subdir := range []string{hookTokenDir, liveTokenDir, agentTokenDir} {
		assertExists(t, filepath.Join(runDir, subdir))
	}
	for _, p := range append(append(removedRunFiles, removedTokens...), append(append(removedCoreFiles, removedBins...), removedInstDirs...)...) {
		assertRemoved(t, p)
	}
}

func TestCoreGCPreservesCurrentBuildWhenZeroLiveSessions(t *testing.T) {
	runDir := t.TempDir()
	deadID := "dead-only"
	deadKey := mustFileKey(t, deadID, "aaaaaaaaaaaaaaaa")

	const (
		currentHash = "stage1build99"
		staleHash   = "oldbuild00011"
	)

	currentBin := filepath.Join(runDir, "cores", "bin", "mako-core-"+currentHash)
	currentWinBin := filepath.Join(runDir, "cores", "bin", "mako-core-"+currentHash+".exe")
	staleBin := filepath.Join(runDir, "cores", "bin", "mako-core-"+staleHash)
	staleWinBin := filepath.Join(runDir, "cores", "bin", "mako-core-"+staleHash+".exe")

	deadMeta := filepath.Join(runDir, "cores", deadKey+".json")
	sockDir := makoenv.CoreSocketDir(runDir)
	if !strings.HasPrefix(sockDir, runDir) {
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	}
	deadSock := filepath.Join(sockDir, deadKey+".sock")
	deadMCP := filepath.Join(runDir, "mcp-"+deadID+".json")
	deadPiMCP := filepath.Join(runDir, "pi-mcp-"+deadID+".js")
	deadCodexTok := filepath.Join(runDir, "codex-"+deadID+".tok")
	deadHookTok := hookTokenFile(runDir, deadID)

	for _, p := range []string{currentBin, currentWinBin, staleBin, staleWinBin} {
		mustWriteTestFile(t, p, 0o700)
	}
	for _, p := range []string{deadMeta, deadSock, deadMCP, deadPiMCP, deadCodexTok, deadHookTok} {
		mustWriteTestFile(t, p, 0o600)
	}

	keepBuilds := map[string]bool{}
	if err := gcCoreArtifacts(runDir, currentHash, nil, nil, keepBuilds); err != nil {
		t.Fatalf("gcCoreArtifacts: %v", err)
	}
	if len(keepBuilds) != 0 {
		t.Fatalf("gcCoreArtifacts mutated caller keepBuilds map: %v", keepBuilds)
	}

	assertExists(t, currentBin)
	assertExists(t, currentWinBin)
	assertExists(t, filepath.Join(runDir, "cores", "bin"))

	for _, p := range []string{staleBin, staleWinBin, deadMeta, deadSock, deadMCP, deadPiMCP, deadCodexTok, deadHookTok} {
		assertRemoved(t, p)
	}
}

func TestCoreGCFallbackSocketDir(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "mako-gc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	// Ensure len(filepath.Join(runDir, "cores", "<32hex>.sock")) > 96 so
	// CoreSocketDir uses the /tmp/mako-c-... fallback directory.
	padLen := max(1, 68-len(base)-1)
	runDir := filepath.Join(base, strings.Repeat("r", padLen))
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockDir := makoenv.CoreSocketDir(runDir)
	if !strings.HasPrefix(sockDir, "/tmp/mako-c-") {
		t.Fatalf("expected fallback /tmp/mako-c-... dir, got %q", sockDir)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	keepKey := mustFileKey(t, "live-fb", "1234567890abcdef")
	dropKey := mustFileKey(t, "dead-fb", "fedcba0987654321")

	keepMeta := filepath.Join(runDir, "cores", keepKey+".json")
	dropMeta := filepath.Join(runDir, "cores", dropKey+".json")
	keepSock := filepath.Join(sockDir, keepKey+".sock")
	dropSock := filepath.Join(sockDir, dropKey+".sock")
	for _, p := range []string{keepMeta, dropMeta, keepSock, dropSock} {
		mustWriteTestFile(t, p, 0o600)
	}

	if err := gcCoreArtifacts(runDir, "hashfb1", map[string]bool{"live-fb": true}, map[string]bool{keepKey: true}, nil); err != nil {
		t.Fatalf("gcCoreArtifacts fallback: %v", err)
	}

	assertExists(t, sockDir)
	assertExists(t, keepMeta)
	assertExists(t, keepSock)
	assertRemoved(t, dropMeta)
	assertRemoved(t, dropSock)
}

func TestCoreGCEmptyOrMissingDirs(t *testing.T) {
	if err := gcCoreArtifacts("", "abc", nil, nil, nil); err != nil {
		t.Fatalf("gcCoreArtifacts empty runDir: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if err := gcCoreArtifacts(missing, "abc", nil, nil, nil); err != nil {
		t.Fatalf("gcCoreArtifacts missing runDir: %v", err)
	}
}
