package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/pkg/fsutil"
)

// knownSections lists Config's top-level JSON keys in struct field order.
var knownSections = []string{
	"node_id",
	"name",
	"domain",
	"peers",
	"discovery",
	"ssh_key",
	"p2p",
	"ahp",
	"agents",
	"isolate_home",
	"shell",
	"context_servers",
	"devices",
	"workspace",
	"decision",
	"text_model",
	"handoff",
	"project_dirs",
	"ssh_hosts",
	"restore",
	"auto_name_sessions",
	"adaptive_titles",
	"follow_up",
	"agent_mcp_mode",
	"pprof_addr",
	"limits",
	"js_runtime",
}

var knownSectionRank = func() map[string]int {
	m := make(map[string]int, len(knownSections))
	for i, k := range knownSections {
		m[k] = i + 1
	}
	return m
}()

// rawMember is one member of a JSON object with its original key spelling,
// folded key (or exact key for maps), and compact raw JSON value.
type rawMember struct {
	Key    string
	Folded string
	Value  json.RawMessage
}

// Document represents config.json as an ordered envelope of raw JSON sections
// paired with independently decoded domain values. Untouched sections, unknown
// keys, and malformed sections/entries are preserved verbatim across edits.
type Document struct {
	Exists   bool
	Config   Config
	rawBytes []byte

	members                []rawMember
	sectionErr             map[string]error
	dirty                  map[string]bool
	hasLegacyShell         bool
	hasLegacyAllowTemplate bool
	consumerRenames        map[string]string

	agentMembers []rawMember
	badAgents    map[string]error
	dirtyAgents  map[string]bool

	serverMembers []rawMember
	badServers    map[string]error
	dirtyServers  map[string]bool
}

// MergeReport summarizes non-trivial 3-way merge resolutions performed during
// an edit.
type MergeReport struct {
	Overrode []string // paths changed on both sides where page edits took precedence
	Kept     []string // entries deleted on page but kept because disk modified them
	Revived  []string // entries deleted on disk but revived by page edits/renames
}

// Empty reports whether r holds no notable conflict resolutions.
func (r MergeReport) Empty() bool {
	return len(r.Overrode) == 0 && len(r.Kept) == 0 && len(r.Revived) == 0
}

// EditOptions configures an atomic read-modify-write transaction on config.json.
type EditOptions struct {
	Path     string  // optional config file path; empty uses Path()
	Fallback *Config // seed snapshot when config.json does not exist yet
	Base     *Config // editor's base snapshot for secret-grant hold propagation
}

// EditResult is returned by Edit after updating (or confirming no change to)
// config.json.
type EditResult struct {
	Saved         *Config
	Before        *Config // decoded snapshot on disk prior to fn (nil when file did not exist)
	SectionErrors map[string]error
	Changed       bool
	Report        MergeReport
}

