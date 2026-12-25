package proto

import (
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/schema/optional"

	"github.com/ironpark/mako/internal/agent/acp"
)

func ptr[T any](v T) *T { return &v }

func TestUpdateV1V2Parity(t *testing.T) {
	t.Parallel()

	v1MsgID := acp1.MessageID("msg-1")
	v1ToolName := "read_file"
	v1ToolTitle := "Read README.md"
	v1ToolKind := acp1.ToolKindRead
	v1ToolStatus := acp1.ToolCallStatusCompleted
	v2ToolKind := acp2.ToolKindRead
	v2ToolStatus := acp2.ToolCallStatusCompleted
	rawIn := json.RawMessage(`{"path":"README.md"}`)
	rawOut := json.RawMessage(`"file body"`)

	var v1Opts []acp1.SessionConfigOption
	if err := jsonv2.Unmarshal([]byte(`[{"type":"select","id":"model","category":"model","currentValue":"m1","options":[{"value":"m1","name":"Model 1"}]}]`), &v1Opts); err != nil {
		t.Fatal(err)
	}
	var v2Opts []acp2.SessionConfigOption
	if err := jsonv2.Unmarshal([]byte(`[{"type":"select","configId":"model","category":"model","currentValue":"m1","options":[{"value":"m1","name":"Model 1"}]}]`), &v2Opts); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		v1   *acp1.SessionNotification
		v2   *acp2.UpdateSessionNotification
		want UpdateBody
	}{
		{
			name: "agent_message_text_chunk",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateAgentMessageChunk{
					MessageID: &v1MsgID,
					Content:   acp1.TextBlock("hello"),
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
					MessageID: "msg-1",
					Content:   acp2.TextBlock("hello"),
				}),
			},
			want: AgentMessageChunk{MessageID: "msg-1", Text: "hello"},
		},
		{
			name: "agent_message_image_chunk",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateAgentMessageChunk{
					MessageID: &v1MsgID,
					Content:   acp1.NewContentBlock(acp1.ContentBlockImage{MIMEType: "image/png", Data: "YWJj"}),
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
					MessageID: "msg-1",
					Content:   acp2.NewContentBlock(acp2.ContentBlockImage{MIMEType: "image/png", Data: "YWJj"}),
				}),
			},
			want: AgentMessageImage{MessageID: "msg-1", MIMEType: "image/png", Data: "YWJj"},
		},
		{
			name: "agent_thought_chunk",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update:    acp1.NewSessionUpdate(acp1.SessionUpdateAgentThoughtChunk{Content: acp1.TextBlock("thinking")}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update:    acp2.NewSessionUpdate(acp2.SessionUpdateAgentThoughtChunk{Content: acp2.TextBlock("thinking")}),
			},
			want: AgentThoughtChunk{Text: "thinking"},
		},
		{
			name: "tool_call_update",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateToolCallUpdate{
					ToolCallID: "tc-1",
					Name:       &v1ToolName,
					Title:      &v1ToolTitle,
					Kind:       &v1ToolKind,
					Status:     &v1ToolStatus,
					RawInput:   rawIn,
					RawOutput:  rawOut,
					Locations:  []acp1.ToolCallLocation{{Path: "README.md"}},
					Content: []acp1.ToolCallContent{
						acp1.NewToolCallContent(acp1.ToolCallContentContent{Content: acp1.TextBlock("ok")}),
						acp1.NewToolCallContent(acp1.ToolCallContentTerminal{TerminalID: "term-1"}),
					},
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateToolCallUpdate{
					ToolCallID: "tc-1",
					Name:       optional.Of(v1ToolName),
					Title:      optional.Of(v1ToolTitle),
					Kind:       optional.Of(v2ToolKind),
					Status:     optional.Of(v2ToolStatus),
					RawInput:   rawIn,
					RawOutput:  rawOut,
					Locations:  optional.Of([]acp2.ToolCallLocation{{Path: "README.md"}}),
					Content: optional.Of([]acp2.ToolCallContent{
						acp2.NewToolCallContent(acp2.ToolCallContentContent{Content: acp2.TextBlock("ok")}),
						acp2.NewToolCallContent(acp2.ToolCallContentTerminal{TerminalID: "term-1"}),
					}),
				}),
			},
			want: ToolCallUpdate{
				ID:          "tc-1",
				Name:        "read_file",
				Title:       "Read README.md",
				Kind:        "read",
				Status:      "completed",
				RawInput:    rawIn,
				RawOutput:   rawOut,
				Locations:   []string{"README.md"},
				ContentText: "ok",
				TermID:      "term-1",
			},
		},
		{
			name: "plan_update_items",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdatePlanUpdate{
					Plan: acp1.NewPlanUpdateContent(acp1.PlanUpdateContentItems{
						PlanID: "p-1",
						Entries: []acp1.PlanEntry{{
							Content:  "step 1",
							Priority: acp1.PlanEntryPriorityHigh,
							Status:   acp1.PlanEntryStatusInProgress,
						}},
					}),
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdatePlanUpdate{
					Plan: acp2.NewPlanUpdateContent(acp2.PlanUpdateContentItems{
						PlanID: "p-1",
						Entries: []acp2.PlanEntry{{
							Content:  "step 1",
							Priority: acp2.PlanEntryPriorityHigh,
							Status:   acp2.PlanEntryStatusInProgress,
						}},
					}),
				}),
			},
			want: PlanUpdate{
				PlanID:  "p-1",
				Entries: []acp.PlanEntry{{Content: "step 1", Priority: "high", Status: "in_progress"}},
			},
		},
		{
			name: "plan_update_markdown",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdatePlanUpdate{
					Plan: acp1.NewPlanUpdateContent(acp1.PlanUpdateContentMarkdown{
						PlanID:  "p-md",
						Content: "Do things",
					}),
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdatePlanUpdate{
					Plan: acp2.NewPlanUpdateContent(acp2.PlanUpdateContentMarkdown{
						PlanID:  "p-md",
						Content: "Do things",
					}),
				}),
			},
			want: PlanUpdate{
				PlanID:  "p-md",
				Entries: []acp.PlanEntry{{Content: "Do things", Status: "in_progress"}},
			},
		},
		{
			name: "available_commands",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateAvailableCommandsUpdate{
					AvailableCommands: []acp1.AvailableCommand{
						{Name: "/review", Description: "Review code", Input: &acp1.AvailableCommandInput{Hint: "path"}},
						{Name: ""},
					},
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateAvailableCommandsUpdate{
					AvailableCommands: []acp2.AvailableCommand{
						acp2.NewAvailableCommand(acp2.AvailableCommandCommand{
							Name:        "/review",
							Description: "Review code",
							Input:       acp2.NewAvailableCommandInput(acp2.AvailableCommandInputText{Hint: "path"}),
						}),
						acp2.NewAvailableCommand(acp2.AvailableCommandCommand{Name: ""}),
					},
				}),
			},
			want: AvailableCommandsUpdate{
				Commands: []Command{{Name: "review", Description: "Review code", Args: "path"}},
			},
		},
		{
			name: "config_options",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update:    acp1.NewSessionUpdate(acp1.SessionUpdateConfigOptionUpdate{ConfigOptions: v1Opts}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update:    acp2.NewSessionUpdate(acp2.SessionUpdateConfigOptionUpdate{ConfigOptions: v2Opts}),
			},
			want: ConfigOptionsUpdate{
				Options: []ConfigOption{{
					ID:       "model",
					Category: "model",
					Current:  "m1",
					Items:    []SelectItem{{Value: "m1", Name: "Model 1"}},
					Values:   []string{"m1"},
				}},
			},
		},
		{
			name: "session_info",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update:    acp1.NewSessionUpdate(acp1.SessionUpdateSessionInfoUpdate{Title: optional.Of("  My Title  ")}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update:    acp2.NewSessionUpdate(acp2.SessionUpdateSessionInfoUpdate{Title: optional.Of("  My Title  ")}),
			},
			want: SessionInfoUpdate{Title: "My Title"},
		},
		{
			name: "usage_usd",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateUsageUpdate{
					Used: 1200,
					Size: 8000,
					Cost: &acp1.Cost{Amount: 0.42, Currency: "usd"},
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateUsageUpdate{
					Used: optional.Of[uint64](1200),
					Size: optional.Of[uint64](8000),
					Cost: optional.Of(acp2.Cost{Amount: 0.42, Currency: "USD"}),
				}),
			},
			want: UsageUpdate{Used: 1200, Size: 8000, CostUSD: 0.42},
		},
		{
			name: "usage_non_usd_zeroes_cost",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateUsageUpdate{
					Used: 10,
					Size: 100,
					Cost: &acp1.Cost{Amount: 9.9, Currency: "EUR"},
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateUsageUpdate{
					Used: optional.Of[uint64](10),
					Size: optional.Of[uint64](100),
					Cost: optional.Of(acp2.Cost{Amount: 9.9, Currency: "EUR"}),
				}),
			},
			want: UsageUpdate{Used: 10, Size: 100, CostUSD: 0},
		},
		{
			name: "notice",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update:    acp1.NewSessionUpdate(acp1.SessionUpdateNotice{Title: "Heads up", Description: ptr("details")}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update:    acp2.NewSessionUpdate(acp2.SessionUpdateNotice{Title: "Heads up", Description: ptr("details")}),
			},
			want: NoticeUpdate{Title: "Heads up", Description: "details"},
		},
		{
			name: "compaction_in_progress",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update:    acp1.NewSessionUpdate(acp1.SessionUpdateCompactionUpdate{Status: acp1.CompactionStatusInProgress}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update:    acp2.NewSessionUpdate(acp2.SessionUpdateCompactionUpdate{Status: optional.Of(acp2.CompactionStatusInProgress)}),
			},
			want: CompactionUpdate{Status: CompactionInProgress},
		},
		{
			name: "prompt_suggestions_present",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdatePromptSuggestionsUpdate{
					Suggestions: []acp1.PromptSuggestion{{Prompt: []acp1.ContentBlock{acp1.TextBlock("Run tests")}}},
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdatePromptSuggestionsUpdate{
					Suggestions: []acp2.PromptSuggestion{{Prompt: []acp2.ContentBlock{acp2.TextBlock("Run tests")}}},
				}),
			},
			want: PromptSuggestionsUpdate{HasSuggestions: true, First: "Run tests"},
		},
		{
			name: "prompt_suggestions_empty",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update:    acp1.NewSessionUpdate(acp1.SessionUpdatePromptSuggestionsUpdate{}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update:    acp2.NewSessionUpdate(acp2.SessionUpdatePromptSuggestionsUpdate{}),
			},
			want: PromptSuggestionsUpdate{HasSuggestions: false, First: ""},
		},
		{
			name: "subagent_running",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateSubagentUpdate{
					SessionID:   "sub-1",
					Title:       optional.Of("Helper"),
					Description: optional.Of("Searching"),
					State:       optional.Of(acp1.NewStateUpdate(acp1.StateUpdateRunning{})),
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateSubagentUpdate{
					SessionID:   "sub-1",
					Title:       optional.Of("Helper"),
					Description: optional.Of("Searching"),
					State:       optional.Of(acp2.NewStateUpdate(acp2.StateUpdateRunning{})),
				}),
			},
			want: SubagentUpdate{SessionID: "sub-1", Title: "Helper", Description: "Searching", Running: ptr(true)},
		},
		{
			name: "subagent_idle",
			v1: &acp1.SessionNotification{
				SessionID: "s1",
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateSubagentUpdate{
					SessionID: "sub-1",
					State:     optional.Of(acp1.NewStateUpdate(acp1.StateUpdateIdle{})),
				}),
			},
			v2: &acp2.UpdateSessionNotification{
				SessionID: "s1",
				Update: acp2.NewSessionUpdate(acp2.SessionUpdateSubagentUpdate{
					SessionID: "sub-1",
					State:     optional.Of(acp2.NewStateUpdate(acp2.StateUpdateIdle{})),
				}),
			},
			want: SubagentUpdate{SessionID: "sub-1", Running: ptr(false)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			u1, ok1 := NormalizeV1Update(tc.v1)
			u2, ok2 := NormalizeV2Update(tc.v2)
			if !ok1 || !ok2 {
				t.Fatalf("ok1=%v ok2=%v, want both true", ok1, ok2)
			}
			if u1.SessionID != "s1" || u2.SessionID != "s1" {
				t.Fatalf("session IDs = (%q, %q), want s1", u1.SessionID, u2.SessionID)
			}
			if u1.Version != Version1 || u2.Version != Version2 {
				t.Fatalf("versions = (%q, %q), want (v1, v2)", u1.Version, u2.Version)
			}
			if !reflect.DeepEqual(u1.Body, tc.want) {
				t.Fatalf("v1 body = %#v, want %#v", u1.Body, tc.want)
			}
			if !reflect.DeepEqual(u2.Body, tc.want) {
				t.Fatalf("v2 body = %#v, want %#v", u2.Body, tc.want)
			}
			if !reflect.DeepEqual(u1.Body, u2.Body) {
				t.Fatalf("v1/v2 parity mismatch:\nv1: %#v\nv2: %#v", u1.Body, u2.Body)
			}
		})
	}
}

