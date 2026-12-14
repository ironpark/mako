package apicatalog_test

import (
	"context"
	"encoding/json"
	"errors"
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
