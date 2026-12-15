package gui

import (
	"context"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// secretApproval is an approval of the kind request_secret asks, sealed to
// key, with the daemon's own context as the daemon fills it in.
func secretApproval(t *testing.T, id string, key *ecdh.PrivateKey) *protocol.Approval {
	t.Helper()
	input, _ := json.MarshalIndent(map[string]any{
		"name": "GitHub token", "prompt": "To push the release tag.\nScopes: repo", "env": "GITHUB_TOKEN",
		"node_name": "studio", "session_name": "release", "agent": "claude", "project": "/src/mako",
		"sandboxed": true, "ttl_seconds": 300, "single_use": true,
	}, "", "  ")
	a := &protocol.Approval{Id: id, Tool: "request_secret", Kind: protocol.ToolSecret, Detail: "GitHub token", Input: string(input)}
	if key != nil {
		a.SecretPub = key.PublicKey().Bytes()
	}
	return a
}

// fakeSecretDaemon is a daemon that answers a window's hello, and its
// answers to approvals as answer says, recording them, and the listings,
// watches and subscriptions it is asked for.
type fakeSecretDaemon struct {
	sock   string
	answer func(*protocol.AnswerApproval) error

	mu      sync.Mutex
	answers []*protocol.AnswerApproval
	lists   []*protocol.ListSessions
	watches []*protocol.Watch
}

func startFakeSecretDaemon(t *testing.T, answer func(*protocol.AnswerApproval) error) *fakeSecretDaemon {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fake daemon test runs on unix")
	}
	dir, err := os.MkdirTemp("", "mk-secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	fd := &fakeSecretDaemon{sock: sock, answer: answer}
	reply := func(c net.Conn, typ protocol.Type, id string, msg proto.Message) {
		if env, err := protocol.Encode(typ, id, msg); err == nil {
			_ = protocol.WriteFrame(c, env, false)
		}
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					env, err := protocol.ReadFrame(c)
					if err != nil {
						return
					}
					switch env.Type() {
					case protocol.TypeHello:
						reply(c, protocol.TypeWelcome, env.GetId(), &protocol.Welcome{Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
					case protocol.TypeListNodes:
						reply(c, protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{{Id: "local", Name: "local", Revision: protocol.Revision}}})
					case protocol.TypeListSess:
						fd.mu.Lock()
						fd.lists = append(fd.lists, proto.CloneOf(env.GetListSessions()))
						fd.mu.Unlock()
						reply(c, protocol.TypeSessions, env.GetId(), &protocol.Sessions{})
					case protocol.TypeWatch:
						fd.mu.Lock()
						fd.watches = append(fd.watches, proto.CloneOf(env.GetWatch()))
						fd.mu.Unlock()
					case protocol.TypeAnswerApproval:
						req := proto.CloneOf(env.GetAnswerApproval())
						fd.mu.Lock()
						fd.answers = append(fd.answers, req)
						fd.mu.Unlock()
						if err := fd.answer(req); err != nil {
							_ = protocol.WriteError(c, env.GetId(), err)
							continue
						}
						reply(c, protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{Id: req.GetSessionId(), State: protocol.StateRunning})
					default:
						_ = protocol.WriteError(c, env.GetId(), errors.New("not here"))
					}
				}
			}(conn)
		}
	}()
	return fd
}

func (fd *fakeSecretDaemon) gotAnswers() []*protocol.AnswerApproval {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return slices.Clone(fd.answers)
}

// secretModel is a window linked to fd, with session s waiting on a.
func secretModel(t *testing.T, fd *fakeSecretDaemon, a *protocol.Approval) *model {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}})
	if fd != nil {
		m.link.setDaemon(fd.sock)
		m.link.setLinked(true)
		t.Cleanup(func() { m.link.hangUp() })
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/src/mako", State: protocol.StateRunning, Approval: a}})
	return m
}

