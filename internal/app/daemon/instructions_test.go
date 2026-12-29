package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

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
	}, claudeLaunch, "", "", false, true)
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
	}, codexLaunch, "", "", false, true)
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
	}, openLaunch, "", "", false, true)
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
	}, agyLaunch, "", "", false, true)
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
	if syncstate.MaxInstructionFileBytes != instructions.MaxFileBytes {
		t.Fatalf("MaxInstructionFileBytes = %d, instructions.MaxFileBytes = %d", syncstate.MaxInstructionFileBytes, instructions.MaxFileBytes)
	}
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

func TestInstructionsSetEnabledCreateOnlyAtomicRenameAndPreviewDedup(t *testing.T) {
	d := meshDaemon(t, "inst-mut")
	c, err := client.Dial(t.Context(), d.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. Daemon-side set_enabled on unmodified built-in chat-tex.md:
	// toggling false writes override; toggling back true deletes override and restores default!
	dis, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       instructions.BuiltinChatTex,
		SetEnabled: proto.Bool(false),
	})
	if err != nil {
		t.Fatalf("set_enabled=false on builtin: %v", err)
	}
	if !dis.GetItem().GetBuiltin() || !dis.GetItem().GetOverridden() || dis.GetItem().GetEnabled() {
		t.Fatalf("unexpected disabled builtin item: %+v", dis.GetItem())
	}
	texPath := filepath.Join(d.instructionsDir(), instructions.BuiltinChatTex)
	// The override holds the switch alone: a copy of the text would not follow
	// the built-in of a later Mako version.
	if got, err := os.ReadFile(texPath); err != nil || string(got) != "---\nenabled: false\n---\n" {
		t.Fatalf("override file = %q, %v; want only enabled: false", got, err)
	}
	if text := d.ComposeSessionInstructions(t.Context(), SessionInstructionRequest{Agent: "claude"}).Text; text != "" {
		t.Fatalf("switched-off built-in still composed: %q", text)
	}
	en, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       instructions.BuiltinChatTex,
		SetEnabled: proto.Bool(true),
	})
	if err != nil {
		t.Fatalf("set_enabled=true on unmodified builtin override: %v", err)
	}
	if !en.GetItem().GetBuiltin() || en.GetItem().GetOverridden() || !en.GetItem().GetEnabled() || en.GetItem().GetPath() != "" {
		t.Fatalf("expected clean built-in restored: %+v", en.GetItem())
	}
	if _, err := os.Stat(texPath); !os.IsNotExist(err) {
		t.Fatalf("expected unmodified built-in override file removed, err=%v", err)
	}

	// A full copy of the shipped text, disabled again, becomes the switch too.
	full := instructions.Builtin(instructions.BuiltinChatTex)
	if err := os.WriteFile(texPath, instructions.Format(full), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       instructions.BuiltinChatTex,
		SetEnabled: proto.Bool(false),
	}); err != nil {
		t.Fatalf("set_enabled=false on a copy of the builtin: %v", err)
	}
	if got, err := os.ReadFile(texPath); err != nil || !bytes.Equal(got, instructions.FormatSwitch(false)) {
		t.Fatalf("override file = %q, %v; want only enabled: false", got, err)
	}

	// 2. Daemon-side set_enabled on customized built-in preserves custom content and keeps override!
	customTex := "---\nname: Custom TeX\ndescription: Custom desc\nenabled: true\norder: 3\n---\nCustom TeX body.\n"
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    instructions.BuiltinChatTex,
		Content: []byte(customTex),
	}); err != nil {
		t.Fatalf("save customized builtin: %v", err)
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       instructions.BuiltinChatTex,
		SetEnabled: proto.Bool(false),
	}); err != nil {
		t.Fatalf("disable customized builtin: %v", err)
	}
	reEnabled, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       instructions.BuiltinChatTex,
		SetEnabled: proto.Bool(true),
	})
	if err != nil {
		t.Fatalf("re-enable customized builtin: %v", err)
	}
	if !reEnabled.GetItem().GetOverridden() || !reEnabled.GetItem().GetEnabled() || !strings.Contains(string(reEnabled.GetItem().GetContent()), "Custom TeX body.") {
		t.Fatalf("expected customized built-in preserved: %+v", reEnabled.GetItem())
	}

	// 3. Daemon-side set_enabled refuses broken built-in override and broken user file without clobbering.
	brokenRaw := []byte("---\nunknown_field: nope\n---\nBroken.\n")
	if err := os.WriteFile(texPath, brokenRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       instructions.BuiltinChatTex,
		SetEnabled: proto.Bool(false),
	}); err == nil {
		t.Fatal("expected set_enabled on broken built-in override to fail")
	}
	if got, err := os.ReadFile(texPath); err != nil || !bytes.Equal(got, brokenRaw) {
		t.Fatalf("broken built-in override was altered: %q, err=%v", string(got), err)
	}
	if _, err := c.DeleteInstruction(t.Context(), &protocol.DeleteInstruction{File: instructions.BuiltinChatTex}); err != nil {
		t.Fatal(err)
	}

	// Invalid flag combinations with set_enabled are rejected.
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       "bad.md",
		Content:    []byte("hi"),
		SetEnabled: proto.Bool(true),
	}); err == nil {
		t.Fatal("expected set_enabled + non-empty content rejected")
	}

	// 4. create_only collides with both valid and broken existing files on disk.
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       "fresh.md",
		Content:    []byte("Fresh content.\n"),
		CreateOnly: true,
	}); err != nil {
		t.Fatalf("create_only new file: %v", err)
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       "fresh.md",
		Content:    []byte("Overwrite attempt.\n"),
		CreateOnly: true,
	}); err == nil {
		t.Fatal("expected create_only collision with existing valid file")
	}

	brokenUser := filepath.Join(d.instructionsDir(), "broken-dup.md")
	if err := os.WriteFile(brokenUser, brokenRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:       "broken-dup.md",
		Content:    []byte("Replacement.\n"),
		CreateOnly: true,
	}); err == nil {
		t.Fatal("expected create_only collision with existing broken file")
	}
	if got, err := os.ReadFile(brokenUser); err != nil || !bytes.Equal(got, brokenRaw) {
		t.Fatalf("broken-dup.md should remain untouched: %q, err=%v", string(got), err)
	}

	// 5. PreviewInstructions with replace_file omits old file before overlaying draft_file (no double-inclusion).
	mcpOff := false
	prevRename, err := c.PreviewInstructions(t.Context(), &protocol.PreviewInstructions{
		Agent:       "claude",
		McpEnabled:  &mcpOff,
		DraftFile:   "renamed.md",
		DraftBody:   []byte("Renamed content.\n"),
		ReplaceFile: "fresh.md",
	})
	if err != nil {
		t.Fatalf("PreviewInstructions(replace_file): %v", err)
	}
	if strings.Contains(prevRename.GetText(), "Fresh content.") {
		t.Fatalf("expected old fresh.md omitted from rename preview: %s", prevRename.GetText())
	}
	if !strings.Contains(prevRename.GetText(), "Renamed content.") {
		t.Fatalf("expected new renamed.md included in rename preview: %s", prevRename.GetText())
	}

	// 6. Atomic replace_file rename: collision fails cleanly, valid rename writes new & deletes old.
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:        "broken-dup.md",
		ReplaceFile: "fresh.md",
		Content:     []byte("Should fail.\n"),
	}); err == nil {
		t.Fatal("expected replace_file collision against existing destination to fail")
	}
	if _, err := os.Stat(filepath.Join(d.instructionsDir(), "fresh.md")); err != nil {
		t.Fatalf("fresh.md should remain after failed rename: %v", err)
	}
	renamed, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:        "renamed.md",
		ReplaceFile: "fresh.md",
		Content:     []byte("Renamed content.\n"),
	})
	if err != nil {
		t.Fatalf("atomic replace_file rename: %v", err)
	}
	if renamed.GetItem().GetFile() != "renamed.md" {
		t.Fatalf("unexpected renamed item: %+v", renamed.GetItem())
	}
	if _, err := os.Stat(filepath.Join(d.instructionsDir(), "fresh.md")); !os.IsNotExist(err) {
		t.Fatalf("expected fresh.md removed after atomic rename, err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(d.instructionsDir(), "renamed.md")); err != nil || string(got) != "Renamed content.\n" {
		t.Fatalf("renamed.md = %q, err=%v", string(got), err)
	}
}

