package gui

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// asked is a request a fake daemon was asked, to reply to or to hang up on.
type asked struct {
	*protocol.Envelope
	reply  func(protocol.Type, proto.Message)
	hangUp func()
}

// answeredModel is a window linked to a daemon that answers each request
// by answer, called on a goroutine of its own so that it may hold a reply
// back. The test's goroutine is the UI's: run runs what the window hands
// it until done holds.
func answeredModel(t *testing.T, answer func(asked)) (m *model, run func(what string, done func() bool)) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fake daemon test runs on unix")
	}
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	dir, err := os.MkdirTemp("", "mk-ans") // short enough for a socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	self := &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var mu sync.Mutex
				for {
					env, err := protocol.ReadFrame(c)
					if err != nil {
						return
					}
					reply := func(typ protocol.Type, msg proto.Message) {
						if e, err := protocol.Encode(typ, env.GetId(), msg); err == nil {
							mu.Lock()
							defer mu.Unlock()
							_ = protocol.WriteFrame(c, e, false)
						}
					}
					if env.Type() == protocol.TypeHello {
						reply(protocol.TypeWelcome, &protocol.Welcome{Node: self})
						continue
					}
					go answer(asked{env, reply, func() { _ = c.Close() }})
				}
			}()
		}
	}()
	m = newModel(&config.Config{NodeID: "local"}, "")
	ui := make(chan func(), 1024)
	m.post = func(fn func()) { ui <- fn }
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	m.link.setDaemon(sock)
	m.link.setLinked(true)
	t.Cleanup(func() {
		m.link.hangUp()
		m.shutdown()
	})
	return m, func(what string, done func() bool) {
		t.Helper()
		late := time.After(10 * time.Second)
		for !done() {
			select {
			case fn := <-ui:
				fn()
			case <-late:
				t.Fatal("timed out waiting for " + what)
			}
		}
	}
}
