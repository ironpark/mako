package apicatalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/apicatalog"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestEveryEnvelopeBodyFieldIsCovered(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	exempt := map[string]bool{
		string(protocol.TypeHello):             true,
		string(protocol.TypeWelcome):           true,
		string(protocol.TypeError):             true,
		string(protocol.TypeClientActionReply): true,
		string(protocol.TypePauseOutput):       true, // said on an attach's stream alone
	}

	covered := map[string]bool{}
	for k := range exempt {
		covered[k] = true
	}
	for _, m := range apicatalog.Methods() {
		covered[m.Name] = true
		for _, r := range m.Responses {
			covered[string(r.Type)] = true
		}
	}

	body := (&protocol.Envelope{}).ProtoReflect().Descriptor().Oneofs().ByName("body")
	for i := range body.Fields().Len() {
		name := string(body.Fields().Get(i).Name())
		if !covered[name] {
			t.Errorf("Envelope body field %q is neither a registered RPC method nor a response/handshake frame in apicatalog", name)
		}
	}
}

func TestLookupSupportsSnakePascalKebabAndFullName(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	methods := apicatalog.Methods()
	if len(methods) < 70 {
		t.Fatalf("expected >= 70 RPC methods, got %d", len(methods))
	}

	for _, m := range methods {
		for _, alias := range []string{
			m.Name,
			m.MessageName,
			m.RequestFullName,
		} {
			got, ok := apicatalog.Lookup(alias)
			if !ok || got.Name != m.Name {
				t.Fatalf("Lookup(%q) = (%v, %v), want %q", alias, got, ok, m.Name)
			}
		}
	}

	for name, wantResp := range map[string]string{
		"list_instructions":    "Instructions",
		"save_instruction":     "InstructionSaved",
		"delete_instruction":   "InstructionDeleted",
		"preview_instructions": "InstructionPreview",
	} {
		m, ok := apicatalog.Lookup(name)
		if !ok {
			t.Fatalf("Lookup(%q) not found", name)
		}
		if m.MinRevision != protocol.RevisionInstructions {
			t.Fatalf("%s MinRevision = %d, want %d", name, m.MinRevision, protocol.RevisionInstructions)
		}
		if m.ResponseMessage != wantResp || !m.Routed || m.Mode != apicatalog.ModeUnary {
			t.Fatalf("%s = %+v, want unary routed method with response %q", name, m, wantResp)
		}
	}

	if got, ok := apicatalog.Lookup("list-connected-clients"); !ok || got.Name != "list_connected_clients" {
		t.Fatalf("Lookup(list-connected-clients) = %v, %v", got, ok)
	}
	if _, err := apicatalog.Resolve("list_drr"); err == nil {
		t.Fatal("expected error for unknown method")
	}
}

func TestDescribeAndExamplesRoundTripForAllMethods(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	supported := true
	compat := apicatalog.DaemonCompatibility{
		Connected:      true,
		NodeID:         "node-1",
		NodeName:       "mac",
		Version:        "dev",
		DaemonRevision: protocol.Revision,
		ClientRevision: protocol.Revision,
		Supported:      &supported,
	}

	for _, m := range apicatalog.Methods() {
		desc := apicatalog.DescribeMethod(m, compat)
		if desc.Name != m.Name || desc.MessageName != m.MessageName {
			t.Fatalf("DescribeMethod(%s) header mismatch: %+v", m.Name, desc)
		}
		if desc.RequestSchema["type"] != "object" {
			t.Fatalf("DescribeMethod(%s) invalid request JSON Schema: %v", m.Name, desc.RequestSchema)
		}
		// Ensure example payload is valid JSON AND valid protojson for m!
		req, err := apicatalog.PrepareRequest(m, desc.ExamplePayload, "")
		if err != nil {
			t.Fatalf("PrepareRequest(%s) rejected its own ExamplePayload %s: %v", m.Name, string(desc.ExamplePayload), err)
		}
		if req == nil {
			t.Fatalf("PrepareRequest(%s) returned nil message", m.Name)
		}
		// Ensure JSON serialization of MethodDescription succeeds cleanly (including recursive UiNode schemas).
		if _, err := json.Marshal(desc); err != nil {
			t.Fatalf("json.Marshal(DescribeMethod(%s)) failed: %v", m.Name, err)
		}
	}
}

