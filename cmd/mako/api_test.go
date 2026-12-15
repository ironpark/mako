package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/apicatalog"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func newMockAPIClient(t *testing.T, daemonNode *protocol.Node, handler func(*transport.Stream, *protocol.Envelope)) *client.Client {
	t.Helper()
	dial := func(context.Context) (net.Conn, error) {
		cConn, sConn := net.Pipe()
		go func() {
			defer sConn.Close()
			srv := transport.NewStream(sConn)
			env, err := srv.Recv()
			if err != nil {
				return
			}
			if env.Type() != protocol.TypeHello {
				return
			}
			if err := srv.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{Node: daemonNode}); err != nil {
				return
			}
			for {
				reqEnv, err := srv.Recv()
				if err != nil {
					return
				}
				handler(srv, reqEnv)
			}
		}()
		return cConn, nil
	}
	c, err := client.DialFunc(context.Background(), dial)
	if err != nil {
		t.Fatalf("DialFunc: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestAPIListAndDescribeOfflineAndLiveCompatibility(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// 1. Offline list with --filter and --json never dials makod.
	dialCalled := false
	offlineOpts := apiCmdOptions{
		dial: func(context.Context) (*client.Client, error) {
			dialCalled = true
			return nil, os.ErrNotExist
		},
	}
	var out, errBuf bytes.Buffer
	if err := apiCmd(context.Background(), offlineOpts, []string{"list", "--offline", "--json", "--filter", "connected_clients"}, nil, &out, &errBuf); err != nil {
		t.Fatalf("api list --offline: %v", err)
	}
	if dialCalled {
		t.Fatal("api list --offline should not connect to makod")
	}
	var listRes apiListOutputJSON
	if err := json.Unmarshal(out.Bytes(), &listRes); err != nil {
		t.Fatalf("unmarshal api list JSON: %v\n%s", err, out.String())
	}
	if !listRes.Daemon.Offline || listRes.Daemon.Connected || len(listRes.Methods) != 1 || listRes.Methods[0].Name != "list_connected_clients" {
		t.Fatalf("unexpected offline list output: %+v", listRes)
	}
	if listRes.Methods[0].Supported != nil {
		t.Fatalf("offline list entry must omit supported, got %v", *listRes.Methods[0].Supported)
	}

	// 2. Offline describe supports PascalCase message names and prints call example.
	out.Reset()
	if err := apiCmd(context.Background(), offlineOpts, []string{"describe", "ListDir", "--offline"}, nil, &out, &errBuf); err != nil {
		t.Fatalf("api describe ListDir --offline: %v", err)
	}
	text := out.String()
	for _, want := range []string{"Method:      list_dir (ListDir", "Response:    Dir", "mako.v2.ListDir", "mako api call list_dir"} {
		if !strings.Contains(text, want) {
			t.Errorf("describe text missing %q:\n%s", want, text)
		}
	}

	// 3. Live compatibility against an older daemon (revision 80): list_dir is supported,
	// while trigger_client_action (min_revision 85) reports supported=false.
	olderNode := &protocol.Node{
		Id:       "node-old",
		Name:     "older-box",
		Version:  "v0.6.0",
		Revision: 80,
	}
	liveOpts := apiCmdOptions{
		dial: func(context.Context) (*client.Client, error) {
			return newMockAPIClient(t, olderNode, func(srv *transport.Stream, env *protocol.Envelope) {
				if env.Type() == protocol.TypeListNodes {
					_ = srv.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{olderNode}})
				}
			}), nil
		},
	}
	out.Reset()
	if err := apiCmd(context.Background(), liveOpts, []string{"describe", "TriggerClientAction", "--json"}, nil, &out, &errBuf); err != nil {
		t.Fatalf("live describe TriggerClientAction: %v", err)
	}
	var desc apicatalog.MethodDescription
	if err := json.Unmarshal(out.Bytes(), &desc); err != nil {
		t.Fatalf("unmarshal describe JSON: %v", err)
	}
	if !desc.Daemon.Connected || desc.Daemon.DaemonRevision != 80 || desc.Daemon.Supported == nil || *desc.Daemon.Supported {
		t.Fatalf("expected supported=false on rev 80 daemon, got %+v", desc.Daemon)
	}
}

