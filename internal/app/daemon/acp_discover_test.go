package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	acpDiscoverHelperEnv     = "MAKO_TEST_ACP_DISCOVER_HELPER"
	acpDiscoverHelperDir1Env = "MAKO_TEST_ACP_DISCOVER_DIR1"
	acpDiscoverHelperDir2Env = "MAKO_TEST_ACP_DISCOVER_DIR2"
)

func TestACPDiscoverHelper(t *testing.T) {
	if os.Getenv(acpDiscoverHelperEnv) == "" {
		return
	}
	dir1 := os.Getenv(acpDiscoverHelperDir1Env)
	dir2 := os.Getenv(acpDiscoverHelperDir2Env)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion int    `json:"protocolVersion"`
				SessionID       string `json:"sessionId"`
				Cwd             string `json:"cwd"`
			} `json:"params"`
		}
		if json.Unmarshal(raw, &req) != nil || len(req.ID) == 0 {
			continue
		}
		id := string(req.ID)
		switch req.Method {
		case "initialize":
			if req.Params.ProtocolVersion != 1 {
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"only v1 supported"}}`+"\n", id)
				continue
			}
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"copilot-cli","version":"1.0.5"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}}}}`+"\n", id)

		case "session/list":
			type item struct {
				SessionID string `json:"sessionId"`
				Cwd       string `json:"cwd"`
				Title     string `json:"title"`
				UpdatedAt string `json:"updatedAt"`
			}
			all := []item{
				{
					SessionID: "ext-copilot-101",
					Cwd:       dir1,
					Title:     "Fix Windows Job Object cleanup",
					UpdatedAt: "2026-04-12T09:00:00Z",
				},
				{
					SessionID: "ext-copilot-202",
					Cwd:       dir2,
					Title:     "Add ACP presets",
					UpdatedAt: "2026-04-12T10:00:00Z",
				},
			}
			var filtered []item
			for _, it := range all {
				if req.Params.Cwd == "" || req.Params.Cwd == it.Cwd {
					filtered = append(filtered, it)
				}
			}
			payload, _ := json.Marshal(map[string]any{"sessions": filtered})
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, string(payload))

		case "session/load":
			sid := req.Params.SessionID
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"user_message_chunk","messageId":"u-1","content":{"type":"text","text":"How do Win32 Job Objects work?"}}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","messageId":"a-1","content":{"type":"text","text":"Use JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so grandchildren never leak."}}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)

		case "session/prompt":
			sid := req.Params.SessionID
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","messageId":"a-2","content":{"type":"text","text":"Follow-up turn on imported session."}}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", id)

		default:
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
		}
	}
}

