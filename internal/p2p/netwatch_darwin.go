//go:build darwin

package p2p

import (
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// osNetWatchFiltersNoise is true on macOS because NWPathMonitor delivers
// coalesced OS network path transitions rather than raw interface chatter.
const osNetWatchFiltersNoise = true

type darwinNWAPI struct {
	once                   sync.Once
	err                    error
	nwPathMonitorCreate    func() uintptr
	nwPathMonitorSetUpdate func(mon, handler uintptr)
	nwPathMonitorSetCancel func(mon, handler uintptr)
	nwPathMonitorSetQueue  func(mon, queue uintptr)
	nwPathMonitorStart     func(mon uintptr)
	nwPathMonitorCancel    func(mon uintptr)
	nwRelease              func(obj uintptr)
	dispatchQueueCreate    func(label *byte, attr uintptr) uintptr
	dispatchRelease        func(obj uintptr)
}

var (
	darwinNW                 darwinNWAPI
	darwinNetWatchQueueLabel = []byte("dev.ironpark.mako.netwatch\x00")
)

func registerSymbol(fptr any, lib uintptr, name string) error {
	sym, err := purego.Dlsym(lib, name)
	if err != nil {
		return err
	}
	purego.RegisterFunc(fptr, sym)
	return nil
}

func (a *darwinNWAPI) load() error {
	a.once.Do(func() {
		nwLib, err := purego.Dlopen("/System/Library/Frameworks/Network.framework/Network", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			a.err = err
			return
		}
		sysLib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			a.err = err
			return
		}
		for _, bind := range []struct {
			fptr any
			lib  uintptr
			name string
		}{
			{&a.nwPathMonitorCreate, nwLib, "nw_path_monitor_create"},
			{&a.nwPathMonitorSetUpdate, nwLib, "nw_path_monitor_set_update_handler"},
			{&a.nwPathMonitorSetCancel, nwLib, "nw_path_monitor_set_cancel_handler"},
			{&a.nwPathMonitorSetQueue, nwLib, "nw_path_monitor_set_queue"},
			{&a.nwPathMonitorStart, nwLib, "nw_path_monitor_start"},
			{&a.nwPathMonitorCancel, nwLib, "nw_path_monitor_cancel"},
			{&a.nwRelease, nwLib, "nw_release"},
			{&a.dispatchQueueCreate, sysLib, "dispatch_queue_create"},
			{&a.dispatchRelease, sysLib, "dispatch_release"},
		} {
			if err := registerSymbol(bind.fptr, bind.lib, bind.name); err != nil {
				a.err = err
				return
			}
		}
	})
	return a.err
}

// watchOSNetworkChanges monitors macOS network path transitions through
// Network.framework's NWPathMonitor via purego (CGO_ENABLED=0).
func watchOSNetworkChanges(log *slog.Logger, onChange func()) (func(), bool) {
	if err := darwinNW.load(); err != nil {
		if log != nil {
			log.Debug("macOS NWPathMonitor unavailable; falling back to periodic LAN checks", "err", err)
		}
		return func() {}, false
	}
	queue := darwinNW.dispatchQueueCreate(&darwinNetWatchQueueLabel[0], 0)
	runtime.KeepAlive(darwinNetWatchQueueLabel)
	if queue == 0 {
		return func() {}, false
	}
	mon := darwinNW.nwPathMonitorCreate()
	if mon == 0 {
		darwinNW.dispatchRelease(queue)
		return func() {}, false
	}

	var (
		seenInitial atomic.Bool
		stopped     atomic.Bool
		cancelOnce  sync.Once
		cancelDone  = make(chan struct{})
	)
	updateBlock := objc.NewBlock(func(_ objc.Block, _ objc.ID) {
		if stopped.Load() {
			return
		}
		// Skip the initial baseline path delivered immediately on start.
		if !seenInitial.Swap(true) {
			return
		}
		onChange()
	})
	cancelBlock := objc.NewBlock(func(_ objc.Block) {
		cancelOnce.Do(func() { close(cancelDone) })
	})

	darwinNW.nwPathMonitorSetUpdate(mon, uintptr(updateBlock))
	darwinNW.nwPathMonitorSetCancel(mon, uintptr(cancelBlock))
	darwinNW.nwPathMonitorSetQueue(mon, queue)
	darwinNW.nwPathMonitorStart(mon)

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			stopped.Store(true)
			darwinNW.nwPathMonitorCancel(mon)
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-cancelDone:
			case <-timer.C:
			}
			timer.Stop()
			darwinNW.nwRelease(mon)
			darwinNW.dispatchRelease(queue)
			updateBlock.Release()
			cancelBlock.Release()
		})
	}
	return stop, true
}
