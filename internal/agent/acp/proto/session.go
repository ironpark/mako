package proto

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"

	"github.com/ironpark/mako/internal/agent"
)

// Capabilities summarizes the version-neutral session, prompt, and auth
// capabilities advertised by an ACP agent during initialize.
type Capabilities struct {
	CanResume              bool
	CanLoad                bool
	SupportsResume         bool
	SupportsFork           bool
	SupportsClose          bool
	SupportsDelete         bool
	SupportsList           bool
	SupportsOptions        bool
	SupportsAdditionalDirs bool
	SupportsPromptImage    bool
	SupportsPromptEmbedded bool
	HasAuthMethods         bool
}

// V1Capabilities extracts version-neutral capabilities from an ACP v1
// InitializeResponse.
func V1Capabilities(init *acp1.InitializeResponse) Capabilities {
	if init == nil {
		return Capabilities{}
	}
	caps := init.GetAgentCapabilities()
	sessCaps := caps.GetSessionCapabilities()
	promptCaps := caps.GetPromptCapabilities()
	canResume := sessCaps.GetResume() != nil
	canLoad := caps.GetLoadSession()
	return Capabilities{
		CanResume:              canResume,
		CanLoad:                canLoad,
		SupportsResume:         canResume || canLoad,
		SupportsFork:           sessCaps.GetFork() != nil,
		SupportsClose:          sessCaps.GetClose() != nil,
		SupportsDelete:         sessCaps.GetDelete() != nil,
		SupportsList:           sessCaps.GetList() != nil,
		SupportsOptions:        sessCaps.GetOptions() != nil,
		SupportsAdditionalDirs: sessCaps.GetAdditionalDirectories() != nil,
		SupportsPromptImage:    promptCaps != nil && promptCaps.GetImage(),
		SupportsPromptEmbedded: promptCaps != nil && promptCaps.GetEmbeddedContext(),
		HasAuthMethods:         len(init.AuthMethods) > 0,
	}
}

// V2Capabilities extracts version-neutral capabilities from an ACP v2
// InitializeResponse.
func V2Capabilities(init *acp2.InitializeResponse) Capabilities {
	if init == nil {
		return Capabilities{}
	}
	sessCaps := init.GetCapabilities().GetSession()
	promptCaps := sessCaps.GetPrompt()
	hasSession := sessCaps != nil
	return Capabilities{
		CanResume:              hasSession,
		SupportsResume:         hasSession,
		SupportsFork:           sessCaps.GetFork() != nil,
		SupportsClose:          hasSession,
		SupportsDelete:         sessCaps.GetDelete() != nil,
		SupportsList:           hasSession,
		SupportsOptions:        sessCaps.GetOptions() != nil,
		SupportsAdditionalDirs: sessCaps.GetAdditionalDirectories() != nil,
		SupportsPromptImage:    promptCaps != nil && promptCaps.GetImage() != nil,
		SupportsPromptEmbedded: promptCaps != nil && promptCaps.GetEmbeddedContext() != nil,
		HasAuthMethods:         len(init.AuthMethods) > 0,
	}
}

// SessionCapabilities returns the negotiated agent's Capabilities.
func SessionCapabilities(ra *router.Agent) Capabilities {
	if ra == nil {
		return Capabilities{}
	}
	if ra.V2 != nil {
		return V2Capabilities(ra.V2Init)
	}
	if ra.V1 != nil {
		return V1Capabilities(ra.V1Init)
	}
	return Capabilities{}
}

// Authenticate performs optional ACP v1/v2 authentication when the agent
// advertised auth methods in its initialize response.
func Authenticate(ctx context.Context, ra *router.Agent, methodID string) error {
	if ra == nil {
		return errors.New("acp authenticate: missing agent connection")
	}
	if ra.V2 != nil {
		if len(ra.V2Init.AuthMethods) == 0 {
			return nil
		}
		_, err := ra.V2.Login(ctx, &acp2.LoginAuthRequest{
			MethodID: acp2.AuthMethodID(methodID),
		})
		return err
	}
	if ra.V1 != nil {
		if len(ra.V1Init.AuthMethods) == 0 {
			return nil
		}
		_, err := ra.V1.Authenticate(ctx, &acp1.AuthenticateRequest{
			MethodID: acp1.AuthMethodID(methodID),
		})
		return err
	}
	return errors.New("acp authenticate: missing agent connection")
}

