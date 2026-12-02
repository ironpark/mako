//go:build unix

package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const secretValue = "hunter2-$HOME-ok"

// secretDaemon is a daemon with an agent session whose MCP server the test
// calls, and a window that takes secrets watching it.
func secretDaemon(t *testing.T) *layoutDaemon {
	t.Helper()
	d, s := projectMCPDaemon(t)
	l := &layoutDaemon{d: d, s: s, cs: projectMCPClient(t, d, s)}
	release := d.approvals.holdSessionSecrets(s.ID(), 0)
	t.Cleanup(release)
	return l
}

// waitSecret waits for the session to ask the user for a secret.
func waitSecret(t *testing.T, l *layoutDaemon) *protocol.Approval {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a := l.s.Info().GetApproval(); a.GetKind() == protocol.ToolSecret {
			return a
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the session asked for no secret")
	return nil
}

// sealFor seals secret as a window answering a does.
func sealFor(t *testing.T, l *layoutDaemon, a *protocol.Approval, secret string) []byte {
	t.Helper()
	b, err := secretseal.Seal(a.GetSecretPub(), l.s.ID(), a.GetId(), []byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// request_secret asks the user as an approval of kind secret, holding the
// request's key and what the daemon vouches for apart from what the agent
// says. An allow without the secret, or with one that does not open,
// leaves the card up; the secret sealed to it is held for the session,
// and the agent is told its ID alone. The host's event of the answer
// carries no secret.
func TestRequestSecretAsksAndSeals(t *testing.T) {
	l := secretDaemon(t)
	done := l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "GitHub\u202e token", Prompt: "to push the release", Env: "GH_TOKEN", TTLSeconds: 600})
	a := waitSecret(t, l)
	if a.GetTool() != toolRequestSecret || a.GetDetail() != "GitHub token" || len(a.GetSecretPub()) != 65 || l.s.Info().GetStatus() != protocol.AgentWaiting {
		t.Fatalf("approval %v, status %s", a, l.s.Info().GetStatus())
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(a.GetInput()), &in); err != nil {
		t.Fatalf("input %q: %v", a.GetInput(), err)
	}
	want := map[string]any{
		"name": "GitHub token", "prompt": "to push the release", "env": "GH_TOKEN",
		"node_name": l.d.config().Name, "session_name": l.s.Info().GetName(), "agent": "claude",
		"project": l.s.Info().GetProject(), "sandboxed": false, "ttl_seconds": float64(600), "single_use": false,
	}
	for k, v := range want {
		if in[k] != v {
			t.Errorf("input %s = %#v, want %#v", k, in[k], v)
		}
	}
	if len(in) != len(want) {
		t.Errorf("input holds %v", in)
	}

	answer := func(r *protocol.AnswerApproval) error {
		r.SessionId, r.ApprovalId = l.s.ID(), a.GetId()
		return l.d.answerApproval(t.Context(), l.s, r, false)
	}
	for name, r := range map[string]*protocol.AnswerApproval{
		"no secret":  {Decision: protocol.DecisionAllow},
		"not sealed": {Decision: protocol.DecisionAllow, Secret: []byte(secretValue)},
		"terminal":   {Decision: protocol.DecisionTerminal},
	} {
		if err := answer(r); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if err := l.d.answerApproval(withExternalFrontEnd(t.Context(), false), l.s, &protocol.AnswerApproval{SessionId: l.s.ID(), ApprovalId: a.GetId(), Decision: protocol.DecisionDeny}, false); err == nil {
		t.Error("an external front-end answered")
	}
	if l.s.Info().GetApproval().GetId() != a.GetId() {
		t.Fatal("a refused answer closed the card")
	}

	// The window answers through the session's host.
	h, let, err := l.d.host(t.Context(), l.s)
	if err != nil {
		t.Fatal(err)
	}
	defer let()
	sealed := sealFor(t, l, a, secretValue)
	if _, err := h.answerApproval(t.Context(), nil, &protocol.AnswerApproval{SessionId: l.s.ID(), ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Secret: sealed}, false); err != nil {
		t.Fatal(err)
	}
	out, why := result(t, done)
	if why != "" {
		t.Fatal(why)
	}
	id, _ := out["id"].(string)
	expires, err := time.Parse(time.RFC3339, out["expires_at"].(string))
	if !strings.HasPrefix(id, "sec_") || out["env"] != "GH_TOKEN" || out["single_use"] != false || err != nil || time.Until(expires) < 9*time.Minute || !strings.Contains(out["usage"].(string), "mako-secret exec --stdin "+id) {
		t.Fatalf("result %v", out)
	}
	if b, _ := json.Marshal(out); bytes.Contains(b, []byte(secretValue)) {
		t.Fatalf("the result tells the secret: %s", b)
	}
	if got, err := l.d.secrets.take(l.s.ID(), id); err != nil || string(got) != secretValue {
		t.Fatalf("held %q, %v", got, err)
	}
	if l.s.Info().GetApproval() != nil || l.d.secretAsks.owns(a.GetId()) {
		t.Fatal("the approval stayed")
	}

	h.mu.Lock()
	var answered int
	for _, ev := range h.ring {
		if ev.GetApprovalAnswered() != nil {
			answered++
		}
		b, _ := proto.Marshal(ev)
		if bytes.Contains(b, []byte(secretValue)) || bytes.Contains(b, sealed[secretseal.PubLen:]) {
			t.Errorf("the host's event carries the secret: %v", ev)
		}
	}
	h.mu.Unlock()
	if answered != 1 {
		t.Fatalf("%d answers in the host's events", answered)
	}
}

// A window's card answers with a plain AnswerApproval, not a session
// action: the session's host still tells its subscribers the decision, as
// an AHP client's mirror shows it, and nothing of the secret. A refused
// answer is not told.
func TestAnswerApprovalToldToHost(t *testing.T) {
	for _, decision := range []string{protocol.DecisionAllow, protocol.DecisionDeny} {
		t.Run(decision, func(t *testing.T) {
			l := secretDaemon(t)
			h, let, err := l.d.host(t.Context(), l.s)
			if err != nil {
				t.Fatal(err)
			}
			defer let()
			done := l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "token"})
			a := waitSecret(t, l)
			h.mu.Lock()
			from := h.state.GetSeq()
			h.mu.Unlock()

			answer := func(r *protocol.AnswerApproval) error {
				r.SessionId, r.ApprovalId, r.Decision = l.s.ID(), a.GetId(), decision
				stream, served := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
					return l.d.handleAnswerApproval(t.Context(), st, env, false)
				}, protocol.TypeAnswerApproval, r)
				_, err := stream.Recv()
				<-served
				return err
			}
			var sealed []byte
			if decision == protocol.DecisionAllow {
				if err := answer(&protocol.AnswerApproval{Secret: []byte(secretValue)}); err == nil {
					t.Fatal("an unsealed secret was taken")
				}
				sealed = sealFor(t, l, a, secretValue)
			}
			if err := answer(&protocol.AnswerApproval{Secret: sealed}); err != nil {
				t.Fatal(err)
			}
			if _, why := result(t, done); (why == "") != (decision == protocol.DecisionAllow) {
				t.Fatalf("the agent was told %q", why)
			}

			var told []string
			for _, ev := range h.afterLockedCopy(from) {
				if aa := ev.GetApprovalAnswered(); aa != nil {
					if aa.GetApprovalId() != a.GetId() {
						t.Fatalf("told of approval %q", aa.GetApprovalId())
					}
					told = append(told, aa.GetDecision())
				}
				b, _ := proto.Marshal(ev)
				if bytes.Contains(b, []byte(secretValue)) || (sealed != nil && bytes.Contains(b, sealed[secretseal.PubLen:])) {
					t.Errorf("the host's event carries the secret: %v", ev)
				}
			}
			if len(told) != 1 || told[0] != decision {
				t.Fatalf("the host told %q, want [%s]", told, decision)
			}
		})
	}
}

