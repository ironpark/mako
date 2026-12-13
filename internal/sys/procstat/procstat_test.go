package procstat

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"
)

// A process reads as the kernel keeps it: this test's own.
func TestReadReadsThisProcess(t *testing.T) {
	if !Supported {
		t.Skip("no process accounts on this system")
	}
	read := func() Process {
		t.Helper()
		p, ok := Read(os.Getpid())
		if !ok {
			t.Fatal("this process does not read")
		}
		return p
	}
	// A busy runner may deschedule us. Wait for a measured CPU tick
	// instead of assuming that elapsed wall time was spent on CPU.
	p := read()
	start := p.CPU
	deadline := time.Now().Add(5 * time.Second)
	for p.CPU-start < clockTick {
		if p.CPU < start || time.Now().After(deadline) {
			t.Fatalf("processor time did not advance by a tick: %v -> %v", start, p.CPU)
		}
		for end := time.Now().Add(time.Millisecond); time.Now().Before(end); {
		}
		p = read()
	}
	exe, _ := os.Executable()
	switch {
	case p.PPID != os.Getppid():
		t.Errorf("parent %d, want %d", p.PPID, os.Getppid())
	case p.CPU > time.Hour:
		t.Errorf("processor time %v", p.CPU)
	case p.RSS < 1<<20:
		t.Errorf("resident memory %d", p.RSS)
	case time.Since(p.Started) < 0 || time.Since(p.Started) > time.Hour:
		t.Errorf("started %v", p.Started)
	case len(p.Args) == 0 || !strings.HasSuffix(exe, p.Base()):
		t.Errorf("args %q, executable %q", p.Args, exe)
	}
	if _, ok := Read(1 << 30); ok {
		t.Error("a process that is not reads")
	}
}

func TestStatReadsACommWithParentheses(t *testing.T) {
	boot := time.Unix(1_000_000, 0)
	line := "4242 (we) (ird)) S 17 4242 4242 0 -1 4194560 100 0 0 0 250 50 0 0 20 0 1 0 1000 1234567 300 18446744073709551615"
	p, ok := parseStat([]byte(line), boot, 4096)
	want := Process{PID: 4242, PPID: 17, Name: "we) (ird)", CPU: 3 * time.Second, RSS: 300 * 4096, Started: boot.Add(10 * time.Second)}
	if !ok || p.PID != want.PID || p.PPID != want.PPID || p.Name != want.Name || p.CPU != want.CPU || p.RSS != want.RSS || !p.Started.Equal(want.Started) {
		t.Fatalf("got %+v, want %+v", p, want)
	}
}

func TestProcArgsTakeTheKernelsPath(t *testing.T) {
	raw := binary.LittleEndian.AppendUint32(nil, 2)
	raw = append(raw, "/usr/bin/real\x00\x00\x00fake\x00-x\x00HOME=/h\x00"...)
	if got := parseProcArgs2(raw); strings.Join(got, " ") != "/usr/bin/real -x" {
		t.Fatalf("args %q", got)
	}
}

func TestACommandIsCutOnARune(t *testing.T) {
	p := Process{Args: []string{"echo", "가나다"}}
	if got := p.Command(9); got != "echo 가" {
		t.Fatalf("%q", got)
	}
}

func FuzzParseStat(f *testing.F) {
	f.Add([]byte("1 (init) S 0 1 1 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 5 0 10 0"))
	f.Add([]byte("2 ())) R 1"))
	f.Fuzz(func(t *testing.T, b []byte) {
		p, ok := parseStat(b, time.Unix(0, 0), 4096)
		if ok && p.PID < 0 {
			t.Fatalf("pid %d", p.PID)
		}
	})
}

func FuzzParseProcArgs2(f *testing.F) {
	f.Add(binary.LittleEndian.AppendUint32(nil, 1), "/bin/sh\x00\x00sh\x00")
	f.Fuzz(func(t *testing.T, head []byte, rest string) {
		args := parseProcArgs2(append(head, rest...))
		if len(args) > 4096 {
			t.Fatalf("%d args", len(args))
		}
	})
}
