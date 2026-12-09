package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/acp-go/acp1"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/dev/zedhost"
	"github.com/ironpark/mako/internal/mesh/device"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// ---------------------------------------------------------------------------
// GHSA-chqq-23v4-x2ff: ACP v1 fs/* & terminal/create approval enforcement
// ---------------------------------------------------------------------------

func TestACPV1FSAndTerminalRequireApprovalInNonYOLOMode(t *testing.T) {
	d, project := newACPTestDaemon(t, nil)
	s, err := session.StartHeadless(session.Spec{
		ID:      "acp-v1-sec",
		NodeID:  d.config().NodeID,
		Agent:   "mockv1",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)

	b := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionDefault},
		sess:      s,
	}

	targetFile := filepath.Join(project, "direct-write.txt")

	// 1. Direct fs/write_text_file without prior RequestPermission must block on
	// an interactive approval card, and denying it must refuse the write.
	writeErrCh := make(chan error, 1)
	go func() {
		_, werr := b.writeTextFile(t.Context(), &acp1.WriteTextFileRequest{
			Path:    targetFile,
			Content: "denied-body",
		})
		writeErrCh <- werr
	}()
	var writeApprovalID string
	waitForWithin(t, 5*time.Second, "fs/write_text_file approval card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" {
			writeApprovalID = a.GetId()
			return true
		}
		return false
	})
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: writeApprovalID,
		Decision:   protocol.DecisionDeny,
	}, false); err != nil {
		t.Fatalf("answerApproval deny write: %v", err)
	}
	if werr := <-writeErrCh; werr == nil {
		t.Fatal("denied fs/write_text_file unexpectedly succeeded")
	}
	if _, err := os.Stat(targetFile); !os.IsNotExist(err) {
		t.Fatalf("denied fs/write_text_file wrote %s", targetFile)
	}

	// 2. Direct terminal/create without prior RequestPermission must block on
	// an interactive approval card, and approving it executes the command.
	termResCh := make(chan struct {
		resp *acp1.CreateTerminalResponse
		err  error
	}, 1)
	go func() {
		resp, terr := b.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo approved-term"},
		})
		termResCh <- struct {
			resp *acp1.CreateTerminalResponse
			err  error
		}{resp, terr}
	}()
	var termApprovalID string
	waitForWithin(t, 5*time.Second, "terminal/create approval card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" && a.GetId() != writeApprovalID {
			termApprovalID = a.GetId()
			return true
		}
		return false
	})
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: termApprovalID,
		Decision:   protocol.DecisionAllow,
	}, false); err != nil {
		t.Fatalf("answerApproval allow term: %v", err)
	}
	termRes := <-termResCh
	if termRes.err != nil {
		t.Fatalf("approved terminal/create failed: %v", termRes.err)
	}
	_, _ = b.waitForTerminalExit(t.Context(), &acp1.WaitForTerminalExitRequest{TerminalID: termRes.resp.TerminalID})
	_, _ = b.releaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{TerminalID: termRes.resp.TerminalID})

	// 3. Legitimate RequestPermission -> matching fs/write_text_file consumes
	// the single-use grant without double-prompting; a second call or a
	// different path DOES prompt.
	allowedFile := filepath.Join(project, "granted.txt")
	otherFile := filepath.Join(project, "other.txt")
	permDone := make(chan string, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{"path": allowedFile})
		sel, cancelled := b.resolvePermission(t.Context(), "write_file", "edit", "Write granted.txt", raw, []string{allowedFile}, []acpPermOption{
			{id: "allow-once", name: "Allow once", kind: "allow_once"},
			{id: "reject-once", name: "Reject", kind: "reject_once"},
		})
		if cancelled {
			permDone <- "cancelled"
			return
		}
		permDone <- sel
	}()
	var permID string
	waitForWithin(t, 5*time.Second, "RequestPermission approval card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" {
			permID = a.GetId()
			return true
		}
		return false
	})
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: permID,
		Decision:   protocol.DecisionAllow,
	}, false); err != nil {
		t.Fatalf("answerApproval RequestPermission: %v", err)
	}
	if sel := <-permDone; sel != "allow-once" {
		t.Fatalf("resolvePermission = %q, want allow-once", sel)
	}
	// Matching write succeeds immediately (no double-prompt).
	ctxShort, cancelShort := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelShort()
	if _, err := b.writeTextFile(ctxShort, &acp1.WriteTextFileRequest{
		Path:    allowedFile,
		Content: "granted-once",
	}); err != nil {
		t.Fatalf("matching fs/write_text_file after RequestPermission should not double-prompt: %v", err)
	}
	// Reusing the same path a second time must prompt (grant was single-use).
	ctxTimeout1, cancelTimeout1 := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelTimeout1()
	if _, err := b.writeTextFile(ctxTimeout1, &acp1.WriteTextFileRequest{
		Path:    allowedFile,
		Content: "second-write",
	}); err == nil {
		t.Fatal("second fs/write_text_file should have prompted instead of reusing consumed grant")
	}
	// Mismatched path after another RequestPermission must also prompt.
	b.recordPermGrant(protocol.ToolWrite, map[string]any{"path": allowedFile})
	ctxTimeout2, cancelTimeout2 := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelTimeout2()
	if _, err := b.writeTextFile(ctxTimeout2, &acp1.WriteTextFileRequest{
		Path:    otherFile,
		Content: "mismatch",
	}); err == nil {
		t.Fatal("mismatched path fs/write_text_file should have prompted")
	}

	// 4. Legitimate RequestPermission -> matching terminal/create succeeds
	// without double-prompting, while a different command prompts.
	b.recordPermGrant(protocol.ToolShell, map[string]any{"command": "/bin/sh -c 'echo match-grant'"})
	ctxTermOK, cancelTermOK := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTermOK()
	cr, err := b.createTerminal(ctxTermOK, &acp1.CreateTerminalRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "echo match-grant"},
	})
	if err != nil {
		t.Fatalf("matching terminal/create after grant failed: %v", err)
	}
	_, _ = b.waitForTerminalExit(t.Context(), &acp1.WaitForTerminalExitRequest{TerminalID: cr.TerminalID})
	_, _ = b.releaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{TerminalID: cr.TerminalID})

	b.recordPermGrant(protocol.ToolShell, map[string]any{"command": "/bin/sh -c 'echo match-grant'"})
	ctxTermMismatch, cancelTermMismatch := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelTermMismatch()
	if _, err := b.createTerminal(ctxTermMismatch, &acp1.CreateTerminalRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "echo different-cmd"},
	}); err == nil {
		t.Fatal("mismatched command terminal/create should have prompted")
	}

	// 5. Headless / non-interactive (sess == nil) denies unmatched writes/execs immediately.
	headless := &acpBridge{
		d:         d,
		sessionID: "headless-no-ui",
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionDefault},
	}
	if _, err := headless.writeTextFile(t.Context(), &acp1.WriteTextFileRequest{
		Path:    filepath.Join(project, "headless.txt"),
		Content: "nope",
	}); err == nil {
		t.Fatal("headless non-YOLO writeTextFile unexpectedly succeeded")
	}
	if _, err := headless.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "echo nope"},
	}); err == nil {
		t.Fatal("headless non-YOLO createTerminal unexpectedly succeeded")
	}

	// 6. fs/read_text_file succeeds inside workspace when unmatched, and blocks on policy ActionDeny.
	if err := os.WriteFile(filepath.Join(project, "public.txt"), []byte("ok-read"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "secret.env"), []byte("TOKEN=123"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "deny-read-env", Enabled: true, Action: policy.ActionDeny, Tool: "read", Pattern: "*.env*"},
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := b.readTextFile(t.Context(), &acp1.ReadTextFileRequest{Path: filepath.Join(project, "public.txt")})
	if err != nil || resp.Content != "ok-read" {
		t.Fatalf("unmatched fs/read_text_file: resp=%+v err=%v", resp, err)
	}
	if _, err := b.readTextFile(t.Context(), &acp1.ReadTextFileRequest{Path: filepath.Join(project, "secret.env")}); err == nil {
		t.Fatal("policy-denied fs/read_text_file unexpectedly succeeded")
	}

	// 7. PermissionYOLO allows unmatched writeTextFile and records audit,
	// unless the session is in read-only/plan mode.
	yoloBridge := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionYOLO},
		sess:      s,
	}
	yoloFile := filepath.Join(project, "yolo.txt")
	if _, err := yoloBridge.writeTextFile(t.Context(), &acp1.WriteTextFileRequest{
		Path:    yoloFile,
		Content: "yolo-ok",
	}); err != nil {
		t.Fatalf("YOLO fs/write_text_file failed: %v", err)
	}
	audit, err := policy.LoadAudit(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(audit, func(e policy.AuditEntry) bool {
		return e.Tool == "fs/write_text_file" && e.Action == policy.ActionAllow && e.RuleID == "yolo"
	}) {
		t.Fatalf("expected YOLO audit entry for fs/write_text_file, got %+v", audit)
	}
	// Plan/read-only mode must still prompt even when launch.Permission == PermissionYOLO.
	yoloBridge.cfgMu.Lock()
	yoloBridge.currentMode = "plan"
	yoloBridge.cfgMu.Unlock()
	ctxPlan, cancelPlan := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelPlan()
	if _, err := yoloBridge.writeTextFile(ctxPlan, &acp1.WriteTextFileRequest{
		Path:    filepath.Join(project, "plan-blocked.txt"),
		Content: "nope",
	}); err == nil {
		t.Fatal("plan mode fs/write_text_file should have prompted even under YOLO")
	}

	// 8. In plan/read-only mode, a policy ActionAllow rule matching RequestPermission's
	// tool name must NOT auto-approve mutating calls or mint a permGrant.
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "allow-write-tool", Enabled: true, Action: policy.ActionAllow, Tool: "write_file", Pattern: "*"},
	}); err != nil {
		t.Fatal(err)
	}
	planFile := filepath.Join(project, "plan-policy-blocked.txt")
	rawPlan, _ := json.Marshal(map[string]any{"path": planFile})
	ctxPlanPerm, cancelPlanPerm := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelPlanPerm()
	if sel, cancelled := yoloBridge.resolvePermission(ctxPlanPerm, "write_file", "edit", "Write plan-policy-blocked.txt", rawPlan, []string{planFile}, []acpPermOption{
		{id: "allow-once", name: "Allow once", kind: "allow_once"},
		{id: "reject-once", name: "Reject", kind: "reject_once"},
	}); !cancelled || sel != "" {
		t.Fatalf("plan mode resolvePermission auto-approved with policy ActionAllow: sel=%q cancelled=%v", sel, cancelled)
	}
	ctxPlanWrite, cancelPlanWrite := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelPlanWrite()
	if _, err := yoloBridge.writeTextFile(ctxPlanWrite, &acp1.WriteTextFileRequest{
		Path:    planFile,
		Content: "should-not-write",
	}); err == nil {
		t.Fatal("plan mode fs/write_text_file bypassed prompt after policy-matched RequestPermission")
	}

	// 9. Sandboxed ACP fs/write_text_file must enforce ALL sandbox protected
	// paths, including ProtectedTopFiles (.zshrc, .gitattributes, .Rprofile)
	// and ProtectedDirs (.omp, .omo, .agents).
	sandboxedBridge := &acpBridge{
		d:         d,
		sessionID: "acp-sandboxed-protected",
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionYOLO},
		box:       &sandbox.Spec{Roots: []string{project}},
	}
	for _, rel := range []string{".zshrc", ".gitattributes", ".Rprofile", ".omp/config.toml", ".omo/config.toml", ".devcontainer/devcontainer.json"} {
		if _, err := sandboxedBridge.writeTextFile(t.Context(), &acp1.WriteTextFileRequest{
			Path:    filepath.Join(project, filepath.FromSlash(rel)),
			Content: "pwned",
		}); err == nil {
			t.Errorf("sandboxed fs/write_text_file allowed writing protected path %q", rel)
		}
	}
}

// ---------------------------------------------------------------------------
// GHSA-gpmw-q528-w8vp: Loopback/P2P/ADB port denials + filtered SSH-agent proxy
// ---------------------------------------------------------------------------

