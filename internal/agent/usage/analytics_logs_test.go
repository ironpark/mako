package usage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var logDay = time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)

// prompt and reply are records of a Claude log. A reply's usage is
// input, cache read and output tokens.
func prompt(id string) string {
	return fmt.Sprintf(`{"type":"user","uuid":%q,"sessionId":"s","timestamp":%q,"message":{"role":"user","content":"do %s"}}`+"\n", id, logDay.Format(time.RFC3339), id)
}

func reply(id string, input, cached, output int) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":"r-%s","sessionId":"s","timestamp":%q,"requestId":"req-%s","message":{"id":%q,"role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`+"\n",
		id, logDay.Format(time.RFC3339), id, id, input, cached, output)
}

func writeFile(t testing.TB, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendFile(t testing.TB, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
}

func wantTokens(t *testing.T, what string, a *protocol.UsageAnalytics, input, cached, output int64) {
	t.Helper()
	if a.GetTotalInput() != input || a.GetTotalCachedInput() != cached || a.GetTotalOutput() != output {
		t.Fatalf("%s: %d in, %d cached, %d out; want %d, %d, %d", what, a.GetTotalInput(), a.GetTotalCachedInput(), a.GetTotalOutput(), input, cached, output)
	}
}

// A request counts once, however many records and logs tell of it: a
// rewound conversation's copy adds only what was asked after.
func TestAnalyticsCountARewoundConversationOnce(t *testing.T) {
	root := t.TempDir()
	roots := []AnalyticsRoot{{Agent: "claude", RootDir: root}}
	log := filepath.Join(root, "projects", "p", "0b7e6c1e-0000-4000-8000-000000000001.jsonl")
	var body strings.Builder
	for i := range 4 {
		body.WriteString(prompt(fmt.Sprintf("p%d", i)) + reply(fmt.Sprintf("m%d", i), 1000, 10, 100))
	}
	writeFile(t, log, body.String())
	s := NewAnalyticsScanner()
	wantTokens(t, "before", scanUsage(t, s, logDay, "daily", roots, nil), 4000, 40, 400)

	_, forked, _, err := claude.ForkTranscriptBefore(log, "p3", 0)
	if err != nil {
		t.Fatal(err)
	}
	wantTokens(t, "rewound", scanUsage(t, s, logDay, "daily", roots, nil), 4000, 40, 400)
	appendFile(t, forked, prompt("p3b")+reply("m3b", 500, 5, 50))
	wantTokens(t, "asked again", scanUsage(t, s, logDay, "daily", roots, nil), 4500, 45, 450)
}

// The records of one request may each say less than it used: the counts as
// its reply began, or none where the log was carried over.
func TestAnalyticsTakeTheMostARequestSays(t *testing.T) {
	root := t.TempDir()
	roots := []AnalyticsRoot{{Agent: "claude", RootDir: root}}
	started, done, blank := reply("m", 2, 700, 8), reply("m", 2, 700, 3887), reply("m", 0, 0, 0)
	noID := strings.Replace(done, `"id":"m",`, "", 1)
	for name, logs := range map[string][]string{
		"streamed":            {started + started + done},
		"blank after":         {done + blank},
		"in another log":      {started, done},
		"in one read earlier": {done, started, blank},
		"by request ID":       {noID + noID, noID},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.RemoveAll(filepath.Join(root, "projects"))
			for i, body := range logs {
				writeFile(t, filepath.Join(root, "projects", "p", fmt.Sprintf("s%d.jsonl", i)), body)
			}
			wantTokens(t, name, scanUsage(t, NewAnalyticsScanner(), logDay, "daily", roots, nil), 2, 700, 3887)
		})
	}
}

// A reply whose text was cut in the middle of an emoji still cost its tokens.
func TestAnalyticsCountAReplyWithACutEmoji(t *testing.T) {
	root := t.TempDir()
	cut := strings.Replace(reply("m", 1000, 10, 100), `"text":"ok"`, `"text":"ok \ud83d"`, 1)
	writeFile(t, filepath.Join(root, "projects", "p", "0b7e6c1e-0000-4000-8000-000000000001.jsonl"), prompt("p")+cut)
	wantTokens(t, "a cut emoji", scanUsage(t, NewAnalyticsScanner(), logDay, "daily", []AnalyticsRoot{{Agent: "claude", RootDir: root}}, nil), 1000, 10, 100)
}

// What a session's subagents used counts, a workflow's too, though the
// session is one.
func TestAnalyticsCountSubagents(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "p")
	writeFile(t, filepath.Join(dir, "s.jsonl"), prompt("p")+reply("m", 10, 0, 1))
	// The subagent goes on from the session's own request.
	writeFile(t, filepath.Join(dir, "s", "subagents", "agent-1.jsonl"), reply("m", 10, 0, 1)+reply("a", 100, 0, 2))
	writeFile(t, filepath.Join(dir, "s", "subagents", "agent-1.meta.json"), `{}`)
	writeFile(t, filepath.Join(dir, "s", "subagents", "workflows", "wf_1", "agent-2.jsonl"), reply("b", 1000, 0, 3))
	a := scanUsage(t, NewAnalyticsScanner(), logDay, "daily", []AnalyticsRoot{{Agent: "claude", RootDir: root}}, nil)
	wantTokens(t, "with subagents", a, 1110, 0, 6)
	if a.GetSessionsScanned() != 1 {
		t.Fatalf("%d sessions, want 1", a.GetSessionsScanned())
	}
}

// A log is read once: only what it gained is read again, unless it was
// written over, and one not written since the period began not at all.
func TestAnalyticsReadOnlyWhatIsNew(t *testing.T) {
	root := t.TempDir()
	roots := []AnalyticsRoot{{Agent: "claude", RootDir: root}}
	log := writeFile(t, filepath.Join(root, "projects", "p", "s.jsonl"), reply("a", 1, 0, 0)+reply("b", 2, 0, 0))
	s := NewAnalyticsScanner()
	wantTokens(t, "first", scanUsage(t, s, logDay, "daily", roots, nil), 3, 0, 0)

	// What was read is changed under it, which only a read of it all sees.
	f, err := os.OpenFile(log, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(reply("a", 9, 0, 0)), 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	half := reply("d", 8, 0, 0)
	appendFile(t, log, reply("c", 4, 0, 0)+half[:50])
	wantTokens(t, "grown", scanUsage(t, s, logDay, "daily", roots, nil), 7, 0, 0)
	appendFile(t, log, half[50:])
	wantTokens(t, "record ended", scanUsage(t, s, logDay, "daily", roots, nil), 15, 0, 0)

	writeFile(t, log, reply("e", 5, 0, 0))
	wantTokens(t, "written over", scanUsage(t, s, logDay, "daily", roots, nil), 5, 0, 0)

	old := logDay.AddDate(0, 0, -20)
	if err := os.Chtimes(log, old, old); err != nil {
		t.Fatal(err)
	}
	fresh := NewAnalyticsScanner()
	if a := scanUsage(t, fresh, logDay, "daily", roots, nil); a.GetSessionsScanned() != 0 || len(fresh.files) != 0 {
		t.Fatalf("read a log older than the period: %v", a)
	}
	if a := scanUsage(t, fresh, logDay, "monthly", roots, nil); a.GetSessionsScanned() != 1 {
		t.Fatalf("a longer period left it out: %v", a)
	}
}

// stopAfter is a context that ends once it was asked about n times.
type stopAfter struct {
	context.Context
	n int
}

func (c *stopAfter) Err() error {
	if c.n--; c.n < 0 {
		return context.Canceled
	}
	return nil
}

// A scan stops when its caller is gone, and the next goes on from there.
func TestAnalyticsScanStopsAndGoesOn(t *testing.T) {
	root := t.TempDir()
	roots := []AnalyticsRoot{{Agent: "claude", RootDir: root}}
	var body strings.Builder
	for i := range 100 {
		body.WriteString(reply(fmt.Sprint("m", i), 1, 0, 0))
	}
	log := writeFile(t, filepath.Join(root, "projects", "p", "s.jsonl"), body.String())
	s := NewAnalyticsScanner()
	if _, err := s.Scan(&stopAfter{t.Context(), 40}, logDay, "daily", roots, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("scan not stopped: %v", err)
	}
	if n := len(s.files[log].count.events()); n != 40 {
		t.Fatalf("read %d records before it stopped, want 40", n)
	}
	wantTokens(t, "gone on", scanUsage(t, s, logDay, "daily", roots, nil), 100, 0, 0)

	// One that waits for another scan stops too.
	s.busy <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Scan(ctx, logDay, "daily", roots, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting scan not stopped: %v", err)
	}
}

// FuzzAnalyticsReadOn checks that a log read as it grows, cut anywhere,
// says what it does read at once.
func FuzzAnalyticsReadOn(f *testing.F) {
	at := logDay.Format(time.RFC3339)
	f.Add("claude", []byte(reply("a", 1, 2, 3)+reply("a", 1, 2, 9)+prompt("p")+reply("b", 4, 5, 6)+reply("a", 1, 2, 10)), uint16(70), uint16(400))
	f.Add("codex", []byte(`{"type":"turn_context","payload":{"model":"gpt-5.3-codex"}}
{"timestamp":"`+at+`","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1200,"cached_input_tokens":200,"output_tokens":400}}}}
{"timestamp":"`+at+`","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":2200,"cached_input_tokens":700,"output_tokens":900}}}}
`), uint16(61), uint16(250))
	f.Add("agy", []byte(`{"type":"INIT","created_at":"`+at+`","model":"gemini-3-pro"}
{"type":"PLANNER_RESPONSE","input_tokens":800,"cache_read_tokens":200,"output_tokens":150}
`), uint16(80), uint16(81))
	paths := map[string]string{
		"claude": "projects/p/s.jsonl",
		"codex":  "sessions/2026/rollout-a.jsonl",
		"agy":    "brain/c/.system_generated/logs/transcript_full.jsonl",
	}
	f.Fuzz(func(t *testing.T, agent string, log []byte, a, b uint16) {
		rel, ok := paths[agent]
		if !ok || len(log) > 64<<10 {
			return
		}
		root := t.TempDir()
		roots := []AnalyticsRoot{{Agent: agent, RootDir: root}}
		path := writeFile(t, filepath.Join(root, rel), "")
		grown := NewAnalyticsScanner()
		// The logs' own time stands in for records that give none.
		mod := logDay.Add(time.Hour)
		from := 0
		for _, to := range []int{min(int(a), len(log)), min(int(a)+int(b), len(log)), len(log)} {
			appendFile(t, path, string(log[from:to]))
			if err := os.Chtimes(path, mod, mod); err != nil {
				t.Fatal(err)
			}
			from = to
			scanUsage(t, grown, logDay, "monthly", roots, nil)
		}
		got := scanUsage(t, grown, logDay, "monthly", roots, nil)
		want := scanUsage(t, NewAnalyticsScanner(), logDay, "monthly", roots, nil)
		if !proto.Equal(got, want) {
			t.Fatalf("read on: %v\nat once: %v", got, want)
		}
	})
}

// BenchmarkAnalyticsRescan scans again after a log grew by one record.
func BenchmarkAnalyticsRescan(b *testing.B) {
	for _, mib := range []int{8, 32} {
		b.Run(fmt.Sprintf("%dMiB", mib), func(b *testing.B) {
			root := b.TempDir()
			roots := []AnalyticsRoot{{Agent: "claude", RootDir: root}}
			var body bytes.Buffer
			filler := fmt.Sprintf(`{"type":"user","message":{"content":%q}}`+"\n", strings.Repeat("x", 20<<10))
			n := 0
			for ; body.Len() < mib<<20; n++ {
				body.WriteString(filler + reply(fmt.Sprint("m", n), 1, 2, 3))
			}
			log := writeFile(b, filepath.Join(root, "projects", "p", "s.jsonl"), body.String())
			s := NewAnalyticsScanner()
			scanUsage(b, s, logDay, "daily", roots, nil)
			b.ReportAllocs()
			for b.Loop() {
				n++
				appendFile(b, log, reply(fmt.Sprint("m", n), 1, 2, 3))
				scanUsage(b, s, logDay, "daily", roots, nil)
			}
		})
	}
}
