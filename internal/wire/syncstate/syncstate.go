// Package syncstate implements Pure-Go HLC CRDT merge, digest, healing, and
// secret-stripping sanitization for P2P plugin config and agent config sync
// (protocol revision 47).
package syncstate

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/crdtwire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// HLC conversions -------------------------------------------------------------

// ToHLC converts a protocol HLC message to a crdt.HLC.
func ToHLC(p *protocol.HLC) crdt.HLC { return crdtwire.ToHLC(p) }

// FromHLC converts a crdt.HLC to a protocol HLC message.
func FromHLC(h crdt.HLC) *protocol.HLC { return crdtwire.FromHLC(h) }

func takeClock(h crdt.HLC, clock *crdt.Clock, physNow int64) bool {
	if h.IsZero() || crdt.Quarantined(h, physNow) {
		return false
	}
	if clock != nil {
		clock.Observe(h, physNow)
	}
	return true
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

func compareBytesReg(a, b *protocol.BytesReg) int {
	if c := compareBool(a.GetDeleted(), b.GetDeleted()); c != 0 {
		return c
	}
	return bytes.Compare(a.GetValue(), b.GetValue())
}

func compareInstallEntry(a, b *protocol.PluginInstallSyncEntry) int {
	return cmp.Or(
		compareBool(a.GetInstalled(), b.GetInstalled()),
		strings.Compare(a.GetRegistry(), b.GetRegistry()),
		strings.Compare(a.GetKey(), b.GetKey()),
		strings.Compare(a.GetVersion(), b.GetVersion()),
	)
}

func mergeBoolReg(dst **protocol.BoolReg, src *protocol.BoolReg, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	sh := ToHLC(src.GetClock())
	if !takeClock(sh, clock, physNow) {
		return false
	}
	r := crdt.Register[bool]{Value: (*dst).GetValue(), Clock: ToHLC((*dst).GetClock())}
	if !crdt.MergeBy(&r, crdt.Register[bool]{Value: src.GetValue(), Clock: sh}, key, compareBool) {
		return false
	}
	*dst = &protocol.BoolReg{Value: r.Value, Clock: FromHLC(r.Clock)}
	return true
}

func mergeBytesReg(dst **protocol.BytesReg, src *protocol.BytesReg, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	sh := ToHLC(src.GetClock())
	if !takeClock(sh, clock, physNow) {
		return false
	}
	dh := ToHLC((*dst).GetClock())
	c := crdt.Compare(sh, dh, key)
	if c < 0 || (c == 0 && *dst != nil && compareBytesReg(src, *dst) <= 0) {
		return false
	}
	var val []byte
	if len(src.GetValue()) > 0 {
		val = bytes.Clone(src.GetValue())
	}
	*dst = &protocol.BytesReg{
		Value:   val,
		Deleted: src.GetDeleted(),
		Clock:   FromHLC(sh),
	}
	return true
}

func metaOf(m *protocol.ElementMeta) crdt.ElementMeta {
	var e crdt.ElementMeta
	if m == nil {
		return e
	}
	e.AddedAt = ToHLC(m.GetAddedAt())
	e.RemovedAt = ToHLC(m.GetRemovedAt())
	if rk := ToHLC(m.GetRankClock()); !rk.IsZero() {
		e.Rank, e.RankClock = m.GetRank(), rk
	}
	return e
}

func pbMeta(e crdt.ElementMeta) *protocol.ElementMeta {
	return &protocol.ElementMeta{
		AddedAt:   FromHLC(e.AddedAt),
		RemovedAt: FromHLC(e.RemovedAt),
		Rank:      e.Rank,
		RankClock: FromHLC(e.RankClock),
	}
}

func mergeElementMeta(dst **protocol.ElementMeta, src *protocol.ElementMeta, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	var o crdt.ElementMeta
	if sa := ToHLC(src.GetAddedAt()); takeClock(sa, clock, physNow) {
		o.AddedAt = sa
	}
	if sr := ToHLC(src.GetRemovedAt()); takeClock(sr, clock, physNow) {
		o.RemovedAt = sr
	}
	if rk := ToHLC(src.GetRankClock()); takeClock(rk, clock, physNow) {
		o.Rank, o.RankClock = src.GetRank(), rk
	}
	e := metaOf(*dst)
	if !e.Merge(o, key) {
		return false
	}
	*dst = pbMeta(e)
	return true
}

func mergeInstallEntry(dst **protocol.PluginInstallSyncEntry, src *protocol.PluginInstallSyncEntry, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	sh := ToHLC(src.GetClock())
	if !takeClock(sh, clock, physNow) {
		return false
	}
	dh := ToHLC((*dst).GetClock())
	c := crdt.Compare(sh, dh, key)
	if c < 0 || (c == 0 && *dst != nil && compareInstallEntry(src, *dst) <= 0) {
		return false
	}
	*dst = &protocol.PluginInstallSyncEntry{
		Installed: src.GetInstalled(),
		Registry:  src.GetRegistry(),
		Key:       src.GetKey(),
		Version:   src.GetVersion(),
		Clock:     FromHLC(sh),
	}
	return true
}

// ElementLive reports whether an ElementMeta set member is currently active.
func ElementLive(m *protocol.ElementMeta, key string) bool {
	return metaOf(m).Active(key)
}

func anchoredClocks(nodeID string, visit func(func(key string, p **protocol.HLC))) bool {
	anchored := false
	visit(func(_ string, p **protocol.HLC) {
		if p == nil || *p == nil {
			return
		}
		h := *p
		if h.GetWallTime() > 0 || (h.GetNodeId() != "" && h.GetNodeId() != nodeID) {
			anchored = true
		}
	})
	return anchored
}

func observeClocks(clock *crdt.Clock, physNow int64, visit func(func(key string, p **protocol.HLC))) {
	if clock == nil {
		return
	}
	visit(func(_ string, p **protocol.HLC) {
		if p != nil && *p != nil {
			takeClock(ToHLC(*p), clock, physNow)
		}
	})
}

func healClocks(clock *crdt.Clock, physNow int64, visit func(func(key string, p **protocol.HLC))) bool {
	if clock == nil {
		return false
	}
	type ahead struct {
		key string
		ptr **protocol.HLC
		old crdt.HLC
	}
	self := clock.NodeID()
	var own []ahead
	var kept []crdt.HLC
	visit(func(key string, p **protocol.HLC) {
		if p == nil || *p == nil {
			return
		}
		c := ToHLC(*p)
		if c.IsZero() {
			return
		}
		if c.NodeID == self && crdt.Quarantined(c, physNow) {
			own = append(own, ahead{key: key, ptr: p, old: c})
			return
		}
		if !crdt.Quarantined(c, physNow) {
			kept = append(kept, c)
		}
	})
	if len(own) == 0 {
		for _, c := range kept {
			clock.Observe(c, physNow)
		}
		return false
	}
	clock.Anchor()
	if clock.Ahead(physNow) {
		_ = clock.Now(physNow)
	}
	for _, c := range kept {
		clock.Observe(c, physNow)
	}
	slices.SortFunc(own, func(a, b ahead) int {
		return cmp.Or(
			cmp.Compare(a.old.WallTime, b.old.WallTime),
			cmp.Compare(a.old.Logical, b.old.Logical),
			cmp.Compare(a.key, b.key),
		)
	})
	var tick crdt.HLC
	for i, a := range own {
		if i == 0 || a.old != own[i-1].old {
			tick = clock.Now(physNow)
		}
		*a.ptr = FromHLC(tick)
	}
	return true
}

// PluginConfigSyncState CRDT --------------------------------------------------

func eachPluginConfigClock(st *protocol.PluginConfigSyncState, fn func(key string, p **protocol.HLC)) {
	if st == nil {
		return
	}
	for url, m := range st.GetRegistries() {
		if m == nil {
			continue
		}
		fn("plugin:reg:"+url+"\x00add", &m.AddedAt)
		fn("plugin:reg:"+url+"\x00rem", &m.RemovedAt)
		fn("plugin:reg:"+url+"\x00rank", &m.RankClock)
	}
	if r := st.GetNoDefaultRegistry(); r != nil {
		fn("plugin:no_default_registry", &r.Clock)
	}
	for id, e := range st.GetInstalls() {
		if e != nil {
			fn("plugin:inst:"+id, &e.Clock)
		}
	}
	for id, b := range st.GetDisabled() {
		if b != nil {
			fn("plugin:dis:"+id, &b.Clock)
		}
	}
	for k, r := range st.GetSettings() {
		if r != nil {
			fn("plugin:set:"+k, &r.Clock)
		}
	}
}

// AnchoredPluginConfig reports whether st holds a timed stamp or a stamp from
// a node other than nodeID.
func AnchoredPluginConfig(st *protocol.PluginConfigSyncState, nodeID string) bool {
	return anchoredClocks(nodeID, func(fn func(string, **protocol.HLC)) {
		eachPluginConfigClock(st, fn)
	})
}

// EmptyPluginConfig reports whether st holds no replicated entries.
func EmptyPluginConfig(st *protocol.PluginConfigSyncState) bool {
	if st == nil {
		return true
	}
	return len(st.GetRegistries()) == 0 &&
		st.GetNoDefaultRegistry() == nil &&
		len(st.GetInstalls()) == 0 &&
		len(st.GetDisabled()) == 0 &&
		len(st.GetSettings()) == 0
}

// DigestPluginConfig returns a deterministic 32-byte SHA-256 hash of st, or nil
// when st is empty.
func DigestPluginConfig(st *protocol.PluginConfigSyncState) []byte {
	if EmptyPluginConfig(st) {
		return nil
	}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(st)
	if err != nil {
		data = []byte(err.Error())
	}
	sum := sha256.Sum256(data)
	return sum[:]
}

// ObservePluginConfig advances clock with every non-quarantined stamp in st.
func ObservePluginConfig(st *protocol.PluginConfigSyncState, clock *crdt.Clock, physNow int64) {
	if st == nil || clock == nil {
		return
	}
	observeClocks(clock, physNow, func(fn func(string, **protocol.HLC)) {
		eachPluginConfigClock(st, fn)
	})
}

// HealPluginConfig re-stamps entries from clock.NodeID() that stand ahead of
// physNow + MaxClockDrift while preserving their causal order.
func HealPluginConfig(st *protocol.PluginConfigSyncState, clock *crdt.Clock, physNow int64) bool {
	if st == nil || clock == nil {
		return false
	}
	return healClocks(clock, physNow, func(fn func(string, **protocol.HLC)) {
		eachPluginConfigClock(st, fn)
	})
}

// MergePluginConfig merges src into dst field by field and returns whether dst
// changed.
func MergePluginConfig(dst, src *protocol.PluginConfigSyncState, clock *crdt.Clock, physNow int64) bool {
	if dst == nil || src == nil {
		return false
	}
	changed := false
	if mergeBoolReg(&dst.NoDefaultRegistry, src.GetNoDefaultRegistry(), "plugin:no_default_registry", clock, physNow) {
		changed = true
	}
	for url, sm := range src.GetRegistries() {
		if url == "" {
			continue
		}
		cur := dst.Registries[url]
		if mergeElementMeta(&cur, sm, "plugin:reg:"+url, clock, physNow) {
			if dst.Registries == nil {
				dst.Registries = map[string]*protocol.ElementMeta{}
			}
			dst.Registries[url] = cur
			changed = true
		}
	}
	for id, se := range src.GetInstalls() {
		if id == "" {
			continue
		}
		cur := dst.Installs[id]
		if mergeInstallEntry(&cur, se, "plugin:inst:"+id, clock, physNow) {
			if dst.Installs == nil {
				dst.Installs = map[string]*protocol.PluginInstallSyncEntry{}
			}
			dst.Installs[id] = cur
			changed = true
		}
	}
	for id, sb := range src.GetDisabled() {
		if id == "" {
			continue
		}
		cur := dst.Disabled[id]
		if mergeBoolReg(&cur, sb, "plugin:dis:"+id, clock, physNow) {
			if dst.Disabled == nil {
				dst.Disabled = map[string]*protocol.BoolReg{}
			}
			dst.Disabled[id] = cur
			changed = true
		}
	}
	for k, sr := range src.GetSettings() {
		if _, _, _, ok := ParseSettingSyncKey(k); !ok {
			continue
		}
		cur := dst.Settings[k]
		if mergeBytesReg(&cur, sr, "plugin:set:"+k, clock, physNow) {
			if dst.Settings == nil {
				dst.Settings = map[string]*protocol.BytesReg{}
			}
			dst.Settings[k] = cur
			changed = true
		}
	}
	return changed
}

// LiveRegistries returns the sorted custom registry URLs currently active in st.
func LiveRegistries(st *protocol.PluginConfigSyncState) []string {
	var out []string
	for url, m := range st.GetRegistries() {
		if ElementLive(m, "plugin:reg:"+url) {
			out = append(out, url)
		}
	}
	slices.Sort(out)
	return out
}

// SettingSyncKey formats the CRDT map key for one non-secret plugin setting.
func SettingSyncKey(pluginID, scopeKey, settingKey string) string {
	return pluginID + "\x00" + scopeKey + "\x00" + settingKey
}

// ParseSettingSyncKey splits a plugin setting CRDT key into its parts.
func ParseSettingSyncKey(k string) (pluginID, scopeKey, settingKey string, ok bool) {
	parts := strings.Split(k, "\x00")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// AgentSyncState CRDT ---------------------------------------------------------

func eachAgentConfigClock(st *protocol.AgentSyncState, fn func(key string, p **protocol.HLC)) {
	if st == nil {
		return
	}
	for name, r := range st.GetAgents() {
		if r != nil {
			fn("agent:def:"+name, &r.Clock)
		}
	}
	for id, r := range st.GetContextServers() {
		if r != nil {
			fn("agent:mcp:"+id, &r.Clock)
		}
	}
	for name, r := range st.GetSkills() {
		if r != nil {
			fn("agent:skill:"+name, &r.Clock)
		}
	}
	for file, r := range st.GetMetaPrompts() {
		if r != nil {
			fn("agent:mp:"+file, &r.Clock)
		}
	}
}

// AnchoredAgentConfig reports whether st holds a timed stamp or a stamp from
// a node other than nodeID.
func AnchoredAgentConfig(st *protocol.AgentSyncState, nodeID string) bool {
	return anchoredClocks(nodeID, func(fn func(string, **protocol.HLC)) {
		eachAgentConfigClock(st, fn)
	})
}

// EmptyAgentConfig reports whether st holds no replicated entries.
func EmptyAgentConfig(st *protocol.AgentSyncState) bool {
	if st == nil {
		return true
	}
	return len(st.GetAgents()) == 0 &&
		len(st.GetContextServers()) == 0 &&
		len(st.GetSkills()) == 0 &&
		len(st.GetMetaPrompts()) == 0
}

// DigestAgentConfig returns a deterministic 32-byte SHA-256 hash of st, or nil
// when st is empty.
func DigestAgentConfig(st *protocol.AgentSyncState) []byte {
	if EmptyAgentConfig(st) {
		return nil
	}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(st)
	if err != nil {
		data = []byte(err.Error())
	}
	sum := sha256.Sum256(data)
	return sum[:]
}

// ObserveAgentConfig advances clock with every non-quarantined stamp in st.
func ObserveAgentConfig(st *protocol.AgentSyncState, clock *crdt.Clock, physNow int64) {
	if st == nil || clock == nil {
		return
	}
	observeClocks(clock, physNow, func(fn func(string, **protocol.HLC)) {
		eachAgentConfigClock(st, fn)
	})
}

// HealAgentConfig re-stamps entries from clock.NodeID() that stand ahead of
// physNow + MaxClockDrift while preserving their causal order.
func HealAgentConfig(st *protocol.AgentSyncState, clock *crdt.Clock, physNow int64) bool {
	if st == nil || clock == nil {
		return false
	}
	return healClocks(clock, physNow, func(fn func(string, **protocol.HLC)) {
		eachAgentConfigClock(st, fn)
	})
}

// MergeAgentConfig merges src into dst field by field and returns whether dst
// changed.
func MergeAgentConfig(dst, src *protocol.AgentSyncState, clock *crdt.Clock, physNow int64) bool {
	if dst == nil || src == nil {
		return false
	}
	changed := false
	for name, sr := range src.GetAgents() {
		if name == "" || name == agentspec.ShellName || !agentspec.ValidName(name) {
			continue
		}
		cur := dst.Agents[name]
		if mergeBytesReg(&cur, sr, "agent:def:"+name, clock, physNow) {
			if dst.Agents == nil {
				dst.Agents = map[string]*protocol.BytesReg{}
			}
			dst.Agents[name] = cur
			changed = true
		}
	}
	for id, sr := range src.GetContextServers() {
		if id == "" {
			continue
		}
		cur := dst.ContextServers[id]
		if mergeBytesReg(&cur, sr, "agent:mcp:"+id, clock, physNow) {
			if dst.ContextServers == nil {
				dst.ContextServers = map[string]*protocol.BytesReg{}
			}
			dst.ContextServers[id] = cur
			changed = true
		}
	}
	for name, sr := range src.GetSkills() {
		if !ValidSkillKey(name) {
			continue
		}
		cur := dst.Skills[name]
		if mergeBytesReg(&cur, sr, "agent:skill:"+name, clock, physNow) {
			if dst.Skills == nil {
				dst.Skills = map[string]*protocol.BytesReg{}
			}
			dst.Skills[name] = cur
			changed = true
		}
	}
	for file, sr := range src.GetMetaPrompts() {
		if !ValidMetaPromptFilename(file) {
			continue
		}
		cur := dst.MetaPrompts[file]
		if mergeBytesReg(&cur, sr, "agent:mp:"+file, clock, physNow) {
			if dst.MetaPrompts == nil {
				dst.MetaPrompts = map[string]*protocol.BytesReg{}
			}
			dst.MetaPrompts[file] = cur
			changed = true
		}
	}
	return changed
}

// Sanitization & local-env preservation ---------------------------------------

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

// SanitizeAgent returns a deep copy of a with agent and profile environment
// variables stripped so node-local secrets/tokens are never replicated.
func SanitizeAgent(a agentspec.Agent) agentspec.Agent {
	out := agentspec.Agent{
		Command:         slices.Clone(a.Command),
		Args:            slices.Clone(a.Args),
		Model:           a.Model,
		Effort:          a.Effort,
		Fast:            cloneBoolPtr(a.Fast),
		Permission:      a.Permission,
		Yolo:            a.Yolo,
		Enabled:         cloneBoolPtr(a.Enabled),
		AllowAgent:      cloneBoolPtr(a.AllowAgent),
		AllowMetaPrompt: cloneBoolPtr(a.AllowMetaPrompt),
		Claude:          a.Claude.Clone(),
		Sandbox:         a.Sandbox,
	}
	if len(out.Command) == 0 {
		out.Command = nil
	}
	if len(out.Args) == 0 {
		out.Args = nil
	}
	if len(a.Profiles) > 0 {
		out.Profiles = make([]agentspec.Profile, len(a.Profiles))
		for i, p := range a.Profiles {
			np := agentspec.Profile{
				Name:            p.Name,
				Description:     p.Description,
				Args:            slices.Clone(p.Args),
				ReplaceArgs:     p.ReplaceArgs,
				Model:           p.Model,
				Effort:          p.Effort,
				Fast:            cloneBoolPtr(p.Fast),
				Permission:      p.Permission,
				Yolo:            cloneBoolPtr(p.Yolo),
				ContextServers:  cloneStringSlicePtr(p.ContextServers),
				AllowAgent:      cloneBoolPtr(p.AllowAgent),
				AllowMetaPrompt: cloneBoolPtr(p.AllowMetaPrompt),
				Claude:          p.Claude.Clone(),
				Sandbox:         p.Sandbox,
			}
			if len(np.Args) == 0 {
				np.Args = nil
			}
			out.Profiles[i] = np
		}
	}
	return out
}

// MarshalAgent encodes a sanitized agentspec.Agent into canonical JSON bytes.
func MarshalAgent(a agentspec.Agent) ([]byte, error) {
	return json.Marshal(SanitizeAgent(a))
}

// IsDefaultAgent reports whether a (after stripping env) matches the built-in
// default for name so fresh nodes do not stamp untouched defaults into CRDT state.
func IsDefaultAgent(name string, a agentspec.Agent) bool {
	defCmd, ok := agentspec.Builtin[name]
	if !ok {
		return false
	}
	s := SanitizeAgent(a)
	if len(s.Args) > 0 || len(s.Profiles) > 0 || s.Model != "" || s.Effort != "" || s.Fast != nil || s.Permission != "" || s.Yolo || s.Enabled != nil || s.AllowAgent != nil || s.AllowMetaPrompt != nil || !s.Claude.IsDefault() || s.Sandbox != "" {
		return false
	}
	return len(s.Command) == 0 || slices.Equal(s.Command, defCmd)
}

// MergeLocalAgentEnv applies synced on top of local while preserving local's
// agent-level and per-profile Env maps untouched.
func MergeLocalAgentEnv(synced, local agentspec.Agent) agentspec.Agent {
	out := SanitizeAgent(synced)
	if len(local.Env) > 0 {
		out.Env = maps.Clone(local.Env)
	}
	if len(out.Profiles) > 0 && len(local.Profiles) > 0 {
		localEnv := make(map[string]map[string]string, len(local.Profiles))
		for _, p := range local.Profiles {
			if len(p.Env) > 0 {
				localEnv[p.Name] = p.Env
			}
		}
		for i := range out.Profiles {
			if env := localEnv[out.Profiles[i].Name]; len(env) > 0 {
				out.Profiles[i].Env = maps.Clone(env)
			}
		}
	}
	return out
}

// SanitizeMCPServer returns a deep copy of s with Command.Env stripped and
// Settings canonicalized so node-local env secrets are never replicated.
func SanitizeMCPServer(s mcp.Server) mcp.Server {
	out := mcp.Server{
		Enabled: cloneBoolPtr(s.Enabled),
	}
	if len(bytes.TrimSpace(s.Settings)) > 0 {
		var v any
		if json.Unmarshal(s.Settings, &v) == nil {
			if canon, err := json.Marshal(v); err == nil {
				out.Settings = canon
			} else {
				out.Settings = bytes.Clone(s.Settings)
			}
		} else {
			out.Settings = bytes.Clone(s.Settings)
		}
	}
	if s.Command != nil {
		cmd := &mcp.Command{
			Path: s.Command.Path,
			Args: slices.Clone(s.Command.Args),
		}
		if len(cmd.Args) == 0 {
			cmd.Args = nil
		}
		out.Command = cmd
	}
	return out
}

// MarshalMCPServer encodes a sanitized mcp.Server into canonical JSON bytes.
func MarshalMCPServer(s mcp.Server) ([]byte, error) {
	return json.Marshal(SanitizeMCPServer(s))
}

// MergeLocalMCPEnv applies synced on top of local while preserving local's
// Command.Env untouched when both declare a Command.
func MergeLocalMCPEnv(synced, local mcp.Server) mcp.Server {
	out := SanitizeMCPServer(synced)
	if out.Command != nil && local.Command != nil && len(local.Command.Env) > 0 {
		out.Command.Env = maps.Clone(local.Command.Env)
	}
	return out
}

// SameAgent reports whether two agents are deeply equal.
func SameAgent(a, b agentspec.Agent) bool { return reflect.DeepEqual(a, b) }

// SameMCPServer reports whether two MCP servers are deeply equal.
func SameMCPServer(a, b mcp.Server) bool { return reflect.DeepEqual(a, b) }

// ValidSkillName rejects path separators, traversal segments, and hidden names.
func ValidSkillName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) || name == ".." {
		return false
	}
	return filepath.Base(name) == name
}

