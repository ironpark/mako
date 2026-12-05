package gui

import (
	"cmp"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type ompModelSearch struct {
	query string
	rows  ompview.ModelPickerResult
	ok    bool
}

func (m *model) ompLiveModelBrowser(id string, state *modelPickerState, fallback []*protocol.AgentModel, current, effort string, efforts []string, choose func(model, role, effort string)) ggui.Widget {
	return ggui.If(state.open, func() ggui.Widget {
		search := ggui.State[*ompModelSearch](nil)
		commit := func(model, role, effort string) {
			state.open.Set(false)
			state.query.Set("")
			choose(model, role, effort)
		}
		p := newPicker(state.open, state.query, func(raw string) []pickRow {
			query := strings.TrimSpace(raw)
			r := search.Get()
			if r != nil && r.query == query && r.ok {
				return ompNativeModelRows(r.rows, query, commit)
			}
			if query != "" && (r == nil || r.query != query) {
				return nil
			}
			return ompFallbackModelRows(fallback, current, query, commit)
		})
		p.Height = 234
		ggui.Effect(func() ggui.Cleanup {
			rows := p.rows.Get()
			ggui.UntrackDo(func() {
				p.sel.Set(p.step(rows, -1, 1))
				p.offset.Set(0)
			})
			return nil
		})
		ggui.Effect(func() ggui.Cleanup {
			query := strings.TrimSpace(state.query.Get())
			if m.post == nil {
				return nil
			}
			var obsolete bool
			delay := 110 * time.Millisecond
			if query == "" {
				delay = 0
			}
			timer := time.AfterFunc(delay, func() {
				m.post(func() {
					if obsolete || !ggui.Peek(state.open) || strings.TrimSpace(ggui.Peek(state.query)) != query {
						return
					}
					ompAction(m, id, "models.picker", ompview.ModelPickerQuery{Query: query}, func(rows ompview.ModelPickerResult, err error) {
						if !obsolete && ggui.Peek(state.open) && strings.TrimSpace(ggui.Peek(state.query)) == query {
							search.Set(&ompModelSearch{query: query, rows: rows, ok: err == nil})
						}
					})
				})
			})
			return func() { obsolete = true; timer.Stop() }
		})
		field := widget.TextInput(state.query).Placeholder(T("Search models")).Name(T("Search models")).
			Style(ggui.TextStyle{Size: 13.5}).OnKey(p.key)
		input := widget.Box(widget.Row(icon("search").Size(14).Color(skin.Muted), widget.Expanded(field)).Gap(8).Align(widget.AlignCenter)).
			Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(7, 10)
		list := ggui.View(p.rows, func(rows []pickRow) ggui.Widget {
			items := make([]ggui.Widget, 0, len(rows))
			for i, row := range rows {
				items = append(items, p.row(i, row))
			}
			return widget.Column(items...).Stretch()
		})
		height := ggui.Map(p.rows, func(rows []pickRow) float64 { return min(p.Height, float64(len(rows))*pickRowHeight) })
		results := widget.Box(widget.Scroll(list).BindOffset(p.offset).Bar(skin.Surface3).Gutter()).BindHeight(height)
		status := ggui.Reactive(func() ggui.Widget {
			q, r := strings.TrimSpace(state.query.Get()), search.Get()
			text := ""
			switch {
			case r == nil || r.query != q:
				text = T("Searching OMP models…")
			case !r.ok:
				text = T("Live results unavailable. Showing cached models.")
			case len(r.rows.Rows) == 0:
				text = T("No matching models")
			case int64(len(r.rows.Rows)) < r.rows.Total:
				text = Tf("Showing %d of %d models. Refine your search.", len(r.rows.Rows), r.rows.Total)
			}
			if text == "" {
				return nil
			}
			return widget.Box(widget.Text(text).Size(12).Color(skin.Muted)).Pad(3, 8)
		})
		thinking := ggui.Reactive(func() ggui.Widget {
			levels, from := efforts, effort
			if r := search.Get(); r != nil && r.ok {
				for _, row := range r.rows.Rows {
					if row.Current && row.Role == "" && len(row.Thinking) > 0 {
						levels, from = row.Thinking, cmp.Or(row.ThinkingLevel, from)
						break
					}
				}
			}
			if len(levels) == 0 {
				return nil
			}
			effortBind := ggui.Bind(func() string { return from }, func(to string) {
				if to != from {
					commit("", "", to)
				}
			})
			return widget.Row(
				widget.Text(T("Reasoning effort")).Size(12.5).Color(skin.Muted), widget.Spacer(),
				ui.Select(effortBind).Options(levels).Format(effortLabel).Name(T("Reasoning effort")),
			).Gap(8).Align(widget.AlignCenter)
		})
		return widget.Box(widget.Column(input, results, status, thinking).Gap(6).Stretch()).Pad(8)
	})
}

func ompNativeModelRows(result ompview.ModelPickerResult, query string, choose func(string, string, string)) []pickRow {
	rows := make([]pickRow, 0, len(result.Rows)+2)
	for i, row := range result.Rows {
		if query == "" && i == 0 && result.Recent > 0 {
			rows = append(rows, pickRow{Label: T("Recent"), Disabled: true})
		}
		if query == "" && i == result.Recent {
			rows = append(rows, pickRow{Label: T("Available models"), Disabled: true})
		}
		if i == 0 && strings.HasPrefix(query, "@") {
			rows = append(rows, pickRow{Label: T("Quick roles"), Disabled: true})
		}
		rows = append(rows, ompModelRow(row, choose))
	}
	return rows
}

func ompFallbackModelRows(models []*protocol.AgentModel, current, query string, choose func(string, string, string)) []pickRow {
	var rows []pickRow
	q := strings.ToLower(query)
	for _, model := range models {
		id, name := model.GetId(), model.GetName()
		if id == "" {
			continue
		}
		row := ompview.ModelPickerRow{ID: id, Name: name, Roles: model.GetRoles(), Current: id == current, OverContext: model.GetOverflow()}
		if role, roleQuery := strings.CutPrefix(q, "@"); roleQuery {
			for _, r := range model.GetQuickRoles() {
				if strings.Contains(strings.ToLower(r), role) {
					row.Role = r
					rows = append(rows, ompModelRow(row, choose))
				}
			}
		} else if strings.Contains(strings.ToLower(id+" "+name+" "+strings.Join(row.Roles, " ")), q) {
			rows = append(rows, ompModelRow(row, choose))
		}
	}
	return rows
}

func ompModelRow(row ompview.ModelPickerRow, choose func(string, string, string)) pickRow {
	label := cmp.Or(row.Name, row.ID)
	if row.Role != "" {
		label = "@" + row.Role + "  " + label
	}
	var glyph ggui.Widget
	detail := row.ID
	if len(row.Roles) > 0 && row.Role == "" {
		detail += " · " + strings.Join(row.Roles, ", ")
	}
	if row.Current {
		glyph = icon("check").Size(14).Color(skin.AccentBright)
	}
	if row.OverContext {
		detail = T("Context too large") + " · " + detail
		warning := ui.Tooltip(icon("triangle-alert").Size(14).Color(skin.DotWaiting), T("The current conversation exceeds this model's context window."))
		if glyph != nil {
			glyph = widget.Row(glyph, warning).Gap(4).Align(widget.AlignCenter)
		} else {
			glyph = warning
		}
	}
	return pickRow{Label: label, Detail: detail, Icon: glyph, Run: func() { choose(row.ID, row.Role, row.ThinkingLevel) }}
}

func (m *model) ompModelsPanel(id string, open ggui.Binding[bool]) ggui.Widget {
	body := ggui.If(open, func() ggui.Widget {
		s, _ := m.session(id)
		accounts := widget.Text(T("Manage provider accounts from the session node's Mako window.")).Size(12.5).Color(skin.Muted)
		var accountControls ggui.Widget = accounts
		if m.remoteID(s.GetNodeId()) == "" {
			accountControls = m.ompModelAccounts(id)
		}
		content := widget.Column(m.ompSlowModeControl(id), hline(), accountControls).Gap(12).Stretch()
		return widget.Box(widget.Scroll(content).Shrink().Bar(skin.Surface3)).MaxHeight(500)
	})
	return keyedDialog(open, body).Title(T("OMP models and accounts")).Width(565)
}

func (m *model) ompSlowModeControl(id string) ggui.Widget {
	state := ggui.State[*ompview.SlowModeState](nil)
	failure := ggui.State("")
	busy := ggui.State(false)
	confirm := ggui.State[*ompview.SlowModeChange](nil)
	alive, reading := true, false
	load := func() {
		if !alive || reading || ggui.Peek(busy) {
			return
		}
		reading = true
		ompAction(m, id, "models.slow_state", nil, func(next ompview.SlowModeState, err error) {
			reading = false
			if !alive || ggui.Peek(busy) {
				return
			}
			if err == nil {
				cur := ggui.Peek(state)
				if cur == nil || *cur != next {
					if cur == nil {
						failure.Set("")
					}
					state.Set(&next)
				}
			} else if ggui.Peek(state) == nil {
				failure.Set(T("Could not read Slow Mode."))
			}
		})
	}
	ggui.Effect(func() ggui.Cleanup {
		ggui.UntrackDo(load)
		stop := m.every(3*time.Second, load)
		return func() { alive = false; stop() }
	})
	set := func(p ompview.SlowModeChange) {
		confirm.Set(nil)
		busy.Set(true)
		failure.Set("")
		ompAction(m, id, "models.slow_set", p, func(next ompview.SlowModeState, err error) {
			if !alive {
				return
			}
			busy.Set(false)
			if err != nil {
				failure.Set(T("Could not change Slow Mode. Check the active model and try again."))
				load()
				return
			}
			state.Set(&next)
		})
	}
	return ggui.Reactive(func() ggui.Widget {
		st, errText, pending := state.Get(), failure.Get(), confirm.Get()
		rows := []ggui.Widget{widget.Text(T("Slow Mode")).Size(14).Weight(ggui.WeightSemibold)}
		switch {
		case st == nil:
			rows = append(rows, ompModelsNote(cmp.Or(errText, T("Checking Slow Mode…"))))
		case pending != nil:
			p := *pending
			p.ConfirmedGlobal = true
			rows = append(rows, ompModelsQuestion(T("This changes Slow Mode for the provider in all OMP sessions on this node."),
				T("Change for all sessions"), func() { confirm.Set(nil) }, func() { set(p) }, false))
		case st.Scope == ompview.SlowModeUnavailable:
			rows = append(rows, ompModelsNote(T("The active model does not support Slow Mode.")))
		default:
			label, action := T("Slow Mode is off for this session."), T("Turn on")
			if st.Enabled {
				label, action = T("Slow Mode is on for this session."), T("Turn off")
			}
			if st.Scope == ompview.SlowModeGlobal {
				label = T("Slow Mode is off for all sessions using this provider.")
				if st.Enabled {
					label = T("Slow Mode is on for all sessions using this provider.")
				}
			}
			rows = append(rows, widget.Row(widget.Expanded(ompModelsNote(label)), ui.Button(action, func() {
				p := ompview.SlowModeChange{Model: st.Model, Scope: st.Scope, Enabled: new(!st.Enabled)}
				if st.Scope == ompview.SlowModeGlobal {
					confirm.Set(&p)
				} else {
					set(p)
				}
			}).Outline().Disabled(busy.Get()).Pad(4, 9)).Gap(8).Align(widget.AlignCenter))
			if errText != "" {
				rows = append(rows, ompModelsNote(errText))
			}
		}
		return ompModelsCard(rows...)
	})
}

type ompAccountsPanel struct {
	m           *model
	id          string
	alive       bool
	reading     bool
	statusEpoch uint64
	accountRead uint64
	status      *ggui.StateValue[ompview.LoginStatus]
	providers   *ggui.StateValue[[]ompview.LoginProvider]
	selected    *ggui.StateValue[string]
	accounts    *ggui.StateValue[*[]ompview.LogoutAccount]
	busy        *ggui.StateValue[bool]
	notice      *ggui.StateValue[string]
	confirm     *ggui.StateValue[*ompAccountConfirmation]
	callback    *ggui.StateValue[string]
}

type ompAccountConfirmation struct {
	body, action string
	run          func()
	destructive  bool
}

func (m *model) ompModelAccounts(id string) ggui.Widget {
	p := &ompAccountsPanel{
		m: m, id: id, alive: true, status: ggui.State(ompview.LoginStatus{}),
		providers: ggui.State[[]ompview.LoginProvider](nil), selected: ggui.State(""),
		accounts: ggui.State[*[]ompview.LogoutAccount](nil), busy: ggui.State(false), notice: ggui.State(""),
		confirm: ggui.State[*ompAccountConfirmation](nil), callback: ggui.State(""),
	}
	ggui.Effect(func() ggui.Cleanup {
		ggui.UntrackDo(p.poll)
		stop := m.every(850*time.Millisecond, func() {
			if ggui.Peek(p.status).Phase.Active() {
				p.poll()
			}
		})
		return func() { p.alive = false; stop() }
	})
	return ggui.Reactive(func() ggui.Widget {
		rows := []ggui.Widget{widget.Text(T("Provider accounts")).Size(14).Weight(ggui.WeightSemibold)}
		status := p.status.Get()
		if c := p.confirm.Get(); c != nil {
			return ompModelsCard(append(rows, ompModelsQuestion(c.body, c.action, func() { p.confirm.Set(nil) }, func() {
				p.confirm.Set(nil)
				c.run()
			}, c.destructive))...)
		}
		if notice := p.notice.Get(); notice != "" {
			rows = append(rows, ompModelsNote(notice))
		}
		if status.Phase.Active() {
			return ompModelsCard(append(rows, p.loginView(status))...)
		}
		providers := p.providers.Get()
		if len(providers) == 0 {
			if providers != nil {
				rows = append(rows, ompModelsNote(T("No OMP providers are available.")))
			} else if p.notice.Get() == "" {
				rows = append(rows, ompModelsNote(T("Loading providers…")))
			} else {
				rows = append(rows, ui.Button(T("Retry"), p.poll).Outline())
			}
			return ompModelsCard(rows...)
		}
		ids := make([]string, 0, len(providers))
		var provider ompview.LoginProvider
		selected := p.selected.Get()
		for _, pro := range providers {
			ids = append(ids, pro.ID)
			if pro.ID == selected {
				provider = pro
			}
		}
		selectProvider := ui.Select(ggui.Bind(p.selected.Get, p.selectProvider)).Options(ids).Format(func(id string) string {
			for _, provider := range providers {
				if provider.ID == id {
					return cmp.Or(provider.Name, provider.ID)
				}
			}
			return id
		}).Name(T("Provider")).Disabled(p.busy.Get())
		name := cmp.Or(provider.Name, provider.ID)
		var header []ggui.Widget
		header = append(header, widget.Expanded(selectProvider))
		if provider.Authenticated {
			header = append(header, widget.Text(T("Authenticated")).Size(11.5).Color(skin.Muted))
		}
		if provider.Available {
			header = append(header, ui.Button(T("Sign in"), func() {
				p.confirm.Set(&ompAccountConfirmation{
					body: Tf("Sign in to %s? The new credential is shared by OMP sessions on this node.", name), action: T("Sign in"),
					run: func() { p.startLogin(provider.ID) },
				})
			}).Disabled(p.busy.Get()).Pad(4, 9))
		}
		rows = append(rows, widget.Row(header...).Gap(8).Align(widget.AlignCenter))
		if accounts := p.accounts.Get(); accounts != nil {
			if len(*accounts) == 0 {
				rows = append(rows, ompModelsNote(T("No stored accounts for this provider.")))
			}
			for _, account := range *accounts {
				label := cmp.Or(account.Label, name)
				items := []ggui.Widget{widget.Expanded(widget.Text(label).Size(13).NoWrap().Ellipsis())}
				if account.Active {
					items = append(items, widget.Text(T("Active")).Size(11.5).Color(skin.Muted))
				}
				items = append(items, ui.Button(T("Sign out"), func() {
					p.confirm.Set(&ompAccountConfirmation{
						body:   Tf("Sign out of %s? This removes the stored credential for all OMP sessions on this node.", label),
						action: T("Sign out"), destructive: true, run: func() { p.logout(provider.ID, account.ID) },
					})
				}).Outline().Disabled(p.busy.Get()).Pad(4, 9))
				rows = append(rows, widget.Row(items...).Gap(8).Align(widget.AlignCenter))
			}
		}
		return ompModelsCard(rows...)
	})
}

func (p *ompAccountsPanel) poll() {
	if !p.alive || p.reading || ggui.Peek(p.busy) {
		return
	}
	p.reading = true
	epoch := p.statusEpoch
	ompAction(p.m, p.id, "models.login_status", nil, func(next ompview.LoginStatus, err error) {
		p.reading = false
		if !p.alive || ggui.Peek(p.busy) {
			return
		}
		if epoch != p.statusEpoch {
			p.poll()
			return
		}
		if err != nil {
			p.notice.Set(T("Could not read OMP sign-in status."))
			return
		}
		current := ggui.Peek(p.status)
		challengeChanged := ompLoginPromptID(current.Challenge) != ompLoginPromptID(next.Challenge)
		phaseChanged := current.FlowID != next.FlowID || current.Phase != next.Phase
		if challengeChanged {
			p.callback.Set("")
		}
		if phaseChanged || challengeChanged || current.BrowserURL != next.BrowserURL {
			p.status.Set(next)
		}
		if phaseChanged {
			switch next.Phase {
			case ompview.LoginSucceeded:
				p.notice.Set(T("Signed in to OMP."))
			case ompview.LoginCanceled:
				p.notice.Set(T("OMP sign-in canceled."))
			case ompview.LoginFailed:
				if next.NeedsTerminal {
					p.notice.Set(T("This provider cannot sign in through OMP RPC."))
				} else {
					p.notice.Set(T("OMP sign-in failed."))
				}
			}
		}
		if next.Phase.Active() {
			return
		}
		if ggui.Peek(p.providers) == nil || phaseChanged && next.Phase == ompview.LoginSucceeded {
			p.loadProviders(next)
		}
	})
}

func ompLoginPromptID(challenge *ompview.LoginPrompt) string {
	if challenge == nil {
		return ""
	}
	return challenge.ID
}

func (p *ompAccountsPanel) loadProviders(status ompview.LoginStatus) {
	if !p.alive {
		return
	}
	ompAction(p.m, p.id, "models.login_providers", nil, func(providers []ompview.LoginProvider, err error) {
		if !p.alive {
			return
		}
		if err != nil {
			p.notice.Set(T("Could not load OMP providers."))
			return
		}
		if providers == nil {
			providers = []ompview.LoginProvider{}
		}
		p.providers.Set(providers)
		if len(providers) == 0 {
			p.selected.Set("")
			p.accounts.Set(nil)
			return
		}
		provider := cmp.Or(status.Provider, ggui.Peek(p.selected))
		if !slices.ContainsFunc(providers, func(p ompview.LoginProvider) bool { return p.ID == provider }) {
			provider = providers[0].ID
		}
		p.selectProvider(provider)
	})
}

func (p *ompAccountsPanel) selectProvider(provider string) {
	p.selected.Set(provider)
	p.accounts.Set(nil)
	p.accountRead++
	read := p.accountRead
	ompAction(p.m, p.id, "models.logout_accounts", ompview.AccountProvider{Provider: provider}, func(accounts []ompview.LogoutAccount, err error) {
		if !p.alive || read != p.accountRead {
			return
		}
		if err != nil {
			p.notice.Set(T("Could not load stored OMP accounts."))
			return
		}
		p.accounts.Set(&accounts)
	})
}

func (p *ompAccountsPanel) startLogin(provider string) {
	p.statusEpoch++
	p.busy.Set(true)
	p.notice.Set("")
	ompAction(p.m, p.id, "models.login_start", ompview.LoginStart{AccountProvider: ompview.AccountProvider{Provider: provider}, Confirmed: true}, func(status ompview.LoginStatus, err error) {
		if !p.alive {
			return
		}
		p.busy.Set(false)
		if err != nil {
			p.notice.Set(T("Could not start OMP sign-in."))
			return
		}
		p.status.Set(status)
		p.poll()
	})
}

func (p *ompAccountsPanel) logout(provider string, id int64) {
	p.busy.Set(true)
	p.notice.Set("")
	request := ompview.LogoutAccountRequest{AccountProvider: ompview.AccountProvider{Provider: provider}, ID: id, Confirmed: true}
	ompAction(p.m, p.id, "models.logout", request, func(result ompview.LogoutAccountResult, err error) {
		if !p.alive {
			return
		}
		p.busy.Set(false)
		switch {
		case err != nil:
			p.notice.Set(T("Could not sign out of the selected OMP account."))
		case result.RevocationFailed:
			p.notice.Set(T("OMP removed the credential, but the provider did not revoke it."))
		case result.StillAuthenticated:
			p.notice.Set(T("Signed out. Another credential still authenticates this provider."))
		default:
			p.notice.Set(T("Signed out of the selected OMP account."))
		}
		p.loadProviders(ompview.LoginStatus{Provider: provider})
	})
}

func (p *ompAccountsPanel) loginView(status ompview.LoginStatus) ggui.Widget {
	if status.Phase == ompview.LoginCanceling {
		return ompModelsNote(T("Waiting for the provider to end sign-in…"))
	}
	flow := ompview.LoginFlow{FlowID: status.FlowID}
	var rows []ggui.Widget
	if status.BrowserURL != "" {
		u, _ := url.Parse(status.BrowserURL)
		rows = append(rows, ompModelsNote(T("Complete sign-in in your browser, then return to Mako.")),
			ui.Button(Tf("Open %s in browser", u.Hostname()), func() {
				current := ggui.Peek(p.status)
				if current.FlowID == flow.FlowID && current.Phase == ompview.LoginWaiting && current.BrowserURL == status.BrowserURL {
					open := p.m.openExternalURL
					if open == nil {
						open = platform.OpenURL
					}
					if err := open(status.BrowserURL); err != nil {
						p.notice.Set(T("Could not open the browser."))
					}
				}
			}).Outline())
	} else if status.Challenge == nil {
		rows = append(rows, ompModelsNote(T("Waiting for the provider's sign-in page…")))
	}
	cancel := func() {
		p.sendLoginAction("models.login_cancel", flow)
	}
	if challenge := status.Challenge; challenge != nil {
		reply := ompview.LoginReply{LoginFlow: flow, ChallengeID: challenge.ID}
		if challenge.Kind == ompview.LoginRisk {
			reply.AcceptRisk = true
			return ompModelsQuestion(T("OMP warns that this sign-in may violate the provider's terms or put your account at risk."),
				T("Accept risk and continue"), cancel, func() { p.sendLoginAction("models.login_reply", reply) }, false)
		}
		input := p.callback
		submit := func(text string) {
			if strings.TrimSpace(text) == "" || ggui.Peek(p.busy) {
				return
			}
			input.Set("")
			p.sendLoginAction("models.login_reply", ompview.LoginReply{LoginFlow: flow, ChallengeID: challenge.ID, Callback: text})
		}
		label := T("Authorization code or redirect URL")
		rows = append(rows, widget.Row(
			widget.Expanded(widget.TextInput(input).Placeholder(label).Name(label).OnSubmit(submit)),
			ui.Button(T("Continue"), func() { submit(ggui.Peek(input)) }).BindDisabled(ggui.Map(input, func(s string) bool { return strings.TrimSpace(s) == "" })).Pad(4, 9),
		).Gap(8).Align(widget.AlignCenter))
	}
	rows = append(rows, widget.Row(widget.Spacer(), ui.Button(T("Cancel sign-in"), cancel).Ghost().Pad(4, 9)))
	return widget.Column(rows...).Gap(8).Stretch()
}

func (p *ompAccountsPanel) sendLoginAction(command string, request any) {
	if ggui.Peek(p.busy) {
		return
	}
	p.statusEpoch++
	p.busy.Set(true)
	p.notice.Set("")
	ompAction(p.m, p.id, command, request, func(_ struct{}, err error) {
		if !p.alive {
			return
		}
		p.busy.Set(false)
		if err != nil {
			p.notice.Set(T("Could not send the OMP sign-in reply."))
		} else {
			next := ggui.Peek(p.status)
			next.Challenge = nil
			if command == "models.login_cancel" {
				next.Phase = ompview.LoginCanceling
				next.BrowserURL = ""
			}
			p.status.Set(next)
			p.callback.Set("")
		}
		p.poll()
	})
}

func ompModelsQuestion(body, action string, cancel, confirm func(), destructive bool) ggui.Widget {
	button := ui.Button(action, confirm).Pad(4, 9)
	if destructive {
		button.Destructive()
	}
	return widget.Column(ompModelsNote(body), widget.Row(widget.Spacer(), ui.Button(T("Cancel"), cancel).Ghost().Pad(4, 9), button).Gap(6)).Gap(8).Stretch()
}

func ompModelsNote(text string) ggui.Widget {
	return widget.Text(text).Size(12.5).Color(skin.Muted)
}

func ompModelsCard(rows ...ggui.Widget) ggui.Widget {
	return widget.Box(widget.Column(rows...).Gap(9).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(10, 12)
}