// OpenRequest configures version-neutral session creation or resumption.
type OpenRequest struct {
	AgentName       string
	Cwd             string
	ExtraDirs       []string
	MCPServers      []agent.Server
	ResumeSessionID string
	RequireResume   bool
	// PreferLoad selects session/load over session/resume on ACP v1 when both
	// capabilities are advertised (e.g. reattaching a persisted session).
	PreferLoad bool

	// Lifecycle hooks invoked around RPCs so callers can update session ID
	// filtering and replay flags before incoming replay notifications arrive.
	OnCapabilities func(Capabilities)
	OnBeforeResume func(sessionID string)
	OnAfterResume  func(err error)
	OnBeforeNew    func()
}

// OpenResult carries the normalized state returned by OpenOrResume.
type OpenResult struct {
	SessionID       string
	Capabilities    Capabilities
	LegacyModes     []string
	HasLegacyModes  bool
	CurrentMode     string
	ConfigOptions   []ConfigOption
	Commands        []Command
	HasCommands     bool
	ResumedFallback bool
	ResumeErr       error
}

// OpenOrResume resumes an existing ACP session (falling back to session/new
// when RequireResume is false) or creates a new ACP session across both v1 and
// v2 connections.
func OpenOrResume(ctx context.Context, ra *router.Agent, req OpenRequest) (*OpenResult, error) {
	if ra == nil {
		return nil, errors.New("acp session: missing agent connection")
	}
	if ra.V2 != nil {
		return openOrResumeV2(ctx, ra, req)
	}
	if ra.V1 != nil {
		return openOrResumeV1(ctx, ra, req)
	}
	return nil, errors.New("acp session: missing agent connection")
}

func openOrResumeV1(ctx context.Context, ra *router.Agent, req OpenRequest) (*OpenResult, error) {
	caps := V1Capabilities(ra.V1Init)
	if req.OnCapabilities != nil {
		req.OnCapabilities(caps)
	}

	var addDirs []string
	if caps.SupportsAdditionalDirs && len(req.ExtraDirs) > 0 {
		addDirs = slices.Clone(req.ExtraDirs)
	}
	mcpList := BuildV1MCPServers(req.MCPServers, ra.V1Init.GetAgentCapabilities().GetMCPCapabilities())

	res := &OpenResult{Capabilities: caps}
	if req.ResumeSessionID != "" {
		if caps.SupportsResume {
			if req.OnBeforeResume != nil {
				req.OnBeforeResume(req.ResumeSessionID)
			}
			var (
				modes *acp1.SessionModeState
				opts  []acp1.SessionConfigOption
				err   error
			)
			if caps.CanResume && !(caps.CanLoad && req.PreferLoad) {
				var resp *acp1.ResumeSessionResponse
				resp, err = ra.V1.ResumeSession(ctx, &acp1.ResumeSessionRequest{
					SessionID:             acp1.SessionID(req.ResumeSessionID),
					Cwd:                   req.Cwd,
					AdditionalDirectories: addDirs,
					MCPServers:            mcpList,
				})
				if err == nil && resp != nil {
					modes = resp.Modes
					opts = resp.ConfigOptions
				}
			} else {
				var resp *acp1.LoadSessionResponse
				resp, err = ra.V1.LoadSession(ctx, &acp1.LoadSessionRequest{
					SessionID:             acp1.SessionID(req.ResumeSessionID),
					Cwd:                   req.Cwd,
					AdditionalDirectories: addDirs,
					MCPServers:            mcpList,
				})
				if err == nil && resp != nil {
					modes = resp.Modes
					opts = resp.ConfigOptions
				}
			}
			if req.OnAfterResume != nil {
				req.OnAfterResume(err)
			}
			if err == nil {
				res.SessionID = req.ResumeSessionID
				res.LegacyModes, res.CurrentMode, res.HasLegacyModes = NormalizeV1Modes(modes)
				res.ConfigOptions = NormalizeV1ConfigOptions(opts)
				return res, nil
			}
			if req.RequireResume {
				return nil, fmt.Errorf("acp v1 resume session %q: %w", req.ResumeSessionID, err)
			}
			res.ResumeErr = err
		} else if req.RequireResume {
			return nil, fmt.Errorf("acp v1 agent %q does not support session/resume or session/load", req.AgentName)
		}
		res.ResumedFallback = true
	}

	if req.OnBeforeNew != nil {
		req.OnBeforeNew()
	}
	resp, err := ra.V1.NewSession(ctx, &acp1.NewSessionRequest{
		Cwd:                   req.Cwd,
		AdditionalDirectories: addDirs,
		MCPServers:            mcpList,
	})
	if err != nil {
		return nil, fmt.Errorf("acp v1 session/new: %w", err)
	}
	if resp == nil {
		return nil, errors.New("acp v1 session/new: empty response")
	}
	res.SessionID = string(resp.SessionID)
	res.LegacyModes, res.CurrentMode, res.HasLegacyModes = NormalizeV1Modes(resp.Modes)
	res.ConfigOptions = NormalizeV1ConfigOptions(resp.ConfigOptions)
	return res, nil
}

