package plugin

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	v2 "github.com/ironpark/mako/internal/plugin/hostapi"
	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	TopicSessionStarted           = "session.started"
	TopicSessionEnded             = "session.ended"
	TopicSessionSlept             = "session.slept"
	TopicSessionStatus            = "session.status"
	TopicSessionTurnCompleted     = "session.turnCompleted"
	TopicSessionApprovalRequested = "session.approvalRequested"
	TopicSessionMessage           = "session.message"
	TopicMetaCompleted            = "meta.completed"
	TopicMetaFailed               = "meta.failed"
)

// SessionLifecycleEvent carries a snapshot taken at the transition.
type SessionLifecycleEvent struct {
	Topic          string
	Session        *protocol.SessionInfo
	PreviousStatus string
	TurnID         string
	ApprovalID     string
	ApprovalTool   string
}

type lifecycleSink struct {
	topics  []string
	receive func(SessionLifecycleEvent)
}

// A manager has one authoritative consumer. Its registration ends when the
// manager stops or the consumer unregisters.
func (m *Manager) RegisterSessionLifecycleSink(topics []string, receive func(SessionLifecycleEvent)) (unregister func()) {
	sink := &lifecycleSink{topics: slices.Clone(topics), receive: receive}
	m.lifecycleSink.Store(sink)
	remove := func() { m.lifecycleSink.CompareAndSwap(sink, nil) }
	stop := context.AfterFunc(m.ctx, remove)
	return func() {
		stop()
		remove()
	}
}

func (m *Manager) TopicWanted(topic string) bool {
	if sink := m.lifecycleSink.Load(); sink != nil && slices.Contains(sink.topics, topic) {
		return true
	}
	for _, p := range m.all() {
		if topic == TopicSessionStarted {
			b := p.mailbox
			b.mu.Lock()
			needsReopen := b.sessionTerminals > 0
			b.mu.Unlock()
			if needsReopen {
				return true
			}
		}
		if p.busWanted(topic) {
			return true
		}
	}
	return false
}

// OnSessionLifecycle publishes the authoritative session transition.
func (m *Manager) OnSessionLifecycle(ev SessionLifecycleEvent) {
	plugins := m.all()
	if ev.Topic == TopicSessionStarted && ev.Session != nil {
		for _, p := range plugins {
			b := p.mailbox
			b.mu.Lock()
			b.reopen(entityKey{cmp.Or(ev.Session.GetNodeId(), m.cfg.NodeID), "session", ev.Session.GetId()})
			b.mu.Unlock()
		}
	}
	if sink := m.lifecycleSink.Load(); sink != nil && slices.Contains(sink.topics, ev.Topic) {
		sink.receive(ev)
	}
	var event BusEvent
	for _, p := range plugins {
		if !p.busWanted(ev.Topic) {
			continue
		}
		if event.Topic == "" {
			event = m.lifecycleBusEvent(ev)
			if event.Topic == "" {
				return
			}
		}
		p.publishBusEvent(event)
	}
}

func sessionStatusV2(raw string) v2.SessionStatus {
	return v2.SessionStatus(v2.SessionStatus_value["SESSION_STATUS_"+strings.ToUpper(raw)])
}

// Only recognized wire values are present in a lifecycle snapshot. A blank
// status is common for a stopped session or a terminal without an agent.
func setSessionEnum(msg proto.Message, field protoreflect.Name, value protoreflect.Enum) {
	if value.Number() == 0 {
		return
	}
	m := msg.ProtoReflect()
	m.Set(m.Descriptor().Fields().ByName(field), protoreflect.ValueOfEnum(value.Number()))
}

func (m *Manager) lifecycleBusEvent(ev SessionLifecycleEvent) BusEvent {
	if ev.Session == nil {
		return BusEvent{}
	}
	s := ev.Session
	var payload proto.Message
	switch ev.Topic {
	case TopicSessionStarted, TopicSessionEnded, TopicSessionSlept:
		payload = m.sessionProto(s)
	case TopicSessionStatus:
		change := &v2.SessionStatusChange{}
		setSessionEnum(change, "status", sessionStatusV2(s.GetStatus()))
		if previous := sessionStatusV2(ev.PreviousStatus); previous != 0 {
			change.PreviousStatus = previous.Enum()
		}
		payload = change
	case TopicSessionTurnCompleted:
		payload = &v2.TurnCompleted{TurnId: ev.TurnID}
	case TopicSessionApprovalRequested:
		payload = &v2.ApprovalRequested{ApprovalId: ev.ApprovalID, Tool: ev.ApprovalTool}
	default:
		return BusEvent{}
	}
	event := BusEvent{ID: nonce(), Topic: ev.Topic, Node: cmp.Or(s.GetNodeId(), m.cfg.NodeID), Project: s.GetProject(),
		Session: s.GetId(), Scope: "session:" + s.GetId(), Payload: payload}
	m.resolveSessionProject(&event)
	return event
}

// PublishMetaPromptCompleted publishes a meta.completed event to subscribed plugins.
func (m *Manager) PublishMetaPromptCompleted(nodeID, sessionID, project, name, scope, mode string, durationMs int64, spawnedCount uint32) {
	m.publishMetaPromptEvent(TopicMetaCompleted, nodeID, sessionID, project, &v2.MetaPromptCompleted{
		Name:         name,
		Scope:        scope,
		Mode:         mode,
		DurationMs:   clampDurationMs(durationMs),
		SpawnedCount: spawnedCount,
	})
}

// PublishMetaPromptFailed publishes a meta.failed event to subscribed plugins.
func (m *Manager) PublishMetaPromptFailed(nodeID, sessionID, project, name, scope, errMsg string) {
	errMsg, _ = cut(errMsg, maxEventText)
	m.publishMetaPromptEvent(TopicMetaFailed, nodeID, sessionID, project, &v2.MetaPromptFailed{
		Name:  name,
		Scope: scope,
		Error: errMsg,
	})
}

