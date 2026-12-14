//go:build windows

package main

import (
	"context"
	"sync"

	"golang.org/x/sys/windows"
)

const errorServiceSpecificError = 1066

var (
	winSvcMu     sync.Mutex
	winSvcName   string
	winSvcRun    func(context.Context) error
	winSvcErr    error
	winSvcHandle windows.Handle
	winSvcCancel context.CancelFunc
)

func winSvcReportStatus(state, controls, win32Code, specificCode, waitHint uint32) {
	if winSvcHandle == 0 {
		return
	}
	st := windows.SERVICE_STATUS{
		ServiceType:             windows.SERVICE_WIN32_OWN_PROCESS,
		CurrentState:            state,
		ControlsAccepted:        controls,
		Win32ExitCode:           win32Code,
		ServiceSpecificExitCode: specificCode,
		WaitHint:                waitHint,
	}
	_ = windows.SetServiceStatus(winSvcHandle, &st)
}

func winSvcCtrlHandler(control, _ uint32, _, _ uintptr) uintptr {
	switch control {
	case windows.SERVICE_CONTROL_INTERROGATE:
		return uintptr(windows.NO_ERROR)
	case windows.SERVICE_CONTROL_STOP, windows.SERVICE_CONTROL_SHUTDOWN:
		winSvcReportStatus(windows.SERVICE_STOP_PENDING, 0, 0, 0, 10000)
		winSvcMu.Lock()
		cancel := winSvcCancel
		winSvcMu.Unlock()
		if cancel != nil {
			cancel()
		}
		return uintptr(windows.NO_ERROR)
	default:
		return uintptr(windows.ERROR_CALL_NOT_IMPLEMENTED)
	}
}

func winSvcMain(_ uint32, _ **uint16) uintptr {
	namePtr, err := windows.UTF16PtrFromString(winSvcName)
	if err != nil {
		winSvcErr = err
		return 0
	}
	h, err := windows.RegisterServiceCtrlHandlerEx(namePtr, windows.NewCallback(winSvcCtrlHandler), 0)
	if err != nil {
		winSvcErr = err
		return 0
	}
	winSvcHandle = h
	winSvcReportStatus(windows.SERVICE_START_PENDING, 0, 0, 0, 5000)

	ctx, cancel := context.WithCancel(context.Background())
	winSvcMu.Lock()
	winSvcCancel = cancel
	run := winSvcRun
	winSvcMu.Unlock()
	defer cancel()

	winSvcReportStatus(
		windows.SERVICE_RUNNING,
		windows.SERVICE_ACCEPT_STOP|windows.SERVICE_ACCEPT_SHUTDOWN,
		0, 0, 0,
	)
	if run != nil {
		winSvcErr = run(ctx)
	}
	if winSvcErr != nil && ctx.Err() == nil {
		winSvcReportStatus(windows.SERVICE_STOPPED, 0, errorServiceSpecificError, 1, 0)
	} else {
		winSvcReportStatus(windows.SERVICE_STOPPED, 0, 0, 0, 0)
	}
	return 0
}

func runWindowsService(serviceName string, run func(ctx context.Context) error) error {
	winSvcMu.Lock()
	winSvcName = serviceName
	winSvcRun = run
	winSvcErr = nil
	winSvcHandle = 0
	winSvcCancel = nil
	winSvcMu.Unlock()

	namePtr, err := windows.UTF16PtrFromString(serviceName)
	if err != nil {
		return err
	}
	table := [2]windows.SERVICE_TABLE_ENTRY{
		{
			ServiceName: namePtr,
			ServiceProc: windows.NewCallback(winSvcMain),
		},
		{},
	}
	if err := windows.StartServiceCtrlDispatcher(&table[0]); err != nil {
		return err
	}
	return winSvcErr
}
