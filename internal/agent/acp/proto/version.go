// Package proto provides a daemon-free, version-neutral normalization layer
// over ACP v1 (acp1) and ACP v2 (acp2) wire types and client/session RPCs.
//
// Callers in daemon and bridge packages interact with unified Go values for
// session updates, permission requests, content blocks, config options, slash
// commands, MCP server specs, protocol negotiation, and session lifecycle RPCs
// without duplicating v1/v2 switch branches.
package proto

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"

	"github.com/ironpark/mako/internal/agent/acp"
)

const (
	// VersionAuto negotiates ACP v2 first with automatic fallback to ACP v1.
	VersionAuto = "auto"
	// Version1 selects ACP v1 explicitly.
	Version1 = "v1"
	// Version2 selects ACP v2 explicitly.
	Version2 = "v2"
)

// VersionOf returns the negotiated protocol version ("v2" or "v1") for ra, or
// "" when ra has neither connection populated.
func VersionOf(ra *router.Agent) string {
	if ra == nil {
		return ""
	}
	if ra.V2 != nil {
		return Version2
	}
	if ra.V1 != nil {
		return Version1
	}
	return ""
}

// BinaryCacheKey computes a stable cache key for command based on the resolved
// executable path, its modification time, and command arguments so shared
// wrapper binaries (npx, node, uvx, python3) do not collide.
func BinaryCacheKey(command []string) string { return acp.BinaryCacheKey(command) }

// VersionCache remembers the negotiated ACP protocol version ("v1" or "v2")
// per binary cache key so v1-only agents skip the v2 probe double-start.
type VersionCache struct {
	entries sync.Map // key: BinaryCacheKey(command) -> "v1" | "v2"
}

// DefaultVersionCache is the process-wide negotiated ACP protocol version cache.
var DefaultVersionCache = &VersionCache{}

// Load returns the cached protocol version for key, if any.
func (c *VersionCache) Load(key string) (string, bool) {
	if c == nil || key == "" {
		return "", false
	}
	v, ok := c.entries.Load(key)
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	return s, s != ""
}

// Store records the negotiated protocol version for key.
func (c *VersionCache) Store(key, ver string) {
	if c == nil || key == "" || ver == "" {
		return
	}
	c.entries.Store(key, ver)
}

// Delete removes any cached protocol version for key.
func (c *VersionCache) Delete(key string) {
	if c == nil || key == "" {
		return
	}
	c.entries.Delete(key)
}

// Negotiate connects using verPref, consulting and updating c when verPref is
// VersionAuto and command is non-empty. If a cached version fails (e.g. a
// wrapper target upgraded), the entry is invalidated and full auto negotiation
// is retried once.
func (c *VersionCache) Negotiate(
	verPref string,
	command []string,
	connect func(mode string) (*router.Agent, error),
) (*router.Agent, string, error) {
	cacheKey := ""
	if c != nil && (verPref == "" || verPref == VersionAuto) && len(command) > 0 {
		cacheKey = BinaryCacheKey(command)
	}
	mode := verPref
	usedCache := false
	if cacheKey != "" {
		if cached, ok := c.Load(cacheKey); ok {
			mode = cached
			usedCache = true
		}
	}
	ra, err := connect(mode)
	if err != nil && usedCache && shouldRetryUncachedAuto(err) {
		c.Delete(cacheKey)
		mode = VersionAuto
		ra, err = connect(VersionAuto)
	}
	if err != nil && (mode == "" || mode == VersionAuto) && shouldFallbackStrictV1(err) {
		v1Agent, v1Err := connect(Version1)
		if v1Err == nil {
			ra, err = v1Agent, nil
		} else {
			err = fmt.Errorf("%w (after v2 probe: %w)", v1Err, err)
		}
	}
	if err != nil {
		return nil, "", err
	}
	protoVer := Version1
	if ra != nil && ra.V2 != nil {
		protoVer = Version2
	}
	if cacheKey != "" {
		c.Store(cacheKey, protoVer)
	}
	return ra, protoVer, nil
}

// BuildV1InitRequest constructs an ACP v1 InitializeRequest advertising Mako's
// client capabilities, optionally opting in to fs/* and terminal/* callbacks.
func BuildV1InitRequest(clientName, clientVersion string, allowFS, allowTerm bool) *acp1.InitializeRequest {
	caps := &acp1.ClientCapabilities{
		Session: &acp1.ClientSessionCapabilities{
			Compaction:        &acp1.CompactionCapabilities{},
			Notices:           &acp1.NoticeCapabilities{},
			PromptSuggestions: &acp1.PromptSuggestionsCapabilities{},
			TokenUsage:        &acp1.TokenUsageCapabilities{},
		},
		Subagents: &acp1.SubagentCapabilities{},
		Plan:      &acp1.PlanCapabilities{},
	}
	if allowFS {
		t := true
		caps.FS = &acp1.FileSystemCapabilities{
			ReadTextFile:  &t,
			WriteTextFile: &t,
		}
	}
	if allowTerm {
		t := true
		caps.Terminal = &t
	}
	return &acp1.InitializeRequest{
		ProtocolVersion:    acp1.ProtocolVersion,
		ClientCapabilities: caps,
		ClientInfo: &acp1.Implementation{
			Name:    cmp.Or(clientName, "mako"),
			Version: cmp.Or(clientVersion, "dev"),
		},
	}
}

