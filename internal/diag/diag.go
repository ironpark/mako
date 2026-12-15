// Package diag implements Mako's deterministic health check engine and
// secret-redacted diagnostic bundle builder, shared across makod (live RPC),
// `mako doctor` (online + offline fallback), and `mako-gui` (Settings ▸ Diagnostics).
package diag

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/agent/metaprompt/migrate"
	metaspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/mesh/daemonlock"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/redact"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// Diagnostic check group titles in deterministic display order.
const (
	GroupDaemonAndLock   = "Daemon & Lock"
	GroupNetworkingIVNP  = "Networking / IVNP"
	GroupAgentsAndHooks  = "Agents & Hooks"
	GroupSecuritySandbox = "Security & Sandbox"
	GroupPluginsPrompts  = "Plugins & Meta Prompts"
	GroupSSHHosts        = "SSH Hosts"
	GroupCrashReports    = "Crash Reports"
)

// LivePluginSnapshot captures runtime plugin health reported by a running makod.
type LivePluginSnapshot struct {
	ID          string
	Version     string
	Publisher   string
	State       string
	Error       string
	Permissions []string
}

// LiveDaemonSnapshot supplies in-memory daemon telemetry when makod is running.
// When nil, Run performs offline diagnostics using local disk/process state.
type LiveDaemonSnapshot struct {
	PID            int
	SocketPath     string
	NodeID         string
	NodeName       string
	DaemonVersion  string
	DaemonRevision uint32
	P2PActive      bool
	P2PListenAddrs []string
	P2PError       string
	ConnectedPeers int
	Nodes          []*protocol.Node
	CoreBinary     string
	CoreBuildHash  string
	SecretStore    string
	SecretNote     string
	Plugins        []LivePluginSnapshot
}

// SSHProbeOutcome describes the result of probing one configured SSH host.
type SSHProbeOutcome struct {
	Probe          sshremote.ProbeResult
	RemoteVersion  string
	RemoteVerError error
	Err            error
}

// SSHProbeFunc probes a single SSH host (injectable for deterministic tests).
type SSHProbeFunc func(ctx context.Context, host config.SSHHost) SSHProbeOutcome

// KeychainProbeFunc checks whether the OS system keychain is reachable
// (injectable for deterministic tests).
type KeychainProbeFunc func(ctx context.Context) (storeName string, fileOnly bool, err error)

// Options configures Run and BuildBundle.
type Options struct {
	// MakoDir overrides makoenv.Dir() when non-empty.
	MakoDir string
	// SocketAddr overrides makoenv.SocketPathFor(MakoDir) when non-empty.
	SocketAddr string
	// Config overrides loading config.json from disk when non-nil.
	Config *config.Config
	// ConfigErr records a config.json parse/load failure when Config was loaded externally.
	ConfigErr error
	// ClientVersion is the asking CLI/GUI version (defaults to config.Version).
	ClientVersion string
	// ClientRevision is the asking CLI/GUI protocol revision (defaults to protocol.Revision).
	ClientRevision uint32
	// IncludeSSH probes configured SSH hosts for reachability and remote makod parity.
	IncludeSSH bool
	// Anonymize hashes node/peer IDs, hostnames, IPs, and home paths in reports/bundles.
	Anonymize bool
	// MaxArchiveBytes overrides MaxBundleArchiveBytes when > 0 (clamped to <= MaxBundleArchiveBytes).
	MaxArchiveBytes int
	// Live supplies live makod state when running inside makod.
	Live *LiveDaemonSnapshot
	// ExtraSecrets are additional runtime secret values registered into Redactor.
	ExtraSecrets []string
	// Redactor overrides NewRedactor when non-nil.
	Redactor *redact.Redactor
	// SSHProber overrides defaultSSHProbe when non-nil.
	SSHProber SSHProbeFunc
	// KeychainProbe overrides defaultKeychainProbe when non-nil.
	KeychainProbe KeychainProbeFunc
	// Now overrides time.Now when non-nil.
	Now func() time.Time
}

// NewRedactor constructs a Redactor populated with known environment secrets,
// local file-vault keys (if any), opts.ExtraSecrets, and (when opts.Anonymize
// is set) node IDs, peer IDs, node names, hostnames, and home directories.
func NewRedactor(opts Options, cfg *config.Config, makoDir string) *redact.Redactor {
	r := redact.NewWithOptions(redact.Options{
		Anonymize: opts.Anonymize,
	})
	r.RegisterSecret(opts.ExtraSecrets...)

	// Register sensitive values from the current process environment.
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if redact.IsSensitiveKey(k) {
			r.RegisterSecret(v)
		}
	}

	// Register file-fallback provider keys if provider-keys.json exists as a
	// confined regular file inside makoDir.
	if makoDir != "" {
		if root, rerr := openConfinedDirRoot(makoDir); rerr == nil {
			if raw, ferr := readConfinedRegularFile(root, "provider-keys.json", maxProviderKeysBytes); ferr == nil {
				var kv map[string]string
				if json.Unmarshal(raw, &kv) == nil {
					for _, val := range kv {
						r.RegisterSecret(val)
					}
				}
			}
			_ = root.Close()
		}
	}

	// Register plain non-ref values from configured agent/shell/MCP env maps so
	// if any plain secret leaked into logs/crashes it is scrubbed everywhere.
	if cfg != nil {
		registerEnvMapSecrets := func(env map[string]string) {
			for k, v := range env {
				if v == "" || strings.HasPrefix(v, "op://") || strings.HasPrefix(v, "keychain://") {
					continue
				}
				if redact.IsSensitiveKey(k) {
					r.RegisterSecret(v)
				}
			}
		}
		for _, a := range cfg.Agents {
			registerEnvMapSecrets(a.Env)
			for _, p := range a.Profiles {
				registerEnvMapSecrets(p.Env)
			}
		}
		registerEnvMapSecrets(cfg.Shell.Env)
		for _, srv := range cfg.ContextServers {
			if srv.Command != nil {
				registerEnvMapSecrets(srv.Command.Env)
			}
		}
	}

	if opts.Anonymize {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			r.RegisterHomeDir(home)
		}
		if makoDir != "" {
			r.RegisterHomeDir(makoDir)
		}
		if host, err := os.Hostname(); err == nil && host != "" {
			r.RegisterHostname(host)
		}
		if cfg != nil {
			r.RegisterNodeID(cfg.NodeID)
			r.RegisterNodeName(cfg.Name)
			r.RegisterPeerID(cfg.Peers...)
			r.RegisterHostname(cfg.Discovery.TailnetHosts...)
			for _, h := range cfg.SSHHosts {
				r.RegisterHostname(h.Host, h.ProxyJump, h.DisplayName())
				r.RegisterNodeName(h.Name, h.ID)
			}
		}
		if opts.Live != nil {
			r.RegisterNodeID(opts.Live.NodeID)
			r.RegisterNodeName(opts.Live.NodeName)
			r.RegisterPeerID(opts.Live.P2PListenAddrs...)
			for _, n := range opts.Live.Nodes {
				r.RegisterNodeID(n.GetId())
				r.RegisterPeerID(n.GetPeerId(), n.GetAddr())
				r.RegisterNodeName(n.GetName())
				r.RegisterPeerID(n.GetMultiaddrs()...)
			}
		}
	}
	return r
}

func sanitizeCheck(c *protocol.DoctorCheck, red *redact.Redactor) {
	if c == nil {
		return
	}
	if red == nil {
		red = redact.New()
	}
	c.Id = red.RedactString(c.Id)
	c.Title = red.RedactString(c.Title)
	c.Summary = red.RedactString(c.Summary)
	c.Detail = red.RedactString(c.Detail)
	c.Fix = red.RedactString(c.Fix)
}

