// Package config loads and persists mako's node configuration.
package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Version is the build version, overridable at link time.
var Version = "0.1.0-dev"

// UpdateFeedURL is the Sparkle 2 appcast.xml URL for desktop auto-updates,
// overridable at link time.
var UpdateFeedURL = "https://github.com/ironpark/mako/releases/latest/download/appcast.xml"

// UpdatePublicKey is the base64-encoded 32-byte Ed25519 public key
// (SUPublicEDKey) used to verify signed update archives, injected at link time
// for release builds. Empty leaves auto-updates unconfigured.
var UpdatePublicKey = ""

// ServiceType is the Bonjour/mDNS service advertised by every daemon.
const ServiceType = "_mako._udp"

// Config is the on-disk daemon configuration.
type Config struct {
	// NodeID uniquely identifies this daemon; generated once and persisted.
	NodeID string `json:"node_id"`
	// Name is the human-readable node name, defaulting to the hostname.
	Name string `json:"name"`
	// Domain is the mDNS domain to advertise and browse in.
	Domain string `json:"domain"`
	// Peers are statically configured peer addresses, always dialed.
	Peers []string `json:"peers"`
	// Discovery toggles the automatic peer discovery backends.
	Discovery Discovery `json:"discovery"`
	// SSHKey is an SSH public key whose owner vouches for this node: its
	// private half in the SSH agent, or beside it without a passphrase.
	// Nodes that let the key in let this node in, as do the other nodes
	// it vouches for. Left out, it is DefaultSSHKey; empty for none.
	SSHKey string `json:"ssh_key"`
	// P2P is how the daemon links to its peers over IVNP.
	P2P P2P `json:"p2p"`
	// AHP serves this node's sessions to Agent Host Protocol clients. It
	// is off until Listen is set.
	AHP AHP `json:"ahp,omitzero"`
	// Agents are how this node launches each agent by name: its command,
	// default flags and environment, and its profiles. A built-in left out
	// launches with its default command.
	Agents map[string]agentspec.Agent `json:"agents,omitempty"`
	// IsolateHome puts every supported agent's settings and Mako sessions
	// under ~/.mako/home/<agent> instead of the user's default home directory.
	IsolateHome bool `json:"isolate_home,omitempty"`
	// Shell is how this node starts its shell, which is not an agent:
	// the user's login shell unless it names another program.
	Shell agentspec.Shell `json:"shell,omitzero"`
	// ContextServers configure the MCP servers this node's claude and
	// codex sessions get, by server ID: those of the Zed extensions
	// installed, which are on unless turned off here, and the user's own.
	ContextServers map[string]mcp.Server `json:"context_servers,omitempty"`
	// Devices are the devices attached to this node that it lends to the
	// nodes it lets in. See docs/devices.md.
	Devices Devices `json:"devices,omitzero"`
	// Workspace is how the node shares the workspace: its spaces,
	// projects and layouts.
	Workspace Workspace `json:"workspace,omitzero"`
	// Decision configures the default provider and model used by decision
	// model calls in meta prompts.
	Decision Decision `json:"decision,omitzero"`
	// TextModel configures an optional node-local lightweight text-generation
	// model for housekeeping tasks (session titles, branch names, commit
	// messages, PR descriptions). Never synced over P2P.
	TextModel TextModel `json:"text_model,omitzero"`
	// Handoff configures mid-session agent switching context handoffs.
	Handoff Handoff `json:"handoff,omitzero"`
	// ProjectDirs are the node's default project storage locations (e.g.
	// ~/Projects, ~/Work). Multiple folders may be configured; the first is
	// used as the default clone destination when adding a project by Git URL.
	ProjectDirs []string `json:"project_dirs,omitempty"`
	// SSHHosts are remote machines reached over OpenSSH without requiring
	// IVNP connectivity.
	SSHHosts []SSHHost `json:"ssh_hosts,omitempty"`
	// Restore configures automatic session and trusted program restoration
	// across daemon restarts (OSC 7577 and opt-in foreground detection).
	Restore Restore `json:"restore,omitzero"`
	// AutoNameSessions enables opt-in automatic session naming for unnamed
	// agent sessions from their initial task prompt or rename_session tool.
	AutoNameSessions bool `json:"auto_name_sessions,omitempty"`
	// AdaptiveTitles keeps automatic session names on the current topic: it
	// turns automatic naming on and lets later prompts change the name. Names
	// the user chose are never changed.
	AdaptiveTitles bool `json:"adaptive_titles,omitempty"`
	// FollowUp is what sending a message does while an agent works:
	// FollowUpSteer (also "") hands it to the running turn, FollowUpQueue
	// holds it for the next one.
	FollowUp string `json:"follow_up,omitempty"`
	// AgentMCPMode controls how Mako's built-in agent MCP server exposes tools:
	// "tools" (default, discrete MCP tools), "hybrid" (discrete + Code Mode),
	// or "code" (only search_mako_api and run_mako_script).
	AgentMCPMode string `json:"agent_mcp_mode,omitempty"`
	// PprofAddr serves makod's Go net/http/pprof endpoints on a loopback
	// host:port (for example "127.0.0.1:6061"). Node-local; never synced over P2P.
	PprofAddr string `json:"pprof_addr,omitempty"`
	// Limits configures optional node-local resource caps (maximum concurrent
	// sessions and maximum detached session output log size). Never synced over P2P.
	Limits Limits `json:"limits,omitzero"`
	// JSRuntime configures optional node-local QuickJS execution budgets and
	// compiled artifact cache epoch for plugins, Code Mode, and Meta Prompts.
	// Never synced over P2P.
	JSRuntime JSRuntimeConfig `json:"js_runtime,omitzero"`
}

