package daemon

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	codexappserver "github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringSlicePtr(p *[]string) *[]string {
	if p == nil {
		return nil
	}
	cp := slices.Clone(*p)
	if cp == nil {
		cp = []string{}
	}
	return &cp
}

func cloneAgent(a agentspec.Agent) agentspec.Agent {
	a.Command = slices.Clone(a.Command)
	a.Args = slices.Clone(a.Args)
	a.Env = maps.Clone(a.Env)
	a.Enabled = cloneBoolPtr(a.Enabled)
	a.AllowAgent = cloneBoolPtr(a.AllowAgent)
	a.AllowMetaPrompt = cloneBoolPtr(a.AllowMetaPrompt)
	a.Claude = a.Claude.Clone()
	a.ACP = a.ACP.Clone()
	if a.Profiles != nil {
		profiles := make([]agentspec.Profile, len(a.Profiles))
		for i, p := range a.Profiles {
			p.Args = slices.Clone(p.Args)
			p.Env = maps.Clone(p.Env)
			p.Yolo = cloneBoolPtr(p.Yolo)
			p.ContextServers = cloneStringSlicePtr(p.ContextServers)
			p.AllowAgent = cloneBoolPtr(p.AllowAgent)
			p.AllowMetaPrompt = cloneBoolPtr(p.AllowMetaPrompt)
			p.Claude = p.Claude.Clone()
			profiles[i] = p
		}
		a.Profiles = profiles
	}
	return a
}

func cloneAgentsMap(m map[string]agentspec.Agent) map[string]agentspec.Agent {
	if m == nil {
		return nil
	}
	out := make(map[string]agentspec.Agent, len(m))
	for k, v := range m {
		out[k] = cloneAgent(v)
	}
	return out
}

func cloneShell(s agentspec.Shell) agentspec.Shell {
	s.Command = slices.Clone(s.Command)
	s.Args = slices.Clone(s.Args)
	s.Env = maps.Clone(s.Env)
	return s
}

func cloneContextServers(m map[string]mcp.Server) map[string]mcp.Server {
	if m == nil {
		return nil
	}
	out := make(map[string]mcp.Server, len(m))
	for k, s := range m {
		s.Enabled = cloneBoolPtr(s.Enabled)
		s.Settings = bytes.Clone(s.Settings)
		if s.Command != nil {
			cmd := *s.Command
			cmd.Args = slices.Clone(cmd.Args)
			cmd.Env = maps.Clone(cmd.Env)
			s.Command = &cmd
		}
		out[k] = s
	}
	return out
}

func cloneDecision(d config.Decision) config.Decision {
	d.Models = maps.Clone(d.Models)
	return d
}

func cloneTextModel(t config.TextModel) config.TextModel {
	return t.Clone()
}

func cloneWorkspace(w config.Workspace) config.Workspace {
	return config.Workspace{
		Sync:        cloneBoolPtr(w.Sync),
		SyncPlugins: cloneBoolPtr(w.SyncPlugins),
		SyncAgents:  cloneBoolPtr(w.SyncAgents),
	}
}

func cloneConfig(c *config.Config) *config.Config {
	if c == nil {
		c = config.Default()
	}
	out := *c
	out.Peers = slices.Clone(c.Peers)
	out.Discovery.TailnetHosts = slices.Clone(c.Discovery.TailnetHosts)
	out.P2P.LAN = cloneBoolPtr(c.P2P.LAN)
	out.P2P.I2PFallback = cloneBoolPtr(c.P2P.I2PFallback)
	out.P2P.Relays = slices.Clone(c.P2P.Relays)
	out.P2P.Mesh = c.P2P.Mesh.Clone()
	out.AHP.Origins = slices.Clone(c.AHP.Origins)
	out.Agents = cloneAgentsMap(c.Agents)
	out.Shell = cloneShell(c.Shell)
	out.ContextServers = cloneContextServers(c.ContextServers)
	out.Devices.Share = slices.Clone(c.Devices.Share)
	out.Workspace = cloneWorkspace(c.Workspace)
	out.Decision = cloneDecision(c.Decision)
	out.TextModel = cloneTextModel(c.TextModel)
	out.Handoff = c.Handoff
	out.ProjectDirs = slices.Clone(c.ProjectDirs)
	out.SSHHosts = config.CloneSSHHosts(c.SSHHosts)
	out.Restore = c.Restore.Clone()
	return &out
}

