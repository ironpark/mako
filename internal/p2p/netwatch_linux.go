//go:build linux && !android

package p2p

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// osNetWatchFiltersNoise is false on Linux because netlink delivers raw link,
// address, and route chatter (for example container veth or IPv6 RA updates);
// Host.refreshLANAddrs compares an interface snapshot before resetting sessions.
const osNetWatchFiltersNoise = false

const netlinkRouteGroups = unix.RTMGRP_LINK |
	unix.RTMGRP_IPV4_IFADDR |
	unix.RTMGRP_IPV6_IFADDR |
	unix.RTMGRP_IPV4_ROUTE |
	unix.RTMGRP_IPV6_ROUTE

// watchOSNetworkChanges monitors Linux netlink link, address, and route
// transitions without cgo.
func watchOSNetworkChanges(log *slog.Logger, onChange func()) (func(), bool) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_ROUTE)
	if err != nil {
		if log != nil {
			log.Debug("Linux netlink watcher unavailable; falling back to periodic LAN checks", "err", err)
		}
		return func() {}, false
	}
	sa := &unix.SockaddrNetlink{
		Family: unix.AF_NETLINK,
		Groups: netlinkRouteGroups,
	}
	if err := unix.Bind(fd, sa); err != nil {
		_ = unix.Close(fd)
		if log != nil {
			log.Debug("Linux netlink bind failed; falling back to periodic LAN checks", "err", err)
		}
		return func() {}, false
	}
	var wake [2]int
	if err := unix.Pipe2(wake[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(fd)
		return func() {}, false
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer unix.Close(fd)
		defer unix.Close(wake[0])

		buf := make([]byte, 64<<10)
		fds := []unix.PollFd{
			{Fd: int32(fd), Events: unix.POLLIN},
			{Fd: int32(wake[0]), Events: unix.POLLIN},
		}
		for {
			fds[0].Revents = 0
			fds[1].Revents = 0
			n, err := unix.Poll(fds, -1)
			if err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return
			}
			if n == 0 {
				continue
			}
			if fds[1].Revents != 0 {
				return
			}
			if fds[0].Revents&(unix.POLLHUP|unix.POLLNVAL) != 0 {
				return
			}
			// Kernel netlink queue overruns set sk_err = ENOBUFS and surface as
			// POLLERR before Recvfrom reads and clears the error; drain on both
			// POLLIN and POLLERR so ENOBUFS recovery actually runs.
			if fds[0].Revents&(unix.POLLIN|unix.POLLERR) == 0 {
				continue
			}
			notify, ok := drainNetlinkSocket(func(dst []byte) (int, error) {
				nr, _, rerr := unix.Recvfrom(fd, dst, unix.MSG_DONTWAIT)
				return nr, rerr
			}, buf)
			if !ok {
				return
			}
			if notify {
				onChange()
			}
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			_ = unix.Close(wake[1])
			<-done
		})
	}
	return stop, true
}

func drainNetlinkSocket(recv func([]byte) (int, error), buf []byte) (notify bool, ok bool) {
	for {
		nr, rerr := recv(buf)
		if rerr != nil {
			if errors.Is(rerr, unix.EAGAIN) || errors.Is(rerr, unix.EWOULDBLOCK) {
				return notify, true
			}
			if errors.Is(rerr, unix.EINTR) {
				continue
			}
			if errors.Is(rerr, unix.ENOBUFS) {
				notify = true
				continue
			}
			return notify, false
		}
		if nr > 0 && isRelevantNetlinkPacket(buf[:nr]) {
			notify = true
		}
	}
}

func isRelevantNetlinkPacket(raw []byte) bool {
	msgs, err := syscall.ParseNetlinkMessage(raw)
	if err != nil {
		return false
	}
	for _, msg := range msgs {
		switch msg.Header.Type {
		case unix.RTM_NEWLINK, unix.RTM_DELLINK:
			if len(msg.Data) >= unix.SizeofIfInfomsg {
				flags := binary.NativeEndian.Uint32(msg.Data[8:12])
				if flags&unix.IFF_LOOPBACK != 0 {
					continue
				}
			}
			return true
		case unix.RTM_NEWADDR, unix.RTM_DELADDR:
			if len(msg.Data) >= unix.SizeofIfAddrmsg {
				scope := msg.Data[3]
				if scope == unix.RT_SCOPE_HOST || scope == unix.RT_SCOPE_LINK {
					continue
				}
			}
			return true
		case unix.RTM_NEWROUTE, unix.RTM_DELROUTE:
			if len(msg.Data) >= unix.SizeofRtMsg {
				table := msg.Data[4]
				rtType := msg.Data[7]
				if table != unix.RT_TABLE_MAIN || rtType != unix.RTN_UNICAST {
					continue
				}
			}
			return true
		}
	}
	return false
}
