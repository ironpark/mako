package proto

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/schema/optional"
)

func TestPermissionV1V2Parity(t *testing.T) {
	t.Parallel()

	name := "edit_file"
	title := "Edit main.go"
	k1 := acp1.ToolKindEdit
	k2 := acp2.ToolKindEdit
	raw := json.RawMessage(`{"path":"main.go"}`)

	req1, ok1 := NormalizeV1Permission(&acp1.RequestPermissionRequest{
		ToolCall: acp1.ToolCallUpdate{
			ToolCallID: "tc-7",
			Name:       &name,
			Title:      &title,
			Kind:       &k1,
			RawInput:   raw,
			Locations:  []acp1.ToolCallLocation{{Path: "main.go"}},
		},
		Options: []acp1.PermissionOption{
			{OptionID: "allow", Name: "Allow once", Kind: acp1.PermissionOptionKindAllowOnce},
			{OptionID: "deny", Name: "Reject", Kind: acp1.PermissionOptionKindRejectOnce},
		},
	})
	req2, ok2 := NormalizeV2Permission(&acp2.RequestPermissionRequest{
		Title: "Fallback title",
		Subject: acp2.NewRequestPermissionSubject(acp2.RequestPermissionSubjectToolCall{
			ToolCall: acp2.ToolCallUpdate{
				ToolCallID: "tc-7",
				Name:       optional.Of(name),
				Title:      optional.Of(title),
				Kind:       optional.Of(k2),
				RawInput:   raw,
				Locations:  optional.Of([]acp2.ToolCallLocation{{Path: "main.go"}}),
			},
		}),
		Options: []acp2.PermissionOption{
			{OptionID: "allow", Name: "Allow once", Kind: acp2.PermissionOptionKindAllowOnce},
			{OptionID: "deny", Name: "Reject", Kind: acp2.PermissionOptionKindRejectOnce},
		},
	})
	if !ok1 || !ok2 {
		t.Fatalf("ok1=%v ok2=%v, want both true", ok1, ok2)
	}
	if !reflect.DeepEqual(req1, req2) {
		t.Fatalf("v1/v2 permission parity mismatch:\nv1: %#v\nv2: %#v", req1, req2)
	}

	// v2 Command subject normalization.
	cmdReq, ok := NormalizeV2Permission(&acp2.RequestPermissionRequest{
		Subject: acp2.NewRequestPermissionSubject(acp2.RequestPermissionSubjectCommand{
			Command: "go test ./...",
			Cwd:     "/repo",
		}),
		Options: []acp2.PermissionOption{
			{OptionID: "allow-always", Name: "Always", Kind: acp2.PermissionOptionKindAllowAlways},
		},
	})
	if !ok {
		t.Fatal("NormalizeV2Permission(Command) returned false")
	}
	if cmdReq.ToolCallID != "" || cmdReq.ToolName != "command" || cmdReq.ACPKind != "execute" || cmdReq.Title != "go test ./..." {
		t.Fatalf("cmdReq = %#v", cmdReq)
	}
	var parsed map[string]string
	if err := json.Unmarshal(cmdReq.RawInput, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["command"] != "go test ./..." || parsed["cwd"] != "/repo" {
		t.Fatalf("cmdReq rawInput = %#v", parsed)
	}

	// Nil params -> cancelled without calling resolver.
	called := false
	failResolve := func(context.Context, PermissionRequest) PermissionDecision {
		called = true
		return PermissionDecision{SelectedID: "bad"}
	}
	r1 := HandleV1Permission(t.Context(), nil, failResolve)
	r2 := HandleV2Permission(t.Context(), nil, failResolve)
	if called {
		t.Fatal("resolver should not be called on nil params")
	}
	if _, ok := r1.Outcome.Variant().(acp1.RequestPermissionOutcomeCancelled); !ok {
		t.Fatalf("v1 nil response = %#v, want cancelled", r1)
	}
	if _, ok := r2.Outcome.Variant().(acp2.RequestPermissionOutcomeCancelled); !ok {
		t.Fatalf("v2 nil response = %#v, want cancelled", r2)
	}

	// PickOptionByKind priority order.
	opts := []PermOption{
		{ID: "always", Kind: PermKindAllowAlways},
		{ID: "once", Kind: PermKindAllowOnce},
		{ID: "rej", Kind: PermKindRejectOnce},
	}
	if got := PickOptionByKind(opts, PermKindAllowOnce, PermKindAllowAlways); got != "once" {
		t.Fatalf("PickOptionByKind = %q, want once", got)
	}
	if got := PickOptionByKind(opts, PermKindRejectAlways, PermKindRejectOnce); got != "rej" {
		t.Fatalf("PickOptionByKind = %q, want rej", got)
	}
	if got := PickOptionByKind(opts, "missing"); got != "" {
		t.Fatalf("PickOptionByKind(missing) = %q, want empty", got)
	}
}

func TestContentBlockAndToolContentV1V2Parity(t *testing.T) {
	t.Parallel()

	v1Res, err := acp1.NewEmbeddedResourceResource(acp1.TextResourceContents{URI: "file:///a.txt", Text: "embedded body"})
	if err != nil {
		t.Fatal(err)
	}
	v2Res, err := acp2.NewEmbeddedResourceResource(acp2.TextResourceContents{URI: "file:///a.txt", Text: "embedded body"})
	if err != nil {
		t.Fatal(err)
	}

	blockCases := []struct {
		name string
		v1   acp1.ContentBlock
		v2   acp2.ContentBlock
		want string
	}{
		{
			name: "text",
			v1:   acp1.TextBlock("hello world"),
			v2:   acp2.TextBlock("hello world"),
			want: "hello world",
		},
		{
			name: "embedded_text_resource",
			v1:   acp1.NewContentBlock(acp1.ContentBlockResource{Resource: v1Res}),
			v2:   acp2.NewContentBlock(acp2.ContentBlockResource{Resource: v2Res}),
			want: "embedded body",
		},
		{
			name: "resource_link_with_title",
			v1:   acp1.NewContentBlock(acp1.ContentBlockResourceLink{Title: ptr("Spec"), Name: "spec.md", URI: "file:///spec.md"}),
			v2:   acp2.NewContentBlock(acp2.ContentBlockResourceLink{Title: ptr("Spec"), Name: "spec.md", URI: "file:///spec.md"}),
			want: "Spec (file:///spec.md)",
		},
		{
			name: "resource_link_uri_only",
			v1:   acp1.NewContentBlock(acp1.ContentBlockResourceLink{URI: "file:///spec.md"}),
			v2:   acp2.NewContentBlock(acp2.ContentBlockResourceLink{URI: "file:///spec.md"}),
			want: "file:///spec.md",
		},
		{
			name: "image_block_renders_empty",
			v1:   acp1.NewContentBlock(acp1.ContentBlockImage{MIMEType: "image/png", Data: "YWJj"}),
			v2:   acp2.NewContentBlock(acp2.ContentBlockImage{MIMEType: "image/png", Data: "YWJj"}),
			want: "",
		},
	}

	for _, tc := range blockCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g1 := RenderV1ContentBlock(tc.v1)
			g2 := RenderV2ContentBlock(tc.v2)
			if g1 != tc.want || g2 != tc.want {
				t.Fatalf("v1=%q v2=%q, want %q", g1, g2, tc.want)
			}
		})
	}

	// ToolCallContent parity (content + terminal) and version-specific diff rendering.
	t1, term1 := RenderV1ToolContent([]acp1.ToolCallContent{
		acp1.NewToolCallContent(acp1.ToolCallContentContent{Content: acp1.TextBlock("line 1")}),
		acp1.NewToolCallContent(acp1.ToolCallContentDiff{Path: "foo.go", OldText: ptr("old\n"), NewText: "new\n"}),
		acp1.NewToolCallContent(acp1.ToolCallContentTerminal{TerminalID: "term-42"}),
	})
	if term1 != "term-42" || !strings.Contains(t1, "line 1") || !strings.Contains(t1, "-old") || !strings.Contains(t1, "+new") {
		t.Fatalf("RenderV1ToolContent = (%q, %q)", t1, term1)
	}

	t2Patch, term2 := RenderV2ToolContent([]acp2.ToolCallContent{
		acp2.NewToolCallContent(acp2.ToolCallContentContent{Content: acp2.TextBlock("line 1")}),
		acp2.NewToolCallContent(acp2.ToolCallContentDiff{Patch: &acp2.DiffPatch{Text: "--- a/foo.go\n+++ b/foo.go\n-old\n+new"}}),
		acp2.NewToolCallContent(acp2.ToolCallContentTerminal{TerminalID: "term-42"}),
	})
	if term2 != "term-42" || !strings.Contains(t2Patch, "line 1") || !strings.Contains(t2Patch, "-old") || !strings.Contains(t2Patch, "+new") {
		t.Fatalf("RenderV2ToolContent(patch) = (%q, %q)", t2Patch, term2)
	}

	t2Changes, _ := RenderV2ToolContent([]acp2.ToolCallContent{
		acp2.NewToolCallContent(acp2.ToolCallContentDiff{
			Changes: []acp2.DiffChange{
				acp2.NewDiffChange(acp2.DiffChangeAdd{Path: "a.go"}),
				acp2.NewDiffChange(acp2.DiffChangeModify{Path: "b.go"}),
				acp2.NewDiffChange(acp2.DiffChangeDelete{Path: "c.go"}),
				acp2.NewDiffChange(acp2.DiffChangeMove{OldPath: "d.go", Path: "e.go"}),
				acp2.NewDiffChange(acp2.DiffChangeCopy{OldPath: "f.go", Path: "g.go"}),
			},
		}),
	})
	wantChanges := "add a.go\nmodify b.go\ndelete c.go\nmove d.go -> e.go\ncopy f.go -> g.go"
	if t2Changes != wantChanges {
		t.Fatalf("RenderV2ToolContent(changes) = %q, want %q", t2Changes, wantChanges)
	}
}