// JSRuntimeBudget overrides resource limits for one embedded QuickJS runtime.
// Zero fields use that runtime's built-in defaults.
type JSRuntimeBudget struct {
	MemoryMiB          int `json:"memory_mib,omitempty"`
	StackKiB           int `json:"stack_kib,omitempty"`
	CPUTimeoutSec      int `json:"cpu_timeout_sec,omitempty"`
	WallTimeoutSec     int `json:"wall_timeout_sec,omitempty"`
	MaxConcurrentCalls int `json:"max_concurrent_calls,omitempty"`
}

// Validate checks that any non-zero budget values are within safe bounds.
func (b JSRuntimeBudget) Validate(prefix string) error {
	if b.MemoryMiB != 0 && (b.MemoryMiB < 8 || b.MemoryMiB > 1024) {
		return fmt.Errorf("%s.memory_mib must be 0 or 8..1024 (got %d)", prefix, b.MemoryMiB)
	}
	if b.StackKiB != 0 && (b.StackKiB < 128 || b.StackKiB > 16384) {
		return fmt.Errorf("%s.stack_kib must be 0 or 128..16384 (got %d)", prefix, b.StackKiB)
	}
	if b.CPUTimeoutSec != 0 && (b.CPUTimeoutSec < 1 || b.CPUTimeoutSec > 120) {
		return fmt.Errorf("%s.cpu_timeout_sec must be 0 or 1..120 (got %d)", prefix, b.CPUTimeoutSec)
	}
	if b.WallTimeoutSec != 0 && (b.WallTimeoutSec < 1 || b.WallTimeoutSec > 600) {
		return fmt.Errorf("%s.wall_timeout_sec must be 0 or 1..600 (got %d)", prefix, b.WallTimeoutSec)
	}
	if b.MaxConcurrentCalls != 0 && (b.MaxConcurrentCalls < 1 || b.MaxConcurrentCalls > 64) {
		return fmt.Errorf("%s.max_concurrent_calls must be 0 or 1..64 (got %d)", prefix, b.MaxConcurrentCalls)
	}
	return nil
}

// JSRuntimeConfig configures node-local QuickJS budgets and cache invalidation.
type JSRuntimeConfig struct {
	Plugin     JSRuntimeBudget `json:"plugin,omitzero"`
	CodeMode   JSRuntimeBudget `json:"code_mode,omitzero"`
	MetaPrompt JSRuntimeBudget `json:"meta_prompt,omitzero"`
	// CacheEpoch lets older clients request eviction after clearing the cache.
	// Current clients use the local JSCacheRequest RPC.
	CacheEpoch int64 `json:"cache_epoch,omitempty"`
}

// Validate checks all runtime budget overrides.
func (j JSRuntimeConfig) Validate() error {
	if err := j.Plugin.Validate("js_runtime.plugin"); err != nil {
		return err
	}
	if err := j.CodeMode.Validate("js_runtime.code_mode"); err != nil {
		return err
	}
	if err := j.MetaPrompt.Validate("js_runtime.meta_prompt"); err != nil {
		return err
	}
	if j.CacheEpoch < 0 {
		return fmt.Errorf("js_runtime.cache_epoch must be >= 0 (got %d)", j.CacheEpoch)
	}
	return nil
}

