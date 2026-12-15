package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/apicatalog"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func openTestDaemonStream(t *testing.T, d *Daemon, fromPeer bool) *transport.Stream {
	t.Helper()
	cConn, sConn := net.Pipe()
	t.Cleanup(func() {
		_ = cConn.Close()
		_ = sConn.Close()
	})
	go func() {
		_ = d.serveStream(t.Context(), transport.NewStream(sConn), fromPeer)
		_ = sConn.Close()
	}()
	s := transport.NewStream(cConn)
	if _, err := transport.Greet(s, &protocol.Hello{Name: "test-client", Version: "dev"}); err != nil {
		t.Fatalf("Greet: %v", err)
	}
	return s
}

func TestClientActionsRegistrationDisconnectAndOptInEnforcement(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	d := New(&config.Config{NodeID: "node-local", Name: "local"}, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()

	// 1. Peer streams cannot open WatchClientActions.
	peerStream := openTestDaemonStream(t, d, true)
	_, err := transport.Call[*protocol.ClientActionRegistered](peerStream, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{ClientId: "bad-peer"},
	})
	if err == nil {
		t.Fatal("expected peer WatchClientActions to be rejected")
	}

	// 2. Register a desktop client with remote_control_enabled=false (default opt-out).
	uiStream := openTestDaemonStream(t, d, false)
	reg, err := transport.Call[*protocol.ClientActionRegistered](uiStream, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "gui-main",
			ClientName:           "mako-gui",
			Kind:                 protocol.ClientKindDesktop,
			Hostname:             "macbook",
			Pid:                  4242,
			RemoteControlEnabled: false,
			ActiveSpace:          "work",
			ActiveSessionId:      "sess-1",
			Zoomed:               false,
		},
	})
	if err != nil {
		t.Fatalf("register WatchClientActions: %v", err)
	}
	if reg.GetClient().GetClientId() != "gui-main" || reg.GetClient().GetNodeId() != "node-local" {
		t.Fatalf("unexpected registered client: %+v", reg.GetClient())
	}

	var forwardedCount atomic.Int32
	uiDone := make(chan struct{})
	go func() {
		defer close(uiDone)
		for {
			env, err := uiStream.Recv()
			if err != nil {
				return
			}
			if env.Type() != protocol.TypeClientActionRequest {
				continue
			}
			forwardedCount.Add(1)
			req, _ := protocol.Body[*protocol.ClientActionRequest](env)
			replyInfo := &protocol.ConnectedClientInfo{
				ClientId:             "gui-main",
				ClientName:           "mako-gui",
				Kind:                 protocol.ClientKindDesktop,
				RemoteControlEnabled: true,
				ActiveSpace:          "work",
				ActiveSessionId:      "sess-1",
				Zoomed:               req.GetAction() == protocol.ClientActionZoomPane || req.GetAction() == protocol.ClientActionToggleZoom,
			}
			if req.GetAction() == protocol.ClientActionFocusSession && len(req.GetArgs()) == 1 {
				replyInfo.ActiveSessionId = req.GetArgs()[0]
			}
			if req.GetAction() == protocol.ClientActionSwitchSpace && len(req.GetArgs()) == 1 {
				replyInfo.ActiveSpace = req.GetArgs()[0]
			}
			_ = uiStream.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
				RequestId: req.GetRequestId(),
				Ok:        true,
				Message:   "applied " + req.GetAction(),
				Client:    replyInfo,
			})
		}
	}()

	// 3. ListConnectedClients shows the live client.
	cliStream := openTestDaemonStream(t, d, false)
	listed, err := transport.Call[*protocol.ConnectedClients](cliStream, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{})
	if err != nil {
		t.Fatalf("ListConnectedClients: %v", err)
	}
	if len(listed.GetClients()) != 1 || listed.GetClients()[0].GetClientId() != "gui-main" || listed.GetClients()[0].GetRemoteControlEnabled() {
		t.Fatalf("unexpected listed clients: %+v", listed.GetClients())
	}

	// 4. TriggerClientAction MUST immediately reject with remote_control_disabled without forwarding!
	_, err = transport.Call[*protocol.TriggerClientActionResult](cliStream, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Action: protocol.ClientActionZoomPane,
	})
	if !protocol.HasCode(err, protocol.CodeRemoteControlDisabled) {
		t.Fatalf("expected CodeRemoteControlDisabled, got %v", err)
	}
	if forwardedCount.Load() != 0 {
		t.Fatalf("daemon forwarded %d actions while remote_control_enabled=false!", forwardedCount.Load())
	}

	// 5. Client opts into remote control via live state update on its stream.
	if err := uiStream.Send(protocol.TypeWatchClientActions, "", &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "gui-main",
			ClientName:           "mako-gui",
			Kind:                 protocol.ClientKindDesktop,
			RemoteControlEnabled: true,
			ActiveSpace:          "work",
			ActiveSessionId:      "sess-1",
		},
	}); err != nil {
		t.Fatalf("update WatchClientActions: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		l, _ := transport.Call[*protocol.ConnectedClients](cliStream, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{})
		if len(l.GetClients()) == 1 && l.GetClients()[0].GetRemoteControlEnabled() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 6. Trigger supported actions (accepting both kebab-case and snake_case).
	for _, tc := range []struct {
		action string
		args   []string
		want   string
	}{
		{"focus-session", []string{"sess-99"}, protocol.ClientActionFocusSession},
		{"zoom_pane", nil, protocol.ClientActionZoomPane},
		{"unzoom_pane", nil, protocol.ClientActionUnzoomPane},
		{"toggle-zoom", nil, protocol.ClientActionToggleZoom},
		{"switch_space", []string{"personal"}, protocol.ClientActionSwitchSpace},
		{"open-settings", []string{"general"}, protocol.ClientActionOpenSettings},
		{"open_palette", nil, protocol.ClientActionOpenPalette},
		{"focus_window", nil, protocol.ClientActionFocusWindow},
	} {
		res, err := transport.Call[*protocol.TriggerClientActionResult](cliStream, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
			Action: tc.action,
			Args:   tc.args,
		})
		if err != nil {
			t.Fatalf("TriggerClientAction(%s): %v", tc.action, err)
		}
		if !res.GetOk() || res.GetAction() != tc.want {
			t.Fatalf("TriggerClientAction(%s) = %+v, want action %s", tc.action, res, tc.want)
		}
	}

	// Invalid action rejected cleanly with CodeInvalidClientAction.
	_, err = transport.Call[*protocol.TriggerClientActionResult](cliStream, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Action: "exec_shell",
	})
	if !protocol.HasCode(err, protocol.CodeInvalidClientAction) {
		t.Fatalf("expected CodeInvalidClientAction, got %v", err)
	}

	// 7. Disconnect removes the client automatically.
	_ = uiStream.Close()
	<-uiDone
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		l, _ := transport.Call[*protocol.ConnectedClients](cliStream, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{})
		if len(l.GetClients()) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("disconnected client remained in ListConnectedClients")
}

