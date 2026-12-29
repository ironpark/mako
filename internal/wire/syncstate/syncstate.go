// Package syncstate implements Pure-Go HLC CRDT merge, digest, healing, and
// secret-stripping sanitization for P2P plugin config and agent config sync
// (protocol revision 47).
package syncstate

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"iter"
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

// Instruction sync limits keep replicated agent instruction libraries safely
// below protocol.MaxFrameSize (8 MiB) without depending on the QuickJS-backed
// instructions package.
const (
	// MaxInstructionFileBytes caps a single synced instruction file (matches
	// instructions.MaxFileBytes).
	MaxInstructionFileBytes = 32 << 10
	// MaxSyncedInstructions caps the number of live synced instruction files.
	MaxSyncedInstructions = 64
	// MaxSyncedInstructionsBytes caps the aggregate live payload bytes across
	// all synced instruction files (1 MiB).
	MaxSyncedInstructionsBytes = 1 << 20
)

// HLC conversions -------------------------------------------------------------

// ToHLC converts a protocol HLC message to a crdt.HLC.
func ToHLC(p *protocol.HLC) crdt.HLC { return crdtwire.ToHLC(p) }

// FromHLC converts a crdt.HLC to a protocol HLC message.
func FromHLC(h crdt.HLC) *protocol.HLC { return crdtwire.FromHLC(h) }

// keep reports whether to merge what h stamps: it is a stamp, and not
// quarantined at physNow. clock, when not nil, takes it in.
func keep(h crdt.HLC, clock *crdt.Clock, physNow int64) bool {
	if h.IsZero() {
		return false
	}
	if clock != nil {
		return clock.Observe(h, physNow)
	}
	return !crdt.Quarantined(h, physNow)
}

