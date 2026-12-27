package gui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

// The new sessions not started yet are written to a file of this window's
// own, so that they, and what is typed in them, outlast it: a window started
// again, or one that crashed, has them back in their tabs.

const (
	launchesFile = "new-sessions.json"
	// launchSave is how long the new sessions wait, after a change, to be
	// written, and launchRetry how long after a write that failed.
	launchSave  = 400 * time.Millisecond
	launchRetry = 10 * time.Second
)

// launchesFileFor is the name of the file of a window started with the
// -daemon address addr. Windows of different addresses run side by side
// under one MAKO_HOME (instanceID), and each writes its own.
func launchesFileFor(addr string) string {
	if addr == "" {
		return launchesFile
	}
	sum := sha256.Sum256([]byte(addr))
	return "new-sessions-" + hex.EncodeToString(sum[:8]) + ".json"
}

// savedLaunch is a new session as the file has it: Key is the layout its tab
// is in, and Marks what is drawn on the images attached, by their paths.
type savedLaunch struct {
	Key   string                `json:"key"`
	Form  newSession            `json:"form"`
	Marks map[string]savedMarks `json:"marks,omitempty"`
}

// savedMarks is a markedImage as the file has it, without its undo history.
type savedMarks struct {
	Items []annotate.Item `json:"items"`
	Size  ggui.Size       `json:"size"`
	Sum   []byte          `json:"sum"`
}

// launchFile is where the new sessions are written. UI goroutine, but for
// failed.
type launchFile struct {
	name   string      // in the configuration folder; "" keeps none
	path   string      // "" until they were read back, as writing before would lose them
	last   []byte      // as given to writer last
	failed atomic.Bool // whether the last write did not reach the disk
	timer  *time.Timer // the save to come
	writer fileWriter
}

// saveLaunchesIn writes the new sessions down after a pause, begun again by
// each call.
func (m *model) saveLaunchesIn(pause time.Duration) {
	post := m.post
	if post == nil {
		return // not started, as in a test
	}
	m.launches.stopTimer()
	m.launches.timer = time.AfterFunc(pause, func() { post(m.saveLaunches) })
}

func (f *launchFile) stopTimer() {
	if f.timer != nil {
		f.timer.Stop()
	}
}

// saveLaunches writes the new sessions down now, if they changed or the last
// write failed.
func (m *model) saveLaunches() {
	f := &m.launches
	f.stopTimer()
	if f.path == "" {
		return
	}
	saved := []savedLaunch{}
	for _, id := range m.sessions.launchIDs() {
		if key := m.findLayoutOfTab(id); key != "" {
			l := m.sessions.peekLaunch(id)
			form := signal.Peek(l.Form)
			saved = append(saved, savedLaunch{Key: key, Form: form, Marks: l.marks.saved(form.Attached)})
		}
	}
	body, err := json.Marshal(saved)
	if err != nil {
		log.Printf("mako: save new sessions: %v", err)
		return
	}
	if bytes.Equal(body, f.last) && !f.failed.Load() {
		return
	}
	f.last = body
	f.writer.write(f.path, body)
}

// restoreLaunches opens the new sessions written down, behind the tabs shown.
// One whose space is gone goes to the layout shown.
func (m *model) restoreLaunches() {
	if m.launches.name == "" {
		return
	}
	path, err := configFile(m.launches.name)
	if err != nil {
		return
	}
	post := m.post
	m.launches.writer.wrote = func(err error) {
		m.launches.failed.Store(err != nil)
		if err != nil && post != nil {
			post(func() { m.saveLaunchesIn(launchRetry) })
		}
	}
	saved, err := readLaunches(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		m.launches.last = []byte("[]") // no file says there are none
	case err != nil:
		log.Printf("mako: read new sessions: %v", err)
		aside, err := setAside(path)
		if err != nil {
			log.Printf("mako: new sessions are not saved, to leave %s as it is: %v", path, err)
			return
		}
		log.Printf("mako: the unread new sessions are kept in %s", aside)
	}
	m.launches.path = path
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
		id, l := m.sessions.nextLaunch(s.Form)
		l.marks.restore(s.Marks, s.Form.Attached)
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

func readLaunches(path string) ([]savedLaunch, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var saved []savedLaunch
	if err := json.Unmarshal(raw, &saved); err != nil {
		return nil, err
	}
	return saved, nil
}

// setAside renames the file at path, which could not be read, so that the
// next write does not replace it, and gives its new path.
func setAside(path string) (string, error) {
	aside := strings.TrimSuffix(path, ".json") + time.Now().Format(".unread-20060102-150405.000000000") + ".json"
	return aside, os.Rename(path, aside)
}

// forgetLaunch lets go of new session's tab id, started or closed.
func (m *model) forgetLaunch(id string) {
	m.sessions.deleteLaunch(id)
	m.saveLaunches()
}

// saved is what is drawn on the images at paths, nil for nothing.
func (k *imageMarks) saved(paths []string) map[string]savedMarks {
	var out map[string]savedMarks
	for _, p := range paths {
		if !k.has(p) {
			continue
		}
		if out == nil {
			out = map[string]savedMarks{}
		}
		img := k.images[p]
		out[p] = savedMarks{Items: img.items(), Size: img.size, Sum: img.sum[:]}
	}
	return out
}

// restore draws what saved has on the images at paths.
func (k *imageMarks) restore(saved map[string]savedMarks, paths []string) {
	for _, p := range paths {
		if s, ok := saved[p]; ok {
			img := k.of(p)
			img.size = s.Size
			copy(img.sum[:], s.Sum)
			signal.Set(img.history, annotate.HistoryOf(s.Items))
		}
	}
}