// frameUntil frames p until done, for up to three seconds.
func frameUntil(t *testing.T, p *ggui.Probe, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		p.Frame()
		if done() {
			return
		}
	}
	t.Fatal("timed out")
}

// What the agent wrote is read without controls or direction marks, and
// what mako says of who asks comes from the daemon's fields.
func TestASecretRequestReads(t *testing.T) {
	useEnglish(t)
	a := secretApproval(t, "a1", nil)
	r := readSecretRequest(a)
	if r.Name != "GitHub token" || r.Prompt != "To push the release tag.\nScopes: repo" || r.Env != "GITHUB_TOKEN" {
		t.Fatalf("read %+v", r)
	}
	if got := strings.Join(r.trusted(), " · "); got != "studio · release · claude · mako · kept 5 min · used once · sandboxed" {
		t.Fatalf("trusted %q", got)
	}
	in, _ := json.Marshal(map[string]any{"name": "Git\u202eHub\x1b[2J\ttoken", "prompt": "a\u2066b\nc\x00d", "ttl_seconds": 90})
	r = readSecretRequest(&protocol.Approval{Kind: protocol.ToolSecret, Input: string(in)})
	if r.Name != "GitHub[2J token" || r.Prompt != "ab\ncd" {
		t.Fatalf("cleaned %+v", r)
	}
	if got := r.trusted(); !slices.Equal(got, []string{"kept 90 s"}) {
		t.Fatalf("trusted %q", got)
	}
	if r := readSecretRequest(&protocol.Approval{Kind: protocol.ToolSecret, Detail: "Token", Input: "{"}); r.Name != "Token" {
		t.Fatalf("a request that does not read is named %q", r.Name)
	}
}

// A secret is never allowed in a batch, nor by the keyboard: its allow
// takes typing in Chat's card. The keyboard's deny declines it.
func TestASecretIsNeverAllowedWithoutOne(t *testing.T) {
	if isBatchSafeApproval(&protocol.Approval{Id: "a", Tool: "request_secret", Kind: protocol.ToolSecret}) {
		t.Fatal("a secret is batch-safe")
	}
	key, _ := secretseal.NewKey()
	fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error { return nil })
	a := secretApproval(t, "a1", key)
	m := secretModel(t, fd, a)
	signal.Set(m.layout.Selected, "s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 600))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	m.askBatchApproveAll(collectInboxItems(signal.Peek(m.sessions.Sessions), nil), nil)
	if c := signal.Peek(m.overlays.Confirmation); c.Title != "" {
		t.Fatalf("a batch allow was offered: %q", c.Title)
	}
	m.answerSelected(protocol.DecisionAllow)
	time.Sleep(100 * time.Millisecond)
	p.Frame()
	if got := fd.gotAnswers(); len(got) != 0 {
		t.Fatalf("the keyboard's allow answered %v", got)
	}
	if s, _ := m.session("s"); s.GetApproval().GetId() != "a1" {
		t.Fatal("the keyboard's allow took the card away")
	}
	m.answerSelected(protocol.DecisionDeny)
	frameUntil(t, p, func() bool { return len(fd.gotAnswers()) == 1 })
	if got := fd.gotAnswers()[0]; got.GetDecision() != protocol.DecisionDeny || len(got.GetSecret()) != 0 {
		t.Fatalf("the keyboard's deny answered %v", got)
	}
}

