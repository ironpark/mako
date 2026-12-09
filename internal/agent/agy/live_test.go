package agy

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestExtractLiveExistingFixtures(t *testing.T) {
	a := New()
	for _, tc := range []struct {
		file       string
		lastLogged string
		want       string
	}{
		{"screen_idle.txt", "", ""},
		{"screen_trust.txt", "", ""},
		{"screen_working.txt", "", ""},
		{"screen_permission.txt", "", ""},
		{"screen_done.txt", "", ""},
		{"screen_interrupted.txt", "", ""},
		{"screen_slash_menu.txt", "", ""},
		// In screen_running_command.txt, agy already rendered the reply after
		// `● Ran (date)` while the spinner/footer are still in working state.
		{"screen_running_command.txt", "", "Thu Nov 19 13:42:33 KST 2026"},
		// Once that reply is recorded in transcript_full.jsonl, it is suppressed.
		{"screen_running_command.txt", "Thu Nov 19 13:42:33 KST 2026", ""},
	} {
		t.Run(tc.file+"_logged="+tc.lastLogged, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			got := a.ExtractLive(string(raw), tc.lastLogged)
			if got != tc.want {
				t.Fatalf("ExtractLive(%s, %q) = %q, want %q", tc.file, tc.lastLogged, got, tc.want)
			}
		})
	}
}

func TestExtractLiveStreamingCases(t *testing.T) {
	a := New()
	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)

	splash := `
      ▄▀▀▄
     ▀▀▀▀▀▀
    ▀▀▀▀▀▀▀▀
   ▄▀▀    ▀▀▄
  ▄▀▀      ▀▀▄

  Antigravity CLI 1.5.14
  user@example.com (Google AI Pro)
  Gemini 4 Hydrogen (Medium)
  /home/user/project
`

	cases := []struct {
		name       string
		screen     string
		lastLogged string
		want       string
	}{
		{
			name: "working_with_streaming_response",
			screen: splash + "\n" + divider + "\n" +
				"> Explain what liveHub does.\n\n" +
				"  liveHub fans out streaming reply blocks to WatchChat subscribers.\n" +
				"⣾  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          accept-edits · Gemini 4 Hydrogen · medium\n",
			want: "liveHub fans out streaming reply blocks to WatchChat subscribers.",
		},
		{
			name: "working_with_spinner_only_and_wrapped_long_prompt",
			screen: splash + "\n" + divider + "\n" +
				"> Please inspect internal/daemon/live.go and explain how the lookOut goroutine\n" +
				"  tracks transcript file growth and notifies followers.\n" +
				"⣾  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          accept-edits · Gemini 4 Hydrogen · medium\n",
			want: "",
		},
		{
			name: "working_with_stacked_custom_statusline_below_footer",
			screen: divider + "\n" +
				"> Hello\n\n" +
				"  Hi there, streaming live!\n" +
				"⠋  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n" +
				"main · 12% ctx · 5h 98%\n",
			want: "Hi there, streaming live!",
		},
		{
			name: "idle_with_stacked_custom_statusline_must_not_emit",
			screen: divider + "\n" +
				"> Hello\n\n" +
				"  Hi there, already done.\n\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"? for shortcuts                        auto · Gemini 4 Hydrogen · medium\n" +
				"main · 12% ctx · 5h 98%\n",
			want: "",
		},
		{
			name: "permission_dialog_with_stacked_statusline_must_not_emit",
			screen: divider + "\n" +
				"> Run tests\n\n" +
				"  I will run the tests now.\n\n" +
				"● Ran (go test ./...) (ctrl+o to expand)\n\n" +
				"Command\n" + rule80 + "\n\n" +
				"Requesting permission for:\n   go test ./...\n\n" +
				"Run this command?\n> 1. Yes, run command\n  2. No, cancel\n\n" +
				"  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command\n" +
				"esc to cancel                          accept-edits · Gemini 4 Hydrogen · medium\n" +
				"main · 15% ctx\n",
			want: "",
		},
		{
			name: "question_dialog_must_not_emit",
			screen: divider + "\n" +
				"> Refactor auth\n\n" +
				"Which approach do you prefer?\n" +
				"> 1. Option A\n" +
				"  2. Option B\n" +
				"  ↑/↓ Navigate · enter Select · esc Skip\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			want: "",
		},
		{
			name: "multi_turn_emits_only_current_turn",
			screen: splash + "\n" + divider + "\n" +
				"> First question\n\n" +
				"  First answer that is already logged.\n\n" +
				divider + "\n" +
				"> Second question\n\n" +
				"  Second answer currently streaming...\n" +
				"⠙  Generating...\n" +
				rule80 + "\n> draft follow-up\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			lastLogged: "First answer that is already logged.",
			want:       "Second answer currently streaming...",
		},
		{
			name: "tool_output_and_box_followed_by_streaming_text",
			screen: divider + "\n" +
				"> Inspect live.go and update it\n\n" +
				"  Let me read live.go first.\n\n" +
				"● Read (internal/daemon/live.go) (ctrl+o to expand)\n" +
				"  ⎿  Read 120 lines (ctrl+o to expand)\n" +
				"     package daemon\n\n" +
				"● Edited (internal/daemon/live.go)\n" +
				"  ╭────────────────────────────────────────╮\n" +
				"  │ - old line                             │\n" +
				"  │ + new line                             │\n" +
				"  ╰────────────────────────────────────────╯\n\n" +
				"  I updated `live.go` to wire screen extraction.\n" +
				"  Next I will run the test suite.\n" +
				"⠹  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          accept-edits · Gemini 4 Hydrogen · medium\n",
			want: "I updated `live.go` to wire screen extraction.\nNext I will run the test suite.",
		},
		{
			name: "pre_tool_text_not_reemitted_while_waiting_after_tool",
			screen: divider + "\n" +
				"> Inspect live.go\n\n" +
				"  Let me read live.go first.\n\n" +
				"● Read (internal/daemon/live.go) (ctrl+o to expand)\n" +
				"  ⎿  Read 120 lines\n" +
				"⠸  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          accept-edits · Gemini 4 Hydrogen · medium\n",
			want: "",
		},
		{
			name: "multi_paragraph_lists_code_fence_and_blockquote",
			screen: divider + "\n" +
				"> Show a Go example with notes\n\n" +
				"  Here is an overview of the design:\n\n" +
				"  - Clean extraction in `agy`\n" +
				"  - Zero-duplicate clearing in `liveHub`\n\n" +
				"  > Note: code blocks keep markers like > and ● verbatim.\n\n" +
				"  ```go\n" +
				"  > not a prompt\n" +
				"  ● not a tool\n" +
				"  func main() {\n" +
				"      println(\"hello\")\n" +
				"  }\n" +
				"  ```\n" +
				"⠼  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			want: strings.Join([]string{
				"Here is an overview of the design:",
				"",
				"- Clean extraction in `agy`",
				"- Zero-duplicate clearing in `liveHub`",
				"",
				"> Note: code blocks keep markers like > and ● verbatim.",
				"",
				"```go",
				"> not a prompt",
				"● not a tool",
				"func main() {",
				"    println(\"hello\")",
				"}",
				"```",
			}, "\n"),
		},
		{
			name: "soft_wrapped_prose_rejoined_and_short_lines_preserved",
			screen: divider + "\n" +
				"> Explain wrapping\n\n" +
				"  The daemon polls the terminal screen buffer whenever a client watches the\n" +
				"  chat stream and extracts only the newly streamed assistant response text\n" +
				"  from the current turn.\n\n" +
				"  Status: OK\n" +
				"  Port: 8080\n" +
				"⠴  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			want: "The daemon polls the terminal screen buffer whenever a client watches the chat stream and extracts only the newly streamed assistant response text from the current turn.\n\nStatus: OK\nPort: 8080",
		},
		{
			name: "last_logged_suppresses_matching_markdown_rendered_text",
			screen: divider + "\n" +
				"> Check date\n\n" +
				"  The command date returned Thu Nov 19 13:42:33 KST 2026.\n" +
				"⠦  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			lastLogged: "The command `date` returned **Thu Nov 19 13:42:33 KST 2026**.",
			want:       "",
		},
		{
			name: "last_logged_suppresses_rendered_headings_and_bullets",
			screen: divider + "\n" +
				"> Summarize changes\n\n" +
				"  Summary\n\n" +
				"  • Fixed liveHub race\n" +
				"  • Added unit tests\n" +
				"⠦  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			lastLogged: "## Summary\n\n- Fixed `liveHub` race\n+ Added **unit tests**",
			want:       "",
		},
		{
			name: "rendered_markdown_table_converted_to_gfm_with_prose",
			screen: divider + "\n" +
				"> Compare options\n\n" +
				"  Here is a summary table:\n\n" +
				"  ┌──────┬───────┐\n" +
				"  │ Mode │ Speed │\n" +
				"  ├──────┼───────┤\n" +
				"  │ Fast │ High  │\n" +
				"  └──────┴───────┘\n" +
				"⠧  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			want: strings.Join([]string{
				"Here is a summary table:",
				"",
				"| Mode | Speed |",
				"| --- | --- |",
				"| Fast | High |",
			}, "\n"),
		},
		{
			name: "splash_only_with_working_footer_must_not_emit",
			screen: splash + "\n" +
				"⣾  Starting...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Hydrogen · medium\n",
			want: "",
		},
		{
			name: "swarm_bar_and_artifact_tip_suppressed_when_no_prose",
			screen: divider + "\n" +
				"> 지금 플러그인에서 쓸수 있는 스토리지는 어떤식이지?\n\n" +
				"● ReadFile(internal/plugin/storage.go)\n" +
				"  ⎿ Read 215 lines\n" +
				"  └ Tip: Press ctrl+r to review pending artifacts.\n" +
				rule80 + "\n" +
				strings.Repeat("─", 56) + "\n" +
				rule80 + "\n" +
				strings.Repeat("─", 56) + " ● Swarm(Plugin scope system (rev 42))\n" +
				"Done · 67 posts · alt+s board · alt+x dismiss\n" +
				"⠧  Thinking...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Neon · high\n",
			want: "",
		},
		{
			name: "streaming_prose_preserved_above_swarm_bar_and_tip",
			screen: divider + "\n" +
				"> 지금 플러그인에서 쓸수 있는 스토리지는 어떤식이지?\n\n" +
				"  현재 플러그인이 쓸 수 있는 스토리지는 4가지입니다.\n" +
				"  └ Tip: Press ctrl+r to review pending artifacts.\n" +
				rule80 + "\n" +
				strings.Repeat("─", 56) + " ● Swarm(Plugin scope system (rev 42))\n" +
				"Done · 67 posts · alt+s board · alt+x dismiss\n" +
				"⠧  Generating...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Neon · high\n",
			want: "현재 플러그인이 쓸 수 있는 스토리지는 4가지입니다.",
		},
		{
			name: "last_logged_suppresses_markdown_links_and_rules_and_tables",
			screen: divider + "\n" +
				"> 커밋해줘\n\n" +
				"  2. Plugin SQLite (ctx.db) 구현\n\n" +
				"  • go.mod에 modernc.org/sqlite 추가 완료\n\n" +
				"  ┌──────┬───────┐\n" +
				"  │ Mode │ Speed │\n" +
				"  ├──────┼───────┤\n" +
				"  │ Fast │ High  │\n" +
				"  └──────┴───────┘\n" +
				"⣾  Thinking...\n" +
				rule80 + "\n>\n" + rule80 + "\n" +
				"esc to cancel                          auto · Gemini 4 Neon · high\n",
			lastLogged: "### 2. Plugin SQLite (`ctx.db`) 구현\n\n- [go.mod](file:///Users/ironpark/Projects/Personal/open-source/mako/go.mod)에 `modernc.org/sqlite` 추가 완료\n\n---\n\n| Mode | Speed |\n| --- | --- |\n| Fast | High |",
			want:       "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := a.ExtractLive(tc.screen, tc.lastLogged)
			if got != tc.want {
				t.Fatalf("ExtractLive() =\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestExtractBaseline(t *testing.T) {
	a := New()
	for _, tc := range []struct {
		file string
		want string
	}{
		{"screen_idle.txt", ""},
		{"screen_trust.txt", ""},
		{"screen_permission.txt", ""},
		{"screen_slash_menu.txt", ""},
		{"screen_interrupted.txt", ""},
		{"screen_done.txt", "Thu Nov 19 13:42:33 KST 2026"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if got := a.ExtractBaseline(string(raw)); got != tc.want {
				t.Fatalf("ExtractBaseline(%s) = %q, want %q", tc.file, got, tc.want)
			}
		})
	}

	// Stacked custom statusLine below idle "? for shortcuts" footer must also be stripped.
	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)
	idleStacked := divider + "\n" +
		"> Hello\n\n" +
		"  Previous completed reply.\n\n" +
		rule80 + "\n> draft next message\n" + rule80 + "\n" +
		"? for shortcuts                        auto · Gemini 4 Neon · medium\n" +
		"main · 12% ctx · 5h 98%\n"
	if got := a.ExtractBaseline(idleStacked); got != "Previous completed reply." {
		t.Fatalf("ExtractBaseline(idleStacked) = %q, want %q", got, "Previous completed reply.")
	}
}

