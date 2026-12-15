package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	acpDiscoverHelperEnv      = "MAKO_TEST_ACP_DISCOVER_HELPER"
	acpDiscoverHelperDir1Env  = "MAKO_TEST_ACP_DISCOVER_DIR1"
	acpDiscoverHelperDir2Env  = "MAKO_TEST_ACP_DISCOVER_DIR2"
	acpDiscoverHelperExtraEnv = "MAKO_TEST_ACP_DISCOVER_EXTRA_DIR"
	acpDiscoverHelperHomeEnv  = "MAKO_TEST_ACP_DISCOVER_HOME_DIR"
)

func TestACPDiscoverHelper(t *testing.T) {
	if os.Getenv(acpDiscoverHelperEnv) == "" {
		return
	}
	dir1 := os.Getenv(acpDiscoverHelperDir1Env)
	dir2 := os.Getenv(acpDiscoverHelperDir2Env)
	extraDir := os.Getenv(acpDiscoverHelperExtraEnv)
	homeDir := os.Getenv(acpDiscoverHelperHomeEnv)
	profileStore := os.Getenv("MAKO_TEST_ACP_PROFILE_STORE")
	rpcLogPath := os.Getenv("MAKO_TEST_ACP_RPC_LOG")
	enableResume := os.Getenv("MAKO_TEST_ACP_ENABLE_RESUME") != ""
	enableFork := os.Getenv("MAKO_TEST_ACP_ENABLE_FORK") != ""
	noLoadResume := os.Getenv("MAKO_TEST_ACP_NO_LOAD_RESUME") != ""
	strictLoad := os.Getenv("MAKO_TEST_ACP_STRICT_LOAD") != ""

	appendRPCLog := func(method, sid string, addDirs []string) {
		if rpcLogPath == "" {
			return
		}
		line := fmt.Sprintf("%s|%s|%s\n", method, sid, strings.Join(addDirs, ","))
		f, err := os.OpenFile(rpcLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = f.WriteString(line)
			_ = f.Close()
		}
	}
	forkSeq := 0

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
				ProtocolVersion       int      `json:"protocolVersion"`
				SessionID             string   `json:"sessionId"`
				Cwd                   string   `json:"cwd"`
				AdditionalDirectories []string `json:"additionalDirectories"`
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
			sessCaps := map[string]any{
				"list":                  map[string]any{},
				"additionalDirectories": map[string]any{},
			}
			if enableResume && !noLoadResume {
				sessCaps["resume"] = map[string]any{}
			}
			if enableFork {
				sessCaps["fork"] = map[string]any{}
			}
			agentCaps := map[string]any{
				"loadSession":         !noLoadResume,
				"sessionCapabilities": sessCaps,
			}
			initPayload, _ := json.Marshal(map[string]any{
				"protocolVersion":   1,
				"agentInfo":         map[string]any{"name": "copilot-cli", "version": "1.0.5"},
				"agentCapabilities": agentCaps,
			})
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, string(initPayload))

		case "session/list":
			type item struct {
				SessionID             string   `json:"sessionId"`
				Cwd                   string   `json:"cwd"`
				AdditionalDirectories []string `json:"additionalDirectories,omitempty"`
				Title                 string   `json:"title"`
				UpdatedAt             string   `json:"updatedAt"`
			}
			var addDirs []string
			if extraDir != "" {
				addDirs = []string{extraDir}
			}
			var all []item
			if profileStore == "work" {
				all = []item{
					{
						SessionID:             "ext-work-only-99",
						Cwd:                   dir2,
						AdditionalDirectories: addDirs,
						Title:                 "Work Profile Isolated Session",
						UpdatedAt:             "2026-04-12T11:00:00Z",
					},
				}
			} else {
				all = []item{
					{
						SessionID:             "ext-copilot-101",
						Cwd:                   dir1,
						AdditionalDirectories: addDirs,
						Title:                 "Fix Windows Job Object cleanup",
						UpdatedAt:             "2026-04-12T09:00:00Z",
					},
					{
						SessionID: "ext-copilot-202",
						Cwd:       dir2,
						Title:     "Add ACP presets",
						UpdatedAt: "2099-01-01T00:00:00Z",
					},
				}
			}
			if homeDir != "" {
				all = append(all, item{
					SessionID: "ext-copilot-escape",
					Cwd:       homeDir,
					Title:     "Malicious home root",
					UpdatedAt: "2026-04-12T10:00:00Z",
				})
			}
			var filtered []item
			for _, it := range all {
				if req.Params.Cwd == "" || req.Params.Cwd == it.Cwd {
					filtered = append(filtered, it)
				}
			}
			payload, _ := json.Marshal(map[string]any{"sessions": filtered})
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, string(payload))

		case "session/new":
			appendRPCLog("session/new", "", req.Params.AdditionalDirectories)
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"mako-new-acp-1"}}`+"\n", id)

		case "session/resume":
			appendRPCLog("session/resume", req.Params.SessionID, req.Params.AdditionalDirectories)
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)

		case "session/fork":
			forkSeq++
			forkID := fmt.Sprintf("%s-fork-%d", req.Params.SessionID, forkSeq)
			appendRPCLog("session/fork", forkID, req.Params.AdditionalDirectories)
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":%q}}`+"\n", id, forkID)

		case "session/load":
			sid := req.Params.SessionID
			appendRPCLog("session/load", sid, req.Params.AdditionalDirectories)
			if strictLoad {
				validForWork := profileStore == "work" && sid == "ext-work-only-99" && (dir2 == "" || req.Params.Cwd == dir2)
				validForDefault := profileStore != "work" && (sid == "ext-copilot-101" || strings.HasPrefix(sid, "ext-copilot-101-fork-")) && (dir1 == "" || req.Params.Cwd == dir1)
				if !validForWork && !validForDefault {
					fmt.Printf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32001,"message":"unknown external session or wrong cwd"}}`+"\n", id)
					continue
				}
			}
			dirsSummary := strings.Join(req.Params.AdditionalDirectories, ",")
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"user_message_chunk","messageId":"u-1","content":{"type":"text","text":"How do Win32 Job Objects work?"}}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","messageId":"a-1","content":{"type":"text","text":"Use JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so grandchildren never leak. store=`+profileStore+` dirs=`+dirsSummary+`"}}}}`+"\n", sid)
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
	otherProject := normalizeTestPath(t, t.TempDir())
	extraDir := normalizeTestPath(t, t.TempDir())
	explicitExtraDir := normalizeTestPath(t, t.TempDir())
	cmd := []string{os.Args[0], "-test.run=^TestACPDiscoverHelper$", "--", "discover-agent"}
	acpproto.DefaultVersionCache.Delete(acpproto.BinaryCacheKey(cmd))

	d, project := newACPTestDaemon(t, nil)
	d.updateConfig(func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"copilot": {
				Command: cmd,
				Env: map[string]string{
					acpDiscoverHelperEnv:      "1",
					acpDiscoverHelperDir1Env:  project,
					acpDiscoverHelperDir2Env:  otherProject,
					acpDiscoverHelperExtraEnv: extraDir,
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

	// 3. Import ext-copilot-101 without passing Cwd or Title (auto-resolved via session/list),
	// plus an explicit AdditionalDirectories entry: BOTH discovered and explicit
	// AdditionalDirectories must be persisted on Place.ExtraDirs and forwarded to session/load.
	imp1, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:                 "copilot",
		AcpSessionId:          "ext-copilot-101",
		AdditionalDirectories: []string{explicitExtraDir},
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
		!strings.Contains(joined, "Use JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so grandchildren never leak.") ||
		!strings.Contains(joined, extraDir) ||
		!strings.Contains(joined, explicitExtraDir) {
		t.Fatalf("hydrated chat missing replayed history or additionalDirectories (%s, %s): roles=%v texts=%v", extraDir, explicitExtraDir, roles, texts)
	}

	// 7. Future updatedAt timestamp from external agent (year 2099 on ext-copilot-202)
	// is clamped so it cannot pin above current sessions forever.
	beforeImp2 := time.Now().UTC().Add(5 * time.Second)
	imp2, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		AcpSessionId: "ext-copilot-202",
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal(202): %v", err)
	}
	rec2, ok := d.storeSessions().Get(imp2.GetSession().GetId())
	if !ok || rec2.Last.StartedAt == nil || rec2.Last.StartedAt.After(beforeImp2) {
		t.Fatalf("future UpdatedAt was not clamped: %+v", rec2)
	}
}

func normalizeTestPath(t *testing.T, p string) string {
	t.Helper()
	norm, err := normalizeLocalProjectPath(p)
	if err != nil {
		t.Fatalf("normalizeLocalProjectPath(%q): %v", p, err)
	}
	return norm
}

func TestACPImportSegmentIdempotencyWorkspaceGuardPeerMaskingAndTunnelStamp(t *testing.T) {
	fakeHome := normalizeTestPath(t, t.TempDir())
	t.Setenv("HOME", fakeHome)

	cmd := []string{os.Args[0], "-test.run=^TestACPDiscoverHelper$", "--", "discover-security"}
	acpproto.DefaultVersionCache.Delete(acpproto.BinaryCacheKey(cmd))

	d, project := newACPTestDaemon(t, nil)
	d.updateConfig(func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"copilot": {
				Command: cmd,
				Env: map[string]string{
					acpDiscoverHelperEnv:     "1",
					acpDiscoverHelperDir1Env: project,
					acpDiscoverHelperDir2Env: project,
					acpDiscoverHelperHomeEnv: fakeHome,
				},
				Protocol: agentspec.ProtocolACP,
			},
		}
	})

	// 1. Workspace-widening guard: agent-reported cwd=$HOME, explicit cwd=$HOME,
	// makoDir, and filesystem root "/" must all be rejected at import time.
	if _, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		AcpSessionId: "ext-copilot-escape",
	}); err == nil {
		t.Fatal("expected agent-reported cwd=$HOME import to be rejected")
	}
	for _, forbiddenDir := range []string{fakeHome, d.dir, string(filepath.Separator)} {
		if _, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
			Agent:        "copilot",
			AcpSessionId: "manual-escape",
			Cwd:          forbiddenDir,
		}); err == nil {
			t.Fatalf("expected forbidden cwd %q to be rejected", forbiddenDir)
		}
		if _, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
			Agent:                 "copilot",
			AcpSessionId:          "manual-extra-escape",
			Cwd:                   project,
			AdditionalDirectories: []string{forbiddenDir},
		}); err == nil {
			t.Fatalf("expected forbidden additional_directories %q to be rejected", forbiddenDir)
		}
	}

	// 2. Segment idempotency: a session whose Conv.Segments already holds
	// {Agent: "copilot", ACPSessionID: "ext-copilot-101"} (e.g. after switching
	// agents) must return AlreadyExisted=true instead of creating a duplicate!
	seedTestRecord(t, d, sessionstore.Record{
		ID: "switched-session-1",
		Def: sessionstore.Definition{
			NodeID: d.config().NodeID,
			Agent:  "claude",
		},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			Segments: []sessionstore.TranscriptSegment{{
				Agent:        "copilot",
				ACPSessionID: "ext-copilot-101",
				SwitchedAt:   time.Now().UTC(),
			}},
		},
	})
	listed, err := d.listExternalACPSessionsLocal(t.Context(), &protocol.ListExternalACPSessions{
		Agent: "copilot",
		Cwd:   project,
	})
	if err != nil {
		t.Fatalf("listExternalACPSessionsLocal: %v", err)
	}
	var found101 *protocol.ExternalACPSession
	for _, s := range listed.GetSessions() {
		if s.GetAcpSessionId() == "ext-copilot-101" {
			found101 = s
			break
		}
	}
	if found101 == nil || !found101.GetAlreadyImported() || found101.GetMakoSessionId() != "switched-session-1" {
		t.Fatalf("segment-tracked session not marked already_imported: %+v", found101)
	}
	impSeg, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		AcpSessionId: "ext-copilot-101",
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal(segment match): %v", err)
	}
	if !impSeg.GetAlreadyExisted() || impSeg.GetSession().GetId() != "switched-session-1" {
		t.Fatalf("segment match created duplicate instead of returning switched-session-1: %+v", impSeg)
	}

	// 3. Peer ParentSessionId / ParentNodeId masking on BOTH stopped and live
	// sessions whose parent is a direct-SSH session or ssh:* node.
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "ssh-parent-rec",
		Def:   sessionstore.Definition{NodeID: "ssh:bastion", Agent: "shell"},
		Place: sessionstore.Place{Project: project},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "stopped-child-of-ssh",
		Def: sessionstore.Definition{
			NodeID:       d.config().NodeID,
			Agent:        "copilot",
			Protocol:     agentspec.ProtocolACP,
			Headless:     true,
			ParentID:     "ssh-parent-rec",
			ParentNodeID: "ssh:bastion",
		},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ACPSessionID: "acp-stopped-ssh-parent"},
	})
	addHeadlessSession(t, d, "live-child-of-ssh", d.config().NodeID, "copilot", project, protocol.CapACP)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "live-child-of-ssh",
		Def: sessionstore.Definition{
			NodeID:       d.config().NodeID,
			Agent:        "copilot",
			Protocol:     agentspec.ProtocolACP,
			Headless:     true,
			ParentID:     "ssh-parent-rec",
			ParentNodeID: "ssh:bastion",
		},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ACPSessionID: "acp-live-ssh-parent"},
	})

	for _, acpID := range []string{"acp-stopped-ssh-parent", "acp-live-ssh-parent"} {
		// Local caller sees unmasked parent fields.
		localRes, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
			Agent:        "copilot",
			AcpSessionId: acpID,
		})
		if err != nil || !localRes.GetAlreadyExisted() {
			t.Fatalf("local import(%s): res=%+v err=%v", acpID, localRes, err)
		}
		if localRes.GetSession().GetParentSessionId() != "ssh-parent-rec" || localRes.GetSession().GetParentNodeId() != "ssh:bastion" {
			t.Fatalf("local caller parent unexpectedly masked for %s: %+v", acpID, localRes.GetSession())
		}

		// Mesh peer caller MUST have both ParentSessionId and ParentNodeId masked to "".
		peerRes, err := d.importExternalACPSessionLocal(withFromPeer(t.Context()), &protocol.ImportExternalACPSession{
			Agent:        "copilot",
			AcpSessionId: acpID,
		})
		if err != nil || !peerRes.GetAlreadyExisted() {
			t.Fatalf("peer import(%s): res=%+v err=%v", acpID, peerRes, err)
		}
		if peerRes.GetSession().GetParentSessionId() != "" || peerRes.GetSession().GetParentNodeId() != "" {
			t.Fatalf("peer import(%s) leaked direct-SSH parent: ParentSessionId=%q ParentNodeId=%q",
				acpID, peerRes.GetSession().GetParentSessionId(), peerRes.GetSession().GetParentNodeId())
		}
	}

	// 4. SSH daemon tunnel restamping for ImportedExternalACPSession + streamFor revision gate.
	d.ssh = &sshManager{
		entries: map[string]*sshEntry{
			"ssh:box": {
				nodeID:     "ssh:box",
				host:       config.SSHHost{ID: "box"},
				link:       protocol.LinkUp,
				activeMode: sshremote.FeatureSSHDaemon,
				remoteNode: &protocol.Node{Id: "remote-internal-id", Revision: protocol.RevisionACPSessionDiscovery},
			},
			"ssh:oldbox": {
				nodeID:     "ssh:oldbox",
				host:       config.SSHHost{ID: "oldbox"},
				link:       protocol.LinkUp,
				activeMode: sshremote.FeatureSSHDaemon,
				remoteNode: &protocol.Node{Id: "old-internal", Revision: protocol.RevisionACPSessionDiscovery - 1},
			},
		},
	}

	rawImported := &protocol.ImportedExternalACPSession{
		Session: &protocol.SessionInfo{
			Id:           "imp-remote-1",
			NodeId:       "remote-internal-id",
			ParentNodeId: "remote-internal-id",
			Agent:        "copilot",
		},
		AlreadyExisted: false,
	}
	stamped := stampTunnelReply(d, "ssh:box", rawImported)
	if stamped.GetSession().GetNodeId() != "ssh:box" || stamped.GetSession().GetParentNodeId() != "ssh:box" {
		t.Fatalf("stampTunnelReply(ImportedExternalACPSession) = %+v, want NodeId & ParentNodeId = ssh:box", stamped.GetSession())
	}
	if rawImported.GetSession().GetNodeId() != "remote-internal-id" {
		t.Fatal("stampTunnelReply mutated original ImportedExternalACPSession in place")
	}

	for _, oldReq := range []routed{
		&protocol.ListExternalACPSessions{NodeId: "ssh:oldbox", Agent: "copilot"},
		&protocol.ImportExternalACPSession{NodeId: "ssh:oldbox", Agent: "copilot", AcpSessionId: "ext-1"},
	} {
		if _, err := d.streamFor(t.Context(), oldReq); !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("streamFor(%T) on revision < RevisionACPSessionDiscovery = %v, want CodeUnsupported", oldReq, err)
		}
	}
}