// ReadDocument reads path as a section-isolated Document. When path does not
// exist, Exists is false and err is nil without creating a file. Syntax errors
// or non-object JSON roots return an error.
func ReadDocument(path string) (*Document, error) {
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		def := Default()
		def.SSHKey = DefaultSSHKey()
		def.Agents = nil
		return &Document{
			Exists:       false,
			Config:       *def,
			sectionErr:   map[string]error{},
			dirty:        map[string]bool{},
			badAgents:    map[string]error{},
			dirtyAgents:  map[string]bool{},
			badServers:   map[string]error{},
			dirtyServers: map[string]bool{},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseDocument(body)
}

// ParseDocument decodes body into a section-isolated Document.
func ParseDocument(body []byte) (*Document, error) {
	members, err := scanObjectMembers(body, true)
	if err != nil {
		return nil, err
	}
	def := Default()
	def.SSHKey = DefaultSSHKey()
	def.Agents = nil

	doc := &Document{
		Exists:       true,
		Config:       *def,
		rawBytes:     bytes.Clone(body),
		members:      members,
		sectionErr:   map[string]error{},
		dirty:        map[string]bool{},
		badAgents:    map[string]error{},
		dirtyAgents:  map[string]bool{},
		badServers:   map[string]error{},
		dirtyServers: map[string]bool{},
	}

	counts := map[string]int{}
	firstVal := map[string]json.RawMessage{}
	for _, m := range members {
		counts[m.Folded]++
		if counts[m.Folded] == 1 {
			firstVal[m.Folded] = m.Value
		}
	}

	for _, sec := range knownSections {
		n := counts[sec]
		if n == 0 {
			continue
		}
		if n > 1 && sec != "p2p" {
			doc.sectionErr[sec] = fmt.Errorf("%s is written %d times", sec, n)
			continue
		}
		if sec == "p2p" && n > 1 {
			var p P2P
			var pErr error
			for _, m := range members {
				if m.Folded != "p2p" || isJSONNull(m.Value) {
					continue
				}
				if err := json.Unmarshal(m.Value, &p); err != nil {
					pErr = err
					break
				}
			}
			if pErr != nil {
				doc.sectionErr[sec] = pErr
			} else {
				doc.Config.P2P = p
				doc.Config.meshAcrossP2P(body)
			}
			continue
		}
		doc.decodeSection(sec, firstVal[sec], body, n)
	}

	if doc.Config.NodeID == "" {
		doc.Config.NodeID = newNodeID()
	}
	if doc.sectionErr["agents"] == nil && doc.sectionErr["shell"] == nil {
		if _, hasShell := doc.Config.Agents[agentspec.ShellName]; hasShell {
			doc.hasLegacyShell = true
			doc.Config.TakeShell()
		}
	}
	doc.Config.ProjectDirs = NormalizeProjectDirs(doc.Config.ProjectDirs)
	doc.Config.SSHHosts = NormalizeSSHHosts(doc.Config.SSHHosts)
	return doc, nil
}

// NewDocumentFromConfig constructs an in-memory Document seeded from cfg.
func NewDocumentFromConfig(cfg *Config) (*Document, error) {
	if cfg == nil {
		cfg = Default()
		cfg.SSHKey = DefaultSSHKey()
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	doc, err := ParseDocument(body)
	if err != nil {
		return nil, err
	}
	doc.Exists = false
	doc.rawBytes = nil
	return doc, nil
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func (doc *Document) decodeSection(sec string, val json.RawMessage, fullBody []byte, count int) {
	if isJSONNull(val) {
		// null and missing settings are the same across every top-level section.
		return
	}
	switch sec {
	case "node_id":
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.NodeID = s

	case "name":
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Name = s

	case "domain":
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Domain = s

	case "peers":
		peers, err := decodeNonNullStringSlice(val, "peers")
		if err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Peers = peers

	case "discovery":
		d := Discovery{MDNS: true, Tailscale: true}
		if err := json.Unmarshal(val, &d); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Discovery = d

	case "ssh_key":
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.SSHKey = s

	case "p2p":
		var p P2P
		if err := json.Unmarshal(val, &p); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.P2P = p
		if count > 1 {
			doc.Config.meshAcrossP2P(fullBody)
		}

	case "ahp":
		var a AHP
		if err := json.Unmarshal(val, &a); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.AHP = a

	case "agents":
		entries, err := scanObjectMembers(val, false)
		if err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.agentMembers = entries
		seen := map[string]int{}
		for _, m := range entries {
			seen[m.Key]++
		}
		for i, m := range entries {
			if seen[m.Key] > 1 {
				doc.badAgents[m.Key] = fmt.Errorf("agents.%s is written %d times", m.Key, seen[m.Key])
				continue
			}
			if isJSONNull(m.Value) {
				continue
			}
			var a agentspec.Agent
			if err := json.Unmarshal(m.Value, &a); err != nil {
				doc.badAgents[m.Key] = err
				continue
			}
			if normVal, changed := normalizeLegacyAgentRaw(m.Value); changed {
				entries[i].Value = normVal
				doc.hasLegacyAllowTemplate = true
			}
			if doc.Config.Agents == nil {
				doc.Config.Agents = map[string]agentspec.Agent{}
			}
			doc.Config.Agents[m.Key] = a
		}

	case "isolate_home":
		var b bool
		if err := json.Unmarshal(val, &b); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.IsolateHome = b

	case "shell":
		var sh agentspec.Shell
		if err := json.Unmarshal(val, &sh); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Shell = sh

	case "context_servers":
		entries, err := scanObjectMembers(val, false)
		if err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.serverMembers = entries
		seen := map[string]int{}
		for _, m := range entries {
			seen[m.Key]++
		}
		for _, m := range entries {
			if seen[m.Key] > 1 {
				doc.badServers[m.Key] = fmt.Errorf("context_servers.%s is written %d times", m.Key, seen[m.Key])
				continue
			}
			if isJSONNull(m.Value) {
				continue
			}
			var s mcp.Server
			if err := decodeServerPreserveNumbers(m.Value, &s); err != nil {
				doc.badServers[m.Key] = err
				continue
			}
			if doc.Config.ContextServers == nil {
				doc.Config.ContextServers = map[string]mcp.Server{}
			}
			doc.Config.ContextServers[m.Key] = s
		}

	case "devices":
		var d Devices
		if err := json.Unmarshal(val, &d); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Devices = d

	case "workspace":
		var w Workspace
		if err := json.Unmarshal(val, &w); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Workspace = w

	case "decision":
		var d Decision
		if err := json.Unmarshal(val, &d); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Decision = d

	case "text_model":
		var tm TextModel
		if err := json.Unmarshal(val, &tm); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.TextModel = tm

	case "handoff":
		var h Handoff
		if err := json.Unmarshal(val, &h); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Handoff = h

	case "project_dirs":
		dirs, err := decodeNonNullStringSlice(val, "project_dirs")
		if err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.ProjectDirs = dirs

	case "ssh_hosts":
		var hosts []SSHHost
		if err := json.Unmarshal(val, &hosts); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.SSHHosts = hosts
	case "restore":
		var r Restore
		dec := json.NewDecoder(bytes.NewReader(val))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&r); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Restore = r
	case "auto_name_sessions":
		var b bool
		if err := json.Unmarshal(val, &b); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.AutoNameSessions = b
	case "adaptive_titles":
		var b bool
		if err := json.Unmarshal(val, &b); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.AdaptiveTitles = b
	case "follow_up":
		var mode string
		if err := json.Unmarshal(val, &mode); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		mode, err := ParseFollowUp(mode)
		if err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.FollowUp = mode
	case "agent_mcp_mode":
		var mode string
		if err := json.Unmarshal(val, &mode); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		norm, err := agentspec.NormalizeMCPMode(mode)
		if err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.AgentMCPMode = norm
	case "pprof_addr":
		var addr string
		if err := json.Unmarshal(val, &addr); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		norm, err := ValidatePprofAddr(addr)
		if err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.PprofAddr = norm
	case "limits":
		var l Limits
		if err := json.Unmarshal(val, &l); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		if err := l.Validate(); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.Limits = l
	case "js_runtime":
		var j JSRuntimeConfig
		if err := json.Unmarshal(val, &j); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		if err := j.Validate(); err != nil {
			doc.sectionErr[sec] = err
			return
		}
		doc.Config.JSRuntime = j
	}
}

func decodeNonNullStringSlice(val json.RawMessage, name string) ([]string, error) {
	var rawItems []json.RawMessage
	if err := json.Unmarshal(val, &rawItems); err != nil {
		return nil, err
	}
	if rawItems == nil {
		return nil, nil
	}
	out := make([]string, 0, len(rawItems))
	for _, item := range rawItems {
		if isJSONNull(item) {
			continue
		}
		var s string
		if err := json.Unmarshal(item, &s); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, s)
	}
	return out, nil
}

func decodeServerPreserveNumbers(val json.RawMessage, out *mcp.Server) error {
	if err := json.Unmarshal(val, out); err != nil {
		return err
	}
	if isJSONNull(out.Settings) {
		out.Settings = nil
	}
	return nil
}

func scanObjectMembers(data []byte, fold bool) ([]rawMember, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("empty JSON input")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}
	var out []rawMember
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := ktok.(string)
		if !ok {
			return nil, errors.New("expected JSON object key")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		folded := key
		if fold {
			folded = foldKey(key)
		}
		out = append(out, rawMember{
			Key:    key,
			Folded: folded,
			Value:  bytes.Clone(compact.Bytes()),
		})
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if endTok != json.Delim('}') {
		return nil, errors.New("expected closing '}'")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON input")
		}
		return nil, err
	}
	return out, nil
}

