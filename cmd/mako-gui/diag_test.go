package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui/inspect"
)

func TestAnIncidentIsTheCollectorBusyOrTheCoresKept(t *testing.T) {
	at := time.Unix(0, 0)
	prev := diagReading{at: at}
	busy := diagReading{at: at.Add(time.Minute), gcs: 41 * 60, gcCPU: 0.6 * 7 * 60, userCPU: 0.4 * 7 * 60}
	if d := busy.since(prev); !d.troubled() || d.gcRate != 41 || d.cores < 6.9 {
		t.Fatalf("the collector at 41 a second on 7 cores is no incident: %+v", d)
	}
	calm := diagReading{at: at.Add(time.Minute), gcs: 60, gcCPU: 1, userCPU: 20, frames: 120}
	if d := calm.since(prev); d.troubled() || d.fps != 2 {
		t.Fatalf("a calm minute is an incident: %+v", d)
	}
}

func TestPruneKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"heap-20261030-100000.pb.gz", "heap-20261030-110000.pb.gz", "heap-20261030-120000.pb.gz"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	prune(dir, "heap-*.pb.gz", 2)
	left, _ := filepath.Glob(filepath.Join(dir, "heap-*"))
	if len(left) != 2 || filepath.Base(left[0]) != "heap-20261030-110000.pb.gz" {
		t.Fatal(left)
	}
}

func TestTheFootprintIsRead(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	if f := footprint(); f < 1<<20 {
		t.Fatalf("footprint %d bytes", f)
	}
	path := filepath.Join(t.TempDir(), "footprint.txt")
	footprintReport(path)
	if b, err := os.ReadFile(path); err != nil || len(b) == 0 {
		t.Fatal("no footprint report", err)
	}
}

func TestTheAtlasLineTellsPagesApart(t *testing.T) {
	gpu := ggfx.DebugInfo{
		AtlasPages: []ggfx.AtlasPage{
			{Width: 1024, Height: 1024, Bytes: 4 << 20, UsedPixels: 1 << 18, Images: 3},
			{Width: 4096, Height: 4096, Bytes: 64 << 20, UsedPixels: 4 << 20, Images: 40, Source: true},
		},
		Isolated: ggfx.AtlasPage{Bytes: 80 << 20, Images: 2},
	}
	want := "2 pages 68.0 MB, 25% used; 4096x4096s 25% 40 1024x1024 25% 3; own 80.0 MB in 2"
	if got := atlasLine(gpu); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestTheDirtiersLineNamesTheMostFirst(t *testing.T) {
	got := dirtiersLine(map[string]int64{
		"dirty(signal) github.com/ironpark/mako/internal/gui.a": 3,
		"dirty(anim) github.com/ironpark/ggui/ui.b":             9,
		"dirty(repaint) c": 1,
	}, 2)
	if want := "dirty(anim) ggui/ui.b=9 dirty(signal) mako/internal/gui.a=3"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestTheTexturesLineTellsKindsApart(t *testing.T) {
	got := texturesLine(inspect.TextureBytes{Layers: 78 << 20, Icons: 1 << 19}, 78<<20)
	want := "layers 78.0 MB, backbuffer 0.0 MB, path masks 0.0 MB, icons 0.5 MB, images 0.0 MB, stencils 0.0 MB; screen 78.0 MB"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestTheLayersLineNamesWhoMadeTheMost(t *testing.T) {
	got := layersLine([]inspect.LayerUse{
		{Site: "github.com/ironpark/ggui/widget.(*OpacityWidget).Paint @composite.go:211", Bytes: 52 << 20, Images: 1, MadeBytes: 104 << 20, Made: 2},
		{Site: "github.com/ironpark/ggui.(*Canvas).ClipRounded @paint.go:400", MadeBytes: 1 << 20, Made: 3},
		{Site: "none made", Made: 0},
	}, 5)
	want := "ggui/widget.(*OpacityWidget).Paint @composite.go:211 now 52.0 MB in 1, made 104.0 MB in 2; ggui.(*Canvas).ClipRounded @paint.go:400 now 0.0 MB in 0, made 1.0 MB in 3"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestDiagnoseDirWritesStatsAndStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		diagnoseDir(ctx, dir, 5*time.Millisecond, 5*time.Millisecond)
	}()

	logPath := filepath.Join(dir, "stats.log")
	deadline := time.Now().Add(2 * time.Second)
	var content string
	for {
		data, err := os.ReadFile(logPath)
		content = string(data)
		if err == nil && strings.Contains(content, "# mako-gui ") && strings.Contains(content, "\n# idle: longest ") {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("stats.log was not populated in time (err=%v, data=%q)", err, content)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("diagnoseDir did not stop on context cancellation")
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var headerFields []string
	var metricsIdx int = -1
	for i, line := range lines {
		if strings.HasPrefix(line, "# time ") {
			headerFields = strings.Fields(strings.TrimPrefix(line, "# "))
		}
		if metricsIdx < 0 && strings.HasPrefix(line, "20") {
			metricsIdx = i
		}
	}
	if len(headerFields) == 0 || headerFields[len(headerFields)-1] != "longest_idle_s" {
		t.Fatalf("header missing trailing longest_idle_s column: %v", headerFields)
	}
	if metricsIdx < 0 || metricsIdx+1 >= len(lines) {
		t.Fatalf("missing metrics row or following # idle line in stats.log:\n%s", string(data))
	}
	rowFields := strings.Fields(lines[metricsIdx])
	if len(rowFields) != len(headerFields) {
		t.Fatalf("metrics row has %d fields, header has %d:\nheader: %v\nrow:    %v", len(rowFields), len(headerFields), headerFields, rowFields)
	}
	idleLine := lines[metricsIdx+1]
	if !strings.HasPrefix(idleLine, "# idle: longest ") || !strings.Contains(idleLine, ", now ") || !strings.Contains(idleLine, "/1 min (") || !strings.HasSuffix(idleLine, ") >=2s") {
		t.Fatalf("unexpected # idle line right below metrics row: %q", idleLine)
	}
}

func TestOpenStatsLogAppendAndTruncate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stats.log")

	f := openStatsLog(path)
	if f == nil {
		t.Fatal("openStatsLog failed")
	}
	_, _ = f.WriteString("first\n")
	f.Close()

	f = openStatsLog(path)
	if f == nil {
		t.Fatal("second openStatsLog failed")
	}
	_, _ = f.WriteString("second\n")
	f.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "first\nsecond\n" {
		t.Fatalf("append got %q, want %q", string(data), "first\nsecond\n")
	}

	big := make([]byte, statsLogMax+1)
	if err := os.WriteFile(path, big, 0o600); err != nil {
		t.Fatal(err)
	}
	f = openStatsLog(path)
	if f == nil {
		t.Fatal("truncate openStatsLog failed")
	}
	_, _ = f.WriteString("fresh\n")
	f.Close()

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "fresh\n" {
		t.Fatalf("truncate got %d bytes (%q), want %q", len(data), string(data), "fresh\n")
	}
}
