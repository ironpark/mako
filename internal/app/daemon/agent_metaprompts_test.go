//go:build unix

package daemon

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func metaPromptDaemon(t *testing.T) (*layoutDaemon, func()) {
	t.Helper()
	d, s := projectMCPDaemon(t)
	l := &layoutDaemon{d: d, s: s, cs: projectMCPClient(t, d, s)}
	return l, d.approvals.hold()
}

const goodMetaPrompt = "---\ndescription: Review a file\nargs:\n  - name: file\n    required: true\n  - name: tone\n    type: select\n    options: [kind, blunt]\n    default: kind\n---\n{#match tone}\n{:kind}\nBe kind.\n{:blunt}\nBe blunt.\n{/match}\nReview {{file}}.\n"

func TestSaveMetaPromptRefusesInvalidInputs(t *testing.T) {
	l, _ := metaPromptDaemon(t)
	cases := []struct {
		args saveMetaPromptArgs
		want string
	}{
		{saveMetaPromptArgs{Name: "x", Content: "---\nargs: [\n---\nhi"}, "the meta prompt does not read: front matter:"},
		{saveMetaPromptArgs{Name: "x", Content: "---\nwhat: 1\n---\nhi"}, "field what not found"},
		{saveMetaPromptArgs{Name: "x", Content: "---\nargs: [{name: n, type: choice, options: [a]}]\n---\n{{n}}"}, `type "choice" was removed in Meta Prompts v2`},
		{saveMetaPromptArgs{Name: "x", Content: "---\nargs: [{name: n, type: count}]\n---\n{{n}}"}, `argument "n": no type "count"`},
		{saveMetaPromptArgs{Name: "x", Content: "---\nargs: [{name: t, type: select, options: [a, b], default: a}]\n---\n{#match t}{:a}A{/match}"}, `{#match t}: no arm matches "b"; add one, or {:else} for the rest`},
		{saveMetaPromptArgs{Name: "x", Content: "{{nope}}"}, "no argument, built-in variable or name defined before it is called nope"},
		{saveMetaPromptArgs{Name: "x", Content: "```js\nconst = ;\n```"}, "the meta prompt does not read:"},
		{saveMetaPromptArgs{Name: "../x", Content: "hi"}, `the name "../x" is not valid for a meta prompt`},
		{saveMetaPromptArgs{Name: "a/b", Content: "hi"}, "is not valid for a meta prompt"},
		{saveMetaPromptArgs{Name: `a\b`, Content: "hi"}, "is not valid for a meta prompt"},
		{saveMetaPromptArgs{Name: ".hidden", Content: "hi"}, "is not valid for a meta prompt"},
		{saveMetaPromptArgs{Name: "a b", Content: "hi"}, "is not valid for a meta prompt"},
		{saveMetaPromptArgs{Name: "", Content: "hi"}, "is not valid for a meta prompt"},
		{saveMetaPromptArgs{Name: strings.Repeat("a", 65), Content: "hi"}, "is not valid for a meta prompt"},
		{saveMetaPromptArgs{Name: "x", Scope: "builtin", Content: "hi"}, `unsupported scope "builtin"`},
		{saveMetaPromptArgs{Name: metaprompt.MetaName, Content: "hi"}, "//" + metaprompt.MetaName + " is a built-in meta prompt; choose another name, or set replace"},
		{saveMetaPromptArgs{Name: "proj-non-git", Scope: "project", Content: "hi"}, "project meta prompts require a git repository"},
		{saveMetaPromptArgs{Name: "big", Content: strings.Repeat("x", maxMetaPromptBytes+1)}, "maximum allowed is"},
	}
	for _, c := range cases {
		if _, why := l.call(t, toolSaveMetaPrompt, c.args); !strings.Contains(why, c.want) {
			t.Errorf("%q: %q, want %q", c.args.Name, why, c.want)
		}
	}
	if a := l.s.Info().GetApproval(); a != nil {
		t.Fatalf("the user was asked despite validation error: %v", a)
	}
}

