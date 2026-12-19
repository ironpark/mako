//go:build unix

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type coreFixture struct {
	env                   *testEnv
	daemon                *daemonHandle
	id, project, metaPath string
	meta                  corewire.Metadata
}

const observingAgent = `echo "boot pid=$$"
while :; do
	if test -f exit-now; then exit 42; fi
	if test -f request; then
		read marker <request
		echo "screen-$marker pid=$$"
		mv request observed
	fi
	sleep .05
done`

func newCoreFixture(t *testing.T, name, script, box string) *coreFixture {
	t.Helper()
	project := t.TempDir()
	program := filepath.Join(project, name)
	if err := os.WriteFile(program, []byte("#!/bin/sh\ncase \"$*\" in *--help*|*--version*) exit 0;; esac\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	env := newTestEnv(t, func(o *testConfigOpts) {
		o.Agents = map[string]any{name: map[string]any{"command": []string{program}, "enabled": true, "sandbox": box}}
	})
	h := startDaemon(t, env)
	s, err := h.dial(t).Open(t.Context(), &protocol.OpenSession{Agent: name, Project: project, Cols: 100, Rows: 24})
	if err != nil {
		t.Fatalf("open: %v\n%s", err, h.output.String())
	}
	f := &coreFixture{env: env, daemon: h, id: s.GetId(), project: project}
	run := filepath.Dir(h.sock)
	files, err := filepath.Glob(filepath.Join(run, "cores", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("core metadata: %v %v", files, err)
	}
	f.metaPath = files[0]
	if err := json.Unmarshal([]byte(readFile(t, f.metaPath)), &f.meta); err != nil {
		t.Fatal(err)
	}
	if f.meta.SessionID != f.id || f.meta.AgentPID <= 0 {
		t.Fatal("unexpected core identity")
	}
	return f
}

func (f *coreFixture) crash(t *testing.T) {
	t.Helper()
	h := f.daemon
	if err := h.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-h.doneCh:
		h.mu.Lock()
		h.exited, h.exitEr = true, err
		h.mu.Unlock()
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit after SIGKILL")
	}
}

func (f *coreFixture) restart(t *testing.T) { t.Helper(); f.daemon = startDaemon(t, f.env) }

func (f *coreFixture) info(t *testing.T) *protocol.SessionInfo {
	t.Helper()
	list, err := f.daemon.dial(t).Sessions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.GetId() == f.id {
			return s
		}
	}
	return nil
}

