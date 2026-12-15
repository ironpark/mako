package proto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"
)

func TestVersionCacheAndNegotiate(t *testing.T) {
	t.Parallel()

	if BinaryCacheKey(nil) != "" || BinaryCacheKey([]string{""}) != "" {
		t.Fatal("empty command should yield empty cache key")
	}
	k1 := BinaryCacheKey([]string{os.Args[0], "agent-a"})
	k2 := BinaryCacheKey([]string{os.Args[0], "agent-b"})
	if k1 == "" || k2 == "" || k1 == k2 {
		t.Fatalf("expected distinct non-empty cache keys, got %q and %q", k1, k2)
	}

	cache := &VersionCache{}
	cmd := []string{os.Args[0], "wrapper-test"}

	// 1. Cold auto negotiation caches v1.
	var seenModes []string
	raV1 := &router.Agent{V1: &acp1.RemoteAgent{}}
	raV2 := &router.Agent{V2: &acp2.RemoteAgent{}}
	ra, ver, err := cache.Negotiate(VersionAuto, cmd, func(mode string) (*router.Agent, error) {
		seenModes = append(seenModes, mode)
		return raV1, nil
	})
	if err != nil || ra != raV1 || ver != Version1 {
		t.Fatalf("cold negotiate = (%v, %q, %v)", ra, ver, err)
	}
	if !slices.Equal(seenModes, []string{VersionAuto}) {
		t.Fatalf("seenModes = %v, want [auto]", seenModes)
	}

	// 2. Warm auto negotiation skips v2 probe by passing cached "v1".
	seenModes = nil
	_, ver, err = cache.Negotiate(VersionAuto, cmd, func(mode string) (*router.Agent, error) {
		seenModes = append(seenModes, mode)
		return raV1, nil
	})
	if err != nil || ver != Version1 || !slices.Equal(seenModes, []string{Version1}) {
		t.Fatalf("warm negotiate = (ver=%q, err=%v, modes=%v)", ver, err, seenModes)
	}

	// 3. Cached version failure invalidates cache and retries full auto -> upgrades to v2.
	seenModes = nil
	_, ver, err = cache.Negotiate(VersionAuto, cmd, func(mode string) (*router.Agent, error) {
		seenModes = append(seenModes, mode)
		if mode == Version1 {
			return nil, errors.New("v1 rejected after upgrade")
		}
		return raV2, nil
	})
	if err != nil || ver != Version2 || !slices.Equal(seenModes, []string{Version1, VersionAuto}) {
		t.Fatalf("stale cache recovery = (ver=%q, err=%v, modes=%v)", ver, err, seenModes)
	}
	if cached, ok := cache.Load(BinaryCacheKey(cmd)); !ok || cached != Version2 {
		t.Fatalf("cache after upgrade = (%q, %v), want (v2, true)", cached, ok)
	}

	// 4. Explicit Version1 bypasses cache.
	seenModes = nil
	_, ver, err = cache.Negotiate(Version1, cmd, func(mode string) (*router.Agent, error) {
		seenModes = append(seenModes, mode)
		return raV1, nil
	})
	if err != nil || ver != Version1 || !slices.Equal(seenModes, []string{Version1}) {
		t.Fatalf("explicit v1 = (ver=%q, err=%v, modes=%v)", ver, err, seenModes)
	}

	// 5. Auth error detection.
	authErr := fmt.Errorf("wrapped: %w", acpgo.AuthRequired("sign in"))
	if msg, ok := IsAuthRequiredError(authErr); !ok || !strings.Contains(msg, "sign in") {
		t.Fatalf("IsAuthRequiredError = (%q, %v), want sign in / true", msg, ok)
	}
	if _, ok := IsAuthRequiredError(errors.New("plain")); ok {
		t.Fatal("IsAuthRequiredError(plain) should be false")
	}

	// 6. Init requests.
	init1 := BuildV1InitRequest("mako", "1.0", true, true)
	if init1.ClientInfo.Name != "mako" || init1.ClientCapabilities.FS == nil || init1.ClientCapabilities.Terminal == nil {
		t.Fatalf("BuildV1InitRequest(true,true) = %#v", init1)
	}
	init1Off := BuildV1InitRequest("", "", false, false)
	if init1Off.ClientInfo.Name != "mako" || init1Off.ClientInfo.Version != "dev" || init1Off.ClientCapabilities.FS != nil || init1Off.ClientCapabilities.Terminal != nil {
		t.Fatalf("BuildV1InitRequest(false,false) = %#v", init1Off)
	}
	init2 := BuildV2InitRequest("mako", "2.0")
	if init2.Info.Name != "mako" || init2.Info.Version != "2.0" || init2.Capabilities.Session.PromptSuggestions == nil {
		t.Fatalf("BuildV2InitRequest = %#v", init2)
	}
}