// Chat's card shows what mako says of who asks apart from what the agent
// wrote, a hidden field, and only a send and a decline: no terminal, no
// allow without the secret.
func TestTheSecretCard(t *testing.T) {
	key, _ := secretseal.NewKey()
	m := secretModel(t, nil, secretApproval(t, "a1", key))
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "studio"}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 700))
	defer p.Close()
	p.Frame()
	sem := p.Semantics()
	for _, want := range []string{"The agent asks for a secret", "studio · release · claude · mako · kept 5 min · used once · sandboxed",
		"The agent's reason", "GitHub token", "To push the release tag.", "For $GITHUB_TOKEN", "Send secret", "Decline", "Type on several lines"} {
		if !strings.Contains(sem.String(), want) {
			t.Errorf("the card has no %q:\n%s", want, sem)
		}
	}
	for _, not := range []string{"In terminal", "Answer in the terminal", "Allow", "Why not"} {
		if _, ok := sem.Find(ggui.RoleButton, not); ok {
			t.Errorf("the card offers %q", not)
		}
		if _, ok := sem.Find(ggui.RoleTextField, not); ok {
			t.Errorf("the card has a field %q", not)
		}
	}
	if send, ok := sem.Find(ggui.RoleButton, "Send secret"); !ok || !send.Disabled {
		t.Fatalf("send is offered with nothing typed: %+v", send)
	}
	// The card takes the height it needs, not the pane's.
	for _, name := range []string{"Send secret", "Decline"} {
		if b, _ := sem.Find(ggui.RoleButton, name); b.Rect.Size.H == 0 || b.Rect.Origin.Y > 500 {
			t.Errorf("%s is laid out at %v", name, b.Rect)
		}
	}
	d := m.secretDraftOf("s", signal.Peek(m.approvalOfSession("s")))
	signal.Set(d.text, "hunter22")
	p.Frame()
	sem = p.Semantics()
	if strings.Contains(sem.String(), "hunter22") {
		t.Fatalf("the secret shows:\n%s", sem)
	}
	field, ok := sem.Find(ggui.RoleTextField, "Secret")
	if !ok || field.Value != strings.Repeat("•", 8) {
		t.Fatalf("the field shows %q", field.Value)
	}
	if send, _ := sem.Find(ggui.RoleButton, "Send secret"); send.Disabled {
		t.Fatal("send is not offered once typed")
	}
	// On several lines, what was typed stays.
	signal.Set(d.multiline, true)
	p.Frame()
	if field, ok := p.Semantics().Find(ggui.RoleTextField, "Secret"); !ok || field.Value != strings.Repeat("•", 8) {
		t.Fatalf("on several lines the field shows %q", field.Value)
	}

	// A request without a key can only be declined.
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", State: protocol.StateRunning, Approval: secretApproval(t, "a2", nil)}})
	p.Frame()
	sem = p.Semantics()
	if _, ok := sem.Find(ggui.RoleTextField, "Secret"); ok || !strings.Contains(sem.String(), "no key to seal") {
		t.Fatalf("a request without a key:\n%s", sem)
	}
	if _, ok := m.overlays.secretDrafts[secretDraftKey("s", "a1")]; ok {
		t.Fatal("the draft of a request gone is kept")
	}
}

// Sent, the secret is sealed to the request's key, for its session and
// approval, and the card stays, sending, until the daemon takes it; then
// what was typed is cleared and the card goes.
func TestASecretIsSealedAndWaitsForTheDaemon(t *testing.T) {
	key, _ := secretseal.NewKey()
	release := make(chan struct{})
	fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error { <-release; return nil })
	m := secretModel(t, fd, secretApproval(t, "a1", key))
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 700))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	d := m.secretDraftOf("s", signal.Peek(m.approvalOfSession("s")))
	signal.Set(d.text, "hunter22")
	p.Frame()
	p.Tap("Send secret")
	frameUntil(t, p, func() bool { return len(fd.gotAnswers()) == 1 })
	sem := p.Semantics()
	if send, ok := sem.Find(ggui.RoleButton, "Sending…"); !ok || !send.Disabled {
		t.Fatalf("no disabled Sending… while the daemon answers:\n%s", sem)
	}
	if s, _ := m.session("s"); s.GetApproval().GetId() != "a1" {
		t.Fatal("the card went before the daemon took the secret")
	}
	got := fd.gotAnswers()[0]
	if got.GetDecision() != protocol.DecisionAllow || got.GetSessionId() != "s" || got.GetApprovalId() != "a1" {
		t.Fatalf("answered %v", got)
	}
	if strings.Contains(string(got.GetSecret()), "hunter22") {
		t.Fatal("the secret went unsealed")
	}
	plain, err := secretseal.Open(key, "s", "a1", got.GetSecret())
	if err != nil || string(plain) != "hunter22" {
		t.Fatalf("opened %q, %v", plain, err)
	}
	if _, err := secretseal.Open(key, "s", "a2", got.GetSecret()); err == nil {
		t.Fatal("the secret opens for another request")
	}
	close(release)
	frameUntil(t, p, func() bool { s, _ := m.session("s"); return s.GetApproval() == nil })
	if signal.Get(d.text) != "" {
		t.Fatal("what was typed was kept")
	}
	if len(m.overlays.secretDrafts) != 0 {
		t.Fatalf("drafts kept: %v", m.overlays.secretDrafts)
	}
}

