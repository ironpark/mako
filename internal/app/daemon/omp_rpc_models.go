package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/wire/ompview"
)

const ompModelsPickerLimit = int64(160)

var errOMPModelsLoginBusy = errors.New("OMP sign-in is in progress")

type ompRPCModelsState struct {
	accountMu sync.Mutex
	mu        sync.Mutex
	login     ompview.LoginStatus
	sensitive bool
}

func (s *ompRPCModelsState) loginStatus() ompview.LoginStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.login
}

func (b *ompRPCBridge) ompLoginNoticesPrivate() bool {
	s := &b.modelsUI
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sensitive
}

func (b *ompRPCBridge) ompModelsAction(ctx context.Context, op string, input json.RawMessage) (any, error) {
	if strings.HasPrefix(op, "login") || strings.HasPrefix(op, "logout") {
		if !ompDesktopLocal(ctx) {
			return nil, errors.New("OMP accounts can only be managed on the daemon's local desktop")
		}
	}
	switch op {
	case "login_status":
		return b.modelsUI.loginStatus(), nil
	case "login_cancel":
		var p ompview.LoginFlow
		if json.Unmarshal(input, &p) != nil || p.FlowID == "" {
			return nil, errors.New("invalid OMP sign-in flow")
		}
		id, err := b.modelsUI.cancelLogin(p.FlowID)
		if err != nil || id == "" {
			return struct{}{}, err
		}
		return struct{}{}, b.sendOMPLoginReply(omprpc.CancelUiResponse{ID: id})
	case "login_reply":
		var p ompview.LoginReply
		if json.Unmarshal(input, &p) != nil || p.FlowID == "" || p.ChallengeID == "" || len(p.Callback) > 8192 {
			return nil, errors.New("invalid OMP sign-in reply")
		}
		response, err := b.modelsUI.takeLoginReply(p)
		if err != nil {
			return nil, err
		}
		return struct{}{}, b.sendOMPLoginReply(response)
	}
	if b.modelsUI.loginStatus().Phase.Active() {
		return nil, errOMPModelsLoginBusy
	}
	switch op {
	case "picker":
		var p ompview.ModelPickerQuery
		if json.Unmarshal(input, &p) != nil || len(p.Query) > 512 {
			return nil, errors.New("invalid OMP model query")
		}
		return b.ompModelsPicker(ctx, strings.TrimSpace(p.Query))
	case "slow_state":
		return b.ompLiveSlowMode(ctx)
	case "slow_set":
		var p ompview.SlowModeChange
		if json.Unmarshal(input, &p) != nil || p.Enabled == nil || p.Model == "" ||
			(p.Scope != ompview.SlowModeSession && p.Scope != ompview.SlowModeGlobal) {
			return nil, errors.New("invalid OMP Slow Mode change")
		}
		return b.setOMPSlowMode(ctx, p)
	case "login_providers":
		return b.ompLoginProviders(ctx)
	case "login_start":
		var p ompview.LoginStart
		if json.Unmarshal(input, &p) != nil || !validOMPProviderID(p.Provider) || !p.Confirmed {
			return nil, errors.New("sign-in requires a provider and confirmation")
		}
		return b.startOMPLogin(ctx, p.Provider)
	case "logout_accounts":
		var p ompview.AccountProvider
		if json.Unmarshal(input, &p) != nil || !validOMPProviderID(p.Provider) {
			return nil, errors.New("invalid OMP account provider")
		}
		return b.ompLogoutAccounts(ctx, p.Provider)
	case "logout":
		var p ompview.LogoutAccountRequest
		if json.Unmarshal(input, &p) != nil || !validOMPProviderID(p.Provider) || p.ID <= 0 || !p.Confirmed {
			return nil, errors.New("sign-out requires an account and confirmation")
		}
		return b.ompLogoutAccount(ctx, p)
	default:
		return nil, errors.New("unknown OMP models action")
	}
}

func (b *ompRPCBridge) ompModelsPicker(ctx context.Context, query string) (ompview.ModelPickerResult, error) {
	native, err := b.commands.GetModelPicker(ctx, omprpc.GetModelPickerCommand{Query: &query, Limit: omprpc.Ptr(ompModelsPickerLimit)})
	if err != nil {
		return ompview.ModelPickerResult{}, err
	}
	result := ompview.ModelPickerResult{Rows: make([]ompview.ModelPickerRow, 0, len(native.Rows)), Total: native.Total}
	for i, row := range native.Rows {
		if row.Provider == "" || row.ID == "" {
			continue
		}
		if int64(i) < native.Recent {
			result.Recent++
		}
		roles := make([]string, 0, len(row.Roles))
		for _, role := range row.Roles {
			roles = append(roles, role.Role)
		}
		result.Rows = append(result.Rows, ompview.ModelPickerRow{
			ID: row.Provider + "/" + row.ID, Name: row.Name, Role: ompRPCValue(row.Role), Roles: roles,
			Thinking: ompRPCEfforts(row.Thinking), ThinkingLevel: string(ompRPCValue(row.ThinkingLevel)),
			OverContext: ompRPCValue(row.OverContext), Current: ompRPCValue(row.Current),
		})
	}
	return result, nil
}

