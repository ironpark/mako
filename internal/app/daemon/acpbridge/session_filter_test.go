package acpbridge

import (
	"context"
	"io"
	"slices"
	"testing"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"
)

// commandNames is the names of the commands the bridge last took.
func commandNames(b *Bridge) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var names []string
	for _, c := range b.commands {
		names = append(names, c.GetName())
	}
	return names
}

func v1Commands(sid, name string) *acp1.SessionNotification {
	return &acp1.SessionNotification{
		SessionID: acp1.SessionID(sid),
		Update: acp1.NewSessionUpdate(acp1.SessionUpdateAvailableCommandsUpdate{
			AvailableCommands: []acp1.AvailableCommand{{Name: name}},
		}),
	}
}

func v2Commands(sid, name string) *acp2.UpdateSessionNotification {
	return &acp2.UpdateSessionNotification{
		SessionID: acp2.SessionID(sid),
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateAvailableCommandsUpdate{
			AvailableCommands: []acp2.AvailableCommand{acp2.NewAvailableCommand(acp2.AvailableCommandCommand{Name: name})},
		}),
	}
}

// A bridge applies the updates of the session it drives, and of any while
// it drives none yet, as before session/new answers; another session's on
// the same connection, as a subagent's, never reach its conversation.
func TestACPSessionUpdateFiltersBySessionID(t *testing.T) {
	type client struct {
		name     string
		commands func(b *Bridge, sid, name string)
		text     func(b *Bridge, sid, text string)
	}
	clients := []client{
		{
			name: "v1",
			commands: func(b *Bridge, sid, name string) {
				_ = (&acpV1Client{bridge: b}).SessionUpdate(t.Context(), v1Commands(sid, name))
			},
			text: func(b *Bridge, sid, text string) {
				_ = (&acpV1Client{bridge: b}).SessionUpdate(t.Context(), &acp1.SessionNotification{
					SessionID: acp1.SessionID(sid),
					Update:    acp1.NewSessionUpdate(acp1.SessionUpdateAgentMessageChunk{Content: acp1.TextBlock(text)}),
				})
			},
		},
		{
			name: "v2",
			commands: func(b *Bridge, sid, name string) {
				_ = (&acpV2Client{bridge: b}).SessionUpdate(t.Context(), v2Commands(sid, name))
			},
			text: func(b *Bridge, sid, text string) {
				_ = (&acpV2Client{bridge: b}).SessionUpdate(t.Context(), &acp2.UpdateSessionNotification{
					SessionID: acp2.SessionID(sid),
					Update:    acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{MessageID: "m1", Content: acp2.TextBlock(text)}),
				})
			},
		},
	}
	for _, c := range clients {
		t.Run(c.name, func(t *testing.T) {
			b := &Bridge{}
			c.commands(b, "before-new", "early")
			if got := commandNames(b); !slices.Equal(got, []string{"early"}) {
				t.Fatalf("an update before the session is known was dropped: %v", got)
			}

			b.acpSessionID.Store("parent")
			c.commands(b, "child", "foreign")
			if got := commandNames(b); !slices.Equal(got, []string{"early"}) {
				t.Fatalf("a child session's update was applied: %v", got)
			}
			c.commands(b, "parent", "own")
			if got := commandNames(b); !slices.Equal(got, []string{"own"}) {
				t.Fatalf("the session's own update was dropped: %v", got)
			}

			c.text(b, "child", "child says")
			c.text(b, "parent", "parent says")
			b.mu.Lock()
			text := b.curText.String()
			b.mu.Unlock()
			if text != "parent says" {
				t.Fatalf("assistant text %q, want only the parent's", text)
			}

			b.acpSessionID.Store("") // deleted: nothing is driven
			c.commands(b, "anything", "after")
			if got := commandNames(b); !slices.Equal(got, []string{"after"}) {
				t.Fatalf("commands %v", got)
			}
		})
	}
}

