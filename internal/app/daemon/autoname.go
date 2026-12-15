package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const toolRenameSession = "rename_session"

type renameSessionArgs struct {
	Name string `json:"name" jsonschema:"Concise single-line session name summarizing the task you are working on (for example, 'Fix OAuth token refresh race')."`
}

type renameSessionResult struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	Renamed   bool   `json:"renamed"`
	Reason    string `json:"reason,omitempty"`
}

// sessionAutoNameEnabled reports whether opt-in automatic session naming is
// active for session id via node config (auto_name_sessions) or per-session
// launch option (OpenSession.auto_name).
func (d *Daemon) sessionAutoNameEnabled(id string) bool {
	if d.autoNameSessions() {
		return true
	}
	if id == "" {
		return false
	}
	if rec, ok := d.storeSessions().Get(id); ok && rec.Def.Request.GetAutoName() {
		return true
	}
	if run, ok := d.storeSessions().Run(id); ok && run != nil && run.Persist().Launch.Request.GetAutoName() {
		return true
	}
	return false
}

// sessionHasCustomUserName reports whether session id already carries an
// explicit user-assigned (or user-cleared) name that automatic or agent naming
// must not overwrite.
func (d *Daemon) sessionHasCustomUserName(id string) bool {
	if id == "" {
		return false
	}
	if rec, ok := d.storeSessions().Get(id); ok {
		if rec.Meta.UserNamed || (rec.Meta.Name != "" && !rec.Meta.AutoNamed) {
			return true
		}
	}
	return false
}

// maybeAutoNameSession assigns a clean, concise session name when opt-in auto
// naming is active for s and s has no explicit user-chosen name. It derives an
// immediate deterministic fallback via protocol.CleanTitle and optionally
// refines it asynchronously via text_model when configured.
func (d *Daemon) maybeAutoNameSession(ctx context.Context, s *session.Session, explicitName, rawPrompt string) {
	if s == nil || strings.TrimSpace(explicitName) != "" || s.Agent() == agentspec.ShellName {
		return
	}
	d.autoNameSessionWithPrompt(ctx, s, rawPrompt)
}

// maybeAutoNameSessionFromPrompt runs opt-in automatic session naming when an
// interactive turn prompt arrives (via Mako composer/Send or an agent's
// UserPromptSubmit hook, including external agent hooks inside a shell session).
func (d *Daemon) maybeAutoNameSessionFromPrompt(ctx context.Context, s *session.Session, rawPrompt string) {
	if s == nil {
		return
	}
	d.autoNameSessionWithPrompt(ctx, s, rawPrompt)
}

func (d *Daemon) autoNameSessionWithPrompt(ctx context.Context, s *session.Session, rawPrompt string) {
	sessionID := s.ID()
	if sessionID == "" || !d.sessionAutoNameEnabled(sessionID) {
		return
	}
	fallback := protocol.CleanTitle(rawPrompt)
	if fallback == "" {
		return
	}
	fallback = textgen.ClipUTF8(fallback, maxSessionName)
	if !d.setAutoSessionNameIfAllowed(sessionID, fallback, "") {
		return
	}

	// Optionally refine the deterministic title asynchronously with the local
	// lightweight text_model when configured (never spending local API keys for
	// peer-originated or routine launches).
	if ctx != nil && (peerOf(ctx) != "" || hopsOf(ctx) > 0 || isRoutineSession(ctx)) {
		return
	}
	if !isRawUserPrompt(rawPrompt) {
		return
	}
	cfg, ok := d.activeTextModel()
	if !ok || !cfg.Tasks.SessionTitleEnabled() {
		return
	}
	clippedPrompt := textgen.ClipUTF8(rawPrompt, textgen.MaxPromptClipBytes)
	if clippedPrompt == "" {
		return
	}
	sem := d.textGenSemaphore()
	select {
	case sem <- struct{}{}:
	default:
		return
	}
	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	deadline := time.Now().Add(textgen.TimeoutSessionTitle)
	go func() {
		defer func() { <-sem }()
		if baseCtx.Err() != nil {
			return
		}
		curCfg, ok := d.activeTextModel()
		if !ok || !curCfg.Tasks.SessionTitleEnabled() {
			return
		}
		if d.sessionHasCustomUserName(sessionID) {
			return
		}
		genCtx, cancel := context.WithDeadline(baseCtx, deadline)
		defer cancel()
		if genCtx.Err() != nil {
			return
		}
		title, err := d.textGenClient().GenerateSessionTitle(genCtx, curCfg, clippedPrompt)
		if err != nil {
			if d.log != nil {
				d.log.Debug("text_model auto session name refinement skipped", "session", sessionID, "err", err)
			}
			return
		}
		if len(title) > maxSessionName {
			title = protocol.CleanTitle(title)
		}
		d.setAutoSessionNameIfAllowed(sessionID, title, fallback)
	}()
}