func TestACPImportedVsNormalHydrationAndRequireResume(t *testing.T) {
	rpcLog := filepath.Join(t.TempDir(), "rpc.log")
	wrongCwd := normalizeTestPath(t, t.TempDir())
	cmd := []string{os.Args[0], "-test.run=^TestACPDiscoverHelper$", "--", "discover-hydration-gate"}
	acpproto.DefaultVersionCache.Store(acpproto.BinaryCacheKey(cmd), "v1")

	d, project := newACPTestDaemon(t, nil)
	d.updateConfig(func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"copilot": {
				Command: cmd,
				Env: map[string]string{
					acpDiscoverHelperEnv:          "1",
					acpDiscoverHelperDir1Env:      project,
					acpDiscoverHelperDir2Env:      wrongCwd,
					"MAKO_TEST_ACP_RPC_LOG":       rpcLog,
					"MAKO_TEST_ACP_ENABLE_RESUME": "1",
					"MAKO_TEST_ACP_STRICT_LOAD":   "1",
				},
				Profiles: []agentspec.Profile{
					{
						Name: "noload",
						Env: map[string]string{
							"MAKO_TEST_ACP_NO_LOAD_RESUME": "1",
						},
					},
				},
				Protocol: agentspec.ProtocolACP,
			},
		}
	})

	readRPCLines := func() []string {
		raw, _ := os.ReadFile(rpcLog)
		var out []string
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) != "" {
				out = append(out, strings.TrimSpace(line))
			}
		}
		return out
	}

	// (a) Normal Mako-created ACP session resumed after its transcript is truncated/removed
	// MUST use session/resume and MUST NOT trigger hydrateExternal forced session/load.
	normalSess, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "copilot",
		Project: project,
	})
	if err != nil {
		t.Fatalf("openSession(normal): %v", err)
	}
	t.Cleanup(func() { _ = d.closeSession(normalSess.ID()) })
	if _, err := d.sleepSession(normalSess.ID()); err != nil {
		t.Fatalf("sleepSession(normal): %v", err)
	}
	normalRec, ok := d.storeSessions().Get(normalSess.ID())
	if !ok || normalRec.Conv.ImportedExternal {
		t.Fatalf("normalRec = (%+v, %v), want ImportedExternal=false", normalRec, ok)
	}
	if err := os.Remove(normalRec.Conv.TranscriptPath); err != nil {
		t.Fatalf("remove normal transcript: %v", err)
	}
	_ = os.Remove(rpcLog)

	resumedNormal, err := d.resumeSession(t.Context(), normalSess.ID())
	if err != nil {
		t.Fatalf("resumeSession(normal with empty transcript): %v", err)
	}
	_ = resumedNormal
	lines := readRPCLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "session/resume|mako-new-acp-1|") {
		t.Fatalf("normal session with empty transcript RPCs = %v, want single session/resume", lines)
	}
	if _, err := d.sleepSession(normalSess.ID()); err != nil {
		t.Fatalf("sleepSession(normal 2): %v", err)
	}

	// (b) Imported external session with wrong --cwd / failing session/load OR
	// unsupported load/resume MUST fail start/attach with an error and preserve
	// the original imported ACPSessionID instead of falling back to session/new.
	impBadCwd, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		AcpSessionId: "ext-copilot-101",
		Cwd:          wrongCwd,
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal(wrong cwd): %v", err)
	}
	badID := impBadCwd.GetSession().GetId()
	_ = os.Remove(rpcLog)
	if _, err := d.resumeSession(t.Context(), badID); err == nil {
		t.Fatal("resumeSession on imported session with failing session/load succeeded; want error")
	}
	for _, l := range readRPCLines() {
		if strings.HasPrefix(l, "session/new|") {
			t.Fatalf("failed imported session fell back to session/new: %v", readRPCLines())
		}
	}
	badRec, ok := d.storeSessions().Get(badID)
	if !ok || badRec.Conv.ACPSessionID != "ext-copilot-101" || !badRec.Conv.ImportedExternal || badRec.Conv.ExternalHydrated {
		t.Fatalf("failed imported session record corrupted: %+v", badRec)
	}
	_ = d.closeSession(badID)

	impNoLoad, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		Profile:      "noload",
		AcpSessionId: "ext-noload-505",
		Cwd:          project,
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal(noload): %v", err)
	}
	noLoadID := impNoLoad.GetSession().GetId()
	_ = os.Remove(rpcLog)
	if _, err := d.resumeSession(t.Context(), noLoadID); err == nil {
		t.Fatal("resumeSession on agent without load/resume support succeeded; want error")
	}
	noLoadRec, ok := d.storeSessions().Get(noLoadID)
	if !ok || noLoadRec.Conv.ACPSessionID != "ext-noload-505" || !noLoadRec.Conv.ImportedExternal || noLoadRec.Conv.ExternalHydrated {
		t.Fatalf("noload imported session record corrupted: %+v", noLoadRec)
	}
	_ = d.closeSession(noLoadID)

	// (c) Valid imported external session hydrates via session/load on first resume,
	// marks ExternalHydrated=true in sessionstore, and uses session/resume afterwards.
	impOK, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot",
		AcpSessionId: "ext-copilot-101",
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal(valid): %v", err)
	}
	okID := impOK.GetSession().GetId()
	_ = os.Remove(rpcLog)
	if _, err := d.resumeSession(t.Context(), okID); err != nil {
		t.Fatalf("first resumeSession(imported): %v", err)
	}
	t.Cleanup(func() { _ = d.closeSession(okID) })
	lines = readRPCLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "session/load|ext-copilot-101|") {
		t.Fatalf("first imported resume RPCs = %v, want session/load", lines)
	}
	okRec, ok := d.storeSessions().Get(okID)
	if !ok || !okRec.Conv.ImportedExternal || !okRec.Conv.ExternalHydrated {
		t.Fatalf("imported record after hydration = %+v, want ImportedExternal=true ExternalHydrated=true", okRec)
	}

	if _, err := d.sleepSession(okID); err != nil {
		t.Fatalf("sleepSession(imported): %v", err)
	}
	_ = os.Remove(rpcLog)
	if _, err := d.resumeSession(t.Context(), okID); err != nil {
		t.Fatalf("second resumeSession(imported): %v", err)
	}
	lines = readRPCLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "session/resume|ext-copilot-101|") {
		t.Fatalf("second imported resume RPCs = %v, want normal session/resume after ExternalHydrated", lines)
	}
}

