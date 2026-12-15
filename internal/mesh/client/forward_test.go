package client

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestOpenRemoteForwardListenAfterFuncCancelRace(t *testing.T) {
	c, err := DialFunc(context.Background(), func(context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			s := transport.NewStream(b)
			defer s.Close()
			env, err := s.Recv()
			if err != nil {
				return
			}
			_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
				Node: &protocol.Node{Id: "n1", Name: "n1", Revision: protocol.Revision},
			})
			reqEnv, err := s.Recv()
			if err != nil {
				return
			}
			if reqEnv.Type() == protocol.TypeRemoteForwardListen {
				_ = s.Send(protocol.TypeRemoteForwardEvent, reqEnv.GetId(), &protocol.RemoteForwardEvent{
					ListenerId: "l1",
					BoundAddr:  "127.0.0.1",
					BoundPort:  12345,
				})
				_, _ = s.Recv()
			}
		}()
		return a, nil
	})
	if err != nil {
		t.Fatalf("DialFunc: %v", err)
	}
	defer c.Close()

	for i := range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		readyGate := make(chan struct{})
		wg.Add(1)
		go func(iter int) {
			defer wg.Done()
			<-readyGate
			if iter%2 == 0 {
				cancel()
			}
		}(i)

		close(readyGate)
		rf, oerr := c.OpenRemoteForwardListen(ctx, &protocol.RemoteForwardListen{
			BindHost: "127.0.0.1",
			BindPort: 0,
		})
		cancel()
		if oerr == nil && rf != nil {
			_ = rf.Close()
		}
		wg.Wait()
	}
}
