//go:build windows

package p2p

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modIPHlpAPI                 = windows.NewLazySystemDLL("iphlpapi.dll")
	procNotifyIpInterfaceChange = modIPHlpAPI.NewProc("NotifyIpInterfaceChange")
	procNotifyUnicastIpAddrChg  = modIPHlpAPI.NewProc("NotifyUnicastIpAddressChange")
	procCancelMibChangeNotify2  = modIPHlpAPI.NewProc("CancelMibChangeNotify2")

	winNetWatchOnce      sync.Once
	winIfaceCallback     uintptr
	winUnicastCallback   uintptr
	winNetWatchMu        sync.RWMutex
	winNetWatchSeq       atomic.Uintptr
	winNetWatchListeners = map[uintptr]func(){}
)

func initWinNetWatchCallbacks() {
	winNetWatchOnce.Do(func() {
		dispatch := func(callerContext, _, _ uintptr) uintptr {
			winNetWatchMu.RLock()
			fn := winNetWatchListeners[callerContext]
			winNetWatchMu.RUnlock()
			if fn != nil {
				fn()
			}
			return 0
		}
		winIfaceCallback = windows.NewCallback(dispatch)
		winUnicastCallback = windows.NewCallback(dispatch)
	})
}

// watchOSNetworkChanges registers Windows NotifyIpInterfaceChange and
// NotifyUnicastIpAddressChange callbacks via iphlpapi.dll without cgo.
func watchOSNetworkChanges(log *slog.Logger, onChange func()) (func(), bool) {
	if err := procNotifyIpInterfaceChange.Find(); err != nil {
		if log != nil {
			log.Debug("Windows NotifyIpInterfaceChange unavailable; falling back to periodic LAN checks", "err", err)
		}
		return func() {}, false
	}
	if err := procCancelMibChangeNotify2.Find(); err != nil {
		return func() {}, false
	}
	initWinNetWatchCallbacks()

	token := winNetWatchSeq.Add(1)
	winNetWatchMu.Lock()
	winNetWatchListeners[token] = onChange
	winNetWatchMu.Unlock()

	var ifaceHandle windows.Handle
	r1, _, _ := procNotifyIpInterfaceChange.Call(
		windows.AF_UNSPEC,
		winIfaceCallback,
		token,
		0, // initialNotification = FALSE
		uintptr(unsafe.Pointer(&ifaceHandle)),
	)
	if r1 != 0 {
		winNetWatchMu.Lock()
		delete(winNetWatchListeners, token)
		winNetWatchMu.Unlock()
		if log != nil {
			log.Debug("Windows NotifyIpInterfaceChange failed; falling back to periodic LAN checks", "code", r1)
		}
		return func() {}, false
	}

	var unicastHandle windows.Handle
	if procNotifyUnicastIpAddrChg.Find() == nil {
		r2, _, _ := procNotifyUnicastIpAddrChg.Call(
			windows.AF_UNSPEC,
			winUnicastCallback,
			token,
			0, // initialNotification = FALSE
			uintptr(unsafe.Pointer(&unicastHandle)),
		)
		if r2 != 0 {
			unicastHandle = 0
		}
	}

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			if unicastHandle != 0 {
				_, _, _ = procCancelMibChangeNotify2.Call(uintptr(unicastHandle))
			}
			if ifaceHandle != 0 {
				_, _, _ = procCancelMibChangeNotify2.Call(uintptr(ifaceHandle))
			}
			winNetWatchMu.Lock()
			delete(winNetWatchListeners, token)
			winNetWatchMu.Unlock()
		})
	}
	return stop, true
}
