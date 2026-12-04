package daemon

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The secrets an agent asks the user for out of band (docs/agent-mcp.md,
// docs/plans/secrets-plan.md part 1). request_secret, or `mako-secret request`,
// asks the user as an approval of kind protocol.ToolSecret, which a
// window of revision 62 or later draws as a masked card and answers with
// the secret sealed to a key made for the request (internal/secretseal),
// so no node that relays the answer reads it. The daemon keeps the secret
// in memory, for the session alone and for a while, and gives the agent
// only its ID; `mako-secret exec`, run by the agent in its session, reads
// it on agent-cli.sock and hands it to the one command it runs.

const toolRequestSecret = "request_secret"

const (
	// secretAskFor is how long a request waits for the user.
	secretAskFor = 10 * time.Minute
	// secretTTL is how long a secret is held when the request names no
	// time, and secretMaxTTL the longest it may.
	secretTTL    = 300 * time.Second
	secretMaxTTL = 1800 * time.Second
	// maxSecretName is how long, in characters, a secret's name may be,
	// and maxSecretPrompt its prompt, in bytes.
	maxSecretName   = 64
	maxSecretPrompt = 512
	// secretRateMax requests a session may make in secretRateWindow, and
	// secretCooldown is how long it waits after the user declines one.
	secretRateMax    = 5
	secretRateWindow = time.Minute
	secretCooldown   = 10 * time.Second
)

var (
	errSecretNoWindow = errors.New("no mako window that takes secrets (revision 62 or later) is watching this session; ask the user to open mako, or to give the secret another way")
	errSecretDeclined = errors.New("the user declined to give the secret")
	errSecretAborted  = errors.New("the request for the secret was interrupted")
	errSecretReplaced = errors.New("another approval replaced the request for the secret; ask again")
	errSecretSSH      = errors.New("a session on a direct SSH node cannot ask for secrets")
	errSecretGone     = errors.New("no such secret: it expired, was used once already, or was dropped")
)

type requestSecretArgs struct {
	Name       string `json:"name" jsonschema:"What the secret is, shown to the user as the card's title: \"GitHub token\", \"sudo password\". At most 64 characters."`
	Prompt     string `json:"prompt,omitempty" jsonschema:"Why you need it, shown to the user as your reason. At most 512 bytes."`
	Env        string `json:"env,omitempty" jsonschema:"The environment variable the command you will run reads it from, if any, as a hint for mako-secret exec --env/--file: letters, digits and _, not one of PATH, HOME, LD_*, SSH_*, SUDO_*, MAKO_* and the like."`
	TTLSeconds int    `json:"ttl_seconds,omitempty" jsonschema:"How long mako holds the secret for this session, in seconds: 300 by default, at most 1800."`
	SingleUse  bool   `json:"single_use,omitempty" jsonschema:"Drop the secret as soon as one mako-secret exec reads it."`
}

// requestSecretResult is what the agent is told: never the secret.
type requestSecretResult struct {
	ID        string `json:"id"`
	Env       string `json:"env,omitempty"`
	ExpiresAt string `json:"expires_at"` // RFC 3339
	SingleUse bool   `json:"single_use"`
	Usage     string `json:"usage"`
}

// secretInput is what the approval's input holds for the window to draw:
// the agent's name, prompt and env hint, and what the daemon itself
// vouches for, which the card shows apart from them.
type secretInput struct {
	Name        string `json:"name"`
	Prompt      string `json:"prompt"`
	Env         string `json:"env"`
	NodeName    string `json:"node_name"`
	SessionName string `json:"session_name"`
	Agent       string `json:"agent"`
	Project     string `json:"project"`
	Sandboxed   bool   `json:"sandboxed"`
	TTLSeconds  int    `json:"ttl_seconds"`
	SingleUse   bool   `json:"single_use"`
}

// addSecretTools gives the agent's server request_secret.
func (d *Daemon) addSecretTools(server *sdk.Server, peer *agentPeer) {
	sdk.AddTool(server, &sdk.Tool{Name: toolRequestSecret, Description: "Ask the user for a secret (a password, API token, pairing code, sudo password) in the mako window, out of band: the user types it into a masked card, and it never enters this conversation, your arguments or this result. Returns only an ID; run the command that needs it with `mako-secret exec --stdin <id> -- <command>` (preferred: the command reads it on stdin), `--askpass <id>` (sudo -A, git, ssh; add `--askpass-user <name>` for git's user name, which is never answered with the secret), `--file NAME=<id>` (NAME holds the path of a file with it while the command runs) or `--env NAME=<id>` (least safe). The command's output has the secret masked. Never print, echo, store or transform the secret. Refused when no window that takes secrets is open; an error says why, as when the user declines."}, func(ctx context.Context, _ *sdk.CallToolRequest, in requestSecretArgs) (*sdk.CallToolResult, requestSecretResult, error) {
		s, err := d.projectCaller(peer)
		if err != nil {
			return nil, requestSecretResult{}, err
		}
		out, err := d.requestSecret(ctx, s, in)
		return nil, out, err
	})
}

// checkedSecretRequest is a request as checked: its name and prompt
// cleaned, and how long the secret is held.
type checkedSecretRequest struct {
	name, prompt, env string
	ttl               time.Duration
	singleUse         bool
}

// checkSecretRequest cleans and checks what an agent asks with, before
// the user is asked anything.
func checkSecretRequest(in requestSecretArgs) (checkedSecretRequest, error) {
	name := strings.TrimSpace(cleanSecretText(in.Name, false))
	if name == "" {
		return checkedSecretRequest{}, errors.New("name is required: say what the secret is, as \"GitHub token\"")
	}
	if utf8.RuneCountInString(name) > maxSecretName {
		return checkedSecretRequest{}, fmt.Errorf("the name is %d characters; one is at most %d", utf8.RuneCountInString(name), maxSecretName)
	}
	prompt := strings.TrimSpace(cleanSecretText(in.Prompt, true))
	if len(prompt) > maxSecretPrompt {
		return checkedSecretRequest{}, fmt.Errorf("the prompt is %d bytes; one is at most %d", len(prompt), maxSecretPrompt)
	}
	if in.Env != "" {
		if err := checkSecretEnvName(in.Env); err != nil {
			return checkedSecretRequest{}, err
		}
	}
	ttl := secretTTL
	switch {
	case in.TTLSeconds < 0:
		return checkedSecretRequest{}, errors.New("ttl_seconds cannot be negative")
	case in.TTLSeconds > int(secretMaxTTL/time.Second):
		return checkedSecretRequest{}, fmt.Errorf("ttl_seconds is at most %d", int(secretMaxTTL/time.Second))
	case in.TTLSeconds > 0:
		ttl = time.Duration(in.TTLSeconds) * time.Second
	}
	return checkedSecretRequest{name: name, prompt: prompt, env: in.Env, ttl: ttl, singleUse: in.SingleUse}, nil
}

// cleanSecretText is s without the control characters, and the
// characters that turn the direction of text, an agent could dress a card
// up with; multiline keeps its line breaks.
func cleanSecretText(s string, multiline bool) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		switch {
		case multiline && r == '\n':
			return r
		case r == '\t' || r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029':
			return ' '
		case unicode.IsControl(r), isBidiControl(r):
			return -1
		}
		return r
	}, s)
}