func TestNegotiateStrictV1FallbackGuards(t *testing.T) {
	t.Parallel()

	raV1 := &router.Agent{V1: &acp1.RemoteAgent{}}
	raV2 := &router.Agent{V2: &acp2.RemoteAgent{}}

	t.Run("non_compat_errors_never_trigger_v1_fallback", func(t *testing.T) {
		nonFallbackErrors := []struct {
			name string
			err  error
		}{
			{"auth_required_-32000", acpgo.AuthRequired("login required")},
			{"method_not_found_-32601", &acpgo.RequestError{Code: acpgo.ErrorCodeMethodNotFound, Message: "Method not found"}},
			{"request_cancelled_-32800", &acpgo.RequestError{Code: acpgo.ErrorCodeRequestCancelled, Message: "Request cancelled"}},
			{"transient_internal_-32603", &acpgo.RequestError{Code: acpgo.ErrorCodeInternalError, Message: "internal server error: upstream timeout"}},
			{"no_common_version", fmt.Errorf("%w: agent supports [3]", router.ErrNoCommonVersion)},
			{"v1_already_attempted", MarkV1Attempted(acpgo.InvalidParams("v1 rejected params"))},
			{"context_canceled", context.Canceled},
		}

		for _, tc := range nonFallbackErrors {
			cache := &VersionCache{}
			cmd := []string{os.Args[0], "no-fallback-" + tc.name}
			var modes []string
			_, _, err := cache.Negotiate(VersionAuto, cmd, func(mode string) (*router.Agent, error) {
				modes = append(modes, mode)
				return nil, tc.err
			})
			if err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
			if !slices.Equal(modes, []string{VersionAuto}) {
				t.Fatalf("%s: modes = %v, want single [auto] attempt without strict-v1 respawn", tc.name, modes)
			}
			if cached, ok := cache.Load(BinaryCacheKey(cmd)); ok {
				t.Fatalf("%s: unexpected cached version %q on error", tc.name, cached)
			}
		}
	})

	t.Run("cached_v2_auth_or_cancel_does_not_respawn_4x_or_downgrade", func(t *testing.T) {
		cache := &VersionCache{}
		cmd := []string{os.Args[0], "cached-v2-agent"}
		key := BinaryCacheKey(cmd)
		cache.Store(key, Version2)

		for _, failErr := range []error{
			acpgo.AuthRequired("token expired"),
			&acpgo.RequestError{Code: acpgo.ErrorCodeRequestCancelled, Message: "cancelled"},
			context.DeadlineExceeded,
		} {
			var modes []string
			_, _, err := cache.Negotiate(VersionAuto, cmd, func(mode string) (*router.Agent, error) {
				modes = append(modes, mode)
				return nil, failErr
			})
			if !errors.Is(err, failErr) {
				t.Fatalf("err = %v, want %v", err, failErr)
			}
			if !slices.Equal(modes, []string{Version2}) {
				t.Fatalf("modes = %v, want single [v2] attempt for %v", modes, failErr)
			}
		}

		// A transient -32603 on cold start must NOT downgrade a v2 agent to v1.
		transientCache := &VersionCache{}
		transientCmd := []string{os.Args[0], "transient-v2-agent"}
		transientFailedOnce := false
		var modes []string
		_, _, err := transientCache.Negotiate(VersionAuto, transientCmd, func(mode string) (*router.Agent, error) {
			modes = append(modes, mode)
			if !transientFailedOnce {
				transientFailedOnce = true
				return nil, &acpgo.RequestError{Code: acpgo.ErrorCodeInternalError, Message: "temporary service unavailable"}
			}
			return raV1, nil
		})
		if err == nil || !slices.Equal(modes, []string{VersionAuto}) {
			t.Fatalf("transient v2 error should fail once without falling back to v1: err=%v modes=%v", err, modes)
		}
		// Next launch succeeds on v2 and caches v2.
		_, ver, err := transientCache.Negotiate(VersionAuto, transientCmd, func(mode string) (*router.Agent, error) {
			return raV2, nil
		})
		if err != nil || ver != Version2 {
			t.Fatalf("recovery negotiate = (%q, %v), want v2", ver, err)
		}
	})

	t.Run("v2_schema_or_version_rejection_falls_back_to_v1_and_surfaces_v1_error", func(t *testing.T) {
		schemaErrors := []error{
			&acpgo.RequestError{Code: acpgo.ErrorCodeUnsupportedProtocolVersion, Message: "protocolVersion 2 unsupported"},
			&acpgo.RequestError{Code: acpgo.ErrorCodeInternalError, Message: "missing field `clientCapabilities` at line 1 column 42"},
			&acpgo.RequestError{Code: acpgo.ErrorCodeParseError, Message: "failed to deserialize initialize schema"},
		}
		for i, v2Err := range schemaErrors {
			cache := &VersionCache{}
			cmd := []string{os.Args[0], fmt.Sprintf("strict-v1-ok-%d", i)}
			var modes []string
			ra, ver, err := cache.Negotiate(VersionAuto, cmd, func(mode string) (*router.Agent, error) {
				modes = append(modes, mode)
				if mode == Version1 {
					return raV1, nil
				}
				return nil, v2Err
			})
			if err != nil || ra != raV1 || ver != Version1 {
				t.Fatalf("case %d: got (%v, %q, %v), want v1", i, ra, ver, err)
			}
			if !slices.Equal(modes, []string{VersionAuto, Version1}) {
				t.Fatalf("case %d: modes = %v, want [auto v1]", i, modes)
			}
			if cached, ok := cache.Load(BinaryCacheKey(cmd)); !ok || cached != Version1 {
				t.Fatalf("case %d: cached = (%q, %v), want (v1, true)", i, cached, ok)
			}
		}

		// When strict-v1 fallback also fails, v1Err must be surfaced and nothing cached.
		cache := &VersionCache{}
		cmd := []string{os.Args[0], "strict-v1-both-fail"}
		v2Err := &acpgo.RequestError{Code: acpgo.ErrorCodeUnsupportedProtocolVersion, Message: "v2 unsupported"}
		v1Err := acpgo.AuthRequired("v1 api key missing")
		_, _, err := cache.Negotiate(VersionAuto, cmd, func(mode string) (*router.Agent, error) {
			if mode == Version1 {
				return nil, v1Err
			}
			return nil, v2Err
		})
		if err == nil || !strings.Contains(err.Error(), "v1 api key missing") {
			t.Fatalf("expected v1Err surfaced on fallback failure, got %v", err)
		}
		if msg, ok := IsAuthRequiredError(err); !ok || !strings.Contains(msg, "v1 api key missing") {
			t.Fatalf("IsAuthRequiredError on fallback failure = (%q, %v), want v1 auth error", msg, ok)
		}
		if cached, ok := cache.Load(BinaryCacheKey(cmd)); ok {
			t.Fatalf("unexpected cached version %q when fallback failed", cached)
		}
	})
}

