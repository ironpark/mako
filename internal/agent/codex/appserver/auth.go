package appserver

import (
	"cmp"
	"context"
	"errors"
	"strings"
)

// CodexAuthKind classifies the effective authentication / billing mode reported
// by Codex itself (codex-cli 0.174.0 getAuthStatus + account/read + login status).
type CodexAuthKind int

const (
	CodexAuthUnknown CodexAuthKind = iota
	CodexAuthChatGPT
	CodexAuthNotLoggedIn
	CodexAuthAPIKey
	CodexAuthExternalProv // gcp, amazonBedrock, ollama, custom model_provider, --oss, --local-provider, workload identity
	CodexAuthUnsupported  // headers, AgentIdentity without ChatGPT plan, unrecognized non-chatgpt account
)

func (k CodexAuthKind) String() string {
	switch k {
	case CodexAuthChatGPT:
		return "chatgpt"
	case CodexAuthNotLoggedIn:
		return "not_logged_in"
	case CodexAuthAPIKey:
		return "api_key"
	case CodexAuthExternalProv:
		return "external_provider"
	case CodexAuthUnsupported:
		return "unsupported"
	default:
		return "unknown"
	}
}

// EffectiveAuth is Codex's own effective authentication and billing identity.
// It contains only non-secret metadata (never tokens or API key values).
type EffectiveAuth struct {
	Kind             CodexAuthKind
	AuthMethod       string // raw authMethod from getAuthStatus or account/updated
	AccountType      string // raw account.type from account/read ("chatgpt", "apiKey", "amazonBedrock", "gcp")
	Provider         string // model_provider or external provider identifier (e.g. "gcp", "ollama", "oss")
	PlanType         string // ChatGPT plan type when Kind == CodexAuthChatGPT (e.g. "pro", "plus")
	ChatGPTAccountID string // non-secret workspaceRouting.chatgptAccountId
	UserID           string // non-secret ChatGPT userId
	Via              string // human-readable billing/auth source for non-ChatGPT diagnostics
}

// IsChatGPT reports whether Codex is actively billing against a ChatGPT plan quota.
func (a EffectiveAuth) IsChatGPT() bool {
	return a.Kind == CodexAuthChatGPT
}

// Detail returns a user-facing explanation when a is not a ChatGPT-backed auth mode.
func (a EffectiveAuth) Detail() string {
	switch a.Kind {
	case CodexAuthNotLoggedIn:
		return "Not signed in to Codex"
	case CodexAuthAPIKey:
		return "Codex signs in with an API key, which has no ChatGPT plan quota"
	case CodexAuthExternalProv:
		via := cmp.Or(strings.TrimSpace(a.Via), ExternalProviderLabel(a.Provider))
		return "Codex uses " + via + ", which has no ChatGPT plan quota"
	case CodexAuthUnsupported:
		via := cmp.Or(strings.TrimSpace(a.Via), "non-ChatGPT authentication")
		return "Codex signs in with " + via + ", which has no ChatGPT plan quota"
	case CodexAuthUnknown:
		return "Codex authentication status unavailable"
	default:
		return ""
	}
}

// ExternalProviderLabel returns a human-readable label for a non-OpenAI provider name.
func ExternalProviderLabel(provider string) string {
	p := strings.TrimSpace(provider)
	switch strings.ToLower(p) {
	case "":
		return "an external model provider"
	case "gcp", "vertex", "vertex_ai":
		return "Vertex AI"
	case "bedrock", "amazonbedrock", "amazon_bedrock":
		return "Amazon Bedrock"
	case "oss":
		return "a local OSS provider"
	case "ollama":
		return "Ollama"
	default:
		return p
	}
}

// GetAuthStatusParams is the v1 `getAuthStatus` request payload (codex-cli 0.174.0).
// Explicit bools without omitempty guarantee `{"includeToken":false,"refreshToken":false}`
// on the wire for token-free Stage 1 inspection.
type GetAuthStatusParams struct {
	IncludeToken bool `json:"includeToken"`
	RefreshToken bool `json:"refreshToken"`
}

// GetAuthStatusResult is the v1 `getAuthStatus` response payload (codex-cli 0.174.0).
type GetAuthStatusResult struct {
	AuthMethod         *string `json:"authMethod"`
	AuthToken          *string `json:"authToken"`
	RequiresOpenaiAuth bool    `json:"requiresOpenaiAuth"`
}

// Method returns the trimmed authMethod string, or "" when nil.
func (r GetAuthStatusResult) Method() string {
	if r.AuthMethod == nil {
		return ""
	}
	return strings.TrimSpace(*r.AuthMethod)
}

// AccountReadParams is the v2 `account/read` request payload (GetAccountParams).
type AccountReadParams struct {
	RefreshToken bool `json:"refreshToken"`
}