// Without a window that takes secrets, nothing is asked: an older window
// watching approvals cannot draw the card. One that goes while a request
// waits leaves it refused.
func TestRequestSecretNeedsASecretsWindow(t *testing.T) {
	d, s := projectMCPDaemon(t)
	l := &layoutDaemon{d: d, s: s, cs: projectMCPClient(t, d, s)}
	defer d.approvals.hold()()
	defer d.approvals.holdSession(s.ID(), 0)()
	if _, why := l.call(t, toolRequestSecret, requestSecretArgs{Name: "token"}); why != errSecretNoWindow.Error() {
		t.Fatalf("asked with no secrets window: %q", why)
	}
	if s.Info().GetApproval() != nil {
		t.Fatal("the user was asked")
	}

	release := d.approvals.holdSessionSecrets(s.ID(), 0)
	done := l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "token"})
	waitSecret(t, l)
	release()
	if _, why := result2(t, done, 5*time.Second); why != errSecretNoWindow.Error() {
		t.Fatalf("the window went: %q", why)
	}

	// A watch stream of this daemon's, or a peer's state, that says it
	// takes secrets counts for every session; only this daemon's own is
	// passed on to its peers.
	var a approvals
	if a.watchingSecrets("s") {
		t.Fatal("watched by none")
	}
	stop := a.holdSecrets()
	if !a.watchingSecrets("s") || !a.watchedSecretsHere() {
		t.Fatal("a watch stream taking secrets does not count")
	}
	stop()
	var peer approvals
	peer.watchSecrets(false)
	if !peer.watchingSecrets("s") || peer.watchedSecretsHere() {
		t.Fatal("a peer's watch")
	}
	// Approvals watched by an older window are not secrets watched.
	var old approvals
	old.watch(true)
	defer old.hold()()
	defer old.holdSession("s", time.Minute)()
	if old.watchingSecrets("s") || old.watchedSecretsHere() {
		t.Fatal("an older window takes secrets")
	}
}