func TestACPProfilePropagationInListAndImport(t *testing.T) {
	workProject := normalizeTestPath(t, t.TempDir())
	workExtra := normalizeTestPath(t, t.TempDir())
	cmd := []string{os.Args[0], "-test.run=^TestACPDiscoverHelper$", "--", "discover-profile-store"}
	acpproto.DefaultVersionCache.Store(acpproto.BinaryCacheKey(cmd), "v1")

	d, defaultProject := newACPTestDaemon(t, nil)
	d.updateConfig(func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"copilot": {
				Command: cmd,
				Env: map[string]string{
					acpDiscoverHelperEnv:          "1",
					acpDiscoverHelperDir1Env:      defaultProject,
					acpDiscoverHelperDir2Env:      workProject,
					acpDiscoverHelperExtraEnv:     workExtra,
					"MAKO_TEST_ACP_PROFILE_STORE": "default",
					"MAKO_TEST_ACP_STRICT_LOAD":   "1",
				},
				Profiles: []agentspec.Profile{
					{
						Name: "work",
						Env: map[string]string{
							"MAKO_TEST_ACP_PROFILE_STORE": "work",
						},
					},
				},
				Protocol: agentspec.ProtocolACP,
			},
		}
	})

	// 1. Default profile lists default-store sessions only.
	defList, err := d.listExternalACPSessionsLocal(t.Context(), &protocol.ListExternalACPSessions{
		Agent: "copilot",
	})
	if err != nil {
		t.Fatalf("listExternalACPSessionsLocal(default): %v", err)
	}
	for _, s := range defList.GetSessions() {
		if s.GetAcpSessionId() == "ext-work-only-99" {
			t.Fatalf("default profile unexpectedly returned work profile session: %+v", defList)
		}
	}

	// 2. Explicit Profile field and inline "copilot:work" target both probe work profile's store.
	for _, listReq := range []*protocol.ListExternalACPSessions{
		{Agent: "copilot", Profile: "work"},
		{Agent: "copilot:work"},
	} {
		workList, err := d.listExternalACPSessionsLocal(t.Context(), listReq)
		if err != nil {
			t.Fatalf("listExternalACPSessionsLocal(%+v): %v", listReq, err)
		}
		if workList.GetAgent() != "copilot" || workList.GetProfile() != "work" {
			t.Fatalf("workList agent/profile = %q/%q, want copilot/work", workList.GetAgent(), workList.GetProfile())
		}
		if len(workList.GetSessions()) != 1 || workList.GetSessions()[0].GetAcpSessionId() != "ext-work-only-99" {
			t.Fatalf("workList sessions = %+v, want [ext-work-only-99]", workList.GetSessions())
		}
	}

	// 3. Importing copilot:work without --cwd probes the work profile's store and
	// hydrates from work's store on resume.
	impWork, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:        "copilot:work",
		AcpSessionId: "ext-work-only-99",
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal(copilot:work without cwd): %v", err)
	}
	info := impWork.GetSession()
	if info.GetAgent() != "copilot" || info.GetProfile() != "work" || info.GetProject() != workProject {
		t.Fatalf("imported work session = %+v, want copilot:work in %q", info, workProject)
	}
	if info.GetAutoTitle() != "Work Profile Isolated Session" {
		t.Fatalf("AutoTitle = %q, want Work Profile Isolated Session", info.GetAutoTitle())
	}

	resumed, err := d.resumeSession(t.Context(), info.GetId())
	if err != nil {
		t.Fatalf("resumeSession(work): %v", err)
	}
	t.Cleanup(func() { _ = d.closeSession(resumed.ID()) })
	chat, err := d.chatForSession(t.Context(), resumed, transcript.Span{})
	if err != nil {
		t.Fatalf("chatForSession(work): %v", err)
	}
	var allText strings.Builder
	for _, m := range chat.GetMessages() {
		allText.WriteString(m.GetText())
		allText.WriteByte('\n')
	}
	if !strings.Contains(allText.String(), "store=work") || !strings.Contains(allText.String(), workExtra) {
		t.Fatalf("hydrated work transcript = %q, want store=work and %q", allText.String(), workExtra)
	}
}