// ValidSkillKey validates a synced skill override key: either a bare skill name
// (for SKILL.md) or a slash-separated relative path "<skill>/<subdir>/<file>.md"
// with no empty, hidden, or traversal segments.
func ValidSkillKey(key string) bool {
	if key == "" || strings.Contains(key, `\`) || strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return false
	}
	parts := strings.Split(key, "/")
	if !ValidSkillName(parts[0]) {
		return false
	}
	if len(parts) == 1 {
		return true
	}
	for _, seg := range parts[1:] {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return strings.HasSuffix(parts[len(parts)-1], ".md")
}

// ValidMetaPromptFilename reports whether name is a safe base Markdown filename
// matching the meta prompt naming rules (<name>.md where <name> starts with an
// ASCII letter or digit followed by up to 63 ASCII letters, digits, '.', '_', or '-').
func ValidMetaPromptFilename(name string) bool {
	if !strings.HasSuffix(name, ".md") || strings.ContainsAny(name, `/\`) {
		return false
	}
	if filepath.Base(name) != name {
		return false
	}
	stem := strings.TrimSuffix(name, ".md")
	if len(stem) == 0 || len(stem) > 64 {
		return false
	}
	for i := range len(stem) {
		c := stem[i]
		isAlnum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if !isAlnum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}
