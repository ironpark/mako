package agy

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// tools are agy's tools (covering both legacy and CORTEX_STEP_TYPE_*-derived names).
var tools = map[string]string{
	"run_command":                protocol.ToolShell,
	"shell_exec":                 protocol.ToolShell,
	"send_command_input":         protocol.ToolShell,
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

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// cleanFileURI converts a file:// URI to a local filesystem path, or returns
// trimmed p unchanged when p does not start with the file: scheme. Returns
// ok=false for non-file:// file: URIs (such as RFC 8089 single-slash file:/...),
// file:// URIs containing unencoded query (?) or fragment (#) components,
// non-empty host authorities other than "localhost", malformed percent-encoding,
// embedded NUL bytes, or an empty resulting path.
func cleanFileURI(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if len(p) < len("file:") || !strings.EqualFold(p[:len("file:")], "file:") {
		return p, true
	}
	if len(p) < len("file://") || !strings.EqualFold(p[:len("file://")], "file://") {
		return "", false
	}
	rest := p[len("file://"):]
	if strings.ContainsAny(rest, "?#") {
		return "", false
	}
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return "", false
	}
	authority := rest[:slash]
	if authority != "" && !strings.EqualFold(authority, "localhost") {
		return "", false
	}
	rawPath := rest[slash:]
	decoded, err := url.PathUnescape(rawPath)
	if err != nil || decoded == "" || strings.ContainsRune(decoded, '\x00') {
		return "", false
	}
	// Windows file:///C:/... -> C:/... (converted with filepath.FromSlash).
	if len(decoded) >= 3 && decoded[0] == '/' && isASCIIAlpha(decoded[1]) && decoded[2] == ':' &&
		(len(decoded) == 3 || decoded[3] == '/' || decoded[3] == '\\') {
		return filepath.FromSlash(decoded[1:]), true
	}
	return decoded, true
}

var (
	filePathKeys = []string{
		"TargetFile", "AbsolutePath", "AbsolutePathUri", "Path", "FilePath",
		"File", "FileUri", "DocumentUri",
		"file_path", "path", "file", "fileUri", "documentUri",
	}
	moveSrcKeys    = []string{"SrcAbsolutePathUri", "SourcePath", "SrcPath", "From", "Source", "OldPath"}
	moveDstKeys    = []string{"DstAbsolutePathUri", "DestinationPath", "DestPath", "DstPath", "To", "Destination", "NewPath"}
	deleteDirKeys  = []string{"DirectoryPathUri", "DirectoryPath", "TargetDirectory", "AbsolutePath", "AbsolutePathUri", "Path", "TargetFile", "FilePath", "file_path", "path"}
	searchPathKeys = []string{"SearchPath", "SearchPathUri", "SearchDirectory", "DirectoryPath", "DirectoryPathUri", "Path", "path"}
)

func collectPaths(in map[string]any, keys ...string) (primary string, all []any, invalid bool) {
	if in == nil {
		return "", nil, false
	}
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		v, ok := in[k]
		if !ok {
			continue
		}
		raw, ok := v.(string)
		if !ok {
			continue
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		cleaned, valid := cleanFileURI(raw)
		if !valid {
			invalid = true
			continue
		}
		if cleaned == "" {
			continue
		}
		if primary == "" {
			primary = cleaned
		}
		if !seen[cleaned] {
			seen[cleaned] = true
			all = append(all, cleaned)
		}
	}
	return primary, all, invalid
}

func appendUniquePaths(dst []any, seen map[string]bool, extra []any) []any {
	for _, item := range extra {
		s, ok := item.(string)
		if !ok || s == "" || seen[s] {
			continue
		}
		seen[s] = true
		dst = append(dst, s)
	}
	return dst
}

func collectCommands(in map[string]any, keys ...string) string {
	if in == nil {
		return ""
	}
	var cmds []string
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		raw, ok := in[k].(string)
		if !ok {
			continue
		}
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		cmds = append(cmds, raw)
	}
	return strings.Join(cmds, "\n")
}

func hasBoolTrue(in map[string]any, keys ...string) bool {
	for _, k := range keys {
		if b, ok := in[k].(bool); ok && b {
			return true
		}
	}
	return false
}

