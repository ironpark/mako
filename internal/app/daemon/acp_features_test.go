package daemon

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for line := range strings.Lines(string(raw)) {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func TestACPModelCatalogProbeCacheAndRefreshV2(t *testing.T) {
	probeLog := filepath.Join(t.TempDir(), "probe.log")
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{
		"copilot-v2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env: map[string]string{
				"MAKO_TEST_ACP_SERVER":    "v2",
				"MAKO_TEST_ACP_PROBE_LOG": probeLog,
			},
			ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	})

	// 0. Non-refresh cold call must NOT spawn an external probe subprocess.
	resCold, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "copilot-v2", Refresh: false})
	if err != nil {
		t.Fatalf("listAgentModels(cold non-refresh): %v", err)
	}
	if len(resCold.GetModels()) != 0 || countLines(t, probeLog) != 0 {
		t.Fatalf("cold non-refresh must not spawn probe: models=%d probes=%d", len(resCold.GetModels()), countLines(t, probeLog))
	}

	// 1. Explicit refresh=true probes the ACP binary before any session starts and caches to disk.
	res, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "copilot-v2", Refresh: true})
	if err != nil {
		t.Fatalf("listAgentModels(refresh): %v", err)
	}
	if len(res.GetModels()) != 2 {
		t.Fatalf("got %d models, want 2: %+v", len(res.GetModels()), res.GetModels())
	}
	if res.Models[0].GetId() != "model-alpha" || res.Models[0].GetName() != "Model Alpha" {
		t.Fatalf("model[0] = %+v, want model-alpha / Model Alpha", res.Models[0])
	}
	if !slices.Equal(res.Models[0].GetEfforts(), []string{"low", "high"}) {
		t.Fatalf("efforts = %v, want [low high]", res.Models[0].GetEfforts())
	}
	if got := countLines(t, probeLog); got != 1 {
		t.Fatalf("probe count after cold call = %d, want 1", got)
	}
	if _, err := os.Stat(acp.CatalogPath(d.dir)); err != nil {
		t.Fatalf("expected disk catalog file %s: %v", acp.CatalogPath(d.dir), err)
	}

	// 2. Second non-refresh call hits memory cache without re-spawning.
	res2, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "copilot-v2", Refresh: false})
	if err != nil {
		t.Fatalf("listAgentModels(cached): %v", err)
	}
	if len(res2.GetModels()) != 2 {
		t.Fatalf("cached models = %d, want 2", len(res2.GetModels()))
	}
	if got := countLines(t, probeLog); got != 1 {
		t.Fatalf("probe count after cached call = %d, want 1", got)
	}

	// 3. Clearing in-memory cache still hits disk cache without re-spawning.
	d.acpMgr().ClearCatalogCache()
	res3, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "copilot-v2", Refresh: false})
	if err != nil {
		t.Fatalf("listAgentModels(disk): %v", err)
	}
	if len(res3.GetModels()) != 2 || countLines(t, probeLog) != 1 {
		t.Fatalf("disk cache hit failed: models=%d probes=%d", len(res3.GetModels()), countLines(t, probeLog))
	}

	// 4. Explicit refresh=true bypasses cache and re-probes.
	res4, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "copilot-v2", Refresh: true})
	if err != nil {
		t.Fatalf("listAgentModels(refresh): %v", err)
	}
	if len(res4.GetModels()) != 2 || countLines(t, probeLog) != 2 {
		t.Fatalf("refresh probe failed: models=%d probes=%d", len(res4.GetModels()), countLines(t, probeLog))
	}
}

func TestACPModelCatalogProbeV1(t *testing.T) {
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{
		"agent-v1": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env: map[string]string{
				"MAKO_TEST_ACP_SERVER": "v1",
			},
			ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
		},
	})

	res, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "agent-v1", Refresh: true})
	if err != nil {
		t.Fatalf("listAgentModels(v1): %v", err)
	}
	if len(res.GetModels()) != 2 || res.Models[0].GetId() != "v1-fast" || res.Models[0].GetName() != "V1 Fast" {
		t.Fatalf("v1 models = %+v, want [v1-fast, v1-deep]", res.GetModels())
	}
}