// isBidiControl reports whether r turns the direction of text, or marks
// it: what could make a card read otherwise than it is written.
func isBidiControl(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C
}

// secretEnvPattern is what a variable holding a secret may be named.
var secretEnvPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// secretEnvDenied are the variables a secret may not be put in, as
// written in upper case, and secretEnvDeniedPrefixes those beginning so:
// what changes where a program is found, how it runs, or whose it is.
var (
	secretEnvDenied = map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true,
		"TMP": true, "TEMP": true, "PWD": true, "OLDPWD": true, "IFS": true, "ENV": true,
		"BASH_ENV": true, "PROMPT_COMMAND": true, "GIT_ASKPASS": true, "GIT_EXEC_PATH": true,
	}
	secretEnvDeniedPrefixes = []string{"LD_", "DYLD_", "SSH_", "GIT_SSH", "GIT_CONFIG", "SUDO_", "MAKO_", "AGENT_MAKO_", "BASH_FUNC_"}
)

// checkSecretEnvName says what is wrong with name as a variable to put a
// secret in.
func checkSecretEnvName(name string) error {
	if !secretEnvPattern.MatchString(name) {
		return fmt.Errorf("%q is not a variable a secret may be put in: letters, digits and _, not beginning with a digit, at most 64", name)
	}
	upper := strings.ToUpper(name)
	denied := secretEnvDenied[upper] || agent.IsSessionScopedEnv(name)
	for _, p := range secretEnvDeniedPrefixes {
		denied = denied || strings.HasPrefix(upper, p)
	}
	if denied {
		return fmt.Errorf("a secret may not be put in %s, which changes how programs run or whose they are", name)
	}
	return nil
}

