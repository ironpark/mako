package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	actionspec "github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What a plugin with sessions:read learns of this node's sessions beyond
// their listing: a page of a session's conversation, and the events it
// subscribed to. Both are of this node's own sessions alone: a peer's
// are not the plugin's to read.

// pluginTranscript reads a page of a running session's conversation for
// a plugin: up to the byte offset before, or the log's end as it is now,
// which it returns so that the next page is read from the same window.
func (d *Daemon) pluginTranscript(_ context.Context, id string, before int64) (*protocol.Chat, int64, error) {
	if !d.peerVisibleLocalSession(id) {
		return nil, 0, fmt.Errorf("session %q is not running on this node", id)
	}
	s, ok := d.sessions.get(id)
	if !ok || !d.peerVisibleSessionInfo(s.Info()) {
		return nil, 0, fmt.Errorf("session %q is not running on this node", id)
	}
	path := s.TranscriptPath()
	if path == "" {
		return &protocol.Chat{}, 0, nil
	}
	if before <= 0 {
		info, err := os.Stat(path)
		if err != nil {
			return nil, 0, err
		}
		before = info.Size()
		if before == 0 {
			return &protocol.Chat{Supported: true}, 0, nil
		}
	}
	span := transcript.Span{Before: before}
	var chat *protocol.Chat
	var err error
	if cache := d.conversations.chatCache(s); cache != nil {
		chat, err = cache.ReadBound(s.Info(), path, span)
	} else {
		chat, err = transcript.ReadBound(s.Info(), path, span)
	}
	return chat, before, err
}

var lifecycleTopics = map[session.LifecycleEventKind]string{
	session.LifecycleStatus:            plugin.TopicSessionStatus,
	session.LifecycleTurnCompleted:     plugin.TopicSessionTurnCompleted,
	session.LifecycleApprovalRequested: plugin.TopicSessionApprovalRequested,
}

func (d *Daemon) pluginLifecycleWanted(kind session.LifecycleEventKind) bool {
	if d.plugins != nil && d.plugins.TopicWanted(lifecycleTopics[kind]) {
		return true
	}
	return d.customActionsTopicWanted(customActionLifecycleTopics[kind])
}

// Session calls this after accepting the report and checking interest.
func (d *Daemon) pluginLifecycleEvent(ev session.LifecycleEvent) {
	if !d.peerVisibleSessionInfo(ev.Session) {
		return
	}
	if d.plugins != nil {
		d.plugins.OnSessionLifecycle(plugin.SessionLifecycleEvent{
			Topic: lifecycleTopics[ev.Kind], Session: ev.Session, PreviousStatus: ev.PreviousStatus,
			TurnID: ev.TurnID, ApprovalID: ev.ApprovalID, ApprovalTool: ev.ApprovalTool,
		})
	}
	d.emitCustomActionLifecycle(customActionLifecycleTopics[ev.Kind], ev.Session, ev.PreviousStatus, ev.TurnID)
}

// Registration, exit and sleep have their own commit points in the daemon.
// Take a snapshot only while a consumer is interested in that topic.
func (d *Daemon) publishPluginSession(topic string, snapshot func() *protocol.SessionInfo) {
	if d.plugins != nil && d.plugins.TopicWanted(topic) {
		info := snapshot()
		if !d.peerVisibleSessionInfo(info) {
			return
		}
		d.plugins.OnSessionLifecycle(plugin.SessionLifecycleEvent{Topic: topic, Session: info})
	}
}

func (d *Daemon) pluginSessionStarted(s *session.Session) {
	d.storeSessions().ClearTransportLost(s.ID())
	snap := func() *protocol.SessionInfo {
		info := s.Info()
		// A short-lived child can exit before registration finishes.
		info.State, info.ExitCode = protocol.StateRunning, nil
		return info
	}
	d.publishPluginSession(plugin.TopicSessionStarted, snap)
	d.publishCustomActionSession(actionspec.EventSessionCreated, snap)
}

func (d *Daemon) pluginSessionExited(s *session.Session) {
	// Sleep and in-place handoff unregister the live generation before
	// closing it. Only the registered session's exit ends that session.
	if registered, _ := d.sessions.get(s.ID()); registered == s {
		d.publishPluginSession(plugin.TopicSessionEnded, s.Info)
		d.publishCustomActionSession(actionspec.EventSessionExited, s.Info)
	}
}

// pluginMessage tells the plugins of a peer-visible message left for an agent.
// Messages marked LocalOnly or touching a direct-SSH session (or window events
// for a non-peer-visible session) are never published into the plugin sandbox.
func (d *Daemon) pluginMessage(rec agentMessageRecord) {
	if d.plugins == nil || !d.plugins.TopicWanted(plugin.TopicSessionMessage) {
		return
	}
	msg := rec.Message
	if rec.LocalOnly || d.isLocalSSHSession(msg.From) || d.isLocalSSHSession(msg.To) {
		return
	}
	if (msg.Event || msg.From == windowSender) && !d.peerVisibleLocalSession(msg.To) {
		return
	}
	d.plugins.AgentMessage(msg.ID, msg.From, msg.To, msg.Text, msg.Note)
}

// pluginProjects are the projects this node knows, with their folders
// that are on it, for a plugin's fs:project: a plugin names one of them,
// never a folder of its own choosing.
func (d *Daemon) pluginProjects() []plugin.ProjectRoots {
	var out []plugin.ProjectRoots
	for _, p := range d.projects.get() {
		pr := plugin.ProjectRoots{ID: p.GetId(), Name: p.GetName()}
		for _, root := range p.GetPaths() {
			if info, err := os.Stat(root); err == nil && info.IsDir() && filepath.IsAbs(root) {
				pr.Roots = append(pr.Roots, root)
			}
		}
		if len(pr.Roots) > 0 {
			out = append(out, pr)
		}
	}
	return out
}
