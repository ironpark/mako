package gui

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

// The new sessions not started yet are written to a file of this window's
// own, so that they, and what is typed in them, outlast it: a window started
// again, or one that crashed, has them back in their tabs.

const launchesFile = "new-sessions.json"

// savedLaunch is a new session as the file has it: Key is the layout its tab
// is in.
type savedLaunch struct {
	Key  string     `json:"key"`
	Form newSession `json:"form"`
}

// launchFile is where the new sessions are written: nowhere until they were
// read back, as writing before would lose them.
type launchFile struct {
	path   string
	last   []byte // as written last
	writer fileWriter
}

// saveLaunches writes the new sessions down, if they changed.
func (m *model) saveLaunches() {
	if m.launches.path == "" {
		return
	}
	saved := []savedLaunch{}
	for _, id := range m.sessions.launchIDs() {
		if key := m.findLayoutOfTab(id); key != "" {
			saved = append(saved, savedLaunch{Key: key, Form: signal.Peek(m.sessions.peekLaunch(id).Form)})
		}
	}
	body, err := json.Marshal(saved)
	if err != nil || bytes.Equal(body, m.launches.last) {
		return
	}
	m.launches.last = body
	m.launches.writer.write(m.launches.path, body)
}

// restoreLaunches opens the new sessions written down, behind the tabs shown.
// One whose space is gone goes to the layout shown.
func (m *model) restoreLaunches() {
	dir, err := config.Dir()
	if err != nil || dir == "" {
		return
	}
	m.launches.path = filepath.Join(dir, launchesFile)
	raw, err := os.ReadFile(m.launches.path)
	if err != nil {
		m.launches.last = []byte("[]") // no file says there are none
		return
	}
	var saved []savedLaunch
	if json.Unmarshal(raw, &saved) != nil {
		return
	}
	set := m.spacesNow()
	for _, s := range saved {
		space := keySpace(s.Key)
		if spaceIndex(set.Spaces, space) < 0 && (space != allSpaceID || !set.hasSpace(allSpace)) {
			s.Key = m.ws.layoutKey
		}
		s.Form.Attached = slices.DeleteFunc(s.Form.Attached, func(path string) bool {
			_, err := os.Stat(path)
			return err != nil
		})
		id, _ := m.sessions.nextLaunch(s.Form)
		m.editLayoutForKey(s.Key, func(root *layoutNode) int {
			g := root.groups()[0]
			g.Tabs = append(g.Tabs, id)
			if g.Active == "" {
				g.Active = id
			}
			return 0
		})
	}
}

// forgetLaunch lets go of new session's tab id, started or closed.
func (m *model) forgetLaunch(id string) {
	m.sessions.deleteLaunch(id)
	m.saveLaunches()
}