func pipeTransports(t *testing.T) (client, srv acpgo.Transport) {
	t.Helper()
	toClient, fromAgent := io.Pipe()
	toAgent, fromClient := io.Pipe()
	t.Cleanup(func() {
		_ = toClient.Close()
		_ = toAgent.Close()
	})
	return acpgo.NewStdioTransport(toClient, fromClient), acpgo.NewStdioTransport(toAgent, fromAgent)
}

type stubV1Agent struct {
	conn       *acp1.AgentSideConnection
	mu         sync.Mutex
	nextID     int
	resumeErr  error
	usedLoad   bool
	usedResume bool
	deleted    []string
	closed     []string
	modeSet    string
	authMethod string
	allowList  bool
	listFn     func(*acp1.ListSessionsRequest) (*acp1.ListSessionsResponse, error)
}

func (a *stubV1Agent) Initialize(context.Context, *acp1.InitializeRequest) (*acp1.InitializeResponse, error) {
	a.mu.Lock()
	allowList := a.allowList
	a.mu.Unlock()
	sessCaps := &acp1.SessionCapabilities{
		Resume:  &acp1.SessionResumeCapabilities{},
		Fork:    &acp1.SessionForkCapabilities{},
		Close:   &acp1.SessionCloseCapabilities{},
		Delete:  &acp1.SessionDeleteCapabilities{},
		Options: &acp1.SessionOptionsCapabilities{},
	}
	if allowList {
		sessCaps.List = &acp1.SessionListCapabilities{}
	}
	return &acp1.InitializeResponse{
		ProtocolVersion: acp1.ProtocolVersion,
		AuthMethods:     []acp1.AuthMethod{acp1.NewAuthMethod(acp1.AuthMethodAgent{ID: "token", Name: "Token"})},
		AgentCapabilities: &acp1.AgentCapabilities{
			LoadSession:         ptr(true),
			SessionCapabilities: sessCaps,
		},
	}, nil
}

func (a *stubV1Agent) ListSessions(_ context.Context, p *acp1.ListSessionsRequest) (*acp1.ListSessionsResponse, error) {
	a.mu.Lock()
	fn := a.listFn
	a.mu.Unlock()
	if fn != nil {
		return fn(p)
	}
	return &acp1.ListSessionsResponse{}, nil
}

func (a *stubV1Agent) Authenticate(_ context.Context, p *acp1.AuthenticateRequest) (*acp1.AuthenticateResponse, error) {
	a.mu.Lock()
	a.authMethod = string(p.MethodID)
	a.mu.Unlock()
	return &acp1.AuthenticateResponse{}, nil
}

func (a *stubV1Agent) NewSession(context.Context, *acp1.NewSessionRequest) (*acp1.NewSessionResponse, error) {
	a.mu.Lock()
	a.nextID++
	id := acp1.SessionID(fmt.Sprintf("v1-%d", a.nextID))
	a.mu.Unlock()
	return &acp1.NewSessionResponse{
		SessionID: id,
		Modes: &acp1.SessionModeState{
			CurrentModeID:  "default",
			AvailableModes: []acp1.SessionMode{{ID: "default"}, {ID: "plan"}},
		},
	}, nil
}