// BuildV2InitRequest constructs an ACP v2 InitializeRequest advertising Mako's
// client identity and session capabilities.
func BuildV2InitRequest(clientName, clientVersion string) *acp2.InitializeRequest {
	return &acp2.InitializeRequest{
		ProtocolVersion: acp2.ProtocolVersion,
		Info: acp2.Implementation{
			Name:    cmp.Or(clientName, "mako"),
			Version: cmp.Or(clientVersion, "dev"),
		},
		Capabilities: &acp2.ClientCapabilities{
			Session: &acp2.ClientSessionCapabilities{
				PromptSuggestions: &acp2.PromptSuggestionsCapabilities{},
			},
		},
	}
}

// NewConnector configures a router.ClientConnector for the requested protocol
// mode ("v1", "v2", or "auto"/default trying v2 then v1).
func NewConnector(
	mode string,
	newV1 func(*acp1.ClientSideConnection) acp1.Client,
	v1Init *acp1.InitializeRequest,
	newV2 func(*acp2.ClientSideConnection) acp2.Client,
	v2Init *acp2.InitializeRequest,
) *router.ClientConnector {
	conn := router.NewClient()
	switch mode {
	case Version1:
		return conn.WithV1(newV1, v1Init)
	case Version2:
		return conn.WithV2(newV2, v2Init)
	default:
		return conn.WithV2(newV2, v2Init).WithV1(newV1, v1Init)
	}
}

// IsAuthRequiredError reports whether err carries ACP's authentication-required
// JSON-RPC error code and returns its error message.
func IsAuthRequiredError(err error) (string, bool) {
	var reqErr *acpgo.RequestError
	if errors.As(err, &reqErr) && (int(reqErr.Code) == int(acp1.ErrorCodeAuthenticationRequired) || int(reqErr.Code) == int(acp2.ErrorCodeAuthenticationRequired)) {
		return reqErr.Message, true
	}
	return "", false
}

type v1AttemptedError struct {
	err error
}

func (e *v1AttemptedError) Error() string { return e.err.Error() }
func (e *v1AttemptedError) Unwrap() error { return e.err }

// MarkV1Attempted annotates err to record that ACP v1 initialization was
// already attempted during auto-negotiation (for example via router fallback),
// preventing Negotiate from spawning another strict-v1 fallback process.
func MarkV1Attempted(err error) error {
	if err == nil {
		return nil
	}
	return &v1AttemptedError{err: err}
}

func wasV1Attempted(err error) bool {
	var marker *v1AttemptedError
	return errors.As(err, &marker)
}

func isNonNegotiationError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var reqErr *acpgo.RequestError
	if !errors.As(err, &reqErr) {
		return false
	}
	switch int(reqErr.Code) {
	case int(acpgo.ErrorCodeAuthRequired),
		int(acpgo.ErrorCodeMethodNotFound),
		int(acpgo.ErrorCodeRequestCancelled):
		return true
	default:
		return false
	}
}

func shouldRetryUncachedAuto(err error) bool {
	return err != nil && !isNonNegotiationError(err)
}

// shouldFallbackStrictV1 reports whether an auto-negotiation error from a v2
// initialize probe (where v1 was NOT yet attempted) looks like a v2 schema or
// protocol-version compatibility rejection from a strict v1-only agent (such
// as -32022 without supported versions, or -32603/-32700 serde/zod validation
// failure on v2 InitializeRequest fields) that warrants trying ACP v1 once.
func shouldFallbackStrictV1(err error) bool {
	if err == nil || wasV1Attempted(err) || errors.Is(err, router.ErrNoCommonVersion) || isNonNegotiationError(err) {
		return false
	}
	var reqErr *acpgo.RequestError
	if !errors.As(err, &reqErr) {
		return false
	}
	switch int(reqErr.Code) {
	case int(acpgo.ErrorCodeUnsupportedProtocolVersion),
		int(acpgo.ErrorCodeInvalidParams),
		int(acpgo.ErrorCodeInvalidRequest):
		return true
	case int(acpgo.ErrorCodeInternalError),
		int(acpgo.ErrorCodeParseError):
		return isV2InitSchemaMismatchMessage(reqErr.Message)
	default:
		return false
	}
}

var v2InitSchemaMismatchTokens = []string{
	"protocolversion",
	"protocol version",
	"clientcapabilities",
	"clientinfo",
	"missing field",
	"unknown field",
	"unexpected field",
	"unrecognized field",
	"unrecognized_keys",
	"unrecognized key",
	"invalid type",
	"did not match any variant",
	"deserialize",
	"unmarshal",
	"schema",
	"validation",
}

func isV2InitSchemaMismatchMessage(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	for _, tok := range v2InitSchemaMismatchTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}