func TestPrepareRequestAppliesNodeOverrideViaProtoreflect(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	listDir, err := apicatalog.Resolve("ListDir")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := apicatalog.PrepareRequest(listDir, []byte(`{"path":"/tmp"}`), "peer-node-1")
	if err != nil {
		t.Fatal(err)
	}
	ld := msg.(*protocol.ListDir)
	if ld.GetNodeId() != "peer-node-1" || ld.GetPath() != "/tmp" {
		t.Fatalf("got %+v, want node_id=peer-node-1 path=/tmp", ld)
	}

	// Explicit node_id in JSON body must NOT be overwritten by --node flag.
	msgKeep, err := apicatalog.PrepareRequest(listDir, []byte(`{"node_id":"explicit-node","path":"/tmp"}`), "peer-node-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := msgKeep.(*protocol.ListDir).GetNodeId(); got != "explicit-node" {
		t.Fatalf("explicit node_id overwritten: got %q, want explicit-node", got)
	}

	// Non-routed method rejects explicit nodeOverride.
	shutdown, err := apicatalog.Resolve("shutdown_daemon")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apicatalog.PrepareRequest(shutdown, []byte(`{}`), "peer-node-1"); err == nil {
		t.Fatal("expected error applying nodeOverride to non-routed shutdown_daemon")
	}

	// Workspace routes via to_node (not legacy tie-breaker node_id).
	wsMethod, err := apicatalog.Resolve("workspace")
	if err != nil {
		t.Fatal(err)
	}
	wsMsg, err := apicatalog.PrepareRequest(wsMethod, []byte(`{}`), "peer-node-2")
	if err != nil {
		t.Fatal(err)
	}
	ws := wsMsg.(*protocol.Workspace)
	if ws.GetToNode() != "peer-node-2" || ws.GetNodeId() != "" {
		t.Fatalf("Workspace node override = (to_node=%q, node_id=%q), want (peer-node-2, \"\")", ws.GetToNode(), ws.GetNodeId())
	}

	// Local-only Access and LayoutDecision reject --node routing overrides.
	for _, localName := range []string{"access", "layout_decision"} {
		lm, err := apicatalog.Resolve(localName)
		if err != nil {
			t.Fatal(err)
		}
		if !lm.LocalOnly || lm.Routed {
			t.Fatalf("%s: LocalOnly=%v Routed=%v, want LocalOnly=true Routed=false", localName, lm.LocalOnly, lm.Routed)
		}
		if _, err := apicatalog.PrepareRequest(lm, []byte(`{}`), "peer-node-1"); err == nil {
			t.Fatalf("expected error routing local-only %s with --node", localName)
		}
	}
}

