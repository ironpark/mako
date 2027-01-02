package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"gosuda.org/ivnp/controlplane"
)

// TestMuxStreamsExceedIVNPPerPeerCap verifies that two mux-capable peers can
// hold 48 simultaneous bidirectional logical streams (well past IVNP's
// maxInboundStreamsPerPeer=32 cap) while opening at most 2 carrier IVNP lanes.
func TestMuxStreamsExceedIVNPPerPeerCap(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	laptop, server := newHost(t), newHost(t)
	server.HandleStreams(func(s *Stream) {
		defer s.Close()
		_, _ = io.Copy(s, s)
	})
	letIn(t, server, laptop)
	letIn(t, laptop, server)
	if err := laptop.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
		t.Fatal(err)
	}

	const count = 48
	streams := make([]*Stream, count)
	var wg sync.WaitGroup
	errs := make(chan error, count)

	// Open 48 concurrent streams across LaneControl and LaneBulk simultaneously
	// and hold ALL 48 open at the same time before echoing on each.
	for i := range count {
		wg.Go(func() {
			lane := LaneControl
			if i%2 == 1 {
				lane = LaneBulk
			}
			s, err := laptop.OpenLane(ctx, server.ID().String(), nil, lane)
			if err != nil {
				errs <- err
				return
			}
			streams[i] = s
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent OpenLane failed: %v", err)
	}

	// All 48 logical streams must share at most 2 outbound carrier lanes.
	if lanes := laptop.outboundMuxLaneCount(server.ID()); lanes != 2 {
		t.Fatalf("outbound mux carrier lanes = %d, want 2", lanes)
	}

	// Exchange data concurrently across all 48 live streams.
	payload := bytes.Repeat([]byte("mako-p2p-2lane-mux!"), 512) // ~9.7 KiB each
	echoErrs := make(chan error, count)
	for i, s := range streams {
		wg.Go(func() {
			defer s.Close()
			want := payload
			if i%2 == 0 {
				want = payload[:128]
			}
			werr := make(chan error, 1)
			go func() {
				_, err := s.Write(want)
				if err == nil {
					err = s.CloseWrite()
				}
				werr <- err
			}()
			got, rerr := io.ReadAll(s)
			if err := <-werr; err != nil {
				echoErrs <- err
				return
			}
			if rerr != nil {
				echoErrs <- rerr
				return
			}
			if !bytes.Equal(got, want) {
				echoErrs <- io.ErrUnexpectedEOF
			}
		})
	}
	wg.Wait()
	close(echoErrs)
	for err := range echoErrs {
		t.Fatalf("echo error across 48 streams: %v", err)
	}
}

// TestMuxLaneIsolationControlNotBlockedByBulk verifies that flooding LaneBulk
// with continuous multi-MB traffic does not block LaneControl streams.
func TestMuxLaneIsolationControlNotBlockedByBulk(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	laptop, server := newHost(t), newHost(t)
	var bulkBytes atomic.Int64
	server.HandleStreams(func(s *Stream) {
		defer s.Close()
		var tag [1]byte
		if _, err := io.ReadFull(s, tag[:]); err != nil {
			return
		}
		if tag[0] == 'B' {
			buf := make([]byte, 32*1024)
			for {
				n, err := s.Read(buf)
				if n > 0 {
					bulkBytes.Add(int64(n))
				}
				if err != nil {
					return
				}
			}
		}
		var req [16]byte
		if _, err := io.ReadFull(s, req[:]); err != nil {
			return
		}
		_, _ = s.Write(req[:])
	})
	letIn(t, server, laptop)
	letIn(t, laptop, server)
	if err := laptop.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
		t.Fatal(err)
	}

	bulkCtx, stopBulk := context.WithCancel(ctx)
	var bulkWG sync.WaitGroup
	chunk := bytes.Repeat([]byte("Z"), 32*1024)
	for range 3 {
		bulkWG.Go(func() {
			s, err := laptop.OpenLane(bulkCtx, server.ID().String(), nil, LaneBulk)
			if err != nil {
				return
			}
			defer s.Close()
			_, _ = s.Write([]byte{'B'})
			for bulkCtx.Err() == nil {
				if _, err := s.Write(chunk); err != nil {
					return
				}
			}
		})
	}

	deadline := time.Now().Add(5 * time.Second)
	for bulkBytes.Load() < 256*1024 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if bulkBytes.Load() == 0 {
		t.Fatal("bulk traffic did not start")
	}

	want := []byte("control-rpc-0123")
	for i := range 25 {
		s, err := laptop.OpenLane(ctx, server.ID().String(), nil, LaneControl)
		if err != nil {
			t.Fatalf("control %d open: %v", i, err)
		}
		if _, err := s.Write(append([]byte{'C'}, want...)); err != nil {
			t.Fatalf("control %d write: %v", i, err)
		}
		var got [16]byte
		_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(s, got[:]); err != nil {
			t.Fatalf("control %d blocked by bulk: %v", i, err)
		}
		_ = s.Close()
		if !bytes.Equal(got[:], want) {
			t.Fatalf("control %d got %q, want %q", i, got, want)
		}
	}

	stopBulk()
	bulkWG.Wait()
}

