package daemon

import (
	"context"
	"errors"
	"log/slog"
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
	if err := d.attachments.update(d.dir, func([]keptAttachment) []keptAttachment {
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
	left, err := new(attachmentStore).all(d.dir)
	if err != nil || len(left) != 2 || left[0].Branch != "new" || left[1].Branch != "offline" {
		t.Errorf("left %v, %v", left, err)
	}
}