// SectionError returns any decode error recorded for top-level section sec.
func (doc *Document) SectionError(sec string) error {
	if doc == nil {
		return nil
	}
	return doc.sectionErr[foldKey(sec)]
}

// SectionErrors returns a copy of all recorded top-level section decode errors.
func (doc *Document) SectionErrors() map[string]error {
	if doc == nil || len(doc.sectionErr) == 0 {
		return nil
	}
	return maps.Clone(doc.sectionErr)
}

// AgentError returns any decode error recorded for agents.<name>.
func (doc *Document) AgentError(name string) error {
	if doc == nil {
		return nil
	}
	if err := doc.sectionErr["agents"]; err != nil {
		return err
	}
	return doc.badAgents[name]
}

// ServerError returns any decode error recorded for context_servers.<id>.
func (doc *Document) ServerError(id string) error {
	if doc == nil {
		return nil
	}
	if err := doc.sectionErr["context_servers"]; err != nil {
		return err
	}
	return doc.badServers[id]
}

// MarkSection marks a top-level section for re-serialization from doc.Config.
func (doc *Document) MarkSection(sec string) {
	sec = foldKey(sec)
	doc.dirty[sec] = true
	if sec == "shell" && doc.hasLegacyShell && doc.sectionErr["agents"] == nil {
		doc.dirty["agents"] = true
		doc.dirtyAgents[agentspec.ShellName] = true
		delete(doc.Config.Agents, agentspec.ShellName)
	}
}