// A secret the daemon refuses stays typed, with why under it, which never
// holds what was typed.
func TestARefusedSecretStaysTyped(t *testing.T) {
	key, _ := secretseal.NewKey()
	fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error {
		return errors.New("the secret hunter22 could not be read; try again")
	})
	m := secretModel(t, fd, secretApproval(t, "a1", key))
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 700))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	d := m.secretDraftOf("s", signal.Peek(m.approvalOfSession("s")))
	signal.Set(d.text, "hunter22")
	m.answerSecretApproval("s", signal.Peek(m.approvalOfSession("s")))
	frameUntil(t, p, func() bool { return signal.Get(d.err) != "" })
	if signal.Get(d.text) != "hunter22" || signal.Get(d.sending) {
		t.Fatalf("after a refusal: typed %q, sending %v", signal.Get(d.text), signal.Get(d.sending))
	}
	if s, _ := m.session("s"); s.GetApproval().GetId() != "a1" {
		t.Fatal("a refused secret's card went")
	}
	sem := p.Semantics().String()
	if !strings.Contains(sem, "Not sent: ") || !strings.Contains(sem, "the secret … could not be read; try again") || strings.Contains(sem, "hunter22") {
		t.Fatalf("the refusal shows:\n%s", sem)
	}
	// Nothing typed sends nothing.
	signal.Set(d.text, "")
	m.answerSecretApproval("s", signal.Peek(m.approvalOfSession("s")))
	if signal.Get(d.err) != "Type the secret first." || len(fd.gotAnswers()) != 1 {
		t.Fatalf("an empty secret: %q, %d answers", signal.Get(d.err), len(fd.gotAnswers()))
	}
	// Declined, what was typed goes.
	signal.Set(d.text, "hunter22")
	p.Tap("Decline")
	frameUntil(t, p, func() bool { return len(fd.gotAnswers()) == 2 })
	if got := fd.gotAnswers()[1]; got.GetDecision() != protocol.DecisionDeny || len(got.GetSecret()) != 0 {
		t.Fatalf("declined with %v", got)
	}
	if signal.Get(d.text) != "" {
		t.Fatal("a declined secret's draft was kept")
	}
}

// Over the terminal and in the inbox, a secret is answered in Chat or
// declined; neither offers the terminal or an allow.
func TestASecretIsAnsweredInChat(t *testing.T) {
	key, _ := secretseal.NewKey()
	m := secretModel(t, nil, secretApproval(t, "a1", key))
	for name, build := range map[string]func() ggui.Widget{
		"bar":   func() ggui.Widget { return approvalBar(m, "s") },
		"inbox": func() ggui.Widget { return inboxView(m, nil) },
	} {
		p := ggui.ProbeBuilder(build, ggui.Sz(820, 600))
		p.Frame()
		sem := p.Semantics()
		for _, want := range []string{"Answer in Chat", "Decline"} {
			if _, ok := sem.Find(ggui.RoleButton, want); !ok {
				t.Errorf("%s: no %q:\n%s", name, want, sem)
			}
		}
		for _, not := range []string{"Answer in the terminal", "In terminal", "Allow", "Deny"} {
			if _, ok := sem.Find(ggui.RoleButton, not); ok {
				t.Errorf("%s offers %q:\n%s", name, not, sem)
			}
		}
		if !strings.Contains(sem.String(), "The agent asks for a secret") || !strings.Contains(sem.String(), "GitHub token") {
			t.Errorf("%s does not say what is asked:\n%s", name, sem)
		}
		p.Close()
	}
}