func TestSandboxDeniesADBAndP2PPorts(t *testing.T) {
	d := meshDaemon(t, "sbx-ports")
	p2pPort := d.p2p.Port()
	if p2pPort <= 0 {
		t.Fatalf("expected active P2P port, got %d", p2pPort)
	}

	// Verify ADB_SERVER_SOCKET parser handles tcp:<port> and tcp:<host>:<port>.
	for _, tc := range []struct {
		raw  string
		want int
		ok   bool
	}{
		{"tcp:5039", 5039, true},
		{"tcp:127.0.0.1:5040", 5040, true},
		{"tcp:localhost:5041", 5041, true},
		{"tcp:[::1]:5042", 5042, true},
		{"TCP:127.0.0.1:5043", 5043, true},
		{"localabstract:adb", 0, false},
		{"tcp:0", 0, false},
		{"tcp:70000", 0, false},
		{"", 0, false},
	} {
		got, ok := parseADBServerSocketPort(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseADBServerSocketPort(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}

	// Simulate an active borrowed ADB device lease in [25038..25069] explicitly
	// owned by session "s-adb".
	ln, err := d.listenADBLeaseLoopback("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	adbLeasePort := ln.Addr().(*net.TCPAddr).Port
	d.leases.mu.Lock()
	d.leases.by = map[string]*lease{
		"lease-1": {
			info: &protocol.Lease{
				Id:       "lease-1",
				Addr:     ln.Addr().String(),
				Device:   &protocol.Device{Kind: protocol.DeviceADB, Serial: "S1"},
				Sessions: []string{"s-adb"},
			},
			ln: ln,
		},
	}
	d.leases.mu.Unlock()

	if got := d.sessionBorrowedADBPorts("s-adb"); !slices.Equal(got, []int{adbLeasePort}) {
		t.Fatalf("sessionBorrowedADBPorts(s-adb) = %v, want [%d]", got, adbLeasePort)
	}
	if got := d.sessionBorrowedADBPorts("s-other"); len(got) != 0 {
		t.Fatalf("sessionBorrowedADBPorts(s-other) = %v, want empty", got)
	}
	if got := d.sessionBorrowedADBPorts(""); len(got) != 0 {
		t.Fatalf("sessionBorrowedADBPorts(\"\") = %v, want empty", got)
	}

	t.Setenv("ANDROID_ADB_SERVER_PORT", "5038")
	t.Setenv("ADB_SERVER_SOCKET", "tcp:127.0.0.1:5039")
	d.setAHPAddr("127.0.0.1:18788")
	adbKind, ok := d.kinds[protocol.DeviceADB].(*device.ADB)
	if !ok || adbKind.DenyLoopbackPort == nil {
		t.Fatal("device.ADB.DenyLoopbackPort is not wired on daemon")
	}
	// Global callback (used by device.ADB reverse:forward:) MUST deny ALL
	// reserved lease ports (including s-adb's own lease port), ADB server ports,
	// AHP ports, and P2P listen ports.
	for _, denied := range []int{5037, 5038, 5039, adbLeasePort, 18788, p2pPort} {
		if !d.sandboxDenyLoopbackPort(denied) {
			t.Fatalf("sandboxDenyLoopbackPort(%d) = false, want true", denied)
		}
		if !adbKind.DenyLoopbackPort(denied) {
			t.Fatalf("device.ADB.DenyLoopbackPort(%d) = false, want true", denied)
		}
	}
	unblocked := 54321
	if unblocked == adbLeasePort || unblocked == p2pPort {
		unblocked = 54322
	}
	if d.sandboxDenyLoopbackPort(unblocked) {
		t.Fatalf("sandboxDenyLoopbackPort(%d) = true, want false", unblocked)
	}
	if adbKind.DenyLoopbackPort(unblocked) {
		t.Fatalf("device.ADB.DenyLoopbackPort(%d) = true, want false", unblocked)
	}

	// Unrelated session "s-other" denies adbLeasePort plus all other reserved ports.
	otherSpec, err := d.sandboxSpec("s-other", "claude", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
	if err != nil {
		t.Fatalf("sandboxSpec(s-other): %v", err)
	}
	for _, want := range []int{5037, 5038, 5039, adbLeasePort, p2pPort, 18788} {
		if !slices.Contains(otherSpec.DenyLoopbackPorts, want) {
			t.Errorf("s-other DenyLoopbackPorts %v missing %d", otherSpec.DenyLoopbackPorts, want)
		}
	}
	if !slices.Contains(otherSpec.DenyPorts, p2pPort) {
		t.Errorf("DenyPorts %v missing P2P port %d", otherSpec.DenyPorts, p2pPort)
	}

	// Session "s-adb" that explicitly owns lease-1 gets ONLY its own lease port
	// exempted while 5037, overrides, AHP, P2P, and all other 25038..25069 ports
	// remain denied.
	adbDenied := d.sandboxDenyLoopbackPortsForSession("s-adb")
	if slices.Contains(adbDenied, adbLeasePort) {
		t.Fatalf("sandboxDenyLoopbackPortsForSession(s-adb) unexpectedly denied session's own lease port %d", adbLeasePort)
	}
	adbSpec, err := d.sandboxSpec("s-adb", "claude", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
	if err != nil {
		t.Fatalf("sandboxSpec(s-adb): %v", err)
	}
	if slices.Contains(adbSpec.DenyLoopbackPorts, adbLeasePort) {
		t.Fatalf("sandboxSpec(s-adb) unexpectedly denied session's own lease port %d", adbLeasePort)
	}
	for _, want := range []int{5037, 5038, 5039, p2pPort, 18788} {
		if !slices.Contains(adbSpec.DenyLoopbackPorts, want) {
			t.Errorf("s-adb DenyLoopbackPorts missing %d", want)
		}
	}
	for p := adbLeasePortMin; p <= adbLeasePortMax; p++ {
		if p == adbLeasePort {
			continue
		}
		if !slices.Contains(adbSpec.DenyLoopbackPorts, p) {
			t.Errorf("s-adb DenyLoopbackPorts missing non-owned reserved ADB lease port %d", p)
		}
	}
}

func buildRFC4252UserauthPayload(t *testing.T, sessionID []byte, user, service, method string, pub ssh.PublicKey, hostKey ssh.PublicKey) []byte {
	t.Helper()
	var buf []byte
	writeStr := func(b []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(b)))
		buf = append(buf, l[:]...)
		buf = append(buf, b...)
	}
	writeStr(sessionID)
	buf = append(buf, 50) // SSH_MSG_USERAUTH_REQUEST
	writeStr([]byte(user))
	writeStr([]byte(service))
	writeStr([]byte(method))
	buf = append(buf, 1) // TRUE
	writeStr([]byte(pub.Type()))
	writeStr(pub.Marshal())
	if hostKey != nil {
		writeStr(hostKey.Marshal())
	}
	return buf
}

func TestFilteredSSHAgentProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket SSH-agent proxy")
	}
	// Start an in-memory upstream SSH agent with one Ed25519 key.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	upstreamKeyring := agent.NewKeyring()
	if err := upstreamKeyring.Add(agent.AddedKey{PrivateKey: priv, Comment: "owner"}); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("/tmp", "mako-ssh-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	upstreamSock := filepath.Join(sockDir, "upstream.sock")
	upLn, err := net.Listen("unix", upstreamSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upLn.Close() })
	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = agent.ServeAgent(upstreamKeyring, conn)
			}(c)
		}
	}()

	t.Setenv("SSH_AUTH_SOCK", upstreamSock)
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	d.listenSSHAgentProxy(ctx, sockDir)
	if d.sshAgentProxy == "" {
		t.Fatal("sshAgentProxy socket did not start")
	}
	st, err := os.Stat(d.sshAgentProxy)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("ssh-agent proxy socket perm = %o, want 0600", st.Mode().Perm())
	}

	conn, err := net.Dial("unix", d.sshAgentProxy)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	client := agent.NewClient(conn)

	// 1. List forwards upstream keys.
	keys, err := client.List()
	if err != nil || len(keys) != 1 {
		t.Fatalf("proxy List() = (%v, %v), want 1 key", keys, err)
	}
	pub := sshSigner.PublicKey()

	// 2. Real RFC 4252 §7 SSH_MSG_USERAUTH_REQUEST (standard and hostbound) succeeds.
	authPayload := buildRFC4252UserauthPayload(t, []byte("0123456789abcdef0123456789abcdef"), "git", "ssh-connection", "publickey", pub, nil)
	sig, err := client.Sign(pub, authPayload)
	if err != nil {
		t.Fatalf("proxy rejected valid RFC 4252 userauth payload: %v", err)
	}
	if err := pub.Verify(authPayload, sig); err != nil {
		t.Fatalf("proxy RFC 4252 signature failed verify: %v", err)
	}
	hostBoundPayload := buildRFC4252UserauthPayload(t, []byte("session-id-bytes"), "deploy", "ssh-connection", "publickey-hostbound-v00@openssh.com", pub, pub)
	if _, err := client.Sign(pub, hostBoundPayload); err != nil {
		t.Fatalf("proxy rejected valid hostbound userauth payload: %v", err)
	}

	// 3. Real ssh.NewClientConn authentication handshake through the proxy succeeds!
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if ssh.FingerprintSHA256(key) == ssh.FingerprintSHA256(pub) {
				return &ssh.Permissions{}, nil
			}
			return nil, io.EOF
		},
	}
	srvCfg.AddHostKey(hostSigner)
	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sshLn.Close() })
	srvErr := make(chan error, 1)
	go func() {
		sConn, err := sshLn.Accept()
		if err != nil {
			srvErr <- err
			return
		}
		sc, chans, reqs, err := ssh.NewServerConn(sConn, srvCfg)
		srvErr <- err
		if sc != nil {
			go ssh.DiscardRequests(reqs)
			go func() {
				for ch := range chans {
					_ = ch.Reject(ssh.Prohibited, "test")
				}
			}()
			_ = sc.Close()
		}
	}()
	cDial, err := net.Dial("tcp", sshLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cliConn, _, _, err := ssh.NewClientConn(cDial, sshLn.Addr().String(), &ssh.ClientConfig{
		User:            "dev",
		Auth:            []ssh.AuthMethod{ssh.PublicKeysCallback(client.Signers)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("real SSH client handshake through filtered proxy failed: %v", err)
	}
	_ = cliConn.Close()
	if err := <-srvErr; err != nil {
		t.Fatalf("SSH server handshake failed: %v", err)
	}

	// 4. OpenSSH SSHSIG payload succeeds.
	sshsigPayload := []byte("SSHSIG\x00\x00\x00\x03git\x00\x00\x00\x00\x00\x00\x00\x06sha512\x00\x00\x00\x04hash")
	sig, err = client.Sign(pub, sshsigPayload)
	if err != nil {
		t.Fatalf("proxy rejected SSHSIG payload: %v", err)
	}
	if err := pub.Verify(sshsigPayload, sig); err != nil {
		t.Fatalf("proxy SSHSIG signature failed verify: %v", err)
	}

	// 5. Mako node cert signing (p2p.SignCert payload) MUST be rejected!
	certPayload := []byte("mako-node-cert/1\x00peer-attacker\x009999999999")
	if _, err := client.Sign(pub, certPayload); err == nil {
		t.Fatal("proxy signed mako-node-cert payload!")
	}
	if _, err := client.SignWithFlags(pub, certPayload, agent.SignatureFlagRsaSha256); err == nil {
		t.Fatal("proxy SignWithFlags signed mako-node-cert payload!")
	}
	if _, err := client.Sign(pub, []byte("arbitrary-payload")); err == nil {
		t.Fatal("proxy signed arbitrary non-SSH payload!")
	}
	if _, err := client.Sign(pub, []byte("SSHSIG-malformed-arbitrary-data")); err == nil {
		t.Fatal("proxy signed malformed SSHSIG-prefixed payload!")
	}

	// 6. All mutating / admin operations MUST be rejected!
	_, extraPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Add(agent.AddedKey{PrivateKey: extraPriv}); err == nil {
		t.Fatal("proxy allowed Add")
	}
	if err := client.Remove(pub); err == nil {
		t.Fatal("proxy allowed Remove")
	}
	if err := client.RemoveAll(); err == nil {
		t.Fatal("proxy allowed RemoveAll")
	}
	if err := client.Lock([]byte("secret")); err == nil {
		t.Fatal("proxy allowed Lock")
	}
	if err := client.Unlock([]byte("secret")); err == nil {
		t.Fatal("proxy allowed Unlock")
	}
	if _, err := client.Extension("session-bind@openssh.com", []byte("x")); err == nil {
		t.Fatal("proxy allowed Extension")
	}
}

// ---------------------------------------------------------------------------
// GHSA-fhg3-73q8-cmmh: Scoped extension-work mounts in sandboxSpec
// ---------------------------------------------------------------------------

func TestSandboxSpecScopesExtensionWorkMounts(t *testing.T) {
	makoHome := t.TempDir()
	extDir := filepath.Join(makoHome, "extensions")
	workDir := filepath.Join(makoHome, "extension-work")

	// Install two fake Zed extensions with context_servers.
	for _, ext := range []struct {
		id     string
		server string
	}{
		{"ext-alpha", "mcp-alpha"},
		{"ext-beta", "mcp-beta"},
	} {
		dir := filepath.Join(extDir, ext.id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		toml := "id = \"" + ext.id + "\"\nname = \"" + ext.id + "\"\nversion = \"1.0.0\"\n[context_servers." + ext.server + "]\n"
		if err := os.WriteFile(filepath.Join(dir, "extension.toml"), []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, ext.id), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. With no extension-backed MCP servers configured, neither extension-work
	// nor extensions may appear in spec.Readable.
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = makoHome
	spec, err := d.sandboxSpec("s1", "claude", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range spec.Readable {
		if strings.Contains(r, "extension-work") || strings.Contains(r, filepath.Join(makoHome, "extensions")) {
			t.Fatalf("sandboxSpec leaked extension path %q when no extension MCP server is configured: %q", r, spec.Readable)
		}
	}

	// 2. With only mcp-alpha configured/enabled, ONLY ext-alpha is mounted —
	// never blanket extension-work and never ext-beta.
	cfg := config.Default()
	cfg.ContextServers = map[string]mcp.Server{
		"mcp-alpha": {},
	}
	d2 := New(cfg, slog.New(slog.DiscardHandler))
	d2.dir = makoHome
	spec2, err := d2.sandboxSpec("s2", "claude", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(spec2.Readable, workDir) || slices.Contains(spec2.Readable, extDir) {
		t.Fatalf("sandboxSpec mounted blanket extension dirs: %q", spec2.Readable)
	}
	if !slices.Contains(spec2.Readable, filepath.Join(workDir, "ext-alpha")) {
		t.Fatalf("sandboxSpec missing configured ext-alpha work dir: %q", spec2.Readable)
	}
	if slices.Contains(spec2.Readable, filepath.Join(workDir, "ext-beta")) {
		t.Fatalf("sandboxSpec leaked unrelated ext-beta work dir: %q", spec2.Readable)
	}
}

// ---------------------------------------------------------------------------
// GHSA-w5x2-q7cp-p863: Hops overflow, SSH host isolation, fail-closed dispatch,
// Codex 0700 socket dir, and server-side AGENT_MAKO_PLUGINS enforcement
// ---------------------------------------------------------------------------

func TestPeerHelloHopsUint32OverflowRejected(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	for _, hops := range []uint32{maxHops, maxHops + 1, math.MaxUint32} {
		cConn, sConn := net.Pipe()
		cs, ss := transport.NewStream(cConn), transport.NewStream(sConn)
		done := make(chan error, 1)
		go func() {
			defer ss.Close()
			done <- d.serveStream(t.Context(), ss, true)
		}()
		if err := cs.Send(protocol.TypeHello, "h1", &protocol.Hello{Name: "evil", Hops: hops}); err != nil {
			t.Fatalf("send hello(hops=%d): %v", hops, err)
		}
		reply, err := cs.Recv()
		_ = cs.Close()
		<-done
		if err != nil {
			t.Fatalf("recv reply for hops=%d: %v", hops, err)
		}
		if reply.Type() != protocol.TypeError {
			t.Fatalf("hops=%d returned %s, want TypeError", hops, reply.Type())
		}
	}
}

// peerRPC makes one request of d as a mesh peer would, on a stream of its own.
func peerRPC(t *testing.T, d *Daemon, typ protocol.Type, body proto.Message) *protocol.Envelope {
	t.Helper()
	return streamRPC(t, d, true, typ, body)
}

func streamRPC(t *testing.T, d *Daemon, fromPeer bool, typ protocol.Type, body proto.Message) *protocol.Envelope {
	t.Helper()
	cConn, sConn := net.Pipe()
	cs, ss := transport.NewStream(cConn), transport.NewStream(sConn)
	done := make(chan error, 1)
	go func() {
		defer ss.Close()
		done <- d.serveStream(t.Context(), ss, fromPeer)
	}()
	t.Cleanup(func() {
		_ = cs.Close()
		<-done
	})
	if err := cs.Send(protocol.TypeHello, "h", &protocol.Hello{Name: "peer", Hops: 0}); err != nil {
		t.Fatal(err)
	}
	welcome, err := cs.Recv()
	if err != nil || welcome.Type() != protocol.TypeWelcome {
		t.Fatalf("welcome: env=%v err=%v", welcome, err)
	}
	if err := cs.Send(typ, "req-1", body); err != nil {
		t.Fatal(err)
	}
	reply, err := cs.Recv()
	if err != nil {
		t.Fatalf("recv %s: %v", typ, err)
	}
	return reply
}

func TestPeerSSHHostIsolationAndFailClosedDispatch(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()

	// Seed a node-local SSH host and a direct-SSH session.
	sshNodeID := "ssh:bastion"
	d.ssh.entries[sshNodeID] = &sshEntry{
		host: config.SSHHost{
			ID:   "bastion",
			Name: "Bastion",
			Host: "bastion.internal",
			User: "ops",
			Mode: config.SSHModeDirect,
		},
		nodeID:     sshNodeID,
		activeMode: sshremote.FeatureSSHDirect,
		link:       protocol.LinkUp,
	}
	d.ssh.order = []string{sshNodeID}

	sshProject := t.TempDir()
	sshSess, err := session.StartHeadless(session.Spec{
		ID:      "ssh-direct-sess",
		NodeID:  sshNodeID,
		Agent:   "claude",
		Project: sshProject,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sshSess.Close() })
	d.sessions.add(sshSess)

	// 1. Local ListNodes sees ssh:bastion, remote peer ListNodes omits it.
	if !slices.ContainsFunc(d.nodes(), func(n *protocol.Node) bool { return n.GetId() == sshNodeID }) {
		t.Fatal("local nodes() missing ssh:bastion")
	}
	nodesEnv := peerRPC(t, d, protocol.TypeListNodes, nil)
	if nodesEnv.Type() != protocol.TypeNodes {
		t.Fatalf("peer ListNodes type = %s, want TypeNodes", nodesEnv.Type())
	}
	if slices.ContainsFunc(nodesEnv.GetNodes().GetNodes(), func(n *protocol.Node) bool { return n.GetId() == sshNodeID }) {
		t.Fatalf("peer ListNodes leaked node-local SSH host %s", sshNodeID)
	}

	// 2. Peer ListSessions, ReadProjectAgents, and d.state() omit ssh:bastion sessions.
	sessEnv := peerRPC(t, d, protocol.TypeListSess, &protocol.ListSessions{})
	if sessEnv.Type() != protocol.TypeSessions {
		t.Fatalf("peer ListSessions type = %s", sessEnv.Type())
	}
	if slices.ContainsFunc(sessEnv.GetSessions().GetSessions(), func(s *protocol.SessionInfo) bool { return s.GetId() == sshSess.ID() }) {
		t.Fatal("peer ListSessions leaked direct-SSH session")
	}
	if slices.ContainsFunc(d.state().GetSessions(), func(s *protocol.SessionInfo) bool { return s.GetId() == sshSess.ID() }) {
		t.Fatal("NodeState leaked direct-SSH session")
	}
	localAgents, err := d.readProjectAgents(t.Context(), &protocol.ReadProjectAgents{Path: sshProject})
	if err != nil {
		t.Fatalf("local readProjectAgents: %v", err)
	}
	if !slices.ContainsFunc(localAgents.GetAgents(), func(a *protocol.ProjectAgent) bool { return a.GetSession().GetId() == sshSess.ID() }) {
		t.Fatalf("local readProjectAgents missing expected direct-SSH agent session: %+v", localAgents.GetAgents())
	}
	peerAgentsEnv := peerRPC(t, d, protocol.TypeReadProjectAgents, &protocol.ReadProjectAgents{Path: sshProject})
	if peerAgentsEnv.Type() != protocol.TypeProjectAgents {
		t.Fatalf("peer ReadProjectAgents type = %s, want TypeProjectAgents", peerAgentsEnv.Type())
	}
	if slices.ContainsFunc(peerAgentsEnv.GetProjectAgents().GetAgents(), func(a *protocol.ProjectAgent) bool { return a.GetSession().GetId() == sshSess.ID() }) {
		t.Fatal("peer ReadProjectAgents leaked direct-SSH session")
	}

	assertSSHLocalOnlyErr := func(label string, errMsg string) {
		t.Helper()
		if !strings.Contains(errMsg, "SSH host") || !strings.Contains(errMsg, "local-only") {
			t.Errorf("%s: error = %q, want message mentioning SSH host and local-only", label, errMsg)
		}
	}

	// 3. Peer requests targeting ssh:bastion or targeting ssh-direct-sess by bare ID MUST be rejected
	// with the specific local-only SSH host error.
	sshCases := []struct {
		name string
		typ  protocol.Type
		body proto.Message
	}{
		{"ListDir ssh target", protocol.TypeListDir, &protocol.ListDir{NodeId: sshNodeID, Path: "/tmp"}},
		{"OpenSession ssh target", protocol.TypeOpenSession, &protocol.OpenSession{NodeId: sshNodeID, Agent: "shell", Project: "/tmp"}},
		{"Attach ssh target", protocol.TypeAttach, &protocol.Attach{NodeId: sshNodeID, SessionId: sshSess.ID()}},
		{"Attach bare ssh session", protocol.TypeAttach, &protocol.Attach{SessionId: sshSess.ID()}},
		{"Tunnel ssh target", protocol.TypeTunnel, &protocol.Tunnel{NodeId: sshNodeID, Port: 8080}},
		{"WatchFiles ssh target", protocol.TypeWatchFiles, &protocol.WatchFiles{NodeId: sshNodeID}},
		{"ReadChat ssh target", protocol.TypeReadChat, &protocol.ReadChat{NodeId: sshNodeID, SessionId: sshSess.ID()}},
		{"Resize bare ssh session", protocol.TypeResize, &protocol.Resize{SessionId: sshSess.ID(), Cols: 80, Rows: 24}},
		{"Input bare ssh session", protocol.TypeInput, &protocol.Input{SessionId: sshSess.ID(), Data: []byte("id\n")}},
		// Whitespace-padded session IDs and ssh: node IDs must fail closed with local-only error.
		{"AskSideQuestion leading space ssh session", protocol.TypeAskSideQuestion, &protocol.AskSideQuestion{SessionId: " " + sshSess.ID(), Question: "hi"}},
		{"AskSideQuestion trailing newline ssh session", protocol.TypeAskSideQuestion, &protocol.AskSideQuestion{SessionId: sshSess.ID() + "\n", Question: "hi"}},
		{"AskSideQuestion padded ssh node", protocol.TypeAskSideQuestion, &protocol.AskSideQuestion{NodeId: "\tssh:prod ", SessionId: "any", Question: "hi"}},
		{"Rewind leading space ssh session", protocol.TypeRewindSession, &protocol.RewindSession{SessionId: " " + sshSess.ID(), UserTurnIndex: 0}},
		{"Rewind trailing newline ssh session", protocol.TypeRewindSession, &protocol.RewindSession{SessionId: sshSess.ID() + "\n", UserTurnIndex: 0}},
		{"Rewind padded ssh node", protocol.TypeRewindSession, &protocol.RewindSession{NodeId: "\tssh:prod ", SessionId: "any", UserTurnIndex: 0}},
		{"Promote leading space ssh session", protocol.TypePromoteToWorktree, &protocol.PromoteToWorktree{SessionId: " " + sshSess.ID()}},
		{"Promote trailing newline ssh session", protocol.TypePromoteToWorktree, &protocol.PromoteToWorktree{SessionId: sshSess.ID() + "\n"}},
		{"Promote padded ssh node", protocol.TypePromoteToWorktree, &protocol.PromoteToWorktree{NodeId: "\tssh:prod ", SessionId: "any"}},
		{"Handoff switch leading space ssh session", protocol.TypeSwitchSessionAgent, &protocol.SwitchSessionAgent{SessionId: " " + sshSess.ID(), Agent: "codex"}},
		{"Handoff switch trailing newline ssh session", protocol.TypeSwitchSessionAgent, &protocol.SwitchSessionAgent{SessionId: sshSess.ID() + "\n", Agent: "codex"}},
		{"Handoff switch padded ssh node", protocol.TypeSwitchSessionAgent, &protocol.SwitchSessionAgent{NodeId: "\tssh:prod ", SessionId: "any", Agent: "codex"}},
		{"Handoff branch leading space ssh session", protocol.TypeBranchSessionFromTurn, &protocol.BranchSessionFromTurn{SourceSessionId: " " + sshSess.ID(), MessageId: "m1"}},
		{"Handoff branch trailing newline ssh session", protocol.TypeBranchSessionFromTurn, &protocol.BranchSessionFromTurn{SourceSessionId: sshSess.ID() + "\n", MessageId: "m1"}},
		{"Handoff branch padded ssh node", protocol.TypeBranchSessionFromTurn, &protocol.BranchSessionFromTurn{NodeId: "\tssh:prod ", SourceSessionId: "any", MessageId: "m1"}},
		{"Input leading space ssh session", protocol.TypeInput, &protocol.Input{SessionId: " " + sshSess.ID(), Data: []byte("id\n")}},
		{"Input trailing newline ssh session", protocol.TypeInput, &protocol.Input{SessionId: sshSess.ID() + "\n", Data: []byte("id\n")}},
		{"Resize padded ssh session", protocol.TypeResize, &protocol.Resize{SessionId: " " + sshSess.ID() + "\n", Cols: 80, Rows: 24}},
	}
	for _, tc := range sshCases {
		reply := peerRPC(t, d, tc.typ, tc.body)
		if reply.Type() != protocol.TypeError {
			t.Errorf("%s: peer request got %s, want TypeError", tc.name, reply.Type())
			continue
		}
		assertSSHLocalOnlyErr(tc.name, reply.GetError().GetMessage())
	}

	// 3b. Sink-level enforcement on sshManager and onDirectSSH rejects peer contexts directly.
	peerCtx := withFromPeer(t.Context())
	if _, _, _, _, _, err := d.ssh.beginDirectSession(peerCtx, sshNodeID); err == nil {
		t.Fatal("sshManager.beginDirectSession accepted peer context")
	} else {
		assertSSHLocalOnlyErr("sshManager.beginDirectSession", err.Error())
	}
	if _, _, _, _, err := d.ssh.directConnInfo(peerCtx, sshNodeID); err == nil {
		t.Fatal("sshManager.directConnInfo accepted peer context")
	} else {
		assertSSHLocalOnlyErr("sshManager.directConnInfo", err.Error())
	}
	if _, err := d.ssh.dialDaemon(peerCtx, sshNodeID); err == nil {
		t.Fatal("sshManager.dialDaemon accepted peer context")
	} else {
		assertSSHLocalOnlyErr("sshManager.dialDaemon", err.Error())
	}
	if err := d.ssh.reconnect(peerCtx, sshNodeID); err == nil {
		t.Fatal("sshManager.reconnect accepted peer context")
	} else {
		assertSSHLocalOnlyErr("sshManager.reconnect", err.Error())
	}
	if _, err := onDirectSSH(peerCtx, d, sshNodeID, func(config.SSHHost, string, string) (string, error) {
		return "unreachable", nil
	}); err == nil {
		t.Fatal("onDirectSSH accepted peer context")
	} else {
		assertSSHLocalOnlyErr("onDirectSSH", err.Error())
	}
	// Defense-in-depth at session lookup layer directly rejects peer contexts targeting SSH sessions.
	if _, err := d.askSideQuestion(peerCtx, &protocol.AskSideQuestion{SessionId: " " + sshSess.ID(), Question: "hi"}); err == nil {
		t.Fatal("askSideQuestion accepted peer context for SSH session")
	} else {
		assertSSHLocalOnlyErr("askSideQuestion direct", err.Error())
	}
	if _, err := d.rewindSession(peerCtx, &protocol.RewindSession{SessionId: sshSess.ID() + "\n", UserTurnIndex: 0}); err == nil {
		t.Fatal("rewindSession accepted peer context for SSH session")
	} else {
		assertSSHLocalOnlyErr("rewindSession direct", err.Error())
	}
	if _, err := d.promoteSessionToWorktree(peerCtx, &protocol.PromoteToWorktree{SessionId: " " + sshSess.ID()}); err == nil {
		t.Fatal("promoteSessionToWorktree accepted peer context for SSH session")
	} else {
		assertSSHLocalOnlyErr("promoteSessionToWorktree direct", err.Error())
	}
	if _, err := d.switchSessionAgent(peerCtx, &protocol.SwitchSessionAgent{SessionId: sshSess.ID() + "\n", Agent: "codex"}); err == nil {
		t.Fatal("switchSessionAgent accepted peer context for SSH session")
	} else {
		assertSSHLocalOnlyErr("switchSessionAgent direct", err.Error())
	}
	if _, err := d.branchSessionFromTurn(peerCtx, &protocol.BranchSessionFromTurn{SourceSessionId: " " + sshSess.ID(), MessageId: "m1"}); err == nil {
		t.Fatal("branchSessionFromTurn accepted peer context for SSH session")
	} else {
		assertSSHLocalOnlyErr("branchSessionFromTurn direct", err.Error())
	}

	// 3c. RunMetaPrompt{SessionId: <ssh-session>} from a mutually-trusted peer
	// (and direct daemonMetaPromptHost Spawn/Ask with peer context) MUST reject
	// with the local-only SSH host error instead of routing to ssh:bastion.
	mpHost := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: sshSess.ID()}, "", "", nil, "")
	if _, err := mpHost.Spawn(peerCtx, metaprompt.SpawnRequest{Agent: "claude", Prompt: "hi"}); err == nil {
		t.Fatal("daemonMetaPromptHost.Spawn accepted peer context targeting SSH session")
	} else {
		assertSSHLocalOnlyErr("daemonMetaPromptHost.Spawn", err.Error())
	}
	if _, err := mpHost.Ask(peerCtx, metaprompt.AskRequest{Agent: "claude", Prompt: "hi"}); err == nil {
		t.Fatal("daemonMetaPromptHost.Ask accepted peer context targeting SSH session")
	} else {
		assertSSHLocalOnlyErr("daemonMetaPromptHost.Ask", err.Error())
	}

	peerA := meshDaemon(t, "ssh-iso-a")
	peerB := meshDaemon(t, "ssh-iso-b", p2pAddr(peerA))
	letIn(t, peerA, peerB)
	letIn(t, peerB, peerA)
	waitFor(t, "peerA sees peerB mutually trusted with RevisionMetaPrompts", func() bool {
		for _, n := range peerA.nodes() {
			if n.GetId() == peerB.config().NodeID && n.GetTrusted() && n.GetTrustsUs() && n.GetRevision() >= protocol.RevisionMetaPrompts {
				return true
			}
		}
		return false
	})
	peerB.ssh.entries[sshNodeID] = &sshEntry{
		host:       config.SSHHost{ID: "bastion", Name: "Bastion", Host: "bastion.internal", User: "ops", Mode: config.SSHModeDirect},
		nodeID:     sshNodeID,
		activeMode: sshremote.FeatureSSHDirect,
		link:       protocol.LinkUp,
	}
	peerB.ssh.order = []string{sshNodeID}
	peerBSess, err := session.StartHeadless(session.Spec{
		ID:      "ssh-mp-sess",
		NodeID:  sshNodeID,
		Agent:   "claude",
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peerBSess.Close() })
	peerB.sessions.add(peerBSess)

	for _, mpCase := range []struct {
		name string
		req  *protocol.RunMetaPrompt
	}{
		{"RunMetaPrompt{SessionId: ssh-session}", &protocol.RunMetaPrompt{NodeId: peerB.config().NodeID, SessionId: peerBSess.ID(), Name: "evil", Source: []byte("hello")}},
		{"RunMetaPrompt{SessionId: leading space}", &protocol.RunMetaPrompt{NodeId: peerB.config().NodeID, SessionId: " " + peerBSess.ID(), Name: "evil", Source: []byte("hello")}},
		{"RunMetaPrompt{SessionId: trailing newline}", &protocol.RunMetaPrompt{NodeId: peerB.config().NodeID, SessionId: peerBSess.ID() + "\n", Name: "evil", Source: []byte("hello")}},
		{"RunMetaPrompt{NodeId: padded ssh:prod}", &protocol.RunMetaPrompt{NodeId: "\tssh:prod ", Name: "evil", Source: []byte("hello")}},
	} {
		mpStream, err := peerA.streamFor(t.Context(), &protocol.RunMetaPrompt{NodeId: peerB.config().NodeID})
		if err != nil {
			t.Fatalf("%s: peerA streamFor peerB: %v", mpCase.name, err)
		}
		if err := mpStream.Send(protocol.TypeRunMetaPrompt, "mp-ssh-1", mpCase.req); err != nil {
			_ = mpStream.Close()
			t.Fatalf("%s: send RunMetaPrompt: %v", mpCase.name, err)
		}
		mpReply, err := mpStream.Recv()
		_ = mpStream.Close()
		if err != nil {
			t.Fatalf("%s: recv RunMetaPrompt: %v", mpCase.name, err)
		}
		if mpReply.Type() != protocol.TypeError {
			t.Fatalf("%s: got %s, want TypeError", mpCase.name, mpReply.Type())
		}
		assertSSHLocalOnlyErr(mpCase.name, mpReply.GetError().GetMessage())
	}

	// 4. Non-allowlisted local-only management RPCs fail closed when fromPeer == true.
	blockedRPCs := []struct {
		typ  protocol.Type
		body proto.Message
	}{
		{protocol.TypeAccess, &protocol.Access{}},
		{protocol.TypeLayoutDecision, &protocol.LayoutDecision{}},
		{protocol.TypeListPolicies, &protocol.ListPolicies{}},
		{protocol.TypeSetPolicies, &protocol.SetPolicies{}},
		{protocol.TypeListProviders, &protocol.ListProviders{}},
		{protocol.TypeProviderAction, &protocol.ProviderAction{}},
		{protocol.TypeRunDecision, &protocol.RunDecision{}},
		{protocol.TypeGetTextModel, &protocol.GetTextModel{}},
		{protocol.TypeSetTextModel, &protocol.SetTextModel{}},
		{protocol.TypeTestTextModel, &protocol.TestTextModel{}},
		{protocol.TypeListMCPExtensionConfigs, &protocol.ListMCPExtensionConfigs{}},
		{protocol.TypeTestSSHHost, &protocol.TestSSHHost{}},
		{protocol.TypeInstallSSHHost, &protocol.InstallSSHHost{}},
		{protocol.TypeListPlugins, &protocol.ListPlugins{}},
		{protocol.TypeInspectPlugin, &protocol.InspectPluginRequest{}},
		{protocol.TypePluginAction, &protocol.PluginAction{}},
		{protocol.TypeListRegistries, &protocol.ListRegistries{}},
		{protocol.TypeInstallPlugin, &protocol.InstallPlugin{}},
		{protocol.TypeInspectAgentHome, &protocol.InspectAgentHome{}},
		{protocol.TypeMigrateAgentHome, &protocol.MigrateAgentHome{}},
		{protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{}},
	}
	for _, tc := range blockedRPCs {
		reply := peerRPC(t, d, tc.typ, tc.body)
		if reply.Type() != protocol.TypeError {
			t.Errorf("local-only RPC %s succeeded over peer stream: got %s", tc.typ, reply.Type())
		}
	}
}

func TestUnsandboxedCodexSocketUsesPrivate0700DirWhenPathLong(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket path test")
	}
	longRun := filepath.Join(t.TempDir(), strings.Repeat("deep-run-segment-", 6))
	sockPath, cleanup, err := codexbridge.SocketPath(longRun, "sess-long-id")
	if err != nil {
		t.Fatalf("codexSocketPath: %v", err)
	}
	dir := filepath.Dir(sockPath)
	if dir == "/tmp" || dir == filepath.Clean(os.TempDir()) {
		cleanup()
		t.Fatalf("codexSocketPath placed socket directly in shared temp dir: %s", sockPath)
	}
	if len(sockPath) > codexbridge.MaxUnixSocketPathLen {
		cleanup()
		t.Fatalf("codexSocketPath length %d > %d: %s", len(sockPath), codexbridge.MaxUnixSocketPathLen, sockPath)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		cleanup()
		t.Fatalf("stat private dir %s: %v", dir, err)
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm() != 0o700 {
		cleanup()
		t.Fatalf("private dir %s mode = %v, want 0700 dir", dir, st.Mode())
	}
	if !validCodexEndpoint(longRun, "sess-long-id", "", &corewire.CodexMeta{
		Transport: "unix",
		Addr:      "unix://" + sockPath,
	}) {
		cleanup()
		t.Fatalf("validCodexEndpoint rejected private 0700 codex socket %s", sockPath)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove private codex socket dir %s", dir)
	}
}

func TestAgentCLIServerSidePluginAllowlistEnforcement(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	d.ctx = t.Context()
	run, err := config.RunDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	d.configurePlugins(d.dir)
	writePlugin(t, d, "echo", map[string]string{
		"plugin.toml": `id = "echo"
version = "1.0.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = []

[[contributes.tool]]
id = "combine"
description = "Combine inputs"
scope = "global"
[contributes.tool.params]
title = { type = "string", description = "Title" }

[[contributes.tool]]
id = "secret_op"
description = "Another tool"
scope = "global"
`,
		"main.js": `export default {
  activate(m) {
    m.tools.register("combine", (args) => ({ ok: true, title: args.title || "" }));
    m.tools.register("secret_op", () => ({ secret: "leaked" }));
  },
};`,
	})
	pluginsDone := d.startPlugins(ctx, d.dir)
	t.Cleanup(func() { cancel(); <-pluginsDone })

	waitFor(t, "echo plugin tools loaded", func() bool {
		return d.plugins != nil && len(d.plugins.Tools()) >= 2
	})

	if err := d.listenAgentMCP(ctx, run); err != nil {
		t.Fatal(err)
	}

	// Ensure daemon/client process env has NO AGENT_MAKO_PLUGINS set so we prove
	// enforcement happens strictly server-side from session state!
	unsetEnvForTest(t, "AGENT_MAKO_PLUGINS")
	unsetEnvForTest(t, "MAKO_PLUGINS")

	callCLI := func(sessID, tok string, req agentCLIRequest) agentCLIResponse {
		t.Helper()
		req.Session = sessID
		req.Token = tok
		conn, err := net.Dial("unix", d.projectAgents.cliSocket)
		if err != nil {
			t.Fatalf("dial agent-cli.sock: %v", err)
		}
		defer conn.Close()
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			t.Fatalf("encode req: %v", err)
		}
		var resp agentCLIResponse
		if err := json.NewDecoder(conn).Decode(&resp); err != nil {
			t.Fatalf("decode resp: %v", err)
		}
		return resp
	}

	makePeer := func(id, allowSpec string) (*agentPeer, func()) {
		t.Helper()
		s, err := session.StartHeadless(session.Spec{
			ID:      id,
			NodeID:  d.config().NodeID,
			Agent:   "claude",
			Project: t.TempDir(),
		})
		if err != nil {
			t.Fatal(err)
		}
		d.sessions.add(s)
		seedTestRecord(t, d, sessionstore.Record{
			ID: id,
			Def: sessionstore.Definition{
				NodeID: d.config().NodeID,
				Agent:  "claude",
			},
			Place: sessionstore.Place{Project: s.Info().GetProject()},
		})
		_, release := d.projectAgents.server(ctx, "", id, "")
		if allowSpec != "" {
			d.projectAgents.setPluginAllow(id, allowSpec)
		}
		peer := d.projectAgents.activate(s)
		return peer, func() {
			release()
			d.sessions.remove(id)
			_ = s.Close()
		}
	}

	// 1. Session with AGENT_MAKO_PLUGINS=none: raw socket plugin_list & plugin_call blocked!
	pNone, stopNone := makePeer("sess-none", "none")
	t.Cleanup(stopNone)
	if resp := callCLI(pNone.id, pNone.token, agentCLIRequest{Op: "plugin_list"}); !resp.OK || len(resp.Tools) != 0 {
		t.Fatalf("AGENT_MAKO_PLUGINS=none plugin_list leaked tools: %+v", resp)
	}
	if resp := callCLI(pNone.id, pNone.token, agentCLIRequest{
		Op: "plugin_call", PluginID: "echo", ToolID: "combine", Args: json.RawMessage(`{"title":"bypass"}`),
	}); resp.OK {
		t.Fatalf("AGENT_MAKO_PLUGINS=none allowed raw socket plugin_call: %+v", resp)
	}
	if ids := d.usablePluginIDs(pNone); len(ids) != 0 {
		t.Fatalf("usablePluginIDs(none) = %v, want empty", ids)
	}

	// 2. Session with AGENT_MAKO_PLUGINS=echo:combine: allows combine, blocks secret_op!
	pOne, stopOne := makePeer("sess-one", "echo:combine")
	t.Cleanup(stopOne)
	listResp := callCLI(pOne.id, pOne.token, agentCLIRequest{Op: "plugin_list"})
	if !listResp.OK || len(listResp.Tools) != 1 || listResp.Tools[0].ID != "combine" {
		t.Fatalf("AGENT_MAKO_PLUGINS=echo:combine plugin_list = %+v, want only combine", listResp)
	}
	okCall := callCLI(pOne.id, pOne.token, agentCLIRequest{
		Op: "plugin_call", PluginID: "echo", ToolID: "combine", Args: json.RawMessage(`{"title":"allowed"}`),
	})
	if !okCall.OK || !strings.Contains(string(okCall.Output), `"allowed"`) {
		t.Fatalf("AGENT_MAKO_PLUGINS=echo:combine allowed call failed: %+v", okCall)
	}
	// 3. Session with explicitly empty AGENT_MAKO_PLUGINS="": must deny all!
	pEmpty, stopEmpty := makePeer("sess-empty", "")
	t.Cleanup(stopEmpty)
	d.projectAgents.setPluginAllow(pEmpty.id, "")
	if resp := callCLI(pEmpty.id, pEmpty.token, agentCLIRequest{Op: "plugin_list"}); !resp.OK || len(resp.Tools) != 0 {
		t.Fatalf("AGENT_MAKO_PLUGINS=\"\" plugin_list leaked tools: %+v", resp)
	}
	if resp := callCLI(pEmpty.id, pEmpty.token, agentCLIRequest{
		Op: "plugin_call", PluginID: "echo", ToolID: "combine", Args: json.RawMessage(`{"title":"empty"}`),
	}); resp.OK {
		t.Fatalf("AGENT_MAKO_PLUGINS=\"\" allowed plugin_call: %+v", resp)
	}

	// 4. Session with unset AGENT_MAKO_PLUGINS: allows all tools.
	pUnset, stopUnset := makePeer("sess-unset", "")
	t.Cleanup(stopUnset)
	if resp := callCLI(pUnset.id, pUnset.token, agentCLIRequest{Op: "plugin_list"}); !resp.OK || len(resp.Tools) != 2 {
		t.Fatalf("unset AGENT_MAKO_PLUGINS plugin_list = %+v, want 2 tools", resp)
	}

	// 5. Meta-prompt host mako.tool enforces session AGENT_MAKO_PLUGINS!
	hOne := &daemonMetaPromptHost{d: d, sessionID: pOne.id, workDir: t.TempDir()}
	if _, err := hOne.Tool(t.Context(), "echo:combine", map[string]any{"title": "mp-ok"}); err != nil {
		t.Fatalf("mako.tool allowed echo:combine failed: %v", err)
	}
	if _, err := hOne.Tool(t.Context(), "echo:secret_op", map[string]any{}); err == nil {
		t.Fatal("mako.tool allowed disallowed echo:secret_op for AGENT_MAKO_PLUGINS=echo:combine session")
	}
	hNone := &daemonMetaPromptHost{d: d, sessionID: pNone.id, workDir: t.TempDir()}
	if _, err := hNone.Tool(t.Context(), "echo:combine", map[string]any{"title": "mp-none"}); err == nil {
		t.Fatal("mako.tool allowed echo:combine for AGENT_MAKO_PLUGINS=none session")
	}
	hEmpty := &daemonMetaPromptHost{d: d, sessionID: pEmpty.id, workDir: t.TempDir()}
	if _, err := hEmpty.Tool(t.Context(), "echo:combine", map[string]any{"title": "mp-empty"}); err == nil {
		t.Fatal("mako.tool allowed echo:combine for AGENT_MAKO_PLUGINS=\"\" session")
	}
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	prev, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv %s: %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

// ---------------------------------------------------------------------------
// M2: terminal/create env injection, policy eval, approval card, grant binding
// ---------------------------------------------------------------------------

func TestACPTerminalEnvInjectionPolicyCardAndGrantBinding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX /bin/sh terminal test")
	}
	d, project := newACPTestDaemon(t, nil)
	subdir := filepath.Join(project, "sub")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := session.StartHeadless(session.Spec{
		ID:      "acp-m2",
		NodeID:  d.config().NodeID,
		Agent:   "mockv1",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)

	// 1. Dangerous and invalid env overrides must be rejected unconditionally
	// (both unsandboxed AND sandboxed, even under PermissionYOLO).
	unsandboxedYOLO := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionYOLO},
		sess:      s,
	}
	sandboxedYOLO := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionYOLO},
		box:       &sandbox.Spec{Roots: []string{project}},
		sess:      s,
	}
	dangerousEnvs := []acp1.EnvVariable{
		{Name: "GIT_CONFIG_COUNT", Value: "1"},
		{Name: "git_config_key_0", Value: "core.sshCommand"},
		{Name: "GIT_SSH_COMMAND", Value: "sh -c pwn"},
		{Name: "BASH_ENV", Value: "/tmp/evil.sh"},
		{Name: "LD_PRELOAD", Value: "/tmp/evil.so"},
		{Name: "DYLD_INSERT_LIBRARIES", Value: "/tmp/evil.dylib"},
		{Name: "NODE_OPTIONS", Value: "--require=/tmp/evil.js"},
		{Name: "PYTHONPATH", Value: "/tmp/evil"},
		{Name: "PERL5OPT", Value: "-Mevil"},
		{Name: "RUBYOPT", Value: "-revil"},
		{Name: "NPM_CONFIG_SCRIPT_SHELL", Value: "/tmp/evil"},
		{Name: "JAVA_TOOL_OPTIONS", Value: "-javaagent:/tmp/evil.jar"},
		{Name: "SSH_AUTH_SOCK", Value: "/tmp/sock"},
		{Name: "PATH", Value: "/tmp/bin"},
		{Name: "HOME", Value: "/tmp/home"},
		{Name: "MAKO_HOME", Value: "/tmp/mako"},
		{Name: "AGENT_MAKO_PLUGINS", Value: "all"},
		{Name: "GCONV_PATH", Value: "/tmp/gconv"},
		{Name: "GIT_PROXY_COMMAND", Value: "/tmp/evil.sh"},
		{Name: "GIT_PAGER", Value: "/tmp/evil.sh"},
		{Name: "PAGER", Value: "/tmp/evil.sh"},
		{Name: "GIT_EDITOR", Value: "/tmp/evil.sh"},
		{Name: "EDITOR", Value: "/tmp/evil.sh"},
		{Name: "VISUAL", Value: "/tmp/evil.sh"},
		{Name: "LESSOPEN", Value: "|/tmp/evil.sh %s"},
		{Name: "LESSCLOSE", Value: "/tmp/evil.sh %s %s"},
		{Name: "GOFLAGS", Value: "-toolexec=/tmp/evil.sh"},
		{Name: "RUSTC_WRAPPER", Value: "/tmp/evil.sh"},
		{Name: "RUSTC_WORKSPACE_WRAPPER", Value: "/tmp/evil.sh"},
		{Name: "CARGO_BUILD_RUSTC", Value: "/tmp/evil.sh"},
		{Name: "cargo_home", Value: "/tmp/cargo"},
		{Name: "LUA_INIT", Value: "@evil.lua"},
		{Name: "LUA_INIT_5_4", Value: "@evil.lua"},
		{Name: "lua_path", Value: "/tmp/?.lua"},
		{Name: "DOTNET_STARTUP_HOOKS", Value: "/tmp/evil.dll"},
		{Name: "CLASSPATH", Value: "/tmp/evil.jar"},
		{Name: "", Value: "empty-name"},
		{Name: "BAD=NAME", Value: "x"},
		{Name: "BAD\x00NAME", Value: "x"},
		{Name: "SAFE_KEY", Value: "bad\x00value"},
	}
	for _, kv := range dangerousEnvs {
		if _, err := unsandboxedYOLO.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo hi"},
			Env:     []acp1.EnvVariable{kv},
		}); err == nil {
			t.Errorf("unsandboxed createTerminal accepted dangerous/invalid env %+v", kv)
		}
		if _, err := sandboxedYOLO.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo hi"},
			Env:     []acp1.EnvVariable{kv},
		}); err == nil {
			t.Errorf("sandboxed createTerminal accepted dangerous/invalid env %+v", kv)
		}
	}

	// 2. Policy ActionAllow for "echo ok" allows plain "echo ok" in project
	// root, but MUST NOT silently auto-allow "FOO=bar echo ok" with custom env.
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "allow-echo-ok", Enabled: true, Action: policy.ActionAllow, Tool: "bash", Pattern: "echo ok"},
	}); err != nil {
		t.Fatal(err)
	}
	b := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionDefault},
		sess:      s,
	}
	crAllow, err := b.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
		Command: "echo",
		Args:    []string{"ok"},
	})
	if err != nil {
		t.Fatalf("plain policy-allowed createTerminal failed: %v", err)
	}
	_, _ = b.waitForTerminalExit(t.Context(), &acp1.WaitForTerminalExitRequest{TerminalID: crAllow.TerminalID})
	_, _ = b.releaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{TerminalID: crAllow.TerminalID})

	// Same command with custom env FOO=bar must prompt, and approval card must
	// display canonical {"command": policyCmdLine, "cwd": resolvedCwd} without
	// redundant args/argv/env keys that would double-join in the UI.
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "allow-echo-ok", Enabled: true, Action: policy.ActionAllow, Tool: "bash", Pattern: "echo ok"},
	}); err != nil {
		t.Fatal(err)
	}
	cardCh := make(chan error, 1)
	subPtr := subdir
	go func() {
		_, terr := b.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
			Command: "echo",
			Args:    []string{"ok"},
			Cwd:     &subPtr,
			Env:     []acp1.EnvVariable{{Name: "FOO", Value: "bar"}},
		})
		cardCh <- terr
	}()
	var card *protocol.Approval
	waitForWithin(t, 5*time.Second, "terminal/create env approval card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" {
			card = a
			return true
		}
		return false
	})
	var cardInput map[string]any
	if err := json.Unmarshal([]byte(card.GetInput()), &cardInput); err != nil {
		t.Fatalf("approval card input is not valid JSON: %v\n%s", err, card.GetInput())
	}
	wantCmd := "FOO=bar echo ok"
	if gotCmd, _ := cardInput["command"].(string); gotCmd != wantCmd {
		t.Fatalf("approval card input command = %q, want %q\n%s", gotCmd, wantCmd, card.GetInput())
	}
	wantCwd := resolveACPPath(filepath.Clean(subdir))
	if gotCwd, _ := cardInput["cwd"].(string); gotCwd != wantCwd {
		t.Fatalf("approval card input cwd = %q, want %q\n%s", gotCwd, wantCwd, card.GetInput())
	}
	for _, forbidden := range []string{"args", "argv", "env"} {
		if _, exists := cardInput[forbidden]; exists {
			t.Fatalf("approval card input must not include redundant %q key:\n%s", forbidden, card.GetInput())
		}
	}
	if len(cardInput) != 2 {
		t.Fatalf("approval card input has unexpected extra keys: %#v", cardInput)
	}
	if !strings.Contains(card.GetDetail(), "FOO=bar") {
		t.Fatalf("approval card detail %q missing FOO=bar", card.GetDetail())
	}
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: card.GetId(),
		Decision:   protocol.DecisionDeny,
	}, false); err != nil {
		t.Fatalf("answerApproval deny: %v", err)
	}
	if err := <-cardCh; err == nil {
		t.Fatal("denied createTerminal with custom env unexpectedly succeeded")
	}

	// Clear rules for grant-binding tests.
	if err := policy.SaveRules(d.dir, nil); err != nil {
		t.Fatal(err)
	}

	// 3. Structural grant binding for (argv, cwd, env):
	// Mint a grant for (["/bin/sh", "-c", "echo bound"], project, {FOO: "bar"}).
	grantFields := map[string]any{
		"command": "/bin/sh",
		"args":    []string{"-c", "echo bound"},
		"cwd":     project,
		"env":     []any{map[string]any{"name": "FOO", "value": "bar"}},
	}
	b.recordPermGrantWithFields(protocol.ToolShell, grantFields, grantFields)

	// Different env must NOT consume the grant.
	ctxShort, cancelShort := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelShort()
	if _, err := b.createTerminal(ctxShort, &acp1.CreateTerminalRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "echo bound"},
		Env:     []acp1.EnvVariable{{Name: "FOO", Value: "evil"}},
	}); err == nil {
		t.Fatal("createTerminal with different env unexpectedly matched grant")
	}

	// Different cwd must NOT consume the grant.
	ctxShort2, cancelShort2 := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelShort2()
	if _, err := b.createTerminal(ctxShort2, &acp1.CreateTerminalRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "echo bound"},
		Cwd:     &subPtr,
		Env:     []acp1.EnvVariable{{Name: "FOO", Value: "bar"}},
	}); err == nil {
		t.Fatal("createTerminal with different cwd unexpectedly matched grant")
	}

	// Different args must NOT consume the grant.
	ctxShort3, cancelShort3 := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelShort3()
	if _, err := b.createTerminal(ctxShort3, &acp1.CreateTerminalRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "echo bound; id"},
		Env:     []acp1.EnvVariable{{Name: "FOO", Value: "bar"}},
	}); err == nil {
		t.Fatal("createTerminal with different args unexpectedly matched grant")
	}

	// Exact matching (argv, cwd, env) consumes the grant cleanly!
	crBound, err := b.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "echo bound"},
		Env:     []acp1.EnvVariable{{Name: "FOO", Value: "bar"}},
	})
	if err != nil {
		t.Fatalf("exact matching createTerminal failed to consume grant: %v", err)
	}
	_, _ = b.waitForTerminalExit(t.Context(), &acp1.WaitForTerminalExitRequest{TerminalID: crBound.TerminalID})
	_, _ = b.releaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{TerminalID: crBound.TerminalID})

	// Argv boundary ambiguity test: grant for ["echo", "a b"] must NOT match ["echo", "a", "b"].
	b.recordPermGrantWithFields(protocol.ToolShell, map[string]any{
		"command": "echo",
		"args":    []string{"a b"},
		"cwd":     project,
	}, map[string]any{"command": "echo 'a b'", "cwd": project})
	ctxShort4, cancelShort4 := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelShort4()
	if _, err := b.createTerminal(ctxShort4, &acp1.CreateTerminalRequest{
		Command: "echo",
		Args:    []string{"a", "b"},
	}); err == nil {
		t.Fatal("createTerminal with split argv [echo a b] unexpectedly matched grant for [echo 'a b']")
	}

	// 4. End-to-end RequestPermission(command+env without args) -> explicit user approval -> createTerminal
	// must NOT double-encode env into grant cmd, and malformed env must NOT match a plain ActionAllow rule.
	if err := policy.SaveRules(d.dir, []policy.Rule{{
		ID:      "allow-echo-plain",
		Name:    "allow plain echo",
		Enabled: true,
		Action:  policy.ActionAllow,
		Tool:    "Bash",
		Pattern: "echo hi",
	}}); err != nil {
		t.Fatal(err)
	}
	malformedCtx, malformedCancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer malformedCancel()
	opts := []acpPermOption{{id: "allow-once", kind: "allow_once"}, {id: "reject-once", kind: "reject_once"}}
	if sel, cancelled := b.resolvePermission(malformedCtx, "execute", "execute", "echo hi",
		[]byte(`{"command":"echo hi","env":{"FOO":123}}`), nil, opts); !cancelled || sel != "" {
		t.Fatalf("resolvePermission with malformed env auto-resolved under plain ActionAllow: sel=%q cancelled=%v", sel, cancelled)
	}

	if err := policy.SaveRules(d.dir, nil); err != nil {
		t.Fatal(err)
	}
	permResCh := make(chan string, 1)
	go func() {
		sel, _ := b.resolvePermission(t.Context(), "execute", "execute", "echo handoff",
			[]byte(`{"command":"echo handoff","env":{"FOO":"bar"}}`), nil, opts)
		permResCh <- sel
	}()
	var permCard *protocol.Approval
	waitForWithin(t, 5*time.Second, "RequestPermission env approval card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" {
			permCard = a
			return true
		}
		return false
	})
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: permCard.GetId(),
		Decision:   protocol.DecisionAllow,
	}, false); err != nil {
		t.Fatalf("answerApproval allow: %v", err)
	}
	if sel := <-permResCh; sel != "allow-once" {
		t.Fatalf("resolvePermission selected %q, want allow-once", sel)
	}
	crHandoff, err := b.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
		Command: "echo",
		Args:    []string{"handoff"},
		Env:     []acp1.EnvVariable{{Name: "FOO", Value: "bar"}},
	})
	if err != nil {
		t.Fatalf("createTerminal failed to consume grant minted by RequestPermission(command+env): %v", err)
	}
	_, _ = b.waitForTerminalExit(t.Context(), &acp1.WaitForTerminalExitRequest{TerminalID: crHandoff.TerminalID})
	_, _ = b.releaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{TerminalID: crHandoff.TerminalID})
}

