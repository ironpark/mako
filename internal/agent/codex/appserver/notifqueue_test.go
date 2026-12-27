package appserver

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
)

// A consumer that waits for a reply of its own does not take notifications
// meanwhile. What came first is what ends its turn.
func TestClientKeepsNotificationsWhileTheConsumerWaits(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		call := goCall(t.Context(), c, "thread/resume")
		req := p.recv(t)
		want := []string{"turn/completed"}
		p.send(t, map[string]any{"method": "turn/completed"})
		for i := range 1000 {
			want = append(want, fmt.Sprintf("item/%d", i))
			p.send(t, map[string]any{"method": want[i+1]})
		}
		p.send(t, map[string]any{"id": req.ID, "result": map[string]any{"echo": "thread/resume"}})
		if res := await(t, call); res.err != nil {
			t.Fatal(res.err)
		}
		for i, m := range want {
			if n := await(t, c.Notifications()); n.Method != m {
				t.Fatalf("notification %d is %q, want %q", i, n.Method, m)
			}
		}
		// What comes before the connection drops is still handed out.
		p.send(t, map[string]any{"method": "last"})
		p.hangUp()
		<-c.Done()
		if n := await(t, c.Notifications()); n.Method != "last" {
			t.Fatalf("after the drop: %q", n.Method)
		}
		if n, ok := <-c.Notifications(); ok {
			t.Fatalf("after the last: %q", n.Method)
		}
	})
}

// Close releases a client nobody reads notifications of.
func TestClientCloseGivesUpNotifications(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		call := goCall(t.Context(), c, "m")
		req := p.recv(t)
		for range 10 {
			p.send(t, map[string]any{"method": "turn/started"})
		}
		p.send(t, map[string]any{"id": req.ID, "result": map[string]any{"echo": "m"}})
		await(t, call)
		_ = c.Close()
		<-c.Done()
		for range c.Notifications() { // ends; may still hold the one on its way
		}
	})
}

func TestNotifQueueWaitsWhenFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newNotifQueue(2*notifOverhead, 3*notifOverhead)
		pushed := 0
		go func() {
			for range 5 {
				q.push(Notification{Method: "turn/completed"})
				pushed++
			}
			q.end()
		}()
		synctest.Wait()
		if pushed != 3 {
			t.Fatalf("%d went into a queue for 3", pushed)
		}
		q.push(Notification{Method: "item/agentMessage/delta"}) // dropped, not waited for
		for i := range 5 {
			if n, ok := q.pop(); !ok || n.Method != "turn/completed" {
				t.Fatalf("%d: %+v, %v", i, n, ok)
			}
		}
		if n, ok := q.pop(); ok {
			t.Fatalf("after the end: %+v", n)
		}

		q = newNotifQueue(1, 1)
		q.push(Notification{Method: "a"})
		released := false
		go func() { q.push(Notification{Method: "b"}); released = true }()
		synctest.Wait()
		q.close()
		synctest.Wait()
		if _, ok := q.pop(); ok || !released {
			t.Fatalf("closed queue: hands out %v, released its writer %v", ok, released)
		}
	})
}

// Whatever comes and however slowly it is taken, only previews are missing,
// the rest is in order, and no more than the limit and one waits.
func FuzzNotifQueue(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 0, 1, 255, 254, 9}, uint8(2), uint8(3))
	f.Add([]byte{1, 1, 1, 1, 0, 0, 0, 0}, uint8(0), uint8(0))
	f.Fuzz(func(t *testing.T, ops []byte, preview, limit uint8) {
		synctest.Test(t, func(t *testing.T) {
			q := newNotifQueue(int(preview)*32, int(limit)*32+1)
			longest := 0
			var want []string
			for i, op := range ops {
				longest = max(longest, int(op))
				if op&1 == 0 {
					want = append(want, fmt.Sprint(i))
				}
			}
			go func() {
				for i, op := range ops {
					n := Notification{Method: fmt.Sprint(i), Params: make(json.RawMessage, op)}
					if op&1 != 0 {
						n.Method += "/delta"
					}
					q.push(n)
				}
				q.end()
			}()
			var got []string
			for {
				synctest.Wait()
				q.mu.Lock()
				size := q.size
				q.mu.Unlock()
				if size >= q.limit+notifOverhead+longest+1 {
					t.Fatalf("%d bytes wait, limit %d", size, q.limit)
				}
				n, ok := q.pop()
				if !ok {
					break
				}
				if !isPreview(n.Method) {
					got = append(got, n.Method)
				}
			}
			if !slices.Equal(got, want) || q.size != 0 {
				t.Fatalf("got %v, want %v; %d bytes left", got, want, q.size)
			}
		})
	})
}