// The window says it takes secrets wherever it says it takes approvals:
// listing sessions, watching the daemon and following a session's host.
func TestTheWindowSaysItTakesSecrets(t *testing.T) {
	for _, on := range []bool{true, false} {
		fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error { return nil })
		m := secretModel(t, fd, nil)
		m.post = func(func()) {}
		m.link.approveInApp.Store(on)
		if req := m.hostRequest("s"); req == nil || req.GetApprovals() != on || req.GetSecrets() != on {
			t.Fatalf("approvals %v: subscribed with %v", on, req)
		}
		m.poll(context.Background())
		ctx, cancel := context.WithCancel(context.Background())
		go m.watch(ctx)
		deadline := time.Now().Add(3 * time.Second)
		for {
			fd.mu.Lock()
			n := len(fd.watches)
			fd.mu.Unlock()
			if n > 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		fd.mu.Lock()
		lists, watches := fd.lists, fd.watches
		fd.mu.Unlock()
		if len(lists) == 0 || lists[0].GetApprovals() != on || lists[0].GetSecrets() != on {
			t.Fatalf("approvals %v: listed with %v", on, lists)
		}
		if len(watches) == 0 || watches[0].GetApprovals() != on || watches[0].GetSecrets() != on {
			t.Fatalf("approvals %v: watched with %v", on, watches)
		}
	}
}

func TestSecretHardeningPlainTextTrustedBadgeAndDraftRetention(t *testing.T) {
	// plainAgentText caps bytes even for repeated newlines/tabs and strips U+2028/U+2029.
	if got := plainAgentText("a"+strings.Repeat("\n", 100)+"b", true, 10); len(got) > 10 {
		t.Fatalf("plainAgentText exceeded max on newlines: len=%d %q", len(got), got)
	}
	if got := plainAgentText("hi\u2028there\u2029\u200b!", false, 64); strings.ContainsAny(got, "\u2028\u2029\u200b") {
		t.Fatalf("plainAgentText kept spoofing chars: %q", got)
	}

	// readSecretRequestFor overrides spoofed Approval.input metadata with
	// authenticated SessionInfo and Nodes values.
	a := &protocol.Approval{
		Id:    "a1",
		Kind:  protocol.ToolSecret,
		Input: `{"name":"Token","node_name":"spoofed-local","agent":"fake","project":"/fake"}`,
	}
	info := &protocol.SessionInfo{Id: "s1", NodeId: "remote-1", Name: "real-sess", Agent: "claude", Project: "/real/proj"}
	nodes := []*protocol.Node{{Id: "remote-1", Name: "remote-box"}}
	got := readSecretRequestFor(a, info, nodes)
	if got.NodeName != "remote-box" || got.SessionName != "real-sess" || got.Agent != "claude" || got.Project != "/real/proj" {
		t.Fatalf("readSecretRequestFor did not override from SessionInfo/Nodes: %+v", got)
	}

	// retainSecretDrafts clears and deletes drafts for vanished approvals.
	m := newModel(config.Default(), "")
	d := m.secretDraftOf("s1", a)
	signal.Set(d.text, "super-secret")
	m.retainSecretDrafts(nil)
	if len(m.overlays.secretDrafts) != 0 || signal.Peek(d.text) != "" {
		t.Fatalf("retainSecretDrafts did not clear/drop draft: len=%d text=%q", len(m.overlays.secretDrafts), signal.Peek(d.text))
	}
}