func firstNonEmptyRawString(in map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := in[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// Tool reads a call's arguments as agy's tools write them.
func (*Agent) Tool(name string, args json.RawMessage) (string, map[string]any) {
	kind, canon, _ := normalizeTool(name, agent.Fields(args))
	return kind, canon
}

// LeavesSandbox reports whether a command asks out of agy's own sandbox, for
// which agy asks the user even where it would run the command unasked.
func (*Agent) LeavesSandbox(_ string, args json.RawMessage) bool {
	var in struct {
		BypassSandbox any `json:"BypassSandbox"`
	}
	if json.Unmarshal(args, &in) != nil {
		return false
	}
	switch v := in.BypassSandbox.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return !strings.EqualFold(strings.TrimSpace(v), "false")
	}
	return true
}

// ValidatePreTool implements agent.PreToolValidator, rejecting malformed
// file:// URIs and missing required path/command subjects so servePreToolHook
// fails closed.
func (*Agent) ValidatePreTool(name string, args json.RawMessage) string {
	in := agent.Fields(args)
	if in == nil {
		in = map[string]any{}
	}
	_, _, invalidReason := normalizeTool(name, in)
	return invalidReason
}

func normalizeTool(name string, in map[string]any) (kind string, canon map[string]any, invalidReason string) {
	kind = tools[name]
	if kind == "" || in == nil {
		return kind, nil, ""
	}

	primaryPath, allPaths, pathInvalid := collectPaths(in, filePathKeys...)
	if name == "code_action" {
		if spec, ok := in["ActionSpec"].(map[string]any); ok {
			specPrimary, specPaths, specInvalid := collectPaths(spec, filePathKeys...)
			if specInvalid {
				pathInvalid = true
			}
			if primaryPath == "" {
				primaryPath = specPrimary
			}
			seen := make(map[string]bool, len(allPaths)+len(specPaths))
			for _, p := range allPaths {
				if s, ok := p.(string); ok {
					seen[s] = true
				}
			}
			allPaths = appendUniquePaths(allPaths, seen, specPaths)
		}
	}

	switch name {
	case "move":
		srcPrimary, srcAll, srcInvalid := collectPaths(in, moveSrcKeys...)
		dstPrimary, dstAll, dstInvalid := collectPaths(in, moveDstKeys...)
		extraPrimary, extraAll, extraInvalid := collectPaths(in, filePathKeys...)
		seen := make(map[string]bool, len(srcAll)+len(dstAll)+len(extraAll))
		var paths []any
		paths = appendUniquePaths(paths, seen, srcAll)
		paths = appendUniquePaths(paths, seen, dstAll)
		paths = appendUniquePaths(paths, seen, extraAll)
		primary := dstPrimary
		if primary == "" {
			primary = srcPrimary
		}
		if primary == "" {
			primary = extraPrimary
		}
		if srcInvalid || dstInvalid || extraInvalid {
			invalidReason = "invalid file URI in move"
		} else if len(srcAll) == 0 || len(dstAll) == 0 || len(srcAll)+len(dstAll) < 2 {
			invalidReason = "move requires both source and destination paths"
		}
		return protocol.ToolEdit, agent.Canon(map[string]any{"path": primary, "paths": paths, "dir_op": true}), invalidReason

	case "delete_directory":
		dirPrimary, dirAll, dirInvalid := collectPaths(in, deleteDirKeys...)
		if dirInvalid {
			invalidReason = "invalid file URI in delete_directory"
		} else if len(dirAll) == 0 {
			invalidReason = "delete_directory requires a target directory path"
		}
		m := map[string]any{"path": dirPrimary, "old": "__delete__", "dir_op": true}
		if len(dirAll) > 1 {
			m["paths"] = dirAll
		}
		return protocol.ToolEdit, agent.Canon(m), invalidReason

	case "edit_file":
		if pathInvalid {
			invalidReason = "invalid file URI in edit_file"
		} else if len(allPaths) == 0 {
			invalidReason = "edit_file requires a target file path"
		}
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
			m := map[string]any{"path": primaryPath, "edits": edits}
			if len(allPaths) > 1 {
				m["paths"] = allPaths
			}
			return protocol.ToolMultiEdit, agent.Canon(m), invalidReason
		}
	}

	switch kind {
	case protocol.ToolShell:
		var cmd string
		if name == "send_command_input" {
			cmd = collectCommands(in, "Input", "input", "CommandLine", "Command", "command")
			if cmd == "" {
				if hasBoolTrue(in, "Terminate", "terminate") {
					cmd = "terminate"
				} else if raw := firstNonEmptyRawString(in, "Input", "input"); raw != "" {
					if strings.ContainsAny(raw, "\r\n") {
						cmd = "enter"
					} else {
						cmd = "whitespace"
					}
				}
			}
		} else {
			cmd = collectCommands(in, "CommandLine", "Command", "command")
		}
		cwdRaw := agent.Str(in, "Cwd", "cwd")
		cwd, cwdValid := cleanFileURI(cwdRaw)
		if !cwdValid {
			invalidReason = "invalid file URI in " + name + " cwd"
		} else if cmd == "" {
			invalidReason = name + " requires a non-empty command"
		}
		return kind, agent.Canon(map[string]any{
			"command":     cmd,
			"cwd":         cwd,
			"description": agent.Str(in, "toolSummary"),
		}), invalidReason

	case protocol.ToolEdit:
		if pathInvalid {
			invalidReason = "invalid file URI in " + name
		} else if len(allPaths) == 0 {
			invalidReason = name + " requires a target file path"
		}
		m := map[string]any{
			"path": primaryPath,
			"old":  agent.Str(in, "TargetContent", "Target", "old", "old_string"),
			"new":  agent.Str(in, "ReplacementContent", "Replacement", "new", "new_string"),
		}
		if len(allPaths) > 1 {
			m["paths"] = allPaths
		}
		return kind, agent.Canon(m), invalidReason

	case protocol.ToolMultiEdit:
		if pathInvalid {
			invalidReason = "invalid file URI in " + name
		} else if len(allPaths) == 0 {
			invalidReason = name + " requires a target file path"
		}
		var edits []any
		for _, e := range agent.List(in, "ReplacementChunks") {
			if e, ok := e.(map[string]any); ok {
				edits = append(edits, map[string]any{
					"old": agent.Str(e, "TargetContent", "Target", "old"),
					"new": agent.Str(e, "ReplacementContent", "Replacement", "new"),
				})
			}
		}
		m := map[string]any{"path": primaryPath, "edits": edits}
		if len(allPaths) > 1 {
			m["paths"] = allPaths
		}
		return kind, agent.Canon(m), invalidReason

	case protocol.ToolWrite:
		if pathInvalid {
			invalidReason = "invalid file URI in " + name
		} else if len(allPaths) == 0 {
			invalidReason = name + " requires a target file path"
		}
		m := map[string]any{
			"path":    primaryPath,
			"content": agent.Str(in, "CodeContent", "Content", "content", "file_text"),
		}
		if len(allPaths) > 1 {
			m["paths"] = allPaths
		}
		return kind, agent.Canon(m), invalidReason

	case protocol.ToolRead:
		if pathInvalid {
			invalidReason = "invalid file URI in " + name
		} else if len(allPaths) == 0 {
			invalidReason = name + " requires a target file path"
		}
		var offset, limit float64
		if start, ok := in["StartLine"].(float64); ok {
			offset = start
			if end, ok := in["EndLine"].(float64); ok && end >= start {
				limit = end - start + 1
			}
		}
		m := map[string]any{"path": primaryPath, "offset": offset, "limit": limit}
		if len(allPaths) > 1 {
			m["paths"] = allPaths
		}
		return kind, agent.Canon(m), invalidReason

	case protocol.ToolSearch:
		searchPrimary, searchAll, searchInvalid := collectPaths(in, searchPathKeys...)
		if searchInvalid {
			invalidReason = "invalid file URI in " + name
		}
		m := map[string]any{
			"pattern": agent.Str(in, "Query", "Pattern"),
			"path":    searchPrimary,
			"glob":    strings.Join(strs(agent.List(in, "Includes")), ","),
		}
		if len(searchAll) > 1 {
			m["paths"] = searchAll
		}
		return kind, agent.Canon(m), invalidReason

	case protocol.ToolFetch:
		return kind, agent.Canon(map[string]any{"url": agent.Str(in, "Url")}), ""
	case protocol.ToolWebSearch:
		return kind, agent.Canon(map[string]any{"query": agent.Str(in, "query")}), ""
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
		return kind, agent.Canon(map[string]any{"description": agent.Str(in, "toolSummary", "Role"), "prompt": prompt, "agent": role}), ""
	case protocol.ToolQuestion:
		return kind, agent.Question(in, "question", "header"), ""
	case protocol.ToolPlan:
		return kind, agent.Canon(map[string]any{"items": agent.Items(agent.List(in, "steps"), "title", "status")}), ""
	}
	return kind, nil, ""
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