func TestClientActionsTargetMatchingAndFocusPreference(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	d := New(&config.Config{NodeID: "node-local", Name: "local"}, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()

	startClient := func(id, name string, focused bool) *transport.Stream {
		s := openTestDaemonStream(t, d, false)
		_, err := transport.Call[*protocol.ClientActionRegistered](s, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
			Client: &protocol.ConnectedClientInfo{
				ClientId:             id,
				ClientName:           name,
				Kind:                 protocol.ClientKindDesktop,
				RemoteControlEnabled: true,
				Focused:              focused,
			},
		})
		if err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
		go func() {
			for {
				env, err := s.Recv()
				if err != nil {
					return
				}
				if env.Type() == protocol.TypeClientActionRequest {
					req, _ := protocol.Body[*protocol.ClientActionRequest](env)
					_ = s.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
						RequestId: req.GetRequestId(),
						Ok:        true,
						Message:   "handled by " + id,
					})
				}
			}
		}()
		return s
	}

	s1 := startClient("win-alpha", "shared-name", false)
	defer s1.Close()
	s2 := startClient("win-beta", "shared-name", true)
	defer s2.Close()

	cli := openTestDaemonStream(t, d, false)

	// Omitted client selects the focused desktop client ("win-beta").
	resDefault, err := transport.Call[*protocol.TriggerClientActionResult](cli, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Action: protocol.ClientActionFocusWindow,
	})
	if err != nil || resDefault.GetClient().GetClientId() != "win-beta" {
		t.Fatalf("default target = %+v, err=%v, want win-beta", resDefault, err)
	}

	// Explicit client_id selects "win-alpha".
	resAlpha, err := transport.Call[*protocol.TriggerClientActionResult](cli, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Client: "win-alpha",
		Action: protocol.ClientActionFocusWindow,
	})
	if err != nil || resAlpha.GetClient().GetClientId() != "win-alpha" {
		t.Fatalf("explicit client_id target = %+v, err=%v, want win-alpha", resAlpha, err)
	}

	// Ambiguous shared client_name returns CodeAmbiguousClient.
	_, err = transport.Call[*protocol.TriggerClientActionResult](cli, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Client: "shared-name",
		Action: protocol.ClientActionFocusWindow,
	})
	if !protocol.HasCode(err, protocol.CodeAmbiguousClient) {
		t.Fatalf("expected CodeAmbiguousClient for duplicate client_name, got %v", err)
	}
}