// pipeTransports are the two ends of an in-memory ACP connection.
func pipeTransports(t *testing.T) (client, agent acpgo.Transport) {
	toClient, fromAgent := io.Pipe()
	toAgent, fromClient := io.Pipe()
	t.Cleanup(func() {
		_ = toClient.Close()
		_ = toAgent.Close()
	})
	return acpgo.NewStdioTransport(toClient, fromClient), acpgo.NewStdioTransport(toAgent, fromAgent)
}

// replayV1Agent replays a session's history on session/load and
// session/resume, before it answers, and a subagent's update after.
type replayV1Agent struct {
	conn *acp1.AgentSideConnection
}

func (a *replayV1Agent) Initialize(context.Context, *acp1.InitializeRequest) (*acp1.InitializeResponse, error) {
	return &acp1.InitializeResponse{ProtocolVersion: acp1.ProtocolVersion}, nil
}
func (a *replayV1Agent) Authenticate(context.Context, *acp1.AuthenticateRequest) (*acp1.AuthenticateResponse, error) {
	return &acp1.AuthenticateResponse{}, nil
}
func (a *replayV1Agent) NewSession(context.Context, *acp1.NewSessionRequest) (*acp1.NewSessionResponse, error) {
	return &acp1.NewSessionResponse{SessionID: "new"}, nil
}
func (a *replayV1Agent) Prompt(context.Context, *acp1.PromptRequest) (*acp1.PromptResponse, error) {
	return &acp1.PromptResponse{StopReason: acp1.StopReasonEndTurn}, nil
}
func (a *replayV1Agent) CancelSession(context.Context, *acp1.CancelNotification) error { return nil }

func (a *replayV1Agent) replay(ctx context.Context, sid acp1.SessionID) {
	_ = a.conn.SessionUpdate(ctx, v1Commands(string(sid), "replayed"))
	_ = a.conn.SessionUpdate(ctx, v1Commands("subagent", "foreign")) // last, to win were it taken
}

func (a *replayV1Agent) ResumeSession(ctx context.Context, params *acp1.ResumeSessionRequest) (*acp1.ResumeSessionResponse, error) {
	a.replay(ctx, params.SessionID)
	return &acp1.ResumeSessionResponse{}, nil
}

func (a *replayV1Agent) LoadSession(ctx context.Context, params *acp1.LoadSessionRequest) (*acp1.LoadSessionResponse, error) {
	a.replay(ctx, params.SessionID)
	return &acp1.LoadSessionResponse{}, nil
}

type replayV2Agent struct {
	conn *acp2.AgentSideConnection
}

func (a *replayV2Agent) Initialize(context.Context, *acp2.InitializeRequest) (*acp2.InitializeResponse, error) {
	return &acp2.InitializeResponse{ProtocolVersion: acp2.ProtocolVersion}, nil
}
func (a *replayV2Agent) NewSession(context.Context, *acp2.NewSessionRequest) (*acp2.NewSessionResponse, error) {
	return &acp2.NewSessionResponse{SessionID: "new"}, nil
}
func (a *replayV2Agent) Prompt(context.Context, *acp2.PromptRequest) (*acp2.PromptResponse, error) {
	return &acp2.PromptResponse{}, nil
}
func (a *replayV2Agent) CancelSession(context.Context, *acp2.CancelSessionNotification) error {
	return nil
}
func (a *replayV2Agent) ListSessions(context.Context, *acp2.ListSessionsRequest) (*acp2.ListSessionsResponse, error) {
	return &acp2.ListSessionsResponse{}, nil
}
func (a *replayV2Agent) CloseSession(context.Context, *acp2.CloseSessionRequest) (*acp2.CloseSessionResponse, error) {
	return &acp2.CloseSessionResponse{}, nil
}