func TestInstructionsSyncEmptyProtectionBudgetAndApplyMuSerialization(t *testing.T) {
	d := meshDaemon(t, "inst-sync-prot")
	c, err := client.Dial(t.Context(), d.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. Empty-file protection: transient 0-byte file on disk preserves previous baseline bytes.
	orig := []byte("Keep my instructions.\n")
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "keep.md",
		Content: orig,
	}); err != nil {
		t.Fatal(err)
	}
	keepPath := filepath.Join(d.instructionsDir(), "keep.md")
	if err := os.WriteFile(keepPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	d.captureLocalAgentConfig()
	snap, _ := d.agentSync.snapshot()
	reg := snap.GetInstructions()["keep.md"]
	if reg == nil || reg.GetDeleted() || !bytes.Equal(reg.GetValue(), orig) {
		t.Fatalf("0-byte transient file clobbered synced register: %+v", reg)
	}
	// Restore file so subsequent tests see clean content.
	if err := os.WriteFile(keepPath, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Concurrent SaveInstruction / DeleteInstruction / applyAgentConfigSync under -race.
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			name := fmt.Sprintf("race-%d.md", i)
			for j := range 4 {
				_, _ = c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
					File:    name,
					Content: []byte(fmt.Sprintf("Iter %d-%d.\n", i, j)),
				})
				d.applyAgentConfigSync()
			}
			_, _ = c.DeleteInstruction(t.Context(), &protocol.DeleteInstruction{File: name})
		})
	}
	wg.Wait()

	// 3. Aggregate library count budget enforced in saveInstructionLocal.
	// Remove keep.md first, then fill up to MaxSyncedInstructions files.
	if _, err := c.DeleteInstruction(t.Context(), &protocol.DeleteInstruction{File: "keep.md"}); err != nil {
		t.Fatal(err)
	}
	for i := range syncstate.MaxSyncedInstructions {
		p := filepath.Join(d.instructionsDir(), fmt.Sprintf("cap-%02d.md", i))
		if err := os.WriteFile(p, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "over-cap.md",
		Content: []byte("overflow\n"),
	}); err == nil {
		t.Fatal("expected SaveInstruction to reject 65th instruction file over library limit")
	}
	// Updating an existing file within the 64-file cap still succeeds!
	if _, err := c.SaveInstruction(t.Context(), &protocol.SaveInstruction{
		File:    "cap-00.md",
		Content: []byte("updated\n"),
	}); err != nil {
		t.Fatalf("updating existing file at cap should succeed: %v", err)
	}
}

