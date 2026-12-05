package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestRealOMPRPCModesAndSideQuestions(t *testing.T) {
	bin := os.Getenv("MAKO_TEST_REAL_OMP")
	if bin == "" {
		t.Skip("set MAKO_TEST_REAL_OMP to a current OMP binary")
	}
	t.Setenv("MAKO_HOME", t.TempDir())
	root := t.TempDir()
	requests := make(chan string, 20)
	holding := make(chan struct{}, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		select {
		case requests <- string(body):
		default:
		}
		if strings.Contains(string(body), "mako-native-queue-blocker") {
			select {
			case holding <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-t.Context().Done():
			}
			return
		}
		prefix := strings.Split(r.URL.Path, "/")[1]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"id\":\"mako\",\"object\":\"chat.completion.chunk\",\"model\":\"sample\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"%s-response\"},\"finish_reason\":null}]}\n\n", prefix)
		fmt.Fprint(w, "data: {\"id\":\"mako\",\"object\":\"chat.completion.chunk\",\"model\":\"sample\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	models := "providers:\n"
	for _, name := range []string{"mako-a", "mako-b"} {
		models += fmt.Sprintf(`  %s:
    baseUrl: %s/%s/v1
    api: openai-completions
    auth: none
    models:
      - id: sample
        name: Same Model
        reasoning: true
        contextWindow: 128000
        maxTokens: 8192
`, name, provider.URL, name)
	}
	if err := os.WriteFile(filepath.Join(root, "models.yml"), []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	omp := agentspec.Agent{
		Protocol: agentspec.ProtocolOMPRPC,
		Command:  []string{bin},
		Args:     []string{"--session-dir", filepath.Join(root, "sessions"), "--offline", "--no-lsp", "--no-extensions", "--no-tools"},
		Model:    "mako-a/sample",
		Env:      map[string]string{"HOME": root, "PI_CODING_AGENT_DIR": root, "XDG_CONFIG_HOME": root, "XDG_DATA_HOME": root},
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"omp": omp})
	skillDir := filepath.Join(project, ".omp", "skills", "mako-test")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: mako-test\ndescription: Local native RPC skill fixture\n---\nRespond with the fixture text.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	prelaunch, err := d.listAgentModels(ctx, &protocol.ListAgentModels{Agent: "omp", Project: project})
	if err != nil || !slices.ContainsFunc(prelaunch.GetModels(), func(model *protocol.AgentModel) bool { return model.GetId() == "mako-b/sample" }) {
		t.Fatalf("prelaunch RPC model discovery: %v, %v", prelaunch, err)
	}
	skills, err := d.listPrelaunchSkills(ctx, &protocol.ListCommands{Agent: "omp", Project: project})
	if err != nil || !slices.ContainsFunc(skills.GetCommands(), func(cmd *protocol.Command) bool { return cmd.GetName() == "skill:mako-test" }) {
		t.Fatalf("prelaunch RPC skill discovery: %v, %v", skills, err)
	}
	s, err := d.openSession(ctx, &protocol.OpenSession{Agent: "omp", Project: project, Prompt: "/skill:mako-test primary turn"})
	if err != nil {
		t.Fatal(err)
	}
	b := d.ompRPCBridge(s.ID())
	if info := s.Info(); b == nil || d.acpBridge(s.ID()) != nil || !info.GetHeadless() || info.GetAgentProtocol() != agentspec.ProtocolOMPRPC {
		t.Fatalf("RPC session started with the wrong backend: %v", info)
	}
	waitForChatReply(t, d, s.ID(), "mako-a-response")
	waitForWithin(t, 5*time.Second, "native model picker exposes its quick role", func() bool {
		return slices.ContainsFunc(s.Info().GetControls().GetModelCatalog(), func(m *protocol.AgentModel) bool {
			return m.GetId() == "mako-a/sample" && slices.Contains(m.GetQuickRoles(), "default")
		})
	})
	if err := b.configure(ctx, &protocol.ConfigureAgent{Model: "mako-a/sample", ModelRole: "default"}); err != nil {
		t.Fatalf("select an advertised native quick role: %v", err)
	}
	if err := b.configure(ctx, &protocol.ConfigureAgent{Model: "mako-b/sample", Effort: "xhigh"}); err != nil {
		t.Fatal(err)
	}
	if usage := s.Reported(); usage.GetModel() != "mako-b/sample" || usage.GetEffort() != "xhigh" {
		t.Fatalf("model and effort did not update together: %v", usage)
	}
	side := func(question, record string) *protocol.SideQuestionAnswer {
		t.Helper()
		answer, err := d.askSideQuestion(ctx, &protocol.AskSideQuestion{SessionId: s.ID(), Question: question, RecordId: record})
		if err != nil || answer.GetAnswer() != "mako-b-response" || answer.GetRecordId() == "" || answer.GetMode() != protocol.SideQuestionModeNative {
			t.Fatalf("native BTW %q: %v, %v", question, answer, err)
		}
		return answer
	}
	before := countAssistantMessages(t, d, s.ID())
	first := side("first-native-btw", "")
	if second := side("second-native-btw", first.GetRecordId()); second.GetRecordId() != first.GetRecordId() {
		t.Fatalf("follow-up opened a different topic: %v, %v", first, second)
	}
	if after := countAssistantMessages(t, d, s.ID()); after != before {
		t.Fatalf("BTW changed the main transcript: %d -> %d", before, after)
	}
	front, back := net.Pipe()
	stream := transport.NewStream(front)
	t.Cleanup(func() { _ = stream.Close() })
	go func() {
		server := transport.NewStream(back)
		defer server.Close()
		_ = d.serveStream(ctx, server, false)
	}()
	if err := front.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := transport.Greet(stream, &protocol.Hello{}); err != nil {
		t.Fatal(err)
	}
	query := func(command string, input, out any) {
		t.Helper()
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.CallContext[*protocol.OMPActionResult](ctx, stream, protocol.TypeOMPAction, &protocol.OMPAction{
			SessionId: s.ID(), Command: command, Input: data,
		})
		if err != nil {
			t.Fatalf("desktop %s: %v", command, err)
		}
		if err := json.Unmarshal(response.GetData(), out); err != nil {
			t.Fatalf("decode desktop %s: %v", command, err)
		}
	}
	var picker ompview.ModelPickerResult
	query("models.picker", ompview.ModelPickerQuery{Query: "mako-b/sample"}, &picker)
	if !slices.ContainsFunc(picker.Rows, func(row ompview.ModelPickerRow) bool {
		return row.ID == "mako-b/sample" && row.Current
	}) {
		t.Fatalf("desktop model search lost the active model: %+v", picker)
	}
	var history ompview.BTWHistory
	query("btw.history", ompview.BTWSession{ConversationID: s.Info().GetConversationId()}, &history)
	if !slices.ContainsFunc(history.Topics, func(topic ompview.BTWTopic) bool {
		return topic.ID == first.GetRecordId() && len(topic.Turns) == 2 &&
			topic.Turns[0].Question == "first-native-btw" && topic.Turns[1].Question == "second-native-btw"
	}) {
		t.Fatalf("desktop history did not preserve the native topic: %+v", history)
	}
	sawFollowup := false
	for len(requests) != 0 {
		body := <-requests
		if strings.Contains(body, "second-native-btw") {
			sawFollowup = strings.Contains(body, "first-native-btw")
		}
	}
	if !sawFollowup {
		t.Fatal("the native BTW follow-up did not receive the first answer's context")
	}
	sendAndWaitTurn(t, d, s, "a normal turn to fork", "mako-b-response")
	waitForWithin(t, 5*time.Second, "OMP RPC turn idle", func() bool { return !protocol.AtWork(s.Info().GetStatus()) })
	beforeFork := s.Info().GetConversationId()
	var tree ompview.Tree
	query("tree.list", nil, &tree)
	index := slices.IndexFunc(tree.Entries, func(entry ompview.TreeEntry) bool { return entry.Kind == "user" && entry.Forkable })
	if index < 0 || tree.LeafID == "" {
		t.Fatalf("native tree omitted the active branch: %+v", tree)
	}
	var fork ompview.TreeFork
	if err := front.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	query("tree.fork", ompview.TreeTarget{EntryID: tree.Entries[index].ID}, &fork)
	var afterFork ompview.Tree
	query("tree.list", nil, &afterFork)
	if fork.Session.GetId() == "" || fork.Session.GetId() == s.ID() || fork.Session.GetConversationId() == "" ||
		fork.Session.GetConversationId() == beforeFork || s.Info().GetConversationId() != beforeFork ||
		d.ompRPCBridge(fork.Session.GetId()) == nil || afterFork.LeafID != tree.LeafID {
		t.Fatalf("branch did not create a separate session without moving the source: fork %v, source leaf %q -> %q",
			fork.Session, tree.LeafID, afterFork.LeafID)
	}
	if err := b.prompt(ctx, "mako-native-queue-blocker"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-holding:
	case <-time.After(5 * time.Second):
		t.Fatal("native queue fixture did not enter a running turn")
	}
	if err := b.prompt(ctx, "restore-this-native-follow-up"); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 5*time.Second, "native follow-up visible in the desktop queue", func() bool {
		return s.Info().GetOmpQueueCount() == 1
	})
	var restored ompview.QueueRestored
	query("queue.abort", nil, &restored)
	if !slices.Contains(restored.Messages, "restore-this-native-follow-up") {
		t.Fatalf("stop did not restore the queued follow-up: %+v", restored)
	}
	waitForWithin(t, 5*time.Second, "native queue drained", func() bool { return s.Info().GetOmpQueueCount() == 0 })
	waitForWithin(t, 5*time.Second, "native turn interrupted", func() bool { return !protocol.AtWork(s.Info().GetStatus()) })
	empty, err := d.openSession(ctx, &protocol.OpenSession{Agent: "omp", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := d.readChatLocal(ctx, &protocol.ReadChat{SessionId: empty.ID()})
	if err != nil || !initial.GetSupported() || len(initial.GetMessages()) != 0 || initial.GetUsage().GetModel() != "mako-a/sample" {
		t.Fatalf("new RPC session before its first prompt: %v, %v", initial, err)
	}
	if _, err := d.sleepSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	if err := d.updateConfigFile(func(c *config.Config) {
		omp.Protocol = agentspec.ProtocolACP
		omp.Command = []string{bin, "acp"}
		c.Agents["omp"] = omp
	}); err != nil {
		t.Fatal(err)
	}
	resumed, err := d.resumeSession(ctx, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if info := resumed.Info(); info.GetAgentProtocol() != agentspec.ProtocolOMPRPC || info.GetConversationId() != s.Info().GetConversationId() {
		t.Fatalf("resume adopted the new default or changed conversations: %v", info)
	}
	if model := resumed.Reported().GetModel(); model != "mako-b/sample" {
		t.Fatalf("resume did not retain the selected native model: %q", model)
	}
	acp, err := d.openSession(ctx, &protocol.OpenSession{Agent: "omp", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if !acp.IsHeadless() || d.acpBridge(acp.ID()) == nil || d.ompRPCBridge(resumed.ID()) == nil {
		t.Fatalf("native RPC and ACP did not remain active together: RPC %s, ACP %v", resumed.ID(), acp.Info())
	}
}