func TestExtractStatus(t *testing.T) {
	a := New()
	for _, tc := range []struct {
		file string
		want string
	}{
		{"screen_idle.txt", ""},
		{"screen_trust.txt", ""},
		{"screen_permission.txt", ""},
		{"screen_done.txt", ""},
		{"screen_interrupted.txt", ""},
		{"screen_slash_menu.txt", ""},
		{"screen_working.txt", "Generating…"},
		{"screen_running_command.txt", "Running command…"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if got := a.ExtractStatus(string(raw)); got != tc.want {
				t.Fatalf("ExtractStatus(%s) = %q, want %q", tc.file, got, tc.want)
			}
		})
	}

	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)
	reading := divider + "\n" +
		"> Check live.go\n\n" +
		"⢸  Reading file...\n" +
		rule80 + "\n>\n" + rule80 + "\n" +
		"esc to cancel                          auto · Gemini 4 Neon · high\n" +
		"main · 12% ctx · 5h 98%\n"
	if got := a.ExtractStatus(reading); got != "Reading file…" {
		t.Fatalf("ExtractStatus(reading) = %q, want %q", got, "Reading file…")
	}
}

func TestExtractSwarmAndAgentActivity(t *testing.T) {
	a := New()
	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)

	// Idle coordinator at ">" with active Swarm and two background Agent rows
	// below the composer box (matching Screenshot 1).
	idleSwarm := divider + "\n" +
		"> 여기에 더해 플러그인에서 i18n 지원\n\n" +
		"● Used PostMessage (Posted #69 to board)\n\n" +
		"  1단계 완료 알림이 오면 바로 2단계 병렬 작업으로 넘어가겠습니다.\n\n" +
		rule80 + "\n> \n" + rule80 + "\n" +
		"● Swarm(Plugin UI rich components & OKF upg...)  coordinator: @u... · 69 posts · alt+s board · alt+x dismiss\n" +
		"● Agent(worker: Swarm Worker (ui-schema))  For split elements, the code now enforces exactly ... · 6m44s\n" +
		"● Agent(worker: Swarm Worker (monitor))  Working · 27h53m4s\n"

	wantActivity := strings.Join([]string{
		"Swarm(Plugin UI rich components & OKF upg...) · coordinator: @u... · 69 posts",
		"Agent(worker: Swarm Worker (ui-schema)) · For split elements, the code now enforces exactly ... · 6m44s",
		"Agent(worker: Swarm Worker (monitor)) · Working · 27h53m4s",
	}, "\n")

	if got := a.ExtractActivity(idleSwarm); got != wantActivity {
		t.Fatalf("ExtractActivity(idleSwarm) =\n%q\nwant:\n%q", got, wantActivity)
	}
	if got := a.ExtractStatus(idleSwarm); got != wantActivity {
		t.Fatalf("ExtractStatus(idleSwarm) =\n%q\nwant:\n%q", got, wantActivity)
	}
	if strings.Contains(wantActivity, "alt+s") || strings.Contains(wantActivity, "alt+x") {
		t.Fatalf("shortcut chrome leaked: %q", wantActivity)
	}
	// ExtractLive must not emit idle screen text or Swarm/Agent chrome.
	if got := a.ExtractLive(idleSwarm, ""); got != "" {
		t.Fatalf("ExtractLive(idleSwarm) = %q, want empty", got)
	}
	// ExtractBaseline strips Swarm/Agent rows and composer box cleanly.
	if got := a.ExtractBaseline(idleSwarm); got != "1단계 완료 알림이 오면 바로 2단계 병렬 작업으로 넘어가겠습니다." {
		t.Fatalf("ExtractBaseline(idleSwarm) = %q", got)
	}

	// Working coordinator with BOTH braille spinner and active Swarm/Agent rows.
	workingSwarm := divider + "\n" +
		"> Check workers\n\n" +
		"  Streaming coordinator prose.\n" +
		"⠧  Thinking...\n" +
		rule80 + "\n>\n" + rule80 + "\n" +
		"esc to cancel                          auto · Gemini 4 Neon · high\n" +
		"● Swarm(Plugin UI)  coordinator: active · 12 posts · alt+s board · alt+x dismiss\n" +
		"● Agent(worker: Swarm Worker (ui-schema))  Working · 1m05s\n"

	wantWorkingAct := "Swarm(Plugin UI) · coordinator: active · 12 posts\nAgent(worker: Swarm Worker (ui-schema)) · Working · 1m05s"
	if got := a.ExtractActivity(workingSwarm); got != wantWorkingAct {
		t.Fatalf("ExtractActivity(workingSwarm) = %q, want %q", got, wantWorkingAct)
	}
	if got := a.ExtractStatus(workingSwarm); got != "Thinking…\n"+wantWorkingAct {
		t.Fatalf("ExtractStatus(workingSwarm) = %q, want %q", got, "Thinking…\n"+wantWorkingAct)
	}
	if got := a.ExtractLive(workingSwarm, ""); got != "Streaming coordinator prose." {
		t.Fatalf("ExtractLive(workingSwarm) = %q, want prose only", got)
	}

	// Finished Swarm ("Done · 67 posts · alt+s board · alt+x dismiss") must not
	// report active work when idle or add to working spinner status.
	doneSwarm := divider + "\n" +
		"> Summary\n\n" +
		"  All done.\n" +
		strings.Repeat("─", 56) + " ● Swarm(Plugin scope system (rev 42))\n" +
		"Done · 67 posts · alt+s board · alt+x dismiss\n" +
		rule80 + "\n>\n" + rule80 + "\n" +
		"? for shortcuts                        auto · Gemini 4 Neon · high\n"
	if got := a.ExtractActivity(doneSwarm); got != "" {
		t.Fatalf("ExtractActivity(doneSwarm) = %q, want empty", got)
	}
	if got := a.ExtractStatus(doneSwarm); got != "" {
		t.Fatalf("ExtractStatus(doneSwarm) = %q, want empty", got)
	}

	// Historical "● Agent(...)" in the conversation body above prose must NOT
	// be mistaken for active bottom chrome.
	bodyAgent := divider + "\n" +
		"> Ask helper\n\n" +
		"● Agent(research: Explorer)\n" +
		"  ⎿ Done\n\n" +
		"  Final answer from assistant.\n\n" +
		rule80 + "\n>\n" + rule80 + "\n" +
		"? for shortcuts                        auto · Gemini 4 Neon · high\n"
	if got := a.ExtractActivity(bodyAgent); got != "" {
		t.Fatalf("ExtractActivity(bodyAgent) = %q, want empty", got)
	}

	// Permission dialog suppresses Swarm/Agent activity.
	permWithSwarm := divider + "\n" +
		"> Run\n\n" +
		"Requesting permission for:\n   go test ./...\n> 1. Yes\n  2. No\n" +
		"  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command\n" +
		"● Swarm(Plugin UI)  coordinator: active · 12 posts · alt+s board · alt+x dismiss\n"
	if got := a.ExtractActivity(permWithSwarm); got != "" {
		t.Fatalf("ExtractActivity(permWithSwarm) = %q, want empty", got)
	}
}

