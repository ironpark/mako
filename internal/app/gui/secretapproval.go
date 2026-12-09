package gui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A secret an agent asks for (request_secret, mako-secret request) comes
// as an approval of kind secret on its session, holding a key the
// session's daemon made for the request. Chat's card is the only place it
// is typed: the bar over the terminal and the inbox send the user there,
// and the keyboard's allow does nothing to it. The card shows what mako
// itself knows of who asks, apart from what the agent wrote, which is
// quoted as the agent's; the secret is sealed to the request's key here,
// so no node that relays the answer reads it, and the card stays, the
// secret typed, until the daemon says it took it.

// secretRequest is a secret approval as this window reads its input: the
// agent's name, prompt and variable, and what the daemon filled in itself.
type secretRequest struct {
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

// readSecretRequest reads the secret approval a holds. What the agent
// wrote is cleaned again of controls and direction marks, as the daemon
// cleaned it, so that nothing it wrote can pass for the window's own.
func readSecretRequest(a *protocol.Approval) secretRequest {
	var r secretRequest
	_ = json.Unmarshal([]byte(a.GetInput()), &r)
	if r.Name == "" {
		r.Name = a.GetDetail()
	}
	r.Name = plainAgentText(r.Name, false, 64*4)
	r.Prompt = plainAgentText(r.Prompt, true, 512)
	r.Env = plainAgentText(r.Env, false, 64)
	return r
}

// readSecretRequestFor reads the secret approval a holds and overrides
// node, session, agent, and project metadata from the mesh-authenticated
// SessionInfo and Nodes list so a remote peer cannot spoof them in
// Approval.input.
func readSecretRequestFor(a *protocol.Approval, info *protocol.SessionInfo, nodes []*protocol.Node) secretRequest {
	r := readSecretRequest(a)
	if info != nil {
		if id := info.GetNodeId(); id != "" {
			if n := nodeName(nodes, id); n != "" {
				r.NodeName = n
			}
		}
		if name := info.GetName(); name != "" {
			r.SessionName = name
		}
		if agent := info.GetAgent(); agent != "" {
			r.Agent = agent
		}
		if proj := info.GetProject(); proj != "" {
			r.Project = proj
		}
	}
	return r
}

const maxAgentTextLines = 12

// plainAgentText is s, which an agent wrote, without control characters
// (but up to maxAgentTextLines line breaks, where lines are kept) or
// spoofing/bidirectional formatting, and cut at max bytes.
func plainAgentText(s string, lines bool, max int) string {
	var b strings.Builder
	nl := 0
	for _, r := range s {
		switch {
		case r == '\n' && lines && nl < maxAgentTextLines:
			if b.Len()+1 > max {
				return strings.TrimSpace(b.String())
			}
			b.WriteByte('\n')
			nl++
		case r == '\n' || r == '\t' || r == '\u2028' || r == '\u2029':
			if b.Len()+1 > max {
				return strings.TrimSpace(b.String())
			}
			b.WriteByte(' ')
		case r == utf8.RuneError, protocol.Spoofing(r), unicode.Is(unicode.Bidi_Control, r), unicode.Is(unicode.Join_Control, r):
		default:
			if b.Len()+utf8.RuneLen(r) > max {
				return strings.TrimSpace(b.String())
			}
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// trusted is what mako, not the agent, says of who asks: its node,
// session, agent and project, and how long the secret is kept.
func (r secretRequest) trusted() []string {
	var parts []string
	project := ""
	if r.Project != "" {
		project = projectName(r.Project)
	}
	for _, p := range []string{r.NodeName, r.SessionName, r.Agent, project} {
		if p = plainAgentText(p, false, 200); p != "" {
			parts = append(parts, p)
		}
	}
	if r.TTLSeconds > 0 {
		parts = append(parts, Tf("kept %s", secretTTL(r.TTLSeconds)))
	}
	if r.SingleUse {
		parts = append(parts, T("used once"))
	}
	if r.Sandboxed {
		parts = append(parts, T("sandboxed"))
	}
	return parts
}

// secretTTL says how long a secret is kept, of seconds.
func secretTTL(seconds int) string {
	if seconds%60 == 0 {
		return Tf("%d min", seconds/60)
	}
	return Tf("%d s", seconds)
}

// secretDraft is a secret being typed into a request's card, kept with
// the window, so that a card built again keeps it, and never written
// anywhere: its text, whether it is typed on several lines, whether local
// authentication or sending is in flight, and why the last send was refused.
type secretDraft struct {
	text           *ggui.StateValue[string]
	multiline      *ggui.StateValue[bool]
	authenticating *ggui.StateValue[bool]
	sending        *ggui.StateValue[bool]
	err            *ggui.StateValue[string]
}

// secretDraftKey keys the draft of approval approvalID of session sessionID.
func secretDraftKey(sessionID, approvalID string) string {
	return sessionID + "\x00" + approvalID
}

// secretDraftOf is the draft of approval a of session id, made if need be.
// The drafts of the session's earlier requests go: one is answered, or
// withdrawn, once another is shown.
func (m *model) secretDraftOf(id string, a *protocol.Approval) *secretDraft {
	m.pruneSecretDrafts(id, a.GetId())
	k := secretDraftKey(id, a.GetId())
	if d, ok := m.secretDrafts[k]; ok {
		return d
	}
	if m.secretDrafts == nil {
		m.secretDrafts = map[string]*secretDraft{}
	}
	d := &secretDraft{
		text:           ggui.State(""),
		multiline:      ggui.State(false),
		authenticating: ggui.State(false),
		sending:        ggui.State(false),
		err:            ggui.State(""),
	}
	m.secretDrafts[k] = d
	return d
}

// pruneSecretDrafts clears and forgets the drafts of session id's requests
// but approval keep's ("" for none).
func (m *model) pruneSecretDrafts(id, keep string) {
	for k, d := range m.secretDrafts {
		if sid, aid, _ := strings.Cut(k, "\x00"); sid == id && aid != keep {
			d.text.Set("")
			d.err.Set("")
			delete(m.secretDrafts, k)
		}
	}
}

// retainSecretDrafts clears and forgets any secret draft not belonging to
// a currently pending ToolSecret approval in sessions.
func (m *model) retainSecretDrafts(sessions []*protocol.SessionInfo) {
	if len(m.secretDrafts) == 0 {
		return
	}
	live := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		if a := s.GetApproval(); a != nil && a.GetKind() == protocol.ToolSecret {
			live[secretDraftKey(s.GetId(), a.GetId())] = true
		}
	}
	for k, d := range m.secretDrafts {
		if !live[k] {
			d.text.Set("")
			d.err.Set("")
			delete(m.secretDrafts, k)
		}
	}
}

// clearSecretDrafts clears and forgets every secret draft held in memory.
func (m *model) clearSecretDrafts() {
	for k, d := range m.secretDrafts {
		d.text.Set("")
		d.err.Set("")
		delete(m.secretDrafts, k)
	}
}

// dropSecretDraft clears and forgets the draft of approval approvalID of
// session id.
func (m *model) dropSecretDraft(id, approvalID string) {
	k := secretDraftKey(id, approvalID)
	if d, ok := m.secretDrafts[k]; ok {
		d.text.Set("")
		d.err.Set("")
		delete(m.secretDrafts, k)
	}
}

// declineSecret declines the secret approval a of session id, and forgets
// what was typed for it. No-op while local authentication or sending is in flight.
func (m *model) declineSecret(id string, a *protocol.Approval) {
	if d, ok := m.secretDrafts[secretDraftKey(id, a.GetId())]; ok && (ggui.Peek(d.sending) || ggui.Peek(d.authenticating)) {
		return
	}
	m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionDeny})
	m.dropSecretDraft(id, a.GetId())
}

// secretAuthHost returns the active ggui.AuthHost (the Window or Probe owning
// the current handler, else m.host or m.window), or nil when called outside
// any live host.
func (m *model) secretAuthHost() ggui.AuthHost {
	if h, ok := ggui.LookupHost(); ok {
		if ah, ok := h.(ggui.AuthHost); ok && ah != nil {
			return ah
		}
	}
	if ah, ok := m.host.(ggui.AuthHost); ok && ah != nil {
		return ah
	}
	if m.window != nil {
		return m.window
	}
	return nil
}

// answerSecretApproval verifies the user via the platform's local
// authenticator when available, then seals and sends the secret typed for
// approval a of session id. Unlike answerApproval it keeps the card until
// the daemon took the secret, showing it being verified or sent: a canceled
// authentication or daemon refusal leaves the typed secret intact with why
// under it. Taken, what was typed is cleared.
func (m *model) answerSecretApproval(id string, a *protocol.Approval) {
	d := m.secretDraftOf(id, a)
	if ggui.Peek(d.sending) || ggui.Peek(d.authenticating) {
		return
	}
	info, ok := m.session(id)
	if !ok {
		return
	}
	if why := validateSecretText(ggui.Peek(d.text)); why != "" {
		d.err.Set(why)
		return
	}
	if ah := m.secretAuthHost(); ah != nil {
		if auth := ah.Authenticator(); auth != nil && auth.CanAuthenticate() {
			reason := secretAuthReason(a, info, m.sessions.peekNodes())
			d.err.Set("")
			d.authenticating.Set(true)
			ah.Authenticate(context.Background(), reason, func(err error) {
				d.authenticating.Set(false)
				if m.secretDrafts[secretDraftKey(id, a.GetId())] != d {
					return
				}
				if err != nil {
					d.err.Set(secretAuthError(err, ggui.Peek(d.text)))
					return
				}
				curInfo, ok := m.session(id)
				if !ok || curInfo.GetApproval().GetId() != a.GetId() {
					return
				}
				m.sealAndSendSecret(id, curInfo, a, d)
			})
			return
		}
	}
	m.sealAndSendSecret(id, info, a, d)
}

func validateSecretText(text string) string {
	switch {
	case text == "":
		return T("Type the secret first.")
	case len(text) > secretseal.MaxSecret:
		return Tf("A secret is at most %d bytes.", secretseal.MaxSecret)
	}
	return ""
}

func (m *model) sealAndSendSecret(id string, info *protocol.SessionInfo, a *protocol.Approval, d *secretDraft) {
	text := ggui.Peek(d.text)
	if why := validateSecretText(text); why != "" {
		d.err.Set(why)
		return
	}
	plain := []byte(text)
	sealed, err := secretseal.Seal(a.GetSecretPub(), id, a.GetId(), plain)
	clear(plain)
	if err != nil {
		d.err.Set(T("The request's key does not read, so the secret cannot be sealed. Decline it, and have the agent ask again."))
		return
	}
	req := &protocol.AnswerApproval{
		NodeId: m.remoteID(info.GetNodeId()), SessionId: id,
		ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Secret: sealed,
	}
	d.err.Set("")
	d.sending.Set(true)
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.AnswerApproval(ctx, req)
	}, func(_ *protocol.SessionInfo, err error) {
		clear(sealed)
		d.sending.Set(false)
		if err != nil {
			d.err.Set(secretRefusal(err, ggui.Peek(d.text)))
			return
		}
		m.dropSecretDraft(id, a.GetId())
		m.editSession(id, func(s *protocol.SessionInfo) {
			if s.GetApproval().GetId() == a.GetId() {
				s.Approval = nil
			}
		})
		m.link.pollNow()
	})
}