// agentFile follows the agents and MCP servers of the config file the
// daemon was started from, so an agent, a flag, a profile or a server
// edited there applies to the next session without a restart. Everything
// else in the file is read at start.
type agentFile struct {
	mu          sync.Mutex
	path        string
	sum         [32]byte
	hasSum      bool
	badSum      [32]byte
	hasBadSum   bool
	statMod     time.Time
	statSize    int64
	hasStat     bool
	reads       int
	read        bool
	agents      map[string]agentspec.Agent
	isolateHome bool
	shell       agentspec.Shell
	servers     map[string]mcp.Server
	// workspace is how the node shares its workspace.
	workspace        config.Workspace
	decision         config.Decision
	textModel        config.TextModel
	handoff          config.Handoff
	projectDirs      []string
	sshHosts         []config.SSHHost
	restore          config.Restore
	limits           config.Limits
	autoNameSessions bool
	adaptiveTitles   bool
	followUp         string
	agentMCPMode     string
	gen              uint64 // counts the times these were set
}

func (f *agentFile) setFromConfigLocked(c *config.Config) {
	f.agents = cloneAgentsMap(c.Agents)
	f.isolateHome = c.IsolateHome
	f.shell = cloneShell(c.Shell)
	f.servers = cloneContextServers(c.ContextServers)
	f.workspace = cloneWorkspace(c.Workspace)
	f.decision = cloneDecision(c.Decision)
	f.textModel = cloneTextModel(c.TextModel)
	f.handoff = c.Handoff
	f.projectDirs = config.NormalizeProjectDirs(c.ProjectDirs)
	f.sshHosts = config.NormalizeSSHHosts(c.SSHHosts)
	f.restore = c.Restore.Clone()
	f.limits = c.Limits
	f.autoNameSessions = c.AutoNameSessions
	f.adaptiveTitles = c.AdaptiveTitles
	f.followUp = c.FollowUp
	f.agentMCPMode = c.AgentMCPMode
	f.gen++
	f.read = true
}

func (d *Daemon) syncConfigFromAgentFileLocked(f *agentFile) {
	d.updateConfig(func(c *config.Config) {
		c.Agents = cloneAgentsMap(f.agents)
		c.IsolateHome = f.isolateHome
		c.Shell = cloneShell(f.shell)
		c.ContextServers = cloneContextServers(f.servers)
		c.Workspace = cloneWorkspace(f.workspace)
		c.Decision = cloneDecision(f.decision)
		c.TextModel = cloneTextModel(f.textModel)
		c.Handoff = f.handoff
		c.ProjectDirs = slices.Clone(f.projectDirs)
		c.SSHHosts = config.CloneSSHHosts(f.sshHosts)
		c.Restore = f.restore.Clone()
		c.Limits = f.limits
		c.AutoNameSessions = f.autoNameSessions
		c.AdaptiveTitles = f.adaptiveTitles
		c.FollowUp = f.followUp
		c.AgentMCPMode = f.agentMCPMode
	})
}

// FollowAgents makes the daemon read its agents from the config file at
// path whenever it changes, starting from the configuration it was given.
func (d *Daemon) FollowAgents(path string) {
	d.agentSync.applyMu.Lock()
	defer d.agentSync.applyMu.Unlock()
	f := &d.agentFile
	f.mu.Lock()
	f.path = path
	f.hasSum, f.hasBadSum, f.hasStat = false, false, false
	if fh, err := os.Open(path); err == nil {
		fi, statErr := fh.Stat()
		body, readErr := io.ReadAll(fh)
		_ = fh.Close()
		if statErr == nil && readErr == nil {
			f.reads++
			var file config.Config
			if json.Unmarshal(body, &file) == nil {
				file.TakeShell()
				if lerr := file.Limits.Validate(); lerr != nil {
					prev := f.limits
					if !f.read {
						prev = d.config().Limits
					}
					if prev.Validate() != nil {
						prev = config.Limits{}
					}
					d.log.Warn("invalid limits in config; retaining previous limits", "path", path, "err", lerr)
					file.Limits = prev
				}
				f.setFromConfigLocked(&file)
				f.sum, f.hasSum, f.hasBadSum = sha256.Sum256(body), true, false
				f.statMod, f.statSize, f.hasStat = fi.ModTime(), fi.Size(), true
				d.syncConfigFromAgentFileLocked(f)
			}
		}
	}
	f.mu.Unlock()
	if d.syncsAgentsSnapshot() {
		d.captureLocalAgentConfigLocked()
	}
}