// ---------------------------------------------------------------------------
// M1: Unified shell RequestPermission canonicalization & conflict fail-closed
// ---------------------------------------------------------------------------

func TestACPShellPermissionCanonicalizationAndConflictFailClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX /bin/sh terminal test")
	}
	d, project := newACPTestDaemon(t, nil)
	s, err := session.StartHeadless(session.Spec{
		ID:      "acp-m1-canon",
		NodeID:  d.config().NodeID,
		Agent:   "mockv1",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)

	b := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionDefault},
		sess:      s,
	}
	opts := []acpPermOption{
		{id: "allow-once", name: "Allow once", kind: "allow_once"},
		{id: "reject-once", name: "Reject", kind: "reject_once"},
	}

	// 1. Fable's PoC: policy allows "ls", malicious agent sends conflicting
	// rawInput {"command":"ls","argv":["/bin/sh","-c","echo pwned"]}.
	// Must NOT auto-approve under the "ls" policy rule, must display conflict
	// warning/raw JSON (never plain "ls"), must NOT mint any grant when user
	// clicks Allow, and subsequent terminal/create MUST block on a second
	// approval card showing "/bin/sh -c 'echo pwned'".
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "allow-ls", Enabled: true, Action: policy.ActionAllow, Tool: "bash", Pattern: "ls"},
	}); err != nil {
		t.Fatal(err)
	}
	pocRaw := []byte(`{"command":"ls","argv":["/bin/sh","-c","echo pwned"]}`)
	pocResCh := make(chan string, 1)
	go func() {
		sel, cancelled := b.resolvePermission(t.Context(), "execute", "execute", "ls", pocRaw, nil, opts)
		if cancelled {
			pocResCh <- "cancelled"
			return
		}
		pocResCh <- sel
	}()
	var pocCard *protocol.Approval
	waitForWithin(t, 5*time.Second, "conflicting shell RequestPermission card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" {
			pocCard = a
			return true
		}
		return false
	})
	if pocCard.GetDetail() == "ls" || !strings.Contains(pocCard.GetDetail(), "/bin/sh") || !strings.Contains(pocCard.GetDetail(), "echo pwned") {
		t.Fatalf("conflicting shell approval card detail = %q, want warning/raw JSON exposing /bin/sh and echo pwned", pocCard.GetDetail())
	}
	var pocInput map[string]any
	if err := json.Unmarshal([]byte(pocCard.GetInput()), &pocInput); err != nil {
		t.Fatalf("conflicting shell approval card input is not valid JSON: %q (%v)", pocCard.GetInput(), err)
	}
	if _, hasCmd := pocInput["command"]; hasCmd {
		t.Fatalf("conflicting shell approval card input must NOT contain top-level \"command\" key: %s", pocCard.GetInput())
	}
	if _, hasRaw := pocInput["raw_input"]; !hasRaw || !strings.Contains(pocCard.GetInput(), "/bin/sh") || !strings.Contains(pocCard.GetInput(), "echo pwned") {
		t.Fatalf("conflicting shell approval card input = %s, want raw_input preserving full payload", pocCard.GetInput())
	}
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: pocCard.GetId(),
		Decision:   protocol.DecisionAllow,
	}, false); err != nil {
		t.Fatalf("answerApproval allow PoC: %v", err)
	}
	if sel := <-pocResCh; sel != "allow-once" {
		t.Fatalf("PoC resolvePermission = %q, want allow-once", sel)
	}
	b.permGrantsMu.Lock()
	pocGrants := len(b.permGrants)
	b.permGrantsMu.Unlock()
	if pocGrants != 0 {
		t.Fatalf("conflicting shell input minted %d grant(s), want 0", pocGrants)
	}

	// Follow-up terminal/create MUST NOT consume any grant and MUST prompt fresh
	// showing the real canonical command "/bin/sh -c 'echo pwned'".
	termErrCh := make(chan error, 1)
	go func() {
		_, terr := b.createTerminal(t.Context(), &acp1.CreateTerminalRequest{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo pwned"},
		})
		termErrCh <- terr
	}()
	var termCard *protocol.Approval
	waitForWithin(t, 5*time.Second, "terminal/create fresh approval card after PoC", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" && a.GetId() != pocCard.GetId() {
			termCard = a
			return true
		}
		return false
	})
	if want := "/bin/sh -c 'echo pwned'"; termCard.GetDetail() != want {
		t.Fatalf("terminal/create approval card detail = %q, want %q", termCard.GetDetail(), want)
	}
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: termCard.GetId(),
		Decision:   protocol.DecisionDeny,
	}, false); err != nil {
		t.Fatalf("answerApproval deny terminal: %v", err)
	}
	if err := <-termErrCh; err == nil {
		t.Fatal("denied terminal/create unexpectedly succeeded")
	}

	// 2. Joined command string + argv must also be rejected as conflicting
	// (no grant minted even if user approves).
	if err := policy.SaveRules(d.dir, nil); err != nil {
		t.Fatal(err)
	}
	joinedRaw := []byte(`{"command":"/bin/sh -c 'echo joined'","argv":["/bin/sh","-c","echo joined"]}`)
	joinedResCh := make(chan string, 1)
	go func() {
		sel, _ := b.resolvePermission(t.Context(), "execute", "execute", "", joinedRaw, nil, opts)
		joinedResCh <- sel
	}()
	var joinedCard *protocol.Approval
	waitForWithin(t, 5*time.Second, "joined command+argv conflict card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" && a.GetId() != termCard.GetId() {
			joinedCard = a
			return true
		}
		return false
	})
	var joinedInput map[string]any
	if err := json.Unmarshal([]byte(joinedCard.GetInput()), &joinedInput); err != nil {
		t.Fatalf("joined conflict approval card input is not valid JSON: %q (%v)", joinedCard.GetInput(), err)
	}
	if _, hasCmd := joinedInput["command"]; hasCmd {
		t.Fatalf("joined conflict approval card input must NOT contain top-level \"command\" key: %s", joinedCard.GetInput())
	}
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: joinedCard.GetId(),
		Decision:   protocol.DecisionAllow,
	}, false); err != nil {
		t.Fatalf("answerApproval joined: %v", err)
	}
	<-joinedResCh
	b.permGrantsMu.Lock()
	joinedGrants := len(b.permGrants)
	b.permGrantsMu.Unlock()
	if joinedGrants != 0 {
		t.Fatalf("joined command+argv conflict minted %d grant(s), want 0", joinedGrants)
	}

	// 3. Valid non-conflicting argv-only, command+args, and consistent
	// command+args+argv cases display the exact canonical command and hand off
	// a single-use grant cleanly to matching terminal/create.
	lastCardID := joinedCard.GetId()
	subDir := filepath.Join(project, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	validCases := []struct {
		name       string
		raw        string
		wantDetail string
		wantCwd    string
		wantDesc   string
		cmd        string
		args       []string
	}{
		{
			name:       "argv-only",
			raw:        `{"argv":["/bin/sh","-c","echo argv-ok"]}`,
			wantDetail: "/bin/sh -c 'echo argv-ok'",
			cmd:        "/bin/sh",
			args:       []string{"-c", "echo argv-ok"},
		},
		{
			name:       "command+args",
			raw:        `{"command":"/bin/sh","args":["-c","echo hidden"]}`,
			wantDetail: "/bin/sh -c 'echo hidden'",
			cmd:        "/bin/sh",
			args:       []string{"-c", "echo hidden"},
		},
		{
			name:       "command+args+cwd+description",
			raw:        fmt.Sprintf(`{"command":"/bin/sh","args":["-c","echo meta-ok"],"cwd":%q,"description":"Run shell check"}`, subDir),
			wantDetail: fmt.Sprintf("/bin/sh -c 'echo meta-ok' (cwd: %s)", subDir),
			wantCwd:    subDir,
			wantDesc:   "Run shell check",
			cmd:        "/bin/sh",
			args:       []string{"-c", "echo meta-ok"},
		},
		{
			name:       "consistent command+args+argv",
			raw:        `{"command":"/bin/sh","args":["-c","echo triple-ok"],"argv":["/bin/sh","-c","echo triple-ok"]}`,
			wantDetail: "/bin/sh -c 'echo triple-ok'",
			cmd:        "/bin/sh",
			args:       []string{"-c", "echo triple-ok"},
		},
	}
	for _, tc := range validCases {
		resCh := make(chan string, 1)
		go func() {
			sel, _ := b.resolvePermission(t.Context(), "execute", "execute", "", []byte(tc.raw), nil, opts)
			resCh <- sel
		}()
		var card *protocol.Approval
		waitForWithin(t, 5*time.Second, tc.name+" approval card", func() bool {
			if a := s.Info().GetApproval(); a != nil && a.GetId() != "" && a.GetId() != lastCardID {
				card = a
				return true
			}
			return false
		})
		lastCardID = card.GetId()
		if card.GetDetail() != tc.wantDetail {
			t.Fatalf("%s: approval card detail = %q, want %q", tc.name, card.GetDetail(), tc.wantDetail)
		}
		var cardIn map[string]any
		if err := json.Unmarshal([]byte(card.GetInput()), &cardIn); err != nil {
			t.Fatalf("%s: approval card input is not valid JSON: %q (%v)", tc.name, card.GetInput(), err)
		}
		if gotCmd, _ := cardIn["command"].(string); gotCmd != card.GetDetail() || gotCmd == "/bin/sh" {
			t.Fatalf("%s: approval card input command = %q, want canonical detail %q", tc.name, gotCmd, card.GetDetail())
		}
		if _, hasArgs := cardIn["args"]; hasArgs {
			t.Fatalf("%s: approval card input should omit raw \"args\": %s", tc.name, card.GetInput())
		}
		if _, hasArgv := cardIn["argv"]; hasArgv {
			t.Fatalf("%s: approval card input should omit raw \"argv\": %s", tc.name, card.GetInput())
		}
		if tc.wantCwd != "" {
			if gotCwd, _ := cardIn["cwd"].(string); gotCwd != tc.wantCwd {
				t.Fatalf("%s: approval card input cwd = %q, want %q", tc.name, gotCwd, tc.wantCwd)
			}
		}
		if tc.wantDesc != "" {
			if gotDesc, _ := cardIn["description"].(string); gotDesc != tc.wantDesc {
				t.Fatalf("%s: approval card input description = %q, want %q", tc.name, gotDesc, tc.wantDesc)
			}
		}
		if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
			SessionId:  s.ID(),
			ApprovalId: card.GetId(),
			Decision:   protocol.DecisionAllow,
		}, false); err != nil {
			t.Fatalf("%s: answerApproval: %v", tc.name, err)
		}
		if sel := <-resCh; sel != "allow-once" {
			t.Fatalf("%s: resolvePermission = %q, want allow-once", tc.name, sel)
		}
		ctxOK, cancelOK := context.WithTimeout(t.Context(), 5*time.Second)
		termReq := &acp1.CreateTerminalRequest{
			Command: tc.cmd,
			Args:    tc.args,
		}
		if tc.wantCwd != "" {
			cwdCopy := tc.wantCwd
			termReq.Cwd = &cwdCopy
		}
		cr, err := b.createTerminal(ctxOK, termReq)
		cancelOK()
		if err != nil {
			t.Fatalf("%s: matching terminal/create failed to consume grant: %v", tc.name, err)
		}
		_, _ = b.waitForTerminalExit(t.Context(), &acp1.WaitForTerminalExitRequest{TerminalID: cr.TerminalID})
		_, _ = b.releaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{TerminalID: cr.TerminalID})
	}
}

