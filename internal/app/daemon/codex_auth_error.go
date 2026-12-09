package daemon

import (
	"encoding/json"
	"maps"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// observeCodexAuthNotification watches codex app-server notifications for
// structured provider authentication failures and subsequent recoveries on the
// active top-level thread. Runs after handleCodexNotification has updated
// bridge thread binding and turn status.
func (d *Daemon) observeCodexAuthNotification(s *session.Session, b *codexBridge, n appserver.Notification, epoch uint64) {
	if s == nil || b == nil || !b.isCurrentEpoch(epoch) {
		return
	}
	switch n.Method {
	case "error":
		var p appserver.ErrorNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() || p.WillRetry {
			return
		}
		if authErr := appserver.ClassifyTurnError(p.Error); authErr != nil {
			s.ReportAuthError(authErr, b.seqFor(n.EmittedAtMs))
		}

	case "turn/completed":
		var p appserver.TurnCompletedErrorNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() {
			return
		}
		if p.Turn.Status == "completed" {
			s.ClearAuthError(b.seqFor(n.EmittedAtMs))
			return
		}
		if p.Turn.Status == "failed" && p.Turn.Error != nil {
			if authErr := appserver.ClassifyTurnError(*p.Turn.Error); authErr != nil {
				s.ReportAuthError(authErr, b.seqFor(n.EmittedAtMs))
			}
		}

	case "turn/started":
		var p appserver.TurnNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() {
			return
		}
		s.ClearAuthError(b.seqFor(n.EmittedAtMs))

	case "thread/started":
		var p appserver.ThreadStartedNotification
		if json.Unmarshal(n.Params, &p) != nil || p.Thread.ID == "" || p.Thread.Ephemeral || p.Thread.IsSubagent() {
			return
		}
		if p.Thread.ID == b.threadID() {
			s.ClearAuthError(b.seqFor(n.EmittedAtMs))
		}

	case "account/login/completed":
		var p appserver.AccountLoginCompletedNotification
		if json.Unmarshal(n.Params, &p) != nil || !p.Success {
			return
		}
		s.ClearAuthError(b.seqFor(n.EmittedAtMs))
	}
}

func classifyOneShotAuthError(agentName string, env map[string]string, stdout, stderr []byte) *protocol.AuthError {
	entry, ok := agentreg.Lookup(agentName)
	if !ok {
		return nil
	}
	classifier, ok := entry.Driver.(agent.OneShotErrorClassifier)
	if !ok {
		return nil
	}
	return enrichAuthError(agentName, env, classifier.ClassifyOneShotError(stdout, stderr))
}

func (d *Daemon) sessionAuthEnv(s *session.Session) map[string]string {
	if s == nil {
		return nil
	}
	env := map[string]string{}
	info := s.Info()
	if a, ok := agentspec.Lookup(info.GetAgent(), d.agents()); ok {
		maps.Copy(env, a.Env)
		if prof := info.GetProfile(); prof != "" {
			if p, ok := a.Profile(prof); ok {
				maps.Copy(env, p.Env)
			}
		}
	}
	if saved, ok := d.savedRecord(s.ID()); ok && saved.Def.Request != nil {
		maps.Copy(env, saved.Def.Request.GetEnv())
	}
	// Overlay TranscriptEnv last so sandbox/isolated HOME overrides are preserved
	// while keeping SSH_TTY/SSH_CONNECTION/SSH_CLIENT from agent/profile/request env.
	maps.Copy(env, s.TranscriptEnv())
	return env
}

func enrichAuthError(agentName string, env map[string]string, authErr *protocol.AuthError) *protocol.AuthError {
	if authErr == nil {
		return nil
	}
	entry, ok := agentreg.Lookup(agentName)
	if !ok {
		return authErr
	}
	diag, ok := entry.Driver.(agent.SignInDiagnoser)
	if !ok {
		return authErr
	}
	note := strings.TrimSpace(diag.SignInDiagnostic(env))
	if note == "" || strings.Contains(authErr.GetGuidance(), note) {
		return authErr
	}
	cp := proto.CloneOf(authErr)
	if cp.Guidance != "" {
		cp.Guidance += " " + note
	} else {
		cp.Guidance = note
	}
	return cp
}
