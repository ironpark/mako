package daemon

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/instructions"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
	"github.com/ironpark/mako/pkg/crdt"
)

func TestInstructionsRPCsCRUDPreviewAndValidation(t *testing.T) {
	d := meshDaemon(t, "inst-rpc")
	c, err := client.Dial(t.Context(), d.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. Fresh daemon lists built-in chat-tex.md (enabled, not overridden) and agent deliveries.
	list, err := c.ListInstructions(t.Context(), &protocol.ListInstructions{IncludeContent: true})
	if err != nil {
		t.Fatalf("ListInstructions: %v", err)
	}
	if len(list.GetItems()) != 1 {
		t.Fatalf("initial items = %d, want 1 (%+v)", len(list.GetItems()), list.GetItems())
	}
	tex := list.GetItems()[0]
	if tex.GetFile() != instructions.BuiltinChatTex || !tex.GetBuiltin() || tex.GetOverridden() || !tex.GetEnabled() {
		t.Fatalf("unexpected built-in chat-tex item: %+v", tex)
	}
	if len(tex.GetContent()) == 0 || !bytes.Equal(tex.GetContent(), tex.GetBuiltinContent()) {
		t.Fatalf("expected built-in content populated: len(content)=%d len(builtin)=%d", len(tex.GetContent()), len(tex.GetBuiltinContent()))
	}
	deliveryByAgent := map[string]string{}
	for _, del := range list.GetDeliveries() {
		deliveryByAgent[del.GetAgent()] = del.GetDelivery()
	}
	for ag, want := range map[string]string{
		"claude":   "system",
		"codex":    "system",
		"pi":       "system",
		"omp":      "system",
		"agy":      "hook",
		"opencode": "mcp",
	} {
		if got := deliveryByAgent[ag]; got != want {
			t.Errorf("delivery[%q] = %q, want %q", ag, got, want)
		}
	}

	// 2. SaveInstruction validation & check_only.
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "../escape.md",
		Content: []byte("bad"),
	}); err == nil {
		t.Fatal("expected path traversal filename to be rejected")
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "Upper.md",
		Content: []byte("bad"),
	}); err == nil {
		t.Fatal("expected uppercase filename to be rejected")
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "script.md",
		Content: []byte("```js\nmako.exec('echo hi')\n```\n"),
	}); err == nil {
		t.Fatal("expected side-effectful JS block to be rejected")
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "big.md",
		Content: bytes.Repeat([]byte("a"), instructions.MaxFileBytes+1),
	}); err == nil {
		t.Fatal("expected >32 KiB instruction to be rejected")
	}

	// check_only validates without writing to disk.
	checked, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:      "check-only.md",
		Content:   []byte("---\nname: Check Only\nenabled: true\n---\nHello {{agent}}.\n"),
		CheckOnly: true,
	})
	if err != nil || checked.GetItem().GetName() != "Check Only" {
		t.Fatalf("SaveInstruction(check_only) = %+v, %v", checked, err)
	}
	if _, err := os.Stat(filepath.Join(d.instructionsDir(), "check-only.md")); !os.IsNotExist(err) {
		t.Fatalf("check_only wrote file to disk: err=%v", err)
	}

	// 3. Save a partial (_common.md) and a user instruction (korean.md) referencing it via {@use}.
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "_common.md",
		Content: []byte("Always verify root causes."),
	}); err != nil {
		t.Fatalf("SaveInstruction(_common.md): %v", err)
	}
	saved, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "korean.md",
		Content: []byte("---\nname: Korean & concise\ndescription: Concise Korean answers\nenabled: true\norder: 10\nagents: [claude, \"codex:review\"]\n---\nAnswer concisely for {{agent}} on {{project}}.\n{@use _common}\n"),
	})
	if err != nil {
		t.Fatalf("SaveInstruction(korean.md): %v", err)
	}
	if saved.GetItem().GetFile() != "korean.md" || saved.GetItem().GetName() != "Korean & concise" || saved.GetItem().GetOrder() != 10 {
		t.Fatalf("unexpected saved item: %+v", saved.GetItem())
	}

	// 4. PreviewInstructions with MCP OFF: Layer 1 excluded, Layer 2 (chat-tex) + Layer 3 (korean.md) included.
	mcpOff := false
	prevOff, err := c.PreviewInstructions(t.Context(), &protocol.PreviewInstructions{
		Agent:      "claude",
		Project:    "/work/mako",
		McpEnabled: &mcpOff,
	})
	if err != nil {
		t.Fatalf("PreviewInstructions(mcp=false): %v", err)
	}
	if prevOff.GetDelivery() != "system" || prevOff.GetDeliveryDetail() != "--append-system-prompt-file" {
		t.Fatalf("unexpected delivery: %q (%q)", prevOff.GetDelivery(), prevOff.GetDeliveryDetail())
	}
	if strings.Contains(prevOff.GetText(), "You are Mako session") {
		t.Fatalf("Layer 1 core leaked when mcp_enabled=false: %s", prevOff.GetText())
	}
	if !strings.Contains(prevOff.GetText(), "typesets TeX") {
		t.Fatalf("Layer 2 built-in chat-tex missing when mcp_enabled=false: %s", prevOff.GetText())
	}
	if !strings.Contains(prevOff.GetText(), "Answer concisely for claude on mako.") || !strings.Contains(prevOff.GetText(), "Always verify root causes.") {
		t.Fatalf("Layer 3 user instruction / partial missing: %s", prevOff.GetText())
	}

	// 5. PreviewInstructions with MCP ON + unsaved draft overlay.
	mcpOn := true
	prevOn, err := c.PreviewInstructions(t.Context(), &protocol.PreviewInstructions{
		Agent:      "codex",
		Profile:    "review",
		Project:    "/work/mako",
		McpEnabled: &mcpOn,
		DraftFile:  "korean.md",
		DraftBody:  []byte("---\nname: Draft Korean\nenabled: true\norder: 10\n---\nDraft for {{target}} (mcp={{mcp_enabled}}).\n"),
	})
	if err != nil {
		t.Fatalf("PreviewInstructions(mcp=true + draft): %v", err)
	}
	if !strings.Contains(prevOn.GetText(), "You are Mako session") {
		t.Fatalf("Layer 1 core missing when mcp_enabled=true")
	}
	if !strings.Contains(prevOn.GetText(), "Draft for codex:review (mcp=true).") {
		t.Fatalf("unsaved draft not overlaid: %s", prevOn.GetText())
	}
	if prevOn.GetEstimatedTokens() <= 0 || len(prevOn.GetSections()) < 3 {
		t.Fatalf("expected >=3 sections and positive tokens: tokens=%d sections=%+v", prevOn.GetEstimatedTokens(), prevOn.GetSections())
	}

	// 6. Override built-in chat-tex.md with enabled: false, verify TeX disappears, then delete to restore default.
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    instructions.BuiltinChatTex,
		Content: []byte("---\nname: TeX math in Chat\nenabled: false\n---\nDisabled.\n"),
	}); err != nil {
		t.Fatalf("SaveInstruction(chat-tex.md override): %v", err)
	}
	prevNoTex, err := c.PreviewInstructions(t.Context(), &protocol.PreviewInstructions{
		Agent:      "claude",
		McpEnabled: &mcpOff,
	})
	if err != nil {
		t.Fatalf("PreviewInstructions(tex disabled): %v", err)
	}
	if strings.Contains(prevNoTex.GetText(), "typesets TeX") {
		t.Fatalf("expected disabled chat-tex.md to be omitted: %s", prevNoTex.GetText())
	}

	delBuiltin, err := c.DeleteInstruction(t.Context(), &protocol.DeleteInstruction{File: instructions.BuiltinChatTex})
	if err != nil || !delBuiltin.GetRestoredBuiltin() {
		t.Fatalf("DeleteInstruction(chat-tex.md) = %+v, %v", delBuiltin, err)
	}
	prevRestored, err := c.PreviewInstructions(t.Context(), &protocol.PreviewInstructions{
		Agent:      "claude",
		McpEnabled: &mcpOff,
	})
	if err != nil || !strings.Contains(prevRestored.GetText(), "typesets TeX") {
		t.Fatalf("expected chat-tex.md restored after delete: %+v, %v", prevRestored, err)
	}

	// 7. Broken file on disk surfaces parse_error in ListInstructions and skips fail-open in Preview.
	brokenPath := filepath.Join(d.instructionsDir(), "broken.md")
	if err := os.WriteFile(brokenPath, []byte("---\nunknown_key: 123\n---\nBody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	listWithBroken, err := c.ListInstructions(t.Context(), &protocol.ListInstructions{IncludeContent: true})
	if err != nil {
		t.Fatalf("ListInstructions with broken file: %v", err)
	}
	foundBroken := false
	for _, it := range listWithBroken.GetItems() {
		if it.GetFile() == "broken.md" {
			foundBroken = true
			if it.GetParseError() == "" || !strings.Contains(string(it.GetContent()), "unknown_key") {
				t.Fatalf("broken item missing parse_error or content: %+v", it)
			}
		}
	}
	if !foundBroken {
		t.Fatalf("broken.md not reported in ListInstructions: %+v", listWithBroken.GetItems())
	}
	prevBroken, err := c.PreviewInstructions(t.Context(), &protocol.PreviewInstructions{
		Agent:      "claude",
		McpEnabled: &mcpOff,
	})
	if err != nil {
		t.Fatalf("PreviewInstructions should fail-open on broken file: %v", err)
	}
	if len(prevBroken.GetErrors()) == 0 || !strings.Contains(prevBroken.GetText(), "typesets TeX") {
		t.Fatalf("expected fail-open error list + working instructions: %+v", prevBroken)
	}

	// 8. Delete user file.
	delUser, err := c.DeleteInstruction(t.Context(), &protocol.DeleteInstruction{File: "korean.md"})
	if err != nil || delUser.GetRestoredBuiltin() {
		t.Fatalf("DeleteInstruction(korean.md) = %+v, %v", delUser, err)
	}
}

func TestInstructionsP2PSyncAndMixedRevision(t *testing.T) {
	a := meshDaemon(t, "inst-a")
	b := meshDaemon(t, "inst-b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)

	// Save a user instruction, a partial, and a built-in override via RPC on Node A.
	cA, err := client.Dial(t.Context(), a.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer cA.Close()

	partialBody := "---\nname: Common\n---\nShared rule.\n"
	userBody := "---\nname: Sync Test\nenabled: true\norder: 5\n---\nAlways use {@use _common}.\n"
	texOverride := "---\nname: TeX math in Chat\nenabled: false\n---\nDisabled.\n"

	if _, err := cA.SaveInstruction(t.Context(), &protocol.SaveInstruction{File: "_common.md", Content: []byte(partialBody)}); err != nil {
		t.Fatal(err)
	}
	if _, err := cA.SaveInstruction(t.Context(), &protocol.SaveInstruction{File: "sync-test.md", Content: []byte(userBody)}); err != nil {
		t.Fatal(err)
	}
	if _, err := cA.SaveInstruction(t.Context(), &protocol.SaveInstruction{File: instructions.BuiltinChatTex, Content: []byte(texOverride)}); err != nil {
		t.Fatal(err)
	}

	// Verify all three files converge on Node B.
	waitFor(t, "instructions synced to node B", func() bool {
		b1, e1 := os.ReadFile(filepath.Join(b.instructionsDir(), "_common.md"))
		b2, e2 := os.ReadFile(filepath.Join(b.instructionsDir(), "sync-test.md"))
		b3, e3 := os.ReadFile(filepath.Join(b.instructionsDir(), instructions.BuiltinChatTex))
		return e1 == nil && string(b1) == partialBody &&
			e2 == nil && string(b2) == userBody &&
			e3 == nil && string(b3) == texOverride
	})

	// Deleting chat-tex.md override on Node A propagates tombstone to Node B (restoring default).
	if _, err := cA.DeleteInstruction(t.Context(), &protocol.DeleteInstruction{File: instructions.BuiltinChatTex}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "deleted chat-tex.md override removed on node B", func() bool {
		_, err := os.Stat(filepath.Join(b.instructionsDir(), instructions.BuiltinChatTex))
		return os.IsNotExist(err)
	})

	// Invalid synced instructions are rejected by applySyncedInstructions.
	clk := syncstate.FromHLC(crdt.NewClock("peer", true).Now(physNow()))
	badState := &protocol.AgentSyncState{
		Instructions: map[string]*protocol.BytesReg{
			"bad-script.md": {Value: []byte("```js\n1+1\n```\n"), Clock: clk},
			"good.md":       {Value: []byte("Be clear.\n"), Clock: clk},
		},
	}
	if _, changed, err := b.agentSync.merge(b.config().NodeID, badState); err != nil || !changed {
		t.Fatal("expected merge changed")
	}
	b.applyAgentConfigSync()
	if _, err := os.Stat(filepath.Join(b.instructionsDir(), "bad-script.md")); !os.IsNotExist(err) {
		t.Fatalf("expected invalid synced instruction rejected, err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(b.instructionsDir(), "good.md")); err != nil || string(got) != "Be clear.\n" {
		t.Fatalf("good.md = %q, err=%v", string(got), err)
	}

	// Verify stripAgentSyncForRevision strips Instructions below RevisionInstructions (111)
	// while preserving MetaPrompts for RevisionMetaPrompts..RevisionInstructions-1.
	full := &protocol.AgentSyncState{
		MetaPrompts:  map[string]*protocol.BytesReg{"mp.md": {Value: []byte("mp"), Clock: clk}},
		Instructions: map[string]*protocol.BytesReg{"inst.md": {Value: []byte("inst"), Clock: clk}},
	}
	pre111 := stripAgentSyncForRevision(full, protocol.RevisionInstructions-1)
	if len(pre111.GetInstructions()) != 0 {
		t.Fatalf("expected Instructions stripped for rev %d: %+v", protocol.RevisionInstructions-1, pre111.GetInstructions())
	}
	if len(pre111.GetMetaPrompts()) != 1 {
		t.Fatalf("expected MetaPrompts preserved for rev %d: %+v", protocol.RevisionInstructions-1, pre111.GetMetaPrompts())
	}
	pre79 := stripAgentSyncForRevision(full, protocol.RevisionMetaPrompts-1)
	if len(pre79.GetInstructions()) != 0 || len(pre79.GetMetaPrompts()) != 0 {
		t.Fatalf("expected both MetaPrompts and Instructions stripped for rev %d", protocol.RevisionMetaPrompts-1)
	}
	at111 := stripAgentSyncForRevision(full, protocol.RevisionInstructions)
	if len(at111.GetInstructions()) != 1 || len(at111.GetMetaPrompts()) != 1 {
		t.Fatalf("expected both preserved at rev %d", protocol.RevisionInstructions)
	}

	// Remote RPC forwarding between mutually trusted peers works.
	remoteList, err := cA.ListInstructions(t.Context(), &protocol.ListInstructions{NodeId: b.config().NodeID})
	if err != nil {
		t.Fatalf("remote ListInstructions: %v", err)
	}
	foundGood := false
	for _, it := range remoteList.GetItems() {
		if it.GetFile() == "good.md" {
			foundGood = true
		}
	}
	if !foundGood {
		t.Fatalf("good.md not returned by remote ListInstructions: %+v", remoteList.GetItems())
	}
}

func TestAttachSessionInstructionsNativeAndMCPDeduplication(t *testing.T) {
	d := meshDaemon(t, "inst-attach")
	d.hookCommand = "/bin/mako hook /tmp/hooks.sock"
	d.hookRun = t.TempDir()

	// Add a custom user instruction so we verify Layer 3 is included.
	if err := os.MkdirAll(d.instructionsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.instructionsDir(), "custom.md"), []byte("Use strict types.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Claude (DeliverySystemAppend): writes session instructions.md and attaches --append-system-prompt-file.
	claudeLaunch := &agentspec.Launch{
		Launch: agent.Launch{Command: []string{"claude"}, Dir: t.TempDir()},
	}
	cleanupClaude := d.attachSessionInstructions(t.Context(), "s-claude", &protocol.OpenSession{
		Agent:   "claude",
		Project: "/work/demo",
	}, claudeLaunch, "", "", false)
	defer cleanupClaude()

	var promptFile string
	for i := 0; i < len(claudeLaunch.Command)-1; i++ {
		if claudeLaunch.Command[i] == "--append-system-prompt-file" {
			promptFile = claudeLaunch.Command[i+1]
		}
	}
	if promptFile == "" {
		t.Fatalf("claude launch missing --append-system-prompt-file: %q", claudeLaunch.Command)
	}
	rawClaude, err := os.ReadFile(promptFile)
	if err != nil {
		t.Fatalf("read claude instructions file: %v", err)
	}
	if !strings.Contains(string(rawClaude), "typesets TeX") || !strings.Contains(string(rawClaude), "Use strict types.") {
		t.Fatalf("claude instructions file missing expected layers: %s", string(rawClaude))
	}
	if !d.sessionDeliveredNativeInstructions("s-claude") {
		t.Fatal("expected s-claude recorded as natively delivered")
	}

	// MCP server instructions for s-claude must be deduplicated to 1 concise line (<250 chars).
	fakeClaudeSess, err := session.StartHeadless(session.Spec{ID: "s-claude", NodeID: d.config().NodeID, Agent: "claude", Project: "/work/demo"})
	if err != nil {
		t.Fatal(err)
	}
	defer fakeClaudeSess.Close()
	dedup := d.mcpServerInstructions(&agentPeer{id: "s-claude", session: fakeClaudeSess})
	if len(dedup) >= 250 || !strings.Contains(dedup, "already provided in system instructions") {
		t.Fatalf("expected concise deduplicated MCP instructions (<250 chars), got (%d chars): %q", len(dedup), dedup)
	}

	// Cleanup removes the session instructions file and clears tracking.
	cleanupClaude()
	if _, err := os.Stat(promptFile); !os.IsNotExist(err) {
		t.Fatalf("expected claude instructions file removed on cleanup, err=%v", err)
	}
	if d.sessionDeliveredNativeInstructions("s-claude") {
		t.Fatal("expected s-claude native state cleared after cleanup")
	}

	// 2. Codex (DeliverySystemAppend): sets -c developer_instructions=... and flows into appserver.SplitRemoteLaunch.
	codexLaunch := &agentspec.Launch{
		Launch: agent.Launch{Command: []string{"codex"}, Dir: t.TempDir(), Env: map[string]string{"CODEX_HOME": t.TempDir()}},
	}
	cleanupCodex := d.attachSessionInstructions(t.Context(), "s-codex", &protocol.OpenSession{
		Agent:   "codex",
		Project: "/work/demo",
	}, codexLaunch, "", "", false)
	defer cleanupCodex()

	split := appserver.SplitRemoteLaunch(codexLaunch.Command)
	hasDevInstr := false
	for _, arg := range split.ServerArgs {
		if strings.HasPrefix(arg, "developer_instructions=") && strings.Contains(arg, "Use strict types.") {
			hasDevInstr = true
			break
		}
	}
	if !hasDevInstr {
		t.Fatalf("codex appserver ServerArgs missing merged developer_instructions: %q (full cmd=%q)", split.ServerArgs, codexLaunch.Command)
	}

	// 3. DeliveryNone (opencode): not natively delivered -> MCP fallback carries full Layer 1 + Layer 2 + Layer 3.
	openLaunch := &agentspec.Launch{
		Launch: agent.Launch{Command: []string{"opencode"}, Dir: t.TempDir()},
	}
	cleanupOpen := d.attachSessionInstructions(t.Context(), "s-open", &protocol.OpenSession{
		Agent:   "opencode",
		Project: "/work/demo",
	}, openLaunch, "", "", false)
	defer cleanupOpen()
	if d.sessionDeliveredNativeInstructions("s-open") {
		t.Fatal("opencode (DeliveryNone) should not be marked as natively delivered")
	}
	fakeOpenSess, err := session.StartHeadless(session.Spec{ID: "s-open", NodeID: d.config().NodeID, Agent: "opencode", Project: "/work/demo"})
	if err != nil {
		t.Fatal(err)
	}
	defer fakeOpenSess.Close()
	fallback := d.mcpServerInstructions(&agentPeer{id: "s-open", session: fakeOpenSess})
	if !strings.Contains(fallback, "You are Mako session s-open") || !strings.Contains(fallback, "typesets TeX") || !strings.Contains(fallback, "Use strict types.") {
		t.Fatalf("DeliveryNone MCP fallback missing full composed layers: %s", fallback)
	}
}

func TestAgySessionStartHookInjectsInstructionsWhenMCPOff(t *testing.T) {
	d := meshDaemon(t, "inst-agy")
	d.hookCommand = "/bin/mako hook /tmp/hooks.sock"
	d.hookRun = t.TempDir()

	// Disable Mako MCP tools globally to prove Layer 2 (TeX) + Layer 3 still inject via SessionStart!
	off := false
	_ = d.updateConfigFile(func(c *config.Config) {
		if c.ContextServers == nil {
			c.ContextServers = map[string]mcp.Server{}
		}
		srv := c.ContextServers[agentMCPName]
		srv.Enabled = &off
		c.ContextServers[agentMCPName] = srv
	})

	if err := os.MkdirAll(d.instructionsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.instructionsDir(), "style.md"), []byte("Respond in Korean.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	agyLaunch := &agentspec.Launch{
		Launch: agent.Launch{Command: []string{"agy"}, Dir: t.TempDir()},
	}
	cleanup := d.attachSessionInstructions(t.Context(), "s-agy", &protocol.OpenSession{
		Agent:   "agy",
		Project: "/work/demo",
	}, agyLaunch, "", "", false)
	defer cleanup()
	if !d.sessionDeliveredNativeInstructions("s-agy") {
		t.Fatal("expected s-agy recorded as natively delivered via SessionStart hook")
	}

	s, err := session.StartHeadless(session.Spec{
		ID:      "s-agy",
		NodeID:  d.config().NodeID,
		Agent:   "agy",
		Project: "/work/demo",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.sessions.add(s)
	defer d.sessions.remove("s-agy")
	tok := d.hookToken("s-agy")

	sendHook := func(payload string, inject bool) hookReply {
		t.Helper()
		serverConn, clientConn := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.serveHook(t.Context(), serverConn)
		}()
		msg := hookMessage{
			Session: "s-agy",
			Token:   tok,
			Agent:   "agy",
			Inject:  inject,
			Seq:     time.Now().UnixNano(),
			Input:   json.RawMessage(payload),
		}
		line, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		line = append(line, '\n')
		if _, err := clientConn.Write(line); err != nil {
			t.Fatal(err)
		}
		var reply hookReply
		_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewDecoder(clientConn).Decode(&reply)
		_ = clientConn.Close()
		<-done
		return reply
	}

	// 1. Fresh foreground SessionStart (transcript does not exist yet -> ConversationUnknown path).
	reply := sendHook(`{"hook_event_name":"SessionStart","conversationId":"11111111-1111-1111-1111-111111111111"}`, true)
	if len(reply.Output) == 0 {
		t.Fatal("expected SessionStart hook reply with injectSteps, got empty output")
	}
	var parsed struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(reply.Output, &parsed); err != nil {
		t.Fatalf("unmarshal SessionStart reply %q: %v", string(reply.Output), err)
	}
	if len(parsed.InjectSteps) != 1 {
		t.Fatalf("injectSteps len = %d, want 1", len(parsed.InjectSteps))
	}
	sysMsg := parsed.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.HasPrefix(sysMsg, agent.InstructionMarker+"\n") {
		t.Fatalf("missing InstructionMarker prefix: %q", sysMsg)
	}
	if !strings.Contains(sysMsg, "typesets TeX") || !strings.Contains(sysMsg, "Respond in Korean.") {
		t.Fatalf("SessionStart injected message missing Layer 2/3: %q", sysMsg)
	}
	if strings.Contains(sysMsg, "You are Mako session") {
		t.Fatalf("Layer 1 core leaked when MCP is OFF: %q", sysMsg)
	}

	// 2. Subagent SessionStart must NOT receive foreground instructions.
	subReply := sendHook(`{"hook_event_name":"SessionStart","conversationId":"22222222-2222-2222-2222-222222222222","isSubagent":true}`, true)
	if len(subReply.Output) != 0 {
		t.Fatalf("subagent SessionStart should not receive foreground instructions: %q", string(subReply.Output))
	}
}

func TestSyncStateAndInstructionsFilenameParity(t *testing.T) {
	cases := []string{
		"chat-tex.md", "korean.md", "_common.md", "_0.md", "a.b-c_1.md",
		"", ".md", "_.md", "__a.md", "Upper.md", "_Upper.md", "../a.md", "a/b.md", `a\b.md`,
		strings.Repeat("a", 64) + ".md",
		strings.Repeat("a", 65) + ".md",
		"_" + strings.Repeat("a", 63) + ".md",
		"_" + strings.Repeat("a", 64) + ".md",
	}
	for _, tc := range cases {
		if got, want := syncstate.ValidInstructionFilename(tc), instructions.ValidFilename(tc); got != want {
			t.Errorf("ValidInstructionFilename(%q) = %v, instructions.ValidFilename = %v", tc, got, want)
		}
	}
}
