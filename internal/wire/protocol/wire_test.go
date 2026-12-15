package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Every Type constant names a body field, and every body field has one.
func TestEveryTypeHasABody(t *testing.T) {
	types := []Type{
		TypeHello, TypeWelcome, TypeError, TypeListNodes, TypeNodes, TypeWatch, TypeChanged, TypeAccess, TypeAccessInfo, TypeGetWorkspace, TypeWorkspace, TypeLayoutDecision,
		TypeListSess, TypeSessions, TypeOpenSession, TypeSessionInfo, TypeCloseSess, TypeRenameSess, TypeAnswerApproval, TypeSend, TypeAnswerQuestion, TypeAnswerDialog, TypeConfigureAgent, TypeSleepSession, TypeResumeSession, TypeSeeSession, TypeListCommands, TypeCommands,
		TypeAttach, TypeInput, TypeOutput, TypeResize, TypeSnapshot, TypeExited,
		TypeListDir, TypeDir, TypeWatchFiles, TypeFilesChanged, TypeReadFile, TypeFile, TypeWriteFile, TypeFileOp, TypeSearch, TypeSearchResult, TypeStageFile, TypeStaged, TypeTunnel, TypeTunneled,
		TypeGitStatus, TypeGitChanges, TypeGitDiff, TypeDiff, TypeGitLog, TypeGitHistory, TypeGitShow,
		TypeGitCommitInfo, TypeGitRun, TypeGitResult, TypeReadChat, TypeChat,
		TypeReadProjectAgents, TypeProjectAgents, TypeSetProjects, TypeProjects, TypeRelayAgentMessage, TypeAgentMessage, TypeWatchChat, TypeChatLive,
		TypeForgeList, TypeForgeItems, TypeForgeView, TypeForgeDetail, TypeForgeRun,
		TypeListDevices, TypeDevices, TypeBorrow, TypeLease, TypeGiveBack, TypeListLeases, TypeLeases, TypeClaim, TypeClaimed, TypeDeviceConn, TypeDeviceListen, TypeDeviceAccept,
		TypeListPlugins, TypePlugins, TypeInspectPlugin, TypePluginInspection, TypePluginAction, TypePluginDone, TypeWatchBlock, TypeBlockUpdate, TypeBlockEvent, TypeListAgentBlocks, TypeAgentBlocks,
		TypeListRegistries, TypeRegistries, TypeRegistryAction, TypeSearchPlugins, TypePluginListings, TypeInstallPlugin, TypePluginInstalled,
		TypeListPanels, TypePanels,
		TypeListAgentModels, TypeAgentModels, TypeInspectAgentHome, TypeAgentHomeInfo, TypeMigrateAgentHome, TypeAgentHomeMigrated,
		TypeRunAgentPrompt, TypeAgentPromptResult, TypeListProviders, TypeProviders, TypeProviderAction, TypeRunDecision, TypeDecisionResult,
		TypeSyncPluginDB, TypePluginSyncBundle,
		TypeSyncPluginConfig, TypePluginConfigSyncState, TypeSyncAgentConfig, TypeAgentSyncState,
		TypeRelaySpawnAgent, TypeRelayStopAgent,
		TypeReadAccountUsage, TypeAccountUsage, TypeRewindSession,
		TypeGoalAction,
		TypeListRoutines, TypeRoutines, TypeRoutineAction,
		TypeSubscribeSession, TypeHostSubscribed, TypeHostEvent, TypeSessionAction, TypeSessionActionResult,
		TypeListPolicies, TypeSetPolicies, TypePolicies,
		TypeRepoTrust, TypeRepoTrustInfo,
		TypeAskSideQuestion, TypeSideQuestionAnswer,
		TypeOMPAction, TypeOMPActionResult,
		TypeSwitchSessionAgent, TypeSwitchSessionAgentResult,
		TypeListMCPExtensionConfigs, TypeMCPExtensionConfigs,
		TypeTestSSHHost, TypeSSHHostTestResult,
		TypeInstallSSHHost, TypeSSHHostInstallEvent,
		TypeListMetaPrompts, TypeMetaPrompts,
		TypeSaveMetaPrompt, TypeMetaPromptSaved,
		TypeDeleteMetaPrompt, TypeMetaPromptDeleted,
		TypeRunMetaPrompt, TypeMetaPromptEvent,
		TypeMigrateMetaPrompts, TypeMetaPromptMigrationResult,
		TypeGetTextModel, TypeTextModelStatus, TypeSetTextModel, TypeTestTextModel, TypeTextModelTestResult,
		TypeGitScopedChanges, TypeGitScopedChangesResult,
		TypeGitDiffSearch, TypeGitDiffSearchResult,
		TypePromoteToWorktree, TypePromoteToWorktreeResult,
		TypeShutdownDaemon, TypeShutdownDaemonResult,
		TypeCaptureSession, TypeCapturedScreen, TypeWaitSession,
		TypeBranchSessionFromTurn, TypeBranchSessionResult,
		TypeListWorktreeLeftovers, TypeWorktreeLeftovers,
		TypeResolveWorktreeLeftover, TypeResolveWorktreeLeftoverResult,
		TypeReadUsageAnalytics, TypeUsageAnalytics,
		TypeListCoreProcesses, TypeCoreProcesses, TypeKillCoreProcess, TypeKillCoreProcessResult,
		TypeWatchMessages, TypeSessionMessages, TypeSendAgentMessage,
		TypeListSessionProcesses, TypeSessionProcesses, TypeKillSessionProcess, TypeKillSessionProcessResult,
		TypeOpenTarget, TypeOpenTargetResult, TypeWatchOpenTargets, TypeOpenTargetEvent,
		TypeRunDoctor, TypeDoctorReport, TypeExportDiagnosticBundle, TypeDiagnosticBundleResult,
		TypeListExternalACPSessions, TypeExternalACPSessions, TypeImportExternalACPSession, TypeImportedExternalACPSession,
		TypeForwardDial, TypeForwardConnected, TypeRemoteForwardListen, TypeRemoteForwardEvent, TypeRemoteForwardAccept,
		TypeDetectSessionPorts, TypeDetectedSessionPorts, TypeForwardSSHAgent,
		TypeListCustomActions, TypeCustomActions, TypeRunCustomAction, TypeCustomActionResult,
		TypeWatchActionPrompts, TypeActionPromptEvent, TypeAnswerActionPrompt, TypeAnswerActionPromptResult,
		TypeWatchClientActions, TypeClientActionRequest, TypeClientActionReply,
		TypeListConnectedClients, TypeConnectedClients,
		TypeTriggerClientAction, TypeTriggerClientActionResult,
		TypeClientActionRegistered,
	}
	for _, typ := range types {
		if _, ok := bodyFields[typ]; !ok {
			t.Errorf("no body field for %q", typ)
		}
	}
	if len(bodyFields) != len(types) {
		t.Errorf("%d body fields for %d types", len(bodyFields), len(types))
	}
}

