package crashdump_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/redact"
)

func TestMain(m *testing.M) {
	if os.Getenv("MAKO_CRASHDUMP_SUBPROC_TEST") == "1" {
		g, err := crashdump.Install(crashdump.Options{
			Component: "makod",
			Version:   "0.99.0-test",
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "install:", err)
			os.Exit(3)
		}
		_ = g
		// Trigger an unrecovered goroutine panic so Go's runtime writes directly
		// through the debug.SetCrashOutput descriptor.
		done := make(chan struct{})
		go func() {
			defer close(done)
			panic("unhandled goroutine crash with token sk-liveSubprocessSecretKey123456")
		}()
		<-done
		time.Sleep(500 * time.Millisecond)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestCleanExitPrunesEmptyStub(t *testing.T) {
	makoDir := t.TempDir()
	t.Setenv("MAKO_HOME", makoDir)

	g, err := crashdump.Install(crashdump.Options{
		MakoDir:                   makoDir,
		Component:                 "makod",
		Version:                   "1.0.0",
		DisableRuntimeCrashOutput: true,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	stubPath := g.Path()
	if _, err := os.Stat(stubPath); err != nil {
		t.Fatalf("expected stub file while process is running: %v", err)
	}

	// List must ignore empty active stubs before any crash occurs.
	items, err := crashdump.List(makoDir, nil)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected 0 crash summaries for header-only stub, got %d", len(items))
	}

	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(stubPath); !os.IsNotExist(err) {
		t.Fatalf("expected stub file to be pruned on clean Close, stat err=%v", err)
	}
}

func TestDeferRecoverWrites0600AndRedactsSecrets(t *testing.T) {
	makoDir := t.TempDir()
	t.Setenv("MAKO_HOME", makoDir)

	var stderr bytes.Buffer
	var exitCode int
	var cleanedUp bool
	fixedTime := time.Date(2026, 12, 14, 16, 40, 0, 0, time.UTC)

	g, err := crashdump.Install(crashdump.Options{
		MakoDir:                   makoDir,
		Component:                 "makod",
		Version:                   "0.23.0",
		PID:                       4242,
		Now:                       func() time.Time { return fixedTime },
		DisableRuntimeCrashOutput: true,
		Stderr:                    &stderr,
		OnPanicExit:               func(code int) { exitCode = code },
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	g.OnCrash(func() { cleanedUp = true })

	func() {
		defer g.Close()
		defer g.Recover()
		panic("boom with vault-secret-xyz987 and ghp_fakeTestTokenValueForRedaction01")
	}()

	if exitCode != 2 {
		t.Fatalf("exitCode = %d, want 2", exitCode)
	}
	if !cleanedUp {
		t.Fatal("expected OnCrash cleanup callback to execute")
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(g.Path())
		if err != nil {
			t.Fatalf("Stat crash file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("crash file mode = %04o, want 0600", perm)
		}
	}

	// Verify pattern secrets are redacted BEFORE writing .crash files to disk at rest!
	onDiskRaw, err := os.ReadFile(g.Path())
	if err != nil {
		t.Fatalf("ReadFile at rest: %v", err)
	}
	if strings.Contains(string(onDiskRaw), "ghp_fakeTestTokenValueForRedaction01") {
		t.Fatalf("on-disk .crash file leaked pattern secret at rest:\n%s", onDiskRaw)
	}
	if strings.Contains(stderr.String(), "ghp_fakeTestTokenValueForRedaction01") {
		t.Fatalf("Recover stderr leaked pattern secret:\n%s", stderr.String())
	}

	red := redact.New()
	red.RegisterSecret("vault-secret-xyz987")

	list, err := crashdump.List(makoDir, red)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("len(list) = %d, want 1", len(list))
	}
	got := list[0]
	if got.Component != "makod" || got.Version != "0.23.0" || got.PID != 4242 {
		t.Fatalf("unexpected crash metadata: %+v", got)
	}
	if !got.Timestamp.Equal(fixedTime) {
		t.Fatalf("Timestamp = %v, want %v", got.Timestamp, fixedTime)
	}
	for _, secret := range []string{"vault-secret-xyz987", "ghp_fakeTestTokenValueForRedaction01"} {
		if strings.Contains(got.Summary, secret) || strings.Contains(got.Preview, secret) {
			t.Fatalf("crash summary/preview leaked %q:\nsummary=%s\npreview=%s", secret, got.Summary, got.Preview)
		}
	}

	doc, _, err := crashdump.ReadRedacted(makoDir, got.ID, red, 0)
	if err != nil {
		t.Fatalf("ReadRedacted: %v", err)
	}
	for _, secret := range []string{"vault-secret-xyz987", "ghp_fakeTestTokenValueForRedaction01"} {
		if strings.Contains(string(doc), secret) {
			t.Fatalf("ReadRedacted leaked %q:\n%s", secret, doc)
		}
	}
	if _, _, err := crashdump.ReadRedacted(makoDir, "../escape", red, 0); err == nil {
		t.Fatal("expected traversal ID to be rejected")
	}
}

func TestRotationKeepsAtMost10AndPrunesDeadStubs(t *testing.T) {
	makoDir := t.TempDir()
	t.Setenv("MAKO_HOME", makoDir)

	// Plant a dead-PID header-only stub (simulating SIGKILL).
	crashesDir, err := crashdump.Dir(makoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(crashesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	deadStub := filepath.Join(crashesDir, "20260101T000000.000000000Z-makod-pid99999999.crash")
	stubContent := "=== mako-crash v1\ncomponent: makod\nversion: 0.1.0\npid: 99999999\nstarted: 2026-01-01T00:00:00Z\n===\n"
	if err := os.WriteFile(deadStub, []byte(stubContent), 0o600); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 14; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		g, err := crashdump.Install(crashdump.Options{
			MakoDir:                   makoDir,
			Component:                 "makod",
			Version:                   fmt.Sprintf("v0.%d", i),
			PID:                       1000 + i,
			Now:                       func() time.Time { return ts },
			DisableRuntimeCrashOutput: true,
		})
		if err != nil {
			t.Fatalf("Install %d: %v", i, err)
		}
		if err := g.RecordFatal(fmt.Errorf("fatal crash #%d", i)); err != nil {
			t.Fatalf("RecordFatal %d: %v", i, err)
		}
		_ = g.Close()
	}

	if _, err := os.Stat(deadStub); !os.IsNotExist(err) {
		t.Fatalf("expected dead-PID empty stub to be pruned, stat err=%v", err)
	}

	list, err := crashdump.List(makoDir, nil)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != crashdump.MaxRecentCrashes {
		t.Fatalf("len(list) = %d, want %d", len(list), crashdump.MaxRecentCrashes)
	}
	// Newest (#13) must be first, oldest kept (#4) must be last.
	if !strings.Contains(list[0].Summary, "#13") {
		t.Fatalf("newest summary = %q, want #13", list[0].Summary)
	}
	if !strings.Contains(list[len(list)-1].Summary, "#4") {
		t.Fatalf("oldest kept summary = %q, want #4", list[len(list)-1].Summary)
	}

	entries, err := os.ReadDir(crashesDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != crashdump.MaxRecentCrashes {
		t.Fatalf("files on disk = %d, want %d", len(entries), crashdump.MaxRecentCrashes)
	}
}

func TestSubprocessRuntimeSetCrashOutput(t *testing.T) {
	makoDir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		"MAKO_HOME="+makoDir,
		"MAKO_CRASHDUMP_SUBPROC_TEST=1",
		"GOTRACEBACK=all",
	)
	_ = cmd.Run() // expected non-zero crash exit

	list, err := crashdump.List(makoDir, redact.New())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 runtime crash dump from subprocess, got %d", len(list))
	}
	got := list[0]
	if got.Component != "makod" || got.Version != "0.99.0-test" {
		t.Fatalf("unexpected subprocess metadata: %+v", got)
	}
	if strings.Contains(got.Summary, "sk-liveSubprocessSecretKey123456") || strings.Contains(got.Preview, "sk-liveSubprocessSecretKey123456") {
		t.Fatalf("subprocess crash dump leaked token:\nsummary=%s\npreview=%s", got.Summary, got.Preview)
	}
	if !strings.Contains(got.Preview, "[REDACTED]") {
		t.Fatalf("expected redacted token in preview:\n%s", got.Preview)
	}
}

func TestReadRedactedScrubsBoundaryStraddlingSecretAndRejectsSymlinks(t *testing.T) {
	makoDir := t.TempDir()
	t.Setenv("MAKO_HOME", makoDir)

	g, err := crashdump.Install(crashdump.Options{
		MakoDir:                   makoDir,
		Component:                 "makod",
		Version:                   "1.0.0",
		PID:                       5150,
		DisableRuntimeCrashOutput: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	boundarySecret := "registered-boundary-secret-value-999888777"
	prefixPad := strings.Repeat("A", 180)
	if err := g.RecordPanic("boundary crash", []byte(prefixPad+"\nkey="+boundarySecret+"\ntail-line")); err != nil {
		t.Fatal(err)
	}
	_ = g.Close()

	rawOnDisk, err := os.ReadFile(g.Path())
	if err != nil {
		t.Fatal(err)
	}
	// Choose maxBytes so it slices right through boundarySecret if unredacted first.
	idx := bytes.Index(rawOnDisk, []byte("[REDACTED]"))
	// Also plant a raw unredacted registered secret directly in a crash file to test
	// runtime SetCrashOutput dumps where a dynamic secret straddles maxBytes.
	crashesDir, _ := crashdump.Dir(makoDir)
	rawID := "20261215T000000.000000000Z-makod-pid6000"
	rawCrashPath := filepath.Join(crashesDir, rawID+crashdump.FileExt)
	rawBody := "=== mako-crash v1\ncomponent: makod\nversion: 1.0.0\npid: 6000\n===\n" + strings.Repeat("x", 120) + "\n" + boundarySecret + "\nafter\n"
	if err := os.WriteFile(rawCrashPath, []byte(rawBody), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = idx

	red := redact.New()
	red.RegisterSecret(boundarySecret)

	cutOffset := strings.Index(rawBody, boundarySecret) + len(boundarySecret)/2
	doc, _, err := crashdump.ReadRedacted(makoDir, rawID, red, cutOffset)
	if err != nil {
		t.Fatalf("ReadRedacted: %v", err)
	}
	if strings.Contains(string(doc), "registered-boundary") || strings.Contains(string(doc), boundarySecret[:10]) {
		t.Fatalf("boundary-straddling secret prefix survived truncation:\n%s", doc)
	}

	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("OUTSIDE_FILE_SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}
		symID := "20261215T010000.000000000Z-makod-pid7000"
		if err := os.Symlink(outside, filepath.Join(crashesDir, symID+crashdump.FileExt)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := crashdump.ReadRedacted(makoDir, symID, red, 0); err == nil {
			t.Fatal("expected symlink crash file to be rejected by ReadRedacted")
		}
		list, err := crashdump.List(makoDir, red)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range list {
			if item.ID == symID || strings.Contains(item.Preview, "OUTSIDE_FILE_SECRET") {
				t.Fatalf("List followed symlink crash file: %+v", item)
			}
		}
	}
}
