//go:build windows

package p2p

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mibInitialNotification matches Windows MIB_NOTIFICATION_TYPE.MibInitialNotification.
const mibInitialNotification = 3

var (
	modIPHlpAPI                 = windows.NewLazySystemDLL("iphlpapi.dll")
	procNotifyIpInterfaceChange = modIPHlpAPI.NewProc("NotifyIpInterfaceChange")
	procNotifyUnicastIpAddrChg  = modIPHlpAPI.NewProc("NotifyUnicastIpAddressChange")
	procNotifyRouteChange2      = modIPHlpAPI.NewProc("NotifyRouteChange2")
	procCancelMibChangeNotify2  = modIPHlpAPI.NewProc("CancelMibChangeNotify2")

	winNetWatchOnce      sync.Once
	winNetWatchCallback  uintptr
	winNetWatchMu        sync.RWMutex
	winNetWatchSeq       atomic.Uintptr
	winNetWatchListeners = map[uintptr]func(){}
)

func initWinNetWatchCallbacks() {
	winNetWatchOnce.Do(func() {
		// Both NotifyIpInterfaceChange and NotifyUnicastIpAddressChange share
		// the exact 3-argument (CallerContext, Row, NotificationType) callback ABI,
		// so one process-wide syscall callback slot handles both APIs.
		dispatch := func(callerContext, _ uintptr, notificationType uintptr) uintptr {
			if uint32(notificationType) == mibInitialNotification {
				return 0
			}
			winNetWatchMu.RLock()
			fn := winNetWatchListeners[callerContext]
			winNetWatchMu.RUnlock()
			if fn != nil {
				fn()
			}
			return 0
		}
		winNetWatchCallback = windows.NewCallback(dispatch)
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
		winNetWatchCallback,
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
			winNetWatchCallback,
			token,
			0, // initialNotification = FALSE
			uintptr(unsafe.Pointer(&unicastHandle)),
		)
		if r2 != 0 {
			unicastHandle = 0
		}
	}

	var routeHandle windows.Handle
	if procNotifyRouteChange2.Find() == nil {
		r3, _, _ := procNotifyRouteChange2.Call(
			windows.AF_UNSPEC,
			winNetWatchCallback,
			token,
			0, // initialNotification = FALSE
			uintptr(unsafe.Pointer(&routeHandle)),
		)
		if r3 != 0 {
			routeHandle = 0
		}
	}

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			if routeHandle != 0 {
				_, _, _ = procCancelMibChangeNotify2.Call(uintptr(routeHandle))
			}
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