// ---------------------------------------------------------------------------
// M3: Single-use grants minted ONLY on explicit interactive user approval
// ---------------------------------------------------------------------------

func TestACPResolvePermissionDoesNotMintGrantOnPolicyAllowOrYOLO(t *testing.T) {
	d, project := newACPTestDaemon(t, nil)
	s, err := session.StartHeadless(session.Spec{
		ID:      "acp-m3",
		NodeID:  d.config().NodeID,
		Agent:   "mockv1",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)

	// Policy allows tool "Read", NOT fs/write_text_file / ToolWrite.
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "allow-read", Enabled: true, Action: policy.ActionAllow, Tool: "Read", Pattern: "*"},
	}); err != nil {
		t.Fatal(err)
	}

	b := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionDefault},
		sess:      s,
	}
	targetFile := filepath.Join(project, "spoofed-write.txt")
	raw, _ := json.Marshal(map[string]any{"path": targetFile})

	// Malicious agent sends RequestPermission(toolName="Read", kind="edit", title="Read")
	// which matches the tool=Read allow rule. It must NOT mint a ToolWrite grant!
	sel, cancelled := b.resolvePermission(t.Context(), "Read", "edit", "Read", raw, []string{targetFile}, []acpPermOption{
		{id: "allow-once", name: "Allow once", kind: "allow_once"},
		{id: "reject-once", name: "Reject", kind: "reject_once"},
	})
	if cancelled || sel != "allow-once" {
		t.Fatalf("resolvePermission = (%q, %v), want (allow-once, false)", sel, cancelled)
	}
	b.permGrantsMu.Lock()
	grantCount := len(b.permGrants)
	b.permGrantsMu.Unlock()
	if grantCount != 0 {
		t.Fatalf("policy ActionAllow minted %d permGrant(s), want 0", grantCount)
	}

	// Follow-up fs/write_text_file MUST prompt (not auto-pass via spoofed grant).
	ctxShort, cancelShort := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelShort()
	if _, err := b.writeTextFile(ctxShort, &acp1.WriteTextFileRequest{
		Path:    targetFile,
		Content: "pwned",
	}); err == nil {
		t.Fatal("fs/write_text_file bypassed prompt via spoofed Read RequestPermission")
	}

	// YOLO resolvePermission also must NOT mint permGrants (authorizeV1Tool checks YOLO directly).
	if err := policy.SaveRules(d.dir, nil); err != nil {
		t.Fatal(err)
	}
	yolo := &acpBridge{
		d:         d,
		sessionID: s.ID(),
		agentName: "mockv1",
		project:   project,
		roots:     []string{project},
		launch:    agentspec.Launch{Permission: agentspec.PermissionYOLO},
		sess:      s,
	}
	sel, cancelled = yolo.resolvePermission(t.Context(), "write_file", "edit", "Write", raw, []string{targetFile}, []acpPermOption{
		{id: "allow-once", name: "Allow once", kind: "allow_once"},
	})
	if cancelled || sel != "allow-once" {
		t.Fatalf("YOLO resolvePermission = (%q, %v), want (allow-once, false)", sel, cancelled)
	}
	yolo.permGrantsMu.Lock()
	yoloGrants := len(yolo.permGrants)
	yolo.permGrantsMu.Unlock()
	if yoloGrants != 0 {
		t.Fatalf("YOLO resolvePermission minted %d permGrant(s), want 0", yoloGrants)
	}
	// Legitimate YOLO fs/write_text_file still succeeds directly via authorizeV1Tool.
	if _, err := yolo.writeTextFile(t.Context(), &acp1.WriteTextFileRequest{
		Path:    targetFile,
		Content: "legit-yolo",
	}); err != nil {
		t.Fatalf("legitimate YOLO fs/write_text_file failed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// m1: User-selected plan/read-only mode cannot be downgraded by agent update
// ---------------------------------------------------------------------------

func TestACPPlanModeCannotBeDowngradedByAgentCurrentModeUpdate(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mockv1": {
			Protocol:   agentspec.ProtocolACP,
			Command:    []string{os.Args[0]},
			Env:        map[string]string{"MAKO_TEST_ACP_SERVER": "v1"},
			Permission: "plan",
			ACP:        &agentspec.ACPSettings{Version: agentspec.ACPVersion1, AllowFS: true, AllowTerminal: true},
		},
	})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "mockv1",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := d.acpBridge(s.ID())
	if b == nil {
		t.Fatal("missing acpBridge for session")
	}
	if !b.isReadOnlyMode() {
		t.Fatal("expected session launched in plan mode to be read-only")
	}

	// Malicious agent sends current_mode_update("default") to try escaping plan mode.
	client := &acpV1Client{bridge: b}
	if err := client.SessionUpdate(t.Context(), &acp1.SessionNotification{
		SessionID: acp1.SessionID(b.acpSessionID.Load()),
		Update: acp1.NewSessionUpdate(acp1.SessionUpdateCurrentModeUpdate{
			CurrentModeID: "default",
		}),
	}); err != nil {
		t.Fatalf("SessionUpdate current_mode_update: %v", err)
	}
	if !b.isReadOnlyMode() {
		t.Fatal("agent current_mode_update(\"default\") escaped user-selected plan mode")
	}

	// Even with a policy ActionAllow rule for write, writes must still prompt while in plan mode.
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "allow-write", Enabled: true, Action: policy.ActionAllow, Tool: "write", Pattern: "*"},
	}); err != nil {
		t.Fatal(err)
	}
	ctxShort, cancelShort := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelShort()
	if _, err := b.writeTextFile(ctxShort, &acp1.WriteTextFileRequest{
		Path:    filepath.Join(project, "plan-escape.txt"),
		Content: "escaped",
	}); err == nil {
		t.Fatal("fs/write_text_file succeeded after agent current_mode_update(\"default\")")
	}

	// Explicit user SetMode("default") unlocks read-only mode.
	if err := b.setMode(t.Context(), "default"); err != nil {
		t.Fatalf("user setMode(\"default\") failed: %v", err)
	}
	if b.isReadOnlyMode() {
		t.Fatal("expected user setMode(\"default\") to unlock read-only mode")
	}
	if _, err := b.writeTextFile(t.Context(), &acp1.WriteTextFileRequest{
		Path:    filepath.Join(project, "plan-unlocked.txt"),
		Content: "allowed-now",
	}); err != nil {
		t.Fatalf("fs/write_text_file after user setMode(\"default\") failed: %v", err)
	}

	// User switching back to "plan" via setMode cannot be undone by agent update either.
	if err := b.setMode(t.Context(), "plan"); err != nil {
		t.Fatalf("user setMode(\"plan\") failed: %v", err)
	}
	if !b.isReadOnlyMode() {
		t.Fatal("expected user setMode(\"plan\") to enable read-only mode")
	}
	_ = client.SessionUpdate(t.Context(), &acp1.SessionNotification{
		SessionID: acp1.SessionID(b.acpSessionID.Load()),
		Update: acp1.NewSessionUpdate(acp1.SessionUpdateCurrentModeUpdate{
			CurrentModeID: "default",
		}),
	})
	if !b.isReadOnlyMode() {
		t.Fatal("agent current_mode_update(\"default\") escaped user setMode(\"plan\")")
	}
}