// requestSecret asks the user for the secret the agent of session s asks
// for, as an approval of its session, and holds it for the session once
// given. It waits for an approval the session already holds to be
// answered rather than replace it.
func (d *Daemon) requestSecret(ctx context.Context, s *session.Session, in requestSecretArgs) (requestSecretResult, error) {
	req, err := checkSecretRequest(in)
	if err != nil {
		return requestSecretResult{}, err
	}
	info := s.Info()
	if nodeID := info.GetNodeId(); d.isDirectSSH(nodeID) || (config.IsSSHNodeID(nodeID) && !d.local(nodeID)) {
		return requestSecretResult{}, errSecretSSH
	}
	if !d.approvals.watchingSecrets(s.ID()) {
		return requestSecretResult{}, errSecretNoWindow
	}
	if err := d.secretAsks.admit(s.ID(), time.Now()); err != nil {
		return requestSecretResult{}, err
	}
	key, err := secretseal.NewKey()
	if err != nil {
		return requestSecretResult{}, err
	}
	id := approvalID()
	answers := d.secretAsks.open(id, s.ID(), key)
	defer d.secretAsks.close(id)
	input, _ := json.MarshalIndent(secretInput{
		Name: req.name, Prompt: req.prompt, Env: req.env,
		NodeName:    d.config().Name,
		SessionName: cleanSecretText(info.GetName(), false),
		Agent:       info.GetAgent(),
		Project:     info.GetProject(),
		Sandboxed:   d.sandboxed(s.ID()),
		TTLSeconds:  int(req.ttl / time.Second),
		SingleUse:   req.singleUse,
	}, "", "  ")
	approval := &protocol.Approval{
		Id: id, Tool: toolRequestSecret, Kind: protocol.ToolSecret, Detail: req.name,
		Input: string(input), Since: timestamppb.Now(), SecretPub: key.PublicKey().Bytes(),
	}

	give := time.After(secretAskFor)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	// Wait for the session's approval, if it holds one, to be answered.
	var (
		seq     int64
		changed <-chan struct{}
	)
	for {
		// Re-check abort and post-denial cooldown before holding a card so
		// concurrent request_secret calls cannot bypass the cooldown after a
		// deny, and an aborted request does not flash a card on a select tie.
		select {
		case <-d.secretAsks.aborted(id):
			return requestSecretResult{}, errSecretAborted
		default:
		}
		if err := d.secretAsks.checkCooldown(s.ID(), time.Now()); err != nil {
			return requestSecretResult{}, err
		}
		wake := s.Changed()
		var ok, busy bool
		seq, changed, ok, busy = s.HoldFreeApproval(approval)
		if ok {
			break
		}
		if !busy {
			return requestSecretResult{}, errors.New("the session cannot ask the user now")
		}
		select {
		case <-wake:
		case <-tick.C:
			if !d.approvals.watchingSecrets(s.ID()) {
				return requestSecretResult{}, errSecretNoWindow
			}
		case <-d.secretAsks.aborted(id):
			return requestSecretResult{}, errSecretAborted
		case <-give:
			return requestSecretResult{}, fmt.Errorf("the session's other approval was not answered within %v; nothing was asked", secretAskFor)
		case <-s.Done():
			return requestSecretResult{}, errors.New("the session ended")
		case <-ctx.Done():
			return requestSecretResult{}, ctx.Err()
		}
	}
	defer s.FinishApproval(seq, id, protocol.AgentWorking)

	take := func(a secretAnswer) (requestSecretResult, error) {
		switch a.decision {
		case protocol.DecisionAllow:
			sid, expires := d.secrets.put(s.ID(), s.Done(), a.value, req.env, req.ttl, req.singleUse)
			return requestSecretResult{
				ID: sid, Env: req.env, ExpiresAt: expires.UTC().Format(time.RFC3339),
				SingleUse: req.singleUse, Usage: secretUsage(sid, req.env, req.singleUse),
			}, nil
		case protocol.DecisionDeny:
			d.secretAsks.denied(s.ID(), time.Now())
			if a.message != "" {
				return requestSecretResult{}, fmt.Errorf("%w: %s", errSecretDeclined, a.message)
			}
			return requestSecretResult{}, errSecretDeclined
		}
		return requestSecretResult{}, errSecretAborted
	}
	// fail ends the request with err, unless the user's answer came in the
	// meantime: the window that gave it was told it was taken, and it is.
	fail := func(err error) (requestSecretResult, error) {
		if a, ok := d.secretAsks.withdraw(id); ok {
			return take(a)
		}
		return requestSecretResult{}, err
	}
	// drop ends the request without storing any late answer (the session
	// ended or the caller disconnected and would never receive the ID).
	drop := func(err error) (requestSecretResult, error) {
		if a, ok := d.secretAsks.withdraw(id); ok {
			clear(a.value)
		}
		return requestSecretResult{}, err
	}
	for {
		select {
		case a := <-answers:
			return take(a)
		case <-tick.C:
			if !d.approvals.watchingSecrets(s.ID()) {
				return fail(errSecretNoWindow)
			}
		case <-give:
			return fail(fmt.Errorf("the user did not answer within %v", secretAskFor))
		case <-changed:
			return fail(errSecretReplaced)
		case <-s.Done():
			return drop(errors.New("the session ended"))
		case <-ctx.Done():
			return drop(ctx.Err())
		}
	}
}