func TestClientActionsBuiltInMCPTools(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	mcpClient := projectMCPClient(t, d, parent)

	// Register a client initially with remote_control_enabled=false.
	uiStream := openTestDaemonStream(t, d, false)
	_, err := transport.Call[*protocol.ClientActionRegistered](uiStream, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "mcp-gui",
			ClientName:           "desktop-main",
			Kind:                 protocol.ClientKindDesktop,
			RemoteControlEnabled: false,
			ActiveSessionId:      parent.ID(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			env, err := uiStream.Recv()
			if err != nil {
				return
			}
			if env.Type() == protocol.TypeClientActionRequest {
				req, _ := protocol.Body[*protocol.ClientActionRequest](env)
				_ = uiStream.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
					RequestId: req.GetRequestId(),
					Ok:        true,
					Message:   "zoomed pane",
					Client: &protocol.ConnectedClientInfo{
						ClientId:             "mcp-gui",
						ClientName:           "desktop-main",
						Kind:                 protocol.ClientKindDesktop,
						RemoteControlEnabled: true,
						ActiveSessionId:      parent.ID(),
						Zoomed:               true,
					},
				})
			}
		}
	}()

	listed := callProjectTool[listClientsResult](t, mcpClient, toolListClients, listClientsArgs{})
	if len(listed.Clients) != 1 || listed.Clients[0].ClientID != "mcp-gui" || listed.Clients[0].RemoteControlEnabled {
		t.Fatalf("list_clients = %+v", listed)
	}

	// trigger_client_action fails when remote_control_enabled=false.
	failRes, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name: toolTriggerClientAction,
		Arguments: triggerClientActionArgs{
			Action: "zoom_pane",
		},
	})
	if err == nil && (failRes == nil || !failRes.IsError) {
		t.Fatalf("expected trigger_client_action to fail when remote_control_enabled=false, got %+v", failRes)
	}

	// Enable remote control on the UI client and retry.
	if err := uiStream.Send(protocol.TypeWatchClientActions, "upd-1", &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "mcp-gui",
			ClientName:           "desktop-main",
			Kind:                 protocol.ClientKindDesktop,
			RemoteControlEnabled: true,
			ActiveSessionId:      parent.ID(),
		},
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		l := callProjectTool[listClientsResult](t, mcpClient, toolListClients, listClientsArgs{})
		if len(l.Clients) == 1 && l.Clients[0].RemoteControlEnabled {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	actRes := callProjectTool[triggerClientActionMCPResult](t, mcpClient, toolTriggerClientAction, triggerClientActionArgs{
		Client: "desktop-main",
		Action: "zoom_pane",
	})
	if !actRes.OK || actRes.Action != protocol.ClientActionZoomPane || actRes.Client == nil || !actRes.Client.Zoomed {
		t.Fatalf("trigger_client_action = %+v", actRes)
	}
	if !strings.Contains(actRes.Message, "zoomed") {
		t.Fatalf("unexpected message: %+v", actRes)
	}
	if errors.Is(context.Background().Err(), context.Canceled) {
		t.Fatal("unreachable")
	}
}

func TestAPICatalogLocalOnlyParityWithDaemonDispatch(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	for _, m := range apicatalog.Methods() {
		wantLocalOnly := !peerAllowedMessageType(m.Type)
		if m.LocalOnly != wantLocalOnly {
			t.Errorf("apicatalog method %q LocalOnly = %v, want %v (from !peerAllowedMessageType)", m.Name, m.LocalOnly, wantLocalOnly)
		}
	}
}

