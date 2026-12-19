package p2p

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"gosuda.org/ivnp"
)

func (h *Host) handleOSNetworkChange() {
	if h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	h.refreshLANAddrs(true)
}

// NonLANNetworkNames returns the configured overlay handles, including private meshes.
// An empty result must not be passed as a network scope: it would select all networks.
func (h *Host) NonLANNetworkNames() []string {
	var out []string
	for _, name := range h.networkNames {
		if name != lanNetworkName {
			out = append(out, name)
		}
	}
	return out
}

// topologyTargets limits a snapshot-only change to overlays. Tailscale and
// local Wi-Fi share the LAN controller, so keep its live sessions when only
// Tailscale changed and the primary LAN address is still available.
func (h *Host) topologyTargets(primary netip.Addr, lanChanged, snapshotChanged bool) []string {
	var targets []string
	if snapshotChanged {
		targets = h.NonLANNetworkNames()
	}
	if lanChanged && (!primary.IsValid() || primary != h.lanLastPrimary) {
		targets = append(targets, lanNetworkName)
	}
	return targets
}

func (h *Host) refreshLANAddrs(fromOSWatcher bool) {
	if h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	router := h.routerPtr.Load()
	if router == nil {
		return
	}

	var (
		notifyLAN     bool
		notifyNetwork bool
	)

	h.lanRefreshMu.Lock()
	if h.isClosed() || h.hostCtx().Err() != nil {
		h.lanRefreshMu.Unlock()
		return
	}

	var (
		primary, ts netip.Addr
		lanChanged  bool
		hadLAN      bool
		hasLAN      bool
		lanLost     bool
		lanGained   bool
	)
	if h.lanDynamic {
		primary, ts = selectLANAddrsFunc()
		hadLAN = h.lanLastPrimary.IsValid() || h.lanLastTailscale.IsValid()
		hasLAN = primary.IsValid() || ts.IsValid()
		lanChanged = primary != h.lanLastPrimary || ts != h.lanLastTailscale
		lanLost = lanChanged && hadLAN && !hasLAN
		lanGained = lanChanged && !hadLAN && hasLAN
	}

	var (
		snap            string
		egressSnap      string
		snapChanged     bool
		egressChanged   bool
		wentOffline     bool
		recoveredOnline bool
	)
	if fromOSWatcher || h.netSnapInit {
		snap = networkSnapshotFunc()
		egressSnap = defaultRouteEgressFunc()
		if h.netSnapInit {
			prevSnap := h.lastNetSnap
			snapChanged = snap != prevSnap
			wentOffline = prevSnap != "" && snap == ""
			recoveredOnline = prevSnap == "" && snap != ""
			if h.egressSnapInit {
				egressChanged = egressSnap != h.lastEgressSnap
			} else {
				h.lastEgressSnap = egressSnap
				h.egressSnapInit = true
			}
		}
	}

	pendingKey := snap + "|" + egressSnap + "|" + primary.String() + "|" + ts.String()
	isRetry := !lanChanged && len(h.netRetryChanges) > 0 && pendingKey == h.netPendingSnap

	if !isRetry {
		if h.netSnapInit {
			if !lanChanged && !snapChanged && !egressChanged {
				h.netRetryCount = 0
				h.netRetryCallbacksSent = false
				h.netRetryChanges = nil
				h.netPendingSnap = ""
				h.lanRefreshMu.Unlock()
				return
			}
		} else if !lanChanged {
			h.netRetryCount = 0
			h.netRetryCallbacksSent = false
			h.netRetryChanges = nil
			h.netPendingSnap = ""
			h.lanRefreshMu.Unlock()
			return
		}
		// Do not fall through to Topology + mDNS/relink churn on repeated OS path
		// notifications (for example macOS NWPathMonitor updates) while still offline.
		if h.netSnapInit && snap == "" && !wentOffline && !lanLost {
			h.lanRefreshMu.Unlock()
			return
		}
		if pendingKey != h.netPendingSnap {
			h.netPendingSnap = pendingKey
			h.netRetryCount = 0
			h.netRetryCallbacksSent = false
			h.netRetryChanges = nil
		}
	}

	updCtx, cancel := context.WithTimeout(h.hostCtx(), 5*time.Second)

	var changes []NetworkChange
	if isRetry {
		changes = append([]NetworkChange(nil), h.netRetryChanges...)
	} else {
		targets := h.topologyTargets(primary, lanChanged, snapChanged || egressChanged)
		lanUpdateFailed := false
		if h.lanDynamic && lanChanged {
			if hasLAN {
				lanIP, tsIP := primary, ts
				if !lanIP.IsValid() {
					lanIP = tsIP
				}
				if !tsIP.IsValid() {
					tsIP = lanIP
				}
				// Pass port 0 so IVNP preserves each transport's distinct bound TCP/UDP port.
				var lanAddrs []ivnp.TransportAddr
				if listenAddrs, err := router.ListenAddrs(lanNetworkName); err == nil {
					for _, la := range listenAddrs {
						switch la.Transport {
						case ivnp.TransportNTCP2, ivnp.TransportVQUIC:
							lanAddrs = append(lanAddrs, ivnp.TransportAddr{
								Transport: la.Transport,
								Addr:      netip.AddrPortFrom(lanIP, 0),
							})
						case ivnp.TransportVTLS, ivnp.TransportSSU2:
							lanAddrs = append(lanAddrs, ivnp.TransportAddr{
								Transport: la.Transport,
								Addr:      netip.AddrPortFrom(tsIP, 0),
							})
						}
					}
				}
				if len(lanAddrs) > 0 {
					if err := router.UpdateAdvertisedAddrs(updCtx, lanNetworkName, lanAddrs); err != nil {
						h.log.Debug("refresh LAN advertised addresses failed", "err", err)
						lanUpdateFailed = true
					} else {
						// Commit only after UpdateAdvertisedAddrs succeeds so transient
						// failures are retried on the next watcher or periodic scan.
						h.lanLastPrimary, h.lanLastTailscale = primary, ts
					}
				} else {
					lanUpdateFailed = true
				}
			} else {
				h.lanLastPrimary, h.lanLastTailscale = primary, ts
			}
		}

		// If periodic LAN address publishing failed without any underlying OS
		// snapshot transition, keep lanLast* uncommitted for retry on the next tick
		// without tearing down all active overlay connections every 10 seconds.
		if lanUpdateFailed && !fromOSWatcher && !snapChanged && !egressChanged && !wentOffline && !recoveredOnline && !lanLost && !lanGained {
			cancel()
			h.lanRefreshMu.Unlock()
			return
		}

		resetOverlay := wentOffline || recoveredOnline || egressChanged
		switch {
		case wentOffline:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeDown,
				ResetConnections: true,
			})
		case recoveredOnline:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeUp,
				ResetConnections: true,
			})
			notifyLAN = h.lanEnabled
			notifyNetwork = true
		case lanLost:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeDown,
				Networks:         []string{lanNetworkName},
				ResetConnections: true,
			})
			if nonLAN := h.NonLANNetworkNames(); len(nonLAN) > 0 && (snapChanged || egressChanged) {
				changes = append(changes, NetworkChange{
					Kind:             NetworkChangeTopology,
					Networks:         nonLAN,
					ResetConnections: resetOverlay,
				})
				notifyNetwork = true
			}
		case lanGained:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeUp,
				Networks:         []string{lanNetworkName},
				ResetConnections: true,
			})
			if nonLAN := h.NonLANNetworkNames(); len(nonLAN) > 0 && (snapChanged || egressChanged) {
				changes = append(changes, NetworkChange{
					Kind:             NetworkChangeTopology,
					Networks:         nonLAN,
					ResetConnections: resetOverlay,
				})
			}
			notifyLAN = true
			notifyNetwork = true
		default:
			if len(targets) > 0 {
				if resetOverlay {
					changes = append(changes, NetworkChange{
						Kind:             NetworkChangeTopology,
						Networks:         targets,
						ResetConnections: true,
					})
				} else {
					var nonLAN []string
					hasLANTarget := false
					for _, t := range targets {
						if t == lanNetworkName {
							hasLANTarget = true
						} else {
							nonLAN = append(nonLAN, t)
						}
					}
					if hasLANTarget {
						changes = append(changes, NetworkChange{
							Kind:             NetworkChangeTopology,
							Networks:         []string{lanNetworkName},
							ResetConnections: true,
						})
					}
					if len(nonLAN) > 0 {
						changes = append(changes, NetworkChange{
							Kind:             NetworkChangeTopology,
							Networks:         nonLAN,
							ResetConnections: false,
						})
					}
				}
			}
			notifyLAN = lanChanged || ((fromOSWatcher || snapChanged || egressChanged) && h.lanEnabled)
			notifyNetwork = true
		}
	}

	var retryableFailed []NetworkChange
	for _, change := range changes {
		if err := h.dispatchNetworkChange(updCtx, change); err != nil {
			h.log.Debug("notify network change failed",
				"kind", networkChangeKindName(change.Kind),
				"networks", change.Networks,
				"reset", change.ResetConnections,
				"err", err,
			)
			if errors.Is(err, context.DeadlineExceeded) {
				retryableFailed = append(retryableFailed, change)
			}
		}
	}

	shouldRetry := len(retryableFailed) > 0 && h.netRetryCount < maxNetChangeRetries
	if shouldRetry {
		h.netRetryCount++
		h.netRetryChanges = retryableFailed
		if h.netRetryCallbacksSent {
			notifyLAN = false
			notifyNetwork = false
		} else if notifyLAN || notifyNetwork {
			h.netRetryCallbacksSent = true
		}
	} else {
		if fromOSWatcher || h.netSnapInit {
			h.lastNetSnap = snap
			h.lastEgressSnap = egressSnap
			h.netSnapInit = true
			h.egressSnapInit = true
		}
		if h.netRetryCallbacksSent {
			notifyLAN = false
			notifyNetwork = false
		}
		h.netRetryCount = 0
		h.netRetryCallbacksSent = false
		h.netRetryChanges = nil
		h.netPendingSnap = ""
	}

	cancel()
	h.lanRefreshMu.Unlock()

	if h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	if notifyLAN && h.cfg.OnLANChange != nil {
		h.cfg.OnLANChange()
	}
	if notifyNetwork && h.cfg.OnNetworkChange != nil {
		h.cfg.OnNetworkChange()
	}
}