// AccountInfo is the tagged `account` union in v2 GetAccountResponse.
type AccountInfo struct {
	Type                        string  `json:"type"`
	Email                       *string `json:"email,omitempty"`
	PlanType                    string  `json:"planType,omitempty"`
	WorkspaceName               *string `json:"workspaceName,omitempty"`
	UsesCodexManagedCredentials bool    `json:"usesCodexManagedCredentials,omitempty"`
}

// WorkspaceRouting carries non-secret workspace routing identifiers from GetAccountResponse.
type WorkspaceRouting struct {
	AccountRoutingOverride string `json:"accountRoutingOverride,omitempty"`
	BackendOrigin          string `json:"backendOrigin,omitempty"`
	ChatGPTAccountID       string `json:"chatgptAccountId,omitempty"`
}

// AccountReadResult is the v2 `account/read` response payload (GetAccountResponse).
type AccountReadResult struct {
	Account            *AccountInfo      `json:"account"`
	UserID             *string           `json:"userId,omitempty"`
	RequiresOpenaiAuth bool              `json:"requiresOpenaiAuth"`
	WorkspaceRouting   *WorkspaceRouting `json:"workspaceRouting,omitempty"`
}

// AccountUpdatedNotification is the v2 `account/updated` notification payload.
type AccountUpdatedNotification struct {
	AuthMode *string `json:"authMode"`
	PlanType *string `json:"planType,omitempty"`
	Reason   *string `json:"reason,omitempty"`
}

// Mode returns the trimmed authMode string, or "" when nil.
func (n AccountUpdatedNotification) Mode() string {
	if n.AuthMode == nil {
		return ""
	}
	return strings.TrimSpace(*n.AuthMode)
}

// GetAuthStatus calls the token-free/status `getAuthStatus` RPC on codex app-server.
func (c *AppServerClient) GetAuthStatus(ctx context.Context, includeToken, refreshToken bool) (GetAuthStatusResult, error) {
	var res GetAuthStatusResult
	err := c.Call(ctx, "getAuthStatus", GetAuthStatusParams{
		IncludeToken: includeToken,
		RefreshToken: refreshToken,
	}, &res)
	return res, err
}

// AccountRead calls the v2 `account/read` RPC on codex app-server.
func (c *AppServerClient) AccountRead(ctx context.Context, refreshToken bool) (AccountReadResult, error) {
	var res AccountReadResult
	err := c.Call(ctx, "account/read", AccountReadParams{
		RefreshToken: refreshToken,
	}, &res)
	return res, err
}

