package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/pkg/fsutil"
)

// The workspace sandbox (see internal/sandbox) runs a session's agent,
// its codex app-server, and its one-shot prompts so that they write only
// to the project, the agent's sandbox home and their own temporary folder.
// Mako's configuration folder, which holds the node's key and every
// agent's settings, is hidden from them but for the helpers their hooks
// and MCP servers run, and Mako's sockets but its hooks and agent tools
// are out of reach.

// confinement is what confines a sandboxed launch to its sandbox.Spec:
// whether this system can, and the command that runs argv confined.
// Everything else the daemon does for a sandboxed session, from its
// saved sandbox mode and home to the hooks it skips, does not depend on it.
type confinement interface {
	Supported() error
	Command(spec sandbox.Spec, argv []string) ([]string, error)
}

// systemSandbox is the system's workspace sandbox, package sandbox's.
type systemSandbox struct{}

func (systemSandbox) Supported() error { return sandbox.Supported() }
func (systemSandbox) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	return sandbox.Command(spec, argv)
}

// workspaceSandbox is the confinement d's sandboxed launches run in: the
// system's unless d was given another.
func (d *Daemon) workspaceSandbox() confinement {
	if d.confinement == nil {
		return systemSandbox{}
	}
	return d.confinement
}

// configDir is the daemon's configuration folder, which Run reads from
// even when New left d.dir empty.
func (d *Daemon) configDir() (string, error) {
	if dir := d.syncDir(); dir != "" {
		return dir, nil
	}
	return config.Dir()
}

// runDir is the daemon's private run folder derived from configDir.
func (d *Daemon) runDir() (string, error) {
	dir, err := d.configDir()
	if err != nil {
		return "", err
	}
	return config.RunDir(dir)
}

// configuredSandbox is the sandbox agent name's profile (or its own
// configuration, for "") runs sessions in.
func (d *Daemon) configuredSandbox(name, profile string) (string, error) {
	a, ok := agentspec.Lookup(name, d.agents())
	if !ok {
		return "", nil
	}
	if profile == "" {
		return a.EffectiveSandbox()
	}
	p, ok := a.Profile(profile)
	if !ok {
		return "", nil
	}
	return p.EffectiveSandbox(a)
}

// sandboxedLocked reports whether session id runs, or ran, in the
// sandbox. The caller holds sessionMu.
func (d *Daemon) sandboxedLocked(id string) bool {
	return id != "" && d.saved[id].Sandbox != ""
}

// sandboxed is sandboxedLocked for a caller without sessionMu.
func (d *Daemon) sandboxed(id string) bool {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	return d.sandboxedLocked(id)
}

// A catalogLimit is how far the model catalogs asked for, or by, one
// session may go, decided once for all of them: a later lookup by its ID
// could find another generation of it, or none.
type catalogLimit struct{ cacheOnly bool }

