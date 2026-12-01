// Package config loads and persists mako's node configuration.
package config

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	agentspec "github.com/ironpark/mako/internal/agentspec/spec"
	"github.com/ironpark/mako/internal/mcp"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Version is the build version, overridable at link time.
var Version = "0.1.0-dev"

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
	// P2P is how the daemon links to its peers over libp2p.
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
	// model calls in prompt templates.
	Decision Decision `json:"decision,omitzero"`
	// Handoff configures mid-session agent switching context handoffs.
	Handoff Handoff `json:"handoff,omitzero"`
	// ProjectDirs are the node's default project storage locations (e.g.
	// ~/Projects, ~/Work). Multiple folders may be configured; the first is
	// used as the default clone destination when adding a project by Git URL.
	ProjectDirs []string `json:"project_dirs,omitempty"`
	// SSHHosts are remote machines reached over OpenSSH without requiring
	// libp2p connectivity.
	SSHHosts []SSHHost `json:"ssh_hosts,omitempty"`
}

// Decision configures the default provider and model for decision calls.
type Decision struct {
	Provider string            `json:"provider,omitempty"`
	Model    string            `json:"model,omitempty"`
	Models   map[string]string `json:"models,omitempty"`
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
	// context servers (without command env), skill overrides, and prompt
	// templates across mutually trusted peers while Sync is on. Nil defaults
	// to true.
	SyncAgents *bool `json:"sync_agents,omitempty"`
}

// Syncs reports whether the node shares its workspace; dir is the
// configuration directory, where gui.json is.
func (w Workspace) Syncs(dir string) bool {
	if w.Sync != nil {
		return *w.Sync
	}
	body, err := os.ReadFile(filepath.Join(dir, "gui.json"))
	if err != nil {
		return true
	}
	var gui struct {
		SyncWorkspace *bool `json:"sync_workspace"`
	}
	if json.Unmarshal(body, &gui) != nil || gui.SyncWorkspace == nil {
		return true
	}
	return *gui.SyncWorkspace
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
// servers, skill overrides, and prompt templates with mutually trusted peers.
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

// P2P configures the daemon's libp2p host, which its peers reach it on.
type P2P struct {
	// Disabled leaves the daemon without peers.
	Disabled bool `json:"disabled,omitempty"`
	// Listen is the address libp2p listens on, as host:port: QUIC on the
	// UDP port and TCP on the TCP one. An empty host is every interface,
	// and port 0 any free port; empty Listen is every interface on
	// DefaultP2PPort.
	Listen string `json:"listen,omitempty"`
	// Relay makes this daemon a relay for the mesh's other nodes. Turn it
	// on for a node with a public address.
	Relay bool `json:"relay,omitempty"`
	// Relays are the multiaddrs of the mesh's relay nodes, each ending in
	// its /p2p/ ID, which this daemon is reachable through from behind NAT.
	Relays []string `json:"relays,omitempty"`
}

// DefaultP2PPort is the port the daemon listens on for libp2p.
const DefaultP2PPort = 4243

// HostPort is where libp2p listens: Listen's host and port, or every
// interface on DefaultP2PPort when it is empty.
func (p P2P) HostPort() (string, int, error) {
	if p.Listen == "" {
		return "", DefaultP2PPort, nil
	}
	host, port, err := net.SplitHostPort(p.Listen)
	if err != nil {
		return "", 0, fmt.Errorf("p2p.listen %q: %w", p.Listen, err)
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
func Dir() (string, error) {
	if custom := os.Getenv("MAKO_HOME"); custom != "" {
		return custom, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "mako")
	// The project was called sanbo before; its configuration, identity and
	// saved state move over the first time.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		_ = os.Rename(filepath.Join(base, "sanbo"), dir)
	}
	return dir, nil
}

// Path returns the path of the config file.
func Path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// ExtensionsDir is where the Zed extensions are installed, and
// ExtensionsWorkDir where each keeps what it downloads and installs.
func ExtensionsDir() (string, error)     { return subdir("extensions") }
func ExtensionsWorkDir() (string, error) { return subdir("extension-work") }

// TemplatesDir is where the window's prompt templates are kept.
func TemplatesDir() (string, error) { return subdir("templates") }
func SkillsDir() (string, error)    { return subdir("skills") }

func subdir(name string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// maxSocketPath is the longest socket path every platform takes (macOS's
// sun_path holds 104 bytes), with room for a socket's name.
const maxSocketPath = 100 - len("/daemon.sock")

// RunDir is where the daemon whose configuration directory is dir keeps
// what lives as long as it runs: its sockets and its sessions' MCP
// configurations. It is run in dir, or where that is too long for a
// socket's path, a folder of this user's named after dir in the temporary
// directory. Only this user may enter it. Empty dir is Dir.
func RunDir(dir string) (string, error) {
	if dir == "" {
		var err error
		if dir, err = Dir(); err != nil {
			return "", err
		}
	}
	run := filepath.Join(dir, "run")
	if len(run) > maxSocketPath {
		sum := sha256.Sum256([]byte(dir))
		name := fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))
		run = filepath.Join(os.TempDir(), name)
		if len(run) > maxSocketPath && runtime.GOOS != "windows" {
			run = filepath.Join("/tmp", name)
		}
	}
	if err := os.MkdirAll(run, 0o700); err != nil {
		return "", err
	}
	// One that someone else made first is refused here.
	if err := os.Chmod(run, 0o700); err != nil {
		return "", err
	}
	return run, nil
}

// SocketPath is the socket the daemon whose configuration directory is
// dir listens on for its front-ends, in its RunDir.
func SocketPath(dir string) (string, error) {
	run, err := RunDir(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(run, "daemon.sock"), nil
}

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
	home, _ := os.UserHomeDir()
	expand := func(p string) string {
		if home != "" {
			if p == "~" {
				p = home
			} else if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
				p = filepath.Join(home, p[2:])
			}
		}
		return filepath.Clean(p)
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

// Save writes the config file, creating its directory as needed.
func Save(cfg *Config) error {
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	// A save is the user's: what it changes of a consumer of secret
	// references is theirs to grant, whatever a peer's sync did before.
	approveLocalEdits(path, cfg)
	return fsutil.Write(path, append(body, '\n'))
}

func newNodeID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(fmt.Sprintf("mako: no entropy for node id: %v", err))
	}
	return hex.EncodeToString(buf[:])
}