func (b *ompRPCBridge) ompModelsSessionState(ctx context.Context) (ompRPCState, error) {
	state, err := b.getState(ctx)
	if err != nil {
		return ompRPCState{}, err
	}
	if state.SessionID != b.sessionID || (state.SessionFile != nil && *state.SessionFile != b.sessionFile) {
		return ompRPCState{}, errors.New("OMP changed conversations")
	}
	return state, nil
}

func (b *ompRPCBridge) ompLiveSlowMode(ctx context.Context) (ompview.SlowModeState, error) {
	state, err := b.ompModelsSessionState(ctx)
	if err != nil {
		return ompview.SlowModeState{}, err
	}
	result := ompview.SlowModeState{}
	if state.Model != nil {
		result.Model = state.Model.Provider + "/" + state.Model.ID
	}
	if state.SlowModeSupported {
		switch ompRPCValue(state.SlowModeScope) {
		case omprpc.SlowModeScopeGlobal:
			result.Scope = ompview.SlowModeGlobal
		case omprpc.SlowModeScopeSession:
			result.Scope = ompview.SlowModeSession
		}
		result.Enabled = state.SlowModeEnabled
	}
	return result, nil
}

func (b *ompRPCBridge) setOMPSlowMode(ctx context.Context, p ompview.SlowModeChange) (ompview.SlowModeState, error) {
	b.controlMu.Lock()
	defer b.controlMu.Unlock()
	state, err := b.ompLiveSlowMode(ctx)
	if err != nil {
		return state, err
	}
	if state.Model != p.Model || state.Scope != p.Scope {
		return state, errors.New("the active OMP model or Slow Mode scope changed")
	}
	if state.Scope == ompview.SlowModeGlobal && !p.ConfirmedGlobal {
		return state, errors.New("global OMP Slow Mode requires confirmation")
	}
	if state.Enabled != *p.Enabled {
		if _, err := b.commands.SetSlowMode(ctx, omprpc.SetSlowModeCommand{Enabled: *p.Enabled}); err != nil {
			return state, err
		}
	}
	return b.ompLiveSlowMode(ctx)
}

func validOMPProviderID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (b *ompRPCBridge) ompLoginProviders(ctx context.Context) ([]ompview.LoginProvider, error) {
	state, err := b.ompModelsSessionState(ctx)
	if err != nil {
		return nil, errors.New("could not read OMP provider settings")
	}
	providers, err := b.commands.GetLoginProviders(ctx)
	if err != nil {
		return nil, errors.New("could not list OMP providers")
	}
	out := make([]ompview.LoginProvider, 0, len(providers)+1)
	active := ""
	if state.Model != nil {
		active = state.Model.Provider
	}
	for _, provider := range providers {
		out = append(out, ompview.LoginProvider{ID: provider.ID, Name: provider.Name, Available: provider.Available, Authenticated: provider.Authenticated})
		if active == provider.ID {
			active = ""
		}
	}
	if validOMPProviderID(active) {
		out = append(out, ompview.LoginProvider{ID: active, Name: active})
	}
	return out, nil
}

func (b *ompRPCBridge) ompLogoutAccounts(ctx context.Context, provider string) ([]ompview.LogoutAccount, error) {
	if _, err := b.ompModelsSessionState(ctx); err != nil {
		return nil, errors.New("could not read OMP provider settings")
	}
	accounts, err := b.commands.GetLogoutAccounts(ctx, omprpc.GetLogoutAccountsCommand{ProviderID: provider})
	if err != nil {
		return nil, errors.New("could not list stored OMP accounts")
	}
	out := make([]ompview.LogoutAccount, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, ompview.LogoutAccount{ID: account.CredentialID, Label: account.Label, Active: account.Active})
	}
	return out, nil
}