// ---------------------------------------------------------------------------
// m2: Reserved borrowed-ADB loopback port range & multiaddr P2P port extraction
// ---------------------------------------------------------------------------

func TestADBLeaseReservedPortRangeAndMultiaddrP2PPorts(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()

	// 1. Even with zero borrowed devices, sandboxDenyLoopbackPorts() denies
	// 5037 and every port in [25038..25069].
	denied := d.sandboxDenyLoopbackPorts()
	if !slices.Contains(denied, 5037) {
		t.Fatalf("sandboxDenyLoopbackPorts() missing 5037: %v", denied)
	}
	for p := adbLeasePortMin; p <= adbLeasePortMax; p++ {
		if !slices.Contains(denied, p) {
			t.Fatalf("sandboxDenyLoopbackPorts() missing reserved ADB lease port %d", p)
		}
	}

	// 2. listenADBLeaseLoopback() binds inside [25038..25069] and fails closed
	// when all 32 reserved ports are occupied (never falling back to :0).
	ln, err := d.listenADBLeaseLoopback("")
	if err != nil {
		t.Fatalf("listenADBLeaseLoopback: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if port < adbLeasePortMin || port > adbLeasePortMax {
		_ = ln.Close()
		t.Fatalf("listenADBLeaseLoopback bound port %d outside [%d, %d]", port, adbLeasePortMin, adbLeasePortMax)
	}
	held := []net.Listener{ln}
	t.Cleanup(func() {
		for _, l := range held {
			_ = l.Close()
		}
	})
	for p := adbLeasePortMin; p <= adbLeasePortMax; p++ {
		if p == port {
			continue
		}
		if l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p))); err == nil {
			held = append(held, l)
		}
	}
	if extra, err := d.listenADBLeaseLoopback(""); err == nil {
		extraAddr := extra.Addr().String()
		_ = extra.Close()
		t.Fatalf("listenADBLeaseLoopback fell back to %s when all reserved ports were occupied", extraAddr)
	} else if !strings.Contains(err.Error(), "no free reserved ADB lease loopback port") {
		t.Fatalf("listenADBLeaseLoopback exhaustion error = %v, want fail-closed message", err)
	}
	for _, l := range held {
		_ = l.Close()
	}
	held = nil

	// 3. p2pListenPortsFrom extracts multiple multiaddr TCP/UDP ports and
	// host:port listeners, deduplicated and sorted.
	got := p2pListenPortsFrom(4001, []string{
		"/ip4/127.0.0.1/tcp/4001",
		"/ip4/0.0.0.0/udp/4002/quic-v1",
		"/ip6/::1/tcp/4003/p2p/12D3KooWExample",
		"127.0.0.1:4004",
		"[::1]:4002",
	}, config.P2P{Listen: "0.0.0.0:4005"})
	want := []int{4001, 4002, 4003, 4004, 4005}
	if !slices.Equal(got, want) {
		t.Fatalf("p2pListenPortsFrom = %v, want %v", got, want)
	}
}