// wins reports whether a register stamped src, holding what tie orders
// against dst's value, is to replace dst's, stamped dst, in the order of
// key. One stamp is one edit, so equal stamps with different values arise
// only from a node that lost its state and counted again; settling that tie
// by value, the same way everywhere, keeps the nodes agreeing.
func wins(src, dst crdt.HLC, key string, tie func() int) bool {
	c := crdt.Compare(src, dst, key)
	return c > 0 || c == 0 && tie() > 0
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

func mergeBoolReg(dst **protocol.BoolReg, src *protocol.BoolReg, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	sh := ToHLC(src.GetClock())
	if !keep(sh, clock, physNow) || !wins(sh, ToHLC((*dst).GetClock()), key, func() int {
		return compareBool(src.GetValue(), (*dst).GetValue())
	}) {
		return false
	}
	*dst = &protocol.BoolReg{Value: src.GetValue(), Clock: FromHLC(sh)}
	return true
}

// compareBytesReg orders two byte registers of the same stamp by what they
// hold: a deletion over a value, then the greater value. Tombstones carry no
// payload and compare equal regardless of any stray value bytes.
func compareBytesReg(a, b *protocol.BytesReg) int {
	if a.GetDeleted() && b.GetDeleted() {
		return 0
	}
	return cmp.Or(compareBool(a.GetDeleted(), b.GetDeleted()), bytes.Compare(a.GetValue(), b.GetValue()))
}

func mergeBytesReg(dst **protocol.BytesReg, src *protocol.BytesReg, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	sh := ToHLC(src.GetClock())
	if !keep(sh, clock, physNow) || !wins(sh, ToHLC((*dst).GetClock()), key, func() int { return compareBytesReg(src, *dst) }) {
		return false
	}
	var val []byte
	if !src.GetDeleted() {
		val = bytes.Clone(src.GetValue())
	}
	*dst = &protocol.BytesReg{
		Value:   val,
		Deleted: src.GetDeleted(),
		Clock:   FromHLC(sh),
	}
	return true
}

// metaOf is a set element's message as crdt has it, and pbMeta back.
func metaOf(e *protocol.ElementMeta) crdt.ElementMeta {
	return crdt.ElementMeta{AddedAt: ToHLC(e.GetAddedAt()), RemovedAt: ToHLC(e.GetRemovedAt()), Rank: e.GetRank(), RankClock: ToHLC(e.GetRankClock())}
}

func pbMeta(e crdt.ElementMeta) *protocol.ElementMeta {
	return &protocol.ElementMeta{AddedAt: FromHLC(e.AddedAt), RemovedAt: FromHLC(e.RemovedAt), Rank: e.Rank, RankClock: FromHLC(e.RankClock)}
}

// mergeElementMeta merges one element of a set, each of its stamps on its
// own, as crdt.ElementMeta does, in the order of key, the element's.
func mergeElementMeta(dst **protocol.ElementMeta, src *protocol.ElementMeta, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	var o crdt.ElementMeta
	if h := ToHLC(src.GetAddedAt()); keep(h, clock, physNow) {
		o.AddedAt = h
	}
	if h := ToHLC(src.GetRemovedAt()); keep(h, clock, physNow) {
		o.RemovedAt = h
	}
	if h := ToHLC(src.GetRankClock()); keep(h, clock, physNow) {
		o.Rank, o.RankClock = src.GetRank(), h
	}
	e := metaOf(*dst)
	if !e.Merge(o, key) {
		return false
	}
	*dst = pbMeta(e)
	return true
}

// compareInstall orders two install records of the same stamp by what they
// hold, field by field.
func compareInstall(a, b *protocol.PluginInstallSyncEntry) int {
	return cmp.Or(
		compareBool(a.GetInstalled(), b.GetInstalled()),
		strings.Compare(a.GetRegistry(), b.GetRegistry()),
		strings.Compare(a.GetKey(), b.GetKey()),
		strings.Compare(a.GetVersion(), b.GetVersion()),
	)
}

func mergeInstallEntry(dst **protocol.PluginInstallSyncEntry, src *protocol.PluginInstallSyncEntry, key string, clock *crdt.Clock, physNow int64) bool {
	if src == nil {
		return false
	}
	sh := ToHLC(src.GetClock())
	if !keep(sh, clock, physNow) || !wins(sh, ToHLC((*dst).GetClock()), key, func() int { return compareInstall(src, *dst) }) {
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

// ElementLive reports whether an ElementMeta set member is currently present:
// added, and not removed since. An add and a removal of the same stamp leave
// it in. key is the element's, as merging orders its stamps by.
func ElementLive(m *protocol.ElementMeta, key string) bool {
	return metaOf(m).Active(key)
}

// Stamp walks, healing, anchoring and compaction --------------------------------

// visit yields each of hs that is not nil, and reports whether to go on.
func visit(yield func(*protocol.HLC) bool, hs ...*protocol.HLC) bool {
	for _, h := range hs {
		if h != nil && !yield(h) {
			return false
		}
	}
	return true
}

// heal re-stamps the stamps yields, as crdt.Heal does.
func heal(stamps iter.Seq[*protocol.HLC], clock *crdt.Clock, physNow int64) bool {
	if clock == nil {
		return false
	}
	return crdt.Heal(stamps, ToHLC, setStamp, clock, physNow)
}

// setStamp writes h's time and count to the stamp at; its node stays.
func setStamp(at *protocol.HLC, h crdt.HLC) { at.WallTime, at.Logical = h.WallTime, h.Logical }

// observe takes every stamp yields into clock.
func observe(stamps iter.Seq[*protocol.HLC], clock *crdt.Clock, physNow int64) {
	if clock == nil {
		return
	}
	for h := range stamps {
		clock.Observe(ToHLC(h), physNow)
	}
}

// anchored reports whether a stamp yields anchors node's clock (crdt.Anchors).
func anchored(stamps iter.Seq[*protocol.HLC], node string) bool {
	for h := range stamps {
		if crdt.Anchors(ToHLC(h), node) {
			return true
		}
	}
	return false
}

// expiredTombstone reports whether a register stamped h, gone when deleted
// is true, is a tombstone older than crdt.TombstoneRetention at physNow.
func expiredTombstone(deleted bool, h *protocol.HLC, physNow int64) bool {
	return deleted && crdt.Expired(ToHLC(h), physNow)
}

// allExpired reports whether each of hs that is not nil has expired.
func allExpired(physNow int64, hs ...*protocol.HLC) bool {
	for _, h := range hs {
		if h != nil && !crdt.Expired(ToHLC(h), physNow) {
			return false
		}
	}
	return true
}

// compactBytes drops the expired tombstones of a map of byte registers.
func compactBytes(m map[string]*protocol.BytesReg, physNow int64) (changed bool) {
	for k, r := range m {
		if expiredTombstone(r.GetDeleted(), r.GetClock(), physNow) {
			delete(m, k)
			changed = true
		}
	}
	return changed
}

// PluginConfigSyncState CRDT --------------------------------------------------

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

// pluginConfigStamps yields every stamp st holds.
func pluginConfigStamps(st *protocol.PluginConfigSyncState) iter.Seq[*protocol.HLC] {
	return func(yield func(*protocol.HLC) bool) {
		for _, m := range st.GetRegistries() {
			if !visit(yield, m.GetAddedAt(), m.GetRemovedAt(), m.GetRankClock()) {
				return
			}
		}
		if !visit(yield, st.GetNoDefaultRegistry().GetClock()) {
			return
		}
		for _, e := range st.GetInstalls() {
			if !visit(yield, e.GetClock()) {
				return
			}
		}
		for _, b := range st.GetDisabled() {
			if !visit(yield, b.GetClock()) {
				return
			}
		}
		for _, r := range st.GetSettings() {
			if !visit(yield, r.GetClock()) {
				return
			}
		}
	}
}

// ObservePluginConfig advances clock with every non-quarantined stamp in st.
func ObservePluginConfig(st *protocol.PluginConfigSyncState, clock *crdt.Clock, physNow int64) {
	observe(pluginConfigStamps(st), clock, physNow)
}

// HealPluginConfig re-stamps, in place, the entries clock's own node stamped
// further ahead of physNow than crdt.MaxClockDrift (clock jump recovery), in
// the order their stamps had among themselves and after every other stamp
// of st, so that no comparison within st changes: a registry removed and
// added again stays added. See crdt.Heal.
func HealPluginConfig(st *protocol.PluginConfigSyncState, clock *crdt.Clock, physNow int64) bool {
	return heal(pluginConfigStamps(st), clock, physNow)
}

// AnchoredPluginConfig reports whether the clock of node, keeping st, is to
// time its stamps: whether st holds a timed stamp or one of another node.
// A node that has never merged a peer's state counts its stamps, so that the
// defaults it stamps on its own lose to the mesh's settings once it joins.
func AnchoredPluginConfig(st *protocol.PluginConfigSyncState, node string) bool {
	return anchored(pluginConfigStamps(st), node)
}

// CompactPluginConfig drops from st, in place, the tombstones older than
// crdt.TombstoneRetention at physNow: registries removed, plugins
// uninstalled and settings unset. Nothing live, counted or quarantined is
// dropped. It reports whether it dropped any.
func CompactPluginConfig(st *protocol.PluginConfigSyncState, physNow int64) (changed bool) {
	if st == nil {
		return false
	}
	for url, m := range st.GetRegistries() {
		if !ElementLive(m, registryKey(url)) && allExpired(physNow, m.GetAddedAt(), m.GetRemovedAt(), m.GetRankClock()) {
			delete(st.Registries, url)
			changed = true
		}
	}
	for id, e := range st.GetInstalls() {
		if expiredTombstone(!e.GetInstalled(), e.GetClock(), physNow) {
			delete(st.Installs, id)
			changed = true
		}
	}
	return compactBytes(st.GetSettings(), physNow) || changed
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
		if dst.Registries == nil {
			dst.Registries = map[string]*protocol.ElementMeta{}
		}
		cur := dst.Registries[url]
		if mergeElementMeta(&cur, sm, registryKey(url), clock, physNow) {
			dst.Registries[url] = cur
			changed = true
		}
	}
	for id, se := range src.GetInstalls() {
		if id == "" {
			continue
		}
		if dst.Installs == nil {
			dst.Installs = map[string]*protocol.PluginInstallSyncEntry{}
		}
		cur := dst.Installs[id]
		if mergeInstallEntry(&cur, se, "plugin:inst:"+id, clock, physNow) {
			dst.Installs[id] = cur
			changed = true
		}
	}
	for id, sb := range src.GetDisabled() {
		if id == "" {
			continue
		}
		if dst.Disabled == nil {
			dst.Disabled = map[string]*protocol.BoolReg{}
		}
		cur := dst.Disabled[id]
		if mergeBoolReg(&cur, sb, "plugin:dis:"+id, clock, physNow) {
			dst.Disabled[id] = cur
			changed = true
		}
	}
	for k, sr := range src.GetSettings() {
		if _, _, _, ok := ParseSettingSyncKey(k); !ok {
			continue
		}
		if dst.Settings == nil {
			dst.Settings = map[string]*protocol.BytesReg{}
		}
		cur := dst.Settings[k]
		if mergeBytesReg(&cur, sr, "plugin:set:"+k, clock, physNow) {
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
		if ElementLive(m, registryKey(url)) {
			out = append(out, url)
		}
	}
	slices.Sort(out)
	return out
}

// registryKey is the key a custom registry's set element is ordered by.
func registryKey(url string) string { return "plugin:reg:" + url }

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

// EmptyAgentConfig reports whether st holds no replicated entries.
func EmptyAgentConfig(st *protocol.AgentSyncState) bool {
	if st == nil {
		return true
	}
	return len(st.GetAgents()) == 0 &&
		len(st.GetContextServers()) == 0 &&
		len(st.GetSkills()) == 0 &&
		len(st.GetMetaPrompts()) == 0 &&
		len(st.GetInstructions()) == 0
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

// agentConfigStamps yields every stamp st holds.
func agentConfigStamps(st *protocol.AgentSyncState) iter.Seq[*protocol.HLC] {
	return func(yield func(*protocol.HLC) bool) {
		for _, m := range []map[string]*protocol.BytesReg{st.GetAgents(), st.GetContextServers(), st.GetSkills(), st.GetMetaPrompts(), st.GetInstructions()} {
			for _, r := range m {
				if !visit(yield, r.GetClock()) {
					return
				}
			}
		}
	}
}

// ObserveAgentConfig advances clock with every non-quarantined stamp in st.
func ObserveAgentConfig(st *protocol.AgentSyncState, clock *crdt.Clock, physNow int64) {
	observe(agentConfigStamps(st), clock, physNow)
}

// HealAgentConfig re-stamps, in place, the entries clock's own node stamped
// further ahead of physNow than crdt.MaxClockDrift, in the order their
// stamps had among themselves and after every other stamp of st. See
// crdt.Heal.
func HealAgentConfig(st *protocol.AgentSyncState, clock *crdt.Clock, physNow int64) bool {
	return heal(agentConfigStamps(st), clock, physNow)
}

// AnchoredAgentConfig reports whether the clock of node, keeping st, is to
// time its stamps, as AnchoredPluginConfig does.
func AnchoredAgentConfig(st *protocol.AgentSyncState, node string) bool {
	return anchored(agentConfigStamps(st), node)
}

// normalizeInstructionReg validates an incoming instruction BytesReg:
// tombstones have any payload discarded, and live registers exceeding
// MaxInstructionFileBytes are rejected.
func normalizeInstructionReg(r *protocol.BytesReg) (*protocol.BytesReg, bool) {
	if r == nil {
		return nil, false
	}
	if r.GetDeleted() {
		if len(r.GetValue()) == 0 {
			return r, true
		}
		return &protocol.BytesReg{
			Deleted: true,
			Clock:   r.GetClock(),
		}, true
	}
	if len(r.GetValue()) > MaxInstructionFileBytes {
		return nil, false
	}
	return r, true
}

// trimInstructionsToBudget enforces MaxSyncedInstructions and
// MaxSyncedInstructionsBytes on live instruction registers in deterministic
// key order so peers converge and frames stay safely under MaxFrameSize.
func trimInstructionsToBudget(m map[string]*protocol.BytesReg) bool {
	if len(m) == 0 {
		return false
	}
	var liveKeys []string
	var totalBytes int
	for k, r := range m {
		if r == nil || r.GetDeleted() {
			continue
		}
		liveKeys = append(liveKeys, k)
		totalBytes += len(r.GetValue())
	}
	if len(liveKeys) <= MaxSyncedInstructions && totalBytes <= MaxSyncedInstructionsBytes {
		return false
	}
	slices.Sort(liveKeys)
	keptCount := 0
	keptBytes := 0
	changed := false
	for _, k := range liveKeys {
		n := len(m[k].GetValue())
		if keptCount+1 <= MaxSyncedInstructions && keptBytes+n <= MaxSyncedInstructionsBytes {
			keptCount++
			keptBytes += n
			continue
		}
		delete(m, k)
		changed = true
	}
	return changed
}

// SanitizeAgentConfig cleans invalid keys, strips payloads from tombstones,
// drops oversized live instruction registers, and enforces the aggregate
// instruction library budget on a loaded AgentSyncState. It reports whether st
// was modified.
func SanitizeAgentConfig(st *protocol.AgentSyncState) bool {
	if st == nil {
		return false
	}
	changed := false
	for _, m := range []map[string]*protocol.BytesReg{st.GetAgents(), st.GetContextServers(), st.GetSkills(), st.GetMetaPrompts()} {
		for k, r := range m {
			if r == nil {
				delete(m, k)
				changed = true
				continue
			}
			if r.GetDeleted() && len(r.Value) > 0 {
				r.Value = nil
				changed = true
			}
		}
	}
	if insts := st.GetInstructions(); len(insts) > 0 {
		for file, r := range insts {
			if !ValidInstructionFilename(file) || r == nil {
				delete(insts, file)
				changed = true
				continue
			}
			if r.GetDeleted() {
				if len(r.Value) > 0 {
					r.Value = nil
					changed = true
				}
				continue
			}
			if len(r.GetValue()) > MaxInstructionFileBytes {
				delete(insts, file)
				changed = true
			}
		}
		if trimInstructionsToBudget(insts) {
			changed = true
		}
	}
	return changed
}

// CompactAgentConfig drops from st, in place, the deletions of agents,
// context servers, skill overrides, meta prompts, and agent instructions older
// than crdt.TombstoneRetention at physNow, and reports whether it dropped any.
func CompactAgentConfig(st *protocol.AgentSyncState, physNow int64) (changed bool) {
	if st == nil {
		return false
	}
	for _, m := range []map[string]*protocol.BytesReg{st.GetAgents(), st.GetContextServers(), st.GetSkills(), st.GetMetaPrompts(), st.GetInstructions()} {
		changed = compactBytes(m, physNow) || changed
	}
	return changed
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
		if dst.Agents == nil {
			dst.Agents = map[string]*protocol.BytesReg{}
		}
		cur := dst.Agents[name]
		if mergeBytesReg(&cur, sr, "agent:def:"+name, clock, physNow) {
			dst.Agents[name] = cur
			changed = true
		}
	}
	for id, sr := range src.GetContextServers() {
		if id == "" {
			continue
		}
		if dst.ContextServers == nil {
			dst.ContextServers = map[string]*protocol.BytesReg{}
		}
		cur := dst.ContextServers[id]
		if mergeBytesReg(&cur, sr, "agent:mcp:"+id, clock, physNow) {
			dst.ContextServers[id] = cur
			changed = true
		}
	}
	for name, sr := range src.GetSkills() {
		if !ValidSkillKey(name) {
			continue
		}
		if dst.Skills == nil {
			dst.Skills = map[string]*protocol.BytesReg{}
		}
		cur := dst.Skills[name]
		if mergeBytesReg(&cur, sr, "agent:skill:"+name, clock, physNow) {
			dst.Skills[name] = cur
			changed = true
		}
	}
	for file, sr := range src.GetMetaPrompts() {
		if !ValidMetaPromptFilename(file) {
			continue
		}
		if dst.MetaPrompts == nil {
			dst.MetaPrompts = map[string]*protocol.BytesReg{}
		}
		cur := dst.MetaPrompts[file]
		if mergeBytesReg(&cur, sr, "agent:mp:"+file, clock, physNow) {
			dst.MetaPrompts[file] = cur
			changed = true
		}
	}
	if len(src.GetInstructions()) > 0 {
		var beforeInst map[string]*protocol.BytesReg
		instChanged := false
		for file, sr := range src.GetInstructions() {
			if !ValidInstructionFilename(file) {
				continue
			}
			norm, ok := normalizeInstructionReg(sr)
			if !ok {
				continue
			}
			if dst.Instructions == nil {
				dst.Instructions = map[string]*protocol.BytesReg{}
			}
			if beforeInst == nil {
				beforeInst = make(map[string]*protocol.BytesReg, len(dst.Instructions))
				for k, v := range dst.Instructions {
					beforeInst[k] = proto.CloneOf(v)
				}
			}
			cur := dst.Instructions[file]
			if mergeBytesReg(&cur, norm, "agent:inst:"+file, clock, physNow) {
				dst.Instructions[file] = cur
				instChanged = true
			}
		}
		if instChanged {
			if trimInstructionsToBudget(dst.Instructions) {
				// Re-verify whether the final trimmed instruction map actually
				// differs from beforeInst so idempotency holds even at budget cap.
				if !equalBytesRegMap(beforeInst, dst.Instructions) {
					changed = true
				}
			} else {
				changed = true
			}
		}
	}
	return changed
}

func equalBytesRegMap(a, b map[string]*protocol.BytesReg) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !proto.Equal(va, vb) {
			return false
		}
	}
	return true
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

func normSyncProtocol(raw string) string {
	switch p := strings.ToLower(strings.TrimSpace(raw)); p {
	case "", "pty":
		return agentspec.ProtocolPTY
	case agentspec.ProtocolACP:
		return agentspec.ProtocolACP
	case agentspec.ProtocolOMPRPC:
		return agentspec.ProtocolOMPRPC
	default:
		return p
	}
}

func normSyncACPVersion(raw string) string {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", agentspec.ACPVersionAuto:
		return ""
	case agentspec.ACPVersion1, "1":
		return agentspec.ACPVersion1
	case agentspec.ACPVersion2, "2":
		return agentspec.ACPVersion2
	default:
		return v
	}
}

func normSyncACPTransport(raw string) string {
	switch t := strings.ToLower(strings.TrimSpace(raw)); t {
	case "", agentspec.ACPTransportStdio:
		return ""
	case agentspec.ACPTransportHTTP:
		return agentspec.ACPTransportHTTP
	case agentspec.ACPTransportWS, "websocket":
		return agentspec.ACPTransportWS
	case agentspec.ACPTransportUnix:
		return agentspec.ACPTransportUnix
	case agentspec.ACPTransportUnixHTTP:
		return agentspec.ACPTransportUnixHTTP
	default:
		return t
	}
}

// validateSyncedProtocol validates the protocol, ACP version, and ACP
// transport of a synced CRDT agent register without requiring a non-empty
// unix endpoint (since Endpoint is intentionally node-local and stripped).
func validateSyncedProtocol(a agentspec.Agent) error {
	switch normSyncProtocol(a.Protocol) {
	case agentspec.ProtocolPTY, agentspec.ProtocolOMPRPC:
		return nil
	case agentspec.ProtocolACP:
		if _, err := a.ACP.EffectiveVersion(); err != nil {
			return err
		}
		if _, err := a.ACP.EffectiveTransport(); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unsupported agent protocol %q", a.Protocol)
	}
}

func protoLabel(a agentspec.Agent) string {
	if p := normSyncProtocol(a.Protocol); p != "" {
		return p
	}
	return "pty"
}

func transportLabel(a agentspec.Agent) string {
	if normSyncProtocol(a.Protocol) != agentspec.ProtocolACP {
		return ""
	}
	if a.ACP == nil {
		return agentspec.ACPTransportStdio
	}
	if t := normSyncACPTransport(a.ACP.Transport); t != "" {
		return t
	}
	return agentspec.ACPTransportStdio
}

// normSyncMCPMode is an MCP mode as it is synced: one this node does not know
// is none, which inherits.
func normSyncMCPMode(raw string) string {
	mode, err := agentspec.NormalizeMCPMode(raw)
	if err != nil {
		return ""
	}
	return mode
}

// SanitizeAgent returns a deep copy of a with node-local fields (agent and
// profile environment variables, and ACP.Endpoint) stripped so node-local
// secrets, tokens, and endpoints are never replicated.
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
		Agy:             a.Agy.Clone(),
		Avatar:          a.Avatar.Normalized(),
		Sandbox:         a.Sandbox,
		MCPMode:         normSyncMCPMode(a.MCPMode),
		Protocol:        normSyncProtocol(a.Protocol),
	}
	if len(out.Command) == 0 {
		out.Command = nil
	}
	if len(out.Args) == 0 {
		out.Args = nil
	}
	if out.Protocol == agentspec.ProtocolACP && a.ACP != nil {
		acp := &agentspec.ACPSettings{
			Version:       normSyncACPVersion(a.ACP.Version),
			Transport:     normSyncACPTransport(a.ACP.Transport),
			AllowFS:       a.ACP.AllowFS,
			AllowTerminal: a.ACP.AllowTerminal,
			AuthMethod:    strings.TrimSpace(a.ACP.AuthMethod),
		}
		if acp.Version != "" || acp.Transport != "" || acp.AllowFS || acp.AllowTerminal || acp.AuthMethod != "" {
			out.ACP = acp
		}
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
				Agy:             p.Agy.Clone(),
				Avatar:          p.Avatar.Normalized(),
				Sandbox:         p.Sandbox,
				MCPMode:         normSyncMCPMode(p.MCPMode),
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
	if a.IsRemoteACP() {
		return false
	}
	s := SanitizeAgent(a)
	if len(s.Command) > 0 && !slices.Equal(s.Command, defCmd) {
		return false
	}
	// What is left must say nothing, switches set to their default apart, so
	// a setting added to agents counts here with no more said.
	s.Command = nil
	if s.Claude.IsDefault() {
		s.Claude = agentspec.ClaudeSettings{}
	}
	if s.Agy.IsZero() {
		s.Agy = agentspec.AgySettings{}
	}
	return reflect.ValueOf(s).IsZero()
}

