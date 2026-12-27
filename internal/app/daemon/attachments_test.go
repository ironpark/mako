package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestAttachedFilesAreTakenAwayInTime(t *testing.T) {
	now := time.Now()
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	at := func(branch string, age time.Duration) keptAttachment {
		return keptAttachment{forge.Attachment{Repo: "me/app", Branch: branch}, now.Add(-age)}
	}
	if err := d.attachments.update(d.dir, d.log, func([]keptAttachment) []keptAttachment {
		return []keptAttachment{at("new", time.Hour), at("old", 25*time.Hour), at("offline", 25*time.Hour), at("lost", 31*24*time.Hour)}
	}); err != nil {
		t.Fatal(err)
	}
	var asked []string
	d.detachOld(t.Context(), now, func(_ context.Context, a forge.Attachment) error {
		asked = append(asked, a.Branch)
		if a.Branch != "old" {
			return errors.New("no answer")
		}
		return nil
	})
	if len(asked) != 3 {
		t.Errorf("took away %q", asked)
	}
	// Read afresh, as after a restart.
	left, err := new(attachmentStore).all(d.dir, d.log)
	if err != nil || len(left) != 2 || left[0].Branch != "new" || left[1].Branch != "offline" {
		t.Errorf("left %v, %v", left, err)
	}
}

func TestDetachOldStopsOnCanceledContextAndRecoversCorruptStore(t *testing.T) {
	now := time.Now()
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	old := keptAttachment{forge.Attachment{Repo: "me/app", Branch: "mako-attachments/0123456789abcdef"}, now.Add(-31 * 24 * time.Hour)}
	if err := d.attachments.update(d.dir, d.log, func([]keptAttachment) []keptAttachment { return []keptAttachment{old} }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := 0
	d.detachOld(ctx, now, func(context.Context, forge.Attachment) error {
		called++
		return ctx.Err()
	})
	if called != 0 {
		t.Fatalf("detach called %d times on canceled context", called)
	}
	left, err := d.attachments.all(d.dir, d.log)
	if err != nil || len(left) != 1 {
		t.Fatalf("canceled detach dropped expired entry: left=%v err=%v", left, err)
	}

	// Corrupt attachments.json should be moved aside rather than wedging future attaches.
	if err := os.WriteFile(filepath.Join(d.dir, attachmentsFile), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.attachments.update(d.dir, d.log, func(kept []keptAttachment) []keptAttachment {
		return append(kept, old)
	}); err != nil {
		t.Fatalf("corrupt store wedged update: %v", err)
	}
	if backups, _ := filepath.Glob(filepath.Join(d.dir, "attachments.unread-*.json")); len(backups) != 1 {
		t.Fatalf("expected 1 backup file, got %q", backups)
	}
}