func (a *stubV1Agent) ResumeSession(_ context.Context, p *acp1.ResumeSessionRequest) (*acp1.ResumeSessionResponse, error) {
	a.mu.Lock()
	a.usedResume = true
	err := a.resumeErr
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &acp1.ResumeSessionResponse{
		Modes: &acp1.SessionModeState{CurrentModeID: "plan", AvailableModes: []acp1.SessionMode{{ID: "plan"}}},
	}, nil
}

func (a *stubV1Agent) LoadSession(_ context.Context, p *acp1.LoadSessionRequest) (*acp1.LoadSessionResponse, error) {
	a.mu.Lock()
	a.usedLoad = true
	err := a.resumeErr
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &acp1.LoadSessionResponse{
		Modes: &acp1.SessionModeState{CurrentModeID: "plan", AvailableModes: []acp1.SessionMode{{ID: "plan"}}},
	}, nil
}

func (a *stubV1Agent) Prompt(ctx context.Context, p *acp1.PromptRequest) (*acp1.PromptResponse, error) {
	_ = a.conn.SessionUpdate(ctx, &acp1.SessionNotification{
		SessionID: p.SessionID,
		Update:    acp1.NewSessionUpdate(acp1.SessionUpdateAgentMessageChunk{Content: acp1.TextBlock("v1 reply")}),
	})
	return &acp1.PromptResponse{StopReason: acp1.StopReasonEndTurn}, nil
}

func (a *stubV1Agent) CancelSession(context.Context, *acp1.CancelNotification) error { return nil }

func (a *stubV1Agent) SetSessionConfigOption(_ context.Context, p *acp1.SetSessionConfigOptionRequest) (*acp1.SetSessionConfigOptionResponse, error) {
	opts, err := acp1.NewSessionConfigSelectOptions([]acp1.SessionConfigSelectOption{{Value: "m2", Name: "Model 2"}})
	if err != nil {
		return nil, err
	}
	cat := acp1.SessionConfigOptionCategoryModel
	return &acp1.SetSessionConfigOptionResponse{
		ConfigOptions: []acp1.SessionConfigOption{
			acp1.NewSessionConfigOption(acp1.SessionConfigOptionSelect{
				ID:           "model",
				Category:     &cat,
				CurrentValue: "m2",
				Options:      opts,
			}),
		},
	}, nil
}

func (a *stubV1Agent) SetSessionMode(_ context.Context, p *acp1.SetSessionModeRequest) (*acp1.SetSessionModeResponse, error) {
	a.mu.Lock()
	a.modeSet = string(p.ModeID)
	a.mu.Unlock()
	return &acp1.SetSessionModeResponse{}, nil
}

func (a *stubV1Agent) ForkSession(context.Context, *acp1.ForkSessionRequest) (*acp1.ForkSessionResponse, error) {
	return &acp1.ForkSessionResponse{SessionID: "v1-forked"}, nil
}

func (a *stubV1Agent) CloseSession(_ context.Context, p *acp1.CloseSessionRequest) (*acp1.CloseSessionResponse, error) {
	a.mu.Lock()
	a.closed = append(a.closed, string(p.SessionID))
	a.mu.Unlock()
	return &acp1.CloseSessionResponse{}, nil
}

func (a *stubV1Agent) DeleteSession(_ context.Context, p *acp1.DeleteSessionRequest) (*acp1.DeleteSessionResponse, error) {
	a.mu.Lock()
	a.deleted = append(a.deleted, string(p.SessionID))
	a.mu.Unlock()
	return &acp1.DeleteSessionResponse{}, nil
}

func (a *stubV1Agent) GetSessionOptions(context.Context, *acp1.SessionOptionsRequest) (*acp1.SessionOptionsResponse, error) {
	return &acp1.SessionOptionsResponse{
		Modes: &acp1.SessionModeState{CurrentModeID: "default", AvailableModes: []acp1.SessionMode{{ID: "default"}}},
	}, nil
}

type stubV2Agent struct {
	conn           *acp2.AgentSideConnection
	mu             sync.Mutex
	nextID         int
	resumeErr      error
	deleted        []string
	closed         []string
	authMethod     string
	disableSession bool
	listFn         func(*acp2.ListSessionsRequest) (*acp2.ListSessionsResponse, error)
}

func (a *stubV2Agent) Initialize(context.Context, *acp2.InitializeRequest) (*acp2.InitializeResponse, error) {
	a.mu.Lock()
	disableSession := a.disableSession
	a.mu.Unlock()
	var sessCaps *acp2.SessionCapabilities
	if !disableSession {
		sessCaps = &acp2.SessionCapabilities{
			Fork:    &acp2.SessionForkCapabilities{},
			Delete:  &acp2.SessionDeleteCapabilities{},
			Options: &acp2.SessionOptionsCapabilities{},
		}
	}
	return &acp2.InitializeResponse{
		ProtocolVersion: acp2.ProtocolVersion,
		Info:            acp2.Implementation{Name: "stub-v2", Version: "1.0"},
		AuthMethods:     []acp2.AuthMethod{acp2.NewAuthMethod(acp2.AuthMethodAgent{MethodID: "token", Name: "Token"})},
		Capabilities: &acp2.AgentCapabilities{
			Session: sessCaps,
		},
	}, nil
}