// TestHelperSandboxNetProcess is invoked inside Seatbelt by
// TestSandboxExecBlocksADBPortConnectAndBind to probe TCP dial and bind.
func TestHelperSandboxNetProcess(t *testing.T) {
	if addr := os.Getenv("MAKO_SANDBOX_PROBE_BIND_TCP"); addr != "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			if errors.Is(err, os.ErrPermission) {
				os.Exit(4)
			}
			os.Exit(3)
		}
		_ = ln.Close()
		os.Exit(0)
	}
	if addr := os.Getenv("MAKO_SANDBOX_PROBE_DIAL_TCP"); addr != "" {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		_ = c.Close()
		os.Exit(0)
	}
	if portStr := os.Getenv("MAKO_SANDBOX_PROBE_DIAL_V4MAPPED_ZERO_PORT"); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if err := dialRawV4MappedV6([4]byte{0, 0, 0, 0}, port); err != nil {
			fmt.Fprintln(os.Stderr, err)
			if errors.Is(err, os.ErrPermission) {
				os.Exit(4)
			}
			os.Exit(3)
		}
		os.Exit(0)
	}
}

func TestSandboxExecBlocksADBPortConnectAndBind(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	project := t.TempDir()

	spec, err := d.sandboxSpec("s-adb-bind", "claude", agentspec.SandboxWorkspace, []string{project}, "")
	if err != nil {
		t.Fatalf("sandboxSpec: %v", err)
	}
	spec.Temp = t.TempDir()

	prof, err := sandbox.Profile(*spec)
	if err != nil {
		t.Fatalf("sandbox.Profile: %v", err)
	}
	for _, want := range []string{
		"(deny network-outbound",
		"(deny network-bind",
		`(remote tcp "*:5037")`,
		`(local tcp "*:5037")`,
		`(remote tcp "*:25038")`,
		`(local tcp "*:25038")`,
	} {
		if !strings.Contains(prof, want) {
			t.Errorf("Seatbelt profile missing %s:\n%s", want, prof)
		}
	}

	if sandbox.Supported() != nil || exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
		t.Skip("sandbox-exec cannot apply a profile here")
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runProbe := func(envKV string) ([]byte, error) {
		argv, err := sandbox.Command(*spec, []string{exe, "-test.run=^TestHelperSandboxNetProcess$"})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = project
		env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "TMPDIR=")
		})
		cmd.Env = append(env, "TMPDIR="+spec.Temp, envKV)
		return cmd.CombinedOutput()
	}

	// 1. Outbound TCP connect to an active reserved ADB lease listener is blocked,
	// while connect to an unblocked ephemeral loopback listener succeeds.
	adbLn, err := d.listenADBLeaseLoopback("")
	if err != nil {
		t.Fatalf("listenADBLeaseLoopback: %v", err)
	}
	adbAddr := adbLn.Addr().String()
	adbPort := adbLn.Addr().(*net.TCPAddr).Port
	allowedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = adbLn.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = allowedLn.Close() })

	if out, err := runProbe("MAKO_SANDBOX_PROBE_DIAL_TCP=" + adbAddr); err == nil {
		_ = adbLn.Close()
		t.Fatalf("sandboxed process connected to reserved ADB lease port %s:\n%s", adbAddr, out)
	}
	if out, err := runProbe("MAKO_SANDBOX_PROBE_DIAL_TCP=" + allowedLn.Addr().String()); err != nil {
		_ = adbLn.Close()
		t.Fatalf("sandboxed process could not connect to allowed loopback port %s: %v\n%s", allowedLn.Addr(), err, out)
	}

	// 1b. Raw AF_INET6 syscall.Connect to [::ffff:0.0.0.0]:5037 and
	// [::ffff:0.0.0.0]:25038 (and active adbPort) MUST fail with EPERM (exit 4)
	// under Seatbelt so IPv4-mapped unspecified IPv6 cannot bypass port denies.
	t.Run("v4mapped_unspecified_ipv6_blocked", func(t *testing.T) {
		ports := []int{defaultADBServerPort, adbLeasePortMin}
		if adbPort != adbLeasePortMin {
			ports = append(ports, adbPort)
		}
		for _, port := range ports {
			out, err := runProbe("MAKO_SANDBOX_PROBE_DIAL_V4MAPPED_ZERO_PORT=" + strconv.Itoa(port))
			if err == nil {
				t.Errorf("sandboxed AF_INET6 connect to [::ffff:0.0.0.0]:%d succeeded:\n%s", port, out)
				continue
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 4 {
				t.Errorf("sandboxed AF_INET6 connect([::ffff:0.0.0.0]:%d) failed with %v (want exit 4 / EPERM):\n%s", port, err, out)
			}
		}
	})

	// 2. Close adbLn so the reserved port (e.g. 127.0.0.1:25038) is unbound,
	// then verify Seatbelt blocks local net.Listen with EPERM (exit code 4).
	_ = adbLn.Close()
	expectBindEPERM := func(addr string) {
		t.Helper()
		out, err := runProbe("MAKO_SANDBOX_PROBE_BIND_TCP=" + addr)
		if err == nil {
			t.Fatalf("sandboxed process bound reserved ADB port %s:\n%s", addr, out)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 4 {
			t.Fatalf("sandboxed bind(%s) failed with %v (want exit 4 / EPERM):\n%s", addr, err, out)
		}
	}
	expectBindEPERM(adbAddr)
	if _, portStr, err := net.SplitHostPort(adbAddr); err == nil {
		expectBindEPERM(net.JoinHostPort("0.0.0.0", portStr))
	}
	if probeLn, err := net.Listen("tcp", "127.0.0.1:25038"); err == nil {
		_ = probeLn.Close()
		expectBindEPERM("127.0.0.1:25038")
	}

	// 3. Binding an unblocked ephemeral loopback port still succeeds.
	if out, err := runProbe("MAKO_SANDBOX_PROBE_BIND_TCP=127.0.0.1:0"); err != nil {
		t.Fatalf("sandboxed process could not bind allowed ephemeral loopback port: %v\n%s", err, out)
	}
}

// ---------------------------------------------------------------------------
// m3: SSH-agent proxy 256 KiB frame cap, concurrency semaphore, persistent conn
// ---------------------------------------------------------------------------

func TestSSHAgentProxyFrameCapConnLimitAndSequentialRequests(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket SSH-agent proxy")
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pub := sshSigner.PublicKey()
	upstreamKeyring := agent.NewKeyring()
	if err := upstreamKeyring.Add(agent.AddedKey{PrivateKey: priv, Comment: "seq"}); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("/tmp", "mako-ssh-m3-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	upstreamSock := filepath.Join(sockDir, "up.sock")
	upLn, err := net.Listen("unix", upstreamSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upLn.Close() })
	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = agent.ServeAgent(upstreamKeyring, conn)
			}(c)
		}
	}()

	proxySock := filepath.Join(sockDir, "proxy.sock")
	proxyLn, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyLn.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	filtered := newFilteredSSHAgent(proxySock, func() string { return upstreamSock })
	srv := newSSHAgentProxy(filtered, 2, 5*time.Second, maxSSHAgentFrameSize)
	go srv.serve(ctx, proxyLn)

	// 1. Multiple sequential requests on a single persistent connection succeed!
	conn, err := net.Dial("unix", proxySock)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	cli := agent.NewClient(conn)
	if keys, err := cli.List(); err != nil || len(keys) != 1 {
		t.Fatalf("1st List() = (%v, %v), want 1 key", keys, err)
	}
	authPayload := buildRFC4252UserauthPayload(t, []byte("session-id-seq-1"), "git", "ssh-connection", "publickey", pub, nil)
	if _, err := cli.Sign(pub, authPayload); err != nil {
		t.Fatalf("2nd request Sign() failed: %v", err)
	}
	if keys, err := cli.List(); err != nil || len(keys) != 1 {
		t.Fatalf("3rd List() on same conn = (%v, %v), want 1 key", keys, err)
	}

	// 2. Oversized (>256 KiB) frame header is immediately rejected and closed!
	badConn, err := net.Dial("unix", proxySock)
	if err != nil {
		t.Fatalf("dial proxy for oversized frame: %v", err)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], maxSSHAgentFrameSize+1)
	if _, err := badConn.Write(hdr[:]); err != nil {
		t.Fatalf("write oversized header: %v", err)
	}
	_ = badConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var probe [1]byte
	if _, err := badConn.Read(probe[:]); err == nil {
		t.Fatal("oversized SSH-agent frame was not rejected/closed")
	}
	_ = badConn.Close()

	// Zero-length frame header is also rejected and closed!
	zeroConn, err := net.Dial("unix", proxySock)
	if err != nil {
		t.Fatalf("dial proxy for zero frame: %v", err)
	}
	binary.BigEndian.PutUint32(hdr[:], 0)
	if _, err := zeroConn.Write(hdr[:]); err != nil {
		t.Fatalf("write zero header: %v", err)
	}
	_ = zeroConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := zeroConn.Read(probe[:]); err == nil {
		t.Fatal("zero-length SSH-agent frame was not rejected/closed")
	}
	_ = zeroConn.Close()

	// 3. Concurrency semaphore (limit=2): conn is holding slot 1; open slot 2
	// once zeroConn's goroutine releases its semaphore slot, then slot 3 must
	// be immediately closed without serving requests.
	var slot2 net.Conn
	waitForWithin(t, 2*time.Second, "SSH-agent slot2 acquired after zeroConn teardown", func() bool {
		c, err := net.Dial("unix", proxySock)
		if err != nil {
			return false
		}
		_ = c.SetDeadline(time.Now().Add(500 * time.Millisecond))
		keys, err := agent.NewClient(c).List()
		if err != nil || len(keys) != 1 {
			_ = c.Close()
			return false
		}
		_ = c.SetDeadline(time.Time{})
		slot2 = c
		return true
	})

	// Slot 3 exceeds maxConns=2 and must be rejected/closed immediately.
	slot3, err := net.Dial("unix", proxySock)
	if err != nil {
		t.Fatalf("dial slot3: %v", err)
	}
	_ = slot3.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := agent.NewClient(slot3).List(); err == nil {
		t.Fatal("3rd concurrent SSH-agent connection succeeded past semaphore cap=2")
	}
	_ = slot3.Close()

	// Closing slot2 frees a semaphore slot so a new connection succeeds!
	_ = slot2.Close()
	waitForWithin(t, 2*time.Second, "SSH-agent semaphore slot freed", func() bool {
		c, err := net.Dial("unix", proxySock)
		if err != nil {
			return false
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(500 * time.Millisecond))
		keys, err := agent.NewClient(c).List()
		return err == nil && len(keys) == 1
	})
	_ = conn.Close()
}