func openOrResumeV2(ctx context.Context, ra *router.Agent, req OpenRequest) (*OpenResult, error) {
	caps := V2Capabilities(ra.V2Init)
	if req.OnCapabilities != nil {
		req.OnCapabilities(caps)
	}

	var addDirs []acp2.AbsolutePath
	if caps.SupportsAdditionalDirs && len(req.ExtraDirs) > 0 {
		for _, dir := range req.ExtraDirs {
			if filepath.IsAbs(dir) {
				addDirs = append(addDirs, acp2.AbsolutePath(dir))
			}
		}
	}
	mcpList := BuildV2MCPServers(req.MCPServers, ra.V2Init.GetCapabilities().GetSession().GetMCP())

	res := &OpenResult{Capabilities: caps}
	if req.ResumeSessionID != "" {
		if caps.SupportsResume {
			if req.OnBeforeResume != nil {
				req.OnBeforeResume(req.ResumeSessionID)
			}
			resp, err := ra.V2.ResumeSession(ctx, &acp2.ResumeSessionRequest{
				SessionID:             acp2.SessionID(req.ResumeSessionID),
				Cwd:                   acp2.AbsolutePath(req.Cwd),
				AdditionalDirectories: addDirs,
				MCPServers:            mcpList,
			})
			if req.OnAfterResume != nil {
				req.OnAfterResume(err)
			}
			if err == nil {
				res.SessionID = req.ResumeSessionID
				if resp != nil {
					res.ConfigOptions = NormalizeV2ConfigOptions(resp.ConfigOptions)
					res.Commands = NormalizeV2Commands(resp.AvailableCommands)
					res.HasCommands = true
				}
				return res, nil
			}
			if req.RequireResume {
				return nil, fmt.Errorf("acp v2 resume session %q: %w", req.ResumeSessionID, err)
			}
			res.ResumeErr = err
		} else if req.RequireResume {
			return nil, fmt.Errorf("acp v2 agent %q does not support session/resume", req.AgentName)
		}
		res.ResumedFallback = true
	}

	if req.OnBeforeNew != nil {
		req.OnBeforeNew()
	}
	resp, err := ra.V2.NewSession(ctx, &acp2.NewSessionRequest{
		Cwd:                   acp2.AbsolutePath(req.Cwd),
		AdditionalDirectories: addDirs,
		MCPServers:            mcpList,
	})
	if err != nil {
		return nil, fmt.Errorf("acp v2 session/new: %w", err)
	}
	if resp == nil {
		return nil, errors.New("acp v2 session/new: empty response")
	}
	res.SessionID = string(resp.SessionID)
	res.ConfigOptions = NormalizeV2ConfigOptions(resp.ConfigOptions)
	res.Commands = NormalizeV2Commands(resp.AvailableCommands)
	res.HasCommands = true
	return res, nil
}

// SetConfigOption updates a dynamic session config option on either v1 or v2
// and returns the normalized updated config options reported by the agent.
func SetConfigOption(ctx context.Context, ra *router.Agent, sessionID, configID, value string) ([]ConfigOption, error) {
	if ra == nil {
		return nil, errors.New("acp set_config_option: missing agent connection")
	}
	if ra.V2 != nil {
		req := acp2.NewSetSessionConfigOptionRequest(acp2.SetSessionConfigOptionRequestID{
			SessionID: acp2.SessionID(sessionID),
			ConfigID:  acp2.SessionConfigID(configID),
			Value:     acp2.SessionConfigValueID(value),
		})
		resp, err := ra.V2.SetSessionConfigOption(ctx, &req)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			return nil, nil
		}
		return NormalizeV2ConfigOptions(resp.ConfigOptions), nil
	}
	if ra.V1 != nil {
		req := acp1.NewSetSessionConfigOptionRequest(acp1.SetSessionConfigOptionRequestUntagged{
			SessionID: acp1.SessionID(sessionID),
			ConfigID:  acp1.SessionConfigID(configID),
			Value:     acp1.SessionConfigValueID(value),
		})
		resp, err := ra.V1.SetSessionConfigOption(ctx, &req)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			return nil, nil
		}
		return NormalizeV1ConfigOptions(resp.ConfigOptions), nil
	}
	return nil, errors.New("acp set_config_option: missing agent connection")
}