// MarkAgent marks a single agent entry under "agents" for re-serialization (or
// removal when absent from doc.Config.Agents), keeping other agent entries'
// raw JSON intact.
func (doc *Document) MarkAgent(name string) {
	doc.dirty["agents"] = true
	doc.dirtyAgents[name] = true
	if doc.hasLegacyShell && doc.sectionErr["shell"] == nil {
		doc.dirty["shell"] = true
		doc.dirtyAgents[agentspec.ShellName] = true
		delete(doc.Config.Agents, agentspec.ShellName)
	}
}

// MarkServer marks a single MCP server entry under "context_servers" for
// re-serialization (or removal when absent from doc.Config.ContextServers).
func (doc *Document) MarkServer(id string) {
	doc.dirty["context_servers"] = true
	doc.dirtyServers[id] = true
}

// RecordConsumerRename records that afterKey in doc.Config originated from
// beforeKey on disk, so peer-synced secret grant holds carry across renames.
func (doc *Document) RecordConsumerRename(afterKey, beforeKey string) {
	if afterKey == "" || beforeKey == "" || afterKey == beforeKey {
		return
	}
	if doc.consumerRenames == nil {
		doc.consumerRenames = map[string]string{}
	}
	doc.consumerRenames[afterKey] = beforeKey
}

func (doc *Document) checkDirtyErrors() error {
	for _, sec := range slices.Sorted(maps.Keys(doc.dirty)) {
		if err := doc.sectionErr[sec]; err != nil {
			return fmt.Errorf("%s in config.json does not read: %w", sec, err)
		}
	}
	if doc.dirty["agents"] {
		for _, name := range slices.Sorted(maps.Keys(doc.dirtyAgents)) {
			if err := doc.badAgents[name]; err != nil {
				return fmt.Errorf("agents.%s in config.json does not read: %w", name, err)
			}
		}
	}
	if doc.dirty["context_servers"] {
		for _, id := range slices.Sorted(maps.Keys(doc.dirtyServers)) {
			if err := doc.badServers[id]; err != nil {
				return fmt.Errorf("context_servers.%s in config.json does not read: %w", id, err)
			}
		}
	}
	return nil
}

// MarshalIndent serializes doc to 2-space indented JSON with a trailing
// newline, keeping untouched sections and map entries verbatim.
func (doc *Document) MarshalIndent() ([]byte, error) {
	if err := doc.checkDirtyErrors(); err != nil {
		return nil, err
	}
	out := slices.Clone(doc.members)
	for _, sec := range knownSections {
		if !doc.dirty[sec] {
			if sec == "agents" && doc.hasLegacyAllowTemplate && doc.sectionErr["agents"] == nil {
				raw, err := formatCompactMembers(doc.agentMembers)
				if err != nil {
					return nil, err
				}
				out = applyMemberUpdate(out, sec, sec, raw, len(doc.agentMembers) > 0, true)
			}
			continue
		}
		val, present, err := doc.marshalSectionValue(sec)
		if err != nil {
			return nil, err
		}
		out = applyMemberUpdate(out, sec, sec, val, present, true)
	}
	return formatObjectMembers(out, "", "  ")
}