// ResumeSession replays the session's model, as a config option update:
// the reply's commands, which the bridge takes as they are, would hide a
// replayed command list.
func (a *replayV2Agent) ResumeSession(ctx context.Context, params *acp2.ResumeSessionRequest) (*acp2.ResumeSessionResponse, error) {
	// The subagent's last, to win were it taken.
	catModel := acp2.SessionConfigOptionCategoryModel
	selectOpts, _ := acp2.NewSessionConfigSelectOptions([]acp2.SessionConfigSelectOption{
		{Value: "replayed", Name: "replayed"},
		{Value: "foreign", Name: "foreign"},
	})
	for _, u := range [][2]string{{string(params.SessionID), "replayed"}, {"subagent", "foreign"}} {
		sid, model := u[0], u[1]
		opts := []acp2.SessionConfigOption{
			acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
				ConfigID:     "model",
				Category:     &catModel,
				CurrentValue: acp2.SessionConfigValueID(model),
				Options:      selectOpts,
			}),
		}
		_ = a.conn.SessionUpdate(ctx, &acp2.UpdateSessionNotification{
			SessionID: acp2.SessionID(sid),
			Update:    acp2.NewSessionUpdate(acp2.SessionUpdateConfigOptionUpdate{ConfigOptions: opts}),
		})
	}
	return &acp2.ResumeSessionResponse{}, nil
}

// session/load and session/resume replay the session's history before
// they answer: the replay is the resumed session's, kept, while another
// session's update in among it is not. The connection hands the reply on
// only once the updates read before it are handled, so what the bridge
// took is known when the call returns.
func TestACPResumeReplayKeepsOnlyTheResumedSession(t *testing.T) {
	ctx := t.Context()
	t.Run("v1", func(t *testing.T) {
		for _, load := range []bool{false, true} {
			name := map[bool]string{false: "resume", true: "load"}[load]
			t.Run(name, func(t *testing.T) {
				b := &Bridge{project: t.TempDir()}
				clientTr, agentTr := pipeTransports(t)
				agentConn := acp1.NewAgentSideConnection(func(c *acp1.AgentSideConnection) acp1.Agent {
					return &replayV1Agent{conn: c}
				}, agentTr)
				go func() { _ = agentConn.Start(ctx) }()
				remote := acp1.ConnectAgent(ctx, clientTr, func(*acp1.ClientSideConnection) acp1.Client { return &acpV1Client{bridge: b} })
				t.Cleanup(func() { _ = remote.Close() })
				caps := &acp1.AgentCapabilities{SessionCapabilities: &acp1.SessionCapabilities{Resume: &acp1.SessionResumeCapabilities{}}}
				if load {
					caps = &acp1.AgentCapabilities{LoadSession: new(true)}
				}
				b.agent = &router.Agent{Connection: remote, V1: remote, V1Init: &acp1.InitializeResponse{AgentCapabilities: caps}}

				if err := b.openOrResumeSession(ctx, nil, "saved", true); err != nil {
					t.Fatal(err)
				}
				if got := commandNames(b); !slices.Equal(got, []string{"replayed"}) {
					t.Fatalf("commands after %s: %v, want the replayed session's alone", name, got)
				}
				if got := b.acpSessionID.Load(); got != "saved" {
					t.Fatalf("bridge drives %q", got)
				}
			})
		}
	})
	t.Run("v2", func(t *testing.T) {
		b := &Bridge{project: t.TempDir()}
		clientTr, agentTr := pipeTransports(t)
		agentConn := acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
			return &replayV2Agent{conn: c}
		}, agentTr)
		go func() { _ = agentConn.Start(ctx) }()
		remote := acp2.ConnectAgent(ctx, clientTr, func(*acp2.ClientSideConnection) acp2.Client { return &acpV2Client{bridge: b} })
		t.Cleanup(func() { _ = remote.Close() })
		b.agent = &router.Agent{Connection: remote, V2: remote, V2Init: &acp2.InitializeResponse{
			Capabilities: &acp2.AgentCapabilities{Session: &acp2.SessionCapabilities{}},
		}}

		if err := b.openOrResumeSession(ctx, nil, "saved", true); err != nil {
			t.Fatal(err)
		}
		b.mu.RLock()
		model := b.modelOpt.current
		b.mu.RUnlock()
		if model != "replayed" {
			t.Fatalf("model after resume: %q, want the replayed session's", model)
		}
		if got := b.acpSessionID.Load(); got != "saved" {
			t.Fatalf("bridge drives %q", got)
		}
	})
}