func secretAuthReason(a *protocol.Approval, info *protocol.SessionInfo, nodes []*protocol.Node) string {
	r := readSecretRequestFor(a, info, nodes)
	target := secretAuthTarget(r)
	if r.Name != "" {
		return Tf("send secret %q to %s", r.Name, target)
	}
	return Tf("send a secret to %s", target)
}

func secretAuthTarget(r secretRequest) string {
	switch {
	case r.SessionName != "" && r.NodeName != "":
		return r.SessionName + " (" + r.NodeName + ")"
	case r.SessionName != "":
		return r.SessionName
	case r.NodeName != "":
		return r.NodeName
	default:
		return T("the agent")
	}
}

func secretAuthError(err error, typed string) string {
	switch {
	case errors.Is(err, platform.ErrCanceled), errors.Is(err, context.Canceled):
		return T("Authentication canceled. Secret not sent.")
	case errors.Is(err, platform.ErrAuthFailed):
		return T("Authentication failed. Secret not sent.")
	case errors.Is(err, platform.ErrAuthBusy):
		return T("Authentication is already in progress. Try again.")
	case errors.Is(err, platform.ErrAuthUnavailable), errors.Is(err, platform.ErrUnsupported):
		return T("Authentication is not available. Secret not sent.")
	}
	msg := strings.TrimSpace(err.Error())
	if typed != "" && strings.Contains(msg, typed) {
		msg = strings.ReplaceAll(msg, typed, "…")
	}
	if msg == "" {
		return T("Authentication failed. Secret not sent.")
	}
	return Tf("Authentication failed: %s", msg)
}