// Limits configures node-local daemon resource guardrails. Never synced over P2P.
type Limits struct {
	// MaxSessions caps concurrent active local sessions (0 for unlimited).
	MaxSessions int `json:"max_sessions,omitempty"`
	// MaxDetachedLogBytes caps per-session detached output retention in bytes:
	//   - PTY sessions: mako-core detached byte replay ring (0 uses 4 MiB
	//     DefaultRingSize) and makod's in-memory VT scrollback buffer.
	//   - Exec/stdio cores: mako-core stderr diagnostic ring (up to 64 KiB)
	//     and stdio ACP detached RPC queue (0 uses 8 MiB default, min 64 KiB).
	MaxDetachedLogBytes int64 `json:"max_detached_log_bytes,omitempty"`
}

// Validate checks that resource limit values are non-negative.
func (l Limits) Validate() error {
	if l.MaxSessions < 0 {
		return fmt.Errorf("limits.max_sessions must be >= 0 (got %d)", l.MaxSessions)
	}
	if l.MaxDetachedLogBytes < 0 {
		return fmt.Errorf("limits.max_detached_log_bytes must be >= 0 (got %d)", l.MaxDetachedLogBytes)
	}
	return nil
}

// ValidatePprofAddr checks that addr is empty or a loopback host:port suitable
// for binding makod's development pprof server without exposing it on the network.
func ValidatePprofAddr(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("pprof address must be host:port (for example 127.0.0.1:6061): %w", err)
	}
	if port == "" {
		return "", fmt.Errorf("pprof address %q must include a port", addr)
	}
	if _, err := strconv.Atoi(port); err != nil {
		return "", fmt.Errorf("pprof address %q has invalid port %q", addr, port)
	}
	if strings.EqualFold(host, "localhost") {
		return net.JoinHostPort("localhost", port), nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return "", fmt.Errorf("pprof address %q must bind a loopback host (127.0.0.1, ::1, or localhost)", addr)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

// Decision configures the default provider and model for decision calls.
type Decision struct {
	Provider string            `json:"provider,omitempty"`
	Model    string            `json:"model,omitempty"`
	Models   map[string]string `json:"models,omitempty"`
}

// TextModel configures an optional node-local lightweight text-generation model
// for housekeeping tasks. Never synced over P2P.
type TextModel struct {
	Provider  string         `json:"provider,omitempty"`
	BaseURL   string         `json:"base_url,omitempty"`
	Model     string         `json:"model,omitempty"`
	APIKeyEnv string         `json:"api_key_env,omitempty"`
	Tasks     TextModelTasks `json:"tasks,omitzero"`

	decodeErr string
	rawJSON   json.RawMessage
}

type textModelFields struct {
	Provider  string         `json:"provider,omitempty"`
	BaseURL   string         `json:"base_url,omitempty"`
	Model     string         `json:"model,omitempty"`
	APIKeyEnv string         `json:"api_key_env,omitempty"`
	Tasks     TextModelTasks `json:"tasks,omitzero"`
}

// DecodeError returns a sanitized structural error recorded when decoding a
// malformed hand-edited text_model JSON section, or "" when valid/empty.
func (tm TextModel) DecodeError() string { return tm.decodeErr }

// IsZero reports whether tm has no configured fields and no preserved malformed
// JSON payload, allowing encoding/json omitzero to omit empty text_model blocks.
func (tm TextModel) IsZero() bool {
	return tm.Provider == "" &&
		tm.BaseURL == "" &&
		tm.Model == "" &&
		tm.APIKeyEnv == "" &&
		tm.Tasks.SessionTitle == nil &&
		tm.Tasks.BranchName == nil &&
		tm.Tasks.CommitMessage == nil &&
		tm.Tasks.PRDescription == nil &&
		tm.decodeErr == "" &&
		len(tm.rawJSON) == 0
}

// UnmarshalJSON decodes text_model independently so a structurally malformed
// hand-edited section (e.g. wrong field types) disables only text_model and
// records a sanitized DecodeError instead of failing startup or hot-reload.
func (tm *TextModel) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*tm = TextModel{}
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		*tm = TextModel{
			decodeErr: "invalid text_model section: expected a JSON object",
			rawJSON:   bytes.Clone(trimmed),
		}
		return nil
	}
	if len(obj) == 0 {
		*tm = TextModel{}
		return nil
	}
	var f textModelFields
	if err := json.Unmarshal(trimmed, &f); err != nil {
		var typeErr *json.UnmarshalTypeError
		msg := "invalid text_model section: check field types"
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			msg = fmt.Sprintf("invalid text_model.%s: expected %s", typeErr.Field, typeErr.Type.String())
		}
		*tm = TextModel{
			decodeErr: msg,
			rawJSON:   bytes.Clone(trimmed),
		}
		return nil
	}
	*tm = TextModel{
		Provider:  f.Provider,
		BaseURL:   f.BaseURL,
		Model:     f.Model,
		APIKeyEnv: f.APIKeyEnv,
		Tasks:     f.Tasks,
	}
	return nil
}