// agents are what this daemon can launch now, the shell among them.
func (d *Daemon) agents() map[string]agentspec.Agent {
	f := d.followed()
	return agentspec.WithShell(f.agents, f.shell)
}

// isolateHome reports whether Mako's global isolated home is enabled.
func (d *Daemon) isolateHome() bool {
	return d.followed().isolateHome
}

// autoNameSessions reports whether node-wide opt-in automatic session naming is enabled.
func (d *Daemon) autoNameSessions() bool {
	return d.followed().autoNameSessions
}

// adaptiveTitles reports whether automatic session names follow the topic.
func (d *Daemon) adaptiveTitles() bool {
	return d.followed().adaptiveTitles
}

// contextServers are the MCP servers configured now.
func (d *Daemon) contextServers() map[string]mcp.Server {
	return d.followed().servers
}

// decisionConfig returns the active decision provider/model defaults.
func (d *Daemon) decisionConfig() config.Decision {
	return cloneDecision(d.followed().decision)
}

// textModelConfig returns the active lightweight text-generation model config.
func (d *Daemon) textModelConfig() config.TextModel {
	return cloneTextModel(d.followed().textModel)
}

// projectStorageDirs returns this node's configured default project storage locations.
func (d *Daemon) projectStorageDirs() []string {
	return slices.Clone(d.followed().projectDirs)
}

// updateConfigFile atomically mutates daemon-owned fields on the config file
// when FollowAgents is watching a path (or updates in-memory state when not).
func (d *Daemon) updateConfigFile(mutate func(*config.Config)) error {
	var autoNameChanged bool
	err := func() error {
		f := &d.agentFile
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.read {
			f.setFromConfigLocked(d.config())
		}
		prevAutoName, prevAdaptive := f.autoNameSessions, f.adaptiveTitles
		if f.path == "" {
			d.updateConfig(func(c *config.Config) {
				mutate(c)
			})
			f.setFromConfigLocked(d.config())
			autoNameChanged = f.autoNameSessions != prevAutoName || f.adaptiveTitles != prevAdaptive
			return nil
		}
		unlock, err := config.LockFile(f.path)
		if err != nil {
			return err
		}
		defer unlock()

		// Unmarshal disk JSON into a fresh config.Default() so sections or nested
		// fields removed on disk are never resurrected from in-memory state.
		var cfg *config.Config
		if body, err := os.ReadFile(f.path); err == nil {
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(body, &raw); err != nil {
				return err
			}
			cur := d.config()
			cfg = config.Default()
			if cur.NodeID != "" {
				cfg.NodeID = cur.NodeID
			}
			if cur.Name != "" {
				cfg.Name = cur.Name
			}
			cfg.SSHKey = config.DefaultSSHKey()
			if _, ok := raw["agents"]; ok {
				cfg.Agents = nil
			}
			if err := json.Unmarshal(body, cfg); err != nil {
				return err
			}
			cfg.TakeShell()
		} else if os.IsNotExist(err) {
			cfg = cloneConfig(d.config())
		} else {
			return err
		}
		mutate(cfg)
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			return err
		}
		body, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return err
		}
		payload := append(body, '\n')
		if err := fsutil.Write(f.path, payload); err != nil {
			return err
		}
		var written config.Config
		if err := json.Unmarshal(payload, &written); err != nil {
			return err
		}
		written.TakeShell()
		f.setFromConfigLocked(&written)
		f.sum = sha256.Sum256(payload)
		f.hasSum = true
		f.hasBadSum = false
		if fi, err := os.Stat(f.path); err == nil {
			f.statMod, f.statSize, f.hasStat = fi.ModTime(), fi.Size(), true
		} else {
			f.hasStat = false
		}
		d.syncConfigFromAgentFileLocked(f)
		autoNameChanged = f.autoNameSessions != prevAutoName || f.adaptiveTitles != prevAdaptive
		return nil
	}()
	if err != nil {
		return err
	}
	if autoNameChanged {
		d.syncProjectAgents()
	}
	return nil
}