// watch introduces the host to its peers again when its keys change, renews
// its certificate before it runs out, checks live peer cert expiry, detects
// host sleep/wake clock skew, and refreshes dynamic LAN advertised addresses
// until Close.
func (h *Host) watch() {
	defer close(h.watchDone)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	lastTick := time.Now()
	lastWallNano := lastTick.Round(0).UnixNano()
	lanTicks := 0
	for {
		select {
		case <-h.done:
			return
		case <-tick.C:
		}
		now := time.Now()
		monoElapsed := now.Sub(lastTick)
		wallNano := now.Round(0).UnixNano()
		wallElapsed := time.Duration(wallNano - lastWallNano)
		lastTick = now
		lastWallNano = wallNano
		if skew := wallElapsed - monoElapsed; skew > sleepWakeThreshold {
			h.handleClockSkewWake(skew)
		}

		renewed, err := h.trust.vouch(h.id)
		if err != nil {
			h.log.Warn("could not renew the SSH key's certificate", "err", err)
		}
		expired := h.trust.expirePeerCerts(now.Unix())
		keys, sshKeys := h.trust.keys.reload(), h.trust.sshKeys.reload()
		if keys || sshKeys || renewed || expired {
			h.Reconsider()
		}
		lanTicks++
		if lanTicks%5 == 0 {
			h.refreshLANAddrs(false)
		}
		if lanTicks%15 == 0 {
			h.writeMeshRouterFile()
		}
	}
}