func waitMetaPromptApproval(t *testing.T, l *layoutDaemon) *protocol.Approval {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a := l.s.Info().GetApproval(); a.GetKind() == protocol.ToolMetaPrompt {
			return a
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the session asked nothing")
	return nil
}

func TestSaveMetaPromptDaemonWritesAtomicallyOnAllow(t *testing.T) {
	l, _ := metaPromptDaemon(t)
	l.d.repoTrust = repotrust.Open(t.TempDir())
	answer := func(a *protocol.Approval, decision, message string) {
		t.Helper()
		if err := l.d.metaPromptAsks.answer(a.GetId(), metaPromptAnswer{decision: decision, message: message}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. User scope: save_meta_prompt returns immediately with pending_approval while keeping
	// the approval card up, even across turn completion, and writes atomically once allowed!
	out, why := l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{Name: "review", Content: goodMetaPrompt})
	if why != "" || out["status"] != "pending_approval" || out["approval_id"] == "" || out["name"] != "review" || out["scope"] != "user" || out["call"] != "//review <file:string> [tone:kind|blunt=kind]" {
		t.Fatalf("queued user scope: %v %s", out, why)
	}
	a := waitMetaPromptApproval(t, l)
	var in metaPromptInput
	if err := json.Unmarshal([]byte(a.GetInput()), &in); err != nil || in.Name != "review" || in.Content != goodMetaPrompt || in.Scope != "user" || in.Replace {
		t.Fatalf("approval input = %q: %v", a.GetInput(), err)
	}
	if a.GetTool() != toolSaveMetaPrompt || a.GetDetail() != "//review <file:string> [tone:kind|blunt=kind]" || a.GetId() != out["approval_id"] {
		t.Fatalf("approval %v", a)
	}
	// Agent finishing its turn must NOT dismiss the detached approval dialog.
	seq := time.Now().UnixNano()
	l.s.ReportStatus(protocol.AgentWorking, seq)
	l.s.ReportTurnEnd(seq + 1)
	l.s.ReportStatus(protocol.AgentIdle, seq+2)
	if cur := l.s.Info().GetApproval(); cur == nil || cur.GetId() != a.GetId() {
		t.Fatalf("detached approval was cleared by turn boundary: %v", cur)
	}
	answer(a, protocol.DecisionAllow, "")
	diskPath := filepath.Join(l.d.metaPromptsDir(), "review.md")
	data, err := os.ReadFile(diskPath)
	if err != nil || string(data) != goodMetaPrompt {
		t.Fatalf("expected daemon to write %s: err=%v data=%q", diskPath, err, string(data))
	}
	if l.s.Info().GetApproval() != nil || l.d.metaPromptAsks.owns(a.GetId()) {
		t.Fatal("the approval stayed")
	}

	// Existing user file without replace is rejected before asking user.
	if _, why := l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{Name: "review", Content: goodMetaPrompt}); !strings.Contains(why, "already exists in user scope") {
		t.Fatalf("expected already exists error, got %q", why)
	}

	// 2. Project scope: requires a git repository; daemon writes <repo>/.mako/meta-prompts/<name>.md AND records repotrust!
	if err := os.MkdirAll(filepath.Join(l.s.Info().GetProject(), ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Saving a builtin name in project scope without replace is rejected before asking user.
	if _, why := l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{
		Name:    metaprompt.MetaName,
		Content: "Custom project meta\n",
		Scope:   "project",
	}); !strings.Contains(why, "is a built-in meta prompt") {
		t.Fatalf("expected builtin replace error in project scope, got %q", why)
	}
	if l.s.Info().GetApproval() != nil {
		t.Fatal("user was asked despite builtin project conflict without replace")
	}
	// Saving a builtin name in project scope with replace=true queues approval and writes on Allow.
	out, why = l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{
		Name:    metaprompt.MetaName,
		Content: "Custom project meta\n",
		Scope:   "project",
		Replace: true,
	})
	if why != "" || out["status"] != "pending_approval" || out["name"] != metaprompt.MetaName || out["scope"] != "project" {
		t.Fatalf("queued builtin override in project scope: %v %s", out, why)
	}
	a = waitMetaPromptApproval(t, l)
	answer(a, protocol.DecisionAllow, "")

	projDyn := "```js\nreturn 'trusted-on-save';\n```\n"
	out, why = l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{
		Name:    "proj-script",
		Content: projDyn,
		Scope:   "project",
	})
	if why != "" || out["status"] != "pending_approval" || out["name"] != "proj-script" || out["scope"] != "project" {
		t.Fatalf("queued project scope: %v %s", out, why)
	}
	a = waitMetaPromptApproval(t, l)
	answer(a, protocol.DecisionAllow, "")
	projFile := filepath.Join(l.s.Info().GetProject(), ".mako", "meta-prompts", "proj-script.md")
	data, err = os.ReadFile(projFile)
	if err != nil || string(data) != projDyn {
		t.Fatalf("expected daemon to write %s: err=%v data=%q", projFile, err, string(data))
	}
	// Verify repotrust was automatically recorded for the saved project script!
	if !l.d.repoTrust.Trusted(l.s.Info().GetProject(), ".mako/meta-prompts/proj-script.md", []byte(projDyn)) {
		t.Fatal("expected saved project meta prompt to be automatically trusted in repotrust")
	}

	// 3. Declined decisions clear the approval card without overwriting the file.
	for _, c := range []struct {
		decision, message string
	}{
		{protocol.DecisionDeny, "call it lint"},
		{protocol.DecisionDeny, ""},
		{protocol.DecisionTerminal, ""},
	} {
		out, why := l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{Name: "review", Content: "New body", Replace: true})
		if why != "" || out["status"] != "pending_approval" {
			t.Fatalf("queued %s: %v %s", c.decision, out, why)
		}
		a := waitMetaPromptApproval(t, l)
		answer(a, c.decision, c.message)
		if l.s.Info().GetApproval() != nil || l.d.metaPromptAsks.owns(a.GetId()) {
			t.Fatalf("%s %q: approval stayed after answer", c.decision, c.message)
		}
	}
	// Confirm original file was not overwritten by declined attempts.
	if data, _ := os.ReadFile(diskPath); string(data) != goodMetaPrompt {
		t.Fatalf("declined save overwrote file: %q", string(data))
	}
}

