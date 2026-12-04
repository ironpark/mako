package plugin

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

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
var lifecycleSinks sync.Map // *Manager -> *lifecycleSink

func (m *Manager) RegisterSessionLifecycleSink(topics []string, receive func(SessionLifecycleEvent)) (unregister func()) {
	sink := &lifecycleSink{topics: slices.Clone(topics), receive: receive}
	lifecycleSinks.Store(m, sink)
	remove := func() { lifecycleSinks.CompareAndDelete(m, sink) }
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
	if sink, ok := lifecycleSinks.Load(m); ok && slices.Contains(sink.(*lifecycleSink).topics, topic) {
		return true
	}
	if kind, ok := v1SessionEvents[topic]; ok {
		for _, p := range m.all() {
			if p.subs.has(kind) {
				return true
			}
		}
	}
	return false
}

// OnSessionLifecycle feeds the authoritative stream. The v1 stream retains
// its own snapshot baseline and delivery semantics in SessionsChanged.
func (m *Manager) OnSessionLifecycle(ev SessionLifecycleEvent) {
	if current, ok := lifecycleSinks.Load(m); ok {
		sink := current.(*lifecycleSink)
		if slices.Contains(sink.topics, ev.Topic) {
			sink.receive(ev)
		}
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
	if !ok || m.cfg.DataDir == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	dir := filepath.Join(m.cfg.DataDir, p.id)
	path := filepath.Join(dir, "install-id")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		b = make([]byte, 8)
		for binary.BigEndian.Uint64(b) == 0 {
			_, _ = rand.Read(b)
		}
		if err = os.MkdirAll(dir, 0o700); err == nil {
			err = fsutil.Write(path, b)
		}
	}
	if err != nil || len(b) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}