// setDecisionConfig updates the daemon's decision defaults and persists them
// when FollowAgents is watching a configuration file.
func (d *Daemon) setDecisionConfig(next config.Decision) error {
	cp := cloneDecision(next)
	return d.updateConfigFile(func(c *config.Config) {
		c.Decision = cloneDecision(cp)
	})
}

// setTextModelConfig updates the daemon's lightweight text model config and
// persists it when FollowAgents is watching a configuration file.
func (d *Daemon) setTextModelConfig(next config.TextModel) error {
	cp := cloneTextModel(next)
	if err := d.updateConfigFile(func(c *config.Config) {
		c.TextModel = cloneTextModel(cp)
	}); err != nil {
		return err
	}
	d.resetBranchBreaker()
	return nil
}

// followedConfig is what the daemon follows of its config file.
type followedConfig struct {
	agents           map[string]agentspec.Agent
	isolateHome      bool
	shell            agentspec.Shell
	servers          map[string]mcp.Server
	workspace        config.Workspace
	decision         config.Decision
	textModel        config.TextModel
	handoff          config.Handoff
	projectDirs      []string
	sshHosts         []config.SSHHost
	restore          config.Restore
	limits           config.Limits
	autoNameSessions bool
	adaptiveTitles   bool
	followUp         string
	agentMCPMode     string
	gen              uint64 // counts the times these were set
}

func (d *Daemon) followed() followedConfig {
	f := &d.agentFile
	f.mu.Lock()
	if !f.read {
		f.setFromConfigLocked(d.config())
	}
	now := followedConfig{agents: f.agents, isolateHome: f.isolateHome, shell: f.shell, servers: f.servers, workspace: f.workspace, decision: f.decision, textModel: f.textModel, handoff: f.handoff, projectDirs: f.projectDirs, sshHosts: f.sshHosts, restore: f.restore, limits: f.limits, autoNameSessions: f.autoNameSessions, adaptiveTitles: f.adaptiveTitles, followUp: f.followUp, agentMCPMode: f.agentMCPMode, gen: f.gen}
	reloaded := false
	autoNameChanged := false
	if f.path != "" {
		fi, err := os.Stat(f.path)
		if err != nil {
			f.hasStat = false
		} else if !f.hasStat || !fi.ModTime().Equal(f.statMod) || fi.Size() != f.statSize {
			if fh, err := os.Open(f.path); err == nil {
				readInfo, statErr := fh.Stat()
				body, readErr := io.ReadAll(fh)
				_ = fh.Close()
				if statErr == nil && readErr == nil {
					f.reads++
					f.statMod, f.statSize, f.hasStat = readInfo.ModTime(), readInfo.Size(), true
					sum := sha256.Sum256(body)
					if !f.hasSum || sum != f.sum {
						var file config.Config
						if err := json.Unmarshal(body, &file); err != nil {
							if !f.hasBadSum || sum != f.badSum {
								f.badSum, f.hasBadSum = sum, true
								d.log.Warn("config changed but cannot be read; keeping the agents", "path", f.path, "err", err)
							}
						} else {
							file.TakeShell()
							if lerr := file.Limits.Validate(); lerr != nil {
								d.log.Warn("invalid limits in config; retaining previous limits", "path", f.path, "err", lerr)
								file.Limits = f.limits
							}
							prevAutoName, prevAdaptive := f.autoNameSessions, f.adaptiveTitles
							f.setFromConfigLocked(&file)
							f.sum, f.hasSum, f.hasBadSum = sum, true, false
							d.syncConfigFromAgentFileLocked(f)
							now = followedConfig{agents: f.agents, isolateHome: f.isolateHome, shell: f.shell, servers: f.servers, workspace: f.workspace, decision: f.decision, textModel: f.textModel, handoff: f.handoff, projectDirs: f.projectDirs, sshHosts: f.sshHosts, restore: f.restore, limits: f.limits, autoNameSessions: f.autoNameSessions, adaptiveTitles: f.adaptiveTitles, followUp: f.followUp, agentMCPMode: f.agentMCPMode, gen: f.gen}
							reloaded = true
							autoNameChanged = f.autoNameSessions != prevAutoName || f.adaptiveTitles != prevAdaptive
							d.log.Info("configuration reloaded", "path", f.path)
						}
					}
				} else {
					f.hasStat = false
				}
			} else {
				f.hasStat = false
			}
		}
	}
	f.mu.Unlock()
	if reloaded {
		d.onConfigReloaded()
		if autoNameChanged {
			d.syncProjectAgents()
		}
	}
	return now
}