func TestSaveMetaPromptWithNoWindow(t *testing.T) {
	l, window := metaPromptDaemon(t)
	window()
	l.d.approvals.mu.Lock()
	l.d.approvals.watched, l.d.approvals.here = time.Time{}, time.Time{}
	l.d.approvals.mu.Unlock()
	if _, why := l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{Name: "review", Content: goodMetaPrompt}); why != errMetaPromptNoWindow.Error() {
		t.Fatalf("with no window: %q", why)
	}
	if l.s.Info().GetApproval() != nil {
		t.Fatal("the user was asked with no window")
	}

	window = l.d.approvals.hold()
	out, why := l.call(t, toolSaveMetaPrompt, saveMetaPromptArgs{Name: "review", Content: goodMetaPrompt})
	if why != "" || out["status"] != "pending_approval" {
		t.Fatalf("queued with window: %v %s", out, why)
	}
	a := waitMetaPromptApproval(t, l)
	window()
	l.d.approvals.mu.Lock()
	l.d.approvals.watched, l.d.approvals.here = time.Time{}, time.Time{}
	l.d.approvals.mu.Unlock()
	waitFor(t, "approval withdrawn after window closes", func() bool {
		return l.s.Info().GetApproval() == nil && !l.d.metaPromptAsks.owns(a.GetId())
	})
}

func TestSaveMetaPromptWorksWithLayoutWatchOnly(t *testing.T) {
	l, window := metaPromptDaemon(t)
	window()
	l.d.approvals.mu.Lock()
	l.d.approvals.watched, l.d.approvals.here = time.Time{}, time.Time{}
	l.d.approvals.mu.Unlock()
	defer l.d.layouts.hold()()

	done := l.callLater(t, toolSaveMetaPrompt, saveMetaPromptArgs{Name: "review", Content: goodMetaPrompt})
	a := waitMetaPromptApproval(t, l)
	if err := l.d.metaPromptAsks.answer(a.GetId(), metaPromptAnswer{decision: protocol.DecisionAllow}); err != nil {
		t.Fatal(err)
	}
	if out, why := result(t, done); why != "" || out["name"] != "review" {
		t.Fatalf("saved with layout watch only: %v %s", out, why)
	}
}