// catalogLimitFor is the limit of session id's catalogs: none for no
// session (""), and no further than their caches for a sandboxed one, an
// agent a catalog ran for which would run outside the sandbox, or for one
// no longer saved, whose sandbox is unknown.
func (d *Daemon) catalogLimitFor(id string) catalogLimit {
	if id == "" {
		return catalogLimit{}
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	e, ok := d.saved[id]
	return catalogLimit{cacheOnly: !ok || e.Sandbox != ""}
}

// A sessionGen is a run of a session, as one acting for it found it: its
// saved entry's run (savedSession.Run), which a start publishes before
// anything of it runs, and its commit keeps; its undo, the run's end (its
// process's exit, a stop, a sleep), a replacement's start, each makes
// another, as its close deletes the entry. Of a session not saved, it is
// the live session registered, or none.
type sessionGen struct {
	run  uint64
	live *session.Session
}

// current reports whether g is a run at all: of a session saved, one a
// start published or a recovery reattached (no entry saved is none, nor
// is one at rest, as a boot loads it); of a session not saved, one
// registered.
func (g sessionGen) current() bool { return g.run != 0 || g.live != nil }

// endRunLocked ends the run of s's session that s is, registered: none
// that acted for it acts for the session any longer. The caller holds
// sessionMu.
func (d *Daemon) endRunLocked(s *session.Session) {
	if registered, _ := d.sessions.get(s.ID()); registered != s {
		return
	}
	if e, ok := d.saved[s.ID()]; ok {
		e.Run = d.newRunLocked()
		d.saved[s.ID()] = e
	}
}

// sessionGenLocked is session id's run. The caller holds sessionMu.
func (d *Daemon) sessionGenLocked(id string) sessionGen {
	if e, ok := d.saved[id]; ok {
		return sessionGen{run: e.Run}
	}
	live, _ := d.sessions.get(id)
	return sessionGen{live: live}
}

// sessionGenOf is sessionGenLocked for a caller without sessionMu.
func (d *Daemon) sessionGenOf(id string) sessionGen {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	return d.sessionGenLocked(id)
}

// newRunLocked numbers another run (savedSession.Run). The caller holds
// sessionMu.
func (d *Daemon) newRunLocked() uint64 {
	d.runs++
	return d.runs
}

// catalogLimitAt is catalogLimitFor of session id's generation gen: no
// further than caches, too, once gen is no longer the session's, whose
// saved entry says no longer what gen runs in.
func (d *Daemon) catalogLimitAt(id string, gen sessionGen) catalogLimit {
	if id == "" {
		return catalogLimit{}
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	e, ok := d.saved[id]
	return catalogLimit{cacheOnly: !ok || e.Sandbox != "" || !gen.current() || d.sessionGenLocked(id) != gen}
}

// catalogLimitOf is catalogLimitFor of s, the generation of its session
// registered: no further than caches for one not (any longer) registered.
func (d *Daemon) catalogLimitOf(s *session.Session) catalogLimit {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	registered, _ := d.sessions.get(s.ID())
	e, ok := d.saved[s.ID()]
	return catalogLimit{cacheOnly: registered != s || !ok || e.Sandbox != ""}
}

// mode is mode as far as l lets it go.
func (l catalogLimit) mode(mode agent.CatalogMode) agent.CatalogMode {
	if l.cacheOnly {
		return agent.CatalogCacheOnly
	}
	return mode
}

// sandboxSpec is the sandbox a run named id, of agent agentName in mode,
// in the project folders roots, works in, with home its agent home ("" for
// none), but for its temporary folder, which newSandbox makes. It makes
// nothing else, so that a spec the sandbox would refuse is refused before
// a home or a worktree is made for it.
func (d *Daemon) sandboxSpec(id, agentName, mode string, roots []string, home string) (*sandbox.Spec, error) {
	makoDir, err := d.configDir()
	if err != nil {
		return nil, fmt.Errorf("workspace sandbox: %w", err)
	}
	run, err := config.RunDir(makoDir)
	if err != nil {
		return nil, fmt.Errorf("workspace sandbox: %w", err)
	}
	userHome, _ := os.UserHomeDir()

	// Mako's folders, and what of the user's an agent outside the sandbox
	// runs code from or signs in with: the agents' isolated homes, which
	// hold their settings and sign-ins, the other agents' sandbox homes,
	// and the user's SSH keys.
	coresDir := filepath.Join(run, "cores")
	hidden := []string{makoDir}
	if !pathscope.Within(run, makoDir) {
		hidden = append(hidden, run)
	}
	if !slices.Contains(hidden, coresDir) {
		hidden = append(hidden, coresDir)
	}
	if coreSockDir := makoenv.CoreSocketDir(run); !slices.ContainsFunc(hidden, func(h string) bool {
		return pathscope.Within(coreSockDir, h)
	}) {
		hidden = append(hidden, coreSockDir)
	}
	for _, base := range []func() (string, error){agentspec.IsolatedHomeBase, agentspec.SandboxHomeBase} {
		if dir, err := base(); err == nil && !pathscope.Within(dir, makoDir) {
			hidden = append(hidden, dir)
		}
	}
	if userHome != "" {
		hidden = append(hidden, filepath.Join(userHome, ".ssh"))
	}
	// What the session runs from Mako's folders: the helpers its hooks
	// and tools run (mako-msg, mako-plugin, the clipboard tools), Claude's
	// live-replies mod, its own MCP configuration and hook token, the hook
	// extensions of
	// pi, omp, omo and OpenCode, and the MCP servers of the Zed extensions
	// installed. Not the agy sidecar's token, with which a sandboxed
	// sidecar would take the messages of every agy session.
	readable := []string{
		filepath.Join(run, "clip"),
		filepath.Join(coresDir, "bin"),
		filepath.Join(run, "mako-live"),
		filepath.Join(run, "mcp-"+id+".json"),
		filepath.Join(run, "pi-mcp-"+id+".js"),
		// Its own hook, agent-MCP/CLI, and live tokens — never another session's.
		hookTokenFile(cmp.Or(d.hookRun, run), id),
		agentTokenFile(cmp.Or(d.projectAgents.tokenDir(), run), id),
		liveTokenFile(cmp.Or(d.liveRun, run), id),
	}
	readable = append(readable, d.configuredExtensionMCPPaths(makoDir, agentName)...)
	for _, pattern := range []string{"opencode-mako-*.js", "*-hooks-*.js"} {
		matches, _ := filepath.Glob(filepath.Join(run, pattern))
		readable = append(readable, matches...)
	}
	// If the daemon's own hook/helper executable lives inside a hidden folder
	// (e.g., MAKO_HOME=~/.mako with ~/.mako/bin/makod), re-expose the binary
	// itself read-only so sandboxed hooks and CLI helpers can exec it.
	if d.hookBinary != "" && filepath.IsAbs(d.hookBinary) {
		cands := []string{filepath.Clean(d.hookBinary)}
		if real, err := filepath.EvalSymlinks(d.hookBinary); err == nil && filepath.IsAbs(real) {
			real = filepath.Clean(real)
			if !slices.Contains(cands, real) {
				cands = append(cands, real)
			}
		}
		for _, cand := range cands {
			for _, h := range hidden {
				if pathscope.Within(cand, h) && !slices.Contains(readable, cand) {
					readable = append(readable, cand)
					break
				}
			}
		}
	}
	sockets := []string{
		filepath.Join(run, "hooks.sock"),
		filepath.Join(run, agentCLISock),
		filepath.Join(run, "agents.sock"),
		filepath.Join(run, "live.sock"),
	}
	// The SSH agent signs in to hosts and remotes, where what the session
	// runs is outside the sandbox: only a sandbox that gives it has it,
	// routed through Mako's filtered SSH-agent proxy (never the raw host
	// SSH_AUTH_SOCK), with what ssh reads of the user's to know the hosts.
	if mode == agentspec.SandboxWorkspaceSSH {
		if sock := os.Getenv("SSH_AUTH_SOCK"); filepath.IsAbs(sock) {
			sockets = append(sockets, cmp.Or(d.sshAgentProxy, sshAgentProxyPath(run)))
		}
		if userHome != "" {
			for _, name := range []string{"known_hosts", "known_hosts2", "config", "config.d"} {
				readable = append(readable, filepath.Join(userHome, ".ssh", name))
			}
		}
	}
	return &sandbox.Spec{
		Roots:             roots,
		Home:              home,
		Hidden:            hidden,
		Readable:          readable,
		ReadOnly:          []string{run},
		Sockets:           sockets,
		DenyLoopbackPorts: d.sandboxDenyLoopbackPortsForSession(id),
		DenyPorts:         d.sandboxDenyAnyHostPorts(),
	}, nil
}

// configuredExtensionMCPPaths returns only the specific per-extension
// directories under <makoDir>/extensions and <makoDir>/extension-work that
// back configured/enabled extension MCP servers. When no extension-backed MCP
// servers are configured, neither extensions nor extension-work is exposed.
func (d *Daemon) configuredExtensionMCPPaths(makoDir, agentName string) []string {
	servers := d.externalContextServers()
	wantedServers := map[string]bool{}
	for id, s := range servers {
		if s.On() && (s.Command == nil || s.Command.Path == "") {
			wantedServers[id] = true
		}
	}
	if a, ok := agentspec.Lookup(agentName, d.agents()); ok {
		addPicks := func(picks *[]string) {
			if picks == nil {
				return
			}
			for _, id := range *picks {
				if id == "" || id == agentMCPName {
					continue
				}
				if s, exists := servers[id]; exists && s.Command != nil && s.Command.Path != "" {
					continue
				}
				wantedServers[id] = true
			}
		}
		for _, p := range a.Profiles {
			addPicks(p.ContextServers)
		}
	}
	if len(wantedServers) == 0 {
		return nil
	}
	extDir := filepath.Join(makoDir, "extensions")
	workDir := filepath.Join(makoDir, "extension-work")
	if d.mcp != nil {
		if d.mcp.Extensions != "" && pathscope.Within(d.mcp.Extensions, makoDir) {
			extDir = d.mcp.Extensions
		}
		if d.mcp.Work != "" && pathscope.Within(d.mcp.Work, makoDir) {
			workDir = d.mcp.Work
		}
	}
	exts, err := (&zed.Store{Dir: extDir}).Installed()
	if err != nil || len(exts) == 0 {
		return nil
	}
	var out []string
	for _, e := range exts {
		if e.ID == "" || e.ID == "." || e.ID == ".." || filepath.Base(e.ID) != e.ID {
			continue
		}
		needed := false
		for _, sid := range e.ContextServerIDs() {
			if wantedServers[sid] {
				needed = true
				break
			}
		}
		if !needed {
			continue
		}
		for _, p := range []string{filepath.Join(extDir, e.ID), filepath.Join(workDir, e.ID)} {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	slices.Sort(out)
	return out
}

// extractAddrPorts parses local TCP/UDP port numbers from either host:port
// strings (e.g. "127.0.0.1:4001", "[::1]:4001") or multiaddr strings
// (e.g. "/ip4/127.0.0.1/tcp/4001", "/ip6/::1/udp/4002/quic-v1").
func extractAddrPorts(addrs []string) []int {
	var ports []int
	addPort := func(p int) {
		if p >= 1 && p <= 65535 && !slices.Contains(ports, p) {
			ports = append(ports, p)
		}
	}
	for _, raw := range addrs {
		addr := strings.TrimSpace(raw)
		if addr == "" {
			continue
		}
		if strings.HasPrefix(addr, "/") {
			parts := strings.Split(addr, "/")
			for i := 1; i+1 < len(parts); i++ {
				switch strings.ToLower(parts[i]) {
				case "tcp", "udp":
					if p, err := strconv.Atoi(parts[i+1]); err == nil {
						addPort(p)
					}
				}
			}
			continue
		}
		if _, portStr, err := net.SplitHostPort(addr); err == nil {
			if p, err := strconv.Atoi(portStr); err == nil {
				addPort(p)
			}
		}
	}
	slices.Sort(ports)
	return ports
}

func p2pListenPortsFrom(port int, addrs []string, cfgP2P config.P2P) []int {
	var ports []int
	addPort := func(p int) {
		if p >= 1 && p <= 65535 && !slices.Contains(ports, p) {
			ports = append(ports, p)
		}
	}
	addPort(port)
	for _, p := range extractAddrPorts(addrs) {
		addPort(p)
	}
	if !cfgP2P.Disabled && strings.TrimSpace(cfgP2P.Listen) != "" {
		if _, p, err := cfgP2P.HostPort(); err == nil {
			addPort(p)
		}
	}
	slices.Sort(ports)
	return ports
}

// p2pListenPorts returns all local TCP/UDP listener ports makod's IVNP host
// listens on (from both Port() and Addrs(), plus configured listen port).
func (d *Daemon) p2pListenPorts() []int {
	h := d.p2pPtr.Load()
	if h == nil {
		h = d.p2p
	}
	var port int
	var addrs []string
	if h != nil {
		port = h.Port()
		addrs = h.Addrs()
	}
	return p2pListenPortsFrom(port, addrs, d.config().P2P)
}

// sandboxDenyLoopbackPortsForSession returns all loopback TCP ports workspace
// sandboxes must not reach for sessionID: AHP endpoints, local ADB server
// ports (5037 + overrides), makod's own P2P listen port(s), and all reserved
// borrowed-ADB lease ports (25038..25069) EXCEPT any active ADB lease port
// explicitly owned by sessionID.
func (d *Daemon) sandboxDenyLoopbackPortsForSession(sessionID string) []int {
	var ports []int
	addAll := func(ps []int) {
		for _, p := range ps {
			if p >= 1 && p <= 65535 && !slices.Contains(ports, p) {
				ports = append(ports, p)
			}
		}
	}
	exempt := d.sessionBorrowedADBPorts(sessionID)
	for _, p := range reservedADBLeasePorts() {
		if !slices.Contains(exempt, p) {
			ports = append(ports, p)
		}
	}
	addAll(d.ahpDenyPorts())
	addAll(d.adbServerPorts())
	addAll(d.p2pListenPorts())
	slices.Sort(ports)
	return ports
}

// sandboxDenyLoopbackPorts returns all loopback TCP ports blocked globally
// (including the entire reserved borrowed-ADB lease range 25038..25069).
func (d *Daemon) sandboxDenyLoopbackPorts() []int {
	return d.sandboxDenyLoopbackPortsForSession("")
}

// sandboxDenyAnyHostPorts returns all TCP ports workspace sandboxes must not
// reach on any host (remote-accessible AHP ports and makod's P2P listen ports).
func (d *Daemon) sandboxDenyAnyHostPorts() []int {
	var ports []int
	addAll := func(ps []int) {
		for _, p := range ps {
			if p >= 1 && p <= 65535 && !slices.Contains(ports, p) {
				ports = append(ports, p)
			}
		}
	}
	addAll(d.ahpDenyAnyHostPorts())
	addAll(d.p2pListenPorts())
	slices.Sort(ports)
	return ports
}

// sandboxDenyLoopbackPort reports whether loopback TCP port must be blocked
// from host-side device forwarding / sandbox access (local ADB server 5037,
// borrowed ADB lease listeners, AHP deny ports, and makod's P2P listen port(s)).
func (d *Daemon) sandboxDenyLoopbackPort(port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	return slices.Contains(d.sandboxDenyLoopbackPorts(), port)
}

// checkSandbox refuses an unsupported workspace before anything is made for it.
func (d *Daemon) checkSandbox(id, agentName string, launch *agentspec.Launch, roots []string) error {
	if err := d.workspaceSandbox().Supported(); err != nil {
		return err
	}
	var (
		home string
		err  error
	)
	if launch.IsACP() {
		_, home, err = agentspec.ACPSandboxHomeEnv(agentName)
	} else {
		_, home, err = agentspec.SandboxHomeEnv(agentName)
	}
	if err != nil {
		return fmt.Errorf("workspace sandbox: %w", err)
	}
	spec, err := d.sandboxSpec(id, agentName, launch.Sandbox, roots, home)
	if err != nil {
		return err
	}
	return sandbox.Check(*spec)
}

// newSandbox is sandboxSpec with the run's temporary folder, which it
// makes and gives l with the caches, and returns what removes it.
func (d *Daemon) newSandbox(id, agentName, mode string, roots []string, home string, l *agent.Launch) (*sandbox.Spec, func(), error) {
	if err := d.workspaceSandbox().Supported(); err != nil {
		return nil, nil, err
	}
	spec, err := d.sandboxSpec(id, agentName, mode, roots, home)
	if err != nil {
		return nil, nil, err
	}
	temp := filepath.Join(os.TempDir(), "mako-sandbox-"+id)
	_ = os.RemoveAll(temp)
	if err := os.MkdirAll(temp, 0o700); err != nil {
		return nil, nil, fmt.Errorf("workspace sandbox: %w", err)
	}
	spec.Temp = temp
	cleanup := func() { _ = os.RemoveAll(temp) }
	// The system's temporary folders are out of reach: programs that
	// would write there by default write here.
	l.SetEnv("TMPDIR", temp)
	l.SetEnv("TMPPREFIX", filepath.Join(temp, "zsh"))
	l.SetEnv("CLAUDE_CODE_TMPDIR", temp)
	// Caches under the user's home are shared with what runs outside the
	// sandbox, which a poisoned build cache would run code in.
	cache := filepath.Join(cmp.Or(home, temp), ".cache")
	for name, value := range map[string]string{"XDG_CACHE_HOME": cache, "GOCACHE": filepath.Join(cache, "go-build")} {
		if l.Env[name] == "" {
			l.SetEnv(name, value)
		}
	}
	if mode != agentspec.SandboxWorkspaceSSH {
		// Out of reach either way; empty, ssh and git say so at once.
		l.SetEnv("SSH_AUTH_SOCK", "")
	} else if sock := os.Getenv("SSH_AUTH_SOCK"); filepath.IsAbs(sock) {
		proxySock := d.sshAgentProxy
		if proxySock == "" {
			if run, rerr := d.runDir(); rerr == nil && run != "" {
				proxySock = sshAgentProxyPath(run)
			}
		}
		l.SetEnv("SSH_AUTH_SOCK", proxySock)
	} else {
		l.SetEnv("SSH_AUTH_SOCK", "")
	}
	return spec, cleanup, nil
}

// sandboxRoots are the folders a session in project, with its project's
// other folders dirs, may write to: the project, and those of the others
// that are there.
func sandboxRoots(project string, dirs []string) []string {
	roots := []string{project}
	for _, dir := range dirs {
		if dirExists(dir) && !slices.Contains(roots, dir) {
			roots = append(roots, dir)
		}
	}
	return roots
}

// withinAnySandboxRoot reports whether dir (both as named and with symlinks
// resolved) stays within at least one root in roots.
func withinAnySandboxRoot(dir string, roots []string) bool {
	resolved := dir
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		resolved = r
	}
	for _, root := range roots {
		if homefs.Within(dir, root) && homefs.Within(resolved, root) {
			return true
		}
	}
	return false
}

// withCodexSocket places a sandboxed session's codex app-server socket inside
// box.Temp (or a dedicated 0700 temp directory when box.Temp is too long for
// Unix socket limits) rather than Mako's run directory. When the socket falls
// outside box.Temp, it is granted as a literal writable path and socket target
// and the returned cleanup removes its private directory.
func (d *Daemon) withCodexSocket(box *sandbox.Spec) (func(), error) {
	sock, cleanup, err := codexSandboxSocketPath(box.Temp)
	if err != nil {
		return nil, fmt.Errorf("workspace sandbox: codex socket: %w", err)
	}
	if sock != "" && (box.Temp == "" || !pathscope.Within(sock, box.Temp)) {
		box.Writable = append(box.Writable, sock)
		box.Sockets = append(box.Sockets, sock)
	}
	return cleanup, nil
}

// codexSandboxSockForSpec returns the socket path reserved for a sandboxed
// Codex session in box, or "" for unsandboxed sessions.
func codexSandboxSockForSpec(box *sandbox.Spec) string {
	if box == nil {
		return ""
	}
	for _, w := range box.Writable {
		if strings.HasSuffix(w, ".sock") {
			return w
		}
	}
	if box.Temp != "" {
		return filepath.Join(box.Temp, "codex.sock")
	}
	return ""
}

// isNative reports whether program runs agent name's own CLI.
func isNative(name, program string) bool {
	_, ok := agentreg.Native(name, program)
	return ok
}

// withSandboxHome gives a sandboxed launch of agentName its sandbox home,
// and an unsandboxed one the isolated home when the node isolates them.
func (d *Daemon) withSandboxHome(agentName string, launch *agentspec.Launch, isolate bool) (string, error) {
	if launch.IsRemoteACP() {
		// Mako starts no process of an agent it only dials, so makes none
		// a home (or its skills); nor can it sandbox one.
		return "", checkConfinable(agentName, *launch)
	}
	if launch.Sandbox == "" {
		if isolate {
			return "", agentspec.ApplyIsolatedHome(agentName, launch)
		}
		return "", nil
	}
	if launch.IsACP() {
		return agentspec.ApplyACPSandboxHome(agentName, launch)
	}
	return agentspec.ApplySandboxHome(agentName, launch)
}

// errSandboxRemote is why a sandboxed session cannot start one elsewhere.
var errSandboxRemote = errors.New("a sandboxed session cannot start sessions, or run agents, on other nodes, which would run outside its sandbox")

// refuseRemoteFromSandbox fails when session id, in the sandbox, would have
// another node start a session or run an agent for it: no request carries
// its sandbox there, so it would run outside it.
func (d *Daemon) refuseRemoteFromSandbox(id string) error {
	if d.sandboxed(strings.TrimSpace(id)) {
		return errSandboxRemote
	}
	return nil
}

// errSandboxEndpoint is why a launch that must run in a sandbox it did not
// configure (its parent's, or the one its saved session ran in) cannot be
// an ACP agent mako only reaches at its endpoint. Resolve refuses one that
// configures a sandbox itself (agentspec.ErrSandboxEndpoint).
var errSandboxEndpoint = errors.New("a sandboxed session cannot start an ACP agent mako only reaches at its endpoint: the sandbox can't confine a process mako doesn't start")

// checkConfinable fails closed when launch must run in a sandbox but is an
// ACP agent mako only dials, before anything is made for that sandbox.
func checkConfinable(target string, launch agentspec.Launch) error {
	if launch.Sandbox != "" && launch.IsRemoteACP() {
		return fmt.Errorf("agent %q: %w", target, errSandboxEndpoint)
	}
	return nil
}

// errEndpointSessionCore is why a daemon without mako-core starts no
// session of an endpoint-only ACP agent.
var errEndpointSessionCore = errors.New("a session of an ACP agent reached at its endpoint needs mako-core, which keeps its connection across daemon restarts; this daemon runs without it")

// checkRunnable is what any run of an agent's launch refuses, session or
// one-shot, before anything is done for it: a sandbox it can't confine
// (checkConfinable), or one this platform has no backend for.
func (d *Daemon) checkRunnable(target string, launch agentspec.Launch) error {
	if err := checkConfinable(target, launch); err != nil {
		return err
	}
	if launch.Sandbox != "" {
		if err := d.workspaceSandbox().Supported(); err != nil {
			return fmt.Errorf("agent %q runs in the workspace sandbox: %w", target, err)
		}
	}
	return nil
}

// checkLaunch is what a session's start refuses of the launch it settled
// (its sandbox included), before anything is done for it: what no run of
// it can do (checkRunnable), a folder it was picked that it can't see
// (checkSpawnFolder), or an endpoint without a core to hold its connection.
func (d *Daemon) checkLaunch(ctx context.Context, target string, launch agentspec.Launch) error {
	if err := d.checkRunnable(target, launch); err != nil {
		return err
	}
	if err := checkSpawnFolder(ctx, launch); err != nil {
		return err
	}
	if launch.IsRemoteACP() && d.coreBinary == "" {
		return fmt.Errorf("agent %q: %w", target, errEndpointSessionCore)
	}
	return nil
}

// errSandboxWorktree is why a sandboxed session cannot ask the daemon to
// create a new git worktree (which leaves its workspace roots and may run
// unsandboxed setup_cmd hooks).
var errSandboxWorktree = errors.New("a sandboxed session cannot spawn an agent in a new worktree")

// canonicalWorktreePath normalizes p with symlinks resolved when possible so
// worktree tracking matches across path aliases (e.g. /var vs /private/var).
func canonicalWorktreePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return filepath.Clean(p)
}

const sandboxedWorktreesFile = "sandboxed-worktrees.json"

type sandboxedWorktreesDisk struct {
	Paths []string `json:"paths"`
}

// loadSandboxedWorktrees restores persisted sandboxed worktree paths from
// <dir>/sandboxed-worktrees.json and seeds any sandboxed worktrees already in
// d.saved so daemon restarts never lose the sandbox taint flag for
// teardown_cmd, session_close_cmd, or promotion. If an existing ledger file
// cannot be read or parsed, sandboxedWorktreesBroken is set so all unconfined
// hooks fail closed.
func (d *Daemon) loadSandboxedWorktrees(dir string) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	d.sandboxedWorktreesBroken = false
	if dir != "" {
		d.sandboxedWorktreesPath = filepath.Join(dir, sandboxedWorktreesFile)
	} else {
		d.sandboxedWorktreesPath = ""
	}
	if d.sandboxedWorktrees == nil {
		d.sandboxedWorktrees = map[string]bool{}
	}
	if d.sandboxedWorktreesPersisted == nil {
		d.sandboxedWorktreesPersisted = map[string]bool{}
	}
	if d.sandboxedWorktreesPath != "" {
		data, err := os.ReadFile(d.sandboxedWorktreesPath)
		switch {
		case err == nil:
			var f sandboxedWorktreesDisk
			if uerr := json.Unmarshal(data, &f); uerr != nil {
				d.sandboxedWorktreesBroken = true
				d.log.Error("sandboxed worktrees: corrupt ledger; suppressing all unconfined worktree hooks", "path", d.sandboxedWorktreesPath, "err", uerr)
			} else {
				for _, p := range f.Paths {
					if key := canonicalWorktreePath(p); key != "" {
						d.sandboxedWorktrees[key] = true
						d.sandboxedWorktreesPersisted[key] = true
					}
				}
			}
		case !os.IsNotExist(err):
			d.sandboxedWorktreesBroken = true
			d.log.Error("sandboxed worktrees: unreadable ledger; suppressing all unconfined worktree hooks", "path", d.sandboxedWorktreesPath, "err", err)
		}
	}
	added := false
	for _, entry := range d.saved {
		if entry.Sandbox == "" {
			continue
		}
		wt := cmp.Or(entry.Info.GetWorktree().GetPath(), entry.Request.GetWorktree().GetPath(), entry.Info.GetProject())
		if key := canonicalWorktreePath(wt); key != "" && !d.sandboxedWorktreesPersisted[key] {
			d.sandboxedWorktrees[key] = true
			added = true
		}
	}
	if added && !d.sandboxedWorktreesBroken {
		if err := d.saveSandboxedWorktreesLocked(); err != nil {
			d.log.Error("sandboxed worktrees: failed to persist seeded entries", "path", d.sandboxedWorktreesPath, "err", err)
		}
	}
}

func (d *Daemon) saveSandboxedWorktreesLocked() error {
	if d.sandboxedWorktreesPath == "" {
		return nil
	}
	if d.sandboxedWorktreesBroken {
		return fmt.Errorf("sandboxed worktree ledger %s is unreadable or corrupt", d.sandboxedWorktreesPath)
	}
	paths := make([]string, 0, len(d.sandboxedWorktrees))
	for p := range d.sandboxedWorktrees {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	data, err := json.MarshalIndent(sandboxedWorktreesDisk{Paths: paths}, "", "  ")
	if err != nil {
		return err
	}
	if err := fsutil.Write(d.sandboxedWorktreesPath, data); err != nil {
		d.log.Warn("sandboxed worktrees: failed to persist", "path", d.sandboxedWorktreesPath, "err", err)
		return err
	}
	if d.sandboxedWorktreesPersisted == nil {
		d.sandboxedWorktreesPersisted = map[string]bool{}
	}
	clear(d.sandboxedWorktreesPersisted)
	for _, p := range paths {
		d.sandboxedWorktreesPersisted[p] = true
	}
	return nil
}

// noteSandboxedWorktreeLocked durably records that wtPath hosted a sandboxed
// session so removeWorktreeLocal, session_close_cmd, and promotion will never
// run unconfined operations in it even after closeSession deletes the saved
// entry or the daemon restarts. Propagates persistence errors and retries on
// subsequent calls if an earlier write failed. Caller holds sessionMu.
func (d *Daemon) noteSandboxedWorktreeLocked(wtPath string) error {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return nil
	}
	if d.sandboxedWorktrees == nil {
		d.sandboxedWorktrees = map[string]bool{}
	}
	if d.sandboxedWorktreesPersisted != nil && d.sandboxedWorktreesPersisted[key] && d.sandboxedWorktrees[key] {
		return nil
	}
	d.sandboxedWorktrees[key] = true
	return d.saveSandboxedWorktreesLocked()
}

// persistSandboxedCheckout durably records canonical checkout/worktree paths
// for a sandboxed session BEFORE launching the sandboxed process.
func (d *Daemon) persistSandboxedCheckout(wtPath, project string) error {
	var paths []string
	add := func(p string) {
		if k := canonicalWorktreePath(p); k != "" && !slices.Contains(paths, k) {
			paths = append(paths, k)
		}
	}
	add(wtPath)
	add(project)
	if top, _ := gitops.WorkTree(cmp.Or(wtPath, project)); top != "" {
		add(top)
	}
	if len(paths) == 0 {
		return nil
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	for _, p := range paths {
		if err := d.noteSandboxedWorktreeLocked(p); err != nil {
			return fmt.Errorf("persist sandbox taint for %s: %w", p, err)
		}
	}
	return nil
}

// forgetSandboxedWorktree removes wtPath and any tracked subdirectories under
// it once the worktree has been removed.
func (d *Daemon) forgetSandboxedWorktree(wtPath string) {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if d.sandboxedWorktreesBroken {
		return
	}
	var removed []string
	for p := range d.sandboxedWorktrees {
		if p == key || homefs.Within(p, key) {
			removed = append(removed, p)
			delete(d.sandboxedWorktrees, p)
		}
	}
	if len(removed) > 0 {
		if err := d.saveSandboxedWorktreesLocked(); err != nil {
			for _, p := range removed {
				d.sandboxedWorktrees[p] = true
			}
		}
	}
}

// worktreeSandboxed reports whether wtPath belongs to (or previously belonged
// to) any sandboxed session, or if the sandbox taint ledger failed to load
// (fail closed), so unsandboxed teardown_cmd, session_close_cmd, or promotion
// must not run there.
func (d *Daemon) worktreeSandboxed(wtPath string) bool {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	return d.worktreeSandboxedLocked(wtPath)
}

func (d *Daemon) worktreeSandboxedLocked(wtPath string) bool {
	if d.sandboxedWorktreesBroken {
		return true
	}
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return false
	}
	matches := func(p string) bool {
		c := canonicalWorktreePath(p)
		return c != "" && (c == key || homefs.Within(c, key) || homefs.Within(key, c))
	}
	for p := range d.sandboxedWorktrees {
		if matches(p) {
			return true
		}
	}
	for _, entry := range d.saved {
		if entry.Sandbox == "" {
			continue
		}
		if matches(entry.Info.GetWorktree().GetPath()) ||
			matches(entry.Request.GetWorktree().GetPath()) ||
			matches(entry.Info.GetProject()) {
			return true
		}
	}
	for _, info := range d.sessions.list() {
		if !d.sandboxedLocked(info.GetId()) {
			continue
		}
		if matches(info.GetWorktree().GetPath()) || matches(info.GetProject()) {
			return true
		}
	}
	return false
}

// folderSandbox returns the strictest workspace sandbox mode associated with
// dir (or its git worktree top or main repository) across sandboxed worktrees,
// saved sessions, and live sessions, or "" if no sandboxed session used that
// folder.
func (d *Daemon) folderSandbox(dir string) string {
	candidates := make([]string, 0, 3)
	addCandidate := func(p string) {
		if key := canonicalWorktreePath(p); key != "" && !slices.Contains(candidates, key) {
			candidates = append(candidates, key)
		}
	}
	addCandidate(dir)
	if top, repo := gitops.WorkTree(dir); top != "" || repo != "" {
		addCandidate(top)
		addCandidate(repo)
	}
	if len(candidates) == 0 {
		return ""
	}
	overlaps := func(p string) bool {
		c := canonicalWorktreePath(p)
		if c == "" {
			return false
		}
		for _, key := range candidates {
			if c == key || homefs.Within(c, key) || homefs.Within(key, c) {
				return true
			}
		}
		return false
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	mode := ""
	take := func(m string) {
		if m == "" {
			return
		}
		mode = agentspec.InheritedSandbox(mode, m)
	}
	for p := range d.sandboxedWorktrees {
		if overlaps(p) {
			take(agentspec.SandboxWorkspace)
		}
	}
	for _, entry := range d.saved {
		if entry.Sandbox == "" {
			continue
		}
		if overlaps(entry.Info.GetWorktree().GetPath()) ||
			overlaps(entry.Request.GetWorktree().GetPath()) ||
			overlaps(entry.Info.GetProject()) {
			take(entry.Sandbox)
		}
	}
	for _, info := range d.sessions.list() {
		if !d.sandboxedLocked(info.GetId()) {
			continue
		}
		if overlaps(info.GetWorktree().GetPath()) || overlaps(info.GetProject()) {
			take(d.saved[info.GetId()].Sandbox)
		}
	}
	return mode
}

// errSandboxPlugins is why a sandboxed session cannot call plugin tools.
var errSandboxPlugins = errors.New("a sandboxed session cannot call plugin tools, which run in the daemon, outside its sandbox")

// errSandboxReach is why a sandboxed session cannot reach another.
var errSandboxReach = errors.New("a sandboxed session can reach only sessions in the same or narrower sandbox, and send messages to its parent: an agent outside it would read or act on what it is told outside the sandbox")

// sandboxTier orders sandbox privilege levels from strictest (0) to
// unsandboxed (2). A stricter tier cannot reach a wider tier (except sending
// messages back to its own parent).
func sandboxTier(mode string) int {
	switch mode {
	case "":
		return 2
	case agentspec.SandboxWorkspaceSSH:
		return 1
	default:
		return 0
	}
}

// sandboxReach refuses session from, when it runs in the sandbox, a
// message to (message) or a read of session to outside its sandbox tier: an
// agent in a wider tier (unsandboxed, or workspace-ssh from workspace) does
// what it is told there, and its conversation and terminal hold what the
// sandbox keeps from the session. A session may message its parent, which
// started it to report back, and reach any sandboxed session of the same or
// narrower tier; a session of another node is outside it.
func (d *Daemon) sandboxReach(from, to string, message bool) error {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	src := d.saved[from]
	switch {
	case src.Sandbox == "":
		return nil
	case message && to != "" && to == src.ParentID:
		return nil
	case to != "" && d.sandboxedLocked(to) && sandboxTier(d.saved[to].Sandbox) <= sandboxTier(src.Sandbox):
		return nil
	}
	return errSandboxReach
}