func sanitizeReport(rep *protocol.DoctorReport, red *redact.Redactor) {
	if rep == nil {
		return
	}
	if red == nil {
		red = redact.New()
	}
	rep.MakoHome = red.RedactString(rep.GetMakoHome())
	rep.NodeId = red.RedactString(rep.GetNodeId())
	rep.NodeName = red.RedactString(rep.GetNodeName())
	rep.DaemonVersion = red.RedactString(rep.GetDaemonVersion())
	for _, chk := range rep.GetChecks() {
		sanitizeCheck(chk, red)
	}
	for _, cs := range rep.GetCrashes() {
		if cs == nil {
			continue
		}
		cs.Id = red.RedactString(cs.GetId())
		cs.Component = red.RedactString(cs.GetComponent())
		cs.Version = red.RedactString(cs.GetVersion())
		cs.Summary = red.RedactString(cs.GetSummary())
		cs.Preview = red.RedactString(cs.GetPreview())
	}
}

// Run executes all deterministic health checks and collects recent redacted
// crash dump summaries. It works both when makod is running (opts.Live != nil)
// and when makod is stopped or crashed.
func Run(ctx context.Context, opts Options) (*protocol.DoctorReport, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	makoDir := opts.MakoDir
	if makoDir == "" {
		var err error
		makoDir, err = makoenv.Dir()
		if err != nil {
			return nil, fmt.Errorf("resolve MAKO_HOME: %w", err)
		}
	}
	makoDir = filepath.Clean(makoDir)

	sockAddr := opts.SocketAddr
	if sockAddr == "" {
		sockAddr, _ = makoenv.SocketPathFor(makoDir)
	}

	cfg := opts.Config
	cfgErr := opts.ConfigErr
	if cfg == nil && cfgErr == nil {
		cfg, cfgErr = LoadConfigReadOnly(makoDir)
	}

	red := opts.Redactor
	if red == nil {
		red = NewRedactor(opts, cfg, makoDir)
	}

	clientVer := cmp.Or(strings.TrimSpace(opts.ClientVersion), config.Version)
	clientRev := opts.ClientRevision
	if clientRev == 0 {
		clientRev = uint32(protocol.Revision)
	}

	var checks []*protocol.DoctorCheck
	addCheck := func(c *protocol.DoctorCheck) {
		sanitizeCheck(c, red)
		checks = append(checks, c)
	}

	// 1. Daemon & Lock
	for _, c := range checkDaemonAndLock(ctx, makoDir, sockAddr, clientVer, clientRev, cfg, cfgErr, opts.Live) {
		addCheck(c)
	}

	// 2. Networking / IVNP
	for _, c := range checkNetworking(cfg, cfgErr, opts.Live) {
		addCheck(c)
	}

	// 3. Agents & Hooks
	for _, c := range checkAgentsAndHooks(makoDir, cfg, opts.Live) {
		addCheck(c)
	}

	// 4. Security & Sandbox
	for _, c := range checkSecurityAndSandbox(ctx, makoDir, cfg, opts) {
		addCheck(c)
	}

	// 5. Plugins & Meta Prompts
	for _, c := range checkPluginsAndMetaPrompts(makoDir, opts.Live) {
		addCheck(c)
	}

	// 6. SSH Hosts
	for _, c := range checkSSHHosts(ctx, cfg, clientVer, opts) {
		addCheck(c)
	}

	// 7. Crash Reports
	crashList, _ := crashdump.List(makoDir, red)
	protoCrashes := make([]*protocol.CrashReportSummary, 0, len(crashList))
	for _, cs := range crashList {
		protoCrashes = append(protoCrashes, &protocol.CrashReportSummary{
			Id:              cs.ID,
			Component:       cs.Component,
			Version:         cs.Version,
			Pid:             int32(cs.PID),
			TimestampUnixMs: cs.Timestamp.UnixMilli(),
			Summary:         cs.Summary,
			Preview:         cs.Preview,
		})
	}
	if len(crashList) == 0 {
		addCheck(&protocol.DoctorCheck{
			Id:      "crashes.recent",
			Group:   GroupCrashReports,
			Title:   "Recent crash dumps",
			Status:  protocol.DoctorStatusOK,
			Summary: "No crash dumps recorded in crashes/",
		})
	} else {
		latest := crashList[0]
		addCheck(&protocol.DoctorCheck{
			Id:      "crashes.recent",
			Group:   GroupCrashReports,
			Title:   "Recent crash dumps",
			Status:  protocol.DoctorStatusWarn,
			Summary: fmt.Sprintf("%d recent crash dump(s) found (latest: %s at %s)", len(crashList), latest.Component, latest.Timestamp.Format(time.RFC3339)),
			Detail:  latest.Summary,
			Fix:     "Inspect crash reports in Settings ▸ Diagnostics or export a redacted bundle with 'mako doctor --bundle diagnostics.zip'",
		})
	}

	var (
		daemonOnline bool
		nodeID       string
		nodeName     string
		daemonVer    string
		daemonRev    uint32
	)
	if opts.Live != nil {
		daemonOnline = true
		nodeID = opts.Live.NodeID
		nodeName = opts.Live.NodeName
		daemonVer = opts.Live.DaemonVersion
		daemonRev = opts.Live.DaemonRevision
	} else if cfg != nil {
		nodeID = cfg.NodeID
		nodeName = cfg.Name
	}

	rep := &protocol.DoctorReport{
		GeneratedAtUnixMs: now.UnixMilli(),
		DaemonOnline:      daemonOnline,
		NodeId:            nodeID,
		NodeName:          nodeName,
		DaemonVersion:     daemonVer,
		DaemonRevision:    daemonRev,
		Os:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		MakoHome:          makoDir,
		Checks:            checks,
		Crashes:           protoCrashes,
	}
	sanitizeReport(rep, red)
	recomputeCounts(rep)
	return rep, nil
}

// MergeClientChecks updates a daemon-produced DoctorReport with the asking
// client's own binary version/revision comparison and unconditionally scrubs
// all report/check/crash fields through red (falling back to redact.New()).
func MergeClientChecks(rep *protocol.DoctorReport, clientVer string, clientRev uint32, red *redact.Redactor) *protocol.DoctorReport {
	if rep == nil {
		return nil
	}
	clientVer = cmp.Or(strings.TrimSpace(clientVer), config.Version)
	if clientRev == 0 {
		clientRev = uint32(protocol.Revision)
	}
	daemonVer := strings.TrimSpace(rep.GetDaemonVersion())
	daemonRev := rep.GetDaemonRevision()

	for _, chk := range rep.GetChecks() {
		if chk.GetId() == "daemon.version" && rep.GetDaemonOnline() {
			if (daemonVer != "" && clientVer != "" && daemonVer != clientVer) || (daemonRev != 0 && clientRev != 0 && daemonRev != clientRev) {
				chk.Status = protocol.DoctorStatusWarn
				chk.Summary = fmt.Sprintf("Version mismatch: client %s (rev %d) vs makod %s (rev %d)", clientVer, clientRev, cmp.Or(daemonVer, "unknown"), daemonRev)
				chk.Fix = "Run 'mako daemon restart' so makod runs the updated binary"
			} else {
				chk.Status = protocol.DoctorStatusOK
				chk.Summary = fmt.Sprintf("Client and makod match (%s, protocol rev %d)", cmp.Or(daemonVer, clientVer), cmp.Or(daemonRev, clientRev))
				chk.Fix = ""
			}
		}
	}
	sanitizeReport(rep, red)
	recomputeCounts(rep)
	return rep
}

func recomputeCounts(rep *protocol.DoctorReport) {
	var okCount, warnCount, failCount uint32
	overall := protocol.DoctorStatusOK
	for _, c := range rep.GetChecks() {
		switch c.GetStatus() {
		case protocol.DoctorStatusFail:
			failCount++
			overall = protocol.DoctorStatusFail
		case protocol.DoctorStatusWarn:
			warnCount++
			if overall != protocol.DoctorStatusFail {
				overall = protocol.DoctorStatusWarn
			}
		default:
			okCount++
		}
	}
	rep.OkCount = okCount
	rep.WarnCount = warnCount
	rep.FailCount = failCount
	rep.OverallStatus = overall
}

func defaultSeededConfig() *config.Config {
	cfg := config.Default()
	cfg.SSHKey = config.DefaultSSHKey()
	return cfg
}