// result2 is result with a wait of its own.
func result2(t *testing.T, done <-chan [2]any, wait time.Duration) (map[string]any, string) {
	t.Helper()
	select {
	case r := <-done:
		out, _ := r[0].(map[string]any)
		return out, r[1].(string)
	case <-time.After(wait):
		t.Fatal("the tool did not return")
		return nil, ""
	}
}

// A request waits for an approval the session holds to be answered
// rather than replace it, and is shown once it is; replaced in turn by a
// newer approval, it ends at once rather than wait on a card no one sees.
func TestRequestSecretWaitsItsTurn(t *testing.T) {
	l := secretDaemon(t)
	seq, _, ok := l.s.HoldApproval(&protocol.Approval{Id: "other", Tool: "Bash"})
	if !ok {
		t.Fatal("no approval held")
	}
	done := l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "token"})
	time.Sleep(200 * time.Millisecond)
	if l.s.Info().GetApproval().GetId() != "other" {
		t.Fatalf("the request replaced the approval: %v", l.s.Info().GetApproval())
	}
	l.s.FinishApproval(seq, "other", protocol.AgentWorking)
	waitSecret(t, l)

	if _, _, ok := l.s.HoldApproval(&protocol.Approval{Id: "newer", Tool: "Bash"}); !ok {
		t.Fatal("no newer approval")
	}
	if _, why := result(t, done); why != errSecretReplaced.Error() {
		t.Fatalf("replaced: %q", why)
	}
}

// An interrupted turn, or a session handed off or closed, ends the
// request, shown or waiting its turn. A declined one is refused, and
// the session waits before it asks again.
func TestRequestSecretInterruptedAndDeclined(t *testing.T) {
	l := secretDaemon(t)
	done := l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "token"})
	waitSecret(t, l)
	l.d.secretAsks.abortSession(l.s.ID())
	if _, why := result(t, done); why != errSecretAborted.Error() {
		t.Fatalf("interrupted: %q", why)
	}

	seq, _, _ := l.s.HoldApproval(&protocol.Approval{Id: "other", Tool: "Bash"})
	done = l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "token"})
	time.Sleep(100 * time.Millisecond)
	l.d.endSessionSecrets(l.s.ID())
	if _, why := result(t, done); why != errSecretAborted.Error() {
		t.Fatalf("interrupted waiting its turn: %q", why)
	}
	l.s.FinishApproval(seq, "other", protocol.AgentWorking)

	done = l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "token"})
	a := waitSecret(t, l)
	if err := l.d.answerApproval(t.Context(), l.s, &protocol.AnswerApproval{SessionId: l.s.ID(), ApprovalId: a.GetId(), Decision: protocol.DecisionDeny, Message: "use the deploy key"}, false); err != nil {
		t.Fatal(err)
	}
	if _, why := result(t, done); why != errSecretDeclined.Error()+": use the deploy key" {
		t.Fatalf("declined: %q", why)
	}
	if _, why := l.call(t, toolRequestSecret, requestSecretArgs{Name: "token"}); !strings.Contains(why, "declined a secret a moment ago") {
		t.Fatalf("asked again at once: %q", why)
	}
}