func TestExtractLiveNestedUnicodeBulletsTokenJoinsAndHTMLPlaceholders(t *testing.T) {
	a := New()
	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)

	// Reproduces agy's rendered PTY screen for nested bullet lists containing
	// Korean text, hard-wrapped file paths, dotted filenames, CLI flags, routes,
	// and backtick-stripped angle-bracket placeholders (<hash>, <id>, <task-notification>).
	screen := divider + "\n" +
		"> docs 작성해줘\n\n" +
		"  작성된 문서\n\n" +
		"  • **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/agy/README.m\n" +
		"    d** — Antigravity CLI (agy) 통합 상세\n" +
		"    • mako-bridge 사이드카(sidecar.json + config.json 자동 등록, agent-cli.\n" +
		"      sock 스트림) → agentapi send-message → PTY 3단계 메시지 전달\n" +
		"    • 전역 hooks.json(mako-<hash>) 병합과 SubAgentHooks.IsSubAgent 3중 방어\n" +
		"    • ScreenLive PTY 추출, brain/<id> 트랜스크립트 스캔, mcp_config.\n" +
		"      json 환경변수 자격증명 분리\n" +
		"  • **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/codex/README\n" +
		"    .md** — Codex CLI (codex) 통합 상세\n" +
		"    • codex app-\n" +
		"      server + codex --remote 브리지, mako-msg /\n" +
		"      mako-plugin CLI 지원\n" +
		"  • **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/claude/READM\n" +
		"    E.md** — Claude Code (claude) 통합 상세\n" +
		"    • 내장 mako-live Mod(embed.FS 추출, --\n" +
		"      plugin-dir, MAKO_LIVE_SOCKET, /\n" +
		"      live 60ms 배치 스트리밍)\n" +
		"    ◦ BackgroundTasks(Bash background / <task-notification>)\n" +
		"  • **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/other/README\n" +
		"    .md** — pi, omp, omo, opencode 통합 상세\n" +
		"    • pi.\n" +
		"      registerMcpServer stdio MCP 확장\n" +
		"⣾  Generating...\n" +
		rule80 + "\n>\n" + rule80 + "\n" +
		"esc to cancel                          auto · Gemini 4 Neon · high\n"

	got := a.ExtractLive(screen, "")
	want := strings.Join([]string{
		"작성된 문서",
		"",
		"- **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/agy/README.md** — Antigravity CLI (agy) 통합 상세",
		"  - mako-bridge 사이드카(sidecar.json + config.json 자동 등록, agent-cli.sock 스트림) → agentapi send-message → PTY 3단계 메시지 전달",
		"  - 전역 hooks.json(mako-\\<hash>) 병합과 SubAgentHooks.IsSubAgent 3중 방어",
		"  - ScreenLive PTY 추출, brain/\\<id> 트랜스크립트 스캔, mcp_config.json 환경변수 자격증명 분리",
		"- **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/codex/README.md** — Codex CLI (codex) 통합 상세",
		"  - codex app-server + codex --remote 브리지, mako-msg / mako-plugin CLI 지원",
		"- **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/claude/README.md** — Claude Code (claude) 통합 상세",
		"  - 내장 mako-live Mod(embed.FS 추출, --plugin-dir, MAKO_LIVE_SOCKET, /live 60ms 배치 스트리밍)",
		"  - BackgroundTasks(Bash background / \\<task-notification>)",
		"- **/Users/ironpark/Projects/Personal/open-source/mako/docs/agents/other/README.md** — pi, omp, omo, opencode 통합 상세",
		"  - pi.registerMcpServer stdio MCP 확장",
	}, "\n")
	if got != want {
		t.Fatalf("ExtractLive() mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
	}

	// Once transcript_full.jsonl records the completed markdown (with file://
	// links and backtick-wrapped placeholders), matchesLogged must suppress it.
	logged := strings.Join([]string{
		"### 작성된 문서",
		"",
		"- **[docs/agents/agy/README.md](file:///Users/ironpark/Projects/Personal/open-source/mako/docs/agents/agy/README.md)** — Antigravity CLI (`agy`) 통합 상세",
		"  - `mako-bridge` 사이드카(`sidecar.json` + `config.json` 자동 등록, `agent-cli.sock` 스트림) → `agentapi send-message` → PTY 3단계 메시지 전달",
		"  - 전역 `hooks.json`(`mako-<hash>`) 병합과 `SubAgentHooks.IsSubAgent` 3중 방어",
		"  - `ScreenLive` PTY 추출, `brain/<id>` 트랜스크립트 스캔, `mcp_config.json` 환경변수 자격증명 분리",
		"- **[docs/agents/codex/README.md](file:///Users/ironpark/Projects/Personal/open-source/mako/docs/agents/codex/README.md)** — Codex CLI (`codex`) 통합 상세",
		"  - `codex app-server` + `codex --remote` 브리지, `mako-msg` / `mako-plugin` CLI 지원",
		"- **[docs/agents/claude/README.md](file:///Users/ironpark/Projects/Personal/open-source/mako/docs/agents/claude/README.md)** — Claude Code (`claude`) 통합 상세",
		"  - 내장 `mako-live` Mod(`embed.FS` 추출, `--plugin-dir`, `MAKO_LIVE_SOCKET`, `/live` 60ms 배치 스트리밍)",
		"  - `BackgroundTasks`(`Bash` background / `<task-notification>`)",
		"- **[docs/agents/other/README.md](file:///Users/ironpark/Projects/Personal/open-source/mako/docs/agents/other/README.md)** — `pi`, `omp`, `omo`, `opencode` 통합 상세",
		"  - `pi.registerMcpServer` stdio MCP 확장",
	}, "\n")
	if suppressed := a.ExtractLive(screen, logged); suppressed != "" {
		t.Fatalf("ExtractLive(screen, logged) = %q, want empty (suppressed)", suppressed)
	}
}