func TestVersionSpecificUpdatesAndDecodeJSON(t *testing.T) {
	t.Parallel()

	// Nil params return ok=false.
	if _, ok := NormalizeV1Update(nil); ok {
		t.Fatal("NormalizeV1Update(nil) should return false")
	}
	if _, ok := NormalizeV2Update(nil); ok {
		t.Fatal("NormalizeV2Update(nil) should return false")
	}

	// v1 legacy Plan + CurrentModeUpdate + ToolCall.
	u1Plan, ok := NormalizeV1Update(&acp1.SessionNotification{
		SessionID: "s1",
		Update: acp1.NewSessionUpdate(acp1.SessionUpdatePlan{
			Entries: []acp1.PlanEntry{{Content: "task", Priority: acp1.PlanEntryPriorityLow, Status: acp1.PlanEntryStatusPending}},
		}),
	})
	if !ok || !reflect.DeepEqual(u1Plan.Body, PlanUpdate{PlanID: "plan", Entries: []acp.PlanEntry{{Content: "task", Priority: "low", Status: "pending"}}}) {
		t.Fatalf("v1 Plan = %#v (ok=%v)", u1Plan, ok)
	}
	u1Mode, ok := NormalizeV1Update(&acp1.SessionNotification{
		SessionID: "s1",
		Update:    acp1.NewSessionUpdate(acp1.SessionUpdateCurrentModeUpdate{CurrentModeID: "plan"}),
	})
	if !ok || !reflect.DeepEqual(u1Mode.Body, CurrentModeUpdate{ModeID: "plan"}) {
		t.Fatalf("v1 CurrentModeUpdate = %#v (ok=%v)", u1Mode, ok)
	}
	u1TC, ok := NormalizeV1Update(&acp1.SessionNotification{
		SessionID: "s1",
		Update: acp1.NewSessionUpdate(acp1.SessionUpdateToolCall{
			ToolCallID: "t1",
			Title:      "Run shell",
			Locations:  []acp1.ToolCallLocation{{Path: "main.go"}},
		}),
	})
	if !ok || u1TC.Body.(ToolCallUpdate).Title != "Run shell" || !slices.Equal(u1TC.Body.(ToolCallUpdate).Locations, []string{"main.go"}) {
		t.Fatalf("v1 ToolCall = %#v (ok=%v)", u1TC, ok)
	}

	// v2 AgentMessage replace + AgentThought replace + ToolCallContentChunk.
	u2Msg, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessage{
			MessageID: "m2",
			Content: optional.Of([]acp2.ContentBlock{
				acp2.TextBlock("final answer"),
				acp2.NewContentBlock(acp2.ContentBlockImage{MIMEType: "image/jpeg", Data: "ZGF0YQ=="}),
				acp2.NewContentBlock(acp2.ContentBlockImage{MIMEType: "image/png", Data: ""}), // skipped
			}),
		}),
	})
	wantMsg := AgentMessageReplace{
		MessageID: "m2",
		Text:      "final answer",
		Images:    []ImageData{{MIMEType: "image/jpeg", Data: "ZGF0YQ=="}},
	}
	if !ok || !reflect.DeepEqual(u2Msg.Body, wantMsg) {
		t.Fatalf("v2 AgentMessage = %#v (ok=%v), want %#v", u2Msg.Body, ok, wantMsg)
	}

	u2Thought, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateAgentThought{
			Content: optional.Of([]acp2.ContentBlock{acp2.TextBlock("deep thought")}),
		}),
	})
	if !ok || !reflect.DeepEqual(u2Thought.Body, AgentThoughtReplace{Text: "deep thought"}) {
		t.Fatalf("v2 AgentThought = %#v (ok=%v)", u2Thought.Body, ok)
	}

	u2Chunk, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateToolCallContentChunk{
			ToolCallID: "t2",
			Content:    acp2.NewToolCallContent(acp2.ToolCallContentContent{Content: acp2.TextBlock("chunk")}),
		}),
	})
	wantChunk := ToolCallUpdate{ID: "t2", ContentText: "chunk", AppendContent: true}
	if !ok || !reflect.DeepEqual(u2Chunk.Body, wantChunk) {
		t.Fatalf("v2 ToolCallContentChunk = %#v, want %#v", u2Chunk.Body, wantChunk)
	}

	// v2 TerminalUpdate + TerminalOutputChunk.
	enc := base64.StdEncoding.EncodeToString([]byte("hello term"))
	code := int64(7)
	u2Term, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateTerminalUpdate{
			TerminalID: "term-9",
			Output:     optional.Of(acp2.TerminalOutput{Data: enc}),
			ExitStatus: optional.Of(acp2.TerminalExitStatus{ExitCode: &code}),
		}),
	})
	if !ok {
		t.Fatal("v2 TerminalUpdate returned ok=false")
	}
	tu := u2Term.Body.(TerminalUpdate)
	if tu.TerminalID != "term-9" || !tu.HasOutput || string(tu.Output) != "hello term" || tu.ExitCode == nil || *tu.ExitCode != 7 {
		t.Fatalf("v2 TerminalUpdate = %#v", tu)
	}
	u2Out, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update:    acp2.NewSessionUpdate(acp2.SessionUpdateTerminalOutputChunk{TerminalID: "term-9", Data: enc}),
	})
	if !ok || string(u2Out.Body.(TerminalOutputChunk).Data) != "hello term" {
		t.Fatalf("v2 TerminalOutputChunk = %#v (ok=%v)", u2Out, ok)
	}
	if _, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update:    acp2.NewSessionUpdate(acp2.SessionUpdateTerminalOutputChunk{TerminalID: "term-9", Data: "!!!not-base64!!!"}),
	}); ok {
		t.Fatal("invalid base64 TerminalOutputChunk should return ok=false")
	}

	// v2 StateUpdate variants: Running, EndTurn, Cancelled, Error(AuthRequired).
	uRun, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update:    acp2.NewSessionUpdate(acp2.SessionUpdateStateUpdate{Value: acp2.NewStateUpdate(acp2.StateUpdateRunning{})}),
	})
	if !ok || !uRun.Body.(StateUpdate).Running {
		t.Fatalf("v2 StateUpdateRunning = %#v", uRun)
	}
	uIdle, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateStateUpdate{
			Value: acp2.NewStateUpdate(acp2.StateUpdateIdle{
				Value: acp2.NewIdleStateUpdate(acp2.IdleStateUpdateError{
					Error: &acp2.Error{Code: acp2.ErrorCodeAuthenticationRequired, Message: "login please"},
				}),
			}),
		}),
	})
	if !ok {
		t.Fatal("v2 StateUpdateIdle(Error) returned ok=false")
	}
	idle := uIdle.Body.(StateUpdate).Idle
	if idle == nil || idle.Error == nil || !idle.Error.AuthRequired || idle.Error.Message != "login please" {
		t.Fatalf("v2 Idle error = %#v", idle)
	}

	uCancel, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateStateUpdate{
			Value: acp2.NewStateUpdate(acp2.StateUpdateIdle{
				Value: acp2.NewIdleStateUpdate(acp2.IdleStateUpdateCancelled{}),
			}),
		}),
	})
	if !ok || !uCancel.Body.(StateUpdate).Idle.Cancelled {
		t.Fatalf("v2 StateUpdateIdle(Cancelled) = %#v", uCancel)
	}

	// DecodeUpdateJSON for v1, v2, and unknown version.
	rawV1, err := jsonv2.Marshal(&acp1.SessionNotification{
		SessionID: "s1",
		Update:    acp1.NewSessionUpdate(acp1.SessionUpdateAgentMessageChunk{Content: acp1.TextBlock("wire-v1")}),
	})
	if err != nil {
		t.Fatal(err)
	}
	dec1, ok, err := DecodeUpdateJSON(Version1, rawV1)
	if err != nil || !ok || dec1.Body.(AgentMessageChunk).Text != "wire-v1" {
		t.Fatalf("DecodeUpdateJSON(v1) = (%#v, %v, %v)", dec1, ok, err)
	}
	rawV2, err := jsonv2.Marshal(&acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update:    acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{MessageID: "m1", Content: acp2.TextBlock("wire-v2")}),
	})
	if err != nil {
		t.Fatal(err)
	}
	dec2, ok, err := DecodeUpdateJSON(Version2, rawV2)
	if err != nil || !ok || dec2.Body.(AgentMessageChunk).Text != "wire-v2" {
		t.Fatalf("DecodeUpdateJSON(v2) = (%#v, %v, %v)", dec2, ok, err)
	}
	if _, _, err := DecodeUpdateJSON("v99", rawV2); err == nil {
		t.Fatal("DecodeUpdateJSON(v99) expected error")
	}
}