// secretUsage tells the agent how to use the secret id.
func secretUsage(id, env string, singleUse bool) string {
	name := env
	if name == "" {
		name = "NAME"
	}
	use := fmt.Sprintf("Run the command that needs the secret with `mako-secret exec --stdin %[1]s -- <command>` (it reads the secret on stdin; preferred), `mako-secret exec --askpass %[1]s [--askpass-user <name>] -- <command>` (sudo -A, git, ssh ask for it; a prompt for a user name gets --askpass-user's, never the secret, and fails without it), `mako-secret exec --file %[2]s=%[1]s -- <command>` (%[2]s holds the path of a file with it while the command runs) or `mako-secret exec --env %[2]s=%[1]s -- <command>` (other processes of the user may read it there). The command's output has the secret masked. Drop it with `mako-secret drop %[1]s` when done.", id, name)
	if singleUse {
		use += " It is dropped as soon as one mako-secret exec reads it."
	}
	return use
}

// secretAsks are the secrets waiting for the user, by approval ID, and
// how often each session asks.
type secretAsks struct {
	mu      sync.Mutex
	waiting map[string]*secretWait
	limits  map[string]*secretLimit
}

// secretWait is a request waiting: the session whose agent asked, the
// request's key, and where its answer goes.
type secretWait struct {
	session  string
	key      *ecdh.PrivateKey
	answers  chan secretAnswer
	abort    chan struct{}
	answered bool
}

// secretAnswer is the user's: a decision, and with allow the secret,
// opened. An empty decision is an interruption.
type secretAnswer struct {
	decision, message string
	value             []byte
}

// secretLimit is when a session last asked, and when the user last
// declined it.
type secretLimit struct {
	asked  []time.Time
	denied time.Time
}

func (a *secretAsks) open(id, session string, key *ecdh.PrivateKey) <-chan secretAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == nil {
		a.waiting = map[string]*secretWait{}
	}
	ch := make(chan secretAnswer, 1)
	a.waiting[id] = &secretWait{session: session, key: key, answers: ch, abort: make(chan struct{})}
	return ch
}