func TestExtractLiveKoreanWideWrapAndCodeFencePreservation(t *testing.T) {
	a := New()
	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)

	// Korean characters are 2 display columns wide: 35 Korean chars = 70 cols on an
	// 80-col screen, which must rejoin across wrapped lines while preserving
	// sentence-ending spaces and untouched fenced code blocks.
	screen := divider + "\n" +
		"> 설명해줘\n\n" +
		"  공통 인터페이스 설계 문서와 에이전트별 통합 문서를 실제 드라이버 코드와 데몬\n" +
		"  파이프라인을 기준으로 정리했습니다. 다음 단계로 검증을 진행합니다.\n\n" +
		"  ```html\n" +
		"  <task-notification>keep verbatim</task-notification>\n" +
		"  ```\n" +
		"  • Indented code `<id>` stays intact, bare <hash> is escaped.\n" +
		"⠙  Generating...\n" +
		rule80 + "\n>\n" + rule80 + "\n" +
		"esc to cancel                          auto · Gemini 4 Neon · high\n"

	got := a.ExtractLive(screen, "")
	want := strings.Join([]string{
		"공통 인터페이스 설계 문서와 에이전트별 통합 문서를 실제 드라이버 코드와 데몬 파이프라인을 기준으로 정리했습니다. 다음 단계로 검증을 진행합니다.",
		"",
		"```html",
		"<task-notification>keep verbatim</task-notification>",
		"```",
		"- Indented code `<id>` stays intact, bare \\<hash> is escaped.",
	}, "\n")
	if got != want {
		t.Fatalf("ExtractLive() =\n%q\nwant:\n%q", got, want)
	}
}

func TestJoinSeparatorKeepsNormalSentenceSpaces(t *testing.T) {
	if sep := joinSeparator("  The command finished.", "  Next step runs tests.", 78); sep != " " {
		t.Fatalf("sentence break sep = %q, want space", sep)
	}
	if sep := joinSeparator("  설명을 완료했습니다.", "  다음 단계로 이동합니다.", 78); sep != " " {
		t.Fatalf("korean sentence break sep = %q, want space", sep)
	}
	if sep := joinSeparator("  Check docs/agents/README.md", "  explains the design.", 78); sep != " " {
		t.Fatalf("complete path followed by word sep = %q, want space", sep)
	}
	if sep := joinSeparator("  Use mako-msg /", "  mako-plugin CLI", 78); sep != " " {
		t.Fatalf("binary slash separator sep = %q, want space", sep)
	}
	if sep := joinSeparator("  Check SubAgentHooks.", "  IsSubAgent(parent, child)", 78); sep != "" {
		t.Fatalf("qualified CamelCase symbol sep = %q, want empty", sep)
	}
}

func TestExtractLiveBoxTableConversions(t *testing.T) {
	a := New()
	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)

	t.Run("multiline_cells_with_row_dividers_and_placeholders", func(t *testing.T) {
		screen := divider + "\n" +
			"> 표로 정리해줘\n\n" +
			"  비교 요약:\n" +
			"  ┌─────────────┬────────────────────────────┐\n" +
			"  │ 항목        │ 설명                       │\n" +
			"  ├─────────────┼────────────────────────────┤\n" +
			"  │ hooks.json  │ mako-<hash> 키로           │\n" +
			"  │             │ agent-cli.                 │\n" +
			"  │             │ sock에 연결                │\n" +
			"  ├─────────────┼────────────────────────────┤\n" +
			"  │ ScreenLive  │ brain/<id> 로그와          │\n" +
			"  │             │ 비교 (a | b)               │\n" +
			"  └─────────────┴────────────────────────────┘\n" +
			"  후속 설명 문장입니다.\n" +
			"⣾  Generating...\n" +
			rule80 + "\n>\n" + rule80 + "\n" +
			"esc to cancel                          auto · Gemini 4 Neon · high\n"

		got := a.ExtractLive(screen, "")
		want := strings.Join([]string{
			"비교 요약:",
			"",
			"| 항목 | 설명 |",
			"| --- | --- |",
			"| hooks.json | mako-\\<hash> 키로 agent-cli.sock에 연결 |",
			"| ScreenLive | brain/\\<id> 로그와 비교 (a \\| b) |",
			"",
			"후속 설명 문장입니다.",
		}, "\n")
		if got != want {
			t.Fatalf("ExtractLive() =\n%s\n\nwant:\n%s", got, want)
		}

		// Completed markdown with <br> in cells and backticks must suppress cleanly.
		logged := "비교 요약:\n\n| 항목 | 설명 |\n| --- | --- |\n| `hooks.json` | `mako-<hash>` 키로<br>`agent-cli.sock`에 연결 |\n| `ScreenLive` | `brain/<id>` 로그와 비교 (a | b) |\n\n후속 설명 문장입니다."
		if suppressed := a.ExtractLive(screen, logged); suppressed != "" {
			t.Fatalf("expected logged table with <br> to suppress, got %q", suppressed)
		}
	})

	t.Run("compact_table_without_body_dividers_and_rounded_streaming_table", func(t *testing.T) {
		screen := divider + "\n" +
			"> Compare\n\n" +
			"  ╭──────┬─────────────╮\n" +
			"  │ Key  │ Description │\n" +
			"  ├──────┼─────────────┤\n" +
			"  │ Fast │ Low latency │\n" +
			"  │      │ mode        │\n" +
			"  │ Safe │ Full checks │\n" +
			"⠙  Generating...\n" +
			rule80 + "\n>\n" + rule80 + "\n" +
			"esc to cancel                          auto · Gemini 4 Neon · high\n"

		got := a.ExtractLive(screen, "")
		want := strings.Join([]string{
			"| Key | Description |",
			"| --- | --- |",
			"| Fast | Low latency mode |",
			"| Safe | Full checks |",
		}, "\n")
		if got != want {
			t.Fatalf("ExtractLive(streaming table) =\n%s\n\nwant:\n%s", got, want)
		}
	})
}

func TestExtractTurn(t *testing.T) {
	a := New()
	rule80 := strings.Repeat("─", 80)
	divider := strings.Repeat("─", 60)

	screen := divider + "\n" +
		"> First prompt\n\n" +
		"  First reply.\n\n" +
		divider + "\n" +
		"> 두 번째 질문\n\n" +
		"  두 번째 응답.\n\n" +
		rule80 + "\n> draft text\n" + rule80 + "\n" +
		"? for shortcuts                        auto · Gemini 4 Neon · high\n"

	turns, prompt := a.ExtractTurn(screen)
	if turns != 2 || prompt != "두 번째 질문" {
		t.Fatalf("ExtractTurn() = (%d, %q), want (2, %q)", turns, prompt, "두 번째 질문")
	}
}