func (a *stubV2Agent) Login(_ context.Context, p *acp2.LoginAuthRequest) (*acp2.LoginAuthResponse, error) {
	a.mu.Lock()
	a.authMethod = string(p.MethodID)
	a.mu.Unlock()
	return &acp2.LoginAuthResponse{}, nil
}

func (a *stubV2Agent) Logout(context.Context, *acp2.LogoutAuthRequest) (*acp2.LogoutAuthResponse, error) {
	return &acp2.LogoutAuthResponse{}, nil
}

func (a *stubV2Agent) NewSession(context.Context, *acp2.NewSessionRequest) (*acp2.NewSessionResponse, error) {
	a.mu.Lock()
	a.nextID++
	id := acp2.SessionID(fmt.Sprintf("v2-%d", a.nextID))
	a.mu.Unlock()
	return &acp2.NewSessionResponse{
		SessionID: id,
		AvailableCommands: []acp2.AvailableCommand{
			acp2.NewAvailableCommand(acp2.AvailableCommandCommand{Name: "/check", Description: "Check"}),
		},
	}, nil
}

func (a *stubV2Agent) ListSessions(_ context.Context, p *acp2.ListSessionsRequest) (*acp2.ListSessionsResponse, error) {
	a.mu.Lock()
	fn := a.listFn
	a.mu.Unlock()
	if fn != nil {
		return fn(p)
	}
	return &acp2.ListSessionsResponse{}, nil
}

func (a *stubV2Agent) ResumeSession(context.Context, *acp2.ResumeSessionRequest) (*acp2.ResumeSessionResponse, error) {
	a.mu.Lock()
	err := a.resumeErr
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &acp2.ResumeSessionResponse{}, nil
}

func (a *stubV2Agent) Prompt(_ context.Context, p *acp2.PromptRequest) (*acp2.PromptResponse, error) {
	go func() {
		bg := context.Background()
		_ = a.conn.SessionUpdate(bg, &acp2.UpdateSessionNotification{
			SessionID: p.SessionID,
			Update:    acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{MessageID: "m1", Content: acp2.TextBlock("v2 reply")}),
		})
		_ = a.conn.SessionUpdate(bg, &acp2.UpdateSessionNotification{
			SessionID: p.SessionID,
			Update: acp2.NewSessionUpdate(acp2.SessionUpdateStateUpdate{
				Value: acp2.NewStateUpdate(acp2.StateUpdateIdle{Value: acp2.NewIdleStateUpdate(acp2.IdleStateUpdateEndTurn{})}),
			}),
		})
	}()
	return &acp2.PromptResponse{}, nil
}

func (a *stubV2Agent) CancelSession(context.Context, *acp2.CancelSessionNotification) error {
	return nil
}

func (a *stubV2Agent) ForkSession(context.Context, *acp2.ForkSessionRequest) (*acp2.ForkSessionResponse, error) {
	return &acp2.ForkSessionResponse{SessionID: "v2-forked"}, nil
}

func (a *stubV2Agent) CloseSession(_ context.Context, p *acp2.CloseSessionRequest) (*acp2.CloseSessionResponse, error) {
	a.mu.Lock()
	a.closed = append(a.closed, string(p.SessionID))
	a.mu.Unlock()
	return &acp2.CloseSessionResponse{}, nil
}

func (a *stubV2Agent) DeleteSession(_ context.Context, p *acp2.DeleteSessionRequest) (*acp2.DeleteSessionResponse, error) {
	a.mu.Lock()
	a.deleted = append(a.deleted, string(p.SessionID))
	a.mu.Unlock()
	return &acp2.DeleteSessionResponse{}, nil
}

func (a *stubV2Agent) GetSessionOptions(context.Context, *acp2.SessionOptionsRequest) (*acp2.SessionOptionsResponse, error) {
	return &acp2.SessionOptionsResponse{}, nil
}

func (a *stubV2Agent) SetSessionConfigOption(_ context.Context, p *acp2.SetSessionConfigOptionRequest) (*acp2.SetSessionConfigOptionResponse, error) {
	opts, err := acp2.NewSessionConfigSelectOptions([]acp2.SessionConfigSelectOption{{Value: "m2", Name: "Model 2"}})
	if err != nil {
		return nil, err
	}
	cat := acp2.SessionConfigOptionCategoryModel
	return &acp2.SetSessionConfigOptionResponse{
		ConfigOptions: []acp2.SessionConfigOption{
			acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
				ConfigID:     "model",
				Category:     &cat,
				CurrentValue: "m2",
				Options:      opts,
			}),
		},
	}, nil
}

