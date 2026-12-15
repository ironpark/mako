package gui

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// watchOpenTargets subscribes to OpenTargetEvent streams from the connected
// daemon so `mako open` and `$BROWSER` invocations inside local or remote
// sessions open on this desktop window (auto-tunneling remote localhost URLs
// and staging remote files into a 0700 temp directory).
func (m *model) watchOpenTargets(ctx context.Context) {
	for ctx.Err() == nil {
		wait := time.Second
		if m.link.isLinked() {
			if c, err := m.link.client(ctx); err == nil {
				err = c.WatchOpenTargets(ctx, &protocol.WatchOpenTargets{}, nil, func(ev *protocol.OpenTargetEvent) {
					m.handleOpenTargetEvent(ctx, c, ev)
				})
				switch {
				case protocol.HasCode(err, protocol.CodeUnsupported):
					wait = time.Minute
				default:
					m.link.lost(c, err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (m *model) handleOpenTargetEvent(ctx context.Context, c *client.Client, ev *protocol.OpenTargetEvent) {
	if m == nil || m.post == nil || ev == nil {
		return
	}
	target := strings.TrimSpace(ev.GetTarget())
	if target == "" {
		return
	}
	origin := strings.TrimSpace(ev.GetOriginNodeId())

	switch ev.GetKind() {
	case protocol.OpenKindURL:
		if !openforward.IsSafeRemoteURL(target) {
			return
		}
		noTunnel := ev.GetNoTunnel()
		m.post(func() {
			if noTunnel {
				m.openExternal(target)
				return
			}
			m.openWeb(origin, target)
		})

	case protocol.OpenKindFile:
		m.post(func() {
			if m.onThisMachine(origin) {
				m.openExternal(target)
				return
			}
			tempRoot := m.openTempDir
			name := baseName(target)
			go func() {
				dlCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				stagedPath, err := openforward.DownloadRemoteFile(dlCtx, c, origin, target, tempRoot, 0)
				cancel()
				m.post(func() {
					if err != nil {
						if m.toaster != nil {
							m.toaster.Push(ui.Toast(Tf("Could not open %s", name), nodeErr(err)).Destructive())
						}
						return
					}
					m.openExternal(stagedPath)
				})
			}()
		})
	}
}