func TestExtractLiveBelowComposerDocksAndRealChrome(t *testing.T) {
	a := New()
	rule90 := strings.Repeat("─", 90)
	divider := strings.Repeat("─", 60)

	t.Run("background_task_dock_and_overflow_never_leak", func(t *testing.T) {
		screen := divider + "\n" +
			"> Run the full test suite\n\n" +
			"▸ Thought for 10s, 384 tokens\n" +
			"  Internal reasoning preview that must never leak...\n\n" +
			"● Ran 1 command (go test -race ./...)\n" +
			"… 13 more actions (8 reads, 4 commands, 1 tool: 1 failed) …\n\n" +
			"  테스트가 백그라운드에서 실행 중입니다.\n" +
			"⣟  1/3 steps · Running command... 10s\n" +
			"  ⎿  ✓ Inspect package layout\n" +
			"     ● Run race detector suite\n" +
			"     ○ Summarize results\n" +
			rule90 + "\n>\n" + rule90 + "\n" +
			"  ● [06:08:51] go test -race ./internal/daemon/... ./internal/session/...   running\n" +
			"  ↓ 1 more\n" +
			rule90 + "\n" +
			"  Tip: Use /tasks to view running background tasks.\n" +
			"  To disable tips, toggle Show Tips in /settings.\n" +
			"esc to cancel                     auto · Gemini 4 Neon · xhigh · 1 task(s) · /tasks\n"

		if got := a.ExtractLive(screen, ""); got != "테스트가 백그라운드에서 실행 중입니다." {
			t.Fatalf("ExtractLive() = %q, want only assistant prose", got)
		}
		if got := a.ExtractActivity(screen); got != "Task(go test -race ./internal/daemon/... ./internal/session/...) · running · 06:08:51" {
			t.Fatalf("ExtractActivity() = %q", got)
		}
		wantStatus := "1/3 steps · Running command... 10s\nTask(go test -race ./internal/daemon/... ./internal/session/...) · running · 06:08:51"
		if got := a.ExtractStatus(screen); got != wantStatus {
			t.Fatalf("ExtractStatus() = %q, want %q", got, wantStatus)
		}
	})

	t.Run("thought_header_followed_by_blank_keeps_prose_and_expanded_thought_is_skipped", func(t *testing.T) {
		screen := divider + "\n" +
			"> Explain server startup\n\n" +
			"│ ▾ Thought for 4s, 170 tokens (ctrl+o to collapse)\n" +
			"│   Checking Taskfile.yml and run_server.sh.\n\n" +
			"─── Conversation compacted ───\n\n" +
			"▸ Thought for 7s, 540 tokens\n\n" +
			"  서버는 호스트에서 직접 실행합니다.\n" +
			"⣾  Generating...\n" +
			rule90 + "\n>\n" + rule90 + "\n" +
			"esc to cancel                                              auto · Gemini 4 Neon · xhigh\n"

		if got := a.ExtractLive(screen, ""); got != "서버는 호스트에서 직접 실행합니다." {
			t.Fatalf("ExtractLive() = %q", got)
		}
	})

	t.Run("borderless_unicode_table_converts_to_gfm", func(t *testing.T) {
		screen := divider + "\n" +
			"> Taskfile 정리 초안 보여줘\n\n" +
			"  정리 방향 초안:\n\n" +
			"   그룹       │ 제안 태스크                        │ 설명\n" +
			"  ────────────┼────────────────────────────────────┼──────────────────────────────────\n" +
			"   Docker     │ docker:up, docker:build,           │ 기본 compose.yaml +\n" +
			"              │ docker:deploy, docker:down,        │ compose.tailscale.yaml 기준\n" +
			"              │ docker:logs, docker:format         │\n" +
			"   로컬 서버  │ server, server:dev                 │ 디버그 / HMR 모드\n\n" +
			"  계속 진행할까요?\n" +
			"⠙  Generating...\n" +
			rule90 + "\n>\n" + rule90 + "\n" +
			"esc to cancel                                              auto · Gemini 4 Neon · xhigh\n"

		got := a.ExtractLive(screen, "")
		want := strings.Join([]string{
			"정리 방향 초안:",
			"",
			"| 그룹 | 제안 태스크 | 설명 |",
			"| --- | --- | --- |",
			"| Docker | docker:up, docker:build, docker:deploy, docker:down, docker:logs, docker:format | 기본 compose.yaml + compose.tailscale.yaml 기준 |",
			"| 로컬 서버 | server, server:dev | 디버그 / HMR 모드 |",
			"",
			"계속 진행할까요?",
		}, "\n")
		if got != want {
			t.Fatalf("ExtractLive(borderless table) =\n%s\n\nwant:\n%s", got, want)
		}
	})

	t.Run("overlays_never_leak_into_live_baseline_turn_or_status", func(t *testing.T) {
		skills := "Skills\n10 skills\n\n> mako\n  Work with Mako workspaces\n\nKeyboard: ↑/↓ Navigate  enter View  esc Cancel\nesc to cancel   auto · Gemini 4 Neon · xhigh\n"
		if got := a.ExtractLive(skills, ""); got != "" {
			t.Fatalf("ExtractLive(skills) = %q, want empty", got)
		}
		if got := a.ExtractBaseline(skills); got != "" {
			t.Fatalf("ExtractBaseline(skills) = %q, want empty", got)
		}
		if turns, prompt := a.ExtractTurn(skills); turns != 0 || prompt != "" {
			t.Fatalf("ExtractTurn(skills) = (%d, %q), want (0, empty)", turns, prompt)
		}
		if got := a.ExtractStatus(skills); got != "" {
			t.Fatalf("ExtractStatus(skills) = %q, want empty", got)
		}
	})

	t.Run("partial_redraw_below_composer_swarm_dock_never_leaks", func(t *testing.T) {
		screen := divider + "\n" +
			"> /swarm 아래 한계점 개선.\n\n" +
			"  진행 상황이 올라오면 바로 알려드리겠습니다.\n" +
			"○ Used 14 tools (ReadBoard ×6)\n" +
			"○ Using Swarm (ctrl+o to expand)\n" +
			"⣻  Working...\n" +
			rule90 + "\n>\n" + rule90 + "\n" +
			"  ● Swarm(Improve svgx)  verifier: done · 32 posts · alt+s board\n" +
			"                                fuzzer))  Working · 39m44s\n" +
			"                                binary-v3))  Working · 39m45s\n" +
			"  ● Agent(worker: Swarm Worker (css-anim))  Working · 39m47s\n" +
			"  ↓ 1 more\n" +
			rule90 + "\n" +
			"esc to cancel                          auto · Gemini 4 Neon · xhigh · 5 subagent(s)\n"
		if got := a.ExtractLive(screen, ""); got != "" {
			t.Fatalf("ExtractLive(partial swarm dock) = %q, want empty", got)
		}
	})

	t.Run("concatenated_spinner_redraw_is_deduplicated", func(t *testing.T) {
		screen := divider + "\n> fix\n" +
			"⠋  1/3 steps · Constants already exist...⠙  1/3 steps · Editing files... 1m 56s\n" +
			rule90 + "\n>\n" + rule90 + "\n" +
			"esc to cancel                                              auto · Gemini 4 Neon · xhigh\n"
		if got := a.ExtractStatus(screen); got != "1/3 steps · Editing files... 1m 56s" {
			t.Fatalf("ExtractStatus(concatenated spinner) = %q", got)
		}
	})
}