// MarshalJSON preserves a malformed hand-edited text_model block verbatim on
// unrelated config saves until the user fixes or clears it via SetTextModel.
func (tm TextModel) MarshalJSON() ([]byte, error) {
	if tm.decodeErr != "" && len(tm.rawJSON) > 0 && json.Valid(tm.rawJSON) {
		return bytes.Clone(tm.rawJSON), nil
	}
	return json.Marshal(textModelFields{
		Provider:  tm.Provider,
		BaseURL:   tm.BaseURL,
		Model:     tm.Model,
		APIKeyEnv: tm.APIKeyEnv,
		Tasks:     tm.Tasks,
	})
}

// TextModelTasks controls which housekeeping tasks may use TextModel.
// A nil pointer defaults to enabled when Provider and Model are configured.
type TextModelTasks struct {
	SessionTitle  *bool `json:"session_title,omitempty"`
	BranchName    *bool `json:"branch_name,omitempty"`
	CommitMessage *bool `json:"commit_message,omitempty"`
	PRDescription *bool `json:"pr_description,omitempty"`
}

// SessionTitleEnabled reports whether async session auto-title generation is enabled.
func (t TextModelTasks) SessionTitleEnabled() bool { return t.SessionTitle == nil || *t.SessionTitle }

// BranchNameEnabled reports whether worktree branch slug generation is enabled.
func (t TextModelTasks) BranchNameEnabled() bool { return t.BranchName == nil || *t.BranchName }

// CommitMessageEnabled reports whether commit message drafting is enabled.
func (t TextModelTasks) CommitMessageEnabled() bool {
	return t.CommitMessage == nil || *t.CommitMessage
}

// PRDescriptionEnabled reports whether PR title and description drafting is enabled.
func (t TextModelTasks) PRDescriptionEnabled() bool {
	return t.PRDescription == nil || *t.PRDescription
}

