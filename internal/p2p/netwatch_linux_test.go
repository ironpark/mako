//go:build linux && !android

package p2p

import (
	"encoding/binary"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func buildNetlinkPacket(msgType uint16, payload []byte) []byte {
	hdrLen := syscall.NLMSG_HDRLEN
	totalLen := hdrLen + len(payload)
	aligned := (totalLen + syscall.NLMSG_ALIGNTO - 1) &^ (syscall.NLMSG_ALIGNTO - 1)
	buf := make([]byte, aligned)
	binary.NativeEndian.PutUint32(buf[0:4], uint32(totalLen))
	binary.NativeEndian.PutUint16(buf[4:6], msgType)
	copy(buf[hdrLen:], payload)
	return buf
}

func TestDrainNetlinkSocketRecoversFromENOBUFS(t *testing.T) {
	step := 0
	recv := func(dst []byte) (int, error) {
		step++
		switch step {
		case 1:
			return 0, unix.ENOBUFS
		case 2:
			return 0, unix.EINTR
		case 3:
			// Remaining queued loopback message should still be drained until EAGAIN.
			payload := make([]byte, unix.SizeofIfInfomsg)
			binary.NativeEndian.PutUint32(payload[8:12], unix.IFF_LOOPBACK)
			pkt := buildNetlinkPacket(unix.RTM_NEWLINK, payload)
			return copy(dst, pkt), nil
		default:
			return 0, unix.EAGAIN
		}
	}
	buf := make([]byte, 4096)
	notify, ok := drainNetlinkSocket(recv, buf)
	if !ok {
		t.Fatal("drainNetlinkSocket returned ok=false on ENOBUFS; expected recovery")
	}
	if !notify {
		t.Fatal("drainNetlinkSocket returned notify=false after ENOBUFS overrun")
	}
	if step != 4 {
		t.Fatalf("drainNetlinkSocket stopped at step %d, want 4 (continue draining past ENOBUFS until EAGAIN)", step)
	}

	// Unrecoverable socket error returns ok=false.
	_, ok = drainNetlinkSocket(func([]byte) (int, error) { return 0, unix.EBADF }, buf)
	if ok {
		t.Fatal("drainNetlinkSocket returned ok=true on EBADF")
	}
}

func TestIsRelevantNetlinkPacketFiltersLoopbackAndLinkLocalNoise(t *testing.T) {
	// Loopback link event ignored.
	loLink := make([]byte, unix.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(loLink[8:12], unix.IFF_LOOPBACK|unix.IFF_UP)
	if isRelevantNetlinkPacket(buildNetlinkPacket(unix.RTM_NEWLINK, loLink)) {
		t.Fatal("expected loopback RTM_NEWLINK to be ignored")
	}

	// Non-loopback link event accepted.
	ethLink := make([]byte, unix.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(ethLink[8:12], unix.IFF_UP|unix.IFF_RUNNING)
	if !isRelevantNetlinkPacket(buildNetlinkPacket(unix.RTM_NEWLINK, ethLink)) {
		t.Fatal("expected non-loopback RTM_NEWLINK to be relevant")
	}

	// Link-local and host-scope address churn ignored.
	for _, scope := range []uint8{unix.RT_SCOPE_HOST, unix.RT_SCOPE_LINK} {
		addr := make([]byte, unix.SizeofIfAddrmsg)
		addr[3] = scope
		if isRelevantNetlinkPacket(buildNetlinkPacket(unix.RTM_NEWADDR, addr)) {
			t.Fatalf("expected RTM_NEWADDR with scope %d to be ignored", scope)
		}
	}

	// Global/universe address change accepted.
	globalAddr := make([]byte, unix.SizeofIfAddrmsg)
	globalAddr[3] = unix.RT_SCOPE_UNIVERSE
	if !isRelevantNetlinkPacket(buildNetlinkPacket(unix.RTM_NEWADDR, globalAddr)) {
		t.Fatal("expected global RTM_NEWADDR to be relevant")
	}

	// Local-table or multicast route ignored; main-table unicast route accepted.
	localRoute := make([]byte, unix.SizeofRtMsg)
	localRoute[4] = unix.RT_TABLE_LOCAL
	localRoute[7] = unix.RTN_LOCAL
	if isRelevantNetlinkPacket(buildNetlinkPacket(unix.RTM_NEWROUTE, localRoute)) {
		t.Fatal("expected local-table RTM_NEWROUTE to be ignored")
	}

	mainRoute := make([]byte, unix.SizeofRtMsg)
	mainRoute[4] = unix.RT_TABLE_MAIN
	mainRoute[7] = unix.RTN_UNICAST
	if !isRelevantNetlinkPacket(buildNetlinkPacket(unix.RTM_NEWROUTE, mainRoute)) {
		t.Fatal("expected main-table unicast RTM_NEWROUTE to be relevant")
	}
}
