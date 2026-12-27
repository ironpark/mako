package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	attachmentsFile  = "attachments.json"
	attachmentsEvery = time.Hour
	// attachmentsGiveUp is when a branch that can't be taken away is let
	// be, as one of a repository the user has no part in any more.
	attachmentsGiveUp = 30 * 24 * time.Hour
)

// attachmentStore remembers the branches files were attached on
// (forge.Attach) until they are taken away, over restarts too.
type attachmentStore struct{ mu sync.Mutex }

type keptAttachment struct {
	forge.Attachment
	At time.Time `json:"at"`
}

// update changes what is kept in dir as change says.
func (s *attachmentStore) update(dir string, log *slog.Logger, change func([]keptAttachment) []keptAttachment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept, err := readAttachments(dir, log)
	if err != nil {
		return err
	}
	b, err := json.Marshal(change(kept))
	if err != nil {
		return err
	}
	return fsutil.WriteMode(filepath.Join(dir, attachmentsFile), b, 0o600)
}

func (s *attachmentStore) all(dir string, log *slog.Logger) ([]keptAttachment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readAttachments(dir, log)
}

func readAttachments(dir string, log *slog.Logger) ([]keptAttachment, error) {
	path := filepath.Join(dir, attachmentsFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var kept []keptAttachment
	if err := json.Unmarshal(b, &kept); err != nil {
		backup := filepath.Join(dir, fmt.Sprintf("attachments.unread-%d.json", time.Now().UnixNano()))
		if rerr := os.Rename(path, backup); rerr != nil {
			return nil, fmt.Errorf("parse %s: %w (backup rename failed: %v)", path, err, rerr)
		}
		if log != nil {
			log.Warn("moved unreadable attachments store aside", "path", path, "backup", backup, "err", err)
		}
		return nil, nil
	}
	return kept, nil
}

// attachFilesLocal makes files of this node readable to an agent on a clone of a
// repository, and replies with what to tell it of them. Without onBranch only
// what fits in a message is taken.
func (d *Daemon) attachFilesLocal(ctx context.Context, r *protocol.ForgeRun, onBranch bool) (*protocol.GitResult, error) {
	if !onBranch {
		note, err := forge.Attach(ctx, r.GetRoot(), r.GetPaths(), nil)
		return &protocol.GitResult{Output: note}, err
	}
	note, err := forge.Attach(ctx, r.GetRoot(), r.GetPaths(), func(a forge.Attachment) error {
		return d.attachments.update(d.dir, d.log, func(kept []keptAttachment) []keptAttachment {
			return append(kept, keptAttachment{a, time.Now()})
		})
	})
	return &protocol.GitResult{Output: note}, err
}

// expireAttachments takes the branches of attached files away in time.
func (d *Daemon) expireAttachments(ctx context.Context) {
	tick := time.NewTicker(attachmentsEvery)
	defer tick.Stop()
	for {
		d.detachOld(ctx, time.Now(), forge.Detach)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (d *Daemon) detachOld(ctx context.Context, now time.Time, detach func(context.Context, forge.Attachment) error) {
	kept, err := d.attachments.all(d.dir, d.log)
	if err != nil {
		d.log.Warn("could not read which files are attached", "err", err)
		return
	}
	var gone []forge.Attachment
	for _, a := range kept {
		if ctx.Err() != nil {
			break
		}
		age := now.Sub(a.At)
		if age < forge.AttachedFor {
			continue
		}
		if err := detach(ctx, a.Attachment); err != nil {
			if ctx.Err() != nil {
				break
			}
			d.log.Warn("could not take attached files away", "repo", a.Repo, "branch", a.Branch, "err", err)
			if age < attachmentsGiveUp {
				continue
			}
		}
		gone = append(gone, a.Attachment)
	}
	if len(gone) == 0 {
		return
	}
	if err := d.attachments.update(d.dir, d.log, func(kept []keptAttachment) []keptAttachment {
		return slices.DeleteFunc(kept, func(a keptAttachment) bool { return slices.Contains(gone, a.Attachment) })
	}); err != nil {
		d.log.Warn("could not note attached files taken away", "err", err)
	}
}