func TestACPExternalSessionDiscoveryImportAndHydration(t *testing.T) {
	otherProject := t.TempDir()
	cmd := []string{os.Args[0], "-test.run=^TestACPDiscoverHelper$", "--", "discover-agent"}
	acpproto.DefaultVersionCache.Delete(acpproto.BinaryCacheKey(cmd))

	d, project := newACPTestDaemon(t, nil)
	d.updateConfig(func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"copilot": {
				Command: cmd,
				Env: map[string]string{
					acpDiscoverHelperEnv:     "1",
					acpDiscoverHelperDir1Env: project,
					acpDiscoverHelperDir2Env: otherProject,
				},
				Protocol: agentspec.ProtocolACP,
			},
		}
	})

	// 1. Discover all external sessions via session/list.
	listed, err := d.listExternalACPSessionsLocal(t.Context(), &protocol.ListExternalACPSessions{
		Agent: "copilot",
	})
	if err != nil {
		t.Fatalf("listExternalACPSessionsLocal: %v", err)
	}
	if listed.GetProtocolVersion() != "v1" || len(listed.GetSessions()) != 2 {
		t.Fatalf("unexpected listed response: %+v", listed)
	}
	if listed.GetSessions()[0].GetAlreadyImported() || listed.GetSessions()[1].GetAlreadyImported() {
		t.Fatalf("expected neither session imported yet: %+v", listed.GetSessions())
	}

	// 2. Filter by cwd.
	filtered, err := d.listExternalACPSessionsLocal(t.Context(), &protocol.ListExternalACPSessions{
		Agent: "copilot",
		Cwd:   project,
	})
	if err != nil {
		t.Fatalf("listExternalACPSessionsLocal(cwd): %v", err)
	}
	if len(filtered.GetSessions()) != 1 || filtered.GetSessions()[0].GetAcpSessionId() != "ext-copilot-101" {
		t.Fatalf("filtered sessions = %+v", filtered.GetSessions())
	}

	// 3. Import ext-copilot-101 without passing Cwd or Title (auto-resolved via session/list).
	imp1, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		AcpSessionId: "ext-copilot-101",
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal: %v", err)
	}
	if imp1.GetAlreadyExisted() {
		t.Fatal("first import reported AlreadyExisted = true")
	}
	makoID := imp1.GetSession().GetId()
	if makoID == "" || imp1.GetSession().GetProject() != project {
		t.Fatalf("imported session = %+v, want project %q", imp1.GetSession(), project)
	}
	if imp1.GetSession().GetAutoTitle() != "Fix Windows Job Object cleanup" {
		t.Fatalf("AutoTitle = %q, want %q", imp1.GetSession().GetAutoTitle(), "Fix Windows Job Object cleanup")
	}
	if imp1.GetSession().GetState() != protocol.StateStopped || imp1.GetSession().GetCaps()&protocol.CapACP == 0 {
		t.Fatalf("imported session state/caps = %v / %#x", imp1.GetSession().GetState(), imp1.GetSession().GetCaps())
	}

	// 4. Repeat import is idempotent.
	impDup, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		AcpSessionId: "ext-copilot-101",
	})
	if err != nil {
		t.Fatalf("duplicate importExternalACPSessionLocal: %v", err)
	}
	if !impDup.GetAlreadyExisted() || impDup.GetSession().GetId() != makoID {
		t.Fatalf("duplicate import = %+v, want AlreadyExisted=true id=%s", impDup, makoID)
	}

	// 5. ListExternalACPSessions annotates already_imported and honors exclude_imported.
	afterImport, err := d.listExternalACPSessionsLocal(t.Context(), &protocol.ListExternalACPSessions{
		Agent: "copilot",
	})
	if err != nil {
		t.Fatalf("listExternalACPSessionsLocal after import: %v", err)
	}
	if !afterImport.GetSessions()[0].GetAlreadyImported() || afterImport.GetSessions()[0].GetMakoSessionId() != makoID {
		t.Fatalf("expected session[0] annotated as imported (%s), got %+v", makoID, afterImport.GetSessions()[0])
	}
	unimportedOnly, err := d.listExternalACPSessionsLocal(t.Context(), &protocol.ListExternalACPSessions{
		Agent:           "copilot",
		ExcludeImported: true,
	})
	if err != nil {
		t.Fatalf("listExternalACPSessionsLocal(exclude_imported): %v", err)
	}
	if len(unimportedOnly.GetSessions()) != 1 || unimportedOnly.GetSessions()[0].GetAcpSessionId() != "ext-copilot-202" {
		t.Fatalf("exclude_imported sessions = %+v", unimportedOnly.GetSessions())
	}

	// 6. Resuming the imported session loads & hydrates external history into Mako's transcript.
	resumed, err := d.resumeSession(t.Context(), makoID)
	if err != nil {
		t.Fatalf("resumeSession(%s): %v", makoID, err)
	}
	t.Cleanup(func() { _ = resumed.Close() })

	chat, err := d.chatForSession(t.Context(), resumed, transcript.Span{})
	if err != nil {
		t.Fatalf("chatForSession: %v", err)
	}
	var roles, texts []string
	for _, msg := range chat.GetMessages() {
		roles = append(roles, msg.GetRole())
		texts = append(texts, msg.GetText())
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "How do Win32 Job Objects work?") ||
		!strings.Contains(joined, "Use JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so grandchildren never leak.") {
		t.Fatalf("hydrated chat missing replayed external history: roles=%v texts=%v", roles, texts)
	}
}