type recordingHandler struct {
	updates []SessionUpdate
	perms   []PermissionRequest
	dec     PermissionDecision
}

func (h *recordingHandler) OnSessionUpdate(_ context.Context, u SessionUpdate) error {
	h.updates = append(h.updates, u)
	return nil
}

func (h *recordingHandler) OnRequestPermission(_ context.Context, req PermissionRequest) PermissionDecision {
	h.perms = append(h.perms, req)
	return h.dec
}

func TestClientAdapters(t *testing.T) {
	t.Parallel()

	h := &recordingHandler{dec: PermissionDecision{SelectedID: "allow-once"}}
	c1 := NewV1Client(h)
	c2 := NewV2Client(h)

	if err := c1.SessionUpdate(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := c2.SessionUpdate(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := c1.SessionUpdate(t.Context(), &acp1.SessionNotification{
		SessionID: "s1",
		Update:    acp1.NewSessionUpdate(acp1.SessionUpdateAgentMessageChunk{Content: acp1.TextBlock("a")}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := c2.SessionUpdate(t.Context(), &acp2.UpdateSessionNotification{
		SessionID: "s2",
		Update:    acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{MessageID: "m", Content: acp2.TextBlock("b")}),
	}); err != nil {
		t.Fatal(err)
	}
	if len(h.updates) != 2 || h.updates[0].Version != Version1 || h.updates[1].Version != Version2 {
		t.Fatalf("updates = %#v", h.updates)
	}

	r1, err := c1.RequestPermission(t.Context(), &acp1.RequestPermissionRequest{
		ToolCall: acp1.ToolCallUpdate{ToolCallID: "tc1"},
		Options:  []acp1.PermissionOption{{OptionID: "allow-once", Kind: acp1.PermissionOptionKindAllowOnce}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sel, ok := r1.Outcome.Variant().(acp1.RequestPermissionOutcomeSelected); !ok || sel.OptionID != "allow-once" {
		t.Fatalf("v1 response = %#v", r1)
	}
	r2, err := c2.RequestPermission(t.Context(), &acp2.RequestPermissionRequest{
		Options: []acp2.PermissionOption{{OptionID: "allow-once", Kind: acp2.PermissionOptionKindAllowOnce}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sel, ok := r2.Outcome.Variant().(acp2.RequestPermissionOutcomeSelected); !ok || sel.OptionID != "allow-once" {
		t.Fatalf("v2 response = %#v", r2)
	}
}

// Both versions report tokens the same way, with only the total required and
// cached input counted within the input.
func TestNormalizeTokenUsage(t *testing.T) {
	n := func(v uint64) *uint64 { return &v }
	for name, tc := range map[string]struct {
		total                 uint64
		input, output, cached *uint64
		want                  TokenUsage
	}{
		"all counts":        {120, n(100), n(20), n(70), TokenUsage{Input: 30, CachedInput: 70, Output: 20}},
		"no cache":          {120, n(100), n(20), nil, TokenUsage{Input: 100, Output: 20}},
		"no output":         {120, n(100), nil, nil, TokenUsage{Input: 100, Output: 20}},
		"no input":          {120, nil, n(20), n(70), TokenUsage{Input: 30, CachedInput: 70, Output: 20}},
		"total alone":       {120, nil, nil, nil, TokenUsage{Input: 120}},
		"total too small":   {5, n(100), nil, nil, TokenUsage{Input: 100}},
		"cache over input":  {120, n(100), n(20), n(900), TokenUsage{CachedInput: 100, Output: 20}},
		"nothing was spent": {},
	} {
		t.Run(name, func(t *testing.T) {
			v1, ok := NormalizeV1Update(&acp1.SessionNotification{SessionID: "s", Update: acp1.NewSessionUpdate(acp1.SessionUpdateTokenUsage{
				Usage: acp1.Usage{TotalTokens: tc.total, InputTokens: tc.input, OutputTokens: tc.output, CachedReadTokens: tc.cached},
			})})
			if !ok || v1.Body != tc.want {
				t.Errorf("v1 = %#v, want %#v", v1.Body, tc.want)
			}
			v2, ok := NormalizeV2Update(&acp2.UpdateSessionNotification{SessionID: "s", Update: acp2.NewSessionUpdate(acp2.SessionUpdateTokenUsage{
				Usage: acp2.Usage{TotalTokens: tc.total, InputTokens: tc.input, OutputTokens: tc.output, CachedReadTokens: tc.cached},
			})})
			if !ok || v2.Body != tc.want {
				t.Errorf("v2 = %#v, want %#v", v2.Body, tc.want)
			}
		})
	}
}