// agy echoes a prompt's further lines hanging-indented by two columns, as
// a reply's prose is, and renders a reply's blockquotes as glamour does:
// "│ " inside the document margin. The screens below are taken from agy
// 1.5 PTY recordings.
func TestExtractLiveAgyPromptEchoAndReplyQuotes(t *testing.T) {
	a := New()
	rule := strings.Repeat("─", 90)
	divider := strings.Repeat("─", 60)
	working := "⣽  Working...\n" + rule + "\n>\n" + rule + "\n" +
		"esc to cancel                                                 auto · Gemini 4 Neon · xhigh\n"
	idle := rule + "\n>\n" + rule + "\n" +
		"? for shortcuts                                               auto · Gemini 4 Neon · xhigh\n"
	finished := divider + "\n" +
		"> 테스트 결과 정리\n\n" +
		"● Ran (go test ./...) (ctrl+o to expand)\n\n" +
		"  최종 독립 검증 결과 (5afd413)\n\n" +
		"  ✓ gofmt -l . — PASS\n" +
		"  ✗ buf lint — FAIL\n" +
		"  ● go vet — PASS\n\n" +
		"  │ 참고: 실행 중인 mako-gui 앱은 이전 바이너리입니다.\n" +
		"  │\n" +
		"  │ │ 다시 빌드한 뒤 새 세션을 여세요.\n" +
		idle

	for _, tc := range []struct {
		name       string
		screen     string
		wantLive   string
		wantTurns  int
		wantPrompt string
	}{
		{
			name: "multi_line_prompt_while_working_leaks_nothing",
			screen: divider + "\n" +
				"> 지금 열려있는 PR 들 병렬로 리뷰.\n" +
				"  병합 가능한 경우 병합, 아닌경우 리뷰 코멘트 작성\n" +
				working,
			wantTurns:  1,
			wantPrompt: "지금 열려있는 PR 들 병렬로 리뷰. 병합 가능한 경우 병합, 아닌경우 리뷰 코멘트 작성",
		},
		{
			name: "multi_line_list_prompt_then_reply",
			screen: divider + "\n" +
				"> 0. 명령옵션은 어차피 고정임으로 제거.\n" +
				"  1. 에이전트 프로필 설정에, 각 분리된 각 프로필별 카드 UI 로 변경\n" +
				"  2. 모델, 추론, 권한 을 일렬로 (권한에 YOLO 포함)\n\n" +
				"  프로필 설정을 카드 UI로 정리하겠습니다.\n" +
				working,
			wantLive:   "프로필 설정을 카드 UI로 정리하겠습니다.",
			wantTurns:  1,
			wantPrompt: "0. 명령옵션은 어차피 고정임으로 제거. 1. 에이전트 프로필 설정에, 각 분리된 각 프로필별 카드 UI 로 변경 2. 모델, 추론, 권한 을 일렬로 (권한에 YOLO 포함)",
		},
		{
			name: "reply_quote_after_tool_step_is_kept",
			screen: divider + "\n" +
				"> 15 PR 에 로드맵 등은 추후 재 논의로 적고 close\n\n" +
				"○ Thought for 10.0s (Request directs closing pull request fifteen with a note deferri...)\n" +
				"● Ran (gh pr close 15 --comment \"Closing this PR for now — thank...) (ctrl+o to expand)\n\n" +
				"  │ 현재 남아 있는 오픈 PR: #24, #25, #26, #27, #28, #40, #42, #43,\n" +
				"  │ #44, #45. 필요하시면 이어서 리뷰하거나 정리하겠습니다.\n" +
				working,
			wantLive: "> 현재 남아 있는 오픈 PR: #24, #25, #26, #27, #28, #40, #42, #43,\n" +
				"> #44, #45. 필요하시면 이어서 리뷰하거나 정리하겠습니다.",
			wantTurns:  1,
			wantPrompt: "15 PR 에 로드맵 등은 추후 재 논의로 적고 close",
		},
		{
			name: "reply_quote_right_under_a_tool_step_is_kept",
			screen: divider + "\n" +
				"> close 15\n\n" +
				"● Ran (gh pr close 15) (ctrl+o to expand)\n" +
				"  │ 닫았습니다.\n" +
				working,
			wantLive:   "> 닫았습니다.",
			wantTurns:  1,
			wantPrompt: "close 15",
		},
		{
			name: "reply_quote_holding_bars_after_a_tool_step_is_kept",
			screen: divider + "\n" +
				"> how do I draw a separator?\n\n" +
				"● Ran (cat table.txt) (ctrl+o to expand)\n" +
				"  ⎿  ok\n\n" +
				"  │ Use │ for a vertical separator,\n" +
				"  │ and ┃ for a heavy one.\n" +
				working,
			wantLive:   "> Use │ for a vertical separator,\n> and ┃ for a heavy one.",
			wantTurns:  1,
			wantPrompt: "how do I draw a separator?",
		},
		{
			name: "reply_quote_right_under_a_tool_detail_is_kept",
			screen: divider + "\n" +
				"> run it\n\n" +
				"● Ran (go test ./...) (ctrl+o to expand)\n" +
				"  ⎿  ok\n" +
				"  │ hello\n" +
				working,
			wantLive:   "> hello",
			wantTurns:  1,
			wantPrompt: "run it",
		},
		{
			name: "reply_quote_ending_in_a_bar_after_a_tool_step_is_kept",
			screen: divider + "\n" +
				"> how do I end a row?\n\n" +
				"● Ran (cat table.txt) (ctrl+o to expand)\n" +
				"  ⎿  ok\n\n" +
				"  │ End it with │\n" +
				working,
			wantLive:   "> End it with │",
			wantTurns:  1,
			wantPrompt: "how do I end a row?",
		},
		{
			name: "reply_quote_right_under_a_tool_box_is_kept",
			screen: divider + "\n" +
				"> edit it\n\n" +
				"● Edit (main.go) (ctrl+o to expand)\n" +
				"  ╭──────────────╮\n" +
				"  │ - old line   │\n" +
				"  │ + new line   │\n" +
				"  ╰──────────────╯\n" +
				"  │ Edited.\n" +
				working,
			wantLive:   "> Edited.",
			wantTurns:  1,
			wantPrompt: "edit it",
		},
		{
			name: "reply_table_after_a_tool_step_is_kept",
			screen: divider + "\n" +
				"> compare them\n\n" +
				"● Ran (ls) (ctrl+o to expand)\n" +
				"  ⎿  ok\n\n" +
				"  ┌──────┬──────┐\n" +
				"  │ a    │ b    │\n" +
				"  ├──────┼──────┤\n" +
				"  │ 1    │ 2    │\n" +
				"  └──────┴──────┘\n" +
				working,
			wantLive:   "| a | b |\n| --- | --- |\n| 1 | 2 |",
			wantTurns:  1,
			wantPrompt: "compare them",
		},
		{
			name: "prompt_line_reading_like_a_tip_stays_in_the_prompt",
			screen: divider + "\n" +
				"> 문서에 팁 추가\n" +
				"  Tip: Use /tasks to view running background tasks.\n\n" +
				"  추가했습니다.\n" +
				working,
			wantLive:   "추가했습니다.",
			wantTurns:  1,
			wantPrompt: "문서에 팁 추가 Tip: Use /tasks to view running background tasks.",
		},
		{
			name:       "finished_reply_is_not_live",
			screen:     finished,
			wantTurns:  1,
			wantPrompt: "테스트 결과 정리",
		},
		{
			name: "unbalanced_fence_in_prompt_does_not_hide_later_turns",
			screen: divider + "\n" +
				"> 이 코드 고쳐줘\n" +
				"  ```go\n" +
				"  func main() {\n\n" +
				"  고쳤습니다.\n\n" +
				divider + "\n" +
				"> 커밋해줘\n\n" +
				"  커밋했습니다.\n" +
				working,
			wantLive:   "커밋했습니다.",
			wantTurns:  2,
			wantPrompt: "커밋해줘",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.ExtractLive(tc.screen, ""); got != tc.wantLive {
				t.Errorf("ExtractLive() =\n%q\nwant:\n%q", got, tc.wantLive)
			}
			if turns, prompt := a.ExtractTurn(tc.screen); turns != tc.wantTurns || prompt != tc.wantPrompt {
				t.Errorf("ExtractTurn() = (%d, %q), want (%d, %q)", turns, prompt, tc.wantTurns, tc.wantPrompt)
			}
		})
	}

	// The finished reply's glyph bullets inside the margin are prose, its
	// quotes come back as Markdown, and the transcript's Markdown suppresses
	// what was read.
	want := strings.Join([]string{
		"최종 독립 검증 결과 (5afd413)",
		"",
		"✓ gofmt -l . — PASS",
		"✗ buf lint — FAIL",
		"● go vet — PASS",
		"",
		"> 참고: 실행 중인 mako-gui 앱은 이전 바이너리입니다.",
		">",
		"> > 다시 빌드한 뒤 새 세션을 여세요.",
	}, "\n")
	if got := a.ExtractBaseline(finished); got != want {
		t.Fatalf("ExtractBaseline() =\n%s\n\nwant:\n%s", got, want)
	}
	logged := "최종 독립 검증 결과 (`5afd413`)\n\n✓ `gofmt -l .` — PASS\n✗ `buf lint` — FAIL\n● `go vet` — PASS\n\n" +
		"> 참고: 실행 중인 `mako-gui` 앱은 이전 바이너리입니다.\n>\n> > 다시 빌드한 뒤 새 세션을 여세요."
	if !matchesLogged(want, logged) {
		t.Fatal("the transcript's Markdown does not suppress the extracted reply")
	}

	// A box's rows are between its borders, a table's in a block with its
	// rule, and agy's own frames start at column 0; bars in a quote's text,
	// a last one too, are the writer's.
	for _, tc := range []struct {
		block []string
		at    int
		want  bool
	}{
		{[]string{"  │ - old line                             │", "  ╰──────────────────────────────────────────╯"}, 0, false},
		{[]string{"  ╭──────────╮", "  │ - old line │"}, 1, false},
		{[]string{"  │ a quote that ends in a bar │"}, 0, true},
		{[]string{"  ╭──────────╮", "  │ in a box │", "  ╰──────────╯", "  │ a quote right under it"}, 3, true},
		{[]string{"  │ a quote right over it", "  ┌────┬────┐", "  │ a  │ b  │", "  └────┴────┘"}, 0, true},
		{[]string{"  │ a quote right over it", "  ┌────┬────┐", "  │ a  │ b  │", "  └────┴────┘"}, 2, false},
		{[]string{
			"  작업            │ 명령                               │ 비고",
			"  ────────────────┼────────────────────────────────────┼──────",
			"  배포            │ docker:build,                      │",
			"                  │ docker:deploy, docker:down,        │ compose.tailscale.yaml 기준",
		}, 3, false},
		{[]string{"  ╭──────────", "  │ Use │ inside", "  ╰──────────"}, 1, false},
		{[]string{"│ ▾ Thought for 4s, 170 tokens (ctrl+o to collapse)"}, 0, false},
		{[]string{"│   Checking Taskfile.yml and run_server.sh."}, 0, false},
		{[]string{"  │not a token"}, 0, false},
		{[]string{"  │ Use │ for a vertical separator,", "  │ and ┃ for a heavy one."}, 0, true},
		{[]string{"  │ Use │ for a vertical separator,", "  │ and ┃ for a heavy one."}, 1, true},
		{[]string{"  │ │ nested"}, 0, true},
		{[]string{"  │"}, 0, true},
	} {
		if got := isReplyQuote(tc.block, classifyRows(tc.block), tc.at); got != tc.want {
			t.Errorf("isReplyQuote(%q, %d) = %v, want %v", tc.block, tc.at, got, tc.want)
		}
	}
}

