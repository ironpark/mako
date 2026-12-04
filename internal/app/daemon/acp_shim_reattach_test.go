package daemon

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

func serveACPTestPeer(ctx context.Context, t acpgo.Transport, version string) error {
	if version == "v1" {
		return acp1.NewAgentSideConnection(func(c *acp1.AgentSideConnection) acp1.Agent {
			return &fakeACPV1Agent{conn: c, sessions: map[acp1.SessionID]bool{}}
		}, t).Start(ctx)
	}
	return acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
		return &fakeACPV2Agent{conn: c, sessions: map[acp2.SessionID]bool{}}
	}, t).Start(ctx)
}

func logACPDeletes(server http.Handler, log string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			_, _ = fmt.Fprintln(f, r.Header.Get(acphttp.ConnectionIDHeader))
			_ = f.Close()
		}
		server.ServeHTTP(w, r)
	})
}

// Runs as the one child of an exec shim in TestACPShimEndpointReattach.
func TestACPShimEndpointProcess(t *testing.T) {
	addr := os.Getenv("MAKO_TEST_ACP_LISTEN")
	if addr == "" {
		return
	}
	transport := os.Getenv("MAKO_TEST_ACP_TRANSPORT")
	network := "tcp"
	if strings.HasPrefix(transport, "unix") {
		network = "unix"
	}
	l, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if network == "tcp" {
		fmt.Fprintf(os.Stderr, "Listening at %s://%s/acp\n", transport, l.Addr())
	}
	serve := func(ctx context.Context, tr acpgo.Transport) error { return serveACPTestPeer(ctx, tr, "v1") }
	if transport == "unix" {
		for {
			c, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			go func() { defer c.Close(); _ = serve(context.Background(), acpgo.NewStdioTransport(c, c)) }()
		}
	}
	server := acphttp.NewServer(serve)
	defer server.Close()
	t.Fatal(http.Serve(l, logACPDeletes(server, os.Getenv("MAKO_TEST_ACP_DELETES"))))
}

func TestACPShimEndpointReattach(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "mako-core")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/ironpark/mako/cmd/mako-core").CombinedOutput(); err != nil {
		t.Fatalf("build shim: %v: %s", err, out)
	}
	for _, transport := range []string{"remote", "http", "ws", "unix", "unix-http"} {
		t.Run(transport, func(t *testing.T) {
			if strings.HasPrefix(transport, "unix") && runtime.GOOS == "windows" {
				t.Skip("unix listener")
			}
			deleteLog := filepath.Join(t.TempDir(), "deletes")
			a := agentspec.Agent{Protocol: "acp", ACP: &agentspec.ACPSettings{Transport: transport, Version: "v1"}}
			if transport == "remote" {
				srv := acphttp.NewServer(func(ctx context.Context, tr acpgo.Transport) error { return serveACPTestPeer(ctx, tr, "v2") })
				h := httptest.NewServer(logACPDeletes(srv, deleteLog))
				defer h.Close()
				defer srv.Close()
				a.ACP.Version, a.ACP.Transport, a.ACP.Endpoint = "v2", "http", h.URL
			} else {
				var addr string
				if strings.HasPrefix(transport, "unix") {
					dir, err := os.MkdirTemp("", "acps-")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.RemoveAll(dir) })
					addr = filepath.Join(dir, "a.sock")
					a.ACP.Endpoint = addr
				} else {
					addr = "127.0.0.1:0"
					a.ACP.Endpoint = transport + "://" + addr + "/acp"
				}
				a.Command = []string{os.Args[0], "-test.run=^TestACPShimEndpointProcess$"}
				a.Env = map[string]string{"MAKO_TEST_ACP_TRANSPORT": transport, "MAKO_TEST_ACP_LISTEN": addr, "MAKO_TEST_ACP_DELETES": deleteLog}
			}
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"endpoint": a})
			d.shimBinary = bin
			s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "endpoint", Project: project})
			if err != nil {
				t.Fatal(err)
			}
			id := s.ID()
			entry, _ := d.savedEntry(id)
			old := d.acpBridge(id)
			if old == nil || entry.Intent != "live" || (entry.RunID == "") != (transport == "remote") {
				t.Fatalf("missing durable endpoint owner: %+v", entry)
			}
			if transport == "http" || transport == "unix-http" || transport == "remote" {
				if entry.ACP.ConnectionID == "" {
					t.Fatal("missing HTTP connection ID")
				}
			}
			d.detachAllACPBridges()
			d.sessions.detachAll()
			if _, err := os.Stat(deleteLog); !os.IsNotExist(err) {
				t.Fatalf("HTTP DELETE on detach: %v", err)
			}
			next := New(d.config(), d.log)
			next.ctx, next.dir, next.shimBinary = t.Context(), d.dir, bin
			if err := next.loadSessions(d.dir); err != nil {
				t.Fatal(err)
			}
			run, err := next.runDir()
			if err != nil {
				t.Fatal(err)
			}
			live, _, deferred, err := next.reattachShims(t.Context(), run)
			if err != nil || !live[id] || len(deferred) != 0 {
				t.Fatalf("reattach: %v, live=%v, deferred=%v", err, live, deferred)
			}
			restored := next.acpBridge(id)
			defer next.closeAllACPBridges()
			defer next.sessions.closeAll()
			if restored.acpSessionID != old.acpSessionID || restored.agentPID != old.agentPID {
				t.Fatal("changed server or session identity across reattach")
			}
			if transport == "remote" && restored.shimMeta.ConnectionID != old.shimMeta.ConnectionID {
				t.Fatal("lost retained HTTP connection")
			}
			if restored.protoVersion == "v1" {
				if restored.v1Sess == nil {
					t.Fatal("missing v1 session")
				}
				if err := restored.setMode(t.Context(), "plan"); err != nil {
					t.Fatal(err)
				}
			} else if err := restored.setMode(t.Context(), "code"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(deleteLog); !os.IsNotExist(err) {
				t.Fatal("unexpected HTTP DELETE before explicit close")
			}
			if err := restored.Close(); err != nil {
				t.Fatal(err)
			}
			if transport == "http" || transport == "unix-http" || transport == "remote" {
				raw, err := os.ReadFile(deleteLog)
				if err != nil || strings.TrimSpace(string(raw)) != restored.shimMeta.ConnectionID {
					t.Fatalf("explicit close DELETE %q: %v", raw, err)
				}
			}
		})
	}
}

