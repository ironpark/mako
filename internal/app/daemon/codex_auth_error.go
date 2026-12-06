package daemon

import (
	"encoding/json"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// observeCodexAuthNotification watches codex app-server notifications for
// structured provider authentication failures and subsequent recoveries on the
// active top-level thread. Runs after handleCodexNotification has updated
// bridge thread binding and turn status.
func (d *Daemon) observeCodexAuthNotification(s *session.Session, b *codexBridge, n codex.Notification, epoch uint64) {
	if s == nil || b == nil || !b.isCurrentEpoch(epoch) {
		return
	}
	switch n.Method {
	case "error":
		var p codex.ErrorNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() || p.WillRetry {
			return
		}
		if authErr := codex.ClassifyTurnError(p.Error); authErr != nil {
			s.ReportAuthError(authErr, b.seqFor(n.EmittedAtMs))
		}

	case "turn/completed":
		var p codex.TurnCompletedErrorNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() {
			return
		}
		if p.Turn.Status == "completed" {
			s.ClearAuthError(b.seqFor(n.EmittedAtMs))
			return
		}
		if p.Turn.Status == "failed" && p.Turn.Error != nil {
			if authErr := codex.ClassifyTurnError(*p.Turn.Error); authErr != nil {
				s.ReportAuthError(authErr, b.seqFor(n.EmittedAtMs))
			}
		}

	case "turn/started":
		var p codex.TurnNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() {
			return
		}
		s.ClearAuthError(b.seqFor(n.EmittedAtMs))

	case "thread/started":
		var p codex.ThreadStartedNotification
		if json.Unmarshal(n.Params, &p) != nil || p.Thread.ID == "" || p.Thread.Ephemeral || p.Thread.IsSubagent() {
			return
		}
		if p.Thread.ID == b.threadID() {
			s.ClearAuthError(b.seqFor(n.EmittedAtMs))
		}

	case "account/login/completed":
		var p codex.AccountLoginCompletedNotification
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