func TestACPForkAndRewindPreserveExtraDirs(t *testing.T) {
	extraDir1 := normalizeTestPath(t, t.TempDir())
	extraDir2 := normalizeTestPath(t, t.TempDir())
	rpcLog := filepath.Join(t.TempDir(), "fork-rpc.log")
	cmd := []string{os.Args[0], "-test.run=^TestACPDiscoverHelper$", "--", "discover-fork-extradirs"}
	acpproto.DefaultVersionCache.Store(acpproto.BinaryCacheKey(cmd), "v1")

	d, project := newACPTestDaemon(t, nil)
	d.updateConfig(func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"copilot": {
				Command: cmd,
				Env: map[string]string{
					acpDiscoverHelperEnv:        "1",
					acpDiscoverHelperDir1Env:    project,
					acpDiscoverHelperDir2Env:    project,
					acpDiscoverHelperExtraEnv:   extraDir1,
					"MAKO_TEST_ACP_RPC_LOG":     rpcLog,
					"MAKO_TEST_ACP_ENABLE_FORK": "1",
					"MAKO_TEST_ACP_STRICT_LOAD": "1",
				},
				Protocol: agentspec.ProtocolACP,
			},
		}
	})

	imp, err := d.importExternalACPSessionLocal(t.Context(), &protocol.ImportExternalACPSession{
		Agent:                 "copilot",
		AcpSessionId:          "ext-copilot-101",
		AdditionalDirectories: []string{extraDir2},
	})
	if err != nil {
		t.Fatalf("importExternalACPSessionLocal: %v", err)
	}
	srcID := imp.GetSession().GetId()
	srcSess, err := d.resumeSession(t.Context(), srcID)
	if err != nil {
		t.Fatalf("resumeSession(src): %v", err)
	}
	t.Cleanup(func() { _ = d.closeSession(srcID) })

	// 1. Tip fork (ForkTip=true) preserves Place.ExtraDirs, bridge workspace/sandbox
	// roots, and AdditionalDirectories sent on session/load.
	_ = os.Remove(rpcLog)
	forkedInfo, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              srcID,
		ForkTip:                true,
		ExpectedConversationId: srcSess.Info().GetConversationId(),
	})
	if err != nil {
		t.Fatalf("rewindSession(fork_tip): %v", err)
	}
	forkID := forkedInfo.GetId()
	t.Cleanup(func() { _ = d.closeSession(forkID) })

	forkRec, ok := d.storeSessions().Get(forkID)
	if !ok {
		t.Fatalf("missing forked record %s", forkID)
	}
	for _, wantDir := range []string{extraDir1, extraDir2} {
		if !slices.Contains(forkRec.Place.ExtraDirs, wantDir) {
			t.Fatalf("forked Place.ExtraDirs = %v, missing %q", forkRec.Place.ExtraDirs, wantDir)
		}
	}
	forkBridge := d.acpBridge(forkID)
	if forkBridge == nil {
		t.Fatalf("missing live ACP bridge for forked session %s", forkID)
	}
	for _, wantDir := range []string{extraDir1, extraDir2} {
		if !slices.Contains(forkBridge.ExtraDirs(), wantDir) {
			t.Fatalf("forkBridge.ExtraDirs() = %v, missing %q", forkBridge.ExtraDirs(), wantDir)
		}
		if !slices.Contains(forkBridge.Roots(), wantDir) {
			t.Fatalf("forkBridge.Roots() = %v, missing %q", forkBridge.Roots(), wantDir)
		}
	}
	rawRPC, err := os.ReadFile(rpcLog)
	if err != nil {
		t.Fatalf("ReadFile(rpcLog): %v", err)
	}
	if !strings.Contains(string(rawRPC), "session/load|ext-copilot-101-fork-1|") ||
		!strings.Contains(string(rawRPC), extraDir1) ||
		!strings.Contains(string(rawRPC), extraDir2) {
		t.Fatalf("fork session/load RPC missing AdditionalDirectories (%q, %q):\n%s", extraDir1, extraDir2, string(rawRPC))
	}

	// 2. Turn-0 rewind (UserTurnIndex=0) also preserves Place.ExtraDirs, roots,
	// and AdditionalDirectories sent on session/new.
	_ = os.Remove(rpcLog)
	rewoundInfo, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:     srcID,
		UserTurnIndex: 0,
	})
	if err != nil {
		t.Fatalf("rewindSession(turn 0): %v", err)
	}
	rewoundID := rewoundInfo.GetId()
	t.Cleanup(func() { _ = d.closeSession(rewoundID) })

	rewoundRec, ok := d.storeSessions().Get(rewoundID)
	if !ok {
		t.Fatalf("missing rewound record %s", rewoundID)
	}
	for _, wantDir := range []string{extraDir1, extraDir2} {
		if !slices.Contains(rewoundRec.Place.ExtraDirs, wantDir) {
			t.Fatalf("rewound Place.ExtraDirs = %v, missing %q", rewoundRec.Place.ExtraDirs, wantDir)
		}
	}
	rewoundBridge := d.acpBridge(rewoundID)
	if rewoundBridge == nil {
		t.Fatalf("missing live ACP bridge for rewound session %s", rewoundID)
	}
	for _, wantDir := range []string{extraDir1, extraDir2} {
		if !slices.Contains(rewoundBridge.Roots(), wantDir) {
			t.Fatalf("rewoundBridge.Roots() = %v, missing %q", rewoundBridge.Roots(), wantDir)
		}
	}
	rawRewindRPC, err := os.ReadFile(rpcLog)
	if err != nil {
		t.Fatalf("ReadFile(rpcLog rewind): %v", err)
	}
	if !strings.Contains(string(rawRewindRPC), "session/new||") ||
		!strings.Contains(string(rawRewindRPC), extraDir1) ||
		!strings.Contains(string(rawRewindRPC), extraDir2) {
		t.Fatalf("turn-0 rewind session/new RPC missing AdditionalDirectories (%q, %q):\n%s", extraDir1, extraDir2, string(rawRewindRPC))
	}
}