// Clone returns a deep copy of tm, duplicating pointer fields in Tasks.
func (tm TextModel) Clone() TextModel {
	out := tm
	out.Tasks = TextModelTasks{
		SessionTitle:  cloneBoolPtr(tm.Tasks.SessionTitle),
		BranchName:    cloneBoolPtr(tm.Tasks.BranchName),
		CommitMessage: cloneBoolPtr(tm.Tasks.CommitMessage),
		PRDescription: cloneBoolPtr(tm.Tasks.PRDescription),
	}
	out.rawJSON = bytes.Clone(tm.rawJSON)
	return out
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Handoff configures mid-session agent switching context handoff behavior.
type Handoff struct {
	// BudgetTokens is the target token budget for the inline context slice
	// passed to the new agent when switching mid-session. Zero defaults to
	// 16000 tokens.
	BudgetTokens int `json:"budget_tokens,omitempty"`
}

// Workspace configures how a node shares the workspace, plugins and agents.
type Workspace struct {
	// Sync shares the workspace with the peers the node and they let each
	// other in. Off, the daemon sends its own to none of them and takes
	// none of theirs; its front-ends still edit it, and its projects still
	// come of it. Left out, it is as the window's "Follow other nodes" was
	// set, which it took the place of: on, unless gui.json turned that off.
	Sync *bool `json:"sync,omitempty"`
	// SyncPlugins shares plugin registries, store installs, non-secret
	// settings, and disabled states across mutually trusted peers while
	// Sync is on. Nil defaults to true.
	SyncPlugins *bool `json:"sync_plugins,omitempty"`
	// SyncAgents shares agent definitions/profiles (without env), MCP
	// context servers (without command env), skill overrides, and user meta
	// prompts across mutually trusted peers while Sync is on. Nil defaults
	// to true.
	SyncAgents *bool `json:"sync_agents,omitempty"`
}

type guiSyncCacheEntry struct {
	modTime int64
	size    int64
	sync    bool
}

var (
	guiSyncCacheMu sync.Mutex
	guiSyncCache   = map[string]guiSyncCacheEntry{}
)

// Syncs reports whether the node shares its workspace; dir is the
// configuration directory, where gui.json is.
func (w Workspace) Syncs(dir string) bool {
	if w.Sync != nil {
		return *w.Sync
	}
	path := filepath.Join(dir, "gui.json")
	info, err := os.Stat(path)
	if err != nil {
		guiSyncCacheMu.Lock()
		delete(guiSyncCache, path)
		guiSyncCacheMu.Unlock()
		return true
	}
	modTime := info.ModTime().UnixNano()
	size := info.Size()
	guiSyncCacheMu.Lock()
	if ent, ok := guiSyncCache[path]; ok && ent.modTime == modTime && ent.size == size {
		guiSyncCacheMu.Unlock()
		return ent.sync
	}
	guiSyncCacheMu.Unlock()

	body, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	val := true
	var gui struct {
		SyncWorkspace *bool `json:"sync_workspace"`
	}
	if json.Unmarshal(body, &gui) == nil && gui.SyncWorkspace != nil {
		val = *gui.SyncWorkspace
	}
	guiSyncCacheMu.Lock()
	if len(guiSyncCache) > 64 {
		clear(guiSyncCache)
	}
	guiSyncCache[path] = guiSyncCacheEntry{modTime: modTime, size: size, sync: val}
	guiSyncCacheMu.Unlock()
	return val
}

// PluginsEnabled reports whether the per-feature plugin sync toggle is on
// (independent of the master Sync toggle).
func (w Workspace) PluginsEnabled() bool { return w.SyncPlugins == nil || *w.SyncPlugins }

// AgentsEnabled reports whether the per-feature agent sync toggle is on
// (independent of the master Sync toggle).
func (w Workspace) AgentsEnabled() bool { return w.SyncAgents == nil || *w.SyncAgents }

// SyncsPlugins reports whether this node replicates plugin registries, store
// installs, non-secret settings, and disabled states with mutually trusted peers.
func (w Workspace) SyncsPlugins(dir string) bool { return w.Syncs(dir) && w.PluginsEnabled() }

// SyncsAgents reports whether this node replicates agent definitions, MCP
// servers, skill overrides, and user meta prompts with mutually trusted peers.
func (w Workspace) SyncsAgents(dir string) bool { return w.Syncs(dir) && w.AgentsEnabled() }

// Devices configures the devices a node lends.
type Devices struct {
	// Share are the kinds of device the node lends: "adb". A node lists
	// its devices of every kind, but lends only these.
	Share []string `json:"share,omitempty"`
	// ADBServer is where this node's adb server listens, as host:port;
	// empty is 127.0.0.1 at ANDROID_ADB_SERVER_PORT, or 5037.
	ADBServer string `json:"adb_server,omitempty"`
}

// Shares reports whether the node lends devices of kind.
func (d Devices) Shares(kind string) bool { return slices.Contains(d.Share, kind) }

// AHP configures the daemon's Agent Host Protocol endpoint
// (docs/ahp.md). With Listen set, the daemon serves AHP over WebSocket on
// that address, with the token in ahp-token in its configuration
// directory, and on ahp.sock in its run directory.
type AHP struct {
	// Listen is a loopback host:port, as 127.0.0.1:8787. "" leaves the
	// endpoint off. With AllowRemote, it can also be one IP address of
	// this machine that is not loopback, as a tailnet address.
	Listen string `json:"listen,omitempty"`
	// AllowRemote lets Listen be an IP address that is not loopback, so
	// that other machines connect without a tunnel. Every interface
	// (0.0.0.0, ::) stays refused, and Listen needs a fixed port, not 0.
	AllowRemote bool `json:"allow_remote,omitempty"`
	// Origins are the browser origins, with scheme (http:// or https://)
	// and a path.Match host:port pattern, that may connect besides the
	// endpoint's own and the VS Code desktop origin (vscode-file://vscode-app).
	Origins []string `json:"origins,omitempty"`
	// Scope controls which sessions the endpoint mirrors: "local" (default)
	// mirrors only this node's sessions; "mesh" mirrors sessions across
	// every node the daemon reaches.
	Scope string `json:"scope,omitempty"`
	// AllowCreate lets AHP clients start sessions (createSession): a
	// session of an agent the node can start, in a folder of this machine.
	// It is off by default.
	AllowCreate bool `json:"allow_create,omitempty"`
}

// Participation modes for overlay transit on ivnp_net.
const (
	ParticipationOff         = "off"
	ParticipationLight       = "light"
	ParticipationWarm        = "warm"
	ParticipationContributor = "contributor"
)

// P2P configures the daemon's IVNP host, which its peers reach it on.
type P2P struct {
	// Disabled leaves the daemon without peers.
	Disabled bool `json:"disabled,omitempty"`
	// Listen is the address IVNP listens on, as host:port. When empty, the
	// local LAN network binds DefaultP2PPort and overlay networks share a
	// random ephemeral port. When explicit, all enabled networks share that
	// single TCP and UDP port.
	Listen string `json:"listen,omitempty"`
	// LAN enables local direct peer discovery and 0-hop LAN transport.
	// Nil defaults to true.
	LAN *bool `json:"lan,omitempty"`
	// I2PFallback enables the public I2P (netId=2) fallback overlay alongside
	// the official IVNP overlay (netId=105). Nil defaults to true.
	I2PFallback *bool `json:"i2p_fallback,omitempty"`
	// RelayedOnly disables direct 0-hop paths on ivnp_net and keeps ivnp_net
	// isolated from lan live stream roaming.
	RelayedOnly bool `json:"relayed_only,omitempty"`
	// Participation sets overlay transit contribution on ivnp_net (public i2p
	// fallback never contributes transit): "off", "light" (default), "warm", or "contributor".
	Participation string `json:"participation,omitempty"`
	// Relay is a legacy setting retained for migration compatibility: when
	// Participation is empty and Relay is true, EffectiveParticipation returns
	// "contributor".
	Relay bool `json:"relay,omitempty"`
	// Relays is a legacy libp2p setting retained only so startup can warn and
	// ignore it cleanly once on load.
	Relays []string `json:"relays,omitempty"`
	// Mesh joins a self-hosted dedicated IVNP network; off unless its
	// net_id is set.
	Mesh Mesh `json:"mesh,omitzero"`
}

// DefaultP2PPort is the default LAN port the daemon listens on for IVNP.
const DefaultP2PPort = 4243

// LANEnabled reports whether the local LAN direct network is enabled (default true).
func (p P2P) LANEnabled() bool { return p.LAN == nil || *p.LAN }

// I2PFallbackEnabled reports whether the public I2P fallback overlay is enabled (default true).
func (p P2P) I2PFallbackEnabled() bool { return p.I2PFallback == nil || *p.I2PFallback }

// NormalizeParticipation canonicalizes raw into one of the valid Participation*
// constants. Empty input returns ("", true). Unrecognized non-empty input
// returns (ParticipationLight, false).
func NormalizeParticipation(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case ParticipationOff:
		return ParticipationOff, true
	case ParticipationLight:
		return ParticipationLight, true
	case ParticipationWarm:
		return ParticipationWarm, true
	case ParticipationContributor:
		return ParticipationContributor, true
	default:
		return ParticipationLight, false
	}
}

