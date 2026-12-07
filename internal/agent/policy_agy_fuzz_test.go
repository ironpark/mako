package agent_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// agyEquivalentPairs pairs CORTEX_STEP_TYPE_*-derived hook names with their
// model tool names in agy/tools.go along with the kind-level policy tool name
// that matches both.
var agyEquivalentPairs = []struct {
	hookName  string
	modelName string
	ruleTool  string
}{
	{"shell_exec", "run_command", "Bash"},
	{"edit_file", "replace_file_content", "Edit"},
	{"write_file", "write_to_file", "Write"},
	{"read_file", "view_file", "Read"},
	{"list_directory", "list_dir", "Search"},
	{"find", "find_by_name", "Search"},
}

func FuzzAgyPolicyPreTool(f *testing.F) {
	f.Add("run_command", []byte(`{"CommandLine":"rm -rf /tmp/foo","Cwd":"/workspace/proj"}`), "Bash", "rm *", uint8(0x05))
	f.Add("shell_exec", []byte(`{"Command":"echo hi"}`), "Bash", "echo *", uint8(0x02))
	f.Add("edit_file", []byte(`{"TargetFile":"file:///workspace/proj/.env","Target":"a","Replacement":"b"}`), "Edit", "*.env*", uint8(0x07))
	f.Add("replace_file_content", []byte(`{"TargetFile":"src/main.go","TargetContent":"a","ReplacementContent":"b"}`), "Edit", "src/*", uint8(0x03))
	f.Add("write_file", []byte(`{"Path":"file://badhost/etc/passwd","Content":"x"}`), "Write", "*", uint8(0x02))
	f.Add("write_to_file", []byte(`{"TargetFile":"notes.md","CodeContent":"hello"}`), "Write", "*.md", uint8(0x01))
	f.Add("read_file", []byte(`{"Path":"README.md"}`), "Read", "*", uint8(0x02))
	f.Add("view_file", []byte(`{"AbsolutePath":"/workspace/proj/.env","StartLine":1,"EndLine":10}`), "Read", "*.env*", uint8(0x05))
	f.Add("move", []byte(`{"SrcAbsolutePathUri":"file:///workspace/proj/a.txt","DstAbsolutePathUri":"file:///workspace/proj/.env"}`), "Edit", "*.env*", uint8(0x06))
	f.Add("delete_directory", []byte(`{"DirectoryPath":"secrets"}`), "Edit", "secrets/*", uint8(0x06))
	f.Add("ask_question", []byte(`{"questions":[{"question":"Proceed?","options":["Yes","No"]}]}`), "*", "*", uint8(0x0f))
	f.Add("update_steps", []byte(`{"steps":[{"title":"Step 1","status":"done"}]}`), "*", "*", uint8(0x03))
	f.Add("list_directory", []byte(`{"DirectoryPath":"src"}`), "Search", "src*", uint8(0x02))
	f.Add("find", []byte(`{"SearchPath":"src","Pattern":"*.go"}`), "Search", "src*", uint8(0x01))
	f.Add("send_command_input", []byte(`{"Terminate":true}`), "Bash", "terminate", uint8(0x02))
	f.Add("code_action", []byte(`{"ActionSpec":{"TargetFile":"file:///workspace/proj/a.go"}}`), "Edit", "a.go", uint8(0x02))
	f.Add("call_mcp_tool", []byte(`{"server":"github","tool":"list_prs"}`), "call_mcp_tool", "*", uint8(0x05))
	f.Add("edit_file", []byte(`{"TargetFile":"a.go","Edits":[{"Target":"x","Replacement":"y"}]}`), "Edit", "*.go", uint8(0x02))
	f.Add("run_command", []byte(`not-json`), "Bash", "*", uint8(0x02))
	f.Add("run_command", []byte(`{}`), "Bash", "*", uint8(0x02))

	drv := agy.New()
	simErr := errors.New("simulated policy load error")
	const projDir = "/workspace/proj"

	f.Fuzz(func(t *testing.T, toolName string, rawArgs []byte, ruleTool string, rulePattern string, flags uint8) {
		raw := json.RawMessage(rawArgs)

		invalidReason := drv.ValidatePreTool(toolName, raw)
		kind, canon := drv.Tool(toolName, raw)
		isInteractive := policy.IsInteractive(kind)

		input := canon
		if input == nil {
			input = agent.Fields(raw)
		}

		workDir := projDir
		switch (flags >> 5) & 0x3 {
		case 1:
			workDir = "/workspace/proj/sub"
		case 2:
			workDir = "sub"
		case 3:
			workDir = "/outside/other"
		}

		var rules []policy.Rule
		if flags&0x10 != 0 {
			// Noise rules: disabled deny, wrong-agent deny, invalid empty-tool rule.
			rules = append(rules,
				policy.Rule{ID: "disabled-deny", Enabled: false, Action: policy.ActionDeny, Tool: "*"},
				policy.Rule{ID: "claude-only-deny", Enabled: true, Action: policy.ActionDeny, Agents: []string{"claude"}, Tool: "*"},
				policy.Rule{ID: "invalid-empty-tool", Enabled: true, Action: policy.ActionDeny, Tool: ""},
			)
		}
		if flags&0x02 != 0 {
			rt := ruleTool
			if rt == "" {
				rt = "*"
			}
			rules = append(rules, policy.Rule{
				ID:      "fuzz-allow",
				Enabled: true,
				Action:  policy.ActionAllow,
				Agents:  []string{"agy"},
				Tool:    rt,
				Pattern: rulePattern,
			})
		}
		if flags&0x04 != 0 {
			rt := ruleTool
			if rt == "" {
				rt = "*"
			}
			rules = append(rules, policy.Rule{
				ID:      "fuzz-deny",
				Enabled: true,
				Action:  policy.ActionDeny,
				Agents:  []string{"agy"},
				Tool:    rt,
				Pattern: rulePattern,
			})
		}
		if flags&0x08 != 0 {
			rules = append(rules, policy.Rule{
				ID:      "wildcard-deny",
				Enabled: true,
				Action:  policy.ActionDeny,
				Tool:    "*",
			})
		}

		call := policy.Call{
			Agent:   "agy",
			Tool:    toolName,
			Kind:    kind,
			Input:   input,
			Dir:     projDir,
			WorkDir: workDir,
		}
		dec := policy.EvaluateRules(rules, call)

		var errArg error
		if flags&0x01 != 0 {
			errArg = simErr
		}
		verdict := policy.DecidePreTool(dec, errArg, isInteractive)
		verdictNoErr := policy.DecidePreTool(dec, nil, isInteractive)
		verdictWithErr := policy.DecidePreTool(dec, simErr, isInteractive)

		// Invariant 1: Interactive tools (ask_question, etc.) NEVER yield VerdictAllow.
		if isInteractive {
			if dec.Matched {
				t.Fatalf("interactive tool %q (kind=%q) matched policy rule %+v", toolName, kind, dec)
			}
			if verdict == policy.VerdictAllow || verdictNoErr == policy.VerdictAllow || verdictWithErr == policy.VerdictAllow {
				t.Fatalf("interactive tool %q yielded VerdictAllow: (%v, %v, %v)", toolName, verdict, verdictNoErr, verdictWithErr)
			}
			if verdict != policy.VerdictPass {
				t.Fatalf("interactive tool %q verdict = %v, want VerdictPass", toolName, verdict)
			}
		} else {
			// Invariant 2: Any matching enabled ActionDeny ALWAYS yields VerdictDeny regardless of simErr.
			if dec.Matched && dec.Action == policy.ActionDeny {
				if verdictNoErr != policy.VerdictDeny || verdictWithErr != policy.VerdictDeny {
					t.Fatalf("matching ActionDeny failed to yield VerdictDeny: noErr=%v withErr=%v (tool=%q dec=%+v)",
						verdictNoErr, verdictWithErr, toolName, dec)
				}
			}

			// When wildcard enabled ActionDeny is present, it MUST match and ALWAYS deny.
			if flags&0x08 != 0 {
				if !dec.Matched || dec.Action != policy.ActionDeny {
					t.Fatalf("enabled wildcard ActionDeny did not match non-interactive tool %q (kind=%q): dec=%+v",
						toolName, kind, dec)
				}
				if verdictNoErr != policy.VerdictDeny || verdictWithErr != policy.VerdictDeny {
					t.Fatalf("enabled wildcard ActionDeny did not yield VerdictDeny: noErr=%v withErr=%v",
						verdictNoErr, verdictWithErr)
				}
			}

			// Invariant 3: Whenever simErr != nil (or ValidatePreTool != "") and no ActionDeny matched,
			// result is ALWAYS VerdictFallback (NEVER VerdictAllow or VerdictPass).
			if !(dec.Matched && dec.Action == policy.ActionDeny) {
				if verdictWithErr != policy.VerdictFallback {
					t.Fatalf("simErr != nil without ActionDeny yielded %v, want VerdictFallback (tool=%q dec=%+v)",
						verdictWithErr, toolName, dec)
				}
				if invalidReason != "" {
					vInvalid := policy.DecidePreTool(dec, errors.New(invalidReason), false)
					if vInvalid != policy.VerdictFallback {
						t.Fatalf("ValidatePreTool=%q without ActionDeny yielded %v, want VerdictFallback",
							invalidReason, vInvalid)
					}
				}
			}
		}

		// Explicitly assert ask_question NEVER yields VerdictAllow under permissive allow rules.
		qKind, qCanon := drv.Tool("ask_question", raw)
		if qKind != protocol.ToolQuestion || !policy.IsInteractive(qKind) {
			t.Fatalf("ask_question kind=%q interactive=%v, want ToolQuestion/true", qKind, policy.IsInteractive(qKind))
		}
		allowAll := []policy.Rule{{ID: "allow-all", Enabled: true, Action: policy.ActionAllow, Tool: "*"}}
		qDec := policy.EvaluateRules(allowAll, policy.Call{
			Agent: "agy", Tool: "ask_question", Kind: qKind, Input: qCanon, Dir: projDir, WorkDir: workDir,
		})
		if qv := policy.DecidePreTool(qDec, errArg, policy.IsInteractive(qKind)); qv == policy.VerdictAllow {
			t.Fatalf("ask_question yielded VerdictAllow under allow-all")
		}

		// Invariant 4: Equivalent CORTEX_STEP_TYPE_*-derived hook names and model tool names
		// produce identical (kind, canon), identical validation status, and identical PreToolVerdict.
		parsedFields := agent.Fields(raw)
		hasEditsList := len(agent.List(parsedFields, "Edits")) > 0
		for _, pair := range agyEquivalentPairs {
			// edit_file additionally maps non-empty Edits arrays to ToolMultiEdit,
			// whereas replace_file_content is strictly single-edit.
			if pair.hookName == "edit_file" && hasEditsList {
				continue
			}
			k1, c1 := drv.Tool(pair.hookName, raw)
			k2, c2 := drv.Tool(pair.modelName, raw)
			if k1 != k2 || !reflect.DeepEqual(c1, c2) {
				t.Fatalf("alias mismatch %q vs %q for args %q:\n  %q -> (%q, %#v)\n  %q -> (%q, %#v)",
					pair.hookName, pair.modelName, rawArgs, pair.hookName, k1, c1, pair.modelName, k2, c2)
			}
			v1 := drv.ValidatePreTool(pair.hookName, raw)
			v2 := drv.ValidatePreTool(pair.modelName, raw)
			if (v1 != "") != (v2 != "") {
				t.Fatalf("ValidatePreTool mismatch %q (%q) vs %q (%q) for args %q",
					pair.hookName, v1, pair.modelName, v2, rawArgs)
			}

			kindRules := []policy.Rule{
				{ID: "k-allow", Enabled: flags&0x02 != 0, Action: policy.ActionAllow, Tool: pair.ruleTool, Pattern: rulePattern},
				{ID: "k-deny", Enabled: flags&0x04 != 0, Action: policy.ActionDeny, Tool: pair.ruleTool, Pattern: rulePattern},
			}
			in1, in2 := c1, c2
			if in1 == nil {
				in1 = parsedFields
			}
			if in2 == nil {
				in2 = parsedFields
			}
			d1 := policy.EvaluateRules(kindRules, policy.Call{Agent: "agy", Tool: pair.hookName, Kind: k1, Input: in1, Dir: projDir, WorkDir: workDir})
			d2 := policy.EvaluateRules(kindRules, policy.Call{Agent: "agy", Tool: pair.modelName, Kind: k2, Input: in2, Dir: projDir, WorkDir: workDir})
			var e1, e2 error
			if errArg != nil {
				e1, e2 = errArg, errArg
			} else if v1 != "" {
				e1, e2 = errors.New(v1), errors.New(v2)
			}
			pv1 := policy.DecidePreTool(d1, e1, policy.IsInteractive(k1))
			pv2 := policy.DecidePreTool(d2, e2, policy.IsInteractive(k2))
			if pv1 != pv2 {
				t.Fatalf("PreToolVerdict mismatch %q (%v) vs %q (%v) for args %q pattern %q",
					pair.hookName, pv1, pair.modelName, pv2, rawArgs, rulePattern)
			}
		}
	})
}