// LoadConfigReadOnly loads config.json strictly read-only from makoDir (or
// makoenv.Dir() when makoDir is empty) via os.OpenRoot, seeding unset fields
// from config.Default() without ever creating directories, lock files, or
// config.json on disk, and rejecting symlinks or non-regular files.
func LoadConfigReadOnly(makoDir string) (*config.Config, error) {
	if makoDir == "" {
		var err error
		makoDir, err = makoenv.Dir()
		if err != nil {
			return nil, err
		}
	}
	makoDir = filepath.Clean(makoDir)
	if _, err := os.Lstat(makoDir); errors.Is(err, os.ErrNotExist) {
		return defaultSeededConfig(), nil
	}

	root, err := openConfinedDirRoot(makoDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	if _, err := root.Lstat("config.json"); errors.Is(err, os.ErrNotExist) {
		return defaultSeededConfig(), nil
	}
	raw, err := readConfinedRegularFile(root, "config.json", maxConfigFileBytes)
	if err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}

	cfg := defaultSeededConfig()
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	cfg.TakeShell()
	cfg.ProjectDirs = config.NormalizeProjectDirs(cfg.ProjectDirs)
	cfg.SSHHosts = config.NormalizeSSHHosts(cfg.SSHHosts)
	return cfg, nil
}

func inspectDaemonSocketAndLock(ctx context.Context, makoDir, sockAddr string) (reachable, lockHeld bool, pid int) {
	if p, ok := daemonlock.LockPID(makoDir); ok {
		lockHeld, pid = true, p
	} else if daemonlock.DirLockHeld(makoDir) {
		lockHeld = true
	}
	if sockAddr != "" {
		dialCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		if s, _, err := transport.Dial(dialCtx, sockAddr, &protocol.Hello{Name: "mako-doctor", Version: config.Version}); err == nil {
			reachable = true
			_ = s.Close()
		}
	}
	return reachable, lockHeld, pid
}

func checkDaemonAndLock(ctx context.Context, makoDir, sockAddr, clientVer string, clientRev uint32, _ *config.Config, cfgErr error, live *LiveDaemonSnapshot) []*protocol.DoctorCheck {
	var out []*protocol.DoctorCheck

	if cfgErr != nil {
		out = append(out, &protocol.DoctorCheck{
			Id:      "daemon.config",
			Group:   GroupDaemonAndLock,
			Title:   "Configuration file",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("Failed to read or parse config.json: %v", cfgErr),
			Fix:     fmt.Sprintf("Verify %s is a valid regular JSON file", filepath.Join(makoDir, "config.json")),
		})
	} else {
		out = append(out, &protocol.DoctorCheck{
			Id:      "daemon.config",
			Group:   GroupDaemonAndLock,
			Title:   "Configuration file",
			Status:  protocol.DoctorStatusOK,
			Summary: "config.json is valid",
		})
	}

	// Reachability & Lock
	var offlineReachable bool
	if live != nil {
		addr := cmp.Or(live.SocketPath, sockAddr)
		out = append(out, &protocol.DoctorCheck{
			Id:      "daemon.reachability",
			Group:   GroupDaemonAndLock,
			Title:   "Daemon status",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("makod is running (pid %d)", live.PID),
			Detail:  addr,
		})
	} else {
		reachable, lockHeld, lockPID := inspectDaemonSocketAndLock(ctx, makoDir, sockAddr)
		offlineReachable = reachable
		switch {
		case reachable:
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.reachability",
				Group:   GroupDaemonAndLock,
				Title:   "Daemon status",
				Status:  protocol.DoctorStatusOK,
				Summary: fmt.Sprintf("makod is reachable at %s", sockAddr),
			})
		case lockHeld:
			pidNote := ""
			if lockPID > 0 {
				pidNote = fmt.Sprintf(" (pid %d)", lockPID)
			}
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.reachability",
				Group:   GroupDaemonAndLock,
				Title:   "Daemon status",
				Status:  protocol.DoctorStatusFail,
				Summary: fmt.Sprintf("makod holds makod.lock%s but socket %s is unreachable", pidNote, sockAddr),
				Fix:     "Inspect 'mako daemon logs' or restart the hung daemon with 'mako daemon restart -force'",
			})
		default:
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.reachability",
				Group:   GroupDaemonAndLock,
				Title:   "Daemon status",
				Status:  protocol.DoctorStatusWarn,
				Summary: "makod is stopped (running offline local checks)",
				Detail:  sockAddr,
				Fix:     "Run 'mako daemon start' to start the background daemon",
			})
		}
	}

	// Socket & run directory permissions
	runDir, _ := makoenv.RunDirPath(makoDir)
	if runDir != "" {
		dirPerm, dirBadOwner, dirInsecure, dirSymlink, dirExists, dirErr := checkDirPerms0700(runDir)
		sockPerm, sockBadOwner, sockInsecure, sockSymlink, sockExists, sockErr := checkSocketPerms(sockAddr)
		switch {
		case dirErr != nil || sockErr != nil:
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.socket_perms",
				Group:   GroupDaemonAndLock,
				Title:   "Runtime socket permissions",
				Status:  protocol.DoctorStatusFail,
				Summary: fmt.Sprintf("Cannot inspect runtime directory/socket: %v", cmp.Or(dirErr, sockErr)),
				Fix:     fmt.Sprintf("Verify ownership and permissions on %s", runDir),
			})
		case dirExists && (dirSymlink || dirBadOwner || dirInsecure):
			reason := fmt.Sprintf("run directory %s has overly permissive mode %04o", runDir, dirPerm)
			fix := fmt.Sprintf("Tighten permissions with 'chmod 700 %s'", runDir)
			if dirSymlink {
				reason = fmt.Sprintf("run directory %s is a symbolic link", runDir)
				fix = fmt.Sprintf("Remove symbolic link %s and restart makod", runDir)
			} else if dirBadOwner {
				reason = fmt.Sprintf("run directory %s is not owned by the current user", runDir)
				fix = fmt.Sprintf("Fix ownership on %s and run 'chmod 700 %s'", runDir, runDir)
			}
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.socket_perms",
				Group:   GroupDaemonAndLock,
				Title:   "Runtime socket permissions",
				Status:  protocol.DoctorStatusFail,
				Summary: reason,
				Fix:     fix,
			})
		case sockExists && (sockSymlink || sockBadOwner || sockInsecure):
			reason := fmt.Sprintf("daemon socket %s has overly permissive mode %04o", sockAddr, sockPerm)
			fix := fmt.Sprintf("Tighten socket permissions with 'chmod 600 %s' or restart makod", sockAddr)
			if sockSymlink {
				reason = fmt.Sprintf("daemon socket %s is a symbolic link", sockAddr)
				fix = fmt.Sprintf("Remove symbolic link %s and restart makod", sockAddr)
			} else if sockBadOwner {
				reason = fmt.Sprintf("daemon socket %s is not owned by the current user", sockAddr)
				fix = fmt.Sprintf("Remove %s or fix its ownership and restart makod", sockAddr)
			}
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.socket_perms",
				Group:   GroupDaemonAndLock,
				Title:   "Runtime socket permissions",
				Status:  protocol.DoctorStatusFail,
				Summary: reason,
				Fix:     fix,
			})
		default:
			summary := "Runtime socket directory permissions are confined"
			if !dirExists {
				summary = "Runtime socket directory not created yet (created 0700 on daemon start)"
			}
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.socket_perms",
				Group:   GroupDaemonAndLock,
				Title:   "Runtime socket permissions",
				Status:  protocol.DoctorStatusOK,
				Summary: summary,
			})
		}
	}

	// Version parity
	if live != nil {
		dVer := cmp.Or(strings.TrimSpace(live.DaemonVersion), config.Version)
		dRev := live.DaemonRevision
		if dRev == 0 {
			dRev = uint32(protocol.Revision)
		}
		if (clientVer != "" && dVer != "" && clientVer != dVer) || (clientRev != 0 && dRev != 0 && clientRev != dRev) {
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.version",
				Group:   GroupDaemonAndLock,
				Title:   "Version parity",
				Status:  protocol.DoctorStatusWarn,
				Summary: fmt.Sprintf("Version mismatch: client %s (rev %d) vs makod %s (rev %d)", clientVer, clientRev, dVer, dRev),
				Fix:     "Run 'mako daemon restart' so makod picks up the installed binary",
			})
		} else {
			out = append(out, &protocol.DoctorCheck{
				Id:      "daemon.version",
				Group:   GroupDaemonAndLock,
				Title:   "Version parity",
				Status:  protocol.DoctorStatusOK,
				Summary: fmt.Sprintf("Client and makod match (%s, protocol rev %d)", dVer, dRev),
			})
		}
	} else if offlineReachable {
		out = append(out, &protocol.DoctorCheck{
			Id:      "daemon.version",
			Group:   GroupDaemonAndLock,
			Title:   "Version parity",
			Status:  protocol.DoctorStatusWarn,
			Summary: fmt.Sprintf("Running makod predates protocol rev %d (client %s, rev %d)", protocol.RevisionDoctor, clientVer, clientRev),
			Fix:     "Run 'mako daemon restart' so makod runs the updated binary",
		})
	} else {
		out = append(out, &protocol.DoctorCheck{
			Id:      "daemon.version",
			Group:   GroupDaemonAndLock,
			Title:   "Client version",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("Client %s (protocol rev %d)", clientVer, clientRev),
		})
	}

	// Active mako-core shims
	activeShims := countActiveCoreShims(makoDir)
	out = append(out, &protocol.DoctorCheck{
		Id:      "daemon.core_shims",
		Group:   GroupDaemonAndLock,
		Title:   "Active mako-core shims",
		Status:  protocol.DoctorStatusOK,
		Summary: fmt.Sprintf("%d active mako-core session shim(s)", activeShims),
	})

	return out
}