func clampDurationMs(d int64) uint32 {
	if d <= 0 {
		return 0
	}
	if d > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(d)
}

func (m *Manager) publishMetaPromptEvent(topic, nodeID, sessionID, project string, payload proto.Message) {
	if m == nil {
		return
	}
	var event BusEvent
	for _, p := range m.all() {
		if !p.busWanted(topic) {
			continue
		}
		if event.Topic == "" {
			event = m.metaPromptBusEvent(topic, nodeID, sessionID, project, payload)
		}
		p.publishBusEvent(event)
	}
}

func (m *Manager) metaPromptBusEvent(topic, nodeID, sessionID, project string, payload proto.Message) BusEvent {
	if project == "" && sessionID != "" && m.cfg.Sessions != nil {
		if s := m.sessionOf(sessionID); s != nil {
			project = s.GetProject()
			nodeID = cmp.Or(nodeID, s.GetNodeId())
		}
	}
	event := BusEvent{
		ID:      nonce(),
		Topic:   topic,
		Node:    cmp.Or(nodeID, m.cfg.NodeID),
		Project: project,
		Session: sessionID,
		Payload: payload,
	}
	if sessionID != "" {
		event.Scope = "session:" + sessionID
	}
	m.resolveSessionProject(&event)
	if event.Scope == "" {
		event.Scope = cmp.Or(event.projectScope, event.folderScope, protocol.ScopeGlobal)
	}
	return event
}

// SessionInfo.Project is a checkout path. Resolve its owning project once per
// event, outside mailbox locks, retaining the path for public payloads and filters.
func (m *Manager) resolveSessionProject(ev *BusEvent) {
	if ev.Project == "" {
		return
	}
	node := ev.Node
	if ev.Node == m.cfg.NodeID {
		node = protocol.LocalScopeNode
	}
	ev.folderScope = protocol.FolderScope(node, ev.Project)
	id := m.resolveScope(ev.Scope).ProjectID
	if id == "" {
		// The session may already have left the live and saved session lists.
		id = m.resolveScope(ev.folderScope).ProjectID
	}
	if id == "" && m.cfg.ResolveScope == nil && sameGitNode(node, protocol.LocalScopeNode) && m.cfg.Projects != nil {
		for _, project := range m.cfg.Projects() {
			if slices.Contains(project.Roots, ev.Project) {
				id = project.ID
				break
			}
		}
	}
	if id != "" {
		ev.projectScope = "project:" + id
	}
}

// ParentOfInstall encodes a plugin owner for a child. A zero generation
// uses the original parent representation.
func ParentOfInstall(pluginID string, installID uint64) string {
	parent := ParentOf(pluginID)
	if installID == 0 {
		return parent
	}
	return parent + "@" + strconv.FormatUint(installID, 10)
}

// ParseParentInstall also recognizes unqualified plugin parents in old journals.
func ParseParentInstall(parent string) (pluginID string, installID uint64, hasInstall bool) {
	owner, ok := strings.CutPrefix(parent, "plugin:")
	id, generation, qualified := strings.Cut(owner, "@")
	if !ok || !pluginmanifest.ValidIDFormat(id) {
		return "", 0, false
	}
	if !qualified {
		return id, 0, false
	}
	n, err := strconv.ParseUint(generation, 10, 64)
	if err != nil || n == 0 {
		return "", 0, false
	}
	return id, n, true
}

func newRandomInstallID(exclude uint64) uint64 {
	var b [8]byte
	for {
		_, _ = rand.Read(b[:])
		if id := binary.BigEndian.Uint64(b[:]); id != 0 && id != exclude {
			return id
		}
	}
}

func loadInstallID(dataDir, pluginID string) uint64 {
	if dataDir != "" && pluginID != "" {
		path := filepath.Join(dataDir, pluginID, "install-id")
		if b, err := os.ReadFile(path); err == nil && len(b) == 8 {
			if id := binary.BigEndian.Uint64(b); id != 0 {
				return id
			}
		}
	}
	return newRandomInstallID(0)
}

func (p *plugin) rotateInstallID() {
	p.m.installMu.Lock()
	defer p.m.installMu.Unlock()
	p.installID.Store(newRandomInstallID(p.currentInstallID()))
}

// CurrentInstallID identifies the installation that owns a plugin's children.
// Updates preserve its private data directory. Remove, Forget and Disown
// clear it, so a new installation cannot inherit the previous one's children.
func (m *Manager) CurrentInstallID(pluginID string) uint64 {
	if m == nil {
		return 0
	}
	if installs, ok := m.installs.(interface{ CurrentInstallID(string) uint64 }); ok {
		return installs.CurrentInstallID(pluginID)
	}
	p, ok := m.plugin(pluginID)
	if !ok {
		return 0
	}
	return p.persistInstallID(p.currentInstallID())
}

func (p *plugin) persistInstallID(id uint64) uint64 {
	m := p.m
	m.installMu.Lock()
	defer m.installMu.Unlock()
	select {
	case <-p.done:
		return 0
	default:
	}
	if p.currentInstallID() != id {
		return 0
	}
	if m.cfg.DataDir == "" {
		return id
	}
	dir := filepath.Join(m.cfg.DataDir, p.id)
	path := filepath.Join(dir, "install-id")
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], id)
	if existing, err := os.ReadFile(path); err == nil && len(existing) == 8 && binary.BigEndian.Uint64(existing) == id {
		return id
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return id
	}
	_ = fsutil.Write(path, b[:])
	return id
}
