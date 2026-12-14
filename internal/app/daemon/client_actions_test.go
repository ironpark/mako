package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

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