// SetLegacyMode sends an ACP v1 session/set_mode RPC.
func SetLegacyMode(ctx context.Context, ra *router.Agent, sessionID, mode string) error {
	if ra == nil || ra.V1 == nil {
		return errors.New("acp set_mode: requires ACP v1 connection")
	}
	_, err := ra.V1.SetSessionMode(ctx, &acp1.SetSessionModeRequest{
		SessionID: acp1.SessionID(sessionID),
		ModeID:    acp1.SessionModeID(mode),
	})
	return err
}

// ForkSession forks the active session on either v1 or v2, optionally closing
// the newly created forked session handle on the live connection.
func ForkSession(ctx context.Context, ra *router.Agent, sessionID, cwd string, closeForked bool, closeGrace time.Duration) (string, error) {
	if ra == nil {
		return "", errors.New("acp fork: missing agent connection")
	}
	if ra.V2 != nil {
		resp, err := ra.V2.ForkSession(ctx, &acp2.ForkSessionRequest{
			SessionID: acp2.SessionID(sessionID),
			Cwd:       acp2.AbsolutePath(cwd),
		})
		if err != nil {
			return "", err
		}
		if resp == nil {
			return "", errors.New("acp v2 session/fork: empty response")
		}
		if closeForked && resp.SessionID != "" {
			closeCtx, cancel := context.WithTimeout(ctx, closeGrace)
			_, _ = ra.V2.CloseSession(closeCtx, &acp2.CloseSessionRequest{SessionID: resp.SessionID})
			cancel()
		}
		return string(resp.SessionID), nil
	}
	if ra.V1 != nil {
		resp, err := ra.V1.ForkSession(ctx, &acp1.ForkSessionRequest{
			SessionID: acp1.SessionID(sessionID),
			Cwd:       cwd,
		})
		if err != nil {
			return "", err
		}
		if resp == nil {
			return "", errors.New("acp v1 session/fork: empty response")
		}
		if closeForked && resp.SessionID != "" {
			closeCtx, cancel := context.WithTimeout(ctx, closeGrace)
			_, _ = ra.V1.CloseSession(closeCtx, &acp1.CloseSessionRequest{SessionID: resp.SessionID})
			cancel()
		}
		return string(resp.SessionID), nil
	}
	return "", errors.New("acp fork: missing agent connection")
}

// DeleteSession sends session/delete on either v1 or v2.
func DeleteSession(ctx context.Context, ra *router.Agent, sessionID string) error {
	if ra == nil || sessionID == "" {
		return nil
	}
	if ra.V2 != nil {
		_, err := ra.V2.DeleteSession(ctx, &acp2.DeleteSessionRequest{
			SessionID: acp2.SessionID(sessionID),
		})
		return err
	}
	if ra.V1 != nil {
		_, err := ra.V1.DeleteSession(ctx, &acp1.DeleteSessionRequest{
			SessionID: acp1.SessionID(sessionID),
		})
		return err
	}
	return nil
}

// CloseSession sends session/close on either v2 or v1 (via v1Sess when provided).
func CloseSession(ctx context.Context, ra *router.Agent, v1Sess *acp1.ClientSession, sessionID string) error {
	if ra == nil || sessionID == "" {
		return nil
	}
	if ra.V2 != nil {
		_, err := ra.V2.CloseSession(ctx, &acp2.CloseSessionRequest{
			SessionID: acp2.SessionID(sessionID),
		})
		return err
	}
	if v1Sess != nil {
		return v1Sess.Close(ctx)
	}
	if ra.V1 != nil {
		_, err := ra.V1.CloseSession(ctx, &acp1.CloseSessionRequest{
			SessionID: acp1.SessionID(sessionID),
		})
		return err
	}
	return nil
}