func TestInvokeUnaryStreamAndErrors(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// 1. Revision compatibility guard before sending unsupported request.
	clientActionsMethod, err := apicatalog.Resolve("list_connected_clients")
	if err != nil {
		t.Fatal(err)
	}
	c1, s1 := net.Pipe()
	defer c1.Close()
	defer s1.Close()
	oldNode := &protocol.Node{Id: "n1", Name: "older-daemon", Revision: protocol.RevisionClientActions - 1}
	err = apicatalog.Invoke(context.Background(), transport.NewStream(c1), oldNode, clientActionsMethod, &protocol.ListConnectedClients{}, apicatalog.CallOptions{}, nil)
	var revErr *apicatalog.IncompatibleRevisionError
	if !errors.As(err, &revErr) {
		t.Fatalf("expected IncompatibleRevisionError, got %v", err)
	}

	// 2. Unary invocation + structured RemoteError handling.
	listDirMethod, _ := apicatalog.Resolve("list_dir")
	c2, s2 := net.Pipe()
	defer c2.Close()
	defer s2.Close()
	go func() {
		srv := transport.NewStream(s2)
		env, err := srv.Recv()
		if err != nil {
			return
		}
		req, _ := protocol.Body[*protocol.ListDir](env)
		if req.GetPath() == "/forbidden" {
			_ = protocol.WriteError(srv, env.GetId(), &protocol.CodedError{Code: "permission_denied", Message: "denied"})
			return
		}
		_ = srv.Send(protocol.TypeDir, env.GetId(), &protocol.Dir{Path: req.GetPath()})
	}()

	curNode := &protocol.Node{Id: "n1", Name: "local", Revision: protocol.Revision}
	var gotMsg proto.Message
	if err := apicatalog.Invoke(context.Background(), transport.NewStream(c2), curNode, listDirMethod, &protocol.ListDir{Path: "/workspace"}, apicatalog.CallOptions{}, func(_ protocol.Type, msg proto.Message) error {
		gotMsg = msg
		return nil
	}); err != nil {
		t.Fatalf("unary Invoke failed: %v", err)
	}
	if gotMsg.(*protocol.Dir).GetPath() != "/workspace" {
		t.Fatalf("got %+v, want /workspace", gotMsg)
	}

	// Error case
	c3, s3 := net.Pipe()
	defer c3.Close()
	defer s3.Close()
	go func() {
		srv := transport.NewStream(s3)
		env, err := srv.Recv()
		if err != nil {
			return
		}
		_ = protocol.WriteError(srv, env.GetId(), &protocol.CodedError{Code: "permission_denied", Message: "denied"})
	}()
	err = apicatalog.Invoke(context.Background(), transport.NewStream(c3), curNode, listDirMethod, &protocol.ListDir{Path: "/forbidden"}, apicatalog.CallOptions{}, nil)
	var remErr *apicatalog.RemoteError
	if !errors.As(err, &remErr) || remErr.Code != "permission_denied" {
		t.Fatalf("expected RemoteError(permission_denied), got %v", err)
	}

	// 3. Streaming invocation with --limit.
	watchMethod, _ := apicatalog.Resolve("watch")
	c4, s4 := net.Pipe()
	defer c4.Close()
	defer s4.Close()
	go func() {
		srv := transport.NewStream(s4)
		env, err := srv.Recv()
		if err != nil {
			return
		}
		for range 3 {
			_ = srv.Send(protocol.TypeChanged, env.GetId(), &protocol.Changed{Sessions: true})
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	frames := 0
	if err := apicatalog.Invoke(ctx, transport.NewStream(c4), curNode, watchMethod, &protocol.Watch{}, apicatalog.CallOptions{Stream: true, Limit: 2}, func(_ protocol.Type, _ proto.Message) error {
		frames++
		return nil
	}); err != nil {
		t.Fatalf("stream Invoke failed: %v", err)
	}
	if frames != 2 {
		t.Fatalf("stream frames = %d, want 2", frames)
	}
}

type resetSpyConn struct {
	net.Conn
	resetCalled chan struct{}
}

func (r *resetSpyConn) Reset() error {
	select {
	case <-r.resetCalled:
	default:
		close(r.resetCalled)
	}
	return r.Conn.Close()
}

func TestInvokeRejectsStreamOnUnaryChecksRoutedMinRevAndUsesPackedSendAndHangup(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// 1. --stream on a ModeUnary method fails immediately without hanging.
	listNodes, err := apicatalog.Resolve("list_nodes")
	if err != nil {
		t.Fatal(err)
	}
	c1, s1 := net.Pipe()
	defer c1.Close()
	defer s1.Close()
	curNode := &protocol.Node{Id: "n-local", Name: "local", Revision: protocol.Revision}
	if err := apicatalog.Invoke(context.Background(), transport.NewStream(c1), curNode, listNodes, &protocol.ListNodes{}, apicatalog.CallOptions{Stream: true}, nil); err == nil {
		t.Fatal("expected error passing Stream:true on unary list_nodes")
	}

	// 2. Routed min-revision check: get_workspace has base minRev=1, routedMinRev=22.
	getWS, err := apicatalog.Resolve("get_workspace")
	if err != nil {
		t.Fatal(err)
	}
	if getWS.MinRevision != 1 || getWS.RoutedMinRevision != protocol.RevisionWorkspaceOf {
		t.Fatalf("get_workspace revisions = (%d, %d), want (1, %d)", getWS.MinRevision, getWS.RoutedMinRevision, protocol.RevisionWorkspaceOf)
	}
	preRouteNode := &protocol.Node{Id: "n-old", Name: "old-local", Revision: protocol.RevisionWorkspaceOf - 1}
	c2, s2 := net.Pipe()
	defer c2.Close()
	defer s2.Close()
	err = apicatalog.Invoke(context.Background(), transport.NewStream(c2), preRouteNode, getWS, &protocol.GetWorkspace{NodeId: "n-remote"}, apicatalog.CallOptions{}, nil)
	var revErr *apicatalog.IncompatibleRevisionError
	if !errors.As(err, &revErr) || !revErr.Routed || revErr.MinRevision != protocol.RevisionWorkspaceOf {
		t.Fatalf("expected routed IncompatibleRevisionError(min=%d), got %v", protocol.RevisionWorkspaceOf, err)
	}

	// Local get_workspace (empty node_id) against rev 21 still succeeds!
	c3, s3 := net.Pipe()
	defer c3.Close()
	defer s3.Close()
	go func() {
		srv := transport.NewStream(s3)
		env, rerr := srv.Recv()
		if rerr != nil {
			return
		}
		_ = srv.Send(protocol.TypeWorkspace, env.GetId(), &protocol.Workspace{Version: 7})
	}()
	if err := apicatalog.Invoke(context.Background(), transport.NewStream(c3), preRouteNode, getWS, &protocol.GetWorkspace{}, apicatalog.CallOptions{}, nil); err != nil {
		t.Fatalf("local get_workspace on rev 21 failed: %v", err)
	}

	// 3. Invoke goes through Stream.SendWithin (honoring PackStream + WithinMs) and cancels via Stream.Hangup (calling Reset).
	c4, s4 := net.Pipe()
	defer s4.Close()
	spy := &resetSpyConn{Conn: c4, resetCalled: make(chan struct{})}
	cliStream := transport.NewPeerStream(spy)
	cliStream.PackStream()

	gotWithin := make(chan uint32, 1)
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		_ = pw.CloseWithError(protocol.UnpackFrames(pw, s4))
	}()
	go func() {
		env, rerr := protocol.ReadFrame(pr)
		if rerr != nil {
			return
		}
		gotWithin <- env.GetWithinMs()
		// Hold reply so ctx cancellation triggers Hangup -> Reset().
		<-spy.resetCalled
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	err = apicatalog.Invoke(ctx, cliStream, curNode, listNodes, &protocol.ListNodes{}, apicatalog.CallOptions{}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	select {
	case w := <-gotWithin:
		if w == 0 {
			t.Fatal("expected non-zero WithinMs stamped via Stream.SendWithin")
		}
	case <-time.After(time.Second):
		t.Fatal("packed peer stream server failed to decode frame from Invoke")
	}
	select {
	case <-spy.resetCalled:
	case <-time.After(time.Second):
		t.Fatal("Invoke cancellation did not call Stream.Hangup() -> Reset()")
	}
}

func FuzzPrepareRequestAndLookup(f *testing.F) {
	f.Add("list_dir", `{"path":"/tmp"}`, "peer-1")
	f.Add("GetWorkspace", `{}`, "node-2")
	f.Add("workspace", `{"version":1}`, "node-3")
	f.Add("access", `{"op":"relink"}`, "")
	f.Add("answer_approval", `{}`, "\xff\xfe")
	f.Add("unknown-method", `{invalid`, "peer")

	methods := apicatalog.Methods()
	f.Fuzz(func(t *testing.T, methodQuery, payload, nodeOverride string) {
		_ = apicatalog.Filter(methodQuery)
		m, err := apicatalog.Resolve(methodQuery)
		if err != nil {
			if len(methods) > 0 {
				idx := int(uint(len(methodQuery)) % uint(len(methods)))
				m = methods[idx]
			} else {
				return
			}
		}
		msg, err := apicatalog.PrepareRequest(m, []byte(payload), nodeOverride)
		if err != nil {
			return
		}
		if _, err := apicatalog.FormatMessageJSON(msg, false); err != nil {
			t.Fatalf("FormatMessageJSON failed on valid prepared request for %s: %v", m.Name, err)
		}
	})
}