func (doc *Document) marshalSectionValue(sec string) (json.RawMessage, bool, error) {
	c := &doc.Config
	switch sec {
	case "node_id":
		return marshalWrappedField(struct {
			V string `json:"node_id"`
		}{c.NodeID})
	case "name":
		return marshalWrappedField(struct {
			V string `json:"name"`
		}{c.Name})
	case "domain":
		return marshalWrappedField(struct {
			V string `json:"domain"`
		}{c.Domain})
	case "peers":
		return marshalWrappedField(struct {
			V []string `json:"peers"`
		}{c.Peers})
	case "discovery":
		return marshalWrappedField(struct {
			V Discovery `json:"discovery"`
		}{c.Discovery})
	case "ssh_key":
		return marshalWrappedField(struct {
			V string `json:"ssh_key"`
		}{c.SSHKey})
	case "p2p":
		return marshalWrappedField(struct {
			V P2P `json:"p2p"`
		}{c.P2P})
	case "ahp":
		return marshalWrappedField(struct {
			V AHP `json:"ahp,omitzero"`
		}{c.AHP})
	case "agents":
		return doc.marshalAgentsMap()
	case "isolate_home":
		return marshalWrappedField(struct {
			V bool `json:"isolate_home,omitempty"`
		}{c.IsolateHome})
	case "shell":
		return marshalWrappedField(struct {
			V agentspec.Shell `json:"shell,omitzero"`
		}{c.Shell})
	case "context_servers":
		return doc.marshalServersMap()
	case "devices":
		return marshalWrappedField(struct {
			V Devices `json:"devices,omitzero"`
		}{c.Devices})
	case "workspace":
		return marshalWrappedField(struct {
			V Workspace `json:"workspace,omitzero"`
		}{c.Workspace})
	case "decision":
		return marshalWrappedField(struct {
			V Decision `json:"decision,omitzero"`
		}{c.Decision})
	case "text_model":
		return marshalWrappedField(struct {
			V TextModel `json:"text_model,omitzero"`
		}{c.TextModel})
	case "handoff":
		return marshalWrappedField(struct {
			V Handoff `json:"handoff,omitzero"`
		}{c.Handoff})
	case "project_dirs":
		return marshalWrappedField(struct {
			V []string `json:"project_dirs,omitempty"`
		}{NormalizeProjectDirs(c.ProjectDirs)})
	case "ssh_hosts":
		return marshalWrappedField(struct {
			V []SSHHost `json:"ssh_hosts,omitempty"`
		}{NormalizeSSHHosts(c.SSHHosts)})
	case "restore":
		return marshalWrappedField(struct {
			V Restore `json:"restore,omitzero"`
		}{c.Restore})
	case "auto_name_sessions":
		return marshalWrappedField(struct {
			V bool `json:"auto_name_sessions,omitempty"`
		}{c.AutoNameSessions})
	case "adaptive_titles":
		return marshalWrappedField(struct {
			V bool `json:"adaptive_titles,omitempty"`
		}{c.AdaptiveTitles})
	case "follow_up":
		mode := c.FollowUp
		if mode == FollowUpSteer {
			mode = ""
		}
		return marshalWrappedField(struct {
			V string `json:"follow_up,omitempty"`
		}{mode})
	case "agent_mcp_mode":
		norm, _ := agentspec.NormalizeMCPMode(c.AgentMCPMode)
		return marshalWrappedField(struct {
			V string `json:"agent_mcp_mode,omitempty"`
		}{norm})
	case "pprof_addr":
		return marshalWrappedField(struct {
			V string `json:"pprof_addr,omitempty"`
		}{c.PprofAddr})
	case "limits":
		return marshalWrappedField(struct {
			V Limits `json:"limits,omitzero"`
		}{c.Limits})
	case "js_runtime":
		return marshalWrappedField(struct {
			V JSRuntimeConfig `json:"js_runtime,omitzero"`
		}{c.JSRuntime})
	default:
		return nil, false, fmt.Errorf("unknown config section %q", sec)
	}
}

func marshalWrappedField(wrapper any) (json.RawMessage, bool, error) {
	raw, err := json.Marshal(wrapper)
	if err != nil {
		return nil, false, err
	}
	if bytes.Equal(raw, []byte("{}")) {
		return nil, false, nil
	}
	members, err := scanObjectMembers(raw, false)
	if err != nil || len(members) == 0 {
		return nil, false, err
	}
	return members[0].Value, true, nil
}

