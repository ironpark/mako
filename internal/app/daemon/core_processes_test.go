package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/corewire"
)

func TestListAndKillCoreProcesses(t *testing.T) {
	dir := t.TempDir()
	runDir, err := makoenv.RunDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	coresDir := filepath.Join(runDir, "cores")
	if err := os.MkdirAll(coresDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write a live metadata entry pointing to the current test process PID (guaranteed alive),
	// and an exited entry that must be filtered out.
	liveSessID := "sess-live-core"
	liveRunID := "0123456789abcdef"
	key, err := corewire.FileKey(liveSessID, liveRunID)
	if err != nil {
		t.Fatal(err)
	}
	liveMeta := corewire.Metadata{
		ProtoVersion:  corewire.ProtoVersion,
		CoreBuild:     "deadbeef1234",
		CoreVersion:   "0.18.1-test",
		SessionID:     liveSessID,
		RunID:         liveRunID,
		Role:          "pty",
		Mode:          corewire.ModePTY,
		CorePID:       os.Getpid(),
		CoreStartedNS: time.Now().UnixNano(),
		AgentPID:      4242,
		Token:         "tok",
	}
	if err := corewire.WriteMetadataAtomic(filepath.Join(coresDir, key+".json"), liveMeta); err != nil {
		t.Fatal(err)
	}

	exitedKey, err := corewire.FileKey("sess-exited", "fedcba9876543210")
	if err != nil {
		t.Fatal(err)
	}
	exitedMeta := corewire.Metadata{
		ProtoVersion: corewire.ProtoVersion,
		CoreBuild:    "oldbuild",
		SessionID:    "sess-exited",
		RunID:        "fedcba9876543210",
		Role:         "pty",
		Mode:         corewire.ModePTY,
		CorePID:      os.Getpid(),
		Exited:       true,
	}
	if err := corewire.WriteMetadataAtomic(filepath.Join(coresDir, exitedKey+".json"), exitedMeta); err != nil {
		t.Fatal(err)
	}

	d := &Daemon{dir: dir}
	recs := d.scanCoreMetas()
	if len(recs) != 2 {
		t.Fatalf("scanCoreMetas len = %d, want 2", len(recs))
	}

	var liveCount int
	for _, rec := range recs {
		if rec.meta.Exited || !coreProcessAlive(rec.meta.CorePID) {
			continue
		}
		liveCount++
		if rec.meta.CoreVersion != "0.18.1-test" || rec.meta.CoreBuild != "deadbeef1234" {
			t.Fatalf("unexpected version/build: %+v", rec.meta)
		}
	}
	if liveCount != 1 {
		t.Fatalf("liveCount = %d, want 1", liveCount)
	}
}