func countActiveCoreShims(makoDir string) int {
	runDir, err := makoenv.RunDirPath(makoDir)
	if err != nil || runDir == "" {
		return 0
	}
	dirs := []string{runDir}
	if legacy := makoenv.LegacyRunDir(makoDir); legacy != "" && legacy != runDir && makoenv.IsSecureExistingDir(legacy) {
		dirs = append(dirs, legacy)
	}
	seen := map[string]bool{}
	active := 0
	for _, rd := range dirs {
		rdRoot, err := openConfinedDirRoot(rd)
		if err != nil {
			continue
		}
		coresRoot, err := openConfinedSubdir(rdRoot, "cores")
		_ = rdRoot.Close()
		if err != nil {
			continue
		}
		entries, err := readConfinedDirEntries(coresRoot)
		if err != nil {
			_ = coresRoot.Close()
			continue
		}
		for _, entry := range entries {
			if filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			raw, err := readConfinedRegularFile(coresRoot, entry.Name(), maxCoreShimMetaBytes)
			if err != nil {
				continue
			}
			var meta corewire.Metadata
			if json.Unmarshal(raw, &meta) != nil {
				continue
			}
			key, err := corewire.FileKey(meta.SessionID, meta.RunID)
			if err != nil || key+".json" != entry.Name() {
				continue
			}
			mk := meta.SessionID + "\x00" + meta.RunID
			if seen[mk] {
				continue
			}
			seen[mk] = true
			if !meta.Exited && crashdump.PIDAlive(meta.CorePID) {
				active++
			}
		}
		_ = coresRoot.Close()
	}
	return active
}

func checkNetworking(cfg *config.Config, cfgErr error, live *LiveDaemonSnapshot) []*protocol.DoctorCheck {
	var out []*protocol.DoctorCheck
	if cfg == nil {
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.ivnp",
			Group:   GroupNetworkingIVNP,
			Title:   "IVNP P2P router",
			Status:  protocol.DoctorStatusWarn,
			Summary: fmt.Sprintf("Skipped network config check due to config error: %v", cfgErr),
			Fix:     "Fix config.json first",
		})
		return out
	}

	// IVNP status
	switch {
	case cfg.P2P.Disabled:
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.ivnp",
			Group:   GroupNetworkingIVNP,
			Title:   "IVNP P2P router",
			Status:  protocol.DoctorStatusOK,
			Summary: "IVNP P2P networking is disabled in config.json",
		})
	case live != nil && live.P2PError != "":
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.ivnp",
			Group:   GroupNetworkingIVNP,
			Title:   "IVNP P2P router",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("IVNP failed to start: %s", live.P2PError),
			Fix:     "Check p2p.listen and p2p.mesh settings in config.json (or Settings ▸ Daemon) and restart makod",
		})
	case live != nil && live.P2PActive:
		detail := ""
		if len(live.P2PListenAddrs) > 0 {
			detail = strings.Join(live.P2PListenAddrs, ", ")
		}
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.ivnp",
			Group:   GroupNetworkingIVNP,
			Title:   "IVNP P2P router",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("IVNP router listening (%d address(es))", len(live.P2PListenAddrs)),
			Detail:  detail,
		})
	case cfg.P2P.Mesh.DecodeError() != nil:
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.ivnp",
			Group:   GroupNetworkingIVNP,
			Title:   "IVNP P2P router",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("Invalid p2p.mesh configuration: %v", cfg.P2P.Mesh.DecodeError()),
			Fix:     "Correct p2p.mesh fields in config.json or Settings ▸ Daemon",
		})
	default:
		if listen := strings.TrimSpace(cfg.P2P.Listen); listen != "" {
			if _, _, err := net.SplitHostPort(listen); err != nil {
				out = append(out, &protocol.DoctorCheck{
					Id:      "network.ivnp",
					Group:   GroupNetworkingIVNP,
					Title:   "IVNP P2P router",
					Status:  protocol.DoctorStatusFail,
					Summary: fmt.Sprintf("Invalid p2p.listen address %q: %v", listen, err),
					Fix:     "Set p2p.listen to host:port (for example :4243) or leave empty for automatic binding",
				})
				break
			}
		}
		summary := "IVNP enabled in config (daemon offline)"
		if live != nil {
			summary = "IVNP router initializing"
		}
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.ivnp",
			Group:   GroupNetworkingIVNP,
			Title:   "IVNP P2P router",
			Status:  protocol.DoctorStatusOK,
			Summary: summary,
		})
	}

	// Discovery & interfaces
	var activeIfaces []string
	var hasTailscaleIface bool
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			activeIfaces = append(activeIfaces, iface.Name)
			lname := strings.ToLower(iface.Name)
			if strings.HasPrefix(lname, "tailscale") || strings.HasPrefix(lname, "utun") || strings.HasPrefix(lname, "ts") {
				hasTailscaleIface = true
			}
		}
	}

	tsBinFound := findTailscaleBinary() != ""
	discStatus := protocol.DoctorStatusOK
	discFix := ""
	discSummary := fmt.Sprintf("mDNS=%v, Tailscale=%v (%d active network interface(s))", cfg.Discovery.MDNS, cfg.Discovery.Tailscale, len(activeIfaces))
	if cfg.Discovery.Tailscale && len(cfg.Discovery.TailnetHosts) == 0 && !tsBinFound {
		discStatus = protocol.DoctorStatusWarn
		discSummary = "Tailscale discovery is enabled without static tailnet_hosts, and tailscale CLI was not found"
		discFix = "Install the Tailscale CLI, list explicit hosts in discovery.tailnet_hosts, or disable discovery.tailscale"
	} else if cfg.Discovery.Tailscale && !hasTailscaleIface && len(cfg.Discovery.TailnetHosts) > 0 {
		discSummary += fmt.Sprintf(" (probing %d configured tailnet host(s))", len(cfg.Discovery.TailnetHosts))
	}
	out = append(out, &protocol.DoctorCheck{
		Id:      "network.discovery",
		Group:   GroupNetworkingIVNP,
		Title:   "LAN & Tailscale discovery",
		Status:  discStatus,
		Summary: discSummary,
		Fix:     discFix,
	})

	// Peers
	if live != nil {
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.peers",
			Group:   GroupNetworkingIVNP,
			Title:   "Mesh peers",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("%d connected peer(s), %d static peer(s) configured", live.ConnectedPeers, len(cfg.Peers)),
		})
	} else {
		out = append(out, &protocol.DoctorCheck{
			Id:      "network.peers",
			Group:   GroupNetworkingIVNP,
			Title:   "Mesh peers",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("%d static peer(s) configured (start makod to inspect live links)", len(cfg.Peers)),
		})
	}

	return out
}