// EffectiveParticipation returns the overlay transit participation mode.
// Explicit Participation (including "off") takes precedence over legacy Relay.
func (p P2P) EffectiveParticipation() string {
	if strings.TrimSpace(p.Participation) != "" {
		norm, _ := NormalizeParticipation(p.Participation)
		return norm
	}
	if p.Relay {
		return ParticipationContributor
	}
	return ParticipationLight
}

// HostPort is where IVNP listens: Listen's host and port, or every
// interface on DefaultP2PPort when it is empty. Non-empty hosts must be IP
// literals (or "localhost", normalized to "127.0.0.1").
func (p P2P) HostPort() (string, int, error) {
	if p.Listen == "" {
		return "", DefaultP2PPort, nil
	}
	host, port, err := net.SplitHostPort(p.Listen)
	if err != nil {
		return "", 0, fmt.Errorf("p2p.listen %q: %w", p.Listen, err)
	}
	if host != "" {
		if strings.EqualFold(host, "localhost") {
			host = "127.0.0.1"
		} else if ip, parseErr := netip.ParseAddr(host); parseErr != nil {
			return "", 0, fmt.Errorf("p2p.listen %q: host must be an IP address", p.Listen)
		} else {
			host = ip.Unmap().String()
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return "", 0, fmt.Errorf("p2p.listen %q: the port is not a port", p.Listen)
	}
	return host, n, nil
}

// WithP2PPort is addr, a host with or without its port, with
// DefaultP2PPort where it has none.
func WithP2PPort(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return net.JoinHostPort(addr, strconv.Itoa(DefaultP2PPort))
	}
	return addr
}

// Discovery selects which peer discovery backends run.
type Discovery struct {
	// MDNS enables Bonjour advertise/browse on the local link.
	MDNS bool `json:"mdns"`
	// Tailscale enables MagicDNS-based peer probing.
	Tailscale bool `json:"tailscale"`
	// TailnetHosts are MagicDNS names to probe when Tailscale discovery is on.
	// Empty means "ask the local tailscale CLI for the peer list".
	TailnetHosts []string `json:"tailnet_hosts,omitempty"`
}

// Dir returns the mako configuration directory, honoring MAKO_HOME.
func Dir() (string, error) { return makoenv.Dir() }

// Path returns the path of the config file.
func Path() (string, error) { return makoenv.Path() }