func TestClientActionsRejectDirectSSHAndIsolateTunneledSSHSessionsFromPeers(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	d := New(&config.Config{NodeID: "node-local", Name: "local"}, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()

	// Seed a direct-SSH host and a tunneled daemon-SSH host with a secret remote session.
	d.ssh.entries["ssh:directbox"] = &sshEntry{
		nodeID:     "ssh:directbox",
		host:       config.SSHHost{ID: "directbox", Mode: config.SSHModeDirect},
		activeMode: sshremote.FeatureSSHDirect,
		link:       protocol.LinkUp,
	}
	const tunneledSessID = "tunn-9876-secret"
	const tunneledSessName = "secret-tunnel-work"
	d.ssh.entries["ssh:tunnelbox"] = &sshEntry{
		nodeID:     "ssh:tunnelbox",
		host:       config.SSHHost{ID: "tunnelbox", Mode: config.SSHModeDaemon},
		activeMode: sshremote.FeatureSSHDaemon,
		link:       protocol.LinkUp,
		remoteNode: &protocol.Node{Id: "remote-internal", Revision: protocol.Revision},
		remoteSessions: []*protocol.SessionInfo{
			{
				Id:     tunneledSessID,
				Name:   tunneledSessName,
				NodeId: "ssh:tunnelbox",
				Agent:  "claude",
				State:  protocol.StateRunning,
			},
		},
	}

	// Also add one direct-SSH local session and one peer-visible local session.
	directSess, err := session.StartHeadless(session.Spec{
		ID:      "dssh-5555-hidden",
		NodeID:  "ssh:directbox",
		Agent:   "shell",
		Project: t.TempDir(),
		Caps:    protocol.CapDirectSSH,
	})
	if err != nil {
		t.Fatal(err)
	}
	directSess.SetName("secret-direct-work")
	d.sessions.add(directSess)

	localSess, err := session.StartHeadless(session.Spec{
		ID:      "visb-1234-public",
		NodeID:  "node-local",
		Agent:   "shell",
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	localSess.SetName("public-work")
	d.sessions.add(localSess)
	t.Cleanup(d.sessions.closeAll)

	peerCLI := openTestDaemonStream(t, d, true)
	hiddenQueries := []string{
		tunneledSessID, tunneledSessName, "tunn",
		directSess.ID(), "secret-direct-work", "dssh",
	}

	// 0a. With NO client connected, peer focus_session MUST fail with CodeNoConnectedClient
	// identically for hidden SSH sessions (ID, name, 4-char prefix) and nonexistent sessions.
	_, errNonexistentNoClient := transport.Call[*protocol.TriggerClientActionResult](peerCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Action: protocol.ClientActionFocusSession,
		Args:   []string{"nonexistent-9999"},
	})
	if !protocol.HasCode(errNonexistentNoClient, protocol.CodeNoConnectedClient) {
		t.Fatalf("expected CodeNoConnectedClient with no GUI connected, got %v", errNonexistentNoClient)
	}
	for _, q := range hiddenQueries {
		_, qErr := transport.Call[*protocol.TriggerClientActionResult](peerCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
			Action: protocol.ClientActionFocusSession,
			Args:   []string{q},
		})
		if qErr == nil || qErr.Error() != errNonexistentNoClient.Error() {
			t.Fatalf("no-client oracle leak on %q: got %v, want %v", q, qErr, errNonexistentNoClient)
		}
	}

	// Register a local GUI client initially with RemoteControlEnabled=false and host metadata set.
	uiStream := openTestDaemonStream(t, d, false)
	_, err = transport.Call[*protocol.ClientActionRegistered](uiStream, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "gui-local",
			ClientName:           "mako-gui",
			Kind:                 protocol.ClientKindDesktop,
			Hostname:             "secret-macbook.local",
			Pid:                  42424,
			RemoteControlEnabled: false,
			ActiveSpace:          "SecretSpace",
			ActiveSessionId:      localSess.ID(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 0b. With RemoteControlEnabled=false, peer focus_session MUST fail with CodeRemoteControlDisabled
	// identically for hidden SSH sessions and nonexistent sessions without probing sessions.
	_, errNonexistentDisabled := transport.Call[*protocol.TriggerClientActionResult](peerCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Action: protocol.ClientActionFocusSession,
		Args:   []string{"nonexistent-9999"},
	})
	if !protocol.HasCode(errNonexistentDisabled, protocol.CodeRemoteControlDisabled) {
		t.Fatalf("expected CodeRemoteControlDisabled when opted out, got %v", errNonexistentDisabled)
	}
	for _, q := range hiddenQueries {
		_, qErr := transport.Call[*protocol.TriggerClientActionResult](peerCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
			Action: protocol.ClientActionFocusSession,
			Args:   []string{q},
		})
		if qErr == nil || qErr.Error() != errNonexistentDisabled.Error() {
			t.Fatalf("disabled-client oracle leak on %q: got %v, want %v", q, qErr, errNonexistentDisabled)
		}
	}

	// Opt the local GUI client into remote control.
	if err := uiStream.Send(protocol.TypeWatchClientActions, "", &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "gui-local",
			ClientName:           "mako-gui",
			Kind:                 protocol.ClientKindDesktop,
			Hostname:             "secret-macbook.local",
			Pid:                  42424,
			RemoteControlEnabled: true,
			ActiveSpace:          "SecretSpace",
			ActiveSessionId:      localSess.ID(),
		},
	}); err != nil {
		t.Fatal(err)
	}
	localCLI := openTestDaemonStream(t, d, false)
	optDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(optDeadline) {
		l, _ := transport.Call[*protocol.ConnectedClients](localCLI, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{})
		if len(l.GetClients()) == 1 && l.GetClients()[0].GetRemoteControlEnabled() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var forwarded []*protocol.ClientActionRequest
	go func() {
		for {
			env, rerr := uiStream.Recv()
			if rerr != nil {
				return
			}
			if env.Type() != protocol.TypeClientActionRequest {
				continue
			}
			req, _ := protocol.Body[*protocol.ClientActionRequest](env)
			forwarded = append(forwarded, req)
			_ = uiStream.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
				RequestId: req.GetRequestId(),
				Ok:        true,
				Message:   "gui raw reply " + strings.Join(req.GetArgs(), ","),
				Client: &protocol.ConnectedClientInfo{
					ClientId:             "gui-local",
					ClientName:           "mako-gui",
					Kind:                 protocol.ClientKindDesktop,
					Hostname:             "secret-macbook.local",
					Pid:                  42424,
					RemoteControlEnabled: true,
					ActiveSpace:          "SecretSpace",
					ActiveSessionId:      tunneledSessID,
				},
			})
		}
	}()

	// 1. Direct-SSH targets must be rejected on both ListConnectedClients and TriggerClientAction without touching local GUI.
	if _, err := transport.Call[*protocol.ConnectedClients](localCLI, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{
		NodeId: "ssh:directbox",
	}); err == nil || !strings.Contains(err.Error(), "direct SSH") {
		t.Fatalf("expected direct-SSH ListConnectedClients error, got %v", err)
	}
	if _, err := transport.Call[*protocol.TriggerClientActionResult](localCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		NodeId: "ssh:directbox",
		Action: protocol.ClientActionZoomPane,
	}); err == nil || !strings.Contains(err.Error(), "direct SSH") {
		t.Fatalf("expected direct-SSH TriggerClientAction error, got %v", err)
	}
	if len(forwarded) != 0 {
		t.Fatalf("direct-SSH TriggerClientAction misrouted %d requests to local GUI", len(forwarded))
	}

	// Local ListConnectedClients retains full host/window metadata.
	localClients, err := transport.Call[*protocol.ConnectedClients](localCLI, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{})
	if err != nil || len(localClients.GetClients()) != 1 {
		t.Fatalf("local ListConnectedClients: %v (%+v)", err, localClients)
	}
	if lc := localClients.GetClients()[0]; lc.GetHostname() != "secret-macbook.local" || lc.GetPid() != 42424 || lc.GetActiveSpace() != "SecretSpace" || lc.GetActiveSessionId() != localSess.ID() {
		t.Fatalf("local ListConnectedClients unexpectedly scrubbed fields: %+v", lc)
	}

	// 2. Mesh peer ListConnectedClients scrubs Hostname, Pid, ActiveSpace, and ActiveSessionId.
	peerClients, err := transport.Call[*protocol.ConnectedClients](peerCLI, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{})
	if err != nil {
		t.Fatalf("peer ListConnectedClients: %v", err)
	}
	if len(peerClients.GetClients()) != 1 {
		t.Fatalf("peer ListConnectedClients count = %d, want 1", len(peerClients.GetClients()))
	}
	pc := peerClients.GetClients()[0]
	if pc.GetHostname() != "" || pc.GetPid() != 0 || pc.GetActiveSpace() != "" || pc.GetActiveSessionId() != "" {
		t.Fatalf("peer ListConnectedClients leaked host/window metadata: %+v", pc)
	}
	if pc.GetClientId() != "gui-local" || pc.GetKind() != protocol.ClientKindDesktop || !pc.GetRemoteControlEnabled() {
		t.Fatalf("peer ListConnectedClients dropped targeting metadata: %+v", pc)
	}

	// 3. With an opted-in client connected, peer focus_session on ANY hidden SSH session
	// (direct-SSH or tunneled-SSH, by full ID, name, or 4-char prefix) MUST return the
	// exact same "unknown session %q" error format as a nonexistent session (never errPeerSSHHostDenied).
	_, errNonexistentOptedIn := transport.Call[*protocol.TriggerClientActionResult](peerCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Action: protocol.ClientActionFocusSession,
		Args:   []string{"nonexistent-9999"},
	})
	wantNonexistent := fmt.Sprintf("remote: unknown session %q", "nonexistent-9999")
	if errNonexistentOptedIn == nil || errNonexistentOptedIn.Error() != wantNonexistent {
		t.Fatalf("peer focus_session(nonexistent) = %v, want %q", errNonexistentOptedIn, wantNonexistent)
	}
	for _, secretQuery := range hiddenQueries {
		_, err := transport.Call[*protocol.TriggerClientActionResult](peerCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
			Action: protocol.ClientActionFocusSession,
			Args:   []string{secretQuery},
		})
		wantErr := fmt.Sprintf("remote: unknown session %q", secretQuery)
		if err == nil || err.Error() != wantErr {
			t.Fatalf("peer focus_session(%q) = %v, want uniform %q", secretQuery, err, wantErr)
		}
	}
	if len(forwarded) != 0 {
		t.Fatalf("hidden SSH peer focus_session forwarded %d requests to GUI", len(forwarded))
	}

	// 4. Mesh peer focus_session on a peer-visible session resolves by name in daemon,
	// forwards exact canonical ID to GUI, and scrubs Hostname, Pid, ActiveSpace, ActiveSessionId on reply Client.
	peerFocusRes, err := transport.Call[*protocol.TriggerClientActionResult](peerCLI, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Action: protocol.ClientActionFocusSession,
		Args:   []string{"public-work"},
	})
	if err != nil {
		t.Fatalf("peer focus_session(public-work): %v", err)
	}
	if len(forwarded) != 1 || len(forwarded[0].GetArgs()) != 1 || forwarded[0].GetArgs()[0] != localSess.ID() {
		t.Fatalf("expected daemon to forward canonical peer-visible ID %q, got %+v", localSess.ID(), forwarded)
	}
	if peerFocusRes.GetMessage() != "focused session "+localSess.ID() {
		t.Fatalf("unexpected peer focus_session message: %q", peerFocusRes.GetMessage())
	}
	if rc := peerFocusRes.GetClient(); rc.GetHostname() != "" || rc.GetPid() != 0 || rc.GetActiveSpace() != "" || rc.GetActiveSessionId() != "" {
		t.Fatalf("peer focus_session reply leaked host/window metadata: %+v", rc)
	}
}