func (d *Daemon) onConfigReloaded() {
	d.syncPprof()
	d.syncJSRuntime()
	if d.ssh != nil {
		d.ssh.sync(d.config().SSHHosts)
	}
	if d.syncsAgents() {
		d.captureLocalAgentConfig()
	}
	if d.syncsPlugins() {
		d.captureLocalPluginConfig()
		d.pluginConfigSync.applyWanted() // what came while it did not sync them
	}
	d.syncProjectAgentsFromReload()
	d.changes.fire(true, true)
	d.pokeStatus()
}

// agentInfo lists the agents for this node's local record: names and what their
// drivers say of them, since flags and environment, keys among them, stay here.
func (d *Daemon) agentInfo() []*protocol.AgentInfo {
	return d.agentInfoForCaller(false)
}

func (d *Daemon) agentInfoForCaller(forPeer bool) []*protocol.AgentInfo {
	fc := d.followed()
	envSnap := captureAgentInfoEnv()
	if infos := d.agentInfoSeen.fresh(fc.gen, d.coreBinary, envSnap); infos != nil {
		return d.withSyncConflicts(infos, forPeer)
	}
	at := time.Now()
	infos, files := d.readAgentInfo(fc)
	d.agentInfoSeen.keep(infos, fc.gen, d.coreBinary, envSnap, files, at)
	return d.withSyncConflicts(infos, forPeer)
}

// agentInfoFresh is how old a cached agentInfo snapshot may be when config,
// watched environment variables, and native agent settings files have not
// changed. Within this window, watchState ticks, listNodes RPCs, and request
// welcomes reuse the immutable snapshot without re-probing PATH or re-reading
// driver settings.
const agentInfoFresh = 5 * time.Second

// recentAgentInfo is agentInfoForCaller as last read under the config as it
// is now, at most agentInfoFresh ago: for the welcome of every request,
// most of which do not look at it. Reading it looks for each agent's
// program on the PATH and reads its settings.
func (d *Daemon) recentAgentInfo(forPeer bool) []*protocol.AgentInfo {
	if infos := d.agentInfoSeen.recent(d.followed().gen); infos != nil {
		return d.withSyncConflicts(infos, forPeer)
	}
	return d.agentInfoForCaller(forPeer)
}

type agentInfoEnvSnap struct {
	path            string
	home            string
	userProfile     string
	makoHome        string
	codexHome       string
	claudeConfigDir string
	claudeEffort    string
	sshTTY          string
	sshConnection   string
	sshClient       string
}

func captureAgentInfoEnv() agentInfoEnvSnap {
	return agentInfoEnvSnap{
		path:            os.Getenv("PATH"),
		home:            os.Getenv("HOME"),
		userProfile:     os.Getenv("USERPROFILE"),
		makoHome:        os.Getenv("MAKO_HOME"),
		codexHome:       os.Getenv("CODEX_HOME"),
		claudeConfigDir: os.Getenv("CLAUDE_CONFIG_DIR"),
		claudeEffort:    os.Getenv("CLAUDE_CODE_EFFORT_LEVEL"),
		sshTTY:          os.Getenv("SSH_TTY"),
		sshConnection:   os.Getenv("SSH_CONNECTION"),
		sshClient:       os.Getenv("SSH_CLIENT"),
	}
}

