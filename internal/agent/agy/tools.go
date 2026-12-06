package agy

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// tools are agy's tools (covering both legacy and CORTEX_STEP_TYPE_*-derived names).
var tools = map[string]string{
	"run_command":                protocol.ToolShell,
	"shell_exec":                 protocol.ToolShell,
	"replace_file_content":       protocol.ToolEdit,
	"edit_file":                  protocol.ToolEdit,
	"code_action":                protocol.ToolEdit,
	"move":                       protocol.ToolEdit,
	"delete_directory":           protocol.ToolEdit,
	"multi_replace_file_content": protocol.ToolMultiEdit,
	"write_to_file":              protocol.ToolWrite, "write_file": protocol.ToolWrite,
	"view_file": protocol.ToolRead, "read_file": protocol.ToolRead,
	"view_file_outline": protocol.ToolRead, "view_code_item": protocol.ToolRead,
	"grep_search": protocol.ToolSearch, "find_by_name": protocol.ToolSearch,
	"find": protocol.ToolSearch, "list_dir": protocol.ToolSearch, "list_directory": protocol.ToolSearch,
	"read_url_content": protocol.ToolFetch,
	"search_web":       protocol.ToolWebSearch,
	"invoke_subagent":  protocol.ToolTask,
	"ask_question":     protocol.ToolQuestion,
	"update_steps":     protocol.ToolPlan,
}

// cleanFileURI strips a file:// URI prefix when present so agy proto URI args
// (e.g. SrcAbsolutePathUri, DirectoryPathUri) match standard path policy rules.
func cleanFileURI(p string) string {
	p = strings.TrimSpace(p)
	if !strings.HasPrefix(strings.ToLower(p), "file://") {
		return p
	}
	if u, err := url.Parse(p); err == nil && u.Path != "" {
		return u.Path
	}
	return strings.TrimPrefix(p, "file://")
}

// Tool reads a call's arguments as agy's tools write them.
func (*Agent) Tool(name string, args json.RawMessage) (string, map[string]any) {
	kind := tools[name]
	in := agent.Fields(args)
	if kind == "" || in == nil {
		return kind, nil
	}
	path := cleanFileURI(agent.Str(in, "TargetFile", "AbsolutePath", "AbsolutePathUri", "Path", "FilePath"))
	if name == "code_action" && path == "" {
		if spec, ok := in["ActionSpec"].(map[string]any); ok {
			path = cleanFileURI(agent.Str(spec, "TargetFile", "AbsolutePath", "AbsolutePathUri", "Path"))
		}
	}
	switch name {
	case "move":
		src := cleanFileURI(agent.Str(in, "SrcAbsolutePathUri", "SourcePath", "SrcPath", "From", "Source", "OldPath"))
		dst := cleanFileURI(agent.Str(in, "DstAbsolutePathUri", "DestinationPath", "DestPath", "DstPath", "To", "Destination", "NewPath"))
		var paths []any
		if src != "" {
			paths = append(paths, src)
		}
		if dst != "" {
			paths = append(paths, dst)
		}
		primary := dst
		if primary == "" {
			primary = src
		}
		return protocol.ToolEdit, agent.Canon(map[string]any{"path": primary, "paths": paths})
	case "delete_directory":
		dir := cleanFileURI(agent.Str(in, "DirectoryPathUri", "DirectoryPath", "TargetDirectory", "AbsolutePath", "Path"))
		return protocol.ToolEdit, agent.Canon(map[string]any{"path": dir, "old": "__delete__"})
	case "edit_file":
		if rawEdits := agent.List(in, "Edits"); len(rawEdits) > 0 {
			var edits []any
			for _, e := range rawEdits {
				if e, ok := e.(map[string]any); ok {
					edits = append(edits, map[string]any{
						"old": agent.Str(e, "Target", "TargetContent", "old", "old_string"),
						"new": agent.Str(e, "Replacement", "ReplacementContent", "new", "new_string"),
					})
				}
			}
			return protocol.ToolMultiEdit, agent.Canon(map[string]any{"path": path, "edits": edits})
		}
	}
	switch kind {
	case protocol.ToolShell:
		return kind, agent.Canon(map[string]any{
			"command":     agent.Str(in, "CommandLine", "Command", "command"),
			"cwd":         agent.Str(in, "Cwd", "cwd"),
			"description": agent.Str(in, "toolSummary"),
		})
	case protocol.ToolEdit:
		return kind, agent.Canon(map[string]any{
			"path": path,
			"old":  agent.Str(in, "TargetContent", "Target", "old", "old_string"),
			"new":  agent.Str(in, "ReplacementContent", "Replacement", "new", "new_string"),
		})
	case protocol.ToolMultiEdit:
		var edits []any
		for _, e := range agent.List(in, "ReplacementChunks") {
			if e, ok := e.(map[string]any); ok {
				edits = append(edits, map[string]any{
					"old": agent.Str(e, "TargetContent", "Target", "old"),
					"new": agent.Str(e, "ReplacementContent", "Replacement", "new"),
				})
			}
		}
		return kind, agent.Canon(map[string]any{"path": path, "edits": edits})
	case protocol.ToolWrite:
		return kind, agent.Canon(map[string]any{
			"path":    path,
			"content": agent.Str(in, "CodeContent", "Content", "content", "file_text"),
		})
	case protocol.ToolRead:
		var offset, limit float64
		if start, ok := in["StartLine"].(float64); ok {
			offset = start
			if end, ok := in["EndLine"].(float64); ok && end >= start {
				limit = end - start + 1
			}
		}
		return kind, agent.Canon(map[string]any{"path": path, "offset": offset, "limit": limit})
	case protocol.ToolSearch:
		return kind, agent.Canon(map[string]any{
			"pattern": agent.Str(in, "Query", "Pattern"),
			"path":    cleanFileURI(agent.Str(in, "SearchPath", "SearchPathUri", "SearchDirectory", "DirectoryPath", "DirectoryPathUri", "Path")),
			"glob":    strings.Join(strs(agent.List(in, "Includes")), ","),
		})
	case protocol.ToolFetch:
		return kind, agent.Canon(map[string]any{"url": agent.Str(in, "Url")})
	case protocol.ToolWebSearch:
		return kind, agent.Canon(map[string]any{"query": agent.Str(in, "query")})
	case protocol.ToolTask:
		// Support both direct invoke_subagent fields (Prompt, Role, TypeName)
		// and legacy Subagents list entries.
		var first map[string]any
		if subs := agent.List(in, "Subagents"); len(subs) > 0 {
			first, _ = subs[0].(map[string]any)
		}
		prompt := agent.Str(in, "Prompt")
		if prompt == "" {
			prompt = agent.Str(first, "Prompt")
		}
		role := agent.Str(in, "Role", "TypeName")
		if role == "" {
			role = agent.Str(first, "Role", "Name")
		}
		return kind, agent.Canon(map[string]any{"description": agent.Str(in, "toolSummary", "Role"), "prompt": prompt, "agent": role})
	case protocol.ToolQuestion:
		return kind, agent.Question(in, "question", "header")
	case protocol.ToolPlan:
		return kind, agent.Canon(map[string]any{"items": agent.Items(agent.List(in, "steps"), "title", "status")})
	}
	return kind, nil
}