func TestSessionLifecycleV1AndV2(t *testing.T) {
	t.Parallel()

	t.Run("v1", func(t *testing.T) {
		ctx := t.Context()
		clientTr, srvTr := pipeTransports(t)
		var srv *stubV1Agent
		agentConn := acp1.NewAgentSideConnection(func(c *acp1.AgentSideConnection) acp1.Agent {
			srv = &stubV1Agent{conn: c}
			return srv
		}, srvTr)
		go func() { _ = agentConn.Start(ctx) }()

		h := &recordingHandler{}
		conn := NewConnector(Version1, func(*acp1.ClientSideConnection) acp1.Client { return NewV1Client(h) }, BuildV1InitRequest("mako", "test", false, false), nil, nil)
		ra, err := conn.Connect(ctx, func(context.Context) (acpgo.Transport, error) { return clientTr, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ra.Close() })

		if VersionOf(ra) != Version1 {
			t.Fatalf("VersionOf = %q, want v1", VersionOf(ra))
		}
		if err := Authenticate(ctx, ra, "token"); err != nil || srv.authMethod != "token" {
			t.Fatalf("Authenticate: err=%v method=%q", err, srv.authMethod)
		}

		// Probe options.
		supported, optRes, err := ProbeSessionOptions(ctx, ra, t.TempDir())
		if err != nil || !supported || !optRes.HasLegacyModes || optRes.CurrentMode != "default" {
			t.Fatalf("ProbeSessionOptions = (%v, %#v, %v)", supported, optRes, err)
		}

		// PreferLoad picks LoadSession over ResumeSession.
		resLoad, err := OpenOrResume(ctx, ra, OpenRequest{
			AgentName:       "mockv1",
			Cwd:             t.TempDir(),
			ResumeSessionID: "saved-1",
			PreferLoad:      true,
		})
		if err != nil || !srv.usedLoad || srv.usedResume || resLoad.SessionID != "saved-1" {
			t.Fatalf("PreferLoad OpenOrResume = (%#v, %v) usedLoad=%v usedResume=%v", resLoad, err, srv.usedLoad, srv.usedResume)
		}

		// RequireResume failure preserves exact error format.
		srv.mu.Lock()
		srv.resumeErr = errors.New("gone")
		srv.mu.Unlock()
		if _, err := OpenOrResume(ctx, ra, OpenRequest{
			AgentName:       "mockv1",
			Cwd:             t.TempDir(),
			ResumeSessionID: "saved-2",
			RequireResume:   true,
		}); err == nil || !strings.Contains(err.Error(), `acp v1 resume session "saved-2"`) {
			t.Fatalf("RequireResume err = %v", err)
		}

		// Fallback to fresh session when RequireResume is false.
		resNew, err := OpenOrResume(ctx, ra, OpenRequest{
			AgentName:       "mockv1",
			Cwd:             t.TempDir(),
			ResumeSessionID: "saved-2",
		})
		if err != nil || !resNew.ResumedFallback || resNew.ResumeErr == nil || resNew.SessionID != "v1-1" {
			t.Fatalf("Fallback OpenOrResume = (%#v, %v)", resNew, err)
		}

		if err := SetLegacyMode(ctx, ra, resNew.SessionID, "plan"); err != nil || srv.modeSet != "plan" {
			t.Fatalf("SetLegacyMode: err=%v mode=%q", err, srv.modeSet)
		}
		if updated, err := SetConfigOption(ctx, ra, resNew.SessionID, "model", "m2"); err != nil || len(updated) != 1 || updated[0].Current != "m2" {
			t.Fatalf("SetConfigOption v1 = (%#v, %v)", updated, err)
		}
		reply, err := RunOneShotPrompt(ctx, ra, ra.V1.Session(acp1.SessionID(resNew.SessionID)), resNew.SessionID, "hi")
		if err != nil || reply != "v1 reply" {
			t.Fatalf("RunOneShotPrompt = (%q, %v)", reply, err)
		}
		forked, err := ForkSession(ctx, ra, resNew.SessionID, t.TempDir(), true, time.Second)
		if err != nil || forked != "v1-forked" {
			t.Fatalf("ForkSession = (%q, %v)", forked, err)
		}
		if err := DeleteSession(ctx, ra, resNew.SessionID); err != nil {
			t.Fatal(err)
		}
		if err := CloseSession(ctx, ra, nil, resNew.SessionID); err != nil {
			t.Fatal(err)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if !slices.Contains(srv.closed, "v1-forked") || !slices.Contains(srv.deleted, resNew.SessionID) {
			t.Fatalf("closed=%v deleted=%v", srv.closed, srv.deleted)
		}
	})

	t.Run("v2", func(t *testing.T) {
		ctx := t.Context()
		clientTr, srvTr := pipeTransports(t)
		var srv *stubV2Agent
		agentConn := acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
			srv = &stubV2Agent{conn: c}
			return srv
		}, srvTr)
		go func() { _ = agentConn.Start(ctx) }()

		h := &recordingHandler{}
		conn := NewConnector(Version2, nil, nil, func(*acp2.ClientSideConnection) acp2.Client { return NewV2Client(h) }, BuildV2InitRequest("mako", "test"))
		ra, err := conn.Connect(ctx, func(context.Context) (acpgo.Transport, error) { return clientTr, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ra.Close() })

		if VersionOf(ra) != Version2 {
			t.Fatalf("VersionOf = %q, want v2", VersionOf(ra))
		}
		if err := Authenticate(ctx, ra, "token"); err != nil || srv.authMethod != "token" {
			t.Fatalf("Authenticate: err=%v method=%q", err, srv.authMethod)
		}

		supported, _, err := ProbeSessionOptions(ctx, ra, t.TempDir())
		if err != nil || !supported {
			t.Fatalf("ProbeSessionOptions = (%v, %v)", supported, err)
		}

		// Resume fallback to fresh session.
		srv.mu.Lock()
		srv.resumeErr = errors.New("expired")
		srv.mu.Unlock()
		resNew, err := OpenOrResume(ctx, ra, OpenRequest{
			AgentName:       "mockv2",
			Cwd:             t.TempDir(),
			ResumeSessionID: "saved-v2",
		})
		if err != nil || !resNew.ResumedFallback || !resNew.HasCommands || len(resNew.Commands) != 1 || resNew.Commands[0].Name != "check" {
			t.Fatalf("OpenOrResume v2 = (%#v, %v)", resNew, err)
		}

		if updated, err := SetConfigOption(ctx, ra, resNew.SessionID, "model", "m2"); err != nil || len(updated) != 1 || updated[0].Current != "m2" {
			t.Fatalf("SetConfigOption v2 = (%#v, %v)", updated, err)
		}
		reply, err := RunOneShotPrompt(ctx, ra, nil, resNew.SessionID, "hi")
		if err != nil || reply != "v2 reply" {
			t.Fatalf("RunOneShotPrompt v2 = (%q, %v)", reply, err)
		}
		forked, err := ForkSession(ctx, ra, resNew.SessionID, t.TempDir(), true, time.Second)
		if err != nil || forked != "v2-forked" {
			t.Fatalf("ForkSession v2 = (%q, %v)", forked, err)
		}
		if err := DeleteSession(ctx, ra, resNew.SessionID); err != nil {
			t.Fatal(err)
		}
		if err := CancelSession(ctx, ra, nil, resNew.SessionID); err != nil {
			t.Fatal(err)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if !slices.Contains(srv.closed, "v2-forked") || !slices.Contains(srv.deleted, resNew.SessionID) {
			t.Fatalf("closed=%v deleted=%v", srv.closed, srv.deleted)
		}
	})
}