// agy echoes a blank line in a prompt as a blank row, which plain text
// cannot tell from the one that ends the echo: by layout alone, a prompt's
// later paragraphs are the reply's. Read against the prompt the transcript
// logged, the echo of exactly it is the user's. The paragraphs are those of
// a recorded agy 1.5.20 screen (testdata/screen_btw_tab_to_expand.txt),
// wrapped as recorded and unwrapped as the daemon reads them.
func TestExtractAgainstTheLoggedPromptKeepsItsParagraphs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "screen_btw_tab_to_expand.txt"))
	if err != nil {
		t.Fatal(err)
	}
	recorded := strings.Split(string(raw), "\n")[7:14] // the divider, the prompt's two paragraphs, and the reply
	const header = "[Mako project task: parent session 5561ba51a5e043c4. Use the mako MCP tools to coordinate and send_message to report results to the parent.]"
	const body = "This is a test session for checking the side chat feature. Reply with the single word READY. Do not use any tools, do not read files, and do not send messages."
	prompt := header + "\n\n" + body
	rule := strings.Repeat("─", 90)
	working := "⣾  Generating...\n" + rule + "\n>\n" + rule + "\n" +
		"esc to cancel                                                 auto · Gemini 4 Neon · xhigh\n"

	unwrapped := slices.Concat(recorded[:3], []string{recorded[3] + " " + strings.TrimSpace(recorded[4])}, recorded[5:])
	for name, lines := range map[string][]string{"wrapped": recorded, "unwrapped": unwrapped} {
		t.Run(name, func(t *testing.T) {
			screen := strings.Join(lines, "\n") + "\n" + working
			view := New().ForPrompt(prompt, false)
			if got := view.ExtractLive(screen, ""); got != "READY" {
				t.Errorf("ExtractLive() = %q, want only the reply", got)
			}
			turns, last := view.(agent.ScreenLiveTurn).ExtractTurn(screen)
			if turns != 1 || last != header+" "+body {
				t.Errorf("ExtractTurn() = (%d, %q), want the whole prompt", turns, last)
			}
			// Another prompt's anchor fails closed so an unlogged multi-paragraph
			// prompt can never leak its later paragraphs as the reply.
			if got := New().ForPrompt("something else", false).ExtractLive(screen, ""); got != "" {
				t.Errorf("an unmatched anchor extracted %q, want empty", got)
			}
		})
	}
}

