// Package corewire defines the binary framing protocol, metadata schema, and
// OS-authenticated control transport shared by cmd/mako-core, internal/agent/core,
// and internal/mesh/daemonctl.
//
// It keeps a minimal TCB (stdlib, internal/sys/makoenv, and go-winio on Windows).
package corewire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/sys/makoenv"
)

// ProtoVersion is the current core control protocol revision.
const ProtoVersion = 1

// Mode selects the child process hosting behavior inside cmd/mako-core.
type Mode string

const (
	ModePTY   Mode = "pty"
	ModeExec  Mode = "exec"
	ModeStdio Mode = "stdio"
)

var (
	sessionIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	runIDRe     = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// ValidSessionID reports whether id is a valid core session identifier.
func ValidSessionID(id string) bool { return sessionIDRe.MatchString(id) }

// ValidRunID reports whether id is a valid 16-hex run identifier.
func ValidRunID(id string) bool { return runIDRe.MatchString(id) }

// FileKey derives the fixed 32-hex key for metadata and socket naming from
// (sessionID, runID), validating both identifiers so untrusted strings can
// never influence filesystem paths.
func FileKey(sessionID, runID string) (string, error) {
	if !ValidSessionID(sessionID) {
		return "", fmt.Errorf("corewire: invalid session_id %q", sessionID)
	}
	if !ValidRunID(runID) {
		return "", fmt.Errorf("corewire: invalid run_id %q", runID)
	}
	sum := sha256.Sum256([]byte(sessionID + "\x00" + runID))
	return hex.EncodeToString(sum[:16]), nil
}

// MetadataPath returns the canonical metadata JSON path inside runDir.
func MetadataPath(runDir, sessionID, runID string) (string, error) {
	key, err := FileKey(sessionID, runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Clean(runDir), "cores", key+".json"), nil
}

// SocketAddr returns the OS control socket or Windows Named Pipe address for
// (runDir, sessionID, runID).
func SocketAddr(runDir, sessionID, runID string) (string, error) {
	key, err := FileKey(sessionID, runID)
	if err != nil {
		return "", err
	}
	cleanRun := filepath.Clean(runDir)
	if runtime.GOOS == "windows" {
		sum := sha256.Sum256([]byte(cleanRun))
		return fmt.Sprintf(`\\.\pipe\mako-core-%s-%s`, hex.EncodeToString(sum[:4]), key), nil
	}
	return filepath.Join(makoenv.CoreSocketDir(cleanRun), key+".sock"), nil
}

// BootConfig is delivered once over an anonymous pipe (never argv or disk) to
// launch a child inside mako-core.
type BootConfig struct {
	SessionID     string            `json:"session_id"`
	RunID         string            `json:"run_id"`
	Role          string            `json:"role"` // "pty" | "codex-server" | "acp"
	Mode          Mode              `json:"mode"`
	BuildHash     string            `json:"build_hash"`
	Argv          []string          `json:"argv"`
	Dir           string            `json:"dir"`
	Env           []string          `json:"env"`
	Scope         string            `json:"scope"`
	Cols          uint16            `json:"cols,omitempty"`
	Rows          uint16            `json:"rows,omitempty"`
	Token         string            `json:"token"`
	SockPath      string            `json:"sock_path"`
	TranscriptEnv map[string]string `json:"transcript_env,omitempty"`
	// UsageAccount is the account the session reports its usage to, in a
	// form that holds no secret (usage.Account.Encode).
	UsageAccount     string     `json:"usage_account,omitempty"`
	SSHAgentSock     string     `json:"ssh_agent_sock,omitempty"`
	SSHAgentFallback string     `json:"ssh_agent_fallback,omitempty"`
	CleanupPaths     []string   `json:"cleanup_paths,omitempty"`
	Codex            *CodexMeta `json:"codex,omitempty"`
	ACP              *ACPMeta   `json:"acp,omitempty"`
	// MaxDetachedLogBytes caps the detached output ring / queue size in bytes
	// when positive (0 uses the mode's default ring capacity).
	MaxDetachedLogBytes int64 `json:"max_detached_log_bytes,omitempty"`
}

// ReadyResult is written once by mako-core back to the spawner over the ready
// pipe after the child process and control listener are ready.
type ReadyResult struct {
	CorePID        int    `json:"core_pid"`
	CoreStartedNS  int64  `json:"core_started_ns"`
	AgentPID       int    `json:"agent_pid"`
	AgentStartedNS int64  `json:"agent_started_ns"`
	SockPath       string `json:"sock_path"`
	Error          string `json:"error,omitempty"`
}

// Metadata is atomically persisted to run/cores/<file_key>.json (0600).
// Sensitive argv/env are never stored here.
type Metadata struct {
	ProtoVersion     int               `json:"proto_version"`
	CoreBuild        string            `json:"core_build"`
	CoreVersion      string            `json:"core_version,omitempty"`
	SessionID        string            `json:"session_id"`
	RunID            string            `json:"run_id"`
	Role             string            `json:"role"`
	Mode             Mode              `json:"mode"`
	CorePID          int               `json:"core_pid"`
	CoreStartedNS    int64             `json:"core_started_ns"`
	AgentPID         int               `json:"agent_pid"`
	AgentStartedNS   int64             `json:"agent_started_ns"`
	Token            string            `json:"token"`
	Scope            string            `json:"scope"`
	Cols             uint16            `json:"cols,omitempty"`
	Rows             uint16            `json:"rows,omitempty"`
	TranscriptEnv    map[string]string `json:"transcript_env,omitempty"`
	UsageAccount     string            `json:"usage_account,omitempty"`
	SSHAgentSock     string            `json:"ssh_agent_sock,omitempty"`
	SSHAgentFallback string            `json:"ssh_agent_fallback,omitempty"`
	CleanupPaths     []string          `json:"cleanup_paths,omitempty"`
	Codex            *CodexMeta        `json:"codex,omitempty"`
	ACP              *ACPMeta          `json:"acp,omitempty"`
	Exited           bool              `json:"exited"`
	ExitCode         int64             `json:"exit_code"`
	ExitedAt         *time.Time        `json:"exited_at,omitempty"`
}

// CodexMeta tracks an app-server transport across daemon restarts.
type CodexMeta struct {
	Transport string `json:"transport"`            // "unix" | "ws"
	Addr      string `json:"addr"`                 // unix:///... or ws://127.0.0.1:<port>
	TokenFile string `json:"token_file,omitempty"` // Windows capability-token file path
}

// ACPMeta tracks an ACP agent transport and session across daemon restarts.
type ACPMeta struct {
	Transport       string `json:"transport"`        // "stdio" | "acphttp" | "acpws" | "unix"
	ProtocolVersion string `json:"protocol_version"` // "v1" | "v2"
	AgentSessionID  string `json:"agent_session_id"`
	Endpoint        string `json:"endpoint,omitempty"` // acphttp/acpws URL or unix:///...
	TokenFile       string `json:"token_file,omitempty"`
	ConnectionID    string `json:"connection_id,omitempty"` // acphttp Acp-Connection-Id
}

// WriteMetadataAtomic writes meta to path with 0600 permissions via temp+rename.
func WriteMetadataAtomic(path string, meta Metadata) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".meta-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(append(b, '\n'))
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// CloseAllInDir is implemented in control.go (Track P1-A) to authenticate and
// send CLOSE to all live cores in runDir.
var CloseAllInDirFunc func(ctx context.Context, runDir string, grace time.Duration) (int, error)

// CloseAllInDir authenticates with and closes all live cores registered under runDir.
func CloseAllInDir(ctx context.Context, runDir string, grace time.Duration) (int, error) {
	if CloseAllInDirFunc != nil {
		return CloseAllInDirFunc(ctx, runDir, grace)
	}
	return 0, nil
}

// ResolveHostSSHAuthSock sanitizes an inherited SSH_AUTH_SOCK path for a daemon
// rooted at makoDir. Non-Mako sockets are returned trimmed as-is. If sockPath
// points to a Mako per-session or sandbox SSH-agent proxy socket, any real
// non-Mako SSHAgentFallback recorded in makoDir's secure core metadata is
// returned; otherwise "" is returned so a Mako proxy socket is never adopted
// as the daemon's upstream SSH agent.
func ResolveHostSSHAuthSock(sockPath, makoDir string) string {
	sock := strings.TrimSpace(sockPath)
	if sock == "" {
		return ""
	}
	if !makoenv.IsMakoSSHAgentSocket(sock, makoDir) {
		return sock
	}
	dir := strings.TrimSpace(makoDir)
	if dir == "" {
		if resolved, err := makoenv.Dir(); err == nil {
			dir = resolved
		}
	}
	if dir == "" {
		return ""
	}
	var runDirs []string
	if r, err := makoenv.RunDirPath(dir); err == nil && r != "" {
		runDirs = append(runDirs, r)
	}
	if legacy := makoenv.LegacyRunDir(dir); legacy != "" && legacy != runDirs[0] {
		runDirs = append(runDirs, legacy)
	}
	cleanSock := filepath.Clean(sock)
	canonSock := evalPathWithTail(cleanSock)
	for _, r := range runDirs {
		if !makoenv.IsSecureExistingDir(r) {
			continue
		}
		coresDir := filepath.Join(r, "cores")
		if !makoenv.IsSecureExistingDir(coresDir) {
			continue
		}
		entries, err := os.ReadDir(coresDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ".json" {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(coresDir, e.Name()))
			if err != nil {
				continue
			}
			var m Metadata
			if err := json.Unmarshal(raw, &m); err != nil || m.SSHAgentSock == "" {
				continue
			}
			mClean := filepath.Clean(m.SSHAgentSock)
			mCanon := evalPathWithTail(mClean)
			if !eqSocketPath(cleanSock, mClean) && !eqSocketPath(canonSock, mCanon) {
				continue
			}
			fb := strings.TrimSpace(m.SSHAgentFallback)
			if fb != "" && filepath.IsAbs(fb) && !makoenv.IsMakoSSHAgentSocket(fb, dir) {
				return fb
			}
		}
	}
	return ""
}

func evalPathWithTail(clean string) string {
	return makoenv.CanonicalizePathWithMissingTail(clean)
}

func eqSocketPath(a, b string) bool {
	if a == b {
		return true
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return false
}