type blockingTestAuthenticator struct {
	started chan struct{}
	release chan error
	mu      sync.Mutex
	calls   []string
}

func (b *blockingTestAuthenticator) CanAuthenticate() bool { return true }

func (b *blockingTestAuthenticator) Authenticate(ctx context.Context, reason string) error {
	b.mu.Lock()
	b.calls = append(b.calls, reason)
	b.mu.Unlock()
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case err := <-b.release:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *blockingTestAuthenticator) recordedCalls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

func TestSecretApprovalAuthenticatesBeforeSending(t *testing.T) {
	key, _ := secretseal.NewKey()
	fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error { return nil })
	m := secretModel(t, fd, secretApproval(t, "a1", key))
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "studio"}})

	stub := &platform.StubAuthenticator{Available: true}
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 700))
	p.SetAuthenticator(stub)
	defer p.Close()
	m.post = p.Post
	p.Frame()

	d := m.secretDraftOf("s", signal.Peek(m.approvalOfSession("s")))
	signal.Set(d.text, "hunter22")
	p.Frame()
	p.Tap("Send secret")

	frameUntil(t, p, func() bool {
		s, _ := m.session("s")
		return len(fd.gotAnswers()) == 1 && s.GetApproval() == nil
	})
	calls := stub.RecordedCalls()
	if len(calls) != 1 {
		t.Fatalf("authenticator calls = %v, want 1", calls)
	}
	if !strings.Contains(calls[0], "GitHub token") || !strings.Contains(calls[0], "studio") {
		t.Fatalf("unexpected auth reason %q", calls[0])
	}
	if strings.Contains(calls[0], "hunter22") {
		t.Fatalf("auth reason leaked secret: %q", calls[0])
	}
	got := fd.gotAnswers()[0]
	plain, err := secretseal.Open(key, "s", "a1", got.GetSecret())
	if err != nil || string(plain) != "hunter22" {
		t.Fatalf("opened %q, %v", plain, err)
	}
	if signal.Get(d.text) != "" {
		t.Fatal("draft secret was not cleared after send")
	}
}

func TestSecretApprovalAuthRefusalKeepsSecretAndDoesNotSend(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantMsg string
	}{
		{name: "canceled", err: platform.ErrCanceled, wantMsg: "Authentication canceled. Secret not sent."},
		{name: "failed", err: platform.ErrAuthFailed, wantMsg: "Authentication failed. Secret not sent."},
		{name: "busy", err: platform.ErrAuthBusy, wantMsg: "Authentication is already in progress. Try again."},
		{name: "unavailable_race", err: platform.ErrAuthUnavailable, wantMsg: "Authentication is not available. Secret not sent."},
		{name: "custom_scrubs_secret", err: errors.New("bad hunter22 attempt"), wantMsg: "Authentication failed: bad … attempt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, _ := secretseal.NewKey()
			fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error { return nil })
			m := secretModel(t, fd, secretApproval(t, "a1", key))

			stub := &platform.StubAuthenticator{Available: true, Err: tc.err}
			p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 700))
			p.SetAuthenticator(stub)
			defer p.Close()
			m.post = p.Post
			p.Frame()

			d := m.secretDraftOf("s", signal.Peek(m.approvalOfSession("s")))
			signal.Set(d.text, "hunter22")
			p.Frame()
			p.Tap("Send secret")

			frameUntil(t, p, func() bool { return signal.Get(d.err) != "" })
			if got := fd.gotAnswers(); len(got) != 0 {
				t.Fatalf("secret was sent despite auth refusal: %v", got)
			}
			if signal.Get(d.text) != "hunter22" || signal.Get(d.authenticating) || signal.Get(d.sending) {
				t.Fatalf("after auth refusal: text=%q authenticating=%v sending=%v", signal.Get(d.text), signal.Get(d.authenticating), signal.Get(d.sending))
			}
			if s, _ := m.session("s"); s.GetApproval().GetId() != "a1" {
				t.Fatal("approval card disappeared after auth refusal")
			}
			sem := p.Semantics().String()
			if !strings.Contains(sem, tc.wantMsg) {
				t.Fatalf("missing %q in semantics:\n%s", tc.wantMsg, sem)
			}
			if strings.Contains(sem, "hunter22") {
				t.Fatalf("secret leaked in semantics:\n%s", sem)
			}
			if len(stub.RecordedCalls()) != 1 {
				t.Fatalf("expected 1 auth call, got %v", stub.RecordedCalls())
			}
		})
	}
}

