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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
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

// Runs as the one child of an exec core in TestACPCoreEndpointReattach.
func TestACPCoreEndpointProcess(t *testing.T) {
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

func TestACPCoreEndpointReattach(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "mako-core")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/ironpark/mako/cmd/mako-core").CombinedOutput(); err != nil {
		t.Fatalf("build core: %v: %s", err, out)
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
				a.Command = []string{os.Args[0], "-test.run=^TestACPCoreEndpointProcess$"}
				a.Env = map[string]string{"MAKO_TEST_ACP_TRANSPORT": transport, "MAKO_TEST_ACP_LISTEN": addr, "MAKO_TEST_ACP_DELETES": deleteLog}
			}
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"endpoint": a})
			d.coreBinary = bin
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
			next := restartACPTestDaemon(t, d)
			run, err := next.runDir()
			if err != nil {
				t.Fatal(err)
			}
			live, _, deferred, err := next.reattachCores(t.Context(), run)
			if err != nil || !live[id] || len(deferred) != 0 {
				t.Fatalf("reattach: %v, live=%v, deferred=%v", err, live, deferred)
			}
			restored := next.acpBridge(id)
			defer next.closeAllACPBridges()
			defer next.sessions.closeAll()
			if restored.acpSessionID.Load() != old.acpSessionID.Load() || restored.agentPID != old.agentPID {
				t.Fatal("changed server or session identity across reattach")
			}
			if transport == "remote" && restored.coreMeta.ConnectionID != old.coreMeta.ConnectionID {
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
			// A meta prompt of the recovered run acts for it, until it is
			// closed.
			h := next.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: id}, project, "", nil, "")
			if err := h.actsFor(); err != nil {
				t.Fatalf("a meta prompt of the recovered run: %v", err)
			}
			if err := next.closeSession(id); err != nil {
				t.Fatal(err)
			}
			if h.actsFor() == nil || !next.catalogLimitAt(id, h.gen).cacheOnly {
				t.Error("a meta prompt of the recovered run acts for the session closed")
			}
			if transport == "http" || transport == "unix-http" || transport == "remote" {
				raw, err := os.ReadFile(deleteLog)
				if err != nil || strings.TrimSpace(string(raw)) != restored.coreMeta.ConnectionID {
					t.Fatalf("explicit close DELETE %q: %v", raw, err)
				}
			}
		})
	}
}

// staleStream stands for a stream whose reader went away unseen, as behind
// a proxy or across a dropped network: the server writes on, and what it
// writes once the reader is gone is lost.
type staleStream struct {
	http.ResponseWriter
	gone  context.Context
	taken func()
}

func (w *staleStream) WriteHeader(status int) {
	w.ResponseWriter.WriteHeader(status)
	if status == http.StatusOK && w.taken != nil {
		w.taken()
	}
}

func (w *staleStream) Write(p []byte) (int, error) {
	if w.gone.Err() != nil {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *staleStream) Flush() {
	if w.gone.Err() == nil {
		w.ResponseWriter.(http.Flusher).Flush()
	}
}

// A remote ACP server that did not see the old makod go keeps reading its
// streams to it. Once makod restarts, a reply the server sends before the
// new makod reopens the stream goes to the old reader and is lost, so the
// new makod must reopen each stream before it asks for what comes on it.
func TestACPRemoteReattachPastStaleStreams(t *testing.T) {
	srv := acphttp.NewServer(func(ctx context.Context, tr acpgo.Transport) error { return serveACPTestPeer(ctx, tr, "v2") })
	var (
		restarted atomic.Bool
		mu        sync.Mutex
		taken     = map[string]int{}
	)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if restarted.Load() {
				select {
				case <-time.After(200 * time.Millisecond): // the new makod's streams open late
				case <-r.Context().Done():
					return
				}
			}
			stream := r.Header.Get(acphttp.SessionIDHeader)
			w = &staleStream{
				ResponseWriter: w,
				gone:           r.Context(),
				taken: func() {
					mu.Lock()
					taken[stream]++
					mu.Unlock()
				},
			}
			r = r.WithContext(context.WithoutCancel(r.Context()))
		}
		srv.ServeHTTP(w, r)
	}))
	defer h.Close()
	defer srv.Close()
	a := agentspec.Agent{Protocol: "acp", ACP: &agentspec.ACPSettings{Version: "v2", Transport: "http", Endpoint: h.URL}}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"remote": a})
	d.coreBinary = "unused" // a remote agent runs no core
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	old := d.acpBridge(id)
	waitForWithin(t, 5*time.Second, "initial connection and session streams open", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return taken[""] >= 1 && taken[old.acpSessionID.Load()] >= 1
	})
	d.detachAllACPBridges()
	d.sessions.detachAll()

	restarted.Store(true)
	next := restartACPTestDaemon(t, d)
	run, err := next.runDir()
	if err != nil {
		t.Fatal(err)
	}
	live, _, deferred, err := next.reattachCores(t.Context(), run)
	if err != nil || !live[id] || len(deferred) != 0 {
		t.Fatalf("reattach: %v, live=%v, deferred=%v", err, live, deferred)
	}
	restored := next.acpBridge(id)
	defer next.closeAllACPBridges()
	defer next.sessions.closeAll()
	if restored.coreMeta.ConnectionID != old.coreMeta.ConnectionID {
		t.Fatalf("connection ID changed across reattach: got %q, want %q", restored.coreMeta.ConnectionID, old.coreMeta.ConnectionID)
	}
	if restored.acpSessionID.Load() != old.acpSessionID.Load() {
		t.Fatalf("session ID changed across reattach: got %q, want %q", restored.acpSessionID.Load(), old.acpSessionID.Load())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := restored.setMode(ctx, "code"); err != nil {
		t.Fatalf("set mode on the reattached session: %v", err)
	}
}

// A retained reverse request must outlive the old SDK's cancelled handler.
// Exercise the production detach and Stage 3 paths under the race detector.
func TestACPCoreRestorePendingPermission(t *testing.T) {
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
	core := build("mako-core", "github.com/ironpark/mako/cmd/mako-core")
	mock := build("mockacp", "./testdata/mockacp")
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"scripted": {Protocol: "acp", Command: []string{mock, "--mode", "v1-only", "--scenario", "ask-permission"}, ACP: &agentspec.ACPSettings{Version: "v1"}}})
	d.coreBinary = core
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
	next := restartACPTestDaemon(t, d)
	run, err := next.runDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = corewire.CloseAllInDir(ctx, run, time.Second)
	})
	live, _, deferred, err := next.reattachCores(t.Context(), run)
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