func (b *ompRPCBridge) ompLogoutAccount(ctx context.Context, p ompview.LogoutAccountRequest) (ompview.LogoutAccountResult, error) {
	b.modelsUI.accountMu.Lock()
	defer b.modelsUI.accountMu.Unlock()
	if b.modelsUI.loginStatus().Phase.Active() {
		return ompview.LogoutAccountResult{}, errOMPModelsLoginBusy
	}
	if _, err := b.ompModelsSessionState(ctx); err != nil {
		return ompview.LogoutAccountResult{}, errors.New("could not read OMP provider settings")
	}
	result, err := b.commands.Logout(ctx, omprpc.LogoutCommand{ProviderID: p.Provider, CredentialID: p.ID})
	if err != nil {
		return ompview.LogoutAccountResult{}, errors.New("could not sign out of the selected OMP account")
	}
	b.requestRefresh(true)
	return ompview.LogoutAccountResult{StillAuthenticated: ompRPCValue(result.RemainingSource) != "", RevocationFailed: ompRPCValue(result.SignOutError) != ""}, nil
}

func (b *ompRPCBridge) startOMPLogin(ctx context.Context, provider string) (ompview.LoginStatus, error) {
	s := &b.modelsUI
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	if s.loginStatus().Phase.Active() {
		return ompview.LoginStatus{}, errOMPModelsLoginBusy
	}
	state, err := b.ompModelsSessionState(ctx)
	if err != nil {
		return ompview.LoginStatus{}, errors.New("could not read OMP provider settings")
	}
	if !state.IsSettled {
		return ompview.LoginStatus{}, errors.New("finish the current OMP turn before signing in")
	}
	providers, err := b.commands.GetLoginProviders(ctx)
	if err != nil {
		return ompview.LoginStatus{}, errors.New("could not list OMP providers")
	}
	for _, p := range providers {
		if p.ID != provider || !p.Available {
			continue
		}
		login := ompview.LoginStatus{FlowID: approvalID(), Provider: provider, Phase: ompview.LoginWaiting}
		s.mu.Lock()
		s.login = login
		s.sensitive = true
		s.mu.Unlock()
		go b.runOMPLogin(login)
		return login, nil
	}
	return ompview.LoginStatus{}, errors.New("OMP sign-in is unavailable for this provider")
}

func (b *ompRPCBridge) runOMPLogin(login ompview.LoginStatus) {
	if b.modelsUI.loginStatus().Phase == ompview.LoginCanceling {
		b.finishOMPLogin(login.FlowID, false, false)
		return
	}
	ctx := omprpc.WithRequestID(b.ctx, login.FlowID)
	_, err := b.Call(ctx, "login", omprpc.LoginCommand{ProviderID: login.Provider}, 12*time.Minute)
	if errors.Is(err, context.DeadlineExceeded) {
		// A host timeout does not stop the provider. Keep its flow reserved until
		// the SDK delivers the late native login response to readFrames.
		if id, _ := b.modelsUI.cancelLogin(login.FlowID); id != "" {
			_ = b.sendOMPLoginReply(omprpc.CancelUiResponse{ID: id})
		}
		return
	}
	b.finishOMPLogin(login.FlowID, err == nil, err != nil && strings.Contains(err.Error(), "Use the terminal UI to log in."))
}

func (b *ompRPCBridge) finishOMPLogin(flowID string, success, needsTerminal bool) {
	s := &b.modelsUI
	s.mu.Lock()
	if s.login.FlowID != flowID || !s.login.Phase.Active() {
		s.mu.Unlock()
		return
	}
	login := ompview.LoginStatus{FlowID: flowID, Provider: s.login.Provider}
	switch {
	case success:
		login.Phase = ompview.LoginSucceeded
	case s.login.Phase == ompview.LoginCanceling && !s.login.NeedsTerminal && !needsTerminal:
		login.Phase = ompview.LoginCanceled
	default:
		login.Phase = ompview.LoginFailed
		login.NeedsTerminal = s.login.NeedsTerminal || needsTerminal
	}
	s.login = login
	s.mu.Unlock()
	if success {
		b.requestRefresh(true)
	}
}

func (s *ompRPCModelsState) cancelLogin(flowID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if flowID != s.login.FlowID {
		return "", errors.New("OMP sign-in is no longer current")
	}
	if !s.login.Phase.Active() {
		return "", nil
	}
	s.login.Phase = ompview.LoginCanceling
	s.login.BrowserURL = ""
	challenge := s.login.Challenge
	s.login.Challenge = nil
	if challenge == nil {
		return "", nil
	}
	return challenge.ID, nil
}

