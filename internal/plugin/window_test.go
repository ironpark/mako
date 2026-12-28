package plugin

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

func requireHostCode(t *testing.T, err error, code ErrorCode) {
	t.Helper()
	e, ok := errors.AsType[*HostError](err)
	if !ok || e.Code != code {
		t.Fatalf("got %v, want HostError %s", err, code)
	}
}

func TestTypedWindowIntents(t *testing.T) {
	t.Parallel()
	m := New(Config{DataDir: t.TempDir(), Sessions: func() []*protocol.SessionInfo {
		return []*protocol.SessionInfo{{Id: "s", NodeId: "peer"}}
	}})
	defer m.stop()
	p := newPlugin(m, "demo")
	p.bundled = true
	p.v = &version{man: &Manifest{Permissions: []string{hostapi.PermSessionsRead, hostapi.PermSessionsWrite},
		Blocks: []BlockDecl{{ID: "ui", Title: "Panel", Slots: []string{"tab"}}}}}
	h := &host{p: p}
	const folder = "/repo"
	key := instanceKey("ui", protocol.FolderScope("peer", folder))
	ctx := WithPeerOrigin(t.Context())
	open := func(intent *protocol.PluginOpen) *protocol.PluginDone {
		return &protocol.PluginDone{Open: []*protocol.PluginOpen{intent}}
	}
	tests := []struct {
		id   string
		run  func(context.Context) error
		want *protocol.PluginDone
	}{
		{cmdOpenURL, func(c context.Context) error {
			return windowErr(h.WindowOpenUrl(c, &hostapi.OpenUrlRequest{Url: "https://example.org/a"}))
		}, &protocol.PluginDone{OpenUrl: "https://example.org/a"}},
		{cmdToast, func(c context.Context) error {
			return windowErr(h.WindowToast(c, &hostapi.ToastRequest{Message: "  hello "}))
		}, &protocol.PluginDone{Toast: "hello"}},
		{cmdCopyText, func(c context.Context) error {
			return windowErr(h.WindowCopyText(c, &hostapi.CopyTextRequest{Text: "a"}))
		}, &protocol.PluginDone{CopyText: "a"}},
		{cmdOpenDiff, func(c context.Context) error {
			return windowErr(h.WindowOpenDiff(c, &hostapi.OpenDiffRequest{Path: "x.go", Added: 2, Preview: true}))
		}, open(&protocol.PluginOpen{Kind: "diff", Node: "peer", Folder: folder, Path: "x.go", Added: 2, Preview: true})},
		{cmdSearchDiff, func(c context.Context) error { return windowErr(h.WindowSearchDiff(c, &hostapi.SearchDiffRequest{})) }, open(&protocol.PluginOpen{Kind: "search_diff", Node: "peer", Folder: folder})},
		{cmdOpenFile, func(c context.Context) error {
			return windowErr(h.WindowOpenFile(c, &hostapi.OpenFileRequest{Path: "/repo/x.go", Line: 2}))
		}, open(&protocol.PluginOpen{Kind: "file", Node: "peer", Path: "/repo/x.go", Line: 2})},
		{cmdOpenForge, func(c context.Context) error {
			return windowErr(h.WindowOpenForge(c, &hostapi.OpenForgeRequest{Kind: hostapi.ForgeView_FORGE_VIEW_PR, Number: 4}))
		}, open(&protocol.PluginOpen{Kind: "pr", Node: "peer", Folder: folder, Number: 4})},
		{cmdShowRepository, func(c context.Context) error {
			return windowErr(h.WindowShowRepository(c, &hostapi.ShowRepositoryRequest{Node: "peer", Folder: folder}))
		}, open(&protocol.PluginOpen{Kind: "repo", Node: "peer", Folder: folder})},
		{cmdCreatePullRequest, func(c context.Context) error {
			return windowErr(h.WindowCreatePullRequest(c, &hostapi.CreatePullRequestRequest{}))
		}, open(&protocol.PluginOpen{Kind: "create_pr", Node: "peer", Folder: folder})},
		{cmdOpenTab, func(c context.Context) error {
			return windowErr(h.WindowOpenTab(c, &hostapi.OpenTabRequest{Block: "ui", Params: map[string]string{"a": "1"}}))
		}, open(&protocol.PluginOpen{Kind: "tab", Block: "plugin:demo/ui", Key: "default", Title: "Panel", Params: `{"a":"1"}`})},
		{cmdCloseTab, func(c context.Context) error {
			return windowErr(h.WindowCloseTab(c, &hostapi.CloseTabRequest{Block: "ui", Key: "x"}))
		}, open(&protocol.PluginOpen{Kind: "close_tab", Block: "plugin:demo/ui", Key: "x"})},
		{cmdOpenSession, func(c context.Context) error {
			return windowErr(h.WindowOpenSession(c, &hostapi.OpenSessionRequest{SessionId: "s"}))
		}, open(&protocol.PluginOpen{Kind: "session", Node: "peer", Key: "s"})},
		{cmdNewSession, func(c context.Context) error {
			return windowErr(h.WindowNewSession(c, &hostapi.NewSessionRequest{Prompt: "work", Branch: "topic"}))
		}, open(&protocol.PluginOpen{Kind: "new_session", Node: "peer", Folder: folder, Text: "work", Branch: "topic"})},
		{cmdDraftMessage, func(c context.Context) error {
			return windowErr(h.WindowDraftMessage(c, &hostapi.DraftMessageRequest{Text: "hello"}))
		}, open(&protocol.PluginOpen{Kind: "draft_message", Text: "hello"})},
	}
	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			if tc.id != cmdToast {
				c, revoke := p.bindInvocation(ctx, invocationContext{MountKey: key})
				requireHostCode(t, tc.run(c), ErrGestureRequired)
				revoke()
			}
			c, revoke := p.bindInvocation(ctx, invocationContext{MountKey: key, Gesture: tc.id != cmdToast})
			defer revoke()
			if err := tc.run(c); err != nil {
				t.Fatal(err)
			}
			if got := p.drainEffects(); !proto.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWindowAggregateIntentLimit(t *testing.T) {
	t.Parallel()
	p := &plugin{}
	h := &host{p: p}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	if _, err := h.WindowOpenUrl(ctx, &hostapi.OpenUrlRequest{Url: "file:///tmp"}); err == nil {
		t.Fatal("invalid URL accepted")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := range 32 {
		wg.Go(func() {
			switch i % 4 {
			case 0:
				errs <- windowErr(h.WindowOpenUrl(ctx, &hostapi.OpenUrlRequest{Url: "https://example.org"}))
			case 1:
				errs <- windowErr(h.WindowToast(ctx, &hostapi.ToastRequest{Message: "hello"}))
			case 2:
				errs <- windowErr(h.WindowCopyText(ctx, &hostapi.CopyTextRequest{Text: "copy"}))
			case 3:
				errs <- windowErr(h.WindowShowRepository(ctx, &hostapi.ShowRepositoryRequest{}))
			}
		})
	}
	wg.Wait()
	close(errs)
	var accepted int
	for err := range errs {
		if err == nil {
			accepted++
		} else {
			requireHostCode(t, err, ErrQuotaExceeded)
		}
	}
	if want := maxPluginIntents + 8; accepted != want {
		t.Fatalf("accepted %d, want %d including eight toasts", accepted, want)
	}
	revoke()
	c, finish := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	defer finish()
	if _, err := h.WindowCopyText(c, &hostapi.CopyTextRequest{Text: "new"}); err != nil {
		t.Fatal(err)
	}
}

func TestInvocationGesturePolicy(t *testing.T) {
	t.Parallel()
	p := &plugin{}
	ctx := t.Context()
	if err := checkGesture(ctx, GestureNone); err != nil {
		t.Fatal(err)
	}
	requireHostCode(t, checkGesture(ctx, GestureAny), ErrGestureRequired)
	for _, peer := range []bool{false, true} {
		parent := ctx
		if peer {
			parent = WithPeerOrigin(parent)
		}
		c, revoke := p.bindInvocation(parent, invocationContext{Gesture: true})
		if err := checkGesture(c, GestureAny); err != nil {
			t.Fatal(err)
		}
		err := checkGesture(c, GestureLocal)
		if peer {
			requireHostCode(t, err, ErrGestureRequired)
			if ClassifyHostError(err).Reason != "local_gesture_required" {
				t.Fatalf("unexpected gesture denial: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		revoke()
		requireHostCode(t, checkGesture(c, GestureAny), ErrGestureRequired)
	}
	expired, revoke := p.bindInvocation(ctx, invocationContext{Gesture: true, ExpiresAt: time.Now().Add(-time.Second)})
	defer revoke()
	requireHostCode(t, checkGesture(expired, GestureAny), ErrGestureRequired)
}

func TestClassifyHostError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		code ErrorCode
	}{
		{context.Canceled, ErrCanceled}, {context.DeadlineExceeded, ErrTimeout},
		{errors.New("unspecified"), ErrInternal},
	} {
		wrapped := fmt.Errorf("host call: %w", tc.err)
		got := ClassifyHostError(wrapped)
		if got.Code != tc.code || !errors.Is(got, tc.err) || got.Error() != wrapped.Error() {
			t.Errorf("classifying %v: %+v", wrapped, got)
		}
	}
	original := &HostError{Code: ErrRateLimited, Reason: "forge", Message: "busy", RetryAfterMs: 60}
	var detail interface {
		HostErrorCode() string
		HostErrorReason() string
		HostErrorMessage() string
		HostErrorRetryAfterMs() uint32
	}
	if !errors.As(fmt.Errorf("wrapped: %w", original), &detail) || detail.HostErrorCode() != "rate_limited" || detail.HostErrorReason() != "forge" || detail.HostErrorMessage() != "busy" || detail.HostErrorRetryAfterMs() != 60 {
		t.Fatal("structured fields missing across error boundary")
	}
	if ClassifyHostError(fmt.Errorf("wrapped: %w", original)) != original || ClassifyHostError(nil) != nil {
		t.Fatal("lost structured error identity or nil")
	}
}

func TestRateLimitRetry(t *testing.T) {
	t.Parallel()
	now := time.Unix(100, 0)
	r := newRateLimit(2, time.Second)
	r.now = func() time.Time { return now }
	if !r.take() {
		t.Fatal("initial take refused")
	}
	now = now.Add(250 * time.Millisecond)
	if ok, retry := r.takeWithRetry(); !ok || retry != 0 {
		t.Fatalf("second take: %v, %v", ok, retry)
	}
	ok, retry := r.takeWithRetry()
	if ok || retry < 750*time.Millisecond || retry > 751*time.Millisecond {
		t.Fatalf("full window: %v, %v", ok, retry)
	}
	ms := rateLimited(retry, "limited").RetryAfterMs
	if d := time.Duration(ms) * time.Millisecond; d < retry || d >= retry+time.Millisecond {
		t.Errorf("retry %s encoded as %d ms", retry, ms)
	}
	now = now.Add(retry)
	if ok, _ := r.takeWithRetry(); !ok {
		t.Fatal("advertised retry was too early")
	}
}

func TestPluginOwnershipGenerations(t *testing.T) {
	t.Parallel()
	m := New(Config{DataDir: t.TempDir()})
	defer m.stop()
	p := newPlugin(m, "demo")
	m.plugins[p.id] = p
	p.v = &version{man: &Manifest{Permissions: []string{hostapi.PermSessionsRead}}}
	id, auth := p.currentInstallID(), p.currentAuthEpoch()
	if id == 0 || !p.fencedAuth(id, auth) {
		t.Fatal("initial ownership fence")
	}
	for _, op := range []string{protocol.PluginGrant, protocol.PluginDeny, protocol.PluginGrant} {
		if _, err := m.Act(t.Context(), &protocol.PluginAction{PluginId: p.id, Op: op}); err != nil {
			t.Fatal(err)
		}
		if p.fencedAuth(id, auth) || p.currentAuthEpoch() <= auth {
			t.Fatalf("%s kept auth epoch %d", op, auth)
		}
		auth = p.currentAuthEpoch()
	}

	gen := p.openRuntimeData()
	if gen == 0 || gen != p.currentRuntimeGen() {
		t.Fatal("start did not open a generation")
	}
	p.closeRuntime()
	if p.currentRuntimeGen() <= gen {
		t.Fatal("close kept runtime generation")
	}

	key, _, _ := p.subscribe("ui", "", "", View{})
	first := p.inst[key].mountGen
	p.subscribe("ui", "", "", View{})
	p.unsubscribe(key, View{})
	if first == 0 || p.inst[key].mountGen != first {
		t.Fatal("one continuous mount changed generations")
	}
	p.unsubscribe(key, View{})
	p.subscribe("ui", "", "", View{})
	if p.inst[key].mountGen <= first {
		t.Fatal("remount kept mount generation")
	}
	if err := p.disown(); err != nil {
		t.Fatal(err)
	}
	if p.currentInstallID() == 0 || p.currentInstallID() == id || p.fencedAuth(id, auth) {
		t.Fatal("disown kept ownership")
	}
}

// A real qngg.Async bridge call from load waits until the event's host call
// arrives. Channels fix the ordering independently of goroutine scheduling.
func TestDetachedQuickJSInvocation(t *testing.T) {
	t.Parallel()
	m := New(Config{DataDir: t.TempDir(), Limits: testLimits})
	defer m.stop()
	p := newPlugin(m, "detached")
	v := &version{man: &Manifest{ID: p.id, Entry: "main.js", Blocks: []BlockDecl{{ID: "ui", Slots: []string{"tab"}}}},
		src: map[string]string{"main.js": `export default {
		  activate(mako) {
		    mako.blocks.register("ui", {
		      async load(s,ctx) {
		        void mako.window.openUrl({url:"https://example.org"}).catch(() => {});
		        await mako.log.write({level:"info",message:"started"});
		      },
		      on: {tap(s,ctx) { return ctx.window.copyText({text:"event"}); }},
		      render(s,ui) { return ui.text("test"); }
		    });
		  }
		};`}, order: []string{"main.js"}}
	p.v = v
	loadKey, _, _ := p.subscribe("ui", "project:load", "", View{})
	eventKey, _, _ := p.subscribe("ui", "project:event", "", View{})
	loadStarted := make(chan struct{})
	eventEntered := make(chan struct{})
	loadResult := make(chan error, 1)
	stop := make(chan struct{})
	defer close(stop)
	var loadRecord, eventRecord invocationContext
	bridge := func(ctx context.Context, method string, req []byte, token string) ([]byte, error) {
		switch {
		case method == "log.write":
			select {
			case <-loadStarted:
				return []byte(`{"ok":true,"value":{}}`), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case method == "window.openUrl":
			loadRecord, _ = invocationFromContext(ctx)
			if !IsPeerOrigin(ctx) {
				loadResult <- fmt.Errorf("peer-originated invocation ctx lost IsPeerOrigin")
				return nil, context.Canceled
			}
			close(loadStarted)
			select {
			case <-eventEntered:
			case <-stop:
				return nil, context.Canceled
			}
			if in, ok := invocationFromContext(ctx); ok || in.MountKey != "" || in.Gesture || in.PeerOrigin {
				loadResult <- fmt.Errorf("detached call inherited authority: %+v", in)
				return nil, context.Canceled
			}
			_, err := p.bridge(ctx, method, req, token)
			loadResult <- err
			return nil, err
		default:
			eventRecord, _ = invocationFromContext(ctx)
			if IsPeerOrigin(ctx) {
				return nil, fmt.Errorf("local invocation ctx unexpectedly marked IsPeerOrigin")
			}
			close(eventEntered)
			select {
			case err := <-loadResult:
				if e := ClassifyHostError(err); e == nil || (e.Code != ErrGestureRequired && e.Code != ErrCanceled) {
					return nil, fmt.Errorf("load result: %v", err)
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return p.bridge(ctx, method, req, token)
		}
	}
	rt, err := startRuntime(t.Context(), v, testLimits, bridge)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()
	p.rt = rt
	if _, err := p.invoke("activate", false); err != nil {
		t.Fatal(err)
	}
	p.setPeerOrigin(true)
	p.setActiveInstance(loadKey)
	if _, err := p.invoke("load", false, "ui", "", "{}"); err != nil {
		t.Fatal(err)
	}
	p.setPeerOrigin(false)
	p.setActiveInstance(eventKey)
	if _, err := p.invoke("event", true, "ui", "", "{}", "tap", "[]", "{}"); err != nil {
		t.Fatal(err)
	}
	if loadRecord.ID == 0 || loadRecord.Gesture || !loadRecord.PeerOrigin || loadRecord.MountKey != loadKey || loadRecord.MountGen != p.inst[loadKey].mountGen {
		t.Fatalf("load record %+v", loadRecord)
	}
	if eventRecord.ID <= loadRecord.ID || !eventRecord.Gesture || eventRecord.PeerOrigin || eventRecord.MountKey != eventKey || eventRecord.MountGen != p.inst[eventKey].mountGen {
		t.Fatalf("event record %+v", eventRecord)
	}
	if got := p.drainEffects(); got.CopyText != "event" || got.OpenUrl != "" {
		t.Fatalf("event effects: %v", got)
	}
}

// Even an admitted gesture can be revoked while a window request consults
// the session list. Its effect must never land in the next response.
func TestWindowRevokeDuringValidation(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	m := New(Config{DataDir: t.TempDir(), Sessions: func() []*protocol.SessionInfo {
		close(entered)
		<-release
		return []*protocol.SessionInfo{{Id: "s"}}
	}})
	defer m.stop()
	p := newPlugin(m, "demo")
	p.bundled = true
	p.v = &version{man: &Manifest{Permissions: []string{hostapi.PermSessionsRead}}}
	h := &host{p: p}
	old, revoke := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	result := make(chan error, 1)
	go func() { result <- windowErr(h.WindowOpenSession(old, &hostapi.OpenSessionRequest{SessionId: "s"})) }()
	<-entered
	revoke()
	current, finish := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	defer finish()
	close(release)
	requireHostCode(t, <-result, ErrCanceled)
	if _, err := h.WindowCopyText(current, &hostapi.CopyTextRequest{Text: "new"}); err != nil {
		t.Fatal(err)
	}
	if got := p.drainEffects(); len(got.Open) != 0 || got.CopyText != "new" {
		t.Fatalf("cross-invocation effects: %v", got)
	}
}

func TestWindowRateLimitResponse(t *testing.T) {
	t.Parallel()
	m := New(Config{DataDir: t.TempDir()})
	defer m.stop()
	p := newPlugin(m, "demo")
	p.bundled = true
	p.v = &version{man: &Manifest{Permissions: []string{hostapi.PermForgeRead}}}
	p.rates.forgeList = newRateLimit(1, time.Minute)
	p.rates.forgeList.now = func() time.Time { return time.Unix(100, 0) }
	c, revoke := p.bindInvocation(t.Context(), invocationContext{Gesture: true, MountKey: instanceKey("ui", protocol.FolderScope("", "/repo"))})
	defer revoke()
	h := &host{p: p}
	req := &hostapi.NewSessionRequest{Pull: 4}
	if _, err := h.WindowNewSession(c, req); err != nil {
		t.Fatal(err)
	}
	_, err := h.WindowNewSession(c, req)
	requireHostCode(t, err, ErrRateLimited)
	if ms := ClassifyHostError(err).RetryAfterMs; ms < 60_000 || ms > 60_001 {
		t.Fatalf("forge retry %d ms", ms)
	}
}

func windowErr[T any](_ T, err error) error { return err }
