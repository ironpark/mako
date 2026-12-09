package proto

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent/acp"
)

// RenderV1ContentBlock renders an ACP v1 ContentBlock (text, embedded text
// resource, or resource link) into display text.
func RenderV1ContentBlock(blk acp1.ContentBlock) string {
	switch c := blk.Variant().(type) {
	case acp1.ContentBlockText:
		return c.Text
	case acp1.ContentBlockResource:
		return renderResourceJSON(c.Resource.RawJSON())
	case acp1.ContentBlockResourceLink:
		return renderResourceLink(c.GetTitle(), c.Name, c.URI)
	default:
		return ""
	}
}

// RenderV2ContentBlock renders an ACP v2 ContentBlock (text, embedded text
// resource, or resource link) into display text.
func RenderV2ContentBlock(blk acp2.ContentBlock) string {
	switch c := blk.Variant().(type) {
	case acp2.ContentBlockText:
		return c.Text
	case acp2.ContentBlockResource:
		return renderResourceJSON(c.Resource.RawJSON())
	case acp2.ContentBlockResourceLink:
		return renderResourceLink(c.GetTitle(), c.Name, c.URI)
	default:
		return ""
	}
}

// RenderV1ToolContent renders ACP v1 ToolCallContent items into combined
// output text and the last referenced terminal ID (if any).
func RenderV1ToolContent(items []acp1.ToolCallContent) (text string, termID string) {
	var parts []string
	for _, item := range items {
		switch v := item.Variant().(type) {
		case acp1.ToolCallContentContent:
			if t := RenderV1ContentBlock(v.Content); t != "" {
				parts = append(parts, t)
			}
		case acp1.ToolCallContentDiff:
			parts = append(parts, acp.FormatDiff(v.Path, v.GetOldText(), v.NewText))
		case acp1.ToolCallContentTerminal:
			termID = string(v.TerminalID)
		}
	}
	return strings.Join(parts, "\n"), termID
}

// RenderV2ToolContent renders ACP v2 ToolCallContent items into combined
// output text and the last referenced terminal ID (if any).
func RenderV2ToolContent(items []acp2.ToolCallContent) (text string, termID string) {
	var parts []string
	for _, item := range items {
		switch v := item.Variant().(type) {
		case acp2.ToolCallContentContent:
			if t := RenderV2ContentBlock(v.Content); t != "" {
				parts = append(parts, t)
			}
		case acp2.ToolCallContentDiff:
			if patch := v.GetPatch(); patch != nil && patch.Text != "" {
				parts = append(parts, patch.Text)
			} else if summary := formatV2DiffChanges(v.Changes); summary != "" {
				parts = append(parts, summary)
			}
		case acp2.ToolCallContentTerminal:
			termID = string(v.TerminalID)
		}
	}
	return strings.Join(parts, "\n"), termID
}

func renderResourceJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var tr struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &tr) == nil && tr.Text != "" {
		return tr.Text
	}
	return ""
}

func renderResourceLink(title, name, uri string) string {
	label := cmp.Or(title, name, uri)
	if uri != "" && label != uri {
		return fmt.Sprintf("%s (%s)", label, uri)
	}
	return label
}

func formatV2DiffChanges(changes []acp2.DiffChange) string {
	if len(changes) == 0 {
		return ""
	}
	var lines []string
	for _, ch := range changes {
		switch c := ch.Variant().(type) {
		case acp2.DiffChangeAdd:
			lines = append(lines, "add "+string(c.Path))
		case acp2.DiffChangeModify:
			lines = append(lines, "modify "+string(c.Path))
		case acp2.DiffChangeDelete:
			lines = append(lines, "delete "+string(c.Path))
		case acp2.DiffChangeMove:
			lines = append(lines, fmt.Sprintf("move %s -> %s", c.OldPath, c.Path))
		case acp2.DiffChangeCopy:
			lines = append(lines, fmt.Sprintf("copy %s -> %s", c.OldPath, c.Path))
		}
	}
	return strings.Join(lines, "\n")
}