func awaitCore(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// placeFile writes a file a session's loop waits for under another name
// and moves it into place: the loop reads the file the moment it is there,
// and one written in place is there before its lines.
func placeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path+".tmp", []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func (f *coreFixture) observe(t *testing.T, marker string) {
	t.Helper()
	placeFile(t, filepath.Join(f.project, "request"), marker+"\n")
	awaitCore(t, marker, func() bool {
		b, _ := os.ReadFile(filepath.Join(f.project, "observed"))
		return strings.TrimSpace(string(b)) == marker
	})
}

func (f *coreFixture) assertScreen(t *testing.T, markers ...string) {
	t.Helper()
	if info := f.info(t); info.GetState() != protocol.StateRunning {
		t.Fatalf("after boot: %v", info)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, err := f.daemon.dial(t).AttachStream(ctx, &protocol.Attach{SessionId: f.id, Replay: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	stop := context.AfterFunc(ctx, func() { _ = a.Close() })
	defer stop()
	var screen strings.Builder
	for {
		ev, err := a.Recv()
		if err != nil {
			t.Fatalf("terminal replay: %v, screen %q", err, screen.String())
		}
		screen.WriteString(ev.Snapshot.GetText())
		screen.Write(ev.Data)
		all := true
		for _, m := range markers {
			all = all && strings.Contains(screen.String(), fmt.Sprintf("screen-%s pid=%d", m, f.meta.AgentPID))
		}
		if all {
			return
		}
	}
}

func TestSessionCoreSurvival(t *testing.T) {
	for _, tc := range []struct {
		name     string
		graceful bool
		boots    int
	}{{"SIGKILL", false, 1}, {"SIGTERM", true, 1}, {"ConsecutiveSIGKILL", false, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoreFixture(t, "observer", observingAgent, "")
			f.observe(t, "before")
			tokPath := filepath.Join(filepath.Dir(f.daemon.sock), "sidecar.token")
			token := readFile(t, tokPath)
			markers := []string{"before"}
			for i := range tc.boots {
				if tc.graceful {
					f.daemon.stop(t)
				} else {
					f.crash(t)
				}
				m := fmt.Sprintf("offline-%d", i)
				f.observe(t, m)
				f.restart(t)
				markers = append(markers, m)
				f.assertScreen(t, markers...)
				if readFile(t, tokPath) != token {
					t.Fatal("sidecar token rotated across reattach")
				}
			}
			f.observe(t, "after")
			f.assertScreen(t, "after")
		})
	}
}

func TestSessionCoreJournalRecovery(t *testing.T) {
	for _, intent := range []string{"starting", "stopping", "closing"} {
		t.Run(intent, func(t *testing.T) {
			f := newCoreFixture(t, "observer", observingAgent, "")
			f.crash(t)
			path := filepath.Join(f.env.makoHome, "sessions.v2.json")
			var journal struct {
				Version int                                   `json:"version"`
				Node    string                                `json:"node_id"`
				Records map[string]json.RawMessage            `json:"records"`
				Runs    map[string]map[string]json.RawMessage `json:"runs"`
			}
			if err := json.Unmarshal([]byte(readFile(t, path)), &journal); err != nil {
				t.Fatal(err)
			}
			run := journal.Runs[f.id]
			var execMeta struct {
				RunID string `json:"run_id"`
			}
			if err := json.Unmarshal(run["exec"], &execMeta); err != nil {
				t.Fatalf("unmarshal run.exec: %v", err)
			}
			if string(run["phase"]) != "\"live\"" || execMeta.RunID != f.meta.RunID {
				t.Fatalf("missing live journal: phase=%s run_id=%q want=%q", run["phase"], execMeta.RunID, f.meta.RunID)
			}
			run["phase"], _ = json.Marshal(intent)
			data, err := json.Marshal(journal)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			f.restart(t)
			s := f.info(t)
			if intent == "starting" {
				f.observe(t, "adopted")
				f.assertScreen(t, "adopted")
				return
			}
			if (intent == "closing" && s != nil) || (intent == "stopping" && s.GetState() != protocol.StateStopped) {
				t.Fatalf("after %s: %v", intent, s)
			}
			if _, err := os.Stat(f.metaPath); !os.IsNotExist(err) {
				t.Fatalf("metadata after %s: %v", intent, err)
			}
			awaitCore(t, "child exit", func() bool { return syscall.Kill(f.meta.AgentPID, 0) == syscall.ESRCH })
		})
	}
}

func TestSessionCoreLinger(t *testing.T) {
	f := newCoreFixture(t, "observer", observingAgent, "")
	f.crash(t)
	if err := os.WriteFile(filepath.Join(f.project, "exit-now"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	awaitCore(t, "linger", func() bool {
		var m corewire.Metadata
		b, _ := os.ReadFile(f.metaPath)
		return json.Unmarshal(b, &m) == nil && m.Exited && m.ExitCode == 42
	})
	f.restart(t)
	if s := f.info(t); s.GetState() != protocol.StateStopped || s.GetExitCode() != 42 {
		t.Fatalf("recovered exit: %v", s)
	}
	awaitCore(t, "REAP", func() bool { return syscall.Kill(f.meta.CorePID, 0) == syscall.ESRCH })
}

func TestSessionCoreQuarantine(t *testing.T) {
	f := newCoreFixture(t, "observer", observingAgent, "")
	f.crash(t)
	if err := syscall.Kill(f.meta.CorePID, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(f.meta.CorePID, syscall.SIGCONT)
	start := time.Now()
	f.restart(t)
	if elapsed := time.Since(start); elapsed < 3*time.Second || elapsed > 9*time.Second {
		t.Fatalf("hung core recovery took %s", elapsed)
	}
	if f.info(t).GetState() == protocol.StateRunning {
		t.Fatal("unresponsive core reported running")
	}
	if _, err := os.Stat(f.metaPath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(f.meta.CorePID, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	f.daemon.stop(t)
	f.restart(t)
	f.observe(t, "recovered")
	f.assertScreen(t, "recovered")
}

func TestSessionCoreIdleRSS(t *testing.T) {
	f := newCoreFixture(t, "observer", "exec sleep 90", "")
	pid := strconv.Itoa(f.meta.CorePID)
	out, err := exec.Command("ps", "-o", "rss=", "-p", pid).Output()
	if err != nil {
		t.Skipf("ps RSS unavailable: %v", err)
	}
	kib, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || kib <= 0 {
		t.Skipf("unsupported ps RSS format %q", out)
	}
	if runtime.GOOS == "darwin" {
		fpBytes, err := darwinPhysicalFootprint(pid)
		if err != nil {
			t.Skipf("darwin physical footprint unavailable: %v", err)
		}
		t.Logf("idle mako-core physical footprint %.2f MiB (%d bytes), ps RSS %d KiB",
			float64(fpBytes)/(1024*1024), fpBytes, kib)
		if fpBytes > 8*1024*1024 {
			t.Errorf("idle mako-core physical footprint %d bytes exceeds 8 MiB", fpBytes)
		}
		return
	}
	if runtime.GOOS == "linux" {
		if anonKiB, ok := linuxRssAnonKiB(pid); ok {
			t.Logf("idle mako-core RssAnon %d KiB, ps RSS %d KiB", anonKiB, kib)
			if anonKiB > 6*1024 {
				t.Errorf("idle mako-core RssAnon %d KiB exceeds 6144 KiB", anonKiB)
			}
			if kib > 12*1024 {
				t.Errorf("idle mako-core ps RSS %d KiB exceeds 12288 KiB", kib)
			}
			return
		}
	}
	t.Logf("idle mako-core RSS %d KiB", kib)
	if kib > 8*1024 {
		t.Errorf("idle mako-core RSS %d KiB exceeds 8192 KiB", kib)
	}
}

func linuxRssAnonKiB(pid string) (int, bool) {
	raw, err := os.ReadFile(filepath.Join("/proc", pid, "status"))
	if err != nil {
		return 0, false
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if after, ok := strings.CutPrefix(line, "RssAnon:"); ok {
			fields := strings.Fields(after)
			if len(fields) >= 1 {
				if n, err := strconv.Atoi(fields[0]); err == nil && n >= 0 {
					return n, true
				}
			}
		}
	}
	return 0, false
}

func darwinPhysicalFootprint(pid string) (int64, error) {
	out, err := exec.Command("/usr/bin/footprint", "-f", "bytes", "-p", pid).Output()
	if err == nil {
		for line := range strings.SplitSeq(string(out), "\n") {
			if _, after, ok := strings.Cut(line, "Footprint:"); ok {
				fields := strings.Fields(after)
				if len(fields) >= 2 && fields[1] == "B" {
					if n, perr := strconv.ParseInt(fields[0], 10, 64); perr == nil && n > 0 {
						return n, nil
					}
				}
			}
		}
	}
	vout, verr := exec.Command("/usr/bin/vmmap", "--summary", pid).Output()
	if verr != nil {
		if err != nil {
			return 0, err
		}
		return 0, verr
	}
	for line := range strings.SplitSeq(string(vout), "\n") {
		if !strings.Contains(line, "Physical footprint:") {
			continue
		}
		_, after, _ := strings.Cut(line, "Physical footprint:")
		s := strings.TrimSpace(after)
		if s == "" {
			continue
		}
		unit := s[len(s)-1]
		numStr := strings.TrimSpace(s[:len(s)-1])
		mult := float64(1)
		switch unit {
		case 'K', 'k':
			mult = 1024
		case 'M', 'm':
			mult = 1024 * 1024
		case 'G', 'g':
			mult = 1024 * 1024 * 1024
		case 'B', 'b':
			mult = 1
		default:
			numStr = s
		}
		if v, perr := strconv.ParseFloat(numStr, 64); perr == nil && v > 0 {
			return int64(v * mult), nil
		}
	}
	return 0, fmt.Errorf("could not parse physical footprint")
}

func TestSessionCoreSeatbeltUpgrade(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS Seatbelt")
	}
	if err := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run(); err != nil {
		t.Skipf("Seatbelt unavailable: %v", err)
	}
	const checks = `while :; do
		if test -f check; then
			{ read meta; read sock; } <check
			/bin/cat "$meta" >/dev/null 2>metadata-error; echo $? >metadata-result
			/usr/bin/perl -MIO::Socket::UNIX -e 'my $s=IO::Socket::UNIX->new(Peer=>$ARGV[0],Type=>SOCK_STREAM); die "$!" unless $s' "$sock" 2>socket-error; echo $? >socket-result
			mako-msg list >cli-out 2>cli-error; echo $? >cli-result
			mv check checked
		fi
		sleep .05
	done`
	f := newCoreFixture(t, "claude", checks, "workspace")
	run := filepath.Dir(f.daemon.sock)
	addr, err := corewire.SocketAddr(run, f.id, f.meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		p := func(name string) string { return filepath.Join(f.project, name) }
		_ = os.Remove(p("checked"))
		placeFile(t, p("check"), f.metaPath+"\n"+addr+"\n")
		awaitCore(t, "sandbox checks", func() bool { _, err := os.Stat(p("checked")); return err == nil })
		for _, kind := range []string{"metadata", "socket"} {
			msg := strings.ToLower(readFile(t, p(kind+"-error")))
			if strings.TrimSpace(readFile(t, p(kind+"-result"))) == "0" || (!strings.Contains(msg, "permitted") && !strings.Contains(msg, "permission")) {
				t.Errorf("%s access: %s", kind, msg)
			}
		}
		if strings.TrimSpace(readFile(t, p("cli-result"))) != "0" {
			t.Fatalf("sandbox CLI: %s", readFile(t, p("cli-error")))
		}
	}
	check()
	f.daemon.stop(t)
	upgraded := filepath.Join(t.TempDir(), "mako-core")
	cmd := exec.Command("go", "build", "-ldflags", "-X github.com/ironpark/mako/internal/wire/config.Version=e2e-upgrade", "-o", upgraded, "./cmd/mako-core")
	cmd.Dir = repoRootDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build upgraded helper: %v %s", err, out)
	}
	t.Setenv("MAKO_CORE_BIN", upgraded)
	f.restart(t)
	versions, err := filepath.Glob(filepath.Join(run, "cores", "bin", "mako-core-*"))
	if err != nil || len(versions) != 2 {
		t.Fatalf("upgrade retained builds: %v %v", versions, err)
	}
	if strings.Contains(readFile(t, filepath.Join(run, "clip", "mako-msg")), f.meta.CoreBuild) {
		t.Fatal("helper still points at old build")
	}
	check()
}