func TestListSessionsV1AndV2Pagination(t *testing.T) {
	t.Parallel()

	t.Run("unsupported_when_not_advertised", func(t *testing.T) {
		ctx := t.Context()
		// ACP v1 omits sessionCapabilities.list unless explicitly advertised.
		v1ClientTr, v1SrvTr := pipeTransports(t)
		v1Conn := acp1.NewAgentSideConnection(func(c *acp1.AgentSideConnection) acp1.Agent {
			return &stubV1Agent{conn: c, allowList: false}
		}, v1SrvTr)
		go func() { _ = v1Conn.Start(ctx) }()

		h := &recordingHandler{}
		c1 := NewConnector(Version1, func(*acp1.ClientSideConnection) acp1.Client { return NewV1Client(h) }, BuildV1InitRequest("mako", "test", false, false), nil, nil)
		ra1, err := c1.Connect(ctx, func(context.Context) (acpgo.Transport, error) { return v1ClientTr, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ra1.Close() })
		if SessionCapabilities(ra1).SupportsList {
			t.Fatal("v1 SupportsList should be false when sessionCapabilities.list is omitted")
		}
		if _, err := ListSessions(ctx, ra1, ""); !errors.Is(err, ErrListSessionsUnsupported) {
			t.Fatalf("v1 ListSessions err = %v, want ErrListSessionsUnsupported", err)
		}

		// ACP v2 omits capabilities.session when session methods are unsupported.
		clientTr, srvTr := pipeTransports(t)
		agentConn := acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
			return &stubV2Agent{conn: c, disableSession: true}
		}, srvTr)
		go func() { _ = agentConn.Start(ctx) }()

		conn := NewConnector(Version2, nil, nil, func(*acp2.ClientSideConnection) acp2.Client { return NewV2Client(h) }, BuildV2InitRequest("mako", "test"))
		ra, err := conn.Connect(ctx, func(context.Context) (acpgo.Transport, error) { return clientTr, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ra.Close() })

		if SessionCapabilities(ra).SupportsList {
			t.Fatal("v2 SupportsList should be false when capabilities.session is omitted")
		}
		if _, err := ListSessions(ctx, ra, ""); !errors.Is(err, ErrListSessionsUnsupported) {
			t.Fatalf("v2 ListSessions err = %v, want ErrListSessionsUnsupported", err)
		}
	})

	t.Run("v1_pagination_empty_cursor_and_cycle_guard", func(t *testing.T) {
		ctx := t.Context()
		workDir := t.TempDir()
		clientTr, srvTr := pipeTransports(t)
		var calls int
		agentConn := acp1.NewAgentSideConnection(func(c *acp1.AgentSideConnection) acp1.Agent {
			return &stubV1Agent{
				conn:      c,
				allowList: true,
				listFn: func(req *acp1.ListSessionsRequest) (*acp1.ListSessionsResponse, error) {
					calls++
					if req.Cwd == nil || *req.Cwd != workDir {
						return nil, fmt.Errorf("unexpected cwd %v, want %q", req.Cwd, workDir)
					}
					switch {
					case req.Cursor == nil:
						// Empty string is a valid non-nil cursor per ACP spec.
						empty := ""
						title := "First V1 Session"
						ts := "2026-04-10T12:00:00Z"
						return &acp1.ListSessionsResponse{
							Sessions: []acp1.SessionInfo{
								{SessionID: "ext-v1-1", Cwd: workDir, Title: &title, UpdatedAt: &ts},
							},
							NextCursor: &empty,
						}, nil
					case *req.Cursor == "":
						c2 := "page-2"
						title := "Second V1 Session"
						return &acp1.ListSessionsResponse{
							Sessions: []acp1.SessionInfo{
								// Duplicate ID ext-v1-1 must be deduplicated.
								{SessionID: "ext-v1-1", Cwd: workDir},
								{SessionID: "ext-v1-2", Cwd: workDir, Title: &title},
							},
							NextCursor: &c2,
						}, nil
					default:
						// Return repeated cursor to verify cycle termination.
						c2 := "page-2"
						return &acp1.ListSessionsResponse{
							Sessions:   []acp1.SessionInfo{{SessionID: "ext-v1-3", Cwd: workDir}},
							NextCursor: &c2,
						}, nil
					}
				},
			}
		}, srvTr)
		go func() { _ = agentConn.Start(ctx) }()

		h := &recordingHandler{}
		conn := NewConnector(Version1, func(*acp1.ClientSideConnection) acp1.Client { return NewV1Client(h) }, BuildV1InitRequest("mako", "test", false, false), nil, nil)
		ra, err := conn.Connect(ctx, func(context.Context) (acpgo.Transport, error) { return clientTr, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ra.Close() })

		if !SessionCapabilities(ra).SupportsList {
			t.Fatal("SupportsList should be true on v1")
		}
		got, err := ListSessions(ctx, ra, workDir)
		if err != nil {
			t.Fatal(err)
		}
		if calls != 3 {
			t.Fatalf("calls = %d, want 3 (cycle must stop)", calls)
		}
		if len(got) != 3 {
			t.Fatalf("len(got) = %d, want 3: %#v", len(got), got)
		}
		if got[0].SessionID != "ext-v1-1" || got[0].Title != "First V1 Session" || got[0].UpdatedAt.IsZero() {
			t.Fatalf("got[0] = %#v", got[0])
		}
		if got[1].SessionID != "ext-v1-2" || got[2].SessionID != "ext-v1-3" {
			t.Fatalf("got = %#v", got)
		}
	})

	t.Run("v2_pagination", func(t *testing.T) {
		ctx := t.Context()
		workDir := t.TempDir()
		extraDir := t.TempDir()
		clientTr, srvTr := pipeTransports(t)
		agentConn := acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
			return &stubV2Agent{
				conn: c,
				listFn: func(req *acp2.ListSessionsRequest) (*acp2.ListSessionsResponse, error) {
					if req.Cursor == nil {
						next := acp2.SessionListCursor("tok-2")
						title := "Copilot Session"
						ts := "2026-04-12T08:30:00.5Z"
						return &acp2.ListSessionsResponse{
							Sessions: []acp2.SessionInfo{{
								SessionID:             "ext-v2-a",
								Cwd:                   acp2.AbsolutePath(workDir),
								AdditionalDirectories: []acp2.AbsolutePath{acp2.AbsolutePath(extraDir)},
								Title:                 &title,
								UpdatedAt:             &ts,
							}},
							NextCursor: &next,
						}, nil
					}
					archived := true
					return &acp2.ListSessionsResponse{
						Sessions: []acp2.SessionInfo{{
							SessionID: "ext-v2-b",
							Cwd:       acp2.AbsolutePath(workDir),
							Archived:  &archived,
						}},
					}, nil
				},
			}
		}, srvTr)
		go func() { _ = agentConn.Start(ctx) }()

		h := &recordingHandler{}
		conn := NewConnector(Version2, nil, nil, func(*acp2.ClientSideConnection) acp2.Client { return NewV2Client(h) }, BuildV2InitRequest("mako", "test"))
		ra, err := conn.Connect(ctx, func(context.Context) (acpgo.Transport, error) { return clientTr, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ra.Close() })

		got, err := ListSessions(ctx, ra, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2: %#v", len(got), got)
		}
		if got[0].SessionID != "ext-v2-a" || got[0].Title != "Copilot Session" || !slices.Equal(got[0].AdditionalDirectories, []string{extraDir}) {
			t.Fatalf("got[0] = %#v", got[0])
		}
		if got[1].SessionID != "ext-v2-b" || !got[1].Archived {
			t.Fatalf("got[1] = %#v", got[1])
		}
	})
}