// giveSecret asks for a secret over the CLI socket and gives it as a
// window would, returning its ID.
func giveSecret(t *testing.T, l *layoutDaemon, socket string, in requestSecretArgs) string {
	t.Helper()
	token := l.d.projectAgents.peer(l.s.ID()).token
	got := make(chan agentCLIResponse, 1)
	go func() {
		resp, _ := dialAgentCLI(socket, agentCLIRequest{Session: l.s.ID(), Token: token, Op: "secret_request", SecretRequest: &in})
		got <- resp
	}()
	a := waitSecret(t, l)
	if err := l.d.answerApproval(t.Context(), l.s, &protocol.AnswerApproval{SessionId: l.s.ID(), ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Secret: sealFor(t, l, a, secretValue)}, false); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-got:
		if !resp.OK || resp.Secret == nil || resp.SecretValue != nil {
			t.Fatalf("secret_request: %+v", resp)
		}
		return resp.Secret.ID
	case <-time.After(5 * time.Second):
		t.Fatal("secret_request did not return")
		return ""
	}
}

// makoSecret runs mako-secret as the session's shell does.
func makoSecret(t *testing.T, l *layoutDaemon, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	t.Setenv("AGENT_MAKO_SESSION", l.s.ID())
	t.Setenv(agentMCPTokenEnv, l.d.projectAgents.peer(l.s.ID()).token)
	var out, errOut bytes.Buffer
	code = runAgentSecret(append([]string{l.d.projectAgents.cliSocket}, args...), strings.NewReader(""), &out, &errOut)
	return out.String(), errOut.String(), code
}

// mako-secret exec hands the secret to the command it runs, on its stdin,
// in a variable, in a file that is gone once the command ends, or to its
// askpass, and masks it in the command's output. A single-use secret is
// read once; a dropped one is gone; another session's token reads none.
func TestMakoSecretExec(t *testing.T) {
	l := secretDaemon(t)
	socket := l.d.projectAgents.cliSocket
	id := giveSecret(t, l, socket, requestSecretArgs{Name: "token"})
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)

	got := filepath.Join(dir, "got")
	for name, c := range map[string]struct {
		args   []string
		script string
	}{
		"stdin":   {[]string{"--stdin", id}, `IFS= read -r v; printf '%s' "$v" > "$GOT"; echo "read $v"`},
		"env":     {[]string{"--env", "TOKEN=" + id}, `printf '%s' "$TOKEN" > "$GOT"; echo "env $TOKEN"`},
		"file":    {[]string{"--file", "TOKEN_FILE=" + id}, `cat "$TOKEN_FILE" > "$GOT"; ls -l "$TOKEN_FILE" | cut -c1-10; echo "$TOKEN_FILE" > "$GOT.path"; cat "$TOKEN_FILE" >&2`},
		"askpass": {[]string{"--askpass", id}, `"$SUDO_ASKPASS" "Password:" | tr -d '\n' > "$GOT"; [ "$GIT_ASKPASS" = "$SUDO_ASKPASS" ] && [ "$SSH_ASKPASS" = "$SUDO_ASKPASS" ] && "$GIT_ASKPASS" "Password for x:"`},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(got)
			t.Setenv("GOT", got)
			stdout, stderr, code := makoSecret(t, l, append(append([]string{"exec"}, c.args...), "--", "sh", "-c", c.script)...)
			if code != 0 {
				t.Fatalf("exit %d: %s %s", code, stdout, stderr)
			}
			if b, _ := os.ReadFile(got); string(b) != secretValue {
				t.Fatalf("the command was given %q", b)
			}
			if strings.Contains(stdout+stderr, secretValue) || strings.Contains(stdout+stderr, "hunter2") {
				t.Fatalf("the output tells the secret: %q %q", stdout, stderr)
			}
			if !strings.Contains(stdout+stderr, redacted) {
				t.Fatalf("nothing masked: %q %q", stdout, stderr)
			}
			if name == "file" {
				if !strings.HasPrefix(stdout, "-rw-------") {
					t.Fatalf("the file's mode: %q", stdout)
				}
				path, _ := os.ReadFile(got + ".path")
				p := strings.TrimSpace(string(path))
				run := filepath.Dir(p)
				if filepath.Dir(run) != dir || !strings.HasPrefix(filepath.Base(run), secretFileDirPrefix+l.s.ID()+"-") {
					t.Fatalf("the file %s is not in a folder of the run's in the session's TMPDIR", p)
				}
				if _, err := os.Stat(run); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the file's folder outlived the command: %v", err)
				}
			}
		})
	}

	// The command's exit status is mako-secret's.
	if _, _, code := makoSecret(t, l, "exec", "--env", "T="+id, "--", "sh", "-c", "exit 7"); code != 7 {
		t.Fatalf("exit %d", code)
	}
	// What would change how programs run is refused.
	if _, stderr, code := makoSecret(t, l, "exec", "--env", "LD_PRELOAD="+id, "--", "true"); code != 2 || !strings.Contains(stderr, "may not be put in") {
		t.Fatalf("LD_PRELOAD: %d %s", code, stderr)
	}

	// Dropped, it is gone.
	if _, stderr, code := makoSecret(t, l, "drop", id); code != 0 {
		t.Fatalf("drop: %s", stderr)
	}
	if _, stderr, code := makoSecret(t, l, "exec", "--stdin", id, "--", "true"); code != 1 || !strings.Contains(stderr, errSecretGone.Error()) {
		t.Fatalf("a dropped secret: %d %s", code, stderr)
	}

	// Single use, the first exec reads it; with two modes, it is read once.
	once := giveSecret(t, l, socket, requestSecretArgs{Name: "once", SingleUse: true})
	if stdout, stderr, code := makoSecret(t, l, "exec", "--stdin", once, "--env", "T="+once, "--", "sh", "-c", `IFS= read -r v; [ "$v" = "$T" ] && echo same`); code != 0 || stdout != "same\n" {
		t.Fatalf("single use: %d %q %q", code, stdout, stderr)
	}
	if _, stderr, code := makoSecret(t, l, "exec", "--stdin", once, "--", "true"); code != 1 || !strings.Contains(stderr, errSecretGone.Error()) {
		t.Fatalf("a single-use secret read twice: %d %s", code, stderr)
	}

	// Another session's credentials read nothing.
	other := giveSecret(t, l, socket, requestSecretArgs{Name: "other"})
	resp, err := dialAgentCLI(socket, agentCLIRequest{Session: "other", Token: l.d.projectAgents.peer(l.s.ID()).token, Op: "secret_get", SecretID: other})
	if err != nil || resp.OK || resp.SecretValue != nil {
		t.Fatalf("forged session: %+v %v", resp, err)
	}

	// The session's end wipes what it was given.
	l.d.endSessionSecrets(l.s.ID())
	if _, err := l.d.secrets.take(l.s.ID(), other); err == nil {
		t.Fatal("a secret outlived its session's end")
	}
}