// CancelSession sends a session/cancel notification on v2 or cancels v1Sess.
func CancelSession(ctx context.Context, ra *router.Agent, v1Sess *acp1.ClientSession, sessionID string) error {
	if ra != nil && ra.V2 != nil {
		return ra.V2.CancelSession(ctx, &acp2.CancelSessionNotification{
			SessionID: acp2.SessionID(sessionID),
		})
	}
	if v1Sess != nil {
		return v1Sess.Cancel(ctx)
	}
	return nil
}

// OptionsResult carries normalized config options and optional legacy modes
// returned by a sessionless session/options probe.
type OptionsResult struct {
	LegacyModes    []string
	HasLegacyModes bool
	CurrentMode    string
	ConfigOptions  []ConfigOption
}

// ProbeSessionOptions calls session/options on v1 or v2 when advertised.
// Returns supported=false when the agent does not advertise session/options.
func ProbeSessionOptions(ctx context.Context, ra *router.Agent, cwd string) (bool, *OptionsResult, error) {
	if ra == nil {
		return false, nil, nil
	}
	if ra.V2 != nil {
		if !V2Capabilities(ra.V2Init).SupportsOptions {
			return false, nil, nil
		}
		resp, err := ra.V2.GetSessionOptions(ctx, &acp2.SessionOptionsRequest{
			Cwd: acp2.AbsolutePath(cwd),
		})
		if err != nil {
			return true, nil, err
		}
		res := &OptionsResult{}
		if resp != nil {
			res.ConfigOptions = NormalizeV2ConfigOptions(resp.ConfigOptions)
		}
		return true, res, nil
	}
	if ra.V1 != nil {
		if !V1Capabilities(ra.V1Init).SupportsOptions {
			return false, nil, nil
		}
		resp, err := ra.V1.GetSessionOptions(ctx, &acp1.SessionOptionsRequest{
			Cwd: cwd,
		})
		if err != nil {
			return true, nil, err
		}
		res := &OptionsResult{}
		if resp != nil {
			res.LegacyModes, res.CurrentMode, res.HasLegacyModes = NormalizeV1Modes(resp.Modes)
			res.ConfigOptions = NormalizeV1ConfigOptions(resp.ConfigOptions)
		}
		return true, res, nil
	}
	return false, nil, nil
}

// ErrListSessionsUnsupported is returned by ListSessions when the connected
// ACP agent did not advertise session/list support during initialize.
var ErrListSessionsUnsupported = errors.New("acp agent does not advertise session/list")

const (
	maxListSessionPages = 32
	maxListSessions     = 1000
)

// ExternalSession carries normalized metadata for one session returned by
// ACP session/list.
type ExternalSession struct {
	SessionID             string
	Cwd                   string
	AdditionalDirectories []string
	Title                 string
	UpdatedAt             time.Time
	RawUpdatedAt          string
	Archived              bool
}

type rawListedSession struct {
	id       string
	cwd      string
	addDirs  []string
	title    string
	rawTS    string
	archived bool
}