// strs are the strings among l.
func strs(l []any) []string {
	var out []string
	for _, v := range l {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Patterns of what agy writes around a tool's result.
var (
	// stamps are the times it puts first.
	stamps = regexp.MustCompile(`^(?:(?:Created|Completed) At: [^\n]*\n)+\n?`)
	// exited heads a command's output.
	exited = regexp.MustCompile(`^(?:The c|C)ommand exited with code (-?\d+)\.\n+(?:Command output|Output):\n`)
	// numbered heads a file's lines, each with its number.
	numbered = regexp.MustCompile(`(?s)^.*?in the format: <line_number>: <original_line>\.[^\n]*\n`)
	// diff is the change an edit made.
	diff = regexp.MustCompile(`(?s)\[diff_block_start\]\n(.*?)\n?\[diff_block_end\]`)
)

// Output is a result without the times and notes agy writes around it:
// a command's output and exit code, a file's lines without their numbers,
// an edit's diff.
func (*Agent) Output(kind, text string) (string, int) {
	text = strings.ReplaceAll(stamps.ReplaceAllString(text, ""), "\r\n", "\n")
	switch kind {
	case protocol.ToolShell:
		if m := exited.FindStringSubmatch(text); m != nil {
			code, _ := strconv.Atoi(m[1])
			return strings.TrimRight(text[len(m[0]):], "\n"), code
		}
	case protocol.ToolRead:
		if loc := numbered.FindStringIndex(text); loc != nil {
			var lines []string
			for l := range strings.SplitSeq(text[loc[1]:], "\n") {
				num, rest, ok := strings.Cut(l, ":")
				if _, err := strconv.Atoi(num); !ok || err != nil {
					break // the note after the lines
				}
				lines = append(lines, strings.TrimPrefix(rest, " "))
			}
			return strings.Join(lines, "\n"), -1
		}
	case protocol.ToolEdit, protocol.ToolMultiEdit, protocol.ToolWrite:
		if m := diff.FindStringSubmatch(text); m != nil {
			return m[1], -1
		}
	}
	return strings.TrimRight(text, "\n"), -1
}