func (h *Host) handleClockSkewWake(skew time.Duration) {
	if h == nil || h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	if skew >= controlReadDeadline {
		h.logger().Info("p2p network change",
			"kind", "wake_reset",
			"networks", h.networkNames,
			"reset", true,
			"wake", true,
			"skew", skew.Round(time.Second),
		)
		h.ctrlMu.Lock()
		if h.ctrlClosed {
			h.ctrlMu.Unlock()
			return
		}
		sessions := make([]*ctrlSession, 0, len(h.ctrlPeers))
		for _, s := range h.ctrlPeers {
			if !s.isClosed() {
				sessions = append(sessions, s)
			}
		}
		h.sessionWG.Add(1)
		h.ctrlMu.Unlock()
		now := time.Now()
		go func() {
			defer h.sessionWG.Done()
			for _, s := range sessions {
				if now.Sub(s.lastTraffic()) >= controlReadDeadline {
					s.close()
				} else {
					s.requestProbe()
				}
			}
			if h.isClosed() || h.hostCtx().Err() != nil {
				return
			}
			if h.cfg.OnLANChange != nil {
				h.cfg.OnLANChange()
			}
			if h.cfg.OnNetworkChange != nil {
				h.cfg.OnNetworkChange()
			}
		}()
		return
	}
	h.logger().Info("p2p network change",
		"kind", "wake_revalidate",
		"networks", h.networkNames,
		"reset", false,
		"wake", true,
		"skew", skew.Round(time.Second),
	)
	h.RevalidateLinks()
}

// RevalidateLinks triggers a non-blocking liveness probe and bounded read
// deadline on all active control sessions so half-open links fail fast without
// disrupting healthy sessions.
func (h *Host) RevalidateLinks() {
	if h == nil {
		return
	}
	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return
	}
	sessions := make([]*ctrlSession, 0, len(h.ctrlPeers))
	for _, s := range h.ctrlPeers {
		if !s.isClosed() {
			sessions = append(sessions, s)
		}
	}
	h.ctrlMu.Unlock()
	for _, s := range sessions {
		s.requestProbe()
	}
}
