package gui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/pkg/fsutil"
)

// fileWriter keeps a JSON file of the window's: load reads it back as the
// window starts, and write writes it off the UI goroutine, as a synced
// write can take a while. One goroutine writes at a time, the writes in
// the order asked for, and of those asked for while one is under way only
// the latest: an older one landing last would leave the file behind the
// window.
//
// A file load could not read is the user's still, and is not written over:
// the first write moves it aside, and none is made while it cannot be.
type fileWriter struct {
	what string // for the log
	// unread is the file load could not read, until tellUnread told of it,
	// and aside where the first write moves it, "" for nothing to move,
	// which load sets and the writes have from then.
	unread *unreadFile
	aside  string
	mu     sync.Mutex
	// stuck, when set, is told on the writer's goroutine that the file
	// could not be moved aside, once.
	stuck func(error)
	// writing is set while a goroutine writes, and next is the file it
	// writes after, the latest asked for.
	writing bool
	next    *pendingWrite
	wg      sync.WaitGroup // writes still reaching disk
	// wrote, when set, is told on that goroutine how each write went.
	wrote func(error)
}

// pendingWrite is a file to write.
type pendingWrite struct {
	path string
	body []byte
}

// unreadFile is a file of the window's that is there but could not be read.
type unreadFile struct {
	path, aside string // where it is, and where the first write moves it
	err         error
}

// load reads the JSON file at path into v and gives its bytes, nil for no
// file, which leaves v as it is. One that is there but cannot be read, or
// holds what v does not take, is an error, v then holding what could be
// read of it. Called before the first write.
func (w *fileWriter) load(path string, v any) ([]byte, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(body, v)
	}
	if err != nil {
		w.aside = strings.TrimSuffix(path, ".json") + time.Now().Format(".unread-20060102-150405.000000000") + ".json"
		w.unread = &unreadFile{path: path, aside: w.aside, err: err}
		log.Printf("mako: read %s: %v; the file is kept, as %s once the window writes its own", w.what, err, w.aside)
	}
	return body, err
}

// save writes p, once the file load could not read is out of its way.
func (w *fileWriter) save(p *pendingWrite) error {
	if w.aside != "" {
		if err := os.Rename(p.path, w.aside); err != nil && !errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("not written, to leave the file there as it is: %w", err)
			w.mu.Lock()
			stuck := w.stuck
			w.stuck = nil
			w.mu.Unlock()
			if stuck != nil {
				stuck(err)
			}
			return err
		}
		w.aside = ""
	}
	return writeWindowFile(p.path, p.body)
}

// tellUnread tells the user of the file w could not read, if there is one,
// and where it is kept. UI goroutine.
func (m *model) tellUnread(w *fileWriter) {
	f := w.unread
	if f == nil {
		return
	}
	w.unread = nil
	name := filepath.Base(f.path)
	m.toast(ui.Toast(Tf("Could not read %s", name),
		Tf("%v. Mako starts without it, and keeps the file as %s before it saves its own.", f.err, filepath.Base(f.aside))).
		Duration(0).Destructive())
	post := m.post
	if post == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stuck = func(err error) {
		post(func() { m.toast(ui.Toast(Tf("Could not save %s", name), err.Error()).Duration(0).Destructive()) })
	}
}

// write writes body to path on a goroutine.
func (w *fileWriter) write(path string, body []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.next = &pendingWrite{path, body}
	if w.writing {
		return
	}
	w.writing = true
	w.wg.Go(func() {
		for {
			w.mu.Lock()
			p := w.next
			w.next = nil
			if p == nil {
				w.writing = false
				w.mu.Unlock()
				return
			}
			w.mu.Unlock()
			err := w.save(p)
			if err != nil {
				log.Printf("mako: save %s: %v", w.what, err)
			}
			if w.wrote != nil {
				w.wrote(err)
			}
		}
	})
}

// wait returns once every write asked for has reached disk.
func (w *fileWriter) wait() { w.wg.Wait() }

// fileWriters are those of the files the window keeps, a chat's aside.
func (m *model) fileWriters() []*fileWriter {
	return []*fileWriter{m.prefsWriter, &m.ws.writer, m.web.writer, &m.launches.writer, m.titleCache.writer}
}

// writeWindowFile writes a file of the window's at path, making its folder
// if need be, whole: a crash, or the window read meanwhile, finds the old
// file or the new, never half of one.
func writeWindowFile(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.Write(path, body)
}