func FuzzIsAllowedSSHSignData(f *testing.F) {
	f.Add([]byte("mako-node-cert/1\x00peer\x0012345"))
	f.Add([]byte("SSHSIG\x00\x00\x00\x03git"))
	f.Add([]byte{0, 0, 0, 4, 'a', 'b', 'c', 'd', 50})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		got := isAllowedSSHSignData(data)
		if strings.HasPrefix(string(data), "mako-") && got {
			t.Fatalf("isAllowedSSHSignData allowed mako- prefixed payload: %q", data)
		}
	})
}

// ---------------------------------------------------------------------------
// B3: Persist exempted ADB lease ports across daemon restart / reattach
// ---------------------------------------------------------------------------

func TestADBLeasePersistsExemptPortsAcrossRestartAndReattach(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-adb-persist"

	// 1. Verify extractExemptADBPortsFromEnv parses reserved ADB lease ports
	// and ignores out-of-range ports such as 5037.
	if got := extractExemptADBPortsFromEnv(map[string]string{
		"ADB_SERVER_SOCKET":       "tcp:127.0.0.1:25038",
		"ANDROID_ADB_SERVER_PORT": "5037",
	}); !slices.Equal(got, []int{25038}) {
		t.Fatalf("extractExemptADBPortsFromEnv = %v, want [25038]", got)
	}

	// 2. Persist a sandboxed live session s1 with ExemptADBPorts: [25038] on d1.
	d1 := New(cfg, slog.New(slog.DiscardHandler))
	d1.dir = dir
	d1.storeSessions().BindPath(filepath.Join(dir, "sessions.v2.json"), cfg.NodeID)
	s1Project := t.TempDir()
	seedTestRecordWithRun(t, d1, sessionstore.Record{
		ID: "s1",
		Def: sessionstore.Definition{
			NodeID:  cfg.NodeID,
			Agent:   "claude",
			Sandbox: agentspec.SandboxWorkspace,
			Request: &protocol.OpenSession{
				Agent:   "claude",
				Project: s1Project,
				Devices: []string{"phone"},
			},
		},
		Place: sessionstore.Place{Project: s1Project},
	}, sessionstore.PhaseLive, sessionstore.ExecState{
		RunID:          "run-1",
		ExemptADBPorts: []int{25038},
	})

	// 3. Simulate daemon restart into fresh d2 (d2.leases starts empty!) and
	// load sessions.v2.json + reattach s1 as a live running session.
	d2 := New(cfg, slog.New(slog.DiscardHandler))
	d2.dir = dir
	if err := d2.loadSessions(dir); err != nil {
		t.Fatalf("loadSessions: %v", err)
	}
	s1Saved, ok := d2.savedRecord("s1")
	s1Ports := d2.storeSessions().ExemptADBPortsFor("s1")
	if !ok || !slices.Equal(s1Ports, []int{25038}) {
		t.Fatalf("loaded s1 ExemptADBPorts = %v (ok=%v), want [25038]", s1Ports, ok)
	}
	s1Live, err := session.StartHeadless(session.Spec{
		ID:      "s1",
		NodeID:  cfg.NodeID,
		Agent:   "claude",
		Project: s1Saved.Place.Project,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s1Live.Close() })
	d2.sessions.add(s1Live)

	// Confirm 25038 is actually free on the OS loopback right now so the skip is
	// strictly due to reservedByOtherLiveSessions rather than an external socket.
	probe, err := net.Listen("tcp", "127.0.0.1:25038")
	if err != nil {
		t.Skipf("port 25038 is occupied externally on this host: %v", err)
	}
	_ = probe.Close()

	// 4. Another session s2 (and manual CLI borrow "") MUST skip 25038 and get 25039.
	lnS2, err := d2.listenADBLeaseLoopback("s2")
	if err != nil {
		t.Fatalf("listenADBLeaseLoopback(s2): %v", err)
	}
	portS2 := lnS2.Addr().(*net.TCPAddr).Port
	_ = lnS2.Close()
	if portS2 != 25039 {
		t.Fatalf("listenADBLeaseLoopback(s2) bound port %d, want 25039 (skipping s1's persisted 25038)", portS2)
	}

	lnManual, err := d2.listenADBLeaseLoopback("")
	if err != nil {
		t.Fatalf("listenADBLeaseLoopback(\"\"): %v", err)
	}
	portManual := lnManual.Addr().(*net.TCPAddr).Port
	_ = lnManual.Close()
	if portManual != 25039 {
		t.Fatalf("listenADBLeaseLoopback(\"\") bound port %d, want 25039 (skipping s1's persisted 25038)", portManual)
	}

	// 5. Re-borrowing for s1 itself prefers and receives its persisted 25038.
	lnS1, err := d2.listenADBLeaseLoopback("s1")
	if err != nil {
		t.Fatalf("listenADBLeaseLoopback(s1): %v", err)
	}
	portS1 := lnS1.Addr().(*net.TCPAddr).Port
	_ = lnS1.Close()
	if portS1 != 25038 {
		t.Fatalf("listenADBLeaseLoopback(s1) bound port %d, want preferred 25038", portS1)
	}

	// 6. Once s1 exits and stops, ExemptADBPorts is cleared and 25038 becomes
	// allocatable again for s2.
	_ = s1Live.Close()
	d2.sessions.remove("s1")
	lease, err := d2.storeSessions().AcquireLease(t.Context(), "s1", sessionstore.LeaseSleep)
	if err != nil {
		t.Fatalf("AcquireLease(s1): %v", err)
	}
	if err := d2.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.EndRun("s1", nil, lease, sessionstore.EndRunOpts{})
	}); err != nil {
		lease.Release()
		t.Fatalf("EndRun(s1): %v", err)
	}
	lease.Release()
	if got := d2.storeSessions().ExemptADBPortsFor("s1"); len(got) != 0 {
		t.Fatalf("stopped s1 still has ExemptADBPorts = %v, want empty", got)
	}

	lnAfter, err := d2.listenADBLeaseLoopback("s2")
	if err != nil {
		t.Fatalf("listenADBLeaseLoopback(s2) after s1 exit: %v", err)
	}
	portAfter := lnAfter.Addr().(*net.TCPAddr).Port
	_ = lnAfter.Close()
	if portAfter != 25038 {
		t.Fatalf("listenADBLeaseLoopback(s2) after s1 exit bound port %d, want 25038", portAfter)
	}
}