func TestSaveMetaPromptSurvivesStatusLineHeartbeats(t *testing.T) {
	d := meshDaemon(t, "agy-mp-statusline")
	s, err := session.Start(session.Spec{
		ID: "agy-save", NodeID: d.config().NodeID, Agent: "agy", Project: t.TempDir(),
		Command: []string{"/bin/sh", "-c", "sleep 30"},
		Cols:    80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)
	defer d.layouts.hold()()

	type saveRes struct {
		out saveMetaPromptResult
		err error
	}
	done := make(chan saveRes, 1)
	go func() {
		out, err := d.saveMetaPromptMCP(t.Context(), s, saveMetaPromptArgs{Name: "review", Content: goodMetaPrompt})
		done <- saveRes{out: out, err: err}
	}()

	var a *protocol.Approval
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cur := s.Info().GetApproval(); cur.GetKind() == protocol.ToolMetaPrompt {
			a = cur
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if a == nil {
		t.Fatal("saveMetaPromptMCP never posted an approval on the session")
	}

	sendStatus := func(seq int64, payload string) {
		t.Helper()
		client, server := net.Pipe()
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			d.serveHook(t.Context(), server)
		}()
		if err := json.NewEncoder(client).Encode(hookMessage{Kind: statusArg, Session: s.ID(), Token: d.hookToken(s.ID()), Seq: seq, Input: json.RawMessage(payload)}); err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, client)
		_ = client.Close()
		<-srvDone
	}

	now := time.Now().UnixNano() + int64(time.Second)
	sendStatus(now, `{"agent_state":"tool_use"}`)
	sendStatus(now+1, `{"agent_state":"idle"}`)

	if got := s.Info().GetApproval(); got == nil || got.GetId() != a.GetId() {
		t.Fatalf("approval was cleared by agy statusLine heartbeat: got %v", got)
	}
	if err := d.metaPromptAsks.answer(a.GetId(), metaPromptAnswer{decision: protocol.DecisionAllow}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.err != nil || res.out.Name != "review" {
			t.Fatalf("saved after heartbeat: %+v, err=%v", res.out, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("saveMetaPromptMCP timed out after answer")
	}
}

func TestListMetaPromptsMCPWithMigration(t *testing.T) {
	l, _ := metaPromptDaemon(t)

	// Add a project meta prompt inside a git work tree.
	if err := os.MkdirAll(filepath.Join(l.s.Info().GetProject(), ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	projDir := filepath.Join(l.s.Info().GetProject(), ".mako", "meta-prompts")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "proj-helper.md"), []byte("---\ndescription: Helper\n---\nHelp!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Add a legacy unmigratable v1 template and legacy api=1 plugin.
	legacyDir := l.d.templatesLegacyDir()
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unmigratable := "```js run\nreturn 'boom';\n```\nBody\n"
	if err := os.WriteFile(filepath.Join(legacyDir, "broken-v1.md"), []byte(unmigratable), 0o644); err != nil {
		t.Fatal(err)
	}
	plugDir := filepath.Join(l.d.pluginsDirForMigrate(), "v1-plug")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.toml"), []byte("id = \"v1-plug\"\nversion = \"0.1.0\"\napi = 1\nentry = \"main.js\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, why := l.call(t, toolListMetaPrompts, listMetaPromptsArgs{IncludeMigration: true})
	if why != "" {
		t.Fatalf("list_meta_prompts failed: %s", why)
	}
	raw, _ := json.Marshal(out)
	var res listMetaPromptsResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	var sawProj, sawBuiltin, sawBrokenV1, sawV1Plug bool
	for _, it := range res.Items {
		if it.Name == "proj-helper" && it.Scope == "project" {
			sawProj = true
		}
		if it.Name == metaprompt.MigrateName && it.Scope == "builtin" {
			sawBuiltin = true
		}
	}
	for _, mi := range res.MigrationItems {
		if mi.Kind == "meta-prompt" && mi.Name == "broken-v1" && mi.Status == "needs_agent" && mi.Original == unmigratable && len(mi.Diagnostics) > 0 {
			sawBrokenV1 = true
		}
		if mi.Kind == "plugin" && mi.Name == "v1-plug" && mi.Status == "needs_agent" && len(mi.Diagnostics) > 0 {
			sawV1Plug = true
		}
	}
	if !sawProj || !sawBuiltin || !sawBrokenV1 || !sawV1Plug {
		t.Fatalf("list_meta_prompts missing expected items (proj=%v builtin=%v brokenV1=%v v1Plug=%v): %+v", sawProj, sawBuiltin, sawBrokenV1, sawV1Plug, res)
	}
}