func findTailscaleBinary() string {
	if lp, err := exec.LookPath("tailscale"); err == nil {
		return lp
	}
	if runtime.GOOS == "darwin" {
		const macTS = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
		if safeexec.CheckExecutable(macTS) == nil {
			return macTS
		}
	}
	return ""
}

func checkAgentsAndHooks(makoDir string, cfg *config.Config, live *LiveDaemonSnapshot) []*protocol.DoctorCheck {
	var out []*protocol.DoctorCheck

	// Standard agent binaries + configured agents / ACP endpoints.
	standardBins := []string{"claude", "codex", "agy", "pi", "opencode"}
	var detected, missing []string
	for _, bin := range standardBins {
		if _, err := exec.LookPath(bin); err == nil {
			detected = append(detected, bin)
		} else {
			missing = append(missing, bin)
		}
	}

	var acpEndpoints []string
	var acpErrors []string
	if cfg != nil {
		for _, name := range slices.Sorted(maps.Keys(cfg.Agents)) {
			a := cfg.Agents[name]
			if len(a.Command) > 0 {
				cmdBin := strings.TrimSpace(a.Command[0])
				if cmdBin != "" && !slices.Contains(standardBins, cmdBin) {
					if _, err := exec.LookPath(cmdBin); err == nil {
						detected = append(detected, name+"("+filepath.Base(cmdBin)+")")
					}
				}
			}
			if a.IsACP() {
				transportMode, terr := a.ACP.EffectiveTransport()
				if terr != nil {
					acpErrors = append(acpErrors, fmt.Sprintf("%s: %v", name, terr))
					continue
				}
				if _, verr := a.ACP.EffectiveVersion(); verr != nil {
					acpErrors = append(acpErrors, fmt.Sprintf("%s: %v", name, verr))
					continue
				}
				switch transportMode {
				case agentspec.ACPTransportStdio:
					acpEndpoints = append(acpEndpoints, name+"(stdio)")
				case agentspec.ACPTransportUnix, agentspec.ACPTransportUnixHTTP:
					p, perr := agentspec.UnixEndpointPath(a.ACP.Endpoint)
					if perr != nil {
						acpErrors = append(acpErrors, fmt.Sprintf("%s: %v", name, perr))
					} else {
						acpEndpoints = append(acpEndpoints, fmt.Sprintf("%s(%s:%s)", name, transportMode, p))
					}
				case agentspec.ACPTransportHTTP, agentspec.ACPTransportWS:
					ep := strings.TrimSpace(a.ACP.Endpoint)
					u, uerr := url.Parse(ep)
					if ep == "" || uerr != nil || u.Host == "" {
						acpErrors = append(acpErrors, fmt.Sprintf("%s: invalid acp.endpoint %q", name, ep))
					} else {
						acpEndpoints = append(acpEndpoints, fmt.Sprintf("%s(%s)", name, ep))
					}
				}
			}
		}
	}

	switch {
	case len(acpErrors) > 0:
		out = append(out, &protocol.DoctorCheck{
			Id:      "agents.binaries",
			Group:   GroupAgentsAndHooks,
			Title:   "Agent binaries & ACP endpoints",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("Invalid ACP endpoint configuration: %s", strings.Join(acpErrors, "; ")),
			Fix:     "Fix agents.<name>.acp settings in config.json or Settings ▸ Agents",
		})
	case len(detected) == 0 && len(acpEndpoints) == 0:
		out = append(out, &protocol.DoctorCheck{
			Id:      "agents.binaries",
			Group:   GroupAgentsAndHooks,
			Title:   "Agent binaries & ACP endpoints",
			Status:  protocol.DoctorStatusWarn,
			Summary: "No supported coding agent binaries found on PATH",
			Detail:  "Checked: " + strings.Join(standardBins, ", "),
			Fix:     "Install at least one supported coding agent CLI (claude, codex, agy, pi, or opencode) on PATH",
		})
	default:
		summary := fmt.Sprintf("Detected %d agent(s): %s", len(detected), strings.Join(detected, ", "))
		if len(acpEndpoints) > 0 {
			summary += fmt.Sprintf("; ACP: %s", strings.Join(acpEndpoints, ", "))
		}
		detail := ""
		if len(missing) > 0 {
			detail = "Not installed: " + strings.Join(missing, ", ")
		}
		out = append(out, &protocol.DoctorCheck{
			Id:      "agents.binaries",
			Group:   GroupAgentsAndHooks,
			Title:   "Agent binaries & ACP endpoints",
			Status:  protocol.DoctorStatusOK,
			Summary: summary,
			Detail:  detail,
		})
	}

	// mako-core helper availability
	corePath := locateMakoCore(makoDir, live)
	if corePath != "" {
		out = append(out, &protocol.DoctorCheck{
			Id:      "agents.mako_core",
			Group:   GroupAgentsAndHooks,
			Title:   "mako-core session helper",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("mako-core available (%s)", corePath),
		})
	} else {
		out = append(out, &protocol.DoctorCheck{
			Id:      "agents.mako_core",
			Group:   GroupAgentsAndHooks,
			Title:   "mako-core session helper",
			Status:  protocol.DoctorStatusWarn,
			Summary: "mako-core helper binary not found beside executable or on PATH",
			Fix:     "Build or install mako-core beside makod (or set MAKO_CORE_BIN)",
		})
	}

	return out
}

