package ompview

type ModelPickerQuery struct {
	Query string `json:"query"`
}

type ModelPickerResult struct {
	Rows   []ModelPickerRow `json:"rows"`
	Recent int              `json:"recent"`
	Total  int64            `json:"total"`
}

type ModelPickerRow struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Role          string   `json:"role,omitempty"`
	Roles         []string `json:"roles,omitempty"`
	Thinking      []string `json:"thinking,omitempty"`
	ThinkingLevel string   `json:"thinkingLevel,omitempty"`
	OverContext   bool     `json:"overContext,omitempty"`
	Current       bool     `json:"current,omitempty"`
}

type SlowModeScope string

const (
	SlowModeUnavailable SlowModeScope = ""
	SlowModeSession     SlowModeScope = "session"
	SlowModeGlobal      SlowModeScope = "global"
)

type SlowModeState struct {
	Model   string        `json:"model"`
	Scope   SlowModeScope `json:"scope"`
	Enabled bool          `json:"enabled"`
}

type SlowModeChange struct {
	Model           string        `json:"model"`
	Scope           SlowModeScope `json:"scope"`
	Enabled         *bool         `json:"enabled"`
	ConfirmedGlobal bool          `json:"confirmedGlobal"`
}

type LoginProvider struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Available     bool   `json:"available"`
	Authenticated bool   `json:"authenticated"`
}

type AccountProvider struct {
	Provider string `json:"provider"`
}

type LogoutAccount struct {
	ID     int64  `json:"id"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
}

type LogoutAccountRequest struct {
	AccountProvider
	ID        int64 `json:"id"`
	Confirmed bool  `json:"confirmed"`
}

type LogoutAccountResult struct {
	StillAuthenticated bool `json:"stillAuthenticated"`
	RevocationFailed   bool `json:"revocationFailed"`
}

type LoginStart struct {
	AccountProvider
	Confirmed bool `json:"confirmed"`
}

type LoginPhase string

const (
	LoginWaiting   LoginPhase = "waiting"
	LoginCanceling LoginPhase = "canceling"
	LoginSucceeded LoginPhase = "succeeded"
	LoginFailed    LoginPhase = "failed"
	LoginCanceled  LoginPhase = "canceled"
)

func (p LoginPhase) Active() bool { return p == LoginWaiting || p == LoginCanceling }

type LoginStatus struct {
	FlowID        string       `json:"flowId,omitempty"`
	Phase         LoginPhase   `json:"phase,omitempty"`
	Provider      string       `json:"provider,omitempty"`
	BrowserURL    string       `json:"browserUrl,omitempty"`
	Challenge     *LoginPrompt `json:"challenge,omitempty"`
	NeedsTerminal bool         `json:"needsTerminal,omitempty"`
}

type LoginPromptKind string

const (
	LoginCallback LoginPromptKind = "callback"
	LoginRisk     LoginPromptKind = "risk"
)

type LoginPrompt struct {
	ID   string          `json:"id"`
	Kind LoginPromptKind `json:"kind"`
}

type LoginFlow struct {
	FlowID string `json:"flowId"`
}

type LoginReply struct {
	LoginFlow
	ChallengeID string `json:"challengeId"`
	Callback    string `json:"callback,omitempty"`
	AcceptRisk  bool   `json:"acceptRisk,omitempty"`
}
