package daemon

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"
	"github.com/ironpark/mako/internal/wire/corewire"
)

func TestACPCheckpointRoundTrip(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) {
			b := &acpBridge{protoVersion: version, agent: &router.Agent{}}
			b.acpSessionID.Store("session-17")
			b.supportsRes, b.supportsFork = true, true
			if version == "v1" {
				a := &fakeACPV1Agent{sessions: make(map[acp1.SessionID]bool)}
				b.agent.V1Init, _ = a.Initialize(t.Context(), nil)
				b.agent.V1Init.AgentCapabilities.SessionCapabilities.Delete = &acp1.SessionDeleteCapabilities{}
				b.supportsDel = true
				s, _ := a.NewSession(t.Context(), &acp1.NewSessionRequest{})
				b.applyV1Modes(s.Modes)
				b.applyV1ConfigOptions(s.ConfigOptions)
				var effort []acp1.SessionConfigOption
				if err := jsonv2.Unmarshal([]byte(`[{"type":"select","id":"deliberation","category":"thought_level","currentValue":"high","options":[{"group":"g","name":"Group","options":[{"value":"high","name":"High"}]}]}]`), &effort); err != nil {
					t.Fatal(err)
				}
				b.applyV1ConfigOptions(effort)
				b.applyV1Commands([]acp1.AvailableCommand{{Name: "/review", Description: "Review changes", Input: &acp1.AvailableCommandInput{Hint: "file"}}})
			} else {
				a := &fakeACPV2Agent{sessions: make(map[acp2.SessionID]bool)}
				b.agent.V2Init, _ = a.Initialize(t.Context(), nil)
				b.supportsCls = true
				s, _ := a.NewSession(t.Context(), &acp2.NewSessionRequest{})
				b.applyV2ConfigOptions(s.ConfigOptions)
				s.AvailableCommands = append(s.AvailableCommands, acp2.NewAvailableCommand(acp2.AvailableCommandCommand{
					Name: "explain", Description: "Explain a file", Input: acp2.NewAvailableCommandInput(acp2.AvailableCommandInputText{Hint: "file"}),
				}))
				b.applyV2Commands(s.AvailableCommands)
			}
			// Supply the exact initialize result, including extensions that the
			// linked SDK cannot represent in its generated response structs.
			raw, err := b.checkpointInitRaw()
			if err != nil {
				t.Fatal(err)
			}
			raw = append(bytes.Clone(raw[:len(raw)-1]), []byte(`,"x-vendor":{"arbitrary":true},"authMethods":[{"id":"device","name":"Device","type":"agent"}]}`)...)
			retainACPInitRaw(b.agent, raw)
			b.userMode = "plan"
			b.lastUsageMode, b.lastUsageModel, b.lastUsageEffort = b.currentMode, b.modelOpt.current, b.effortOpt.current
			b.seq, b.stepNum, b.curStep, b.curMsgID = 923, 9, "acp:9", "msg-83"
			b.curText.WriteString("partial answer")
			b.curThought.WriteString("partial thought")
			b.curImages = []string{"inline:image"}
			b.textIdx, b.thoughtIdx, b.toolBlockIdx = 2, 3, 7
			st := &acpToolState{id: "t1", name: "run", title: "Run tests", acpKind: "execute", makoKind: "shell", detail: "go test",
				rawInput: map[string]any{"argv": []any{"go", "test"}}, locations: []string{"somewhere"}, termID: "agent-terminal", emitted: true}
			st.content.WriteString("partial output")
			b.tools = map[string]*acpToolState{"t1": st, "finished": {id: "finished", emitted: true, finished: true}}
			output := &strings.Builder{}
			output.Write([]byte{0xff, 0x11})
			code := int32(42)
			b.v2Terms = map[string]*strings.Builder{"agent-terminal": output}
			b.v2TermCodes = map[string]*int32{"agent-terminal": &code}
			b.v2TermOrder = []string{"agent-terminal"}

			p := b.captureACPCheckpoint(19)
			if p.Seq != 19 || !bytes.Equal(p.InitRaw, raw) {
				t.Fatalf("capture lost sequence or raw initialization: %+v", p)
			}
			wire, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			var decoded corewire.ACPCheckpointPayload
			if err := json.Unmarshal(wire, &decoded); err != nil {
				t.Fatal(err)
			}
			got := &acpBridge{}
			if err := got.restoreACPCheckpoint(decoded); err != nil {
				t.Fatal(err)
			}
			if got.protoVersion != version || got.acpSessionID.Load() != b.acpSessionID.Load() ||
				got.supportsRes != b.supportsRes || got.supportsFork != b.supportsFork ||
				got.supportsCls != b.supportsCls || got.supportsDel != b.supportsDel {
				t.Fatal("identity or capabilities changed")
			}
			if !reflect.DeepEqual(got.legacyModes, b.legacyModes) || got.currentMode != b.currentMode || got.userMode != b.userMode ||
				!reflect.DeepEqual(got.modeOpt, b.modeOpt) || !reflect.DeepEqual(got.modelOpt, b.modelOpt) || !reflect.DeepEqual(got.effortOpt, b.effortOpt) ||
				!reflect.DeepEqual(got.discoveredModels(), b.discoveredModels()) ||
				!reflect.DeepEqual(got.availableCommands(), b.availableCommands()) {
				t.Fatal("restored controls differ")
			}
			if got.agent.V1Init != nil && len(got.agent.V1Init.AuthMethods) != 1 || got.agent.V2Init != nil && len(got.agent.V2Init.AuthMethods) != 1 {
				t.Fatal("authentication methods lost")
			}
			if got.curText.String() != "partial answer" || got.curThought.String() != "partial thought" || got.curStep != b.curStep ||
				got.tools["t1"].content.String() != "partial output" || !got.tools["finished"].finished || got.v2Terms["agent-terminal"].String() != output.String() {
				t.Fatal("open turn buffers differ")
			}
			again := got.captureACPCheckpoint(19)
			if !reflect.DeepEqual(again, decoded) {
				t.Fatalf("unstable checkpoint after restore\nwant %s\ngot  %+v", wire, again)
			}
			got.curText.WriteString(" continued")
			got.tools["t1"].content.WriteString(" completed")
			if b.curText.String() != "partial answer" || st.content.String() != "partial output" {
				t.Fatal("restored buffers alias source")
			}
		})
	}
}

func TestACPCheckpointRejectsDamagedSnapshot(t *testing.T) {
	b := &acpBridge{}
	b.acpSessionID.Store("prior")
	base := corewire.ACPCheckpointPayload{ProtocolVer: "v1", AgentSessID: "replacement", InitRaw: json.RawMessage(`{"protocolVersion":1}`), ControlState: json.RawMessage(`{}`)}
	for _, corrupt := range []func(*corewire.ACPCheckpointPayload){
		func(p *corewire.ACPCheckpointPayload) { p.ProtocolVer = "future" },
		func(p *corewire.ACPCheckpointPayload) { p.AgentSessID = "" },
		func(p *corewire.ACPCheckpointPayload) { p.InitRaw = json.RawMessage(`{"protocolVersion":2}`) },
		func(p *corewire.ACPCheckpointPayload) { p.ControlState = json.RawMessage(`{"configOptions":"bad"}`) },
		func(p *corewire.ACPCheckpointPayload) { p.OpenTurnState = json.RawMessage(`{"Tools":5}`) },
	} {
		p := base
		corrupt(&p)
		if b.restoreACPCheckpoint(p) == nil || b.acpSessionID.Load() != "prior" || b.agent != nil {
			t.Fatalf("damaged checkpoint applied: %+v", p)
		}
	}
}
