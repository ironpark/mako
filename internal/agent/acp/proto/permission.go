package proto

import (
	"cmp"
	"context"
	"encoding/json"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
)

const (
	// PermKindAllowOnce permits the single requested tool call.
	PermKindAllowOnce = "allow_once"
	// PermKindAllowAlways permits the requested tool call persistently.
	PermKindAllowAlways = "allow_always"
	// PermKindRejectOnce denies the single requested tool call.
	PermKindRejectOnce = "reject_once"
	// PermKindRejectAlways denies the requested tool call persistently.
	PermKindRejectAlways = "reject_always"
)

// PermOption is a version-neutral ACP permission option.
type PermOption struct {
	ID   string
	Name string
	Kind string // "allow_once", "allow_always", "reject_once", "reject_always"
}

// PermissionRequest is a version-neutral ACP permission prompt payload.
type PermissionRequest struct {
	ToolCallID string
	ToolName   string
	ACPKind    string
	Title      string
	RawInput   []byte
	Locations  []string
	Options    []PermOption
}

// PermissionDecision is the version-neutral outcome returned to the agent.
type PermissionDecision struct {
	SelectedID string
	Cancelled  bool
}

// PickOptionByKind returns the first option ID whose Kind matches one of kinds,
// checking kinds in priority order.
func PickOptionByKind(options []PermOption, kinds ...string) string {
	for _, want := range kinds {
		for _, opt := range options {
			if opt.Kind == want {
				return opt.ID
			}
		}
	}
	return ""
}

// NormalizeV1Permission converts an ACP v1 RequestPermissionRequest into a
// version-neutral PermissionRequest. Returns ok=false when params is nil.
func NormalizeV1Permission(params *acp1.RequestPermissionRequest) (PermissionRequest, bool) {
	if params == nil {
		return PermissionRequest{}, false
	}
	tc := params.ToolCall
	locs := make([]string, 0, len(tc.Locations))
	for _, loc := range tc.Locations {
		locs = append(locs, loc.Path)
	}
	opts := make([]PermOption, 0, len(params.Options))
	for _, o := range params.Options {
		opts = append(opts, PermOption{
			ID:   string(o.OptionID),
			Name: o.Name,
			Kind: string(o.Kind),
		})
	}
	return PermissionRequest{
		ToolCallID: string(tc.ToolCallID),
		ToolName:   tc.GetName(),
		ACPKind:    string(tc.GetKind()),
		Title:      tc.GetTitle(),
		RawInput:   tc.RawInput,
		Locations:  locs,
		Options:    opts,
	}, true
}

// NormalizeV2Permission converts an ACP v2 RequestPermissionRequest (covering
// both ToolCall and Command subjects) into a version-neutral PermissionRequest.
// Returns ok=false when params is nil.
func NormalizeV2Permission(params *acp2.RequestPermissionRequest) (PermissionRequest, bool) {
	if params == nil {
		return PermissionRequest{}, false
	}
	req := PermissionRequest{
		Title: params.Title,
	}
	if !params.Subject.IsZero() {
		switch subj := params.Subject.Variant().(type) {
		case acp2.RequestPermissionSubjectToolCall:
			tc := subj.ToolCall
			req.ToolCallID = string(tc.ToolCallID)
			req.ToolName = tc.GetName()
			req.ACPKind = string(tc.GetKind())
			req.Title = cmp.Or(tc.GetTitle(), req.Title)
			req.RawInput = tc.RawInput
			for _, loc := range tc.GetLocations() {
				req.Locations = append(req.Locations, string(loc.Path))
			}
		case acp2.RequestPermissionSubjectCommand:
			req.ToolName = "command"
			req.ACPKind = "execute"
			if req.Title == "" {
				req.Title = subj.Command
			}
			req.RawInput, _ = json.Marshal(map[string]any{
				"command": subj.Command,
				"cwd":     string(subj.Cwd),
			})
		}
	}
	req.Options = make([]PermOption, 0, len(params.Options))
	for _, o := range params.Options {
		req.Options = append(req.Options, PermOption{
			ID:   string(o.OptionID),
			Name: o.Name,
			Kind: string(o.Kind),
		})
	}
	return req, true
}

// V1PermissionResponse converts a PermissionDecision into an ACP v1 response.
func V1PermissionResponse(dec PermissionDecision) *acp1.RequestPermissionResponse {
	if dec.Cancelled || dec.SelectedID == "" {
		return acp1.PermissionCancelled()
	}
	return acp1.PermissionSelected(acp1.PermissionOptionID(dec.SelectedID))
}

// V2PermissionResponse converts a PermissionDecision into an ACP v2 response.
func V2PermissionResponse(dec PermissionDecision) *acp2.RequestPermissionResponse {
	if dec.Cancelled || dec.SelectedID == "" {
		return acp2.PermissionCancelled()
	}
	return acp2.PermissionSelected(acp2.PermissionOptionID(dec.SelectedID))
}

// HandleV1Permission normalizes params, invokes resolve, and encodes the ACP v1
// response. A nil params yields a cancelled response without calling resolve.
func HandleV1Permission(
	ctx context.Context,
	params *acp1.RequestPermissionRequest,
	resolve func(context.Context, PermissionRequest) PermissionDecision,
) *acp1.RequestPermissionResponse {
	req, ok := NormalizeV1Permission(params)
	if !ok {
		return acp1.PermissionCancelled()
	}
	return V1PermissionResponse(resolve(ctx, req))
}

// HandleV2Permission normalizes params, invokes resolve, and encodes the ACP v2
// response. A nil params yields a cancelled response without calling resolve.
func HandleV2Permission(
	ctx context.Context,
	params *acp2.RequestPermissionRequest,
	resolve func(context.Context, PermissionRequest) PermissionDecision,
) *acp2.RequestPermissionResponse {
	req, ok := NormalizeV2Permission(params)
	if !ok {
		return acp2.PermissionCancelled()
	}
	return V2PermissionResponse(resolve(ctx, req))
}
