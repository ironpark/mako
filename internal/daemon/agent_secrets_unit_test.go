package daemon

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What an agent asks with is checked before the user is asked anything:
// a name it must give, short; a prompt, short; a variable a secret may
// be put in; a time to hold it within bounds. What would dress the card
// up, control and direction characters, is taken out.
func TestCheckSecretRequest(t *testing.T) {
	for _, c := range []struct {
		in   requestSecretArgs
		want string
	}{
		{requestSecretArgs{}, "name is required"},
		{requestSecretArgs{Name: " \x1b\u202e "}, "name is required"},
		{requestSecretArgs{Name: strings.Repeat("가", 65)}, "the name is 65 characters"},
		{requestSecretArgs{Name: "t", Prompt: strings.Repeat("x", 513)}, "the prompt is 513 bytes"},
		{requestSecretArgs{Name: "t", Env: "1X"}, "is not a variable"},
		{requestSecretArgs{Name: "t", Env: "A-B"}, "is not a variable"},
		{requestSecretArgs{Name: "t", Env: strings.Repeat("A", 65)}, "is not a variable"},
		{requestSecretArgs{Name: "t", TTLSeconds: -1}, "cannot be negative"},
		{requestSecretArgs{Name: "t", TTLSeconds: 1801}, "at most 1800"},
	} {
		if _, err := checkSecretRequest(c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.want)
		}
	}
	for _, env := range []string{"PATH", "path", "HOME", "USER", "SHELL", "TMPDIR", "LD_PRELOAD", "ld_library_path", "DYLD_INSERT_LIBRARIES", "SSH_AUTH_SOCK", "GIT_SSH_COMMAND", "GIT_ASKPASS", "SUDO_ASKPASS", "MAKO_HOME", "AGENT_MAKO_SESSION", "AGENT_MAKO_MODE", "BASH_ENV", "MAKO_AGENT_MCP_TOKEN"} {
		if _, err := checkSecretRequest(requestSecretArgs{Name: "t", Env: env}); err == nil || !strings.Contains(err.Error(), "may not be put in") {
			t.Errorf("env %s: %v", env, err)
		}
	}

	got, err := checkSecretRequest(requestSecretArgs{
		Name:   "Git\u202eHub\x1b[31m token\u2066\n",
		Prompt: "line one\r\nline\ttwo\u200f\x00\n",
		Env:    "GH_TOKEN",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.name != "GitHub[31m token" || got.prompt != "line one \nline two" || got.env != "GH_TOKEN" || got.ttl != secretTTL || got.singleUse {
		t.Fatalf("checked %+v", got)
	}
	if got, _ := checkSecretRequest(requestSecretArgs{Name: "t", TTLSeconds: 1800, SingleUse: true}); got.ttl != secretMaxTTL || !got.singleUse {
		t.Fatalf("checked %+v", got)
	}
	if got, _ := checkSecretRequest(requestSecretArgs{Name: strings.Repeat("가", 64), Prompt: strings.Repeat("x", 512)}); got.name == "" {
		t.Fatal("a name of 64 characters refused")
	}
}

// A session asks for five secrets a minute at most, and none for ten
// seconds after the user declines one; another session is not held back.
func TestSecretAsksRateLimit(t *testing.T) {
	var a secretAsks
	now := time.Now()
	for i := range secretRateMax {
		if err := a.admit("s", now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if err := a.admit("s", now.Add(10*time.Second)); err == nil || !strings.Contains(err.Error(), "a minute at most") {
		t.Fatalf("sixth request: %v", err)
	}
	if err := a.admit("other", now.Add(10*time.Second)); err != nil {
		t.Fatalf("another session: %v", err)
	}
	if err := a.admit("s", now.Add(time.Minute+time.Second)); err != nil {
		t.Fatalf("a minute later: %v", err)
	}
	a.denied("s", now.Add(2*time.Minute))
	if err := a.admit("s", now.Add(2*time.Minute+9*time.Second)); err == nil || !strings.Contains(err.Error(), "declined a secret a moment ago; ask again in 1s") {
		t.Fatalf("during the cooldown: %v", err)
	}
	if err := a.admit("s", now.Add(2*time.Minute+10*time.Second)); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
	a.forget("s")
	if a.limits["s"] != nil {
		t.Fatal("a closed session's limits stayed")
	}
}

// openSecretAsk opens a request as requestSecret does.
func openSecretAsk(t *testing.T, a *secretAsks, id, session string) (*ecdh.PrivateKey, <-chan secretAnswer) {
	t.Helper()
	key, err := secretseal.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, a.open(id, session, key)
}

// An allow takes the secret sealed to the request's key, for its session
// and approval: one missing, that does not open, empty or too long is
// refused and leaves the request waiting for the user to try again. A
// deny is taken from any front-end; the terminal and unknown decisions
// are refused. The first answer stands.
func TestSecretAsksAnswer(t *testing.T) {
	var a secretAsks
	key, answers := openSecretAsk(t, &a, "ap", "s")
	pub := key.PublicKey().Bytes()
	seal := func(session, approval string, secret []byte) []byte {
		t.Helper()
		b, err := secretseal.Seal(pub, session, approval, secret)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	other, _ := secretseal.NewKey()
	foreign, _ := secretseal.Seal(other.PublicKey().Bytes(), "s", "ap", []byte("x"))
	allow := func(secret []byte) *protocol.AnswerApproval {
		return &protocol.AnswerApproval{SessionId: "s", ApprovalId: "ap", Decision: protocol.DecisionAllow, Secret: secret}
	}
	for name, c := range map[string]struct {
		session string
		r       *protocol.AnswerApproval
		want    string
	}{
		"another session": {"t", allow(seal("s", "ap", []byte("pw"))), "answered or withdrawn"},
		"no secret":       {"s", allow(nil), "revision 62 or later"},
		"not sealed":      {"s", allow([]byte("hunter2")), "could not be read"},
		"another key":     {"s", allow(foreign), "could not be read"},
		"another request": {"s", allow(seal("s", "other", []byte("pw"))), "could not be read"},
		"empty":           {"s", allow(seal("s", "ap", nil)), "the secret is empty"},
		"too long":        {"s", allow(seal("s", "ap", make([]byte, secretseal.MaxSecret+1))), "longer than 8192 bytes"},
		"terminal":        {"s", &protocol.AnswerApproval{Decision: protocol.DecisionTerminal}, "not the terminal"},
		"unknown":         {"s", &protocol.AnswerApproval{Decision: "maybe"}, "unknown decision"},
	} {
		if err := a.answer("ap", c.session, c.r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if err := a.answer("ap", c.session, c.r); err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error tells the secret: %v", name, err)
		}
	}
	if sid, ok := a.sessionOf("ap"); !ok || sid != "s" || len(answers) != 0 {
		t.Fatal("a refused answer closed the request")
	}

	secret := []byte("correct horse $HOME")
	if err := a.answer("ap", "s", allow(seal("s", "ap", secret))); err != nil {
		t.Fatal(err)
	}
	if got := <-answers; got.decision != protocol.DecisionAllow || !bytes.Equal(got.value, secret) {
		t.Fatalf("answered %+v", got)
	}
	if err := a.answer("ap", "s", &protocol.AnswerApproval{Decision: protocol.DecisionDeny}); err == nil {
		t.Fatal("answered twice")
	}
	a.close("ap")
	if a.owns("ap") {
		t.Fatal("the request stayed")
	}

	// A deny, as an older window gives it, with no secret.
	_, answers = openSecretAsk(t, &a, "ap2", "s")
	if err := a.answer("ap2", "s", &protocol.AnswerApproval{Decision: protocol.DecisionDeny, Message: "not now"}); err != nil {
		t.Fatal(err)
	}
	if got := <-answers; got.decision != protocol.DecisionDeny || got.message != "not now" || got.value != nil {
		t.Fatalf("answered %+v", got)
	}
	a.close("ap2")

	// An interruption answers every request of the session's, and closes
	// what a request waiting for its turn waits on.
	_, answers = openSecretAsk(t, &a, "ap3", "s")
	_, others := openSecretAsk(t, &a, "ap4", "t")
	aborted := a.aborted("ap3")
	a.abortSession("s")
	if got := <-answers; got.decision != "" {
		t.Fatalf("interrupted with %+v", got)
	}
	select {
	case <-aborted:
	default:
		t.Fatal("the request waiting its turn was not interrupted")
	}
	if len(others) != 0 {
		t.Fatal("another session's request was interrupted")
	}
	if err := a.answer("ap3", "s", &protocol.AnswerApproval{Decision: protocol.DecisionDeny}); err == nil {
		t.Fatal("an interrupted request answered")
	}
}

// A request that gives up takes the answer that came meanwhile, which the
// window was told was taken; with none, it is withdrawn, and an answer
// after is refused rather than taken and dropped.
func TestSecretAsksWithdraw(t *testing.T) {
	var a secretAsks
	openSecretAsk(t, &a, "ap", "s")
	if err := a.answer("ap", "s", &protocol.AnswerApproval{Decision: protocol.DecisionDeny, Message: "no"}); err != nil {
		t.Fatal(err)
	}
	if got, ok := a.withdraw("ap"); !ok || got.decision != protocol.DecisionDeny || got.message != "no" {
		t.Fatalf("withdrawn with %+v, %v", got, ok)
	}
	if a.owns("ap") {
		t.Fatal("the request stayed")
	}

	openSecretAsk(t, &a, "ap2", "s")
	if _, ok := a.withdraw("ap2"); ok {
		t.Fatal("an answer no one gave")
	}
	if err := a.answer("ap2", "s", &protocol.AnswerApproval{Decision: protocol.DecisionDeny}); err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Fatalf("an answer after the request gave up: %v", err)
	}
	a.close("ap2")
	if _, ok := a.withdraw("nope"); ok {
		t.Fatal("withdrew what was not there")
	}
}

// A secret is held for its session alone, until it expires; a single-use
// one is given once; dropped, or its session ending, it is wiped.
func TestSessionSecrets(t *testing.T) {
	var h sessionSecrets
	done := make(chan struct{})
	value := []byte("tok-1234")
	id, expires := h.put("s", done, value, "GH_TOKEN", time.Minute, false)
	if !strings.HasPrefix(id, "sec_") || time.Until(expires) < 50*time.Second {
		t.Fatalf("id %q expires %v", id, expires)
	}
	if _, err := h.take("t", id); err == nil {
		t.Fatal("another session took the secret")
	}
	for range 2 {
		if got, err := h.take("s", id); err != nil || string(got) != "tok-1234" {
			t.Fatalf("took %q, %v", got, err)
		}
	}

	once := []byte("once-only")
	oid, _ := h.put("s", done, once, "", time.Minute, true)
	if got, err := h.take("s", oid); err != nil || string(got) != "once-only" {
		t.Fatalf("took %q, %v", got, err)
	}
	if _, err := h.take("s", oid); err == nil {
		t.Fatal("a single-use secret was given twice")
	}
	if !bytes.Equal(once, make([]byte, len(once))) {
		t.Fatalf("a used secret was not wiped: %q", once)
	}

	short := []byte("short-lived")
	sid, _ := h.put("s", done, short, "", 20*time.Millisecond, false)
	time.Sleep(100 * time.Millisecond)
	if _, err := h.take("s", sid); err == nil {
		t.Fatal("an expired secret was given")
	}
	if !bytes.Equal(short, make([]byte, len(short))) {
		t.Fatal("an expired secret was not wiped")
	}

	dropped := []byte("dropped!")
	did, _ := h.put("s", done, dropped, "", time.Minute, false)
	if h.drop("t", did) || !h.drop("s", did) || h.drop("s", did) {
		t.Fatal("drop")
	}
	if !bytes.Equal(dropped, make([]byte, len(dropped))) {
		t.Fatal("a dropped secret was not wiped")
	}

	close(done)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := h.take("s", id); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the secret outlived its session")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !bytes.Equal(value, make([]byte, len(value))) {
		t.Fatal("the ended session's secret was not wiped")
	}
}

// A command's output has each secret it was handed masked, as it is and
// in base64 and URL encoding, wherever the writes split it; a secret
// shorter than four bytes is not, nor is what only begins one.
func TestScrubWriter(t *testing.T) {
	secret := []byte("p@ss w0rd/+?")
	forms := []string{
		string(secret),
		base64.StdEncoding.EncodeToString(secret),
		base64.RawURLEncoding.EncodeToString(secret),
		url.QueryEscape(string(secret)),
		url.PathEscape(string(secret)),
	}
	for _, form := range forms {
		text := "before " + form + " middle " + form + " after p@ss"
		for _, size := range []int{1, 3, 7, len(text)} {
			var out bytes.Buffer
			w := newScrubWriter(&out, [][]byte{secret, []byte("abc")})
			for i := 0; i < len(text); i += size {
				if _, err := w.Write([]byte(text[i:min(i+size, len(text))])); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			if want := "before [REDACTED] middle [REDACTED] after p@ss"; out.String() != want {
				t.Errorf("%q in writes of %d: %q", form, size, out.String())
			}
		}
	}

	// What cannot begin a secret is passed on at once.
	var out bytes.Buffer
	w := newScrubWriter(&out, [][]byte{secret})
	_, _ = w.Write([]byte("progress 10%\n"))
	if out.String() != "progress 10%\n" {
		t.Fatalf("held back %q", out.String())
	}
	_, _ = w.Write([]byte("abc p@s"))
	if out.String() != "progress 10%\nabc " {
		t.Fatalf("passed on %q", out.String())
	}
	w.wipe()

	// A short secret masks nothing; one with surrounding space is masked
	// trimmed too.
	out.Reset()
	w = newScrubWriter(&out, [][]byte{[]byte("abc"), []byte("token-99\n")})
	_, _ = w.Write([]byte("abc token-99 abc"))
	_ = w.Flush()
	if out.String() != "abc [REDACTED] abc" {
		t.Fatalf("%q", out.String())
	}
}
