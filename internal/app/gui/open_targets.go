package gui

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (m *model) ensureOpenForwarder() *openforward.Forwarder {
	m.openFwdMu.Lock()
	defer m.openFwdMu.Unlock()
	if m.openForwarder == nil {
		m.openForwarder = openforward.New(openforward.Options{
			Dial: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
				c, err := m.link.client(ctx)
				if err != nil {
					return nil, err
				}
				return c.Tunnel(ctx, &protocol.Tunnel{
					NodeId: nodeID,
					Port:   int32(port),
				})
			},
			IdleTimeout: openforward.DefaultIdleTimeout,
		})
	}
	return m.openForwarder
}

func (m *model) closeOpenTargets() {
	if m == nil {
		return
	}
	m.openFwdMu.Lock()
	fwd := m.openForwarder
	m.openForwarder = nil
	m.openFwdMu.Unlock()
	if fwd != nil {
		_ = fwd.Close()
	}
	openforward.CleanupAllStagedDirs()
}

// openSafeExternal opens raw using test hooks when installed, or
// openforward.OpenWithOS (which strips $BROWSER and sets MAKO_OPEN_ACTIVE=1 so
// Linux xdg-open can never recursively loop back into mako-open).
func (m *model) openSafeExternal(raw string) {
	if raw == "" {
		return
	}
	if m != nil && m.openExternalURL != nil {
		_ = m.openExternalURL(raw)
		return
	}
	openPathMu.RLock()
	hook := openURLHook
	openPathMu.RUnlock()
	if hook != nil {
		go func() { _ = hook(raw) }()
		return
	}
	go func() { _ = openforward.OpenWithOS(context.Background(), raw) }()
}

// watchOpenTargets subscribes to OpenTargetEvent streams from the connected
// daemon so `mako open` and `$BROWSER` invocations inside local or remote
// sessions open on this desktop window (auto-tunneling remote localhost and
// OAuth redirect_uri URLs via openforward.Forwarder and staging remote files
// into a 0700 temp directory).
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
	if target == "" || strings.HasPrefix(target, "-") {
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
			if noTunnel || m.onThisMachine(origin) || m.canTransfer(origin) != nil {
				m.openSafeExternal(target)
				return
			}
			where := nodeName(m.sessions.peekNodes(), origin)
			if where == "" {
				where = strings.TrimSpace(ev.GetOriginNodeName())
			}
			fwd := m.ensureOpenForwarder()
			go func() {
				fwdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				res, err := fwd.ForwardURL(fwdCtx, "", origin, target, false)
				cancel()
				m.post(func() {
					if err != nil {
						if m.toaster != nil {
							m.toaster.Push(ui.Toast(Tf("Could not open %s", target), nodeErr(err)).Destructive())
						}
						return
					}
					if res.Tunneled && m.toaster != nil {
						body := Tf("localhost:%d here reaches it.", res.LocalPort)
						if res.LocalPort != res.RemotePort {
							body = Tf("Port %d is taken here; localhost:%d reaches it.", res.RemotePort, res.LocalPort)
						}
						m.toaster.Push(ui.Toast(Tf("Port %d of %s is forwarded", res.RemotePort, where), body))
					}
					m.openSafeExternal(res.URL)
				})
			}()
		})

	case protocol.OpenKindFile:
		m.post(func() {
			if m.onThisMachine(origin) {
				m.openSafeExternal(target)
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
					if openforward.IsSafeRemoteFile(stagedPath) {
						m.openSafeExternal(stagedPath)
						return
					}
					revealPathAsync(stagedPath)
					if m.toaster != nil {
						m.toaster.Push(ui.Toast(Tf("Saved %s", name), T("Shown in the file manager rather than run directly.")))
					}
				})
			}()
		})
	}
}