// ActionsPath returns the path of the single-file QuickJS custom actions script
// ($MAKO_HOME/actions.js).
func ActionsPath() (string, error) { return subdir("actions.js") }

// GuiPath returns the path of the desktop preferences file ($MAKO_HOME/gui.json).
func GuiPath() (string, error) { return subdir("gui.json") }

// ExtensionsDir is where the Zed extensions are installed, and
// ExtensionsWorkDir where each keeps what it downloads and installs.
func ExtensionsDir() (string, error)     { return subdir("extensions") }
func ExtensionsWorkDir() (string, error) { return subdir("extension-work") }

// MetaPromptsDir is where the user's meta prompts are kept.
func MetaPromptsDir() (string, error) { return subdir("meta-prompts") }

// InstructionsDir is where the user's agent instruction files are kept.
func InstructionsDir() (string, error) { return subdir("instructions") }

func SkillsDir() (string, error) { return subdir("skills") }

func subdir(name string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// RunDirPath returns the path of the daemon's runtime directory for dir
// without creating any directories on disk. Empty dir is Dir.
func RunDirPath(dir string) (string, error) { return makoenv.RunDirPath(dir) }

// RunDir is where the daemon whose configuration directory is dir keeps
// what lives as long as it runs: its sockets and its sessions' MCP
// configurations. Empty dir is Dir.
func RunDir(dir string) (string, error) { return makoenv.RunDir(dir) }

// SocketPathFor returns the daemon socket path for dir without creating any
// directories on disk. Empty dir is Dir.
func SocketPathFor(dir string) (string, error) { return makoenv.SocketPathFor(dir) }

// SocketPath is the socket the daemon whose configuration directory is
// dir listens on for its front-ends, in its RunDir.
func SocketPath(dir string) (string, error) { return makoenv.SocketPath(dir) }

// Default builds a configuration for a fresh install.
func Default() *Config {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "mako-node"
	}
	return &Config{
		NodeID: newNodeID(),
		Name:   host,
		Domain: "local.",
		Discovery: Discovery{
			MDNS:      true,
			Tailscale: true,
		},
		Agents: agentspec.Defaults(),
	}
}

// defaultSSHKeys are the public keys ssh-keygen makes by default, in the
// order ssh tries them.
var defaultSSHKeys = []string{"id_ed25519.pub", "id_ecdsa.pub", "id_rsa.pub"}

// DefaultSSHKey is the first of this user's default SSH public keys in
// ~/.ssh, written from ~, or empty when there is none.
func DefaultSSHKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, name := range defaultSSHKeys {
		if _, err := os.Stat(filepath.Join(home, ".ssh", name)); err == nil {
			return "~/.ssh/" + name
		}
	}
	return ""
}

// ReadIdentity reads the persisted node_id and name from the default config.json
// without creating files, lock files, directories, or default identities.
// When config.json does not exist or contains no identity, ok is false and err is nil.
func ReadIdentity() (nodeID, name string, ok bool, err error) {
	path, err := Path()
	if err != nil {
		return "", "", false, err
	}
	return ReadIdentityAt(path)
}