// Agent sync conflict kinds surfaced to the local node when a peer's synced
// definition cannot be applied cleanly without downgrading, invalidating, or
// silently elevating a local agent configuration.
const (
	ConflictProtocol                = "protocol"
	ConflictTransport               = "transport"
	ConflictMissingEndpoint         = "missing_endpoint"
	ConflictUnsupportedProtocol     = "unsupported_protocol"
	ConflictDeletedOnPeer           = "deleted_on_peer"
	ConflictRemoteCapabilityBlocked = "remote_capability_blocked"
)

// AgentSyncConflict describes a sanitized, node-local reconciliation conflict.
// Summary is constructed exclusively from fixed templates and validated
// protocol/transport tokens so raw endpoints, paths, or secrets never appear.
type AgentSyncConflict struct {
	Agent           string
	Kind            string
	LocalProtocol   string
	SyncedProtocol  string
	LocalTransport  string
	SyncedTransport string
	Summary         string
}

// KeptLocal reports whether reconciliation preserved the local definition
// untouched rather than applying synced changes with clamped capabilities.
func (c *AgentSyncConflict) KeptLocal() bool {
	return c != nil && c.Kind != ConflictRemoteCapabilityBlocked
}

// ReconcileSyncedAgent merges a peer-synced agent definition onto local while
// preserving node-local Env and ACP.Endpoint, blocking protocol/transport
// downgrades and launchability loss, failing closed on unknown future
// protocols/transports, and preventing silent AllowFS/AllowTerminal upgrades
// on non-local remote ACP endpoints.
func ReconcileSyncedAgent(name string, synced, local agentspec.Agent, hadLocal bool) (next agentspec.Agent, conflict *AgentSyncConflict) {
	if err := validateSyncedProtocol(synced); err != nil {
		localProto := ""
		if hadLocal {
			localProto = protoLabel(local)
		} else if _, ok := agentspec.Builtin[name]; ok {
			localProto = "pty"
		}
		return local, &AgentSyncConflict{
			Agent:          name,
			Kind:           ConflictUnsupportedProtocol,
			LocalProtocol:  localProto,
			SyncedProtocol: "unsupported",
			LocalTransport: transportLabel(local),
			Summary:        "Peer advertised an unsupported agent protocol or ACP setting; keeping local configuration.",
		}
	}

	san := SanitizeAgent(synced)
	syncedProto := san.Protocol
	syncedProtoLabel := protoLabel(san)
	syncedTransport := transportLabel(san)
	syncedCommandlessRemote := syncedProto == agentspec.ProtocolACP && len(san.Command) == 0 && syncedTransport != agentspec.ACPTransportStdio

	if !hadLocal {
		if _, isBuiltin := agentspec.Builtin[name]; isBuiltin && syncedCommandlessRemote {
			return local, &AgentSyncConflict{
				Agent:           name,
				Kind:            ConflictMissingEndpoint,
				LocalProtocol:   "pty",
				SyncedProtocol:  syncedProtoLabel,
				SyncedTransport: syncedTransport,
				Summary:         fmt.Sprintf("Peer configured this built-in agent as endpoint-only ACP (%s), which needs a local endpoint on this node; keeping local configuration.", syncedTransport),
			}
		}
		return san, nil
	}

	localProto := normSyncProtocol(local.Protocol)
	localProtoLabel := protoLabel(local)
	localTransport := transportLabel(local)
	localEndpoint := ""
	if local.ACP != nil {
		localEndpoint = strings.TrimSpace(local.ACP.Endpoint)
	}

	if localProto != syncedProto {
		// Untouched built-in PTY defaults can adopt a self-launchable protocol
		// change (e.g. omp-rpc or command-backed stdio ACP).
		if IsDefaultAgent(name, local) {
			if syncedCommandlessRemote {
				return local, &AgentSyncConflict{
					Agent:           name,
					Kind:            ConflictMissingEndpoint,
					LocalProtocol:   localProtoLabel,
					SyncedProtocol:  syncedProtoLabel,
					SyncedTransport: syncedTransport,
					Summary:         fmt.Sprintf("Peer configured this built-in agent as endpoint-only ACP (%s), which needs a local endpoint on this node; keeping local configuration.", syncedTransport),
				}
			}
			return MergeLocalAgentEnv(san, local), nil
		}
		return local, &AgentSyncConflict{
			Agent:           name,
			Kind:            ConflictProtocol,
			LocalProtocol:   localProtoLabel,
			SyncedProtocol:  syncedProtoLabel,
			LocalTransport:  localTransport,
			SyncedTransport: syncedTransport,
			Summary:         fmt.Sprintf("Peer uses %s while this node uses %s; keeping local configuration.", syncedProtoLabel, localProtoLabel),
		}
	}

	if localProto != agentspec.ProtocolACP {
		return MergeLocalAgentEnv(san, local), nil
	}

	// Both local and synced are ACP.
	if localTransport != syncedTransport {
		if localEndpoint != "" {
			return local, &AgentSyncConflict{
				Agent:           name,
				Kind:            ConflictTransport,
				LocalProtocol:   "acp",
				SyncedProtocol:  "acp",
				LocalTransport:  localTransport,
				SyncedTransport: syncedTransport,
				Summary:         fmt.Sprintf("Peer changed ACP transport from %s to %s; keeping local configuration.", localTransport, syncedTransport),
			}
		}
		if local.Launchable() && syncedCommandlessRemote {
			return local, &AgentSyncConflict{
				Agent:           name,
				Kind:            ConflictMissingEndpoint,
				LocalProtocol:   "acp",
				SyncedProtocol:  "acp",
				LocalTransport:  localTransport,
				SyncedTransport: syncedTransport,
				Summary:         fmt.Sprintf("Peer changed ACP transport from %s to endpoint-only %s, which needs a local endpoint on this node; keeping local configuration.", localTransport, syncedTransport),
			}
		}
		return MergeLocalAgentEnv(san, local), nil
	}

	// Same ACP transport.
	if local.Launchable() && syncedCommandlessRemote && localEndpoint == "" {
		return local, &AgentSyncConflict{
			Agent:           name,
			Kind:            ConflictMissingEndpoint,
			LocalProtocol:   "acp",
			SyncedProtocol:  "acp",
			LocalTransport:  localTransport,
			SyncedTransport: syncedTransport,
			Summary:         fmt.Sprintf("Peer removed the local command for %s ACP without a local endpoint on this node; keeping local configuration.", syncedTransport),
		}
	}

	out := MergeLocalAgentEnv(san, local)
	if localEndpoint != "" && syncedTransport != agentspec.ACPTransportStdio {
		if out.ACP == nil {
			out.ACP = &agentspec.ACPSettings{}
		}
		out.ACP.Endpoint = localEndpoint
	}

	// Non-local remote ACP endpoints must never have AllowFS or AllowTerminal
	// silently raised from false to true by a peer.
	if local.IsRemoteACP() && local.ACP != nil && !local.ACP.LocalEndpoint() && out.ACP != nil {
		blocked := false
		if !local.ACP.AllowFS && out.ACP.AllowFS {
			out.ACP.AllowFS = false
			blocked = true
		}
		if !local.ACP.AllowTerminal && out.ACP.AllowTerminal {
			out.ACP.AllowTerminal = false
			blocked = true
		}
		if blocked {
			return out, &AgentSyncConflict{
				Agent:           name,
				Kind:            ConflictRemoteCapabilityBlocked,
				LocalProtocol:   "acp",
				SyncedProtocol:  "acp",
				LocalTransport:  localTransport,
				SyncedTransport: syncedTransport,
				Summary:         "Peer attempted to enable filesystem or terminal access on a non-local ACP endpoint; keeping local restriction.",
			}
		}
	}

	return out, nil
}

