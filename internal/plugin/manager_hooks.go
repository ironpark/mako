package plugin

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	v2 "github.com/ironpark/mako/internal/plugin/hostapiv2"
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

var v1SessionEvents = map[string]string{
	TopicSessionStarted: EventSessionStarted,
	TopicSessionEnded:   EventSessionEnded,
	TopicSessionSlept:   EventSessionSlept,
	TopicSessionStatus:  EventSessionStatus,
	TopicSessionMessage: EventAgentMessage,
}

func (m *Manager) TopicWanted(topic string) bool {
	if sink := m.lifecycleSink.Load(); sink != nil && slices.Contains(sink.topics, topic) {
		return true
	}
	kind := v1SessionEvents[topic]
	for _, p := range m.all() {
		if p.busWanted(topic) || (kind != "" && p.subs.has(kind)) {
			return true
		}
	}
	return false
}

// OnSessionLifecycle feeds the authoritative stream. The v1 stream retains
// its own snapshot baseline and delivery semantics in SessionsChanged.
func (m *Manager) OnSessionLifecycle(ev SessionLifecycleEvent) {
	if sink := m.lifecycleSink.Load(); sink != nil && slices.Contains(sink.topics, ev.Topic) {
		sink.receive(ev)
	}
	var event BusEvent
	for _, p := range m.all() {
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

func (m *Manager) lifecycleBusEvent(ev SessionLifecycleEvent) BusEvent {
	if ev.Session == nil {
		return BusEvent{}
	}
	s := ev.Session
	var payload proto.Message
	switch ev.Topic {
	case TopicSessionStarted, TopicSessionEnded, TopicSessionSlept:
		s := m.sessionProto(s)
		payload = &v2.Session{
			Id: s.Id, Name: s.Name, Agent: s.Agent, Project: s.Project, NodeId: s.NodeId,
			State:  v2.SessionState(v2.SessionState_value["SESSION_STATE_"+strings.ToUpper(s.State)]),
			Status: sessionStatusV2(s.Status), ParentSessionId: s.ParentSessionId, ParentNodeId: s.ParentNodeId,
			Branch: s.Branch, Profile: s.Profile, ApprovalTool: s.ApprovalTool, StartedAt: s.StartedAt,
			LastActivityAt: s.LastActivityAt, Yolo: s.Yolo, Sandbox: s.Sandbox,
		}
	case TopicSessionStatus:
		change := &v2.SessionStatusChange{Status: sessionStatusV2(s.GetStatus())}
		if ev.PreviousStatus != "" {
			change.PreviousStatus = sessionStatusV2(ev.PreviousStatus).Enum()
		}
		payload = change
	case TopicSessionTurnCompleted:
		payload = &v2.TurnCompleted{TurnId: ev.TurnID}
	case TopicSessionApprovalRequested:
		payload = &v2.ApprovalRequested{ApprovalId: ev.ApprovalID, Tool: ev.ApprovalTool}
	default:
		return BusEvent{}
	}
	return BusEvent{ID: nonce(), Topic: ev.Topic, Node: cmp.Or(s.GetNodeId(), m.cfg.NodeID), Project: s.GetProject(),
		Session: s.GetId(), Scope: "session:" + s.GetId(), Payload: payload}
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

func (p *plugin) rotateInstallID() uint64 {
	for {
		prev := p.installID.Load()
		next := newRandomInstallID(prev)
		if p.installID.CompareAndSwap(prev, next) {
			return next
		}
	}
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
	id := p.currentInstallID()
	if id == 0 {
		id = p.rotateInstallID()
	}
	if m.cfg.DataDir == "" {
		return id
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Re-read under lock so a concurrent disown/rotate never writes a stale ID.
	id = p.currentInstallID()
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