// ResolveEffectiveAuth executes the 2-stage auth pipeline against a connected
// codex app-server client:
//
//   - Stage 1 (token-free gate): `getAuthStatus(includeToken:false, refreshToken:false)`
//     immediately classifies non-OpenAI providers (`requiresOpenaiAuth == false`),
//     not-logged-in / ephemeral stores (`authMethod == ""`), and non-ChatGPT modes
//     (`apikey`, `bedrockApiKey`, `bedrockAccessKeys`, `headers`) with zero token reads.
//   - Stage 2 (conditional): ONLY for `chatgpt`, `chatgptAuthTokens`,
//     `personalAccessToken`, and `agentIdentity` (or when `getAuthStatus` returns
//     JSON-RPC -32601 Method Not Found), calls `account/read(refreshToken:false)`
//     to confirm `account.type == "chatgpt"` (which includes plan-bearing
//     AgentIdentity and excludes plan-less AgentIdentity) and capture `planType`,
//     `workspaceRouting.chatgptAccountId`, and `userId`.
func ResolveEffectiveAuth(ctx context.Context, client *AppServerClient, modelProvider string) (EffectiveAuth, error) {
	if client == nil {
		return EffectiveAuth{Kind: CodexAuthUnknown}, errors.New("codex app-server: nil client")
	}
	provider := strings.TrimSpace(modelProvider)

	// Stage 1: token-free gate.
	var stage1Method string
	st, err := client.GetAuthStatus(ctx, false, false)
	if err != nil {
		if !IsMethodNotFound(err) {
			return EffectiveAuth{Kind: CodexAuthUnknown}, err
		}
		// Fallback to Stage 2 only when getAuthStatus is not implemented.
	} else {
		if !st.RequiresOpenaiAuth {
			return EffectiveAuth{
				Kind:     CodexAuthExternalProv,
				Provider: provider,
				Via:      ExternalProviderLabel(provider),
			}, nil
		}
		stage1Method = st.Method()
		switch stage1Method {
		case "":
			return EffectiveAuth{Kind: CodexAuthNotLoggedIn}, nil
		case "apikey":
			return EffectiveAuth{
				Kind:        CodexAuthAPIKey,
				AuthMethod:  stage1Method,
				AccountType: "apiKey",
				Via:         "an API key",
			}, nil
		case "bedrockApiKey", "bedrockAccessKeys":
			return EffectiveAuth{
				Kind:        CodexAuthExternalProv,
				AuthMethod:  stage1Method,
				AccountType: "amazonBedrock",
				Provider:    "bedrock",
				Via:         "Amazon Bedrock",
			}, nil
		case "headers":
			return EffectiveAuth{
				Kind:       CodexAuthUnsupported,
				AuthMethod: stage1Method,
				Via:        "request headers",
			}, nil
		case "chatgpt", "chatgptAuthTokens", "personalAccessToken", "agentIdentity":
			// Proceed to Stage 2.
		default:
			return EffectiveAuth{
				Kind:       CodexAuthUnsupported,
				AuthMethod: stage1Method,
				Via:        stage1Method,
			}, nil
		}
	}

	// Stage 2: conditional account/read without proactive token refresh.
	acctRes, err := client.AccountRead(ctx, false)
	if err != nil {
		return EffectiveAuth{Kind: CodexAuthUnknown, AuthMethod: stage1Method}, err
	}
	if !acctRes.RequiresOpenaiAuth {
		acctType := ""
		if acctRes.Account != nil {
			acctType = strings.TrimSpace(acctRes.Account.Type)
		}
		effProv := cmp.Or(provider, acctType)
		return EffectiveAuth{
			Kind:        CodexAuthExternalProv,
			AuthMethod:  stage1Method,
			AccountType: acctType,
			Provider:    effProv,
			Via:         ExternalProviderLabel(effProv),
		}, nil
	}
	if acctRes.Account == nil {
		if stage1Method == "agentIdentity" {
			return EffectiveAuth{
				Kind:       CodexAuthUnsupported,
				AuthMethod: stage1Method,
				Via:        "an agent access token",
			}, nil
		}
		return EffectiveAuth{
			Kind:       CodexAuthNotLoggedIn,
			AuthMethod: stage1Method,
		}, nil
	}

	acctType := strings.TrimSpace(acctRes.Account.Type)
	switch acctType {
	case "chatgpt":
		var accountID, userID string
		if acctRes.WorkspaceRouting != nil {
			accountID = strings.TrimSpace(acctRes.WorkspaceRouting.ChatGPTAccountID)
		}
		if acctRes.UserID != nil {
			userID = strings.TrimSpace(*acctRes.UserID)
		}
		return EffectiveAuth{
			Kind:             CodexAuthChatGPT,
			AuthMethod:       stage1Method,
			AccountType:      acctType,
			PlanType:         strings.TrimSpace(acctRes.Account.PlanType),
			ChatGPTAccountID: accountID,
			UserID:           userID,
		}, nil
	case "apiKey":
		return EffectiveAuth{
			Kind:        CodexAuthAPIKey,
			AuthMethod:  stage1Method,
			AccountType: acctType,
			Via:         "an API key",
		}, nil
	case "amazonBedrock":
		return EffectiveAuth{
			Kind:        CodexAuthExternalProv,
			AuthMethod:  stage1Method,
			AccountType: acctType,
			Provider:    "bedrock",
			Via:         "Amazon Bedrock",
		}, nil
	case "gcp":
		return EffectiveAuth{
			Kind:        CodexAuthExternalProv,
			AuthMethod:  stage1Method,
			AccountType: acctType,
			Provider:    "gcp",
			Via:         "Vertex AI",
		}, nil
	default:
		return EffectiveAuth{
			Kind:        CodexAuthUnsupported,
			AuthMethod:  stage1Method,
			AccountType: acctType,
			Via:         cmp.Or(acctType, stage1Method),
		}, nil
	}
}

// QueryAuthStdio runs a bounded one-shot `codex app-server --stdio` subprocess
// using argv (typically produced by BuildProbeArgv for ProbeAppServerStdio) and
// executes the 2-stage ResolveEffectiveAuth pipeline.
func QueryAuthStdio(ctx context.Context, argv []string, env map[string]string, providerHint string) (EffectiveAuth, error) {
	if len(argv) == 0 {
		return EffectiveAuth{Kind: CodexAuthUnknown}, errors.New("codex: empty probe argv")
	}
	c, err := spawnStdioWithLimit(ctx, argv, env, stdioAuthMaxFrameBytes)
	if err != nil {
		return EffectiveAuth{Kind: CodexAuthUnknown}, err
	}
	defer c.Close()

	if _, err := c.initialize(ctx, InitializeParams{
		ClientInfo: ClientInfo{Name: "mako", Title: "Mako", Version: "1"},
	}); err != nil {
		return EffectiveAuth{Kind: CodexAuthUnknown}, err
	}
	return ResolveEffectiveAuth(ctx, c, providerHint)
}