// A front-end says it takes secrets with its approvals: on its watch
// stream, its listing or its subscription to a session; the daemon says
// so to its peers in its state. One that watches approvals alone, as an
// older window does, or an external front-end, does not count.
func TestSecretsFlagsCount(t *testing.T) {
	d := meshDaemon(t, "host")
	addSessionOf(t, d, "agent", "claude")
	watching := func() bool {
		d.approvals.mu.Lock()
		defer d.approvals.mu.Unlock()
		return d.approvals.secretsHeld > 0 || time.Since(d.approvals.secretsWatched) < approvalWatch
	}
	reset := func() {
		d.approvals.mu.Lock()
		d.approvals.secretsWatched, d.approvals.secretsHere = time.Time{}, time.Time{}
		d.approvals.mu.Unlock()
	}

	for _, req := range []*protocol.ListSessions{{Secrets: true}, {Approvals: true}} {
		stream, _ := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
			return d.handleListSessions(t.Context(), st, env, false)
		}, protocol.TypeListSess, req)
		if _, err := stream.Recv(); err != nil {
			t.Fatal(err)
		}
		if watching() {
			t.Fatalf("%v counts as taking secrets", req)
		}
	}
	stream, _ := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleListSessions(t.Context(), st, env, false)
	}, protocol.TypeListSess, &protocol.ListSessions{Approvals: true, Secrets: true})
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	if !watching() || !d.state().GetWatchingSecrets() {
		t.Fatal("a listing taking secrets does not count")
	}
	reset()
	stream, _ = ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleListSessions(withExternalFrontEnd(t.Context(), false), st, env, false)
	}, protocol.TypeListSess, &protocol.ListSessions{Approvals: true, Secrets: true})
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	if watching() {
		t.Fatal("an external front-end takes secrets")
	}

	stream, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleWatch(t.Context(), st, env, false)
	}, protocol.TypeWatch, &protocol.Watch{Approvals: true, Secrets: true})
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	reset()
	if !watching() {
		t.Fatal("an open watch taking secrets does not count")
	}
	stream.Close()
	<-done
	reset()

	if d.approvals.watchingSecrets("agent") {
		t.Fatal("watched")
	}
	followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", Approvals: true, Secrets: true}, nil)
	deadline := time.Now().Add(5 * time.Second)
	for !d.approvals.watchingSecrets("agent") {
		if time.Now().After(deadline) {
			t.Fatal("a subscription taking secrets does not count")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if d.approvals.watchingSecrets("other") {
		t.Fatal("a subscription counts for another session")
	}
}