func TestInstructionsHooksAttachedStaleSeqRestartAndACPDelivery(t *testing.T) {
	d := meshDaemon(t, "inst-delivery")
	d.hookCommand = "/bin/mako hook /tmp/hooks.sock"
	d.hookRun = t.TempDir()

	// 1. DeliverySessionHook (agy) with hooksAttached=false must NOT mark deliveredNative.
	agyLaunch := &agentspec.Launch{
		Launch: agent.Launch{Command: []string{"agy"}, Dir: t.TempDir()},
	}
	cleanupNoHooks := d.attachSessionInstructions(t.Context(), "s-agy-nohook", &protocol.OpenSession{
		Agent:   "agy",
		Project: "/work/demo",
	}, agyLaunch, "", "", false, false)
	defer cleanupNoHooks()
	if d.sessionDeliveredNativeInstructions("s-agy-nohook") {
		t.Fatal("agy with hooksAttached=false must not be marked deliveredNative")
	}

	// 2. Restart persistence: native delivery marker survives clearing in-memory sessionInst
	// and deduplicates mcpServerInstructions after daemon restart; close cleanup removes dir.
	claudeLaunch := &agentspec.Launch{
		Launch: agent.Launch{Command: []string{"claude"}, Dir: t.TempDir()},
	}
	_ = d.attachSessionInstructions(t.Context(), "s-restart", &protocol.OpenSession{
		Agent:   "claude",
		Project: "/work/demo",
	}, claudeLaunch, "", "", false, true)
	if !d.sessionDeliveredNativeInstructions("s-restart") {
		t.Fatal("expected s-restart natively delivered")
	}
	// Simulate daemon restart: drop in-memory map, then restore from runDir.
	d.sessionInst.delete("s-restart")
	runDir, err := d.runDir()
	if err != nil {
		t.Fatal(err)
	}
	d.restoreSessionInstructions(runDir, "s-restart")
	if !d.sessionDeliveredNativeInstructions("s-restart") {
		t.Fatal("expected s-restart native delivery restored across restart")
	}
	// Also test lazy fallback when sessionInst is empty without explicit restoreSessionInstructions.
	d.sessionInst.delete("s-restart")
	if !d.sessionDeliveredNativeInstructions("s-restart") {
		t.Fatal("expected lazy marker check to reconstruct deliveredNative")
	}
	d.removeSessionInstructionsDir("s-restart")
	d.sessionInst.delete("s-restart")
	if d.sessionDeliveredNativeInstructions("s-restart") {
		t.Fatal("expected deliveredNative false after instructions dir removed")
	}

	// 3. Stale-seq SessionStart ordering: after a newer SessionStart (seq=200),
	// a stale SessionStart (seq=100) on the known conversation must NOT reply.
	s, err := session.StartHeadless(session.Spec{
		ID:      "s-agy-seq",
		NodeID:  d.config().NodeID,
		Agent:   "agy",
		Project: "/work/demo",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.sessions.add(s)
	defer d.sessions.remove("s-agy-seq")
	tok := d.hookToken("s-agy-seq")
	const convID = "33333333-3333-3333-3333-333333333333"
	// Pin conversation so ev takes the known-conversation switch branch.
	s.SetConversation(convID, "")
	if !s.ReportConversationStart(200) {
		t.Fatal("expected initial ReportConversationStart(200) to succeed")
	}

	sendSeqHook := func(seq int64) hookReply {
		t.Helper()
		serverConn, clientConn := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.serveHook(t.Context(), serverConn)
		}()
		msg := hookMessage{
			Session: "s-agy-seq",
			Token:   tok,
			Agent:   "agy",
			Inject:  true,
			Seq:     seq,
			Input:   json.RawMessage(fmt.Sprintf(`{"hook_event_name":"SessionStart","conversationId":%q}`, convID)),
		}
		line, _ := json.Marshal(msg)
		line = append(line, '\n')
		_, _ = clientConn.Write(line)
		var reply hookReply
		_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewDecoder(clientConn).Decode(&reply)
		_ = clientConn.Close()
		<-done
		return reply
	}

	staleReply := sendSeqHook(100)
	if len(staleReply.Output) != 0 {
		t.Fatalf("stale SessionStart (seq=100 < 200) should not receive instructions: %q", string(staleReply.Output))
	}
	if d.sessionDeliveredNativeInstructions("s-agy-seq") {
		t.Fatal("stale SessionStart must not mark deliveredNative")
	}

	// Fresh newer seq (300 > 200) composes on-the-fly, replies, and records sessionInst!
	freshReply := sendSeqHook(300)
	if len(freshReply.Output) == 0 {
		t.Fatal("fresh SessionStart (seq=300 > 200) should receive instructions on the fly")
	}
	if !d.sessionDeliveredNativeInstructions("s-agy-seq") {
		t.Fatal("successful SessionStart reply should record deliveredNative")
	}
	d.removeSessionInstructionsDir("s-agy-seq")

	// 4. ACP and non-native wrapper agents accurately report Delivery: "mcp" in
	// both ListInstructions and PreviewInstructions.
	if err := d.updateConfigFile(func(cfg *config.Config) {
		if cfg.Agents == nil {
			cfg.Agents = map[string]agentspec.Agent{}
		}
		cfg.Agents["claude"] = agentspec.Agent{
			Protocol: agentspec.ProtocolACP,
			Command:  []string{"claude-acp"},
		}
		cfg.Agents["codex"] = agentspec.Agent{
			Command: []string{"my-custom-codex-wrapper"},
		}
		cfg.Agents["agy"] = agentspec.Agent{
			Command: []string{"my-agy-wrapper"},
		}
	}); err != nil {
		t.Fatalf("updateConfigFile: %v", err)
	}
	c, err := client.Dial(t.Context(), d.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	list, err := c.ListInstructions(t.Context(), &protocol.ListInstructions{})
	if err != nil {
		t.Fatalf("ListInstructions: %v", err)
	}
	delivMap := map[string]string{}
	for _, del := range list.GetDeliveries() {
		delivMap[del.GetAgent()] = del.GetDelivery()
	}
	for _, ag := range []string{"claude", "codex", "agy"} {
		if got := delivMap[ag]; got != "mcp" {
			t.Errorf("ListInstructions delivery[%q] = %q, want mcp", ag, got)
		}
		prev, err := c.PreviewInstructions(t.Context(), &protocol.PreviewInstructions{Agent: ag})
		if err != nil {
			t.Fatalf("PreviewInstructions(%q): %v", ag, err)
		}
		if prev.GetDelivery() != "mcp" || prev.GetDeliveryDetail() != "Mako tools (MCP)" {
			t.Errorf("PreviewInstructions(%q) delivery = (%q, %q), want (mcp, Mako tools (MCP))", ag, prev.GetDelivery(), prev.GetDeliveryDetail())
		}
	}
}

// Claude Code and Codex keep the instructions a conversation started with, so
// a launch that continues one must not claim to have delivered its own.
func TestAttachSessionInstructionsToContinuedConversation(t *testing.T) {
	const id = "0f0e6c5e-6f0a-4a53-9d0b-0f4a5d1c2b3a"
	const snapshotHelp = "  --system-prompt-snapshot <on|off>  Record the system prompt"
	fresh := []string{"--system-prompt-snapshot", "off"}
	for _, tc := range []struct {
		name    string
		command []string
		help    agent.ProbeOutput
		native  bool
		fresh   bool
	}{
		{"claude new", []string{"claude", "--session-id", id}, agent.ProbeOutput{Stdout: snapshotHelp}, true, false},
		{"claude resume", []string{"claude", "--resume", id}, agent.ProbeOutput{Stdout: snapshotHelp}, true, true},
		{"claude fork", []string{"claude", "--resume", id, "--fork-session"}, agent.ProbeOutput{Stdout: snapshotHelp}, true, true},
		{"claude continue", []string{"claude", "--continue"}, agent.ProbeOutput{Stdout: snapshotHelp}, true, true},
		{"claude resume before snapshots", []string{"claude", "--resume", id}, agent.ProbeOutput{Stdout: "Usage: claude"}, true, false},
		{"claude resume, help fails", []string{"claude", "--resume", id}, agent.ProbeOutput{Err: errors.New("exit status 1")}, false, false},
		{"claude resume, user keeps snapshot", []string{"claude", "--resume", id, "--system-prompt-snapshot", "on"}, agent.ProbeOutput{Stdout: snapshotHelp}, false, false},
		{"claude resume, user turned snapshot off", []string{"claude", "--resume", id, "--system-prompt-snapshot=off"}, agent.ProbeOutput{Stdout: snapshotHelp}, true, false},
		{"claude resume, prompt operand snapshot off", []string{"claude", "--resume", id, "--append-system-prompt", "--system-prompt-snapshot=off"}, agent.ProbeOutput{Stdout: snapshotHelp}, true, true},
		{"claude resume, repeated snapshot last-wins on", []string{"claude", "--resume", id, "--system-prompt-snapshot", "off", "--system-prompt-snapshot", "on"}, agent.ProbeOutput{Stdout: snapshotHelp}, false, false},
		{"claude new, literal --resume after --", []string{"claude", "--", "--resume", id}, agent.ProbeOutput{Stdout: snapshotHelp}, true, false},
		{"codex new", []string{"codex"}, agent.ProbeOutput{}, true, false},
		{"codex new, profile named resume", []string{"codex", "-p", "resume"}, agent.ProbeOutput{}, true, false},
		{"codex resume", []string{"codex", "resume", id}, agent.ProbeOutput{}, false, false},
		{"codex fork", []string{"codex", "fork", id}, agent.ProbeOutput{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := meshDaemon(t, "inst-continue")
			d.probes.SetRunner(agent.ProbeRunnerFunc(func(context.Context, string, []string, time.Duration, map[string]string) agent.ProbeOutput {
				return tc.help
			}))
			launch := &agentspec.Launch{Launch: agent.Launch{
				Command: slices.Clone(tc.command), Dir: t.TempDir(), Env: map[string]string{"CODEX_HOME": t.TempDir()},
			}}
			cleanup := d.attachSessionInstructions(t.Context(), "s-cont", &protocol.OpenSession{
				Agent: tc.command[0], Project: "/work/demo",
			}, launch, "", "", false, true)
			defer cleanup()

			if got := len(launch.Command) >= 5 && slices.Equal(launch.Command[3:5], fresh); got != tc.fresh {
				t.Errorf("snapshot turned off = %v, want %v: %q", got, tc.fresh, launch.Command)
			}
			sess, err := session.StartHeadless(session.Spec{ID: "s-cont", NodeID: d.config().NodeID, Agent: tc.command[0], Project: "/work/demo"})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			wantDelivery := agent.DeliverySystemAppend
			if !tc.native {
				wantDelivery = agent.DeliveryNone
			}
			check := func(when string) {
				t.Helper()
				peer := &agentPeer{id: "s-cont", session: sess}
				text := d.mcpServerInstructions(peer)
				if full := strings.Contains(text, "typesets TeX"); full == tc.native {
					t.Errorf("%s: MCP carries the full instructions = %v, want %v", when, full, !tc.native)
				}
				if got := d.sessionInstructionRequestForPeer(peer).Delivery; got != wantDelivery {
					t.Errorf("%s: peer Delivery = %v, want %v", when, got, wantDelivery)
				}
			}
			check("after launch")
			// The daemon restarts and reads the marker back lazily via MCP.
			d.sessionInst.delete("s-cont")
			check("after lazy restart")
			// Also verify explicit restoreSessionInstructions preserves DeliveryNone.
			d.sessionInst.delete("s-cont")
			runDir, err := d.runDir()
			if err != nil {
				t.Fatal(err)
			}
			d.restoreSessionInstructions(runDir, "s-cont")
			check("after explicit restore")
		})
	}

	t.Run("claude failed WithInstructions does not leave snapshot off behind", func(t *testing.T) {
		d := meshDaemon(t, "inst-continue-fail")
		d.probes.SetRunner(agent.ProbeRunnerFunc(func(context.Context, string, []string, time.Duration, map[string]string) agent.ProbeOutput {
			return agent.ProbeOutput{Stdout: snapshotHelp}
		}))
		orig := []string{"claude", "--resume", id, "--append-system-prompt-file", filepath.Join(t.TempDir(), "missing.md")}
		launch := &agentspec.Launch{Launch: agent.Launch{
			Command: slices.Clone(orig), Dir: t.TempDir(),
		}}
		cleanup := d.attachSessionInstructions(t.Context(), "s-fail", &protocol.OpenSession{
			Agent: "claude", Project: "/work/demo",
		}, launch, "", "", false, true)
		defer cleanup()

		if !slices.Equal(launch.Command, orig) {
			t.Fatalf("failed WithInstructions mutated command: got %q, want %q", launch.Command, orig)
		}
	})
}