func (a *secretAsks) close(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w, ok := a.waiting[id]; ok {
		// A secret answered but not taken is wiped.
		select {
		case ans := <-w.answers:
			clear(ans.value)
		default:
		}
		delete(a.waiting, id)
	}
}

// withdraw takes the request id away, so that no answer is taken for it
// after, and returns the answer it was given meanwhile, if it was.
func (a *secretAsks) withdraw(id string) (secretAnswer, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.waiting[id]
	if !ok {
		return secretAnswer{}, false
	}
	delete(a.waiting, id)
	select {
	case ans := <-w.answers:
		return ans, true
	default:
		return secretAnswer{}, false
	}
}

// aborted is closed when the request id is interrupted before it shows.
func (a *secretAsks) aborted(id string) <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w, ok := a.waiting[id]; ok {
		return w.abort
	}
	return nil
}

// owns reports whether the approval id is a secret's.
func (a *secretAsks) owns(id string) bool {
	_, ok := a.sessionOf(id)
	return ok
}

// sessionOf is the session whose agent asked for the secret waiting as
// id, and whether one waits so.
func (a *secretAsks) sessionOf(id string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.waiting[id]
	if !ok {
		return "", false
	}
	return w.session, true
}

// answer gives the request waiting as id, of session sessionID, the
// user's answer. A secret that is not there or does not open is refused
// and leaves the request waiting, for the user to try again; a deny is
// taken from any front-end, even one that knows no secrets.
func (a *secretAsks) answer(id, sessionID string, r *protocol.AnswerApproval) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.waiting[id]
	if !ok || w.session != sessionID || w.answered {
		return errors.New("the request for the secret was answered or withdrawn")
	}
	ans := secretAnswer{decision: r.GetDecision(), message: r.GetMessage()}
	switch r.GetDecision() {
	case protocol.DecisionDeny:
	case protocol.DecisionAllow:
		if len(r.GetSecret()) == 0 {
			return errors.New("no secret came with the answer: a secret is given in a mako of revision 62 or later, which seals it")
		}
		if len(r.GetSecret()) > secretseal.Overhead+secretseal.MaxSecret {
			return fmt.Errorf("the secret is longer than %d bytes", secretseal.MaxSecret)
		}
		value, err := secretseal.Open(w.key, sessionID, id, r.GetSecret())
		if err != nil {
			return errors.New("the secret could not be read; try again")
		}
		if len(value) == 0 {
			return errors.New("the secret is empty")
		}
		if len(value) > secretseal.MaxSecret {
			clear(value)
			return fmt.Errorf("the secret is longer than %d bytes", secretseal.MaxSecret)
		}
		ans.value, ans.message = value, ""
	case protocol.DecisionTerminal:
		return errors.New("a secret is given in the mako window, not the terminal")
	default:
		return fmt.Errorf("unknown decision %q", r.GetDecision())
	}
	w.answered = true
	w.answers <- ans
	return nil
}

// abortSession interrupts every request session sessionID's agent waits
// on, as a turn interrupted, cancelled, handed off or closed does.
func (a *secretAsks) abortSession(sessionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, w := range a.waiting {
		if w.session != sessionID || w.answered {
			continue
		}
		w.answered = true
		w.answers <- secretAnswer{}
		close(w.abort)
	}
}

// admit counts a request of session's at now, refusing it when the
// session asked too often or the user declined it a moment ago.
func (a *secretAsks) admit(session string, now time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.limits == nil {
		a.limits = map[string]*secretLimit{}
	}
	l := a.limits[session]
	if l == nil {
		l = &secretLimit{}
		a.limits[session] = l
	}
	if wait := l.denied.Add(secretCooldown).Sub(now); wait > 0 {
		return fmt.Errorf("the user declined a secret a moment ago; ask again in %ds, if at all", int(wait.Seconds()+0.999))
	}
	kept := l.asked[:0]
	for _, t := range l.asked {
		if now.Sub(t) < secretRateWindow {
			kept = append(kept, t)
		}
	}
	l.asked = kept
	if len(l.asked) >= secretRateMax {
		return fmt.Errorf("a session asks for %d secrets a minute at most; wait and ask again", secretRateMax)
	}
	l.asked = append(l.asked, now)
	return nil
}

