//go:build windows

package main

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sys/windows/svc"
)

func shouldRunAsWindowsService(explicit bool) (bool, error) {
	if explicit {
		return true, nil
	}
	isSvc, err := svc.IsWindowsService()
	if err != nil {
		return false, nil
	}
	return isSvc, nil
}

type makodServiceHandler struct {
	run    func(ctx context.Context, onReady func()) error
	mu     sync.Mutex
	runErr error
}

func (h *makodServiceHandler) setErr(err error) {
	h.mu.Lock()
	h.runErr = err
	h.mu.Unlock()
}

func (h *makodServiceHandler) err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runErr
}

func (h *makodServiceHandler) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown
	var checkPoint uint32 = 1
	changes <- svc.Status{State: svc.StartPending, CheckPoint: checkPoint, WaitHint: 15000}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan struct{})
	var readyOnce sync.Once
	onReady := func() {
		readyOnce.Do(func() { close(readyCh) })
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.run(ctx, onReady)
	}()

	startTick := time.NewTicker(2 * time.Second)
	started := false
	for !started {
		select {
		case <-readyCh:
			started = true
		case err := <-errCh:
			startTick.Stop()
			h.setErr(err)
			if err != nil && ctx.Err() == nil {
				return true, 1
			}
			return false, 0
		case <-startTick.C:
			checkPoint++
			changes <- svc.Status{State: svc.StartPending, CheckPoint: checkPoint, WaitHint: 15000}
		case req := <-r:
			switch req.Cmd {
			case svc.Interrogate:
				changes <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				startTick.Stop()
				return h.drainStop(cancel, errCh, r, changes)
			}
		}
	}
	startTick.Stop()

	changes <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

	for {
		select {
		case err := <-errCh:
			h.setErr(err)
			if err != nil && ctx.Err() == nil {
				return true, 1
			}
			return false, 0
		case req := <-r:
			switch req.Cmd {
			case svc.Interrogate:
				changes <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				return h.drainStop(cancel, errCh, r, changes)
			}
		}
	}
}

func (h *makodServiceHandler) drainStop(
	cancel context.CancelFunc,
	errCh <-chan error,
	r <-chan svc.ChangeRequest,
	changes chan<- svc.Status,
) (bool, uint32) {
	var stopCP uint32 = 1
	changes <- svc.Status{State: svc.StopPending, CheckPoint: stopCP, WaitHint: 10000}
	cancel()

	stopTick := time.NewTicker(2 * time.Second)
	defer stopTick.Stop()
	for {
		select {
		case err := <-errCh:
			h.setErr(err)
			return false, 0
		case <-stopTick.C:
			stopCP++
			changes <- svc.Status{State: svc.StopPending, CheckPoint: stopCP, WaitHint: 10000}
		case req := <-r:
			if req.Cmd == svc.Interrogate {
				changes <- req.CurrentStatus
			}
		}
	}
}

func runWindowsService(serviceName string, run func(ctx context.Context, onReady func()) error) error {
	handler := &makodServiceHandler{run: run}
	if err := svc.Run(serviceName, handler); err != nil {
		return err
	}
	return handler.err()
}
