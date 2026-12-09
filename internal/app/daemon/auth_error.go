package daemon

import (
	"maps"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

// Agent sign-in failure helpers shared by every agent protocol.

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