// secretRefusal is why a secret was not taken, as the card says it: what
// the daemon said, which never holds the secret, and in case it did, with
// what was typed taken out.
func secretRefusal(err error, typed string) string {
	msg := strings.TrimSpace(err.Error())
	if typed != "" && strings.Contains(msg, typed) {
		msg = strings.ReplaceAll(msg, typed, "…")
	}
	if msg == "" {
		msg = T("It was not taken.")
	}
	return Tf("Not sent: %s", msg)
}

// secretApprovalCard is a secret's approval at the foot of Chat: who asks,
// as mako knows it; what the agent says it is for, quoted as the agent's;
// a field the secret is typed in, hidden; and the answers.
func secretApprovalCard(m *model, id string, a *protocol.Approval) ggui.Widget {
	info, _ := m.session(id)
	r := readSecretRequestFor(a, info, m.sessions.nodes())
	d := m.secretDraftOf(id, a)
	busy := ggui.Derived(func() bool { return d.authenticating.Get() || d.sending.Get() })
	head := widget.Row(
		icon("key-round").Size(16).Color(skin.DotWaiting),
		widget.Expanded(widget.Text(T("The agent asks for a secret")).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
		ui.Toggle(d.multiline, T("Several lines")).Name(T("Type on several lines")).BindDisabled(busy),
	).Gap(8).Align(widget.AlignCenter)
	rows := []ggui.Widget{head}

	// What mako knows of who asks, in a frame of mako's own.
	if parts := r.trusted(); len(parts) > 0 {
		badge := widget.Row(
			icon("shield").Size(13).Color(skin.Muted),
			widget.Expanded(widget.Text(strings.Join(parts, " · ")).Size(12).Weight(ggui.WeightMedium).Selectable()),
		).Gap(6).Align(widget.AlignCenter)
		rows = append(rows, ui.Tooltip(widget.Box(badge).Fill(skin.Surface2).Radius(8).Pad(6, 10),
			T("Filled in by mako: the node, session, agent and project that ask, and how long the secret is kept.")))
	}

	// What the agent says, quoted as its own.
	quote := []ggui.Widget{muted(widget.Text(T("The agent's reason")).Size(11.5).Weight(ggui.WeightMedium))}
	if r.Name != "" {
		quote = append(quote, widget.Text(r.Name).Size(13).Weight(ggui.WeightMedium).Selectable())
	}
	if r.Prompt != "" {
		quote = append(quote, widget.Box(widget.Scroll(widget.Text(r.Prompt).Size(12.5).Selectable()).Shrink().Bar(skin.Surface3)).MaxHeight(160))
	}
	if r.Env != "" {
		quote = append(quote, muted(widget.Text(Tf("For %s", "$"+r.Env)).Size(12).Font(ggui.DefaultMonoFont())))
	}
	rows = append(rows, widget.Box(widget.Column(quote...).Gap(4).Stretch()).Border(1, skin.Border).Radius(8).Pad(8, 12))

	if len(a.GetSecretPub()) == 0 {
		rows = append(rows,
			widget.Text(T("The request carries no key to seal the secret with. Decline it, and have the agent ask again.")).Size(12.5).Color(uitheme.Destructive),
			widget.Wrap(ui.Button(T("Decline"), func() { m.declineSecret(id, a) }).Outline()).Gap(8),
		)
		return approvalFrame(widget.Column(rows...).Gap(10).Stretch())
	}

	send := func() { m.answerSecretApproval(id, a) }
	field := ggui.View(d.multiline, func(lines bool) ggui.Widget {
		f := ui.TextField(d.text).Key("secret:" + a.GetId()).Password().
			Placeholder(T("Type or paste the secret")).Name(T("Secret")).
			BindDisabled(busy).OnSubmit(func(string) { send() })
		if lines {
			f = f.Lines(3)
		}
		return f
	})
	blank := ggui.Derived(func() bool { return d.text.Get() == "" || busy.Get() })
	status := ggui.Derived(func() string {
		switch {
		case d.authenticating.Get():
			return T("Verifying…")
		case d.sending.Get():
			return T("Sending…")
		default:
			return T("Send secret")
		}
	})
	buttons := ggui.View(status, func(label string) ggui.Widget {
		isBusy := ggui.Peek(busy)
		return widget.Wrap(
			ui.Button(label, send).BindDisabled(blank),
			ui.Button(T("Decline"), func() { m.declineSecret(id, a) }).Outline().Disabled(isBusy),
		).Gap(8).RunGap(8).Align(widget.AlignCenter)
	})
	problem := ggui.View(d.err, func(msg string) ggui.Widget {
		if msg == "" {
			return widget.Box()
		}
		return widget.Text(msg).Size(12.5).Color(uitheme.Destructive)
	})
	where := T("Sealed here for the agent's node. The agent's commands get it through mako-secret; it never enters the chat.")
	rows = append(rows, field, problem, buttons, muted(widget.Text(where).Size(12)))
	return approvalFrame(widget.Column(rows...).Gap(10).Stretch())
}
