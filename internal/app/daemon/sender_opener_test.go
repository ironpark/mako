package daemon

import (
	"strings"
	"testing"
)

func TestTrimSenderOpener(t *testing.T) {
	names := []string{"Parser docs", "", "Fix the parser", `Say "hi"`}
	for _, tc := range []struct{ text, want string }{
		{`From "Fix the parser". The tests pass.`, "The tests pass."},
		{`From session "Fix the parser": the tests pass.`, "the tests pass."},
		{"from agent “fix the parser”:\n\n- one\n- two", "- one\n- two"},
		{"From **Parser docs**\nDone.", "Done."},
		// The rest is as written, down to its spacing.
		{"From \"Fix the parser\":\r\n\n    if ok {\n        return\n    }\n", "    if ok {\n        return\n    }\n"},
		{`From "Say "hi"". Done.`, "Done."},
		// Another's name, or words the message needs, stay.
		{`From "Release notes". Copy the intro.`, `From "Release notes". Copy the intro.`},
		{`From "Fix the parser" I learned two things.`, `From "Fix the parser" I learned two things.`},
		{`From "Fix the parser", take the first commit.`, `From "Fix the parser", take the first commit.`},
		{`From "Fix the parser".go, line 3`, `From "Fix the parser".go, line 3`},
		{`From "Fix the parser"... I learned two things.`, `From "Fix the parser"... I learned two things.`},
		{`From "Fix the parser".. /old`, `From "Fix the parser".. /old`},
		{`From Fix the parser: done`, `From Fix the parser: done`},
		{`Done. From "Fix the parser".`, `Done. From "Fix the parser".`},
		{`From "Fix the parser".`, `From "Fix the parser".`},
		{`From "Fix the parser"`, `From "Fix the parser"`},
		{"  plain text ", "  plain text "},
	} {
		if got := trimSenderOpener(tc.text, names); got != tc.want {
			t.Errorf("trimSenderOpener(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func FuzzTrimSenderOpener(f *testing.F) {
	f.Add(`From "Fix the parser". Done.`, "Fix the parser")
	f.Add("from session “ı”:\nx", "İ")
	f.Fuzz(func(t *testing.T, text, name string) {
		got := trimSenderOpener(text, []string{name})
		if !strings.HasSuffix(text, got) {
			t.Fatalf("%q became %q", text, got)
		}
		if strings.TrimSpace(text) != "" && strings.TrimSpace(got) == "" {
			t.Fatalf("%q lost all its text", text)
		}
	})
}

// An agent that still writes the name it had before a rename is shown to the
// recipient under its current one alone.
func TestSentMessageDropsTheSendersFormerName(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	client := projectMCPClient(t, d, parent)
	child := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{Prompt: "Review the tests", Name: "Reviewer"})
	for _, name := range []string{"Fix the parser", "Parser docs"} {
		if _, err := d.renameSession(parent.ID(), name); err != nil {
			t.Fatal(err)
		}
	}
	sent := callProjectTool[agentMessage](t, client, "send_message", sendMessageArgs{To: child.ID, Text: `From "Fix the parser". The tests pass.`})
	if sent.Text != "The tests pass." {
		t.Fatalf("sent %q", sent.Text)
	}
	if prompt := d.agentPrompt([]agentMessage{sent}); !strings.Contains(prompt, "(Parser docs)") || strings.Contains(prompt, "Fix the parser") {
		t.Fatalf("delivered as %q", prompt)
	}
}