// setAutoSessionNameIfAllowed atomically sets session id's Name to name as an
// auto-assigned name. When expectedPrevAuto == "", it applies only if the
// session currently has no name and was never explicitly named/cleared by the
// user. When expectedPrevAuto != "", it upgrades only if the session is still
// empty or still carries expectedPrevAuto as an auto-assigned name.
func (d *Daemon) setAutoSessionNameIfAllowed(id, name, expectedPrevAuto string) bool {
	name = strings.Join(strings.Fields(protocol.PrintableLine(name)), " ")
	if id == "" || name == "" || len(name) > maxSessionName {
		return false
	}
	_, hasRec := d.storeSessions().Get(id)
	s, live := d.sessions.get(id)
	if !hasRec && !live {
		return false
	}
	if hasRec {
		changed := d.storeSessions().SetTitles(id, func(m *sessionstore.Meta) bool {
			if m.UserNamed {
				return false
			}
			if expectedPrevAuto == "" {
				if m.Name != "" {
					return false
				}
			} else {
				if m.Name != "" && (!m.AutoNamed || m.Name != expectedPrevAuto) {
					return false
				}
			}
			if m.Name == name && m.AutoNamed {
				return false
			}
			m.Name = name
			m.AutoNamed = true
			return true
		})
		if !changed {
			return false
		}
	} else if live {
		cur := s.Info().GetName()
		if expectedPrevAuto == "" {
			if cur != "" {
				return false
			}
		} else if cur != "" && cur != expectedPrevAuto {
			return false
		}
	}
	if live {
		s.SetName(name)
	}
	d.changes.fire(true, false)
	d.pokeStatus()
	return true
}

// renameOwnSessionFromAgent handles the built-in mako MCP server's
// rename_session tool, allowing a session's agent to name (or refine an
// auto-generated name for) its own session without overwriting user-chosen names.
func (d *Daemon) renameOwnSessionFromAgent(peer *agentPeer, rawName string) (renameSessionResult, error) {
	if _, err := d.projectCaller(peer); err != nil {
		return renameSessionResult{}, err
	}
	if !d.sessionAutoNameEnabled(peer.id) {
		return renameSessionResult{}, errors.New("automatic session naming is off for this session")
	}
	clean := strings.Join(strings.Fields(protocol.PrintableLine(rawName)), " ")
	clean = strings.Trim(clean, "\"'`")
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return renameSessionResult{}, errors.New("name must not be empty")
	}
	if len(clean) > maxSessionName {
		return renameSessionResult{}, fmt.Errorf("a session name is at most %d bytes", maxSessionName)
	}

	id := peer.id
	rec, hasRec := d.storeSessions().Get(id)
	s, live := d.sessions.get(id)
	if !hasRec && !live {
		return renameSessionResult{}, fmt.Errorf("unknown session %q", id)
	}

	if hasRec {
		if rec.Meta.UserNamed || (rec.Meta.Name != "" && !rec.Meta.AutoNamed) {
			return renameSessionResult{
				SessionID: id,
				Name:      rec.Meta.Name,
				Renamed:   false,
				Reason:    "session already has a user-assigned name",
			}, nil
		}
		blocked := false
		currentName := rec.Meta.Name
		alreadySame := false
		changed := d.storeSessions().SetTitles(id, func(m *sessionstore.Meta) bool {
			if m.UserNamed || (m.Name != "" && !m.AutoNamed) {
				blocked = true
				currentName = m.Name
				return false
			}
			if m.Name == clean && m.AutoNamed {
				alreadySame = true
				currentName = m.Name
				return false
			}
			m.Name = clean
			m.AutoNamed = true
			currentName = clean
			return true
		})
		if blocked {
			return renameSessionResult{
				SessionID: id,
				Name:      currentName,
				Renamed:   false,
				Reason:    "session already has a user-assigned name",
			}, nil
		}
		if alreadySame {
			if live && s.Info().GetName() != clean {
				s.SetName(clean)
			}
			return renameSessionResult{
				SessionID: id,
				Name:      clean,
				Renamed:   false,
			}, nil
		}
		if !changed && !live {
			return renameSessionResult{}, fmt.Errorf("unknown session %q", id)
		}
	} else if live {
		if cur := s.Info().GetName(); cur != "" {
			return renameSessionResult{
				SessionID: id,
				Name:      cur,
				Renamed:   false,
				Reason:    "session already has a user-assigned name",
			}, nil
		}
	}

	if live {
		s.SetName(clean)
	}
	d.changes.fire(true, false)
	d.pokeStatus()
	return renameSessionResult{
		SessionID: id,
		Name:      clean,
		Renamed:   true,
	}, nil
}