func TestAPICallUnaryStreamInputsNodeOverrideAndErrors(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("MAKO_HOME", tmp)

	localNode := &protocol.Node{Id: "node-local-1234", Name: "local", Version: "dev", Revision: protocol.Revision}
	peerNode := &protocol.Node{Id: "node-peer-5678", Name: "gpu-box", Version: "dev", Revision: protocol.Revision}

	var gotListDirs []*protocol.ListDir
	opts := apiCmdOptions{
		dial: func(context.Context) (*client.Client, error) {
			return newMockAPIClient(t, localNode, func(srv *transport.Stream, env *protocol.Envelope) {
				switch env.Type() {
				case protocol.TypeListNodes:
					_ = srv.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{localNode, peerNode}})
				case protocol.TypeListDir:
					req, _ := protocol.Body[*protocol.ListDir](env)
					gotListDirs = append(gotListDirs, req)
					if req.GetPath() == "/boom" {
						_ = protocol.WriteError(srv, env.GetId(), &protocol.CodedError{Code: "not_found", Message: "missing directory"})
						return
					}
					_ = srv.Send(protocol.TypeDir, env.GetId(), &protocol.Dir{
						Path: req.GetPath(),
						Entries: []*protocol.DirEntry{
							{Name: "README.md", Size: 128},
						},
					})
				case protocol.TypeWatch:
					for i := range 5 {
						_ = srv.Send(protocol.TypeChanged, env.GetId(), &protocol.Changed{
							Sessions:  i%2 == 0,
							Workspace: i%2 == 1,
						})
					}
				}
			}), nil
		},
	}

	// 1. Unary call with --node override and inline JSON.
	var out, errBuf bytes.Buffer
	if err := apiCmd(context.Background(), opts, []string{"call", "--node", "gpu-box", "list_dir", `{"path":"/srv/work"}`}, nil, &out, &errBuf); err != nil {
		t.Fatalf("api call list_dir: %v", err)
	}
	if len(gotListDirs) != 1 || gotListDirs[0].GetNodeId() != peerNode.Id || gotListDirs[0].GetPath() != "/srv/work" {
		t.Fatalf("unexpected ListDir request: %+v", gotListDirs)
	}
	if !strings.Contains(out.String(), `"README.md"`) {
		t.Fatalf("expected README.md in JSON response:\n%s", out.String())
	}

	// 2. Unary call reading payload from @file and stdin (-).
	bodyFile := filepath.Join(tmp, "req.json")
	if err := os.WriteFile(bodyFile, []byte(`{"path":"/from-file"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := apiCmd(context.Background(), opts, []string{"call", "ListDir", "@" + bodyFile}, nil, &out, &errBuf); err != nil {
		t.Fatalf("api call @file: %v", err)
	}
	if gotListDirs[len(gotListDirs)-1].GetPath() != "/from-file" {
		t.Fatalf("expected /from-file, got %+v", gotListDirs[len(gotListDirs)-1])
	}

	out.Reset()
	if err := apiCmd(context.Background(), opts, []string{"call", "list_dir", "-"}, strings.NewReader(`{"path":"/from-stdin"}`), &out, &errBuf); err != nil {
		t.Fatalf("api call stdin: %v", err)
	}
	if gotListDirs[len(gotListDirs)-1].GetPath() != "/from-stdin" {
		t.Fatalf("expected /from-stdin, got %+v", gotListDirs[len(gotListDirs)-1])
	}

	// 3. Streaming NDJSON call with --limit 2.
	out.Reset()
	if err := apiCmd(context.Background(), opts, []string{"call", "--stream", "--limit", "2", "watch", `{}`}, nil, &out, &errBuf); err != nil {
		t.Fatalf("api call --stream watch: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines, got %d:\n%s", len(lines), out.String())
	}
	for i, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("NDJSON line %d invalid JSON: %v (%q)", i, err, line)
		}
	}

	// 4. Structured daemon TypeError surfaces code and message clearly.
	out.Reset()
	err := apiCmd(context.Background(), opts, []string{"call", "list_dir", `{"path":"/boom"}`}, nil, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "not_found") || !strings.Contains(err.Error(), "missing directory") {
		t.Fatalf("expected structured not_found error, got %v", err)
	}
}

func TestClientListAndActionCLI(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	localNode := &protocol.Node{Id: "node-local", Name: "local", Version: "dev", Revision: protocol.Revision}
	remoteEnabled := false
	var lastTrigger *protocol.TriggerClientAction

	c := newMockAPIClient(t, localNode, func(srv *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeListConnectedClients:
			_ = srv.Send(protocol.TypeConnectedClients, env.GetId(), &protocol.ConnectedClients{
				Clients: []*protocol.ConnectedClientInfo{
					{
						ClientId:             "gui-1",
						ClientName:           "mako-gui",
						Kind:                 protocol.ClientKindDesktop,
						Hostname:             "studio",
						Pid:                  777,
						RemoteControlEnabled: remoteEnabled,
						ActiveSpace:          "work",
						ActiveSessionId:      "s1",
					},
				},
			})
		case protocol.TypeTriggerClientAction:
			req, _ := protocol.Body[*protocol.TriggerClientAction](env)
			lastTrigger = req
			if !remoteEnabled {
				_ = protocol.WriteError(srv, env.GetId(), &protocol.CodedError{
					Code:    protocol.CodeRemoteControlDisabled,
					Message: "remote control is disabled",
				})
				return
			}
			_ = srv.Send(protocol.TypeTriggerClientActionResult, env.GetId(), &protocol.TriggerClientActionResult{
				Ok:      true,
				Action:  req.GetAction(),
				Message: "focused session " + strings.Join(req.GetArgs(), ","),
				Client: &protocol.ConnectedClientInfo{
					ClientId:             "gui-1",
					ClientName:           "mako-gui",
					Kind:                 protocol.ClientKindDesktop,
					RemoteControlEnabled: true,
					ActiveSessionId:      "s2",
				},
			})
		}
	})

	// 1. mako client list (plain and --json).
	var out bytes.Buffer
	if err := clientCmd(context.Background(), c, "", []string{"list"}, &out); err != nil {
		t.Fatalf("client list: %v", err)
	}
	if !strings.Contains(out.String(), "gui-1") || !strings.Contains(out.String(), "off") {
		t.Fatalf("unexpected client list output:\n%s", out.String())
	}

	out.Reset()
	if err := clientCmd(context.Background(), c, "", []string{"list", "--json"}, &out); err != nil {
		t.Fatalf("client list --json: %v", err)
	}
	var parsedList clientListOutputJSON
	if err := json.Unmarshal(out.Bytes(), &parsedList); err != nil || len(parsedList.Clients) != 1 || parsedList.Clients[0].ClientID != "gui-1" {
		t.Fatalf("unexpected client list JSON: %v\n%s", err, out.String())
	}

	// 2. mako client action fails when remote control is disabled.
	err := clientCmd(context.Background(), c, "", []string{"action", "focus-session", "s2"}, &out)
	if !protocol.HasCode(err, protocol.CodeRemoteControlDisabled) {
		t.Fatalf("expected CodeRemoteControlDisabled, got %v", err)
	}

	// 3. mako client action succeeds once enabled.
	remoteEnabled = true
	out.Reset()
	if err := clientCmd(context.Background(), c, "", []string{"action", "--client", "gui-1", "--json", "focus-session", "s2"}, &out); err != nil {
		t.Fatalf("client action focus-session: %v", err)
	}
	if lastTrigger == nil || lastTrigger.GetClient() != "gui-1" || lastTrigger.GetAction() != protocol.ClientActionFocusSession {
		t.Fatalf("unexpected TriggerClientAction sent: %+v", lastTrigger)
	}
	var parsedAct clientActionOutputJSON
	if err := json.Unmarshal(out.Bytes(), &parsedAct); err != nil || !parsedAct.OK || parsedAct.Client == nil || parsedAct.Client.ActiveSessionID != "s2" {
		t.Fatalf("unexpected client action JSON: %v\n%s", err, out.String())
	}
}

func TestAPICompletions(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	res := complete([]string{"api"}, "")
	if got := itemValues(res); len(got) != 3 || got[0] != "call" || got[1] != "describe" || got[2] != "list" {
		t.Fatalf("api subcommands = %v", got)
	}

	descMethods := complete([]string{"api", "describe"}, "list_connected")
	if got := itemValues(descMethods); len(got) != 1 || got[0] != "list_connected_clients" {
		t.Fatalf("api describe completion = %v", got)
	}

	actChoices := complete([]string{"client", "action"}, "zoom")
	if got := itemValues(actChoices); len(got) != 1 || got[0] != "zoom-pane" {
		t.Fatalf("client action completion = %v", got)
	}
}

func TestAPIAndClientHelpOfflineAndStreamUnaryAndRoutedMinRev(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	noDialOpts := apiCmdOptions{
		dial: func(context.Context) (*client.Client, error) {
			t.Fatal("unexpected daemon dial during offline help or upfront flag validation")
			return nil, os.ErrNotExist
		},
	}

	// 1. Every `mako api` help flag/subcommand prints usage to stdout and returns nil offline.
	for _, helpArgs := range [][]string{
		{"--help"},
		{"-h"},
		{"help"},
		{"help", "list"},
		{"help", "describe"},
		{"help", "call"},
		{"list", "--help"},
		{"list", "-h"},
		{"describe", "--help"},
		{"describe", "-h"},
		{"call", "--help"},
		{"call", "-h"},
	} {
		var out, errBuf bytes.Buffer
		if err := apiCmd(context.Background(), noDialOpts, helpArgs, nil, &out, &errBuf); err != nil {
			t.Fatalf("apiCmd(%v) returned err=%v (want nil)", helpArgs, err)
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Fatalf("apiCmd(%v) stdout missing Usage header:\n%s", helpArgs, out.String())
		}
	}

	// 2. Every `mako client` help flag/subcommand works offline via tryClientHelp and clientCmd.
	for _, helpArgs := range [][]string{
		{"--help"},
		{"-h"},
		{"help"},
		{"help", "list"},
		{"help", "action"},
		{"list", "--help"},
		{"list", "-h"},
		{"action", "--help"},
		{"action", "-h"},
	} {
		var out bytes.Buffer
		handled, err := tryClientHelp(helpArgs, &out)
		if !handled || err != nil {
			t.Fatalf("tryClientHelp(%v) = (%v, %v), want (true, nil)", helpArgs, handled, err)
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Fatalf("tryClientHelp(%v) stdout missing Usage header:\n%s", helpArgs, out.String())
		}
	}

	// 3. `mako api call --stream` on a unary method fails upfront with exit code 2 without dialing.
	var out, errBuf bytes.Buffer
	err := apiCmd(context.Background(), noDialOpts, []string{"call", "--stream", "list_nodes"}, nil, &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 2 || !strings.Contains(exitErr.msg, "--stream") {
		t.Fatalf("api call --stream list_nodes err = %#v, want exitCodeError(code=2)", err)
	}

	// 4. `mako api call --node` checks routed_min_revision (get_workspace requires r22 when routed).
	localNode := &protocol.Node{Id: "node-local", Name: "local", Version: "dev", Revision: protocol.Revision}
	oldPeer := &protocol.Node{Id: "node-old-peer", Name: "old-peer", Version: "v0.1.0", Revision: protocol.RevisionWorkspaceOf - 1}
	routedOpts := apiCmdOptions{
		dial: func(context.Context) (*client.Client, error) {
			return newMockAPIClient(t, localNode, func(srv *transport.Stream, env *protocol.Envelope) {
				if env.Type() == protocol.TypeListNodes {
					_ = srv.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{localNode, oldPeer}})
				}
			}), nil
		},
	}
	err = apiCmd(context.Background(), routedOpts, []string{"call", "--node", "old-peer", "get_workspace", `{}`}, nil, &out, &errBuf)
	var revErr *apicatalog.IncompatibleRevisionError
	if !errors.As(err, &revErr) || !revErr.Routed || revErr.MinRevision != protocol.RevisionWorkspaceOf {
		t.Fatalf("expected routed IncompatibleRevisionError(min=%d), got %v", protocol.RevisionWorkspaceOf, err)
	}
}