func (doc *Document) marshalAgentsMap() (json.RawMessage, bool, error) {
	entries := slices.Clone(doc.agentMembers)
	keys := map[string]bool{}
	for k := range doc.dirtyAgents {
		keys[k] = true
	}
	// If MarkSection("agents") was called directly without per-key MarkAgent,
	// synchronize every configured and existing decoded key.
	if len(doc.dirtyAgents) == 0 {
		for k := range doc.Config.Agents {
			keys[k] = true
		}
		for _, m := range entries {
			if doc.badAgents[m.Key] == nil {
				keys[m.Key] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(keys)) {
		a, ok := doc.Config.Agents[name]
		if !ok {
			entries = applyMemberUpdate(entries, name, name, nil, false, false)
			continue
		}
		val, err := json.Marshal(a)
		if err != nil {
			return nil, false, err
		}
		entries = applyMemberUpdate(entries, name, name, val, true, false)
	}
	if len(entries) == 0 {
		return nil, false, nil
	}
	raw, err := formatCompactMembers(entries)
	return raw, true, err
}

func (doc *Document) marshalServersMap() (json.RawMessage, bool, error) {
	entries := slices.Clone(doc.serverMembers)
	keys := map[string]bool{}
	for k := range doc.dirtyServers {
		keys[k] = true
	}
	if len(doc.dirtyServers) == 0 {
		for k := range doc.Config.ContextServers {
			keys[k] = true
		}
		for _, m := range entries {
			if doc.badServers[m.Key] == nil {
				keys[m.Key] = true
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(keys)) {
		s, ok := doc.Config.ContextServers[id]
		if !ok || (s.Enabled == nil && len(s.Settings) == 0 && s.Command == nil && !s.AllowExtensionExec) {
			entries = applyMemberUpdate(entries, id, id, nil, false, false)
			continue
		}
		val, err := json.Marshal(s)
		if err != nil {
			return nil, false, err
		}
		entries = applyMemberUpdate(entries, id, id, val, true, false)
	}
	if len(entries) == 0 {
		return nil, false, nil
	}
	raw, err := formatCompactMembers(entries)
	return raw, true, err
}

func applyMemberUpdate(members []rawMember, key, matchKey string, val json.RawMessage, present bool, topLevel bool) []rawMember {
	if !present {
		return slices.DeleteFunc(members, func(m rawMember) bool {
			return m.Folded == matchKey
		})
	}
	replaced := false
	out := make([]rawMember, 0, len(members)+1)
	for _, m := range members {
		if m.Folded == matchKey {
			if !replaced {
				out = append(out, rawMember{Key: key, Folded: matchKey, Value: bytes.Clone(val)})
				replaced = true
			}
			continue
		}
		out = append(out, m)
	}
	if replaced {
		return out
	}
	newMember := rawMember{Key: key, Folded: matchKey, Value: bytes.Clone(val)}
	if topLevel {
		if targetRank := knownSectionRank[matchKey]; targetRank > 0 {
			for i, m := range out {
				r := knownSectionRank[m.Folded]
				if r == 0 || r > targetRank {
					return slices.Insert(out, i, newMember)
				}
			}
		}
	}
	return append(out, newMember)
}

func formatCompactMembers(members []rawMember) (json.RawMessage, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, err := json.Marshal(m.Key)
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteByte(':')
		b.Write(m.Value)
	}
	b.WriteByte('}')
	return json.RawMessage(b.Bytes()), nil
}

func formatObjectMembers(members []rawMember, prefix, indent string) ([]byte, error) {
	if len(members) == 0 {
		return []byte("{}\n"), nil
	}
	var b bytes.Buffer
	b.WriteString("{\n")
	innerPrefix := prefix + indent
	for i, m := range members {
		if i > 0 {
			b.WriteString(",\n")
		}
		b.WriteString(innerPrefix)
		kb, err := json.Marshal(m.Key)
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteString(": ")
		var valBuf bytes.Buffer
		if err := json.Indent(&valBuf, m.Value, innerPrefix, indent); err != nil {
			return nil, err
		}
		b.Write(valBuf.Bytes())
	}
	b.WriteByte('\n')
	b.WriteString(prefix)
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// Clone returns a deep copy of cfg so callers do not share slices or maps.
func (cfg *Config) Clone() *Config {
	if cfg == nil {
		return nil
	}
	out := *cfg
	out.Peers = slices.Clone(cfg.Peers)
	out.Discovery.TailnetHosts = slices.Clone(cfg.Discovery.TailnetHosts)
	out.P2P.LAN = cloneBoolPtr(cfg.P2P.LAN)
	out.P2P.I2PFallback = cloneBoolPtr(cfg.P2P.I2PFallback)
	out.P2P.Relays = slices.Clone(cfg.P2P.Relays)
	out.P2P.Mesh = cfg.P2P.Mesh.Clone()
	out.AHP.Origins = slices.Clone(cfg.AHP.Origins)
	if cfg.Agents != nil {
		out.Agents = make(map[string]agentspec.Agent, len(cfg.Agents))
		for k, a := range cfg.Agents {
			out.Agents[k] = cloneAgentSpec(a)
		}
	}
	out.Shell = agentspec.Shell{
		Command: slices.Clone(cfg.Shell.Command),
		Args:    slices.Clone(cfg.Shell.Args),
		Env:     maps.Clone(cfg.Shell.Env),
	}
	if cfg.ContextServers != nil {
		out.ContextServers = make(map[string]mcp.Server, len(cfg.ContextServers))
		for k, s := range cfg.ContextServers {
			out.ContextServers[k] = cloneMCPServer(s)
		}
	}
	out.Devices.Share = slices.Clone(cfg.Devices.Share)
	out.Workspace = Workspace{
		Sync:        cloneBoolPtr(cfg.Workspace.Sync),
		SyncPlugins: cloneBoolPtr(cfg.Workspace.SyncPlugins),
		SyncAgents:  cloneBoolPtr(cfg.Workspace.SyncAgents),
	}
	out.Decision = cloneDecisionValue(cfg.Decision)
	out.TextModel = cfg.TextModel.Clone()
	out.ProjectDirs = slices.Clone(cfg.ProjectDirs)
	out.SSHHosts = CloneSSHHosts(cfg.SSHHosts)
	out.Restore = cfg.Restore.Clone()
	return &out
}

func cloneAgentSpec(a agentspec.Agent) agentspec.Agent {
	a.Command = slices.Clone(a.Command)
	a.Args = slices.Clone(a.Args)
	a.Env = maps.Clone(a.Env)
	a.Enabled = cloneBoolPtr(a.Enabled)
	a.Fast = cloneBoolPtr(a.Fast)
	a.AllowAgent = cloneBoolPtr(a.AllowAgent)
	a.AllowMetaPrompt = cloneBoolPtr(a.AllowMetaPrompt)
	a.Claude.AgentsMDFallback = cloneBoolPtr(a.Claude.AgentsMDFallback)
	a.Claude.AutoMemory = cloneBoolPtr(a.Claude.AutoMemory)
	if a.ACP != nil {
		acp := *a.ACP
		a.ACP = &acp
	}
	if len(a.Profiles) > 0 {
		profs := make([]agentspec.Profile, len(a.Profiles))
		for i, p := range a.Profiles {
			profs[i] = cloneProfileSpec(p)
		}
		a.Profiles = profs
	}
	return a
}

func cloneProfileSpec(p agentspec.Profile) agentspec.Profile {
	p.Args = slices.Clone(p.Args)
	p.Env = maps.Clone(p.Env)
	p.Fast = cloneBoolPtr(p.Fast)
	p.Yolo = cloneBoolPtr(p.Yolo)
	p.AllowAgent = cloneBoolPtr(p.AllowAgent)
	p.AllowMetaPrompt = cloneBoolPtr(p.AllowMetaPrompt)
	p.Claude.AgentsMDFallback = cloneBoolPtr(p.Claude.AgentsMDFallback)
	p.Claude.AutoMemory = cloneBoolPtr(p.Claude.AutoMemory)
	if p.ContextServers != nil {
		s := slices.Clone(*p.ContextServers)
		p.ContextServers = &s
	}
	return p
}

func cloneMCPServer(s mcp.Server) mcp.Server {
	s.Enabled = cloneBoolPtr(s.Enabled)
	s.Settings = bytes.Clone(s.Settings)
	if s.Command != nil {
		cmd := *s.Command
		cmd.Args = slices.Clone(cmd.Args)
		cmd.Env = maps.Clone(cmd.Env)
		s.Command = &cmd
	}
	return s
}

// normalizeLegacyAllowTemplateMembers rewrites legacy "allow_template" keys on
// a JSON object's members into "allow_meta_prompt" while preserving explicit
// "allow_meta_prompt" values and all other keys verbatim.
func normalizeLegacyAllowTemplateMembers(members []rawMember) ([]rawMember, bool) {
	hasLegacy := false
	hasExplicitMeta := false
	var legacyVal json.RawMessage
	for _, m := range members {
		switch m.Folded {
		case "allow_template":
			hasLegacy = true
			if !isJSONNull(m.Value) {
				legacyVal = m.Value
			}
		case "allow_meta_prompt":
			if !isJSONNull(m.Value) {
				hasExplicitMeta = true
			}
		}
	}
	if !hasLegacy {
		return members, false
	}
	out := make([]rawMember, 0, len(members))
	promoted := false
	for _, m := range members {
		switch m.Folded {
		case "allow_template":
			if !hasExplicitMeta && !promoted && len(legacyVal) > 0 {
				out = append(out, rawMember{
					Key:    "allow_meta_prompt",
					Folded: "allow_meta_prompt",
					Value:  bytes.Clone(legacyVal),
				})
				promoted = true
			}
		case "allow_meta_prompt":
			if !hasExplicitMeta && isJSONNull(m.Value) && len(legacyVal) > 0 {
				continue
			}
			out = append(out, m)
		default:
			out = append(out, m)
		}
	}
	return out, true
}

func normalizeLegacyAllowTemplateObject(raw json.RawMessage) (json.RawMessage, bool) {
	members, err := scanObjectMembers(raw, true)
	if err != nil {
		return raw, false
	}
	norm, changed := normalizeLegacyAllowTemplateMembers(members)
	if !changed {
		return raw, false
	}
	compact, err := formatCompactMembers(norm)
	if err != nil {
		return raw, false
	}
	return compact, true
}

func normalizeLegacyAgentRaw(raw json.RawMessage) (json.RawMessage, bool) {
	members, err := scanObjectMembers(raw, true)
	if err != nil {
		return raw, false
	}
	out, changed := normalizeLegacyAllowTemplateMembers(members)
	for i, m := range out {
		if m.Folded != "profiles" || isJSONNull(m.Value) {
			continue
		}
		var elems []json.RawMessage
		if err := json.Unmarshal(m.Value, &elems); err != nil {
			continue
		}
		profilesChanged := false
		for j, elem := range elems {
			normElem, elemChanged := normalizeLegacyAllowTemplateObject(elem)
			if elemChanged {
				elems[j] = normElem
				profilesChanged = true
			}
		}
		if profilesChanged {
			var b bytes.Buffer
			b.WriteByte('[')
			for j, elem := range elems {
				if j > 0 {
					b.WriteByte(',')
				}
				var compact bytes.Buffer
				if err := json.Compact(&compact, elem); err != nil {
					profilesChanged = false
					break
				}
				b.Write(compact.Bytes())
			}
			b.WriteByte(']')
			if profilesChanged {
				out[i].Value = json.RawMessage(b.Bytes())
				changed = true
			}
		}
	}
	if !changed {
		return raw, false
	}
	compact, err := formatCompactMembers(out)
	if err != nil {
		return raw, false
	}
	return compact, true
}

// Edit executes fn inside LockFile(path), marshaling only modified sections
// while keeping untouched, unknown, or undecodable sections verbatim.
func Edit(opts EditOptions, fn func(doc *Document) (MergeReport, error)) (EditResult, error) {
	path := opts.Path
	if path == "" {
		var err error
		path, err = Path()
		if err != nil {
			return EditResult{}, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return EditResult{}, err
	}
	unlock, err := LockFile(path)
	if err != nil {
		return EditResult{}, err
	}
	defer unlock()

	beforeDoc, err := ReadDocument(path)
	if err != nil {
		return EditResult{}, fmt.Errorf("parse %s: %w", path, err)
	}

	var beforeSnap *Config
	var workDoc *Document
	if beforeDoc.Exists {
		beforeSnap = beforeDoc.Config.Clone()
		workDoc, err = ParseDocument(beforeDoc.rawBytes)
		if err != nil {
			return EditResult{}, fmt.Errorf("parse %s: %w", path, err)
		}
	} else {
		workDoc, err = NewDocumentFromConfig(opts.Fallback)
		if err != nil {
			return EditResult{}, err
		}
	}

	rep, err := fn(workDoc)
	if err != nil {
		return EditResult{}, err
	}
	workDoc.Config.ProjectDirs = NormalizeProjectDirs(workDoc.Config.ProjectDirs)
	workDoc.Config.SSHHosts = NormalizeSSHHosts(workDoc.Config.SSHHosts)

	out, err := workDoc.MarshalIndent()
	if err != nil {
		return EditResult{}, err
	}

	if beforeDoc.Exists && len(workDoc.dirty) == 0 {
		return EditResult{
			Saved:         workDoc.Config.Clone(),
			Before:        beforeSnap,
			SectionErrors: workDoc.SectionErrors(),
			Changed:       false,
			Report:        rep,
		}, nil
	}
	if beforeDoc.Exists && bytes.Equal(out, beforeDoc.rawBytes) {
		return EditResult{
			Saved:         workDoc.Config.Clone(),
			Before:        beforeSnap,
			SectionErrors: workDoc.SectionErrors(),
			Changed:       false,
			Report:        rep,
		}, nil
	}

	updateSecretGrants(filepath.Dir(path), beforeDoc, &workDoc.Config, opts.Base, workDoc.consumerRenames)
	if err := fsutil.Write(path, out); err != nil {
		return EditResult{}, err
	}

	return EditResult{
		Saved:         workDoc.Config.Clone(),
		Before:        beforeSnap,
		SectionErrors: workDoc.SectionErrors(),
		Changed:       true,
		Report:        rep,
	}, nil
}