// ReconcileDeletedAgent applies a peer tombstone for agent name onto local.
// keep reports whether cfg.Agents[name] should remain set to next (true) or be
// deleted (false). Built-in ACP agents are never downgraded to PTY, and custom
// agents with a node-local ACP endpoint are preserved with a conflict rather
// than silently deleted.
func ReconcileDeletedAgent(name string, local agentspec.Agent, hadLocal bool) (next agentspec.Agent, keep bool, conflict *AgentSyncConflict) {
	if !hadLocal {
		return agentspec.Agent{}, false, nil
	}
	if defCmd, builtin := agentspec.Builtin[name]; builtin {
		if local.IsACP() {
			return local, true, &AgentSyncConflict{
				Agent:          name,
				Kind:           ConflictProtocol,
				LocalProtocol:  "acp",
				SyncedProtocol: "pty",
				LocalTransport: transportLabel(local),
				Summary:        "Peer reset this built-in agent to PTY; keeping local ACP configuration.",
			}
		}
		return MergeLocalAgentEnv(agentspec.Agent{Command: slices.Clone(defCmd)}, local), true, nil
	}
	if local.ACP != nil && strings.TrimSpace(local.ACP.Endpoint) != "" {
		return local, true, &AgentSyncConflict{
			Agent:          name,
			Kind:           ConflictDeletedOnPeer,
			LocalProtocol:  protoLabel(local),
			LocalTransport: transportLabel(local),
			Summary:        "Peer deleted this agent, which has a local ACP endpoint on this node; keeping local configuration.",
		}
	}
	return agentspec.Agent{}, false, nil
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

// SanitizeMCPServer returns a deep copy of s with node-local fields
// (Command.Env and AllowExtensionExec) stripped and Settings canonicalized so
// node-local env secrets and host execution trust flags are never replicated.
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

// MergeLocalMCPEnv applies synced on top of local while preserving node-local
// fields untouched: local's Command.Env (when both declare a Command) and
// local's AllowExtensionExec trust flag.
func MergeLocalMCPEnv(synced, local mcp.Server) mcp.Server {
	out := SanitizeMCPServer(synced)
	out.AllowExtensionExec = local.AllowExtensionExec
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

// ValidInstructionFilename reports whether name is a safe base Markdown
// filename for ~/.mako/instructions/: lowercase ASCII alphanumeric stem up to
// 64 bytes matching ^_?[a-z0-9][a-z0-9._-]*\.md$ (with leading "_" reserved for
// {@use}-only partial files such as "_common.md").
func ValidInstructionFilename(name string) bool {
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
	start := 0
	if stem[0] == '_' {
		start = 1
		if len(stem) < 2 {
			return false
		}
	}
	for i := start; i < len(stem); i++ {
		c := stem[i]
		isLowerAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == start {
			if !isLowerAlnum {
				return false
			}
			continue
		}
		if !isLowerAlnum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}