// A retained reverse request must outlive the old SDK's cancelled handler.
// Exercise the production detach and Stage 3 paths under the race detector.
func TestACPShimRestorePendingPermission(t *testing.T) {
	dir := t.TempDir()
	build := func(name, pkg string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if runtime.GOOS == "windows" {
			path += ".exe"
		}
		if out, err := exec.Command("go", "build", "-o", path, pkg).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v: %s", pkg, err, out)
		}
		return path
	}
	shim := build("mako-core", "github.com/ironpark/mako/cmd/mako-core")
	mock := build("mockacp", "./testdata/mockacp")
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"scripted": {Protocol: "acp", Command: []string{mock, "--mode", "v1-only", "--scenario", "ask-permission"}, ACP: &agentspec.ACPSettings{Version: "v1"}}})
	d.shimBinary = shim
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "scripted", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.sendToSession(t.Context(), s, "ask", []byte{'\r'}); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 5*time.Second, "pending permission", func() bool { return s.Info().GetApproval() != nil })
	id := s.ID()
	d.detachAllACPBridges()
	d.sessions.detachAll()
	next := New(d.config(), d.log)
	next.dir, next.ctx, next.shimBinary = d.dir, t.Context(), shim
	if err = next.loadSessions(next.dir); err != nil {
		t.Fatal(err)
	}
	run, err := next.runDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = shimwire.CloseAllInDir(ctx, run, time.Second)
	})
	live, _, deferred, err := next.reattachShims(t.Context(), run)
	if err != nil || !live[id] || len(deferred) != 0 {
		t.Fatalf("permission recovery: %v %v %v", live, deferred, err)
	}
	b := next.acpBridge(id)
	s = b.session()
	defer func() { _ = s.Close(); next.waitSessionCleanup(s) }()
	waitForWithin(t, 5*time.Second, "restored permission", func() bool { return s.Info().GetApproval() != nil })
	if err = next.approvals.answer(id, &protocol.AnswerApproval{ApprovalId: s.Info().GetApproval().GetId(), Decision: protocol.DecisionAllow}); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 5*time.Second, "orphan turn completion", func() bool { return s.Info().GetStatus() == protocol.AgentDone })
	raw, err := os.ReadFile(s.TranscriptPath())
	if err != nil || strings.Count(string(raw), "selected:allow-once") != 1 {
		t.Fatalf("unexpected resumed transcript: %s, %v", raw, err)
	}
}