// A message crosses the wire whole, and comes back as the type's message.
func TestAMessageRoundTrips(t *testing.T) {
	code := int64(3)
	sent := &SessionInfo{
		Id: "s", NodeId: "n", Agent: "claude", Command: []string{"claude", "-c"}, State: StateExited,
		Cols: 80, Rows: 24, StartedAt: timestamppb.Now(), ExitCode: &code,
		Approval: &Approval{Id: "a", Tool: "Bash", Since: timestamppb.Now()},
		Worktree: &Worktree{Repo: "/r", Branch: "b"},
	}
	env, err := Encode(TypeSessionInfo, "req-1", sent)
	if err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	if err := WriteFrame(&wire, env, false); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(&wire)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type() != TypeSessionInfo || got.GetId() != "req-1" {
		t.Fatalf("read back as %q, id %q", got.Type(), got.GetId())
	}
	info, err := Body[*SessionInfo](got)
	if err != nil || !proto.Equal(info, sent) {
		t.Fatalf("got %v, %v; want %v", info, err, sent)
	}
	if _, err := Body[*Node](got); err == nil {
		t.Fatal("a session's info read as a node")
	}
}

func TestWaitSessionRoundTrip(t *testing.T) {
	req := &WaitSession{NodeId: "node-a", SessionId: "sess-1"}
	env, err := Encode(TypeWaitSession, "wait-1", req)
	if err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	if err := WriteFrame(&wire, env, false); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(&wire)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type() != TypeWaitSession || got.GetId() != "wait-1" {
		t.Fatalf("read back as %q, id %q", got.Type(), got.GetId())
	}
	decoded, err := Body[*WaitSession](got)
	if err != nil || !proto.Equal(decoded, req) {
		t.Fatalf("got %v, %v; want %v", decoded, err, req)
	}
}