func locateMakoCore(makoDir string, live *LiveDaemonSnapshot) string {
	if live != nil && live.CoreBinary != "" {
		if st, err := os.Stat(live.CoreBinary); err == nil && !st.IsDir() {
			return live.CoreBinary
		}
	}
	if envBin := strings.TrimSpace(os.Getenv("MAKO_CORE_BIN")); envBin != "" {
		if st, err := os.Stat(envBin); err == nil && !st.IsDir() {
			return envBin
		}
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	name := "mako-core" + suffix
	if exe, err := os.Executable(); err == nil && exe != "" {
		cand := filepath.Join(filepath.Dir(exe), name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cand := filepath.Join(home, ".mako", "bin", name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	if runDir, err := makoenv.RunDirPath(makoDir); err == nil && runDir != "" {
		cand := filepath.Join(runDir, "cores", "bin", name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	if lp, err := exec.LookPath(name); err == nil {
		return lp
	}
	return ""
}

func defaultKeychainProbe(ctx context.Context) (string, bool, error) {
	if keychain.FileOnly() {
		return "file", true, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	kc, err := keychain.SystemContext(probeCtx)
	if err != nil {
		return "", false, err
	}
	return kc.Name(), false, nil
}

func checkSecurityAndSandbox(ctx context.Context, makoDir string, cfg *config.Config, opts Options) []*protocol.DoctorCheck {
	var out []*protocol.DoctorCheck

	// Keychain vs file fallback
	if opts.Live != nil && opts.Live.SecretStore != "" {
		if opts.Live.SecretStore == "file" {
			note := opts.Live.SecretNote
			if note == "" {
				note = "system keychain unavailable"
			}
			out = append(out, &protocol.DoctorCheck{
				Id:      "security.keychain",
				Group:   GroupSecuritySandbox,
				Title:   "Secret storage backend",
				Status:  protocol.DoctorStatusWarn,
				Summary: fmt.Sprintf("Using mode-0600 file fallback (%s)", note),
				Fix:     "Ensure the OS system keychain / Secret Service is unlocked and unset MAKO_KEYCHAIN=file if set",
			})
		} else {
			out = append(out, &protocol.DoctorCheck{
				Id:      "security.keychain",
				Group:   GroupSecuritySandbox,
				Title:   "Secret storage backend",
				Status:  protocol.DoctorStatusOK,
				Summary: fmt.Sprintf("System keychain active (%s)", opts.Live.SecretStore),
			})
		}
	} else {
		probe := opts.KeychainProbe
		if probe == nil {
			probe = defaultKeychainProbe
		}
		storeName, fileOnly, err := probe(ctx)
		switch {
		case fileOnly:
			out = append(out, &protocol.DoctorCheck{
				Id:      "security.keychain",
				Group:   GroupSecuritySandbox,
				Title:   "Secret storage backend",
				Status:  protocol.DoctorStatusWarn,
				Summary: "Using mode-0600 file store (MAKO_KEYCHAIN=file)",
				Fix:     "Unset MAKO_KEYCHAIN to store secrets in the OS system keychain",
			})
		case err != nil:
			out = append(out, &protocol.DoctorCheck{
				Id:      "security.keychain",
				Group:   GroupSecuritySandbox,
				Title:   "Secret storage backend",
				Status:  protocol.DoctorStatusWarn,
				Summary: fmt.Sprintf("System keychain unavailable (%v); falling back to mode-0600 file store", err),
				Fix:     "Unlock the OS keychain or configure D-Bus Secret Service on headless Linux",
			})
		default:
			out = append(out, &protocol.DoctorCheck{
				Id:      "security.keychain",
				Group:   GroupSecuritySandbox,
				Title:   "Secret storage backend",
				Status:  protocol.DoctorStatusOK,
				Summary: fmt.Sprintf("System keychain available (%s)", storeName),
			})
		}
	}

	// OS sandbox backend
	out = append(out, checkOSSandbox(cfg))

	// MAKO_HOME permissions (0700 on Unix)
	perm, badOwner, insecure, isSymlink, exists, err := checkDirPerms0700(makoDir)
	switch {
	case err != nil:
		out = append(out, &protocol.DoctorCheck{
			Id:      "security.mako_home_perms",
			Group:   GroupSecuritySandbox,
			Title:   "MAKO_HOME permissions",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("Cannot inspect MAKO_HOME (%s): %v", makoDir, err),
			Fix:     fmt.Sprintf("Verify directory existence and permissions on %s", makoDir),
		})
	case !exists:
		out = append(out, &protocol.DoctorCheck{
			Id:      "security.mako_home_perms",
			Group:   GroupSecuritySandbox,
			Title:   "MAKO_HOME permissions",
			Status:  protocol.DoctorStatusOK,
			Summary: "MAKO_HOME not initialized yet (created 0700 on first write)",
		})
	case isSymlink:
		out = append(out, &protocol.DoctorCheck{
			Id:      "security.mako_home_perms",
			Group:   GroupSecuritySandbox,
			Title:   "MAKO_HOME permissions",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("MAKO_HOME (%s) is a symbolic link", makoDir),
			Fix:     "Point MAKO_HOME at a real directory owned exclusively by the current user",
		})
	case badOwner:
		out = append(out, &protocol.DoctorCheck{
			Id:      "security.mako_home_perms",
			Group:   GroupSecuritySandbox,
			Title:   "MAKO_HOME permissions",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("MAKO_HOME (%s) is not owned by the current user", makoDir),
			Fix:     fmt.Sprintf("Fix ownership on %s and run 'chmod 700 %s'", makoDir, makoDir),
		})
	case insecure:
		out = append(out, &protocol.DoctorCheck{
			Id:      "security.mako_home_perms",
			Group:   GroupSecuritySandbox,
			Title:   "MAKO_HOME permissions",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("MAKO_HOME (%s) has overly permissive mode %04o (expected 0700)", makoDir, perm),
			Fix:     fmt.Sprintf("Run 'chmod 700 %s' to protect node keys and session tokens", makoDir),
		})
	default:
		summary := "MAKO_HOME directory permissions are restricted (0700)"
		if runtime.GOOS == "windows" {
			summary = "MAKO_HOME directory is present"
		}
		out = append(out, &protocol.DoctorCheck{
			Id:      "security.mako_home_perms",
			Group:   GroupSecuritySandbox,
			Title:   "MAKO_HOME permissions",
			Status:  protocol.DoctorStatusOK,
			Summary: summary,
		})
	}

	return out
}

func configuredSandboxedAgents(cfg *config.Config) (enabled []string, invalid []string) {
	if cfg == nil {
		return nil, nil
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Agents)) {
		a := cfg.Agents[name]
		sb, err := a.EffectiveSandbox()
		if err != nil {
			invalid = append(invalid, fmt.Sprintf("%s (%v)", name, err))
		} else if sb != "" {
			enabled = append(enabled, name)
		}
		for _, p := range a.Profiles {
			psb, perr := p.EffectiveSandbox(a)
			if perr != nil {
				invalid = append(invalid, fmt.Sprintf("%s/%s (%v)", name, p.Name, perr))
			} else if psb != "" && sb == "" {
				enabled = append(enabled, name+"/"+p.Name)
			}
		}
	}
	return enabled, invalid
}

func checkOSSandbox(cfg *config.Config) *protocol.DoctorCheck {
	enabledAgents, invalidAgents := configuredSandboxedAgents(cfg)
	if len(invalidAgents) > 0 {
		return &protocol.DoctorCheck{
			Id:      "security.sandbox",
			Group:   GroupSecuritySandbox,
			Title:   "OS workspace sandbox",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("Invalid agent sandbox configuration: %s", strings.Join(invalidAgents, "; ")),
			Fix:     "Correct agents.<name>.sandbox settings in config.json or Settings ▸ Agents",
		}
	}

	switch runtime.GOOS {
	case "darwin":
		if err := sandbox.Supported(); err != nil {
			return &protocol.DoctorCheck{
				Id:      "security.sandbox",
				Group:   GroupSecuritySandbox,
				Title:   "OS workspace sandbox",
				Status:  protocol.DoctorStatusFail,
				Summary: fmt.Sprintf("macOS Seatbelt sandbox unavailable: %v", err),
				Fix:     "Verify /usr/bin/sandbox-exec is present on macOS",
			}
		}
		return &protocol.DoctorCheck{
			Id:      "security.sandbox",
			Group:   GroupSecuritySandbox,
			Title:   "OS workspace sandbox",
			Status:  protocol.DoctorStatusOK,
			Summary: "macOS Seatbelt (/usr/bin/sandbox-exec) available",
		}
	case "linux":
		var primitives []string
		if _, err := exec.LookPath("bwrap"); err == nil {
			primitives = append(primitives, "bwrap")
		}
		if lsm, err := os.ReadFile("/sys/kernel/security/lsm"); err == nil && strings.Contains(string(lsm), "landlock") {
			primitives = append(primitives, "landlock")
		}
		primNote := "none detected"
		if len(primitives) > 0 {
			primNote = strings.Join(primitives, ", ")
		}
		if len(enabledAgents) > 0 {
			return &protocol.DoctorCheck{
				Id:      "security.sandbox",
				Group:   GroupSecuritySandbox,
				Title:   "OS workspace sandbox",
				Status:  protocol.DoctorStatusFail,
				Summary: fmt.Sprintf("Workspace sandboxing configured for %s, but Linux lacks macOS Seatbelt support (primitives: %s)", strings.Join(enabledAgents, ", "), primNote),
				Fix:     "Disable agent workspace sandboxing on this Linux node or run agents inside a container/VM boundary",
			}
		}
		return &protocol.DoctorCheck{
			Id:      "security.sandbox",
			Group:   GroupSecuritySandbox,
			Title:   "OS workspace sandbox",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("Workspace sandboxing off (macOS Seatbelt only; Linux primitives: %s)", primNote),
		}
	default:
		if len(enabledAgents) > 0 {
			return &protocol.DoctorCheck{
				Id:      "security.sandbox",
				Group:   GroupSecuritySandbox,
				Title:   "OS workspace sandbox",
				Status:  protocol.DoctorStatusFail,
				Summary: fmt.Sprintf("Workspace sandboxing configured for %s, which is unsupported on %s", strings.Join(enabledAgents, ", "), runtime.GOOS),
				Fix:     "Disable agent workspace sandboxing on this platform",
			}
		}
		return &protocol.DoctorCheck{
			Id:      "security.sandbox",
			Group:   GroupSecuritySandbox,
			Title:   "OS workspace sandbox",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("Workspace sandboxing off (not supported on %s)", runtime.GOOS),
		}
	}
}

type pluginHealthRank int

const (
	pluginRankValid pluginHealthRank = iota + 1
	pluginRankLegacy
	pluginRankBroken
)

type pluginHealthRecord struct {
	rank   pluginHealthRank
	detail string
}

func checkPluginsAndMetaPrompts(makoDir string, live *LiveDaemonSnapshot) []*protocol.DoctorCheck {
	var out []*protocol.DoctorCheck

	pluginRecords := map[string]pluginHealthRecord{}
	recordPlugin := func(id string, rank pluginHealthRank, detail string) {
		if id == "" {
			return
		}
		cur, exists := pluginRecords[id]
		if !exists || rank > cur.rank || (rank == cur.rank && cur.detail == "" && detail != "") {
			pluginRecords[id] = pluginHealthRecord{rank: rank, detail: detail}
		}
	}

	if live != nil {
		for _, p := range live.Plugins {
			if p.State == protocol.PluginFailed || p.Error != "" {
				if strings.Contains(strings.ToLower(p.Error), "legacy plugin api 1") {
					recordPlugin(p.ID, pluginRankLegacy, "")
				} else {
					recordPlugin(p.ID, pluginRankBroken, cmp.Or(p.Error, p.State))
				}
			} else {
				recordPlugin(p.ID, pluginRankValid, "")
			}
		}
	}

	makoRoot, makoRootErr := openConfinedDirRoot(makoDir)
	if makoRootErr == nil {
		defer makoRoot.Close()
	}

	// Inspect on-disk plugin directories exclusively through confined os.Root
	// handles so symlinks or FIFOs inside $MAKO_HOME/plugins are caught safely.
	if makoRoot != nil {
		if lfi, lerr := makoRoot.Lstat("plugins"); lerr == nil {
			if lfi.Mode()&os.ModeSymlink != 0 {
				recordPlugin("plugins", pluginRankBroken, "plugins directory is a symbolic link")
			} else if lfi.IsDir() {
				if pluginsRoot, perr := openConfinedSubdir(makoRoot, "plugins"); perr == nil {
					if entries, derr := readConfinedDirEntries(pluginsRoot); derr == nil {
						for _, entry := range entries {
							name := entry.Name()
							if strings.HasPrefix(name, ".") {
								continue
							}
							efi, eerr := pluginsRoot.Lstat(name)
							if eerr != nil {
								continue
							}
							if efi.Mode()&os.ModeSymlink != 0 {
								recordPlugin(name, pluginRankBroken, "plugin directory is a symbolic link")
								continue
							}
							if !efi.IsDir() {
								continue
							}
							plugRoot, subErr := openConfinedSubdir(pluginsRoot, name)
							if subErr != nil {
								recordPlugin(name, pluginRankBroken, subErr.Error())
								continue
							}
							raw, rerr := readConfinedRegularFile(plugRoot, manifest.ManifestName, maxPluginManifestBytes)
							if rerr != nil {
								_ = plugRoot.Close()
								if errors.Is(rerr, os.ErrNotExist) {
									recordPlugin(name, pluginRankBroken, fmt.Sprintf("missing %s", manifest.ManifestName))
								} else {
									recordPlugin(name, pluginRankBroken, rerr.Error())
								}
								continue
							}
							m, merr := manifest.ParseManifest(raw)
							if merr != nil {
								_ = plugRoot.Close()
								if _, isLegacy := errors.AsType[*manifest.LegacyAPIError](merr); isLegacy {
									recordPlugin(name, pluginRankLegacy, "")
								} else {
									recordPlugin(name, pluginRankBroken, merr.Error())
								}
								continue
							}
							if serr := statConfinedRegularRel(plugRoot, m.Entry); serr != nil {
								_ = plugRoot.Close()
								recordPlugin(m.ID, pluginRankBroken, fmt.Sprintf("invalid or missing entry %s: %v", m.Entry, serr))
								continue
							}
							_ = plugRoot.Close()
							recordPlugin(m.ID, pluginRankValid, "")
						}
					}
					_ = pluginsRoot.Close()
				}
			}
		}
	}

	var validPlugins, legacyPlugins, brokenPlugins []string
	for _, id := range slices.Sorted(maps.Keys(pluginRecords)) {
		rec := pluginRecords[id]
		switch rec.rank {
		case pluginRankBroken:
			brokenPlugins = append(brokenPlugins, fmt.Sprintf("%s (%s)", id, cmp.Or(rec.detail, "broken")))
		case pluginRankLegacy:
			legacyPlugins = append(legacyPlugins, id)
		default:
			validPlugins = append(validPlugins, id)
		}
	}

	switch {
	case len(brokenPlugins) > 0:
		out = append(out, &protocol.DoctorCheck{
			Id:      "plugins.health",
			Group:   GroupPluginsPrompts,
			Title:   "Plugins health",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("%d broken plugin(s): %s", len(brokenPlugins), strings.Join(brokenPlugins, "; ")),
			Fix:     "Fix plugin.toml / entry files or disable broken plugins with 'mako plugins disable <id>'",
		})
	case len(legacyPlugins) > 0:
		out = append(out, &protocol.DoctorCheck{
			Id:      "plugins.health",
			Group:   GroupPluginsPrompts,
			Title:   "Plugins health",
			Status:  protocol.DoctorStatusWarn,
			Summary: fmt.Sprintf("%d legacy API v1 plugin(s) require migration: %s", len(legacyPlugins), strings.Join(legacyPlugins, ", ")),
			Fix:     "Run 'mako plugins migrate' to upgrade legacy api = 1 plugins to API v2",
		})
	default:
		out = append(out, &protocol.DoctorCheck{
			Id:      "plugins.health",
			Group:   GroupPluginsPrompts,
			Title:   "Plugins health",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("%d healthy plugin(s) installed", len(validPlugins)),
		})
	}

	// Meta prompts & legacy v1 templates check (strictly through confined makoRoot).
	var brokenMeta, legacyMeta []string
	validMetaCount := 0
	metaDirSafe := true
	templatesDirSafe := false

	if makoRoot != nil {
		if lfi, lerr := makoRoot.Lstat("meta-prompts"); lerr == nil {
			if lfi.Mode()&os.ModeSymlink != 0 {
				metaDirSafe = false
				brokenMeta = append(brokenMeta, "meta-prompts (symbolic link rejected)")
			} else if lfi.IsDir() {
				if metaRoot, merr := openConfinedSubdir(makoRoot, "meta-prompts"); merr == nil {
					if entries, derr := readConfinedDirEntries(metaRoot); derr == nil {
						for _, entry := range entries {
							if !strings.HasSuffix(entry.Name(), ".md") {
								continue
							}
							name := strings.TrimSuffix(entry.Name(), ".md")
							efi, eerr := metaRoot.Lstat(entry.Name())
							if eerr != nil {
								brokenMeta = append(brokenMeta, fmt.Sprintf("%s (%v)", name, eerr))
								continue
							}
							if efi.IsDir() {
								continue
							}
							raw, rerr := readConfinedRegularFile(metaRoot, entry.Name(), maxMetaPromptFileBytes)
							if rerr != nil {
								brokenMeta = append(brokenMeta, fmt.Sprintf("%s (%v)", name, rerr))
								continue
							}
							if _, perr := metaspec.ParseStatic(name, raw); perr != nil {
								brokenMeta = append(brokenMeta, fmt.Sprintf("%s (%v)", name, perr))
								continue
							}
							validMetaCount++
						}
					}
					_ = metaRoot.Close()
				}
			}
		}
		if lfi, lerr := makoRoot.Lstat("templates"); lerr == nil {
			if lfi.Mode()&os.ModeSymlink != 0 {
				brokenMeta = append(brokenMeta, "templates (symbolic link rejected)")
			} else if lfi.IsDir() {
				if tmplRoot, terr := openConfinedSubdir(makoRoot, "templates"); terr == nil {
					templatesDirSafe = dirTreeHasNoSymlinks(tmplRoot, 3)
					_ = tmplRoot.Close()
				}
			}
		}
	}

	if makoRoot != nil && metaDirSafe && templatesDirSafe {
		legacyTemplatesDir := filepath.Join(makoDir, "templates")
		metaPromptsDir := filepath.Join(makoDir, "meta-prompts")
		if rep, merr := migrate.MigrateUserDir(legacyTemplatesDir, metaPromptsDir, "", migrate.Options{DryRun: true}); merr == nil {
			for _, item := range rep.Items {
				if item.Kind == migrate.KindMetaPrompt && (item.Status == migrate.StatusMigrated || item.Status == migrate.StatusNeedsAgent) {
					legacyMeta = appendUnique(legacyMeta, item.Name)
				}
			}
		}
	}

	switch {
	case len(brokenMeta) > 0:
		out = append(out, &protocol.DoctorCheck{
			Id:      "metaprompts.health",
			Group:   GroupPluginsPrompts,
			Title:   "Meta Prompts health",
			Status:  protocol.DoctorStatusFail,
			Summary: fmt.Sprintf("%d invalid meta prompt(s): %s", len(brokenMeta), strings.Join(brokenMeta, "; ")),
			Fix:     "Run 'mako meta check' to inspect and fix invalid meta prompts",
		})
	case len(legacyMeta) > 0:
		out = append(out, &protocol.DoctorCheck{
			Id:      "metaprompts.health",
			Group:   GroupPluginsPrompts,
			Title:   "Meta Prompts health",
			Status:  protocol.DoctorStatusWarn,
			Summary: fmt.Sprintf("%d legacy v1 template(s) pending migration: %s", len(legacyMeta), strings.Join(legacyMeta, ", ")),
			Fix:     "Run 'mako meta migrate' to upgrade legacy v1 prompt templates to Meta Prompts v2",
		})
	default:
		out = append(out, &protocol.DoctorCheck{
			Id:      "metaprompts.health",
			Group:   GroupPluginsPrompts,
			Title:   "Meta Prompts health",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("%d user meta prompt(s) valid", validMetaCount),
		})
	}

	return out
}

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

func defaultSSHProbe(ctx context.Context, host config.SSHHost) SSHProbeOutcome {
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	probe, err := sshremote.TestConnection(probeCtx, host)
	if err != nil {
		return SSHProbeOutcome{Err: err}
	}
	var remoteVer string
	var verErr error
	if probe.MakodPath != "" {
		remoteVer, verErr = sshremote.InstalledMakodVersion(probeCtx, host, "", probe.MakodPath)
	}
	return SSHProbeOutcome{
		Probe:          probe,
		RemoteVersion:  remoteVer,
		RemoteVerError: verErr,
	}
}

func checkSSHHosts(ctx context.Context, cfg *config.Config, clientVer string, opts Options) []*protocol.DoctorCheck {
	if cfg == nil || len(cfg.SSHHosts) == 0 {
		if opts.IncludeSSH {
			return []*protocol.DoctorCheck{{
				Id:      "ssh.hosts",
				Group:   GroupSSHHosts,
				Title:   "Configured SSH hosts",
				Status:  protocol.DoctorStatusOK,
				Summary: "No SSH hosts configured",
			}}
		}
		return nil
	}

	var enabled []config.SSHHost
	for _, h := range cfg.SSHHosts {
		if !h.Disabled {
			enabled = append(enabled, h)
		}
	}

	if !opts.IncludeSSH {
		return []*protocol.DoctorCheck{{
			Id:      "ssh.hosts",
			Group:   GroupSSHHosts,
			Title:   "Configured SSH hosts",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("%d SSH host(s) configured (%d enabled; pass --ssh to probe reachability and remote makod parity)", len(cfg.SSHHosts), len(enabled)),
		}}
	}

	if len(enabled) == 0 {
		return []*protocol.DoctorCheck{{
			Id:      "ssh.hosts",
			Group:   GroupSSHHosts,
			Title:   "Configured SSH hosts",
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("%d SSH host(s) configured (all disabled)", len(cfg.SSHHosts)),
		}}
	}

	prober := opts.SSHProber
	if prober == nil {
		prober = defaultSSHProbe
	}

	outcomes := make([]SSHProbeOutcome, len(enabled))
	var wg sync.WaitGroup
	for i, h := range enabled {
		wg.Add(1)
		go func(idx int, host config.SSHHost) {
			defer wg.Done()
			outcomes[idx] = prober(ctx, host)
		}(i, h)
	}
	wg.Wait()

	out := make([]*protocol.DoctorCheck, 0, len(enabled))
	for i, h := range enabled {
		res := outcomes[i]
		label := h.DisplayName()
		checkID := "ssh.host." + cmp.Or(h.ID, h.Host)
		if res.Err != nil {
			out = append(out, &protocol.DoctorCheck{
				Id:      checkID,
				Group:   GroupSSHHosts,
				Title:   fmt.Sprintf("SSH host %s", label),
				Status:  protocol.DoctorStatusFail,
				Summary: fmt.Sprintf("Unreachable: %v", res.Err),
				Fix:     fmt.Sprintf("Run 'mako ssh test %s' to troubleshoot SSH connectivity and credentials", cmp.Or(h.Name, h.Host)),
			})
			continue
		}
		mode := strings.ToLower(strings.TrimSpace(h.Mode))
		if res.Probe.MakodPath == "" {
			if mode == "direct" {
				out = append(out, &protocol.DoctorCheck{
					Id:      checkID,
					Group:   GroupSSHHosts,
					Title:   fmt.Sprintf("SSH host %s", label),
					Status:  protocol.DoctorStatusOK,
					Summary: fmt.Sprintf("Reachable (%s/%s, direct mode, %dms)", res.Probe.OS, res.Probe.Arch, res.Probe.Latency.Milliseconds()),
				})
			} else {
				out = append(out, &protocol.DoctorCheck{
					Id:      checkID,
					Group:   GroupSSHHosts,
					Title:   fmt.Sprintf("SSH host %s", label),
					Status:  protocol.DoctorStatusWarn,
					Summary: fmt.Sprintf("Reachable (%s/%s), but remote makod is not installed", res.Probe.OS, res.Probe.Arch),
					Fix:     fmt.Sprintf("Run 'mako ssh install %s' to install makod on the remote host", cmp.Or(h.Name, h.Host)),
				})
			}
			continue
		}
		if res.RemoteVerError != nil {
			out = append(out, &protocol.DoctorCheck{
				Id:      checkID,
				Group:   GroupSSHHosts,
				Title:   fmt.Sprintf("SSH host %s", label),
				Status:  protocol.DoctorStatusWarn,
				Summary: fmt.Sprintf("Reachable (%s/%s), but failed to query remote makod version (%s): %v", res.Probe.OS, res.Probe.Arch, res.Probe.MakodPath, res.RemoteVerError),
				Fix:     fmt.Sprintf("Verify %s is executable or reinstall with 'mako ssh install %s'", res.Probe.MakodPath, cmp.Or(h.Name, h.Host)),
			})
			continue
		}
		if res.RemoteVersion != "" && clientVer != "" && res.RemoteVersion != clientVer {
			out = append(out, &protocol.DoctorCheck{
				Id:      checkID,
				Group:   GroupSSHHosts,
				Title:   fmt.Sprintf("SSH host %s", label),
				Status:  protocol.DoctorStatusWarn,
				Summary: fmt.Sprintf("Remote makod version %s differs from local %s", res.RemoteVersion, clientVer),
				Fix:     fmt.Sprintf("Run 'mako ssh install %s' to update remote makod", cmp.Or(h.Name, h.Host)),
			})
			continue
		}
		verNote := cmp.Or(res.RemoteVersion, "installed")
		out = append(out, &protocol.DoctorCheck{
			Id:      checkID,
			Group:   GroupSSHHosts,
			Title:   fmt.Sprintf("SSH host %s", label),
			Status:  protocol.DoctorStatusOK,
			Summary: fmt.Sprintf("Reachable (%s/%s, makod %s, %dms)", res.Probe.OS, res.Probe.Arch, verNote, res.Probe.Latency.Milliseconds()),
		})
	}
	return out
}