func TestACPModelCatalogLiveSessionPopulatesCache(t *testing.T) {
	probeLog := filepath.Join(t.TempDir(), "live-probe.log")
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"live-acp": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env: map[string]string{
				"MAKO_TEST_ACP_SERVER":    "v2",
				"MAKO_TEST_ACP_PROBE_LOG": probeLog,
			},
			ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	})

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "live-acp",
		Project: project,
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	if got := countLines(t, probeLog); got != 1 {
		t.Fatalf("init count after session start = %d, want 1", got)
	}
	res, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "live-acp", Refresh: false})
	if err != nil {
		t.Fatalf("listAgentModels(live): %v", err)
	}
	if len(res.GetModels()) != 2 {
		t.Fatalf("live models = %+v, want 2", res.GetModels())
	}
	// Must NOT have spawned a second probe subprocess while session is live.
	if got := countLines(t, probeLog); got != 1 {
		t.Fatalf("probe count after live lookup = %d, want 1", got)
	}
}

func TestACPMultimodalPromptV2ImageAndResource(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mm-v2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env: map[string]string{
				"MAKO_TEST_ACP_SERVER":      "v2",
				"MAKO_TEST_ACP_PROMPT_CAPS": "image,embedded",
			},
			ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	})

	// Create a workspace PNG with spaces and a single quote (as shellQuote emits),
	// a workspace text file, a denied secret inside d.dir, and a symlink escaping project.
	imgDir := filepath.Join(project, "my shots")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	imgPath := filepath.Join(imgDir, "ui's.png")
	if err := os.WriteFile(imgPath, makeTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	txtPath := filepath.Join(project, "notes.txt")
	if err := os.WriteFile(txtPath, []byte("hello embedded resource"), 0o600); err != nil {
		t.Fatal(err)
	}
	deniedPath := filepath.Join(d.dir, "secret.txt")
	if err := os.WriteFile(deniedPath, []byte("top-secret-config"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideImg := filepath.Join(outsideDir, "passport.png")
	if err := os.WriteFile(outsideImg, makeTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(project, "escape.txt")
	escapeImgLink := filepath.Join(project, "evil-link.png")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outsideFile, escapeLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideImg, escapeImgLink); err != nil {
			t.Fatal(err)
		}
	}

	// Also test Mako permission policy deny rule on a workspace file.
	policyFile := filepath.Join(d.dir, "policies.json")
	rulesJSON := `[{"id":"deny-env","name":"Deny env","action":"deny","agents":["*"],"tool":"read","pattern":"*blocked.txt*","enabled":true}]`
	if err := os.WriteFile(policyFile, []byte(rulesJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	blockedPath := filepath.Join(project, "blocked.txt")
	if err := os.WriteFile(blockedPath, []byte("policy-blocked-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Sanity check policy file parses.
	if _, err := policy.Evaluate(d.dir, project, policy.Call{Agent: "mm-v2", Tool: "prompt/attachment", Kind: protocol.ToolRead, Input: map[string]any{"path": blockedPath}, Dir: project}); err != nil {
		t.Fatalf("policy sanity check: %v", err)
	}

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "mm-v2",
		Project: project,
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Composer prompt with contraction ("Don't"), shell-quoted image path with apostrophe,
	// relative text file, denied mako config path, symlink escape, and policy-blocked file.
	prompt := "BLOCK_REPORT ECHO_IMAGE Don't ignore 'my shots/ui'\\''s.png' notes.txt " + deniedPath + " escape.txt evil-link.png blocked.txt"
	if err := d.sendToSession(t.Context(), s, prompt, []byte{'\r'}); err != nil {
		t.Fatalf("sendToSession: %v", err)
	}

	var assistantMsg, userMsg *protocol.ChatMessage
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
		if err == nil {
			for _, m := range chat.GetMessages() {
				if m.GetRole() == "user" {
					userMsg = m
				}
				if m.GetRole() == "assistant" && strings.HasPrefix(m.GetText(), "blocks=") {
					assistantMsg = m
				}
			}
			if assistantMsg != nil {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if assistantMsg == nil {
		t.Fatal("timed out waiting for BLOCK_REPORT reply")
	}

	got := assistantMsg.GetText()
	if !strings.Contains(got, "image:image/png:") {
		t.Errorf("expected image/png ContentBlockImage in report, got: %s", got)
	}
	if !strings.Contains(got, "resource:") || !strings.Contains(got, "hello embedded resource") {
		t.Errorf("expected embedded text ContentBlockResource for notes.txt, got: %s", got)
	}
	if strings.Contains(got, "top-secret-config") || strings.Contains(got, "secret.txt") {
		t.Errorf("denied mako config file leaked into prompt blocks: %s", got)
	}
	if strings.Contains(got, "outside-secret") || strings.Contains(got, "escape.txt") || strings.Contains(got, "passport.png") || strings.Contains(got, "evil-link.png") {
		t.Errorf("symlink outside workspace leaked into prompt blocks: %s", got)
	}
	if strings.Contains(got, "policy-blocked-secret") || strings.Contains(got, "blocked.txt") {
		t.Errorf("policy-denied file leaked into prompt blocks: %s", got)
	}

	if userMsg == nil || len(userMsg.GetImages()) != 1 {
		t.Fatalf("expected 1 user image recorded in transcript, got userMsg=%+v", userMsg)
	}
	if len(assistantMsg.GetImages()) != 1 {
		t.Fatalf("expected 1 assistant echoed image recorded in transcript, got %v", assistantMsg.GetImages())
	}
}

// The largest images a prompt may have reach a stdio agent behind mako-core,
// and come back, and the session goes on.
func TestACPLargeImageThroughCore(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"mm-large": {
		Protocol: agentspec.ProtocolACP,
		Command:  []string{os.Args[0]},
		Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2", "MAKO_TEST_ACP_PROMPT_CAPS": "image,embedded"},
	}})
	d.coreBinary = testMakoCore(t)
	img := make([]byte, 8<<20)
	copy(img, makeTestPNG(t))
	for _, name := range []string{"one.png", "two.png"} {
		if err := os.WriteFile(filepath.Join(project, name), img, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "mm-large", Project: project, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	want := fmt.Sprintf("image:image/png:%d:", base64.StdEncoding.EncodedLen(len(img)))
	chat := sendAndWaitTurn(t, d, s, "BLOCK_REPORT ECHO_IMAGE one.png two.png", want)
	last := chat.GetMessages()[len(chat.GetMessages())-1]
	if strings.Count(last.GetText(), want) != 2 {
		t.Fatalf("the agent got %q, want two of %q", last.GetText(), want)
	}
	sendAndWaitTurn(t, d, s, "hello", "")
}

func TestACPMultimodalPromptV1CapabilitiesAndFallback(t *testing.T) {
	t.Run("fallback_to_resource_link_without_prompt_caps", func(t *testing.T) {
		d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
			"mm-v1-nocaps": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{os.Args[0]},
				Env: map[string]string{
					"MAKO_TEST_ACP_SERVER": "v1",
				},
				ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		})
		if err := os.WriteFile(filepath.Join(project, "shot.png"), makeTestPNG(t), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, "readme.md"), []byte("# title"), 0o600); err != nil {
			t.Fatal(err)
		}

		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "mm-v1-nocaps",
			Project: project,
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("openSession: %v", err)
		}
		defer func() { _ = s.Close() }()

		if err := d.sendToSession(t.Context(), s, "BLOCK_REPORT shot.png readme.md", []byte{'\r'}); err != nil {
			t.Fatalf("sendToSession: %v", err)
		}

		var reply string
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
			if err == nil {
				for _, m := range chat.GetMessages() {
					if m.GetRole() == "assistant" && strings.HasPrefix(m.GetText(), "blocks=") {
						reply = m.GetText()
					}
				}
				if reply != "" {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		if reply == "" {
			t.Fatal("timed out waiting for v1 BLOCK_REPORT")
		}
		if strings.Contains(reply, "image:") || strings.Contains(reply, "resource:") {
			t.Fatalf("expected resource_link fallback when caps omitted, got: %s", reply)
		}
		if !strings.Contains(reply, "link:shot.png:") || !strings.Contains(reply, "link:readme.md:") {
			t.Fatalf("expected resource_link blocks for shot.png and readme.md, got: %s", reply)
		}
	})

	t.Run("v1_with_image_and_embedded_caps_and_internal_send_no_attach", func(t *testing.T) {
		d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
			"mm-v1-caps": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{os.Args[0]},
				Env: map[string]string{
					"MAKO_TEST_ACP_SERVER":      "v1",
					"MAKO_TEST_ACP_PROMPT_CAPS": "image,embedded",
				},
				ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		})
		if err := os.WriteFile(filepath.Join(project, "shot.png"), makeTestPNG(t), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, "doc.txt"), []byte("v1-embedded-body"), 0o600); err != nil {
			t.Fatal(err)
		}

		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "mm-v1-caps",
			Project: project,
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("openSession: %v", err)
		}
		defer func() { _ = s.Close() }()

		// 1. Human prompt via sendToSession attaches ImageBlock + ResourceBlock.
		if err := d.sendToSession(t.Context(), s, "BLOCK_REPORT shot.png doc.txt", []byte{'\r'}); err != nil {
			t.Fatalf("sendToSession: %v", err)
		}
		// 2. Internal/inter-agent prompt via bridge.sendPrompt must NOT read or attach files.
		if err := d.acpBridge(s.ID()).SendPrompt(t.Context(), "BLOCK_REPORT shot.png doc.txt"); err != nil {
			t.Fatalf("sendPrompt: %v", err)
		}

		var replies []string
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
			if err == nil {
				replies = nil
				for _, m := range chat.GetMessages() {
					if m.GetRole() == "assistant" && strings.HasPrefix(m.GetText(), "blocks=") {
						replies = append(replies, m.GetText())
					}
				}
				if len(replies) >= 2 {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		if len(replies) < 2 {
			t.Fatalf("expected 2 replies, got %v", replies)
		}
		if !strings.Contains(replies[0], "image:image/png:") || !strings.Contains(replies[0], "v1-embedded-body") {
			t.Errorf("user prompt reply = %s, want image + embedded resource", replies[0])
		}
		if replies[1] != "blocks=text" {
			t.Errorf("internal sendPrompt reply = %s, want blocks=text only", replies[1])
		}
	})
}

func TestACPPatchPermissionMergesTrackedToolCallUnderYOLO(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"perm-patch-v2": {
			Protocol:   agentspec.ProtocolACP,
			Command:    []string{os.Args[0]},
			Permission: agentspec.PermissionYOLO,
			Env: map[string]string{
				"MAKO_TEST_ACP_SERVER": "v2",
			},
			ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	})

	// Explicit deny rule matching shell commands containing "rm -rf".
	policyFile := filepath.Join(d.dir, "policies.json")
	rulesJSON := `[{"id":"deny-rm","name":"Deny rm -rf","action":"deny","agents":["*"],"tool":"shell","pattern":"*rm -rf*","enabled":true}]`
	if err := os.WriteFile(policyFile, []byte(rulesJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "perm-patch-v2",
		Project: project,
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := d.sendToSession(t.Context(), s, "PERM_PATCH:rm -rf /tmp/danger", []byte{'\r'}); err != nil {
		t.Fatalf("sendToSession: %v", err)
	}

	var reply string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
		if err == nil {
			for _, m := range chat.GetMessages() {
				if m.GetRole() == "assistant" && strings.HasPrefix(m.GetText(), "selected:") {
					reply = m.GetText()
				}
			}
			if reply != "" {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if reply != "selected:reject-once" {
		t.Fatalf("patch-only RequestPermission under YOLO = %q, want selected:reject-once (deny rule must not be bypassed)", reply)
	}
}