func TestClientActionsSandboxedAgentMCPBlocked(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	// Mark the session sandboxed in sessionStore and verify both list_clients and trigger_client_action refuse it.
	sandboxSession(d, parent.ID())
	if peer := d.projectAgents.peer(parent.ID()); peer != nil {
		d.projectAgents.mu.Lock()
		peer.execRef = sessionstore.ExecRef{}
		d.projectAgents.mu.Unlock()
	}
	if !d.sandboxed(parent.ID()) {
		t.Fatal("expected session to be marked sandboxed")
	}

	mcpClient := projectMCPClient(t, d, parent)
	for _, tc := range []struct {
		tool string
		args any
	}{
		{toolListClients, listClientsArgs{}},
		{toolTriggerClientAction, triggerClientActionArgs{Action: "zoom_pane"}},
	} {
		res, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
			Name:      tc.tool,
			Arguments: tc.args,
		})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("sandboxed session was allowed to call %s: %+v", tc.tool, res)
		}
	}
}

func TestClientActionsSingleRegistryUpdateAndExpiredQueueDrop(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	d := New(&config.Config{NodeID: "node-local", Name: "local"}, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()

	uiStream := openTestDaemonStream(t, d, false)
	_, err := transport.Call[*protocol.ClientActionRegistered](uiStream, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "gui-single-upd",
			ClientName:           "mako-gui",
			Kind:                 protocol.ClientKindDesktop,
			RemoteControlEnabled: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-enqueue an already-expired action directly into entry.reqCh and verify
	// handleWatchClientActions drops it without writing it to uiStream.
	entry, _, err := d.clientActions.match("gui-single-upd")
	if err != nil {
		t.Fatal(err)
	}
	expiredCtx, expiredCancel := context.WithCancel(context.Background())
	expiredCancel()
	entry.reqCh <- queuedClientAction{
		ctx:      expiredCtx,
		deadline: time.Now().Add(-time.Second),
		req: &protocol.ClientActionRequest{
			RequestId: "act-expired",
			ClientId:  "gui-single-upd",
			Action:    protocol.ClientActionToggleZoom,
		},
	}

	var seenIDs []string
	go func() {
		for {
			env, rerr := uiStream.Recv()
			if rerr != nil {
				return
			}
			if env.Type() != protocol.TypeClientActionRequest {
				continue
			}
			req, _ := protocol.Body[*protocol.ClientActionRequest](env)
			seenIDs = append(seenIDs, req.GetRequestId())
			_ = uiStream.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
				RequestId: req.GetRequestId(),
				Ok:        true,
				Message:   "ok",
				Client: &protocol.ConnectedClientInfo{
					ClientId:             "gui-single-upd",
					ClientName:           "mako-gui",
					Kind:                 protocol.ClientKindDesktop,
					RemoteControlEnabled: true,
					Focused:              true,
				},
			})
		}
	}()

	d.clientActions.mu.Lock()
	seqBefore := d.clientActions.nextSeq
	d.clientActions.mu.Unlock()

	cli := openTestDaemonStream(t, d, false)
	res, err := transport.Call[*protocol.TriggerClientActionResult](cli, protocol.TypeTriggerClientAction, &protocol.TriggerClientAction{
		Client: "gui-single-upd",
		Action: protocol.ClientActionFocusWindow,
	})
	if err != nil || !res.GetOk() {
		t.Fatalf("TriggerClientAction failed: %+v, err=%v", res, err)
	}

	d.clientActions.mu.Lock()
	seqAfter := d.clientActions.nextSeq
	d.clientActions.mu.Unlock()

	// nextRequestID increments nextSeq by 1 and handleWatchClientActions' single
	// update increments nextSeq by 1 -> total delta must be 2 (not 3!).
	if gotDelta := seqAfter - seqBefore; gotDelta != 2 {
		t.Fatalf("clientActions.nextSeq delta = %d, want 2 (1 request ID + 1 update)", gotDelta)
	}
	for _, id := range seenIDs {
		if id == "act-expired" {
			t.Fatal("daemon delivered expired queuedClientAction to UI client")
		}
	}
}

func FuzzClientSelectorAndValidateClientAction(f *testing.F) {
	f.Add("gui-1", "focus-session", "sess-1")
	f.Add("mako-gui", "zoom_pane", "")
	f.Add("gui-", "open-settings", "general")
	f.Add("", "switch-space", "all")

	f.Fuzz(func(t *testing.T, selector, action, arg string) {
		var args []string
		if arg != "" {
			args = []string{arg}
		}
		_, _ = protocol.ValidateClientAction(action, args)

		var reg clientRegistry
		reg.register("node-1", &protocol.ConnectedClientInfo{
			ClientId:   "gui-alpha111",
			ClientName: "mako-gui",
			Kind:       protocol.ClientKindDesktop,
			Focused:    true,
		})
		reg.register("node-1", &protocol.ConnectedClientInfo{
			ClientId:   "gui-beta2222",
			ClientName: "secondary",
			Kind:       protocol.ClientKindDesktop,
		})
		_, _, _ = reg.match(selector)
	})
}