// ListSessions queries an initialized ACP v1 or v2 agent via session/list,
// following nextCursor pagination up to a safe bound. When cwd is non-empty,
// it is resolved to a clean absolute path and passed as the session/list cwd
// filter.
func ListSessions(ctx context.Context, ra *router.Agent, cwd string) ([]ExternalSession, error) {
	if ra == nil || (ra.V1 == nil && ra.V2 == nil) {
		return nil, errors.New("acp session/list: missing agent connection")
	}
	if !SessionCapabilities(ra).SupportsList {
		return nil, ErrListSessionsUnsupported
	}

	var cleanCwd string
	if trimmed := strings.TrimSpace(cwd); trimmed != "" {
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return nil, fmt.Errorf("acp session/list cwd: %w", err)
		}
		cleanCwd = filepath.Clean(abs)
	}

	fetchPage := func(cursor *string) ([]rawListedSession, *string, error) {
		if ra.V2 != nil {
			req := &acp2.ListSessionsRequest{}
			if cleanCwd != "" {
				c := acp2.AbsolutePath(cleanCwd)
				req.Cwd = &c
			}
			if cursor != nil {
				cur := acp2.SessionListCursor(*cursor)
				req.Cursor = &cur
			}
			resp, err := ra.V2.ListSessions(ctx, req)
			if err != nil {
				return nil, nil, fmt.Errorf("acp v2 session/list: %w", err)
			}
			if resp == nil {
				return nil, nil, nil
			}
			items := make([]rawListedSession, 0, len(resp.Sessions))
			for _, s := range resp.Sessions {
				var dirs []string
				if len(s.AdditionalDirectories) > 0 {
					dirs = make([]string, 0, len(s.AdditionalDirectories))
					for _, d := range s.AdditionalDirectories {
						if ds := strings.TrimSpace(string(d)); ds != "" {
							dirs = append(dirs, ds)
						}
					}
				}
				items = append(items, rawListedSession{
					id:       string(s.SessionID),
					cwd:      string(s.Cwd),
					addDirs:  dirs,
					title:    s.GetTitle(),
					rawTS:    s.GetUpdatedAt(),
					archived: s.GetArchived(),
				})
			}
			var next *string
			if resp.NextCursor != nil {
				v := string(*resp.NextCursor)
				next = &v
			}
			return items, next, nil
		}

		req := &acp1.ListSessionsRequest{}
		if cleanCwd != "" {
			c := cleanCwd
			req.Cwd = &c
		}
		if cursor != nil {
			cur := *cursor
			req.Cursor = &cur
		}
		resp, err := ra.V1.ListSessions(ctx, req)
		if err != nil {
			return nil, nil, fmt.Errorf("acp v1 session/list: %w", err)
		}
		if resp == nil {
			return nil, nil, nil
		}
		items := make([]rawListedSession, 0, len(resp.Sessions))
		for _, s := range resp.Sessions {
			var dirs []string
			if len(s.AdditionalDirectories) > 0 {
				dirs = make([]string, 0, len(s.AdditionalDirectories))
				for _, d := range s.AdditionalDirectories {
					if ds := strings.TrimSpace(d); ds != "" {
						dirs = append(dirs, ds)
					}
				}
			}
			items = append(items, rawListedSession{
				id:       string(s.SessionID),
				cwd:      s.Cwd,
				addDirs:  dirs,
				title:    s.GetTitle(),
				rawTS:    s.GetUpdatedAt(),
				archived: s.GetArchived(),
			})
		}
		return items, resp.NextCursor, nil
	}

	var (
		out         []ExternalSession
		cursor      *string
		seenCursors = map[string]bool{}
		seenIDs     = map[string]bool{}
	)
	for range maxListSessionPages {
		items, nextCursor, err := fetchPage(cursor)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			id := strings.TrimSpace(item.id)
			if id == "" || seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			rawTS := strings.TrimSpace(item.rawTS)
			out = append(out, ExternalSession{
				SessionID:             id,
				Cwd:                   strings.TrimSpace(item.cwd),
				AdditionalDirectories: item.addDirs,
				Title:                 strings.TrimSpace(item.title),
				UpdatedAt:             parseACPTime(rawTS),
				RawUpdatedAt:          rawTS,
				Archived:              item.archived,
			})
			if len(out) >= maxListSessions {
				return out, nil
			}
		}
		if nextCursor == nil {
			break
		}
		next := *nextCursor
		if seenCursors[next] {
			break
		}
		seenCursors[next] = true
		cursor = &next
	}
	return out, nil
}

func parseACPTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// RunOneShotPrompt executes a single text prompt turn on v2 or v1 and returns
// the concatenated assistant response text.
func RunOneShotPrompt(ctx context.Context, ra *router.Agent, v1Sess *acp1.ClientSession, sessionID, promptText string) (string, error) {
	if ra == nil {
		return "", errors.New("acp one-shot: missing agent connection")
	}
	if ra.V2 != nil {
		v2Sess := ra.V2.Session(acp2.SessionID(sessionID))
		turn := v2Sess.UntilIdle(ctx)
		if _, err := v2Sess.Prompt(ctx, acp2.TextBlock(promptText)); err != nil {
			return "", err
		}
		text, _, err := turn.Text()
		return text, err
	}
	if v1Sess == nil && ra.V1 != nil {
		v1Sess = ra.V1.Session(acp1.SessionID(sessionID))
	}
	if v1Sess == nil {
		return "", errors.New("acp one-shot: missing v1 session")
	}
	turn, err := v1Sess.Prompt(ctx, acp1.TextBlock(promptText))
	if err != nil {
		return "", err
	}
	text, _, err := turn.Text()
	return text, err
}