// TestMuxTrustRevocationResetsLogicalStreams verifies that revoking trust on
// the server immediately resets all active logical streams with ErrReset.
func TestMuxTrustRevocationResetsLogicalStreams(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	laptop, server := newHost(t), newHost(t)
	accepted := make(chan *Stream, 2)
	server.HandleStreams(func(s *Stream) {
		accepted <- s
		var b [1]byte
		_, _ = s.Read(b[:])
	})
	letIn(t, server, laptop)
	letIn(t, laptop, server)
	if err := laptop.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
		t.Fatal(err)
	}

	s1, err := laptop.OpenLane(ctx, server.ID().String(), nil, LaneControl)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	s2, err := laptop.OpenLane(ctx, server.ID().String(), nil, LaneBulk)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	// Wait until server has accepted both logical streams.
	for range 2 {
		select {
		case <-accepted:
		case <-ctx.Done():
			t.Fatal("server did not accept both logical streams")
		}
	}

	// Revoke laptop's key on server and reconsider.
	if _, err := server.Keys().Remove(ssh.FingerprintSHA256(laptop.Key())); err != nil {
		t.Fatal(err)
	}
	server.Reconsider()

	for i, s := range []*Stream{s1, s2} {
		_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
		var b [1]byte
		_, err := s.Read(b[:])
		if !errors.Is(err, ErrReset) {
			t.Fatalf("stream %d after trust revoke = %v, want ErrReset", i, err)
		}
	}
}

// TestMuxFallbackForLegacyPeer verifies that a peer not advertising MuxStreams
// seamlessly falls back to legacy per-request streams on portMako.
func TestMuxFallbackForLegacyPeer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	laptop, legacy := newHost(t), newHost(t)
	legacy.trust.self.MuxStreams = false
	legacy.HandleStreams(func(s *Stream) {
		defer s.Close()
		_, _ = io.Copy(s, s)
	})
	letIn(t, legacy, laptop)
	letIn(t, laptop, legacy)
	if err := laptop.Ensure(ctx, legacy.ID().String(), legacy.Addrs()); err != nil {
		t.Fatal(err)
	}

	s, err := laptop.OpenLane(ctx, legacy.ID().String(), nil, LaneControl)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if lanes := laptop.outboundMuxLaneCount(legacy.ID()); lanes != 0 {
		t.Fatalf("legacy peer created %d mux lanes, want 0", lanes)
	}
	want := []byte("legacy-ok")
	if _, err := s.Write(want); err != nil {
		t.Fatal(err)
	}
	_ = s.CloseWrite()
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("legacy echo = %q, %v; want %q", got, err, want)
	}
}

func TestIsRetryableNetDBLookupErr(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"not_found", controlplane.NetworkDatabaseErrLookupNotFound, true},
		{"not_found_wrapped", fmt.Errorf("dial foo: %w", controlplane.NetworkDatabaseErrLookupNotFound), true},
		{"expired", controlplane.NetworkDatabaseErrRequestExpired, true},
		{"expired_wrapped", fmt.Errorf("dial foo: %w", controlplane.NetworkDatabaseErrRequestExpired), true},
		{"other", errors.New("connection refused"), false},
	}
	for _, tc := range cases {
		if got := isRetryableNetDBLookupErr(tc.err); got != tc.want {
			t.Errorf("%s: isRetryableNetDBLookupErr(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