// Read against the logged prompt, nothing is read below an echo whose end
// is not known: one longer than the prompt (a newer prompt that starts with
// all of it), one agy has painted only part of, or any while the prompt
// is answered and the turn on screen is a newer one's.
func TestExtractNothingBelowAnEchoOfUnknownEnd(t *testing.T) {
	divider := strings.Repeat("─", 60)
	rule := strings.Repeat("─", 90)
	working := "⣾  Generating...\n" + rule + "\n>\n" + rule + "\n" +
		"esc to cancel                                                 auto · Gemini 4 Neon · xhigh\n"
	newer := divider + "\n> Reply with the single word READY.\n  Then stop.\n\n  READY\n" + working
	for _, tc := range []struct {
		name, screen, prompt string
		answered             bool
		want                 string
	}{
		{"longer than the logged prompt", newer, "Reply with the single word READY.", false, ""},
		{"the newer prompt logged", newer, "Reply with the single word READY.\nThen stop.", false, "READY"},
		{"answered", newer, "Reply with the single word READY.\nThen stop.", true, ""},
		{"partly painted", divider + "\n> HEADER\n\n  FIRST PARAGRAPH\n" + working, "HEADER\n\nFIRST PARAGRAPH\n\nSECOND PARAGRAPH", false, ""},
		{"painted whole", divider + "\n> HEADER\n\n  FIRST PARAGRAPH\n\n  SECOND PARAGRAPH\n\n  done\n" + working, "HEADER\n\nFIRST PARAGRAPH\n\nSECOND PARAGRAPH", false, "done"},
		{"unrelated logged prompt fails closed", divider + "\n> completely different question\n\n  NEW USER PARAGRAPH\n\n  reply\n" + working, "old topic", false, ""},
	} {
		if got := New().ForPrompt(tc.prompt, tc.answered).ExtractLive(tc.screen, ""); got != tc.want {
			t.Errorf("%s: ExtractLive() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestExtractWithPastePlaceholders(t *testing.T) {
	divider := strings.Repeat("─", 60)
	rule := strings.Repeat("─", 90)
	working := "⣾  Generating...\n" + rule + "\n>\n" + rule + "\n" +
		"esc to cancel                                                 auto · Gemini 4 Neon · xhigh\n"

	var lines43 []string
	for i := range 43 {
		if i == 10 || i == 25 {
			lines43 = append(lines43, "")
			continue
		}
		lines43 = append(lines43, fmt.Sprintf("pasted line %d content", i+1))
	}
	pasted43 := strings.Join(lines43, "\n")
	pasted3500 := strings.Repeat("x", 3500)
	// Whitespace-heavy YAML/JSON (>65% spaces) whose raw rune count is 3500.
	yamlUnit := "        k: v        " // 20 chars, 16 spaces (80% whitespace)
	pastedYAML3500 := strings.Repeat(yamlUnit, 175)
	// TrimSpace on promptAnchor strips outer spaces, so surround with non-space anchors.
	pastedYAML3500 = "{" + pastedYAML3500[1:len(pastedYAML3500)-1] + "}"
	// CJK + astral emoji paste (runes != UTF-16 != UTF-8 bytes).
	pastedCJK := strings.Repeat("한글😀", 400) // 1200 runes, 1600 UTF-16 units, 4000 bytes
	pasted51 := strings.Repeat("line\n", 50) + "end"

	for _, tc := range []struct {
		name     string
		screen   string
		prompt   string
		answered bool
		want     string
	}{
		{
			name:   "collapsed_lines_placeholder_streams_reply",
			screen: divider + "\n> [Pasted text #1 +42 lines]\n\n  Here is the analysis.\n" + working,
			prompt: pasted43,
			want:   "Here is the analysis.",
		},
		{
			name:   "collapsed_chars_placeholder_streams_reply",
			screen: divider + "\n> [Pasted text #1 3500 chars]\n\n  Summary ready.\n" + working,
			prompt: pasted3500,
			want:   "Summary ready.",
		},
		{
			name:   "whitespace_heavy_yaml_chars_paste_matches_raw_count",
			screen: divider + "\n> [Pasted text #1 3500 chars]\n\n  YAML parsed.\n" + working,
			prompt: pastedYAML3500,
			want:   "YAML parsed.",
		},
		{
			name:   "cjk_and_emoji_chars_paste_matches_runes",
			screen: divider + "\n> [Pasted text #1 1200 chars]\n\n  CJK runes ok.\n" + working,
			prompt: pastedCJK,
			want:   "CJK runes ok.",
		},
		{
			name:   "cjk_and_emoji_chars_paste_matches_utf16",
			screen: divider + "\n> [Pasted text #1 1600 chars]\n\n  CJK utf16 ok.\n" + working,
			prompt: pastedCJK,
			want:   "CJK utf16 ok.",
		},
		{
			name:   "cjk_and_emoji_chars_paste_matches_utf8_bytes",
			screen: divider + "\n> [Pasted text #1 4000 chars]\n\n  CJK bytes ok.\n" + working,
			prompt: pastedCJK,
			want:   "CJK bytes ok.",
		},
		{
			name:   "edge_trimmed_trailing_whitespace_still_matches",
			screen: divider + "\n> [Pasted text #1 3500 chars]\n\n  Edge trim ok.\n" + working,
			prompt: strings.Repeat("a", 3496),
			want:   "Edge trim ok.",
		},
		{
			name:   "interior_char_count_mismatch_fails_closed",
			screen: divider + "\n> prefix [Pasted text #1 3500 chars] suffix\n\n  reply\n" + working,
			prompt: "prefix " + strings.Repeat("a", 3496) + " suffix",
			want:   "",
		},
		{
			name:   "inline_paste_with_prefix_and_suffix",
			screen: divider + "\n> Explain this trace: [Pasted text #1 +3 lines] briefly\n\n  Nil pointer dereference.\n" + working,
			prompt: "Explain this trace: goroutine 1\npanic: runtime error\nmain.go:42\nmain.go:10 briefly",
			want:   "Nil pointer dereference.",
		},
		{
			name:   "wrapped_paste_placeholder_across_screen_lines",
			screen: divider + "\n> Review this snippet [Pasted text #1\n  +2 lines] and fix\n  the bug\n\n  Fixed.\n" + working,
			prompt: "Review this snippet func a() {\n  return\n} and fix the bug",
			want:   "Fixed.",
		},
		{
			name:   "multiple_pastes_in_same_paragraph",
			screen: divider + "\n> Compare [Pasted text #1 +2 lines] with [Pasted text #2 +2 lines] now\n\n  They differ on line 2.\n" + working,
			prompt: "Compare alpha\nbeta\ngamma with one\ntwo\nthree now",
			want:   "They differ on line 2.",
		},
		{
			name:   "multiple_pastes_with_separator_word_inside_first_paste",
			screen: divider + "\n> Compare [Pasted text #1 +2 lines] with [Pasted text #2 +2 lines] now\n\n  Handled interior separator.\n" + working,
			prompt: "Compare alpha\nbeta with extra\ngamma with one with bonus\ntwo\nthree now",
			want:   "Handled interior separator.",
		},
		{
			name:   "adjacent_pastes_without_separator_literal",
			screen: divider + "\n> [Pasted text #1 +2 lines][Pasted text #2 +2 lines]\n\n  Both blocks matched.\n" + working,
			prompt: "a1\na2\na3b1\nb2\nb3",
			want:   "Both blocks matched.",
		},
		{
			name:   "paste_followed_by_user_paragraph_does_not_leak_user_paragraph",
			screen: divider + "\n> [Pasted text #1 +2 lines]\n\n  Fix the bug above.\n\n  Here is the fix.\n" + working,
			prompt: "line 1\nline 2\nline 3\n\nFix the bug above.",
			want:   "Here is the fix.",
		},
		{
			name:   "preceding_paragraph_then_paste",
			screen: divider + "\n> Context header\n\n  [Pasted text #1 +2 lines]\n\n  Understood.\n" + working,
			prompt: "Context header\n\npart 1\npart 2\npart 3",
			want:   "Understood.",
		},
		{
			name:   "paste_ending_with_reply_text_disambiguated_by_line_count",
			screen: divider + "\n> [Pasted text #1 +3 lines]\n\n  repeat me\n" + working,
			prompt: "line 1\nline 2\n\nrepeat me",
			want:   "repeat me",
		},
		{
			name:   "single_line_unrelated_prompt_rejected_for_multiline_paste",
			screen: divider + "\n> [Pasted text #1 +42 lines]\n\n  NEW USER PARAGRAPH\n\n  reply\n" + working,
			prompt: "old topic",
			want:   "",
		},
		{
			name:   "unrelated_short_prompt_rejected_for_chars_paste",
			screen: divider + "\n> [Pasted text #1 3500 chars]\n\n  NEW USER PARAGRAPH\n\n  reply\n" + working,
			prompt: "old topic",
			want:   "",
		},
		{
			name:   "unrelated_two_line_prompt_rejected_for_42_line_paste",
			screen: divider + "\n> [Pasted text #1 +42 lines]\n\n  NEW USER PARAGRAPH\n\n  reply\n" + working,
			prompt: "old topic\nsecond line",
			want:   "",
		},
		{
			name:   "unrelated_51_line_prompt_rejected_for_2_line_paste",
			screen: divider + "\n> [Pasted text #1 +2 lines]\n\n  NEW USER PARAGRAPH\n\n  reply\n" + working,
			prompt: pasted51,
			want:   "",
		},
		{
			name:     "answered_paste_prompt_fails_closed",
			screen:   divider + "\n> [Pasted text #1 +42 lines]\n\n  reply\n" + working,
			prompt:   pasted43,
			answered: true,
			want:     "",
		},
		{
			name:   "unlogged_continuation_line_after_paste_fails_closed",
			screen: divider + "\n> [Pasted text #1 +2 lines]\n  unlogged extra line\n\n  reply\n" + working,
			prompt: "line 1\nline 2\nline 3",
			want:   "",
		},
		{
			name:   "literal_placeholder_text_matches_via_exact_path",
			screen: divider + "\n> Why does agy show [Pasted text #1 +42 lines]?\n\n  To keep the viewport compact.\n" + working,
			prompt: "Why does agy show [Pasted text #1 +42 lines]?",
			want:   "To keep the viewport compact.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := New().ForPrompt(tc.prompt, tc.answered).ExtractLive(tc.screen, "")
			if got != tc.want {
				t.Errorf("ExtractLive() = %q, want %q", got, tc.want)
			}
		})
	}
}

// A large pasted log with hundreds of blank lines must match in linear
// allocation overhead (building anchorIndex once rather than rebuilding compact
// strings per blank-line boundary).
func TestAnchoredPasteEchoLargeLogPerformance(t *testing.T) {
	var promptLines []string
	for i := range 600 {
		promptLines = append(promptLines, fmt.Sprintf("2026-12-10T00:00:00Z INFO request=%04d payload=%s", i, strings.Repeat("a", 60)))
		promptLines = append(promptLines, "")
	}
	promptLines = append(promptLines, "Fix the error above.")
	prompt := strings.Join(promptLines, "\n")

	divider := strings.Repeat("─", 60)
	rule := strings.Repeat("─", 90)
	working := "⣾  Generating...\n" + rule + "\n>\n" + rule + "\n" +
		"esc to cancel                                                 auto · Gemini 4 Neon · xhigh\n"
	// 600 entries + 599 internal blank lines = 1199 lines (+1198 lines), followed by blank line + "Fix the error above."
	screen := divider + "\n> [Pasted text #1 +1198 lines]\n\n  Fix the error above.\n\n  Found the timeout.\n" + working

	if got := New().ForPrompt(prompt, false).ExtractLive(screen, ""); got != "Found the timeout." {
		t.Fatalf("ExtractLive() = %q, want %q", got, "Found the timeout.")
	}
}

// Telling quotes from boxes and tables takes one pass over a reply, so a
// long quoted reply reads in time linear in its length.
func BenchmarkExtractLiveLongQuote(b *testing.B) {
	for _, n := range []int{128, 512, 2048} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var s strings.Builder
			s.WriteString(strings.Repeat("─", 60) + "\n> quote it\n\n")
			for i := range n {
				fmt.Fprintf(&s, "  │ quoted line %d\n", i)
			}
			rule := strings.Repeat("─", 90)
			s.WriteString("⣾  Generating...\n" + rule + "\n>\n" + rule + "\nesc to cancel\n")
			screen := s.String()
			a := New()
			for b.Loop() {
				_ = a.ExtractLive(screen, "")
			}
		})
	}
}

// The transcript's Markdown suppresses what the screen showed of a reply
// with nested quotes, however the Markdown spaces their markers and however
// the screen wrapped them.
func TestMatchesLoggedNestedQuotes(t *testing.T) {
	for _, tc := range []struct{ extracted, logged string }{
		{"> > nested quote", ">> nested quote"},
		{"> > nested quote", "> > nested quote"},
		{"> > a nested quote long enough to wrap\n> > onto a second line", ">> a nested quote long enough to wrap onto a second line"},
		{"> outer\n>\n> > inner", "> outer\n>\n>> inner"},
	} {
		if !matchesLogged(tc.extracted, tc.logged) {
			t.Errorf("matchesLogged(%q, %q) = false", tc.extracted, tc.logged)
		}
	}
}