type agentInfoFileStat struct {
	path    string
	exists  bool
	modTime time.Time
	size    int64
	mode    fs.FileMode
	fi      fs.FileInfo
}

func statAgentInfoFile(path string) agentInfoFileStat {
	fi, err := os.Stat(path)
	if err != nil {
		return agentInfoFileStat{path: path}
	}
	return agentInfoFileStat{
		path:    path,
		exists:  true,
		modTime: fi.ModTime(),
		size:    fi.Size(),
		mode:    fi.Mode(),
		fi:      fi,
	}
}

func agentInfoFilesUnchanged(files []agentInfoFileStat) bool {
	for i := range files {
		want := &files[i]
		fi, err := os.Stat(want.path)
		if err != nil {
			if want.exists {
				return false
			}
			continue
		}
		if !want.exists ||
			fi.Size() != want.size ||
			!fi.ModTime().Equal(want.modTime) ||
			fi.Mode() != want.mode ||
			!os.SameFile(want.fi, fi) {
			return false
		}
	}
	return true
}

// agentInfoSeen is the agents' info as last read, never changed in place.
type agentInfoSeen struct {
	mu         sync.Mutex
	infos      []*protocol.AgentInfo
	gen        uint64 // the followedConfig's it was read under
	coreBinary string
	env        agentInfoEnvSnap
	files      []agentInfoFileStat // immutable once stored
	at         time.Time           // when the read began
	reads      int                 // total readAgentInfo executions (for tests)
}

// keep takes infos, unless a newer config generation or a read that began
// later under the same generation came first.
func (a *agentInfoSeen) keep(infos []*protocol.AgentInfo, gen uint64, coreBinary string, env agentInfoEnvSnap, files []agentInfoFileStat, at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	if a.infos == nil || gen > a.gen || (gen == a.gen && !at.Before(a.at)) {
		a.infos = infos
		a.gen = gen
		a.coreBinary = coreBinary
		a.env = env
		a.files = files
		a.at = at
	}
}

// recent is the info read under config gen lately, nil for none.
func (a *agentInfoSeen) recent(gen uint64) []*protocol.AgentInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.infos == nil || a.gen != gen || time.Since(a.at) >= agentInfoFresh {
		return nil
	}
	return a.infos
}

// fresh returns the cached info when config gen, coreBinary, watched env,
// freshness window, and native agent settings file stats all match.
func (a *agentInfoSeen) fresh(gen uint64, coreBinary string, env agentInfoEnvSnap) []*protocol.AgentInfo {
	a.mu.Lock()
	if a.infos == nil || a.gen != gen || a.coreBinary != coreBinary || a.env != env || time.Since(a.at) >= agentInfoFresh {
		a.mu.Unlock()
		return nil
	}
	infos := a.infos
	files := a.files
	a.mu.Unlock()
	if !agentInfoFilesUnchanged(files) {
		return nil
	}
	return infos
}

// withSyncConflicts is infos with the conflicts of the agents' settings
// synced, which this node's own front-ends alone are told of.
func (d *Daemon) withSyncConflicts(infos []*protocol.AgentInfo, forPeer bool) []*protocol.AgentInfo {
	out := slices.Clone(infos)
	if forPeer {
		return out
	}
	for i, info := range out {
		if c, ok := d.agentSync.conflictFor(info.GetName()); ok {
			out[i] = proto.CloneOf(info)
			out[i].SyncConflict = c.Summary
		}
	}
	return out
}

func collectSettingsFlagFiles(args []string, env map[string]string, add func(string)) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		var raw string
		switch {
		case arg == "--settings" && i+1 < len(args):
			i++
			raw = args[i]
		case strings.HasPrefix(arg, "--settings="):
			raw = strings.TrimPrefix(arg, "--settings=")
		default:
			continue
		}
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "{") {
			continue
		}
		if raw == "~" || strings.HasPrefix(raw, "~/") {
			if home, err := agent.LaunchHome(env); err == nil && home != "" {
				raw = home + raw[1:]
			}
		}
		add(raw)
	}
}