// ReadIdentityAt reads node_id and name from path without any filesystem writes.
// When path does not exist or contains neither node_id nor name, ok is false and err is nil.
func ReadIdentityAt(path string) (nodeID, name string, ok bool, err error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	var raw struct {
		NodeID string `json:"node_id"`
		Name   string `json:"name"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", "", false, fmt.Errorf("parse %s: %w", path, err)
	}
	nodeID = strings.TrimSpace(raw.NodeID)
	name = strings.TrimSpace(raw.Name)
	if nodeID == "" && name == "" {
		return "", "", false, nil
	}
	return nodeID, name, true, nil
}

// Load reads the config file, creating it with defaults when absent.
func Load() (*Config, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg := Default()
		cfg.SSHKey = DefaultSSHKey()
		if err := Save(cfg); err != nil {
			return nil, err
		}
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := Default()
	cfg.SSHKey = DefaultSSHKey()
	if err := json.Unmarshal(body, cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Limits.Validate(); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.NodeID == "" {
		cfg.NodeID = newNodeID()
	}
	cfg.TakeShell()
	cfg.ProjectDirs = NormalizeProjectDirs(cfg.ProjectDirs)
	cfg.SSHHosts = NormalizeSSHHosts(cfg.SSHHosts)
	return cfg, nil
}

// NormalizeProjectDirs cleans and deduplicates a list of project storage
// locations while preserving order. Leading ~ is preserved for display, while
// duplicates resolving to the same expanded path are removed.
func NormalizeProjectDirs(dirs []string) []string {
	if len(dirs) == 0 {
		return nil
	}
	expand := func(p string) string {
		return filepath.Clean(fsutil.ExpandHome(p))
	}
	seen := make(map[string]bool, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, raw := range dirs {
		d := strings.TrimSpace(raw)
		if d == "" {
			continue
		}
		// Clean without destroying a leading "~/" shorthand.
		if d == "~" || strings.HasPrefix(d, "~/") || strings.HasPrefix(d, `~\`) {
			rest := strings.TrimLeft(d[1:], `/\`)
			if rest == "" {
				d = "~"
			} else {
				d = "~/" + filepath.ToSlash(filepath.Clean(rest))
			}
		} else {
			d = filepath.Clean(d)
		}
		key := expand(d)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// TakeShell moves the shell an older configuration kept among its agents
// to Shell, the login shell it named by default left to follow the user's.
func (cfg *Config) TakeShell() {
	a, ok := cfg.Agents[agentspec.ShellName]
	if !ok {
		return
	}
	delete(cfg.Agents, agentspec.ShellName)
	if len(cfg.Shell.Command)+len(cfg.Shell.Args)+len(cfg.Shell.Env) > 0 {
		return // the file names its shell already
	}
	cfg.Shell = agentspec.Shell{Command: a.Command, Args: a.Args, Env: a.Env}
	if len(a.Command) == 1 && a.Command[0] == agentspec.DefaultShell() {
		cfg.Shell.Command = nil
	}
}

var configFileLocks sync.Map // clean path -> *sync.Mutex

// LockFile serializes read-modify-write updates to configPath across both
// goroutines in this process and concurrent processes (e.g. GUI and makod)
// using an adjacent lock file (<configPath>.lock).
func LockFile(configPath string) (func(), error) {
	if configPath == "" {
		return func() {}, nil
	}
	clean := filepath.Clean(configPath)
	if err := os.MkdirAll(filepath.Dir(clean), 0o700); err != nil {
		return nil, err
	}
	v, _ := configFileLocks.LoadOrStore(clean, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	f, err := os.OpenFile(clean+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	if err := flockExclusive(f); err != nil {
		_ = f.Close()
		mu.Unlock()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			flockUnlock(f)
			_ = f.Close()
			mu.Unlock()
		})
	}, nil
}

// Save writes the config file, creating its directory as needed.
//
// When a config file already exists on disk, Save acquires the cross-process
// config lock and preserves the daemon-owned sections (Decision and TextModel)
// from disk so front-end/GUI saves never clobber RPC-updated values. Existing
// file read or parse errors are propagated instead of silently overwriting.
// Daemon config helpers that intentionally update Decision or TextModel must
// call SaveWithDaemonOwned or acquire LockFile directly.
func Save(cfg *Config) error {
	return saveConfig(cfg, true)
}

// SaveWithDaemonOwned writes the config file including daemon-owned sections
// (Decision and TextModel) without overlaying them from disk.
func SaveWithDaemonOwned(cfg *Config) error {
	return saveConfig(cfg, false)
}

func saveConfig(cfg *Config, preserveDaemonOwned bool) error {
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, err := LockFile(path)
	if err != nil {
		return err
	}
	defer unlock()

	beforeDoc, err := ReadDocument(path)
	if err != nil {
		if preserveDaemonOwned {
			return fmt.Errorf("parse existing %s: %w", path, err)
		}
		beforeDoc = nil
	}

	toWrite := cfg
	if preserveDaemonOwned && cfg != nil && beforeDoc != nil && beforeDoc.Exists {
		if derr := beforeDoc.SectionError("decision"); derr != nil {
			return fmt.Errorf("parse existing %s: %w", path, derr)
		}
		cp := *cfg
		cp.Decision = cloneDecisionValue(beforeDoc.Config.Decision)
		cp.TextModel = beforeDoc.Config.TextModel.Clone()
		toWrite = &cp
	}
	body, err := json.MarshalIndent(toWrite, "", "  ")
	if err != nil {
		return err
	}
	// A save is the user's: what it changes of a consumer of secret
	// references is theirs to grant, whatever a peer's sync did before.
	updateSecretGrants(filepath.Dir(path), beforeDoc, toWrite, nil, nil)
	return fsutil.Write(path, append(body, '\n'))
}

func cloneDecisionValue(d Decision) Decision {
	if len(d.Models) > 0 {
		m := make(map[string]string, len(d.Models))
		maps.Copy(m, d.Models)
		d.Models = m
	}
	return d
}

func newNodeID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(fmt.Sprintf("mako: no entropy for node id: %v", err))
	}
	return hex.EncodeToString(buf[:])
}