func TestSecretApprovalAuthInFlightBlocksResendAndWithdrawnApproval(t *testing.T) {
	key, _ := secretseal.NewKey()
	fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error { return nil })
	m := secretModel(t, fd, secretApproval(t, "a1", key))

	blocker := &blockingTestAuthenticator{
		started: make(chan struct{}, 1),
		release: make(chan error, 1),
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 700))
	p.SetAuthenticator(blocker)
	defer p.Close()
	m.post = p.Post
	p.Frame()

	d := m.secretDraftOf("s", signal.Peek(m.approvalOfSession("s")))
	signal.Set(d.text, "hunter22")
	p.Frame()
	p.Tap("Send secret")

	select {
	case <-blocker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("authenticator did not start")
	}
	p.Frame()
	sem := p.Semantics()
	if btn, ok := sem.Find(ggui.RoleButton, "Verifying…"); !ok || !btn.Disabled {
		t.Fatalf("expected disabled Verifying… button while authenticating:\n%s", sem)
	}
	if btn, ok := sem.Find(ggui.RoleButton, "Decline"); !ok || !btn.Disabled {
		t.Fatalf("expected disabled Decline button while authenticating:\n%s", sem)
	}
	// Duplicate sends and decline calls are ignored while authentication is in flight.
	m.answerSecretApproval("s", signal.Peek(m.approvalOfSession("s")))
	m.declineSecret("s", signal.Peek(m.approvalOfSession("s")))
	if len(blocker.recordedCalls()) != 1 {
		t.Fatalf("duplicate auth calls = %v, want 1", blocker.recordedCalls())
	}

	// If the approval is withdrawn before auth completes, succeeding auth must not send.
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", Project: "/src/mako", State: protocol.StateRunning}})
	m.retainSecretDrafts(signal.Peek(m.sessions.Sessions))
	blocker.release <- nil
	frameUntil(t, p, func() bool { return !signal.Get(d.authenticating) })
	p.Frame()
	if got := fd.gotAnswers(); len(got) != 0 {
		t.Fatalf("withdrawn approval still sent secret: %v", got)
	}
}

func TestSecretApprovalSkipsAuthWhenAuthenticatorUnavailable(t *testing.T) {
	key, _ := secretseal.NewKey()
	fd := startFakeSecretDaemon(t, func(*protocol.AnswerApproval) error { return nil })
	m := secretModel(t, fd, secretApproval(t, "a1", key))

	stub := &platform.StubAuthenticator{Available: false}
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 700))
	p.SetAuthenticator(stub)
	defer p.Close()
	m.post = p.Post
	p.Frame()

	d := m.secretDraftOf("s", signal.Peek(m.approvalOfSession("s")))
	signal.Set(d.text, "hunter22")
	p.Frame()
	p.Tap("Send secret")

	frameUntil(t, p, func() bool {
		s, _ := m.session("s")
		return len(fd.gotAnswers()) == 1 && s.GetApproval() == nil
	})
	if calls := stub.RecordedCalls(); len(calls) != 0 {
		t.Fatalf("expected no auth calls when unavailable, got %v", calls)
	}
}