func TestOpenTargetMessagesRoundTrip(t *testing.T) {
	cases := []struct {
		typ Type
		id  string
		msg proto.Message
	}{
		{
			typ: TypeOpenTarget,
			id:  "open-1",
			msg: &OpenTarget{
				NodeId:         "node-a",
				SessionId:      "sess-1",
				OriginNodeId:   "node-b",
				OriginNodeName: "devbox",
				Kind:           OpenKindURL,
				Target:         "http://localhost:3000/oauth/callback?code=abc",
				NoTunnel:       false,
				EventId:        "ev-1",
				Hops:           1,
			},
		},
		{
			typ: TypeOpenTargetResult,
			id:  "open-1",
			msg: &OpenTargetResult{
				Delivered:   true,
				Subscribers: 2,
				EventId:     "ev-1",
			},
		},
		{
			typ: TypeWatchOpenTargets,
			id:  "watch-open-1",
			msg: &WatchOpenTargets{
				NodeId:    "node-b",
				SessionId: "sess-1",
				LocalOnly: true,
			},
		},
		{
			typ: TypeOpenTargetEvent,
			id:  "watch-open-1",
			msg: &OpenTargetEvent{
				EventId:        "ev-1",
				SessionId:      "sess-1",
				OriginNodeId:   "node-b",
				OriginNodeName: "devbox",
				Kind:           OpenKindFile,
				Target:         "/tmp/report.pdf",
				NoTunnel:       true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(string(tc.typ), func(t *testing.T) {
			env, err := Encode(tc.typ, tc.id, tc.msg)
			if err != nil {
				t.Fatalf("Encode(%s): %v", tc.typ, err)
			}
			var wire bytes.Buffer
			if err := WriteFrame(&wire, env, false); err != nil {
				t.Fatalf("WriteFrame: %v", err)
			}
			got, err := ReadFrame(&wire)
			if err != nil {
				t.Fatalf("ReadFrame: %v", err)
			}
			if got.Type() != tc.typ || got.GetId() != tc.id {
				t.Fatalf("got type=%q id=%q, want %q %q", got.Type(), got.GetId(), tc.typ, tc.id)
			}
			decoded, err := Body[proto.Message](got)
			if err != nil || !proto.Equal(decoded, tc.msg) {
				t.Fatalf("decoded = %v (%v), want %v", decoded, err, tc.msg)
			}
		})
	}
}

func TestMetaPromptMessagesRoundTrip(t *testing.T) {
	defVal := "main"
	cases := []struct {
		typ Type
		id  string
		msg proto.Message
	}{
		{
			typ: TypeListMetaPrompts,
			id:  "mp-list",
			msg: &ListMetaPrompts{
				NodeId:           "node-1",
				SessionId:        "sess-1",
				ProjectDir:       "/repo",
				IncludeContent:   true,
				IncludeShadowed:  true,
				IncludeMigration: true,
			},
		},
		{
			typ: TypeMetaPrompts,
			id:  "mp-list-res",
			msg: &MetaPrompts{
				Items: []*MetaPromptInfo{{
					Name:             "review",
					Scope:            "project",
					Description:      "Review changes",
					Agents:           []string{"claude"},
					Tags:             []string{"git", "review"},
					Mode:             "prompt",
					Args:             []*MetaPromptArg{{Name: "branch", Type: "branch", Required: false, DefaultValue: &defVal, Options: []string{"main", "dev"}, Rest: false}},
					Content:          []byte("---\ndescription: Review changes\n---\nHello"),
					Path:             "/repo/.mako/meta-prompts/review.md",
					Sha256:           "deadbeef",
					NeedsTrust:       true,
					Trusted:          false,
					RepoRoot:         "/repo",
					RelPath:          ".mako/meta-prompts/review.md",
					OverridesBuiltin: false,
					ShadowedBy:       "",
					ParseError:       "",
				}},
				MigrationItems: []*MigrationItemInfo{{
					Kind:        "meta-prompt",
					Name:        "old",
					Path:        "/home/.mako/templates/old.md",
					Status:      "needs_agent",
					Original:    "raw",
					Diagnostics: []string{"unsupported directive"},
				}},
			},
		},
		{
			typ: TypeSaveMetaPrompt,
			id:  "mp-save",
			msg: &SaveMetaPrompt{
				NodeId:     "node-1",
				ProjectDir: "/repo",
				Scope:      "user",
				Name:       "review",
				Content:    []byte("hi"),
				Replace:    true,
				CheckOnly:  true,
			},
		},
		{
			typ: TypeMetaPromptSaved,
			id:  "mp-saved",
			msg: &MetaPromptSaved{Item: &MetaPromptInfo{Name: "review", Scope: "user"}},
		},
		{
			typ: TypeDeleteMetaPrompt,
			id:  "mp-del",
			msg: &DeleteMetaPrompt{NodeId: "node-1", ProjectDir: "/repo", Scope: "project", Name: "review"},
		},
		{
			typ: TypeMetaPromptDeleted,
			id:  "mp-deleted",
			msg: &MetaPromptDeleted{Name: "review", Scope: "project"},
		},
		{
			typ: TypeRunMetaPrompt,
			id:  "mp-run",
			msg: &RunMetaPrompt{
				NodeId:     "node-1",
				SessionId:  "sess-1",
				ProjectDir: "/repo",
				Name:       "review",
				Source:     []byte("hi"),
				Args:       "main",
				Builtins:   map[string]string{"agent": "claude"},
				DryRun:     true,
			},
		},
		{
			typ: TypeMetaPromptEvent,
			id:  "mp-ev",
			msg: &MetaPromptEvent{
				Done:    true,
				Message: "finished",
				Output:  "result",
				Mode:    "workflow",
				Spawned: []*SessionInfo{{Id: "s-2", Agent: "claude"}},
				Trace:   []*MetaPromptTrace{{Method: "mako.git.status", Summary: "clean", Stubbed: false, DurationMs: 12}},
				UntrustedFile: &TrustedFile{
					Root:    "/repo",
					Path:    ".mako/meta-prompts/review.md",
					Sha256:  "abc",
					Trusted: false,
				},
			},
		},
		{
			typ: TypeMigrateMetaPrompts,
			id:  "mp-mig",
			msg: &MigrateMetaPrompts{NodeId: "node-1", DryRun: true, Force: false},
		},
		{
			typ: TypeMetaPromptMigrationResult,
			id:  "mp-mig-res",
			msg: &MetaPromptMigrationResult{
				Items: []*MigrationItemInfo{{Kind: "meta-prompt", Name: "old", Status: "migrated"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.typ), func(t *testing.T) {
			env, err := Encode(tc.typ, tc.id, tc.msg)
			if err != nil {
				t.Fatalf("Encode(%s): %v", tc.typ, err)
			}
			var wire bytes.Buffer
			if err := WriteFrame(&wire, env, false); err != nil {
				t.Fatalf("WriteFrame: %v", err)
			}
			got, err := ReadFrame(&wire)
			if err != nil {
				t.Fatalf("ReadFrame: %v", err)
			}
			if got.Type() != tc.typ || got.GetId() != tc.id {
				t.Fatalf("got type=%q id=%q, want %q %q", got.Type(), got.GetId(), tc.typ, tc.id)
			}
			decoded, err := Body[proto.Message](got)
			if err != nil || !proto.Equal(decoded, tc.msg) {
				t.Fatalf("decoded = %v (%v), want %v", decoded, err, tc.msg)
			}
		})
	}
}

// A message that is not the type's is refused, and nil sends it empty.
func TestEncodeChecksTheMessage(t *testing.T) {
	if _, err := Encode(TypeHello, "", &Welcome{}); err == nil || !strings.Contains(err.Error(), "Hello") {
		t.Fatalf("encode a welcome as a hello: %v", err)
	}
	if _, err := Encode("no_such_type", "", nil); err == nil {
		t.Fatal("encoded a type with no message")
	}
	env, err := Encode(TypeListNodes, "", nil)
	if err != nil || env.Type() != TypeListNodes {
		t.Fatalf("empty list_nodes: %v %q", err, env.Type())
	}
}

// A frame from a newer peer, whose body this build does not know, reads
// back with no type for the daemon to answer as unsupported.
func TestAnUnknownBodyReadsAsNoType(t *testing.T) {
	body := protowire.AppendTag(nil, 999, protowire.BytesType)
	body = protowire.AppendBytes(body, []byte("future"))
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	env, err := ReadFrame(bytes.NewReader(append(frame, body...)))
	if err != nil || env.Type() != "" {
		t.Fatalf("unknown body read as %q, %v", env.Type(), err)
	}
}

// A frame longer than the limit is refused before it is read.
func TestAnOversizeFrameIsRefused(t *testing.T) {
	frame := binary.BigEndian.AppendUint32(nil, MaxFrameSize+1)
	if _, err := ReadFrame(bytes.NewReader(frame)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversize frame: %v", err)
	}
	env, _ := Encode(TypeOutput, "", &Output{Data: make([]byte, MaxFrameSize)})
	if err := WriteFrame(&bytes.Buffer{}, env, false); err == nil {
		t.Fatal("wrote an oversize frame")
	}
}

// Output's bytes are carried as they are, without a JSON or base64 layer.
func TestOutputIsCarriedRaw(t *testing.T) {
	data := bytes.Repeat([]byte("\x1b[31mhello\r\n"), 1000)
	env, _ := Encode(TypeOutput, "", &Output{SessionId: "s", Data: data})
	var wire bytes.Buffer
	if err := WriteFrame(&wire, env, false); err != nil {
		t.Fatal(err)
	}
	if overhead := wire.Len() - len(data); overhead > 32 {
		t.Fatalf("%d bytes of output took %d on the wire", len(data), wire.Len())
	}
	got, _ := ReadFrame(&wire)
	ev, ok := StreamEventOf(got)
	if !ok || ev.Kind != EventOutput || !bytes.Equal(ev.Data, data) {
		t.Fatalf("output event %v %v", ok, ev)
	}
}

// A frame between daemons that compresses well goes compressed, and reads
// back the same; one that does not, and a small one, go as they are.
func TestAFrameGoesPackedWhenThatSaves(t *testing.T) {
	text := []byte(strings.Repeat("func main() { fmt.Println(\"hello\") }\n", 400))
	noise := make([]byte, 16<<10)
	rand.Read(noise)
	for _, c := range []struct {
		name   string
		data   []byte
		packed bool
	}{
		{"text", text, true},
		{"small", []byte("hi"), false},
		{"noise", noise, false},
	} {
		env, _ := Encode(TypeFile, "", &File{Path: "/f", Data: c.data})
		var wire bytes.Buffer
		if err := WriteFrame(&wire, env, true); err != nil {
			t.Fatal(err)
		}
		if packed := binary.BigEndian.Uint32(wire.Bytes())&packedBit != 0; packed != c.packed {
			t.Errorf("%s: packed %v, want %v", c.name, packed, c.packed)
		}
		got, err := ReadFrame(&wire)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if f := got.GetFile(); !bytes.Equal(f.GetData(), c.data) {
			t.Errorf("%s: read back %d bytes, want %d", c.name, len(f.GetData()), len(c.data))
		}
	}
}

// A compressed frame that would grow past the limit is refused.
func TestAPackedFrameIsHeldToTheLimit(t *testing.T) {
	big := Compress(make([]byte, MaxFrameSize+1))
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(big))|packedBit)
	if _, err := ReadFrame(bytes.NewReader(append(frame, big...))); err == nil {
		t.Fatal("a frame unpacking past the limit was read")
	}
}

// Frames copied for a front-end come plain, whichever form they came in.
func TestUnpackedFramesComePlain(t *testing.T) {
	text := []byte(strings.Repeat("output of a session\r\n", 500))
	var wire bytes.Buffer
	for _, pack := range []bool{true, false, true} {
		env, _ := Encode(TypeOutput, "", &Output{SessionId: "s", Data: text})
		if err := WriteFrame(&wire, env, pack); err != nil {
			t.Fatal(err)
		}
	}
	var plain bytes.Buffer
	if err := UnpackFrames(&plain, &wire); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if binary.BigEndian.Uint32(plain.Bytes())&packedBit != 0 {
			t.Fatalf("frame %d came packed", i)
		}
		env, err := ReadFrame(&plain)
		if err != nil || !bytes.Equal(env.GetOutput().GetData(), text) {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	if plain.Len() != 0 {
		t.Fatalf("%d bytes left over", plain.Len())
	}
}

// Frames streamed to a daemon that asked for them come plain to its
// front-end, between frames that came packed alone or plain, the large
// and the empty as well as the small.
func TestStreamedFramesComePlain(t *testing.T) {
	large := make([]byte, 600<<10) // spans several of zstd's blocks
	rand.Read(large[:len(large)/2])
	outputs := [][]byte{[]byte("a"), large, nil, []byte(strings.Repeat("\x1b[2K\rworking\r\n", 300)), []byte("b")}
	p := NewPacker()
	var wire bytes.Buffer
	for i, data := range outputs {
		env, _ := Encode(TypeOutput, "", &Output{SessionId: "s", Data: data})
		var err error
		if i == 2 {
			err = WriteFrame(&wire, env, true) // a plain frame between
		} else {
			err = WriteStreamed(&wire, env, p)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ReadFrame(bytes.NewReader(wire.Bytes())); err == nil {
		t.Fatal("a streamed frame was read without its stream")
	}
	var plain bytes.Buffer
	if err := UnpackFrames(&plain, &wire); err != nil {
		t.Fatal(err)
	}
	for i, data := range outputs {
		env, err := ReadFrame(&plain)
		if err != nil || !bytes.Equal(env.GetOutput().GetData(), data) {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	if plain.Len() != 0 {
		t.Fatalf("%d bytes left over", plain.Len())
	}
}

// A streamed frame that says it holds more than it does, or holds more
// than it says, is refused.
func TestAStreamedFrameHoldsItsEnvelope(t *testing.T) {
	env, _ := Encode(TypeOutput, "", &Output{SessionId: "s", Data: []byte("hello")})
	plain, _ := proto.Marshal(env)
	short, _ := NewPacker().pack(nil, plain)
	_, k := binary.Uvarint(short)
	short = append(binary.AppendUvarint(nil, uint64(len(plain)+1)), short[k:]...)
	p := NewPacker()
	long, _ := p.pack(nil, plain)
	more, _ := p.pack(nil, plain)
	_, k = binary.Uvarint(more)
	long = append(long, more[k:]...)
	for name, body := range map[string][]byte{"short": short, "long": long} {
		frame := binary.BigEndian.AppendUint32(nil, uint32(len(body))|streamedBit)
		if err := UnpackFrames(&bytes.Buffer{}, bytes.NewReader(append(frame, body...))); err == nil {
			t.Errorf("a %s frame was read", name)
		}
	}
}

// spinner is output as an agent's terminal prints it while it works: the
// lines below its reply redrawn every tick, a line of reply now and then.
func spinner(ticks int) [][]byte {
	glyphs := []string{"·", "✢", "✳", "✶", "✻", "✽"}
	var out [][]byte
	for i := range ticks {
		var b strings.Builder
		b.WriteString("\x1b[?2026h\x1b[4A\r")
		if i%25 == 0 {
			fmt.Fprintf(&b, "\x1b[2K\x1b[38;2;215;119;87m⏺\x1b[39m Reading internal/session/subscription.go, line %d of the pump\r\n", i)
		}
		fmt.Fprintf(&b, "\x1b[2K\x1b[38;2;215;119;87m%s\x1b[39m \x1b[38;2;235;159;127mPondering…\x1b[39m \x1b[2m(%ds · ↓ %.1fk tokens · esc to interrupt)\x1b[22m\r\n",
			glyphs[i%len(glyphs)], i/10, float64(i)*0.3)
		b.WriteString("\x1b[2K\r\n\x1b[2K\x1b[38;2;136;136;136m╭──────────────────────────────────────────────────────────────╮\x1b[39m\r\n")
		b.WriteString("\x1b[2K\x1b[38;2;136;136;136m│\x1b[39m > \x1b[7m \x1b[27m                                                          \x1b[38;2;136;136;136m│\x1b[39m\r\n")
		b.WriteString("\x1b[?2026l")
		out = append(out, []byte(b.String()))
	}
	return out
}

// Streamed, an agent's redrawn screen costs a fraction of what it costs in
// frames packed alone.
func TestStreamingShrinksTerminalOutput(t *testing.T) {
	var raw, alone, streamed bytes.Buffer
	p := NewPacker()
	for _, data := range spinner(500) {
		env, _ := Encode(TypeOutput, "", &Output{SessionId: "0f8c2a51-6f4e-4d0e-9a8b-2a9f3c1d7e66", Data: data})
		_ = WriteFrame(&raw, env, false)
		_ = WriteFrame(&alone, env, true)
		_ = WriteStreamed(&streamed, env, p)
	}
	t.Logf("500 ticks: %d bytes plain, %d packed alone, %d streamed", raw.Len(), alone.Len(), streamed.Len())
	if streamed.Len()*4 > alone.Len() {
		t.Fatalf("streamed %d bytes, packed alone %d", streamed.Len(), alone.Len())
	}
}

func BenchmarkWriteStreamed(b *testing.B) {
	ticks := spinner(500)
	p := NewPacker()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		env, _ := Encode(TypeOutput, "", &Output{SessionId: "s", Data: ticks[i%len(ticks)]})
		_ = WriteStreamed(io.Discard, env, p)
	}
}

// Frames are written and read in room used again: what one frame read
// holds stays as it was once the next is read in the same room, frames of
// every size read back whole, plain and packed, and the room of a large
// one is not kept.
func TestFramesRoundTripInRoomUsedAgain(t *testing.T) {
	text := func(n int, c byte) []byte { return bytes.Repeat([]byte{c, ' ', 'l', 's', '\n'}, n/5) }
	noise := make([]byte, 300<<10)
	_, _ = rand.Read(noise)
	sizes := []struct {
		data []byte
		pack bool
	}{
		{text(100, 'a'), false},
		{text(60<<10, 'b'), false},
		{text(1<<20, 'c'), false}, // past the room kept
		{text(200, 'd'), false},
		{text(2<<20, 'e'), true}, // packed small, unpacked large
		{noise, true},            // too random to pack
		{text(5<<20, 'f'), false},
		{text(100, 'g'), true},
	}
	var wire bytes.Buffer
	for _, c := range sizes {
		env, _ := Encode(TypeOutput, "", &Output{SessionId: "s", Data: c.data})
		if err := WriteFrame(&wire, env, c.pack); err != nil {
			t.Fatal(err)
		}
	}
	var got []*Envelope
	for range sizes {
		env, err := ReadFrame(&wire)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, env)
	}
	for i, c := range sizes {
		if data := got[i].GetOutput().GetData(); !bytes.Equal(data, c.data) {
			t.Errorf("frame %d: read back %d bytes, %q…, want %d", i, len(data), data[:min(len(data), 8)], len(c.data))
		}
	}
	for range 16 {
		b := getFrame()
		if cap(*b) > maxPooledFrame {
			t.Fatalf("room of %d bytes kept for a frame, past %d", cap(*b), maxPooledFrame)
		}
		defer putFrame(b)
	}
}

func TestStreamedAndUnpackFramesPoolCap(t *testing.T) {
	incompressible := make([]byte, 200<<10)
	_, _ = rand.Read(incompressible)
	compressible := bytes.Repeat([]byte("line of repeated terminal output\r\n"), 6000)

	p := NewPacker()
	defer p.Close()

	var wire bytes.Buffer
	inputs := []struct {
		data     []byte
		streamed bool
		pack     bool
	}{
		{[]byte("tiny"), true, false},
		{incompressible, true, false},
		{compressible, false, true},
		{incompressible[:80<<10], false, false},
		{compressible, true, false},
		{[]byte("end"), true, false},
	}
	for _, in := range inputs {
		env, err := Encode(TypeOutput, "", &Output{SessionId: "s", Data: in.data})
		if err != nil {
			t.Fatal(err)
		}
		if in.streamed {
			err = WriteStreamed(&wire, env, p)
		} else {
			err = WriteFrame(&wire, env, in.pack)
		}
		if err != nil {
			t.Fatal(err)
		}
	}

	var plain bytes.Buffer
	if err := UnpackFrames(&plain, &wire); err != nil {
		t.Fatalf("UnpackFrames: %v", err)
	}
	for i, in := range inputs {
		env, err := ReadFrame(&plain)
		if err != nil {
			t.Fatalf("frame %d ReadFrame: %v", i, err)
		}
		if got := env.GetOutput().GetData(); !bytes.Equal(got, in.data) {
			t.Fatalf("frame %d len=%d, want %d", i, len(got), len(in.data))
		}
	}
	if plain.Len() != 0 {
		t.Fatalf("leftover bytes: %d", plain.Len())
	}

	for range 16 {
		b := getFrame()
		if cap(*b) > maxPooledFrame {
			t.Fatalf("pooled frame cap %d exceeds maxPooledFrame %d", cap(*b), maxPooledFrame)
		}
		defer putFrame(b)
	}
}

func BenchmarkUnpackFrames(b *testing.B) {
	ticks := spinner(200)
	p := NewPacker()
	defer p.Close()
	var wire bytes.Buffer
	for _, data := range ticks {
		env, _ := Encode(TypeOutput, "", &Output{SessionId: "s", Data: data})
		if err := WriteStreamed(&wire, env, p); err != nil {
			b.Fatal(err)
		}
	}
	raw := wire.Bytes()
	b.ReportAllocs()
	for b.Loop() {
		if err := UnpackFrames(io.Discard, bytes.NewReader(raw)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFrameRoundTrip(b *testing.B) {
	env, err := Encode(TypeOutput, "", &Output{SessionId: "s", Data: bytes.Repeat([]byte("\x1b[0mls -la\r\n"), 200)})
	if err != nil {
		b.Fatal(err)
	}
	var wire bytes.Buffer
	b.ReportAllocs()
	for b.Loop() {
		wire.Reset()
		if err := WriteFrame(&wire, env, false); err != nil {
			b.Fatal(err)
		}
		if _, err := ReadFrame(&wire); err != nil {
			b.Fatal(err)
		}
	}
}

func TestPromptSHA256Golden(t *testing.T) {
	// Golden vectors shared with Android BranchSessionTest.kt.
	// TrimPromptSpace trims ONLY ASCII ' ', '\t', '\n', '\r' so Go and JVM agree
	// on Unicode characters like U+0085 (NEL), U+001C (FS), and U+00A0 (NBSP).
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "ascii_trim_and_crlf",
			input: " \t\r\nhello\r\nworld\r\t \n",
			want:  "26c60a61d01db5836ca70fefd44a6a016620413c8ef5f259a6c5612d4f79d3b8",
		},
		{
			name:  "nel_not_trimmed",
			input: "\u0085hello\u0085",
			want:  "3496c7c6f42b15b8a519c82c3a5e62189a5d838dc13dd6931bb42ba8800ce888",
		},
		{
			name:  "fs_not_trimmed",
			input: "\u001chello\u001c",
			want:  "a79b7c2f4be753e5df9c4743ee679df6d7b709ea9c6584d9c729178bb4e91557",
		},
		{
			name:  "nbsp_not_trimmed",
			input: "\u00a0hello\u00a0",
			want:  "24d2a5d25cdec8a9212623c770a47999e7f36c85e91dd71ddb73682dc170882d",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := PromptSHA256(tc.input)
			if got != tc.want {
				t.Fatalf("PromptSHA256(%q) = %s, want %s", tc.input, got, tc.want)
			}
		})
	}
}

func TestForwardMessagesAndSSHAgentMuxRoundTrip(t *testing.T) {
	cases := []struct {
		typ Type
		id  string
		msg proto.Message
	}{
		{
			typ: TypeForwardDial,
			id:  "fwd-dial",
			msg: &ForwardDial{NodeId: "n1", Host: "127.0.0.1", Port: 8080},
		},
		{
			typ: TypeForwardConnected,
			id:  "fwd-conn",
			msg: &ForwardConnected{Addr: "127.0.0.1:8080", UnixPath: "/tmp/a.sock"},
		},
		{
			typ: TypeRemoteForwardListen,
			id:  "rf-listen",
			msg: &RemoteForwardListen{NodeId: "n1", BindHost: "127.0.0.1", BindPort: 0},
		},
		{
			typ: TypeRemoteForwardEvent,
			id:  "rf-ev",
			msg: &RemoteForwardEvent{ListenerId: "l1", BoundAddr: "127.0.0.1", BoundPort: 51234, AcceptId: "a1"},
		},
		{
			typ: TypeRemoteForwardAccept,
			id:  "rf-acc",
			msg: &RemoteForwardAccept{NodeId: "n1", ListenerId: "l1", AcceptId: "a1"},
		},
		{
			typ: TypeDetectSessionPorts,
			id:  "det-req",
			msg: &DetectSessionPorts{NodeId: "n1", SessionId: "s1"},
		},
		{
			typ: TypeDetectedSessionPorts,
			id:  "det-res",
			msg: &DetectedSessionPorts{
				SessionId: "s1",
				Ports: []*SessionListeningPort{
					{Port: 3000, Host: "127.0.0.1", Pid: 123, Process: "node", Source: "process", Url: "http://localhost:3000"},
				},
			},
		},
		{
			typ: TypeForwardSSHAgent,
			id:  "fwd-sa",
			msg: &ForwardSSHAgent{NodeId: "n1", SessionId: "s1"},
		},
	}
	for _, tc := range cases {
		t.Run(string(tc.typ), func(t *testing.T) {
			env, err := Encode(tc.typ, tc.id, tc.msg)
			if err != nil {
				t.Fatalf("Encode(%s): %v", tc.typ, err)
			}
			var wire bytes.Buffer
			if err := WriteFrame(&wire, env, false); err != nil {
				t.Fatalf("WriteFrame: %v", err)
			}
			got, err := ReadFrame(&wire)
			if err != nil {
				t.Fatalf("ReadFrame: %v", err)
			}
			if got.Type() != tc.typ || got.GetId() != tc.id {
				t.Fatalf("got type=%q id=%q, want %q %q", got.Type(), got.GetId(), tc.typ, tc.id)
			}
			decoded, err := Body[proto.Message](got)
			if err != nil || !proto.Equal(decoded, tc.msg) {
				t.Fatalf("decoded = %v (%v), want %v", decoded, err, tc.msg)
			}
		})
	}

	var muxBuf bytes.Buffer
	if err := WriteSSHAgentMuxFrame(&muxBuf, 0, nil, 0); err != nil {
		t.Fatalf("keepalive write: %v", err)
	}
	if err := WriteSSHAgentMuxFrame(&muxBuf, 7, []byte{SSHAgentMsgRequestIdentities}, 0); err != nil {
		t.Fatalf("mux write: %v", err)
	}
	if err := WriteSSHAgentMuxFrame(&muxBuf, 7, nil, 0); err != nil {
		t.Fatalf("session close write: %v", err)
	}
	id0, p0, err := ReadSSHAgentMuxFrame(&muxBuf, 0)
	if err != nil || id0 != 0 || len(p0) != 0 {
		t.Fatalf("keepalive read: id=%d payload=%v err=%v", id0, p0, err)
	}
	id1, p1, err := ReadSSHAgentMuxFrame(&muxBuf, 0)
	if err != nil || id1 != 7 || !bytes.Equal(p1, []byte{SSHAgentMsgRequestIdentities}) {
		t.Fatalf("mux read: id=%d payload=%v err=%v", id1, p1, err)
	}
	id2, p2, err := ReadSSHAgentMuxFrame(&muxBuf, 0)
	if err != nil || id2 != 7 || len(p2) != 0 {
		t.Fatalf("session close read: id=%d payload=%v err=%v", id2, p2, err)
	}
	if err := WriteSSHAgentMuxFrame(&muxBuf, 1, make([]byte, 32), 16); !errors.Is(err, ErrSSHAgentFrameSize) {
		t.Fatalf("expected ErrSSHAgentFrameSize, got %v", err)
	}
	if err := WriteSSHAgentMuxFrame(&muxBuf, 0, []byte{SSHAgentMsgRequestIdentities}, 0); !errors.Is(err, ErrSSHAgentFrameSize) {
		t.Fatalf("expected ErrSSHAgentFrameSize for id=0 non-empty payload, got %v", err)
	}

	// Verify IsAllowedSSHAgentRequest allowlist and denylist.
	if !IsAllowedSSHAgentRequest([]byte{SSHAgentMsgRequestIdentities}) {
		t.Fatal("expected REQUEST_IDENTITIES to be allowed")
	}
	extBind := append([]byte{SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("session-bind@openssh.comextra")...)
	if !IsAllowedSSHAgentRequest(extBind) {
		t.Fatal("expected session-bind@openssh.com extension to be allowed")
	}
	extBad := append([]byte{SSHAgentMsgExtension, 0, 0, 0, 8}, []byte("evil-ext")...)
	if IsAllowedSSHAgentRequest(extBad) {
		t.Fatal("expected unknown extension to be denied")
	}
	for _, mut := range []byte{17, 18, 19, 20, 21, 22, 23, 25, 26} {
		if IsAllowedSSHAgentRequest([]byte{mut, 0, 0, 0, 0}) {
			t.Fatalf("expected mutating ssh-agent message %d to be denied", mut)
		}
	}
	sshsigData := []byte("SSHSIG\x00\x00\x00\x03git\x00\x00\x00\x00\x00\x00\x00\x06sha512\x00\x00\x00\x04hash")
	buildSignReq := func(data []byte) []byte {
		var b bytes.Buffer
		b.WriteByte(SSHAgentMsgSignRequest)
		b.Write([]byte{0, 0, 0, 4, 'k', 'e', 'y', '!'})
		var dlen [4]byte
		dlen[0] = byte(len(data) >> 24)
		dlen[1] = byte(len(data) >> 16)
		dlen[2] = byte(len(data) >> 8)
		dlen[3] = byte(len(data))
		b.Write(dlen[:])
		b.Write(data)
		b.Write([]byte{0, 0, 0, 0})
		return b.Bytes()
	}
	if !IsAllowedSSHAgentRequest(buildSignReq(sshsigData)) {
		t.Fatal("expected SSHSIG sign request to be allowed")
	}
	if IsAllowedSSHAgentRequest(buildSignReq([]byte("mako-node-cert/1\x00peer\x0099999"))) {
		t.Fatal("expected mako-node-cert sign request to be denied")
	}
	if IsAllowedSSHAgentRequest(buildSignReq([]byte("arbitrary-raw-oracle-data"))) {
		t.Fatal("expected arbitrary raw sign request to be denied")
	}

	// Verify IsSSHSessionBindExtensionFrame bounds safety across 0..28-byte truncated frames.
	for l := 0; l <= 28; l++ {
		short := make([]byte, l)
		for i := range short {
			switch i {
			case 0:
				short[i] = SSHAgentMsgExtension
			case 1, 2, 3:
				short[i] = 0
			case 4:
				short[i] = 24
			default:
				short[i] = "session-bind@openssh.com"[i-5]
			}
		}
		if IsSSHSessionBindExtensionFrame(short) {
			t.Fatalf("expected %d-byte truncated extension frame to return false", l)
		}
	}
	exactBind := append([]byte{SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("session-bind@openssh.com")...)
	if !IsSSHSessionBindExtensionFrame(exactBind) {
		t.Fatal("expected 29-byte session-bind@openssh.com frame to return true")
	}
	if !IsSSHSessionBindExtensionFrame(extBind) {
		t.Fatal("expected >29-byte session-bind@openssh.com frame to return true")
	}
	wrongLenBind := append([]byte{SSHAgentMsgExtension, 0, 0, 0, 25}, []byte("session-bind@openssh.com!")...)
	if IsSSHSessionBindExtensionFrame(wrongLenBind) {
		t.Fatal("expected mismatched length extension frame to return false")
	}
	wrongNameBind := append([]byte{SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("not-session-bind@openssh")...)
	if IsSSHSessionBindExtensionFrame(wrongNameBind) {
		t.Fatal("expected wrong 24-byte extension name to return false")
	}
}

func FuzzReadSSHAgentMuxFrame(f *testing.F) {
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0}, uint16(64))
	f.Add([]byte{0, 0, 0, 7, 0, 0, 0, 0}, uint16(64))
	f.Add([]byte{0, 0, 0, 1, 0, 0, 0, 1, SSHAgentMsgRequestIdentities}, uint16(256))
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 1, SSHAgentMsgRequestIdentities}, uint16(256))
	f.Fuzz(func(t *testing.T, data []byte, limit uint16) {
		maxSize := uint32(limit)
		if maxSize == 0 {
			maxSize = 1024
		}
		r := bytes.NewReader(data)
		for r.Len() > 0 {
			id, payload, err := ReadSSHAgentMuxFrame(r, maxSize)
			if err != nil {
				return
			}
			if uint32(len(payload)) > maxSize {
				t.Fatalf("payload length %d exceeded maxSize %d", len(payload), maxSize)
			}
			if id == 0 && len(payload) != 0 {
				t.Fatalf("unexpected non-empty payload for id=0: %d bytes", len(payload))
			}
			_ = IsAllowedSSHAgentRequest(payload)
			_ = IsSSHSessionBindExtensionFrame(payload)
			var out bytes.Buffer
			if err := WriteSSHAgentMuxFrame(&out, id, payload, maxSize); err != nil {
				t.Fatalf("WriteSSHAgentMuxFrame roundtrip failed: %v", err)
			}
			id2, payload2, err := ReadSSHAgentMuxFrame(&out, maxSize)
			if err != nil || id2 != id || !bytes.Equal(payload2, payload) {
				t.Fatalf("roundtrip mismatch: got (%d, %x, %v), want (%d, %x)", id2, payload2, err, id, payload)
			}
		}
	})
}

func FuzzIsSSHSessionBindExtensionFrame(f *testing.F) {
	f.Add([]byte(nil))
	f.Add([]byte{SSHAgentMsgExtension})
	f.Add([]byte{SSHAgentMsgExtension, 0, 0, 0, 24})
	f.Add([]byte{SSHAgentMsgExtension, 0, 0, 0, 24, 's'})
	f.Add(append([]byte{SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("session-bind@openssh.co")...))
	f.Add(append([]byte{SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("session-bind@openssh.com")...))
	f.Add(append([]byte{SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("session-bind@openssh.com\x00\x00\x00\x04host")...))
	f.Fuzz(func(t *testing.T, payload []byte) {
		got := IsSSHSessionBindExtensionFrame(payload)
		if got {
			if len(payload) < 29 || payload[0] != SSHAgentMsgExtension {
				t.Fatalf("unexpected true for %x (len=%d)", payload, len(payload))
			}
			if !IsAllowedSSHAgentRequest(payload) {
				t.Fatalf("valid session-bind header %x was rejected by IsAllowedSSHAgentRequest", payload)
			}
		}
	})
}