// checkCooldown reports an error if session is still within the post-denial
// cooldown at now.
func (a *secretAsks) checkCooldown(session string, now time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.limits[session]; l != nil {
		if wait := l.denied.Add(secretCooldown).Sub(now); wait > 0 {
			return fmt.Errorf("the user declined a secret a moment ago; ask again in %ds, if at all", int(wait.Seconds()+0.999))
		}
	}
	return nil
}

// denied notes the user declining a request of session's at now.
func (a *secretAsks) denied(session string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.limits == nil {
		a.limits = map[string]*secretLimit{}
	}
	l := a.limits[session]
	if l == nil {
		l = &secretLimit{}
		a.limits[session] = l
	}
	l.denied = now
}

// forget forgets how often session asked, as it closes.
func (a *secretAsks) forget(session string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.limits, session)
}

// sessionSecrets are the secrets the user gave sessions, by ID: in this
// daemon's memory alone, until they expire, are used once when single
// use, are dropped, or their session ends, restarts or hands off. A
// secret leaving is wiped.
type sessionSecrets struct {
	mu   sync.Mutex
	byID map[string]*heldSecret
	// done is the done channel of the session each session ID's secrets
	// were given to: its ending drops them.
	done map[string]<-chan struct{}
}

type heldSecret struct {
	session   string
	value     []byte
	env       string
	expires   time.Time
	singleUse bool
	timer     *time.Timer
}

// put holds value, which it takes, for session sid until ttl passes or
// done, the session's, is closed, and returns its ID and when it expires.
func (h *sessionSecrets) put(sid string, done <-chan struct{}, value []byte, env string, ttl time.Duration, singleUse bool) (string, time.Time) {
	var b [12]byte
	_, _ = rand.Read(b[:])
	id := "sec_" + hex.EncodeToString(b[:])
	expires := time.Now().Add(ttl)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byID == nil {
		h.byID, h.done = map[string]*heldSecret{}, map[string]<-chan struct{}{}
	}
	held := &heldSecret{session: sid, value: value, env: env, expires: expires, singleUse: singleUse}
	held.timer = time.AfterFunc(ttl, func() { h.drop(sid, id) })
	h.byID[id] = held
	if done != nil && h.done[sid] != done {
		h.done[sid] = done
		go func() {
			<-done
			h.dropSessionIfDone(sid, done)
		}()
	}
	return id, expires
}

// dropSessionIfDone wipes session's secrets only if done is still the
// session's current done channel, checked under the same lock so an
// in-place restart cannot race with a stale done watcher.
func (h *sessionSecrets) dropSessionIfDone(session string, done <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done[session] != done {
		return
	}
	for id, held := range h.byID {
		if held.session == session {
			h.wipeLocked(id, held)
		}
	}
	delete(h.done, session)
}

// take is a copy of the secret id of session's, which a single-use secret
// gives once.
func (h *sessionSecrets) take(session, id string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	held, ok := h.byID[id]
	if !ok || held.session != session || !time.Now().Before(held.expires) {
		return nil, errSecretGone
	}
	out := append([]byte(nil), held.value...)
	if held.singleUse {
		h.wipeLocked(id, held)
	}
	return out, nil
}

// drop wipes the secret id of session's, reporting whether there was one.
func (h *sessionSecrets) drop(session, id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	held, ok := h.byID[id]
	if !ok || held.session != session {
		return false
	}
	h.wipeLocked(id, held)
	return true
}

// dropSession wipes every secret of session's.
func (h *sessionSecrets) dropSession(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, held := range h.byID {
		if held.session == session {
			h.wipeLocked(id, held)
		}
	}
	delete(h.done, session)
}

func (h *sessionSecrets) wipeLocked(id string, held *heldSecret) {
	held.timer.Stop()
	clear(held.value)
	held.value = nil
	delete(h.byID, id)
}

// endSessionSecrets interrupts what session id's agent asks for and wipes
// what it was given, as the session closes, restarts or hands off.
func (d *Daemon) endSessionSecrets(id string) {
	d.secretAsks.abortSession(id)
	d.secrets.dropSession(id)
	helper.RemoveSessionSecretFiles(id)
	d.mcpExecs.forget(id)
}
