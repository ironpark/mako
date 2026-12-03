package gui

import (
	"context"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/termview"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// followLink follows a link in session id's terminal, whose program is in
// cwd if it said so.
func (m *model) followLink(id, target, cwd string) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	if termview.IsURL(target) && !isFileURL(target) {
		m.openWeb(s.GetNodeId(), target)
		return
	}
	targetGOOS := runtime.GOOS
	if !m.onThisMachine(s.GetNodeId()) {
		if pathSep(s.GetProject()) == `\` {
			targetGOOS = "windows"
		} else {
			targetGOOS = "unix"
		}
	}
	p, line := termview.LinkPathForOS(target, targetGOOS)
	if p == "" {
		return
	}
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `\\`) && !filepath.IsAbs(p) && !path.IsAbs(p) && !winDrive(p) {
		base := cwd
		if base == "" {
			base = s.GetProject()
		}
		if base == "" {
			p = "~/" + p
		} else {
			p = resolvePath(base, p)
		}
	}
	node := s.GetNodeId()
	// A byte of it says the file is there, and where ~ is on its node.
	req := &protocol.ReadFile{NodeId: m.remoteID(node), Path: p, Max: 1}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.File, error) {
		return c.ReadFile(ctx, req)
	}, func(f *protocol.File, err error) {
		if err != nil {
			m.toaster.Push(ui.Toast(Tf("Could not open %s", baseName(p)), nodeErr(err)).Destructive())
			return
		}
		it := fileItem{Key: dirKey(node, f.GetPath()), Node: node, Path: f.GetPath(), Name: baseName(f.GetPath())}
		m.openItem(it, line)
	})
}