func (s *ompRPCModelsState) takeLoginReply(p ompview.LoginReply) (omprpc.RpcInboundVariant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	challenge := s.login.Challenge
	if s.login.Phase != ompview.LoginWaiting || s.login.FlowID != p.FlowID || challenge == nil || challenge.ID != p.ChallengeID {
		return nil, errors.New("OMP sign-in no longer accepts that reply")
	}
	value := strings.TrimSpace(p.Callback)
	switch challenge.Kind {
	case ompview.LoginCallback:
		if value == "" || p.AcceptRisk || strings.ContainsAny(value, "\r\n\x00") {
			return nil, errors.New("enter the authorization code or redirect URL")
		}
	case ompview.LoginRisk:
		if value != "" || !p.AcceptRisk {
			return nil, errors.New("OMP sign-in requires the provider's risk acknowledgement")
		}
		value = "yes"
	}
	s.login.Challenge = nil
	return omprpc.ValueUiResponse{ID: challenge.ID, Value: value}, nil
}

func (b *ompRPCBridge) sendOMPLoginReply(response omprpc.RpcInboundVariant) error {
	ctx, cancel := context.WithTimeout(b.ctx, 2*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return errors.New("OMP sign-in is no longer running")
	}
	defer b.boundWrite(ctx)()
	if err := b.client.Send(response); err != nil {
		return errors.New("could not send the OMP sign-in reply")
	}
	return nil
}

func (b *ompRPCBridge) ompModelsEvent(frame omprpc.RpcServerFrame) {
	switch ev := frame.Value.(type) {
	case omprpc.AgentStartEvent:
		s := &b.modelsUI
		s.mu.Lock()
		if !s.login.Phase.Active() {
			// Login replies go directly to the SDK caller and can overtake its
			// earlier progress frames on the event reader.
			s.sensitive = false
		}
		s.mu.Unlock()
	case omprpc.RpcResponse:
		if ev.Command == "login" && ev.ID != nil {
			b.finishOMPLogin(*ev.ID, ev.Success, strings.Contains(ompRPCValue(ev.Error), "Use the terminal UI to log in."))
		}
	case omprpc.SessionInfoUpdateEvent:
		select {
		case <-b.initialized:
		default:
			return
		}
		if ev.SessionID != b.sessionID {
			if login := b.modelsUI.loginStatus(); login.Phase.Active() {
				if id, _ := b.modelsUI.cancelLogin(login.FlowID); id != "" {
					b.rejectDialog(id)
				}
			}
		}
	}
}

func (b *ompRPCBridge) ompLoginUI(event omprpc.ExtensionUiRequest) bool {
	s := &b.modelsUI
	s.mu.Lock()
	defer s.mu.Unlock()
	login := &s.login
	switch ev := event.Value.(type) {
	case omprpc.OpenUrlUiRequest:
		// Unsolicited browser requests must not reach the native browser.
		if login.Phase == ompview.LoginWaiting {
			login.BrowserURL = ompLoginBrowserURL(ev.URL)
			if login.BrowserURL == "" {
				login.Phase, login.NeedsTerminal = ompview.LoginCanceling, true
			}
		}
		return true
	case omprpc.InputUiRequest:
		if !login.Phase.Active() {
			return false
		}
		// The pinned runtime distinguishes its paste-code and risk prompts by title,
		// not by an owning RPC command ID. Leave unrelated dialog titles alone.
		var kind ompview.LoginPromptKind
		switch {
		case ev.Title == "Paste the authorization code (or full redirect URL):":
			kind = ompview.LoginCallback
		case strings.HasPrefix(ev.Title, "⚠ ") && strings.HasSuffix(ev.Title, `Type "yes" to accept the risk and continue`) && ompRPCValue(ev.Placeholder) == "yes":
			kind = ompview.LoginRisk
		default:
			return false
		}
		if ompRPCValue(ev.Secret) || login.Phase != ompview.LoginWaiting || login.Challenge != nil ||
			(kind == ompview.LoginCallback && login.BrowserURL == "") || (kind == ompview.LoginRisk && login.BrowserURL != "") {
			b.rejectDialog(ev.ID)
			return true
		}
		login.Challenge = &ompview.LoginPrompt{ID: ev.ID, Kind: kind}
		return true
	case omprpc.CancelUiRequest:
		if login.Challenge != nil && login.Challenge.ID == ev.TargetID {
			login.Challenge = nil
			return true
		}
	case omprpc.NotifyUiRequest:
		// Provider progress can contain a one-time code. It is not a transcript notice.
		return s.sensitive
	}
	return false
}

func ompLoginBrowserURL(raw string) string {
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) || r == '\\' }) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return ""
	}
	switch u.Scheme {
	case "https":
		return raw
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
			return raw
		}
	}
	return ""
}