func collectNativeSettingsFiles(name string, cmd []string, env map[string]string, add func(string)) {
	switch name {
	case "codex":
		if homeDir := codexappserver.HomeDir(env); homeDir != "" {
			add(filepath.Join(homeDir, "config.toml"))
		}
		for _, p := range codexappserver.ConfigModelEffortPaths(cmd, env) {
			add(p)
		}
	case "claude":
		if len(cmd) > 1 {
			collectSettingsFlagFiles(cmd[1:], env, add)
		}
		configDir := strings.TrimSpace(env["CLAUDE_CONFIG_DIR"])
		if configDir == "" {
			home := env["HOME"]
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			if home != "" {
				configDir = filepath.Join(home, ".claude")
			}
		}
		if configDir != "" {
			add(filepath.Join(configDir, "settings.json"))
		}
	case "agy":
		if len(cmd) > 1 {
			collectSettingsFlagFiles(cmd[1:], env, add)
		}
		if home, err := agent.LaunchHome(env); err == nil && home != "" {
			add(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"))
		}
	}
}

func (d *Daemon) readAgentInfo(fc followedConfig) ([]*protocol.AgentInfo, []agentInfoFileStat) {
	configured := agentspec.WithShell(fc.agents, fc.shell)
	isolate := fc.isolateHome
	defaultAgentMCP := fc.servers[agentMCPName].On()
	agentMCPEnabled := func(picks *[]string) bool {
		if picks != nil {
			return slices.Contains(*picks, agentMCPName)
		}
		return defaultAgentMCP
	}

	names := agentspec.Offered(configured)
	out := make([]*protocol.AgentInfo, len(names))
	var watchedFiles []agentInfoFileStat
	seenFile := map[string]struct{}{}
	watchFile := func(path string) {
		if path == "" {
			return
		}
		clean := filepath.Clean(path)
		if _, dup := seenFile[clean]; dup {
			return
		}
		seenFile[clean] = struct{}{}
		watchedFiles = append(watchedFiles, statAgentInfoFile(clean))
	}

	for i, name := range names {
		a, _ := agentspec.Lookup(name, configured)
		allowAgent := a.AgentAllowed()
		allowMetaPrompt := a.MetaPromptAllowed()
		var nativeModel, nativeEffort, nativePlanner, nativeExecutor string
		if !a.IsACP() {
			dsr, hasDSR := agentreg.As[agent.DefaultSettingsReader](name)
			osr, hasOSR := agentreg.As[agent.Orchestrator](name)
			if hasDSR || hasOSR {
				cmd := a.Command
				if len(a.Args) > 0 {
					cmd = make([]string, 0, len(a.Command)+len(a.Args))
					cmd = append(cmd, a.Command...)
					cmd = append(cmd, a.Args...)
				}
				env := agentspec.IsolatedHomeEnvForAgent(name, isolate, configured)
				// Stat native settings files BEFORE reading them so any edit
				// racing with this read invalidates the cache on the next check.
				collectNativeSettingsFiles(name, cmd, env, watchFile)
				l := agent.Launch{Command: cmd, Env: env}
				if hasDSR {
					nativeModel, nativeEffort = dsr.DefaultModelEffort(l)
				}
				if hasOSR {
					nativePlanner, nativeExecutor = osr.DefaultOrchestrator(l)
				}
			}
		}
		info := &protocol.AgentInfo{
			Name:                 name,
			Profiles:             a.ProfileNames(),
			Yolo:                 a.EffectiveYolo(name),
			Model:                cmp.Or(a.Model, nativeModel),
			Effort:               cmp.Or(a.Effort, nativeEffort),
			OrchestratorPlanner:  cmp.Or(a.Agy.OrchestratorPlanner, nativePlanner),
			OrchestratorExecutor: cmp.Or(a.Agy.OrchestratorExecutor, nativeExecutor),
			AllowAgent:           &allowAgent,
			AllowMetaPrompt:      &allowMetaPrompt,
		}
		var hasServers, hasPrompter bool
		if a.IsACP() {
			acpInfo := acp.Default().Info()
			if name == "omp" {
				if e, ok := agentreg.Lookup(name); ok {
					acpInfo = e.Info
				}
			}
			c := acpInfo.Color
			info.Icon, info.Caps, info.Color = acpInfo.Icon, acp.Caps, protocol.RGBA(c.R, c.G, c.B, c.A)
			hasServers, hasPrompter = true, true
		} else if e, ok := agentreg.Lookup(name); ok {
			c := e.Info.Color
			info.Icon, info.Caps, info.Color = e.Info.Icon, e.Caps, protocol.RGBA(c.R, c.G, c.B, c.A)
			_, hasServers = e.Driver.(agent.Servers)
			_, hasPrompter = e.Driver.(agent.Prompter)
		}
		if name == "omp" && strings.EqualFold(strings.TrimSpace(a.Protocol), agentspec.ProtocolOMPRPC) {
			info.Caps |= protocol.CapOMPRPC
			hasServers, hasPrompter = true, true
		}
		if diag, ok := agentreg.As[agent.SignInDiagnoser](name); ok {
			info.SignInNote = diag.SignInDiagnostic(a.Env)
		}
		if !hasServers && len(a.Command) > 0 {
			if found, ok := agentreg.ByProgram(a.Command[0]); ok {
				_, hasServers = found.Driver.(agent.Servers)
				_, hasPrompter = found.Driver.(agent.Prompter)
			}
		}
		if !a.IsACP() {
			if nativeDrv, ok := nativeAgentDriver(name, a.Command); ok {
				info.Caps |= agent.LaunchCaps(nativeDrv)
			}
		}
		canSpawn := a.Launchable() && hasServers && hasPrompter
		// Never one whose session this daemon refuses (sessionlessReason).
		info.Spawnable = canSpawn && d.sessionlessReason(a, "") == "" && agentMCPEnabled(nil) && allowAgent
		if len(a.Profiles) > 0 {
			details := make([]*protocol.AgentProfileInfo, len(a.Profiles))
			for j, p := range a.Profiles {
				yolo := p.EffectiveYolo(name, a)
				allowAgent := p.EffectiveAgentAllowed(a)
				allowMetaPrompt := p.EffectiveMetaPromptAllowed(a)
				details[j] = &protocol.AgentProfileInfo{
					Name:                 p.Name,
					Description:          p.Description,
					Model:                cmp.Or(p.Model, a.Model, nativeModel),
					Effort:               cmp.Or(p.Effort, a.Effort, nativeEffort),
					OrchestratorPlanner:  cmp.Or(p.Agy.OrchestratorPlanner, a.Agy.OrchestratorPlanner, nativePlanner),
					OrchestratorExecutor: cmp.Or(p.Agy.OrchestratorExecutor, a.Agy.OrchestratorExecutor, nativeExecutor),
					Yolo:                 yolo,
					Spawnable:            canSpawn && d.sessionlessReason(a, p.Name) == "" && agentMCPEnabled(p.ContextServers) && allowAgent,
					AllowAgent:           &allowAgent,
					AllowMetaPrompt:      &allowMetaPrompt,
				}
			}
			info.ProfileDetails = details
		}
		out[i] = info
	}
	return out, watchedFiles
}

func profileContextServers(a agentspec.Agent, profileName string) *[]string {
	if profileName == "" {
		return nil
	}
	if p, ok := a.Profile(profileName); ok {
		return p.ContextServers
	}
	return nil
}

func (d *Daemon) supportsAgentMCP(agentName, profileName string, configured map[string]agentspec.Agent) bool {
	a, ok := agentspec.Lookup(agentName, configured)
	if !ok || !a.Launchable() {
		return false
	}
	if a.IsACP() || (agentName == "omp" && strings.EqualFold(strings.TrimSpace(a.Protocol), agentspec.ProtocolOMPRPC)) {
		return d.agentMCPEnabled(profileContextServers(a, profileName))
	}
	drv, ok := agentreg.ByProgram(a.Command[0])
	if !ok {
		return false
	}
	if _, ok := drv.Driver.(agent.Servers); !ok {
		return false
	}
	return d.agentMCPEnabled(profileContextServers(a, profileName))
}

func (d *Daemon) sessionAgentMCPEnabled(info *protocol.SessionInfo) bool {
	if info == nil || info.GetState() != protocol.StateRunning {
		return false
	}
	a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
	return d.agentMCPEnabled(profileContextServers(a, info.GetProfile()))
}
