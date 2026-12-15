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

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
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
			signal.Set(state.open, false)
			signal.Set(state.query, "")
			choose(model, role, effort)
		}
		p := newPicker(state.open, state.query, func(raw string) []pickRow {
			query := strings.TrimSpace(raw)
			r := signal.Get(search)
			if r != nil && r.query == query && r.ok {
				return ompNativeModelRows(r.rows, query, commit)
			}
			if query != "" && (r == nil || r.query != query) {
				return nil
			}
			return ompFallbackModelRows(fallback, current, query, commit)
		})
		p.Height = 234
		signal.Effect(func(read ggui.Read) ggui.Cleanup {
			rows := read.Get(p.rows)
			signal.UntrackDo(func() {
				signal.Set(p.sel, p.step(rows, -1, 1))
				signal.Set(p.offset, 0)
			})
			return nil
		})
		signal.Effect(func(read ggui.Read) ggui.Cleanup {
			query := strings.TrimSpace(read.Get(state.query))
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
					if obsolete || !signal.Peek(state.open) || strings.TrimSpace(signal.Peek(state.query)) != query {
						return
					}
					ompAction(m, id, "models.picker", ompview.ModelPickerQuery{Query: query}, func(rows ompview.ModelPickerResult, err error) {
						if !obsolete && signal.Peek(state.open) && strings.TrimSpace(signal.Peek(state.query)) == query {
							signal.Set(search, &ompModelSearch{query: query, rows: rows, ok: err == nil})
						}
					})
				})
			})
			return func() { obsolete = true; timer.Stop() }
		})
		field := m.bindKeymapTextInput(
			widget.TextInput(state.query).Placeholder(T("Search models")).Name(T("Search models")).
				Style(ggui.TextStyle{Size: 13.5}),
			nil, p.key,
		)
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
		results := widget.Box(skin.Scroll(list).BindOffset(p.offset).Gutter()).BindHeight(height)
		status := ggui.Reactive(func() ggui.Widget {
			q, r := strings.TrimSpace(signal.Get(state.query)), signal.Get(search)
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
			if r := signal.Get(search); r != nil && r.ok {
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
			effortBind := ggui.Bind(func(read ggui.Read) string { return from }, func(turn ggui.UI, to string) {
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
		return widget.Box(widget.HugY(skin.Scroll(content))).MaxHeight(500)
	})
	return surface.Present(open, ui.Dialog(T("OMP models and accounts"), skin.ScrollControls(body)).Width(565))
}

func (m *model) ompSlowModeControl(id string) ggui.Widget {
	state := ggui.State[*ompview.SlowModeState](nil)
	failure := ggui.State("")
	busy := ggui.State(false)
	confirm := ggui.State[*ompview.SlowModeChange](nil)
	alive, reading := true, false
	load := func() {
		if !alive || reading || signal.Peek(busy) {
			return
		}
		reading = true
		ompAction(m, id, "models.slow_state", nil, func(next ompview.SlowModeState, err error) {
			reading = false
			if !alive || signal.Peek(busy) {
				return
			}
			if err == nil {
				cur := signal.Peek(state)
				if cur == nil || *cur != next {
					if cur == nil {
						signal.Set(failure, "")
					}
					signal.Set(state, &next)
				}
			} else if signal.Peek(state) == nil {
				signal.Set(failure, T("Could not read Slow Mode."))
			}
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		signal.UntrackDo(load)
		stop := m.every(3*time.Second, load)
		return func() { alive = false; stop() }
	})
	set := func(p ompview.SlowModeChange) {
		signal.Set(confirm, nil)
		signal.Set(busy, true)
		signal.Set(failure, "")
		ompAction(m, id, "models.slow_set", p, func(next ompview.SlowModeState, err error) {
			if !alive {
				return
			}
			signal.Set(busy, false)
			if err != nil {
				signal.Set(failure, T("Could not change Slow Mode. Check the active model and try again."))
				load()
				return
			}
			signal.Set(state, &next)
		})
	}
	return ggui.Reactive(func() ggui.Widget {
		st, errText, pending := signal.Get(state), signal.Get(failure), signal.Get(confirm)
		rows := []ggui.Widget{widget.Text(T("Slow Mode")).Size(14).Weight(ggui.WeightSemibold)}
		switch {
		case st == nil:
			rows = append(rows, ompModelsNote(cmp.Or(errText, T("Checking Slow Mode…"))))
		case pending != nil:
			p := *pending
			p.ConfirmedGlobal = true
			rows = append(rows, ompModelsQuestion(T("This changes Slow Mode for the provider in all OMP sessions on this node."),
				T("Change for all sessions"), func() { signal.Set(confirm, nil) }, func() { set(p) }, false))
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
			rows = append(rows, widget.Row(widget.Expanded(ompModelsNote(label)), ui.Button(action, func(turn ggui.UI) {
				p := ompview.SlowModeChange{Model: st.Model, Scope: st.Scope, Enabled: new(!st.Enabled)}
				if st.Scope == ompview.SlowModeGlobal {
					turn.Set(confirm, &p)
				} else {
					set(p)
				}
			}).Outline().Disabled(signal.Get(busy)).Pad(4, 9)).Gap(8).Align(widget.AlignCenter))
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
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		signal.UntrackDo(p.poll)
		stop := m.every(850*time.Millisecond, func() {
			if signal.Peek(p.status).Phase.Active() {
				p.poll()
			}
		})
		return func() { p.alive = false; stop() }
	})
	return ggui.Reactive(func() ggui.Widget {
		rows := []ggui.Widget{widget.Text(T("Provider accounts")).Size(14).Weight(ggui.WeightSemibold)}
		status := signal.Get(p.status)
		if c := signal.Get(p.confirm); c != nil {
			return ompModelsCard(append(rows, ompModelsQuestion(c.body, c.action, func() { signal.Set(p.confirm, nil) }, func() {
				signal.Set(p.confirm, nil)
				c.run()
			}, c.destructive))...)
		}
		if notice := signal.Get(p.notice); notice != "" {
			rows = append(rows, ompModelsNote(notice))
		}
		if status.Phase.Active() {
			return ompModelsCard(append(rows, p.loginView(status))...)
		}
		providers := signal.Get(p.providers)
		if len(providers) == 0 {
			if providers != nil {
				rows = append(rows, ompModelsNote(T("No OMP providers are available.")))
			} else if signal.Get(p.notice) == "" {
				rows = append(rows, ompModelsNote(T("Loading providers…")))
			} else {
				rows = append(rows, ui.Button(T("Retry"), signal.Action(p.poll)).Outline())
			}
			return ompModelsCard(rows...)
		}
		ids := make([]string, 0, len(providers))
		var provider ompview.LoginProvider
		selected := signal.Get(p.selected)
		for _, pro := range providers {
			ids = append(ids, pro.ID)
			if pro.ID == selected {
				provider = pro
			}
		}
		selectProvider := ui.Select(signal.Bind(signal.Getter(p.selected), p.selectProvider)).Options(ids).Format(func(id string) string {
			for _, provider := range providers {
				if provider.ID == id {
					return cmp.Or(provider.Name, provider.ID)
				}
			}
			return id
		}).Name(T("Provider")).Disabled(signal.Get(p.busy))
		name := cmp.Or(provider.Name, provider.ID)
		var header []ggui.Widget
		header = append(header, widget.Expanded(selectProvider))
		if provider.Authenticated {
			header = append(header, widget.Text(T("Authenticated")).Size(11.5).Color(skin.Muted))
		}
		if provider.Available {
			header = append(header, ui.Button(T("Sign in"), func(turn ggui.UI) {
				turn.Set(p.confirm, &ompAccountConfirmation{
					body: Tf("Sign in to %s? The new credential is shared by OMP sessions on this node.", name), action: T("Sign in"),
					run: func() { p.startLogin(provider.ID) },
				})
			}).Disabled(signal.Get(p.busy)).Pad(4, 9))
		}
		rows = append(rows, widget.Row(header...).Gap(8).Align(widget.AlignCenter))
		if accounts := signal.Get(p.accounts); accounts != nil {
			if len(*accounts) == 0 {
				rows = append(rows, ompModelsNote(T("No stored accounts for this provider.")))
			}
			for _, account := range *accounts {
				label := cmp.Or(account.Label, name)
				items := []ggui.Widget{widget.Expanded(widget.Text(label).Size(13).NoWrap().Ellipsis())}
				if account.Active {
					items = append(items, widget.Text(T("Active")).Size(11.5).Color(skin.Muted))
				}
				items = append(items, ui.Button(T("Sign out"), func(turn ggui.UI) {
					turn.Set(p.confirm, &ompAccountConfirmation{
						body:   Tf("Sign out of %s? This removes the stored credential for all OMP sessions on this node.", label),
						action: T("Sign out"), destructive: true, run: func() { p.logout(provider.ID, account.ID) },
					})
				}).Outline().Disabled(signal.Get(p.busy)).Pad(4, 9))
				rows = append(rows, widget.Row(items...).Gap(8).Align(widget.AlignCenter))
			}
		}
		return ompModelsCard(rows...)
	})
}

func (p *ompAccountsPanel) poll() {
	if !p.alive || p.reading || signal.Peek(p.busy) {
		return
	}
	p.reading = true
	epoch := p.statusEpoch
	ompAction(p.m, p.id, "models.login_status", nil, func(next ompview.LoginStatus, err error) {
		p.reading = false
		if !p.alive || signal.Peek(p.busy) {
			return
		}
		if epoch != p.statusEpoch {
			p.poll()
			return
		}
		if err != nil {
			signal.Set(p.notice, T("Could not read OMP sign-in status."))
			return
		}
		current := signal.Peek(p.status)
		challengeChanged := ompLoginPromptID(current.Challenge) != ompLoginPromptID(next.Challenge)
		phaseChanged := current.FlowID != next.FlowID || current.Phase != next.Phase
		if challengeChanged {
			signal.Set(p.callback, "")
		}
		if phaseChanged || challengeChanged || current.BrowserURL != next.BrowserURL {
			signal.Set(p.status, next)
		}
		if phaseChanged {
			switch next.Phase {
			case ompview.LoginSucceeded:
				signal.Set(p.notice, T("Signed in to OMP."))
			case ompview.LoginCanceled:
				signal.Set(p.notice, T("OMP sign-in canceled."))
			case ompview.LoginFailed:
				if next.NeedsTerminal {
					signal.Set(p.notice, T("This provider cannot sign in through OMP RPC."))
				} else {
					signal.Set(p.notice, T("OMP sign-in failed."))
				}
			}
		}
		if next.Phase.Active() {
			return
		}
		if signal.Peek(p.providers) == nil || phaseChanged && next.Phase == ompview.LoginSucceeded {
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
			signal.Set(p.notice, T("Could not load OMP providers."))
			return
		}
		if providers == nil {
			providers = []ompview.LoginProvider{}
		}
		signal.Set(p.providers, providers)
		if len(providers) == 0 {
			signal.Set(p.selected, "")
			signal.Set(p.accounts, nil)
			return
		}
		provider := cmp.Or(status.Provider, signal.Peek(p.selected))
		if !slices.ContainsFunc(providers, func(p ompview.LoginProvider) bool { return p.ID == provider }) {
			provider = providers[0].ID
		}
		p.selectProvider(provider)
	})
}

func (p *ompAccountsPanel) selectProvider(provider string) {
	signal.Set(p.selected, provider)
	signal.Set(p.accounts, nil)
	p.accountRead++
	read := p.accountRead
	ompAction(p.m, p.id, "models.logout_accounts", ompview.AccountProvider{Provider: provider}, func(accounts []ompview.LogoutAccount, err error) {
		if !p.alive || read != p.accountRead {
			return
		}
		if err != nil {
			signal.Set(p.notice, T("Could not load stored OMP accounts."))
			return
		}
		signal.Set(p.accounts, &accounts)
	})
}

func (p *ompAccountsPanel) startLogin(provider string) {
	p.statusEpoch++
	signal.Set(p.busy, true)
	signal.Set(p.notice, "")
	ompAction(p.m, p.id, "models.login_start", ompview.LoginStart{Provider: provider, Confirmed: true}, func(status ompview.LoginStatus, err error) {
		if !p.alive {
			return
		}
		signal.Set(p.busy, false)
		if err != nil {
			signal.Set(p.notice, T("Could not start OMP sign-in."))
			return
		}
		signal.Set(p.status, status)
		p.poll()
	})
}

func (p *ompAccountsPanel) logout(provider string, id int64) {
	signal.Set(p.busy, true)
	signal.Set(p.notice, "")
	request := ompview.LogoutAccountRequest{Provider: provider, ID: id, Confirmed: true}
	ompAction(p.m, p.id, "models.logout", request, func(result ompview.LogoutAccountResult, err error) {
		if !p.alive {
			return
		}
		signal.Set(p.busy, false)
		switch {
		case err != nil:
			signal.Set(p.notice, T("Could not sign out of the selected OMP account."))
		case result.RevocationFailed:
			signal.Set(p.notice, T("OMP removed the credential, but the provider did not revoke it."))
		case result.StillAuthenticated:
			signal.Set(p.notice, T("Signed out. Another credential still authenticates this provider."))
		default:
			signal.Set(p.notice, T("Signed out of the selected OMP account."))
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
			ui.Button(Tf("Open %s in browser", u.Hostname()), func(turn ggui.UI) {
				current := turn.Peek(p.status)
				if current.FlowID == flow.FlowID && current.Phase == ompview.LoginWaiting && current.BrowserURL == status.BrowserURL {
					open := p.m.openExternalURL
					if open == nil {
						open = platform.OpenURL
					}
					if err := open(status.BrowserURL); err != nil {
						turn.Set(p.notice, T("Could not open the browser."))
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
			if strings.TrimSpace(text) == "" || signal.Peek(p.busy) {
				return
			}
			signal.Set(input, "")
			p.sendLoginAction("models.login_reply", ompview.LoginReply{LoginFlow: flow, ChallengeID: challenge.ID, Callback: text})
		}
		label := T("Authorization code or redirect URL")
		rows = append(rows, widget.Row(
			widget.Expanded(p.m.bindKeymapTextInput(widget.TextInput(input).Placeholder(label).Name(label).OnSubmit(submit), nil, nil)),
			ui.Button(T("Continue"), func(turn ggui.UI) { submit(turn.Peek(input)) }).BindDisabled(ggui.Map(input, func(s string) bool { return strings.TrimSpace(s) == "" })).Pad(4, 9),
		).Gap(8).Align(widget.AlignCenter))
	}
	rows = append(rows, widget.Row(widget.Spacer(), ui.Button(T("Cancel sign-in"), signal.Action(cancel)).Ghost().Pad(4, 9)))
	return widget.Column(rows...).Gap(8).Stretch()
}

func (p *ompAccountsPanel) sendLoginAction(command string, request any) {
	if signal.Peek(p.busy) {
		return
	}
	p.statusEpoch++
	signal.Set(p.busy, true)
	signal.Set(p.notice, "")
	ompAction(p.m, p.id, command, request, func(_ struct{}, err error) {
		if !p.alive {
			return
		}
		signal.Set(p.busy, false)
		if err != nil {
			signal.Set(p.notice, T("Could not send the OMP sign-in reply."))
		} else {
			next := signal.Peek(p.status)
			next.Challenge = nil
			if command == "models.login_cancel" {
				next.Phase = ompview.LoginCanceling
				next.BrowserURL = ""
			}
			signal.Set(p.status, next)
			signal.Set(p.callback, "")
		}
		p.poll()
	})
}

func ompModelsQuestion(body, action string, cancel, confirm func(), destructive bool) ggui.Widget {
	button := ui.Button(action, signal.Action(confirm)).Pad(4, 9)
	if destructive {
		button.Destructive()
	}
	return widget.Column(ompModelsNote(body), widget.Row(widget.Spacer(), ui.Button(T("Cancel"), signal.Action(cancel)).Ghost().Pad(4, 9), button).Gap(6)).Gap(8).Stretch()
}

func ompModelsNote(text string) ggui.Widget {
	return widget.Text(text).Size(12.5).Color(skin.Muted)
}

func ompModelsCard(rows ...ggui.Widget) ggui.Widget {
	return widget.Box(widget.Column(rows...).Gap(9).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(10, 12)
}