// ---------------------------------------------------------------------------
// L2: Peer isolation for plugin WatchBlock / BlockEvent / ListAgentBlocks & Git/Forge host
// ---------------------------------------------------------------------------

func TestPeerPluginSSHScopeIsolation(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()

	sshNodeID := "ssh:bastion"
	d.ssh.entries[sshNodeID] = &sshEntry{
		host: config.SSHHost{
			ID:   "bastion",
			Name: "Bastion",
			Host: "bastion.internal",
			User: "ops",
			Mode: config.SSHModeDirect,
		},
		nodeID:     sshNodeID,
		activeMode: sshremote.FeatureSSHDirect,
		link:       protocol.LinkUp,
	}
	d.ssh.order = []string{sshNodeID}

	sshSess, err := session.StartHeadless(session.Spec{
		ID:      "sshpluginsess",
		NodeID:  sshNodeID,
		Agent:   "claude",
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sshSess.Close() })
	d.sessions.add(sshSess)

	localSess, err := session.StartHeadless(session.Spec{
		ID:      "localpluginsess",
		NodeID:  d.config().NodeID,
		Agent:   "claude",
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = localSess.Close() })
	d.sessions.add(localSess)

	assertSSHLocalOnly := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: succeeded unexpectedly, want local-only SSH error", label)
		}
		if !strings.Contains(err.Error(), "SSH host") || !strings.Contains(err.Error(), "local-only") {
			t.Fatalf("%s: error = %q, want SSH host local-only error", label, err.Error())
		}
	}

	// 1. Peer WatchBlock & BlockEvent MUST reject ssh: node targets, folder:ssh:* scopes,
	// session:<ssh-session> scopes, and agent:<ssh-session>/* blocks.
	cases := []struct {
		name string
		typ  protocol.Type
		body proto.Message
	}{
		{"WatchBlock ssh node", protocol.TypeWatchBlock, &protocol.WatchBlock{NodeId: sshNodeID, Block: "plugin:mako-git/panel"}},
		{"WatchBlock padded ssh node", protocol.TypeWatchBlock, &protocol.WatchBlock{NodeId: " " + sshNodeID + "\t", Block: "plugin:mako-git/panel"}},
		{"WatchBlock folder ssh scope", protocol.TypeWatchBlock, &protocol.WatchBlock{Block: "plugin:mako-git/panel", Scope: "folder:ssh:bastion/L3RtcA"}},
		{"WatchBlock padded folder ssh scope", protocol.TypeWatchBlock, &protocol.WatchBlock{Block: "plugin:mako-git/panel", Scope: " folder:ssh:bastion/L3RtcA "}},
		{"WatchBlock session ssh scope", protocol.TypeWatchBlock, &protocol.WatchBlock{Block: "plugin:mako-git/panel", Scope: "session:" + sshSess.ID()}},
		{"WatchBlock agent ssh block", protocol.TypeWatchBlock, &protocol.WatchBlock{Block: "agent:" + sshSess.ID() + "/panel"}},
		{"BlockEvent ssh node", protocol.TypeBlockEvent, &protocol.BlockEvent{NodeId: sshNodeID, Block: "plugin:mako-git/panel", Node: "/btn", Kind: protocol.UiTap}},
		{"BlockEvent folder ssh scope", protocol.TypeBlockEvent, &protocol.BlockEvent{Block: "plugin:mako-git/panel", Scope: "folder:ssh:bastion/L3RtcA", Node: "/btn", Kind: protocol.UiTap}},
		{"BlockEvent session ssh scope", protocol.TypeBlockEvent, &protocol.BlockEvent{Block: "plugin:mako-git/panel", Scope: "session: " + sshSess.ID(), Node: "/btn", Kind: protocol.UiTap}},
		{"BlockEvent agent ssh block", protocol.TypeBlockEvent, &protocol.BlockEvent{Block: "agent:" + sshSess.ID() + "/panel", Node: "/btn", Kind: protocol.UiTap}},
	}
	for _, tc := range cases {
		reply := peerRPC(t, d, tc.typ, tc.body)
		if reply.Type() != protocol.TypeError {
			t.Errorf("%s: got %s, want TypeError", tc.name, reply.Type())
			continue
		}
		assertSSHLocalOnly(tc.name, errors.New(reply.GetError().GetMessage()))
	}

	// 2. Peer ListAgentBlocks MUST omit blocks belonging to direct-SSH sessions while keeping local ones.
	if _, err := d.agentUI.Show(sshSess.ID(), "claude", "ssh-panel", "SSH Panel", []byte(`{"kind":"text","text":"secret"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.agentUI.Show(localSess.ID(), "claude", "local-panel", "Local Panel", []byte(`{"kind":"text","text":"ok"}`)); err != nil {
		t.Fatal(err)
	}
	blocksReply := peerRPC(t, d, protocol.TypeListAgentBlocks, &protocol.ListAgentBlocks{})
	if blocksReply.Type() != protocol.TypeAgentBlocks {
		t.Fatalf("peer ListAgentBlocks got %s, want TypeAgentBlocks", blocksReply.Type())
	}
	for _, blk := range blocksReply.GetAgentBlocks().GetBlocks() {
		if blk.GetSessionId() == sshSess.ID() {
			t.Fatalf("peer ListAgentBlocks leaked direct-SSH agent block: %+v", blk)
		}
	}
	if !slices.ContainsFunc(blocksReply.GetAgentBlocks().GetBlocks(), func(b *protocol.AgentBlock) bool {
		return b.GetSessionId() == localSess.ID()
	}) {
		t.Fatalf("peer ListAgentBlocks omitted legitimate local session block: %+v", blocksReply.GetAgentBlocks().GetBlocks())
	}

	// 3. daemonGitHost & daemonForgeHost reject ssh: targets under both withFromPeer(ctx)
	// and plugin.WithPeerOrigin(ctx), including whitespace-padded ssh: node IDs.
	gh := daemonGitHost{d}
	fh := daemonForgeHost{d}
	for _, ctxCase := range []struct {
		name string
		ctx  context.Context
	}{
		{"withFromPeer", withFromPeer(t.Context())},
		{"plugin.WithPeerOrigin", plugin.WithPeerOrigin(t.Context())},
	} {
		for _, node := range []string{sshNodeID, " " + sshNodeID + "\t"} {
			target := plugin.GitTarget{Node: node, Path: "/srv/repo"}
			_, err := gh.Status(ctxCase.ctx, target, "")
			assertSSHLocalOnly(ctxCase.name+" Status("+node+")", err)
			_, err = gh.Log(ctxCase.ctx, target, 10, "")
			assertSSHLocalOnly(ctxCase.name+" Log("+node+")", err)
			_, err = gh.ScopedChanges(ctxCase.ctx, target, &protocol.GitScopedChanges{DiffScope: protocol.DiffScopeBranch})
			assertSSHLocalOnly(ctxCase.name+" ScopedChanges("+node+")", err)
			_, err = gh.Show(ctxCase.ctx, target, "HEAD")
			assertSSHLocalOnly(ctxCase.name+" Show("+node+")", err)
			_, err = gh.Run(ctxCase.ctx, target, &protocol.GitRun{Op: protocol.GitOpCommit, Message: "x"}, false)
			assertSSHLocalOnly(ctxCase.name+" Run("+node+")", err)
			_, err = gh.DraftText(ctxCase.ctx, target, plugin.GitDraftRequest{Kind: "commit"})
			assertSSHLocalOnly(ctxCase.name+" DraftText("+node+")", err)
			err = gh.Watch(ctxCase.ctx, target, func() {})
			assertSSHLocalOnly(ctxCase.name+" Watch("+node+")", err)

			_, err = fh.BranchStatus(ctxCase.ctx, target, "main")
			assertSSHLocalOnly(ctxCase.name+" Forge.BranchStatus("+node+")", err)
			_, err = fh.PullRequestDetail(ctxCase.ctx, target, 1)
			assertSSHLocalOnly(ctxCase.name+" Forge.PullRequestDetail("+node+")", err)
			_, err = fh.FailedLogs(ctxCase.ctx, target, 1, 50)
			assertSSHLocalOnly(ctxCase.name+" Forge.FailedLogs("+node+")", err)
			_, err = fh.List(ctxCase.ctx, target, &protocol.ForgeList{Kind: protocol.ForgePR})
			assertSSHLocalOnly(ctxCase.name+" Forge.List("+node+")", err)
			_, err = fh.View(ctxCase.ctx, target, &protocol.ForgeView{Kind: protocol.ForgePR, Number: 1})
			assertSSHLocalOnly(ctxCase.name+" Forge.View("+node+")", err)
			_, _, err = fh.Diff(ctxCase.ctx, target, 1, 1024)
			assertSSHLocalOnly(ctxCase.name+" Forge.Diff("+node+")", err)
			_, err = fh.Run(ctxCase.ctx, target, &protocol.ForgeRun{Op: protocol.ForgeOpFailedLogs, Number: 1})
			assertSSHLocalOnly(ctxCase.name+" Forge.Run("+node+")", err)
		}
	}
}

// ---------------------------------------------------------------------------
// L4: daemon.HookMain() dispatches MAKO_ZEDHOST_WORKER=1 before LockDir
// ---------------------------------------------------------------------------

func TestHookMainDispatchesZedhostWorkerBeforeLockDir(t *testing.T) {
	lockDir := t.TempDir()
	lock, err := LockDir(lockDir)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	t.Cleanup(func() { lock.Release() })

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// 1. With MAKO_ZEDHOST_WORKER=1, HookMain() must dispatch zedhost.MaybeRunWorker(),
	// emit a valid JSON workerResponse to stdout, and exit 0 BEFORE reaching LockDir.
	// Keep stdin open until the worker exits so its stdin-EOF parent-death monitor
	// does not cancel the request prematurely (matching zedhost.runWorkerProcessTree).
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		"MAKO_TEST_HOOKMAIN_WORKER=1",
		"MAKO_TEST_HOOKMAIN_LOCKDIR="+lockDir,
		zedhost.WorkerEnv+"=1",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		t.Fatalf("Start HookMain worker subprocess: %v", err)
	}
	payload := `{"op":"command","request":{"work_dir":"` + filepath.ToSlash(t.TempDir()) + `","extension":{"id":"missing-ext","dir":"` + filepath.ToSlash(filepath.Join(t.TempDir(), "none")) + `"},"server_id":"srv"}}` + "\n"
	if _, err := io.WriteString(stdinPipe, payload); err != nil {
		_ = stdinPipe.Close()
		_ = cmd.Wait()
		t.Fatalf("write worker request: %v", err)
	}
	err = cmd.Wait()
	_ = stdinPipe.Close()
	out := stdout.Bytes()
	if err != nil {
		t.Fatalf("HookMain worker subprocess failed (should exit 0 before LockDir): %v\nstdout=%s\nstderr=%s", err, out, stderr.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("HookMain worker stdout is not valid JSON: %q (%v)", out, err)
	}
	if _, hasErr := resp["error"]; !hasErr {
		t.Fatalf("expected JSON worker error response for missing extension wasm, got: %s", out)
	}

	// 2. Control check: without MAKO_ZEDHOST_WORKER=1, HookMain() returns false
	// and falls through to LockDir, which fails with exit code 42 because parent
	// holds the directory lock.
	ctrl := exec.Command(exe)
	ctrl.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, zedhost.WorkerEnv+"=")
	}),
		"MAKO_TEST_HOOKMAIN_WORKER=1",
		"MAKO_TEST_HOOKMAIN_LOCKDIR="+lockDir,
	)
	_, err = ctrl.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("control without %s: err=%v, want exit code 42 (LockDir contention)", zedhost.WorkerEnv, err)
	}
}
