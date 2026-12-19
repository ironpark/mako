package p2p

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"gosuda.org/ivnp"

	"github.com/ironpark/mako/internal/wire/config"
)

func (h *Host) buildRouterAndDestConfig(ident *ivnp.Identity, cleanup *[]func()) (ivnp.RouterConfig, []ivnp.DestinationOption, error) {
	cfg := h.cfg

	// Determine bind address for LAN / explicit shared listen.
	bindHost := cfg.Host
	bindPort := cfg.Port
	if cfg.LANOnly {
		if bindHost == "" {
			bindHost = "127.0.0.1"
		}
		bindIP, err := netip.ParseAddr(bindHost)
		if err != nil {
			return ivnp.RouterConfig{}, nil, fmt.Errorf("invalid listen host %q: %w", bindHost, err)
		}
		bindAddr := netip.AddrPortFrom(bindIP.Unmap(), uint16(bindPort))
		probeSrv, err := newProbeServer("127.0.0.1:0", h.localProbePayload)
		if err != nil {
			return ivnp.RouterConfig{}, nil, fmt.Errorf("start probe server: %w", err)
		}
		h.probeSrv = probeSrv
		*cleanup = append(*cleanup, probeSrv.close)

		lanNet := ivnp.NewDirectNetwork(
			lanNetworkName,
			lanNetworkID,
			ivnp.WithVTLS(ivnp.VeilTransportConfig{
				Enabled:        true,
				DisableAutoPin: true,
				FallbackAddr:   probeSrv.addr(),
			}),
			ivnp.WithVQUIC(ivnp.VeilTransportConfig{
				Enabled:        true,
				DisableAutoPin: true,
			}),
			ivnp.WithListen(bindAddr),
			ivnp.WithAdvertise(bindAddr),
			ivnp.WithSharedPort(),
			ivnp.WithDisableReseed(),
			ivnp.WithParticipation(ivnp.ParticipationContributor),
		)
		applyDesktopKeepalives(&lanNet)
		h.lanEnabled = true
		rCfg := ivnp.NewRouterConfig(lanNet)
		if cfg.SocketControl != nil {
			rCfg = rCfg.With(ivnp.WithAllNetworks(ivnp.WithSocketControl(ivnp.SocketControlFunc(cfg.SocketControl))))
		}
		rCfg.Logger = h.ivnpLogger()
		destOpts := []ivnp.DestinationOption{
			ivnp.WithIdentity(ident),
			ivnp.WithReadyMode(ivnp.ReadyAsync),
			ivnp.WithTunnelsOn(lanNetworkName, ivnp.TunnelPoolConfig{
				Inbound:  ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 1},
				Outbound: ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 1},
			}),
		}
		return rCfg, destOpts, nil
	}

	lanEnabled := cfg.LAN
	h.lanEnabled = lanEnabled
	overlayPart := mapParticipation(cfg.Participation)
	if cfg.Mobile {
		overlayPart = ivnp.ParticipationClient
	}

	var explicitBind netip.AddrPort
	if cfg.ExplicitListen {
		ip := netip.IPv4Unspecified()
		if cfg.Host != "" {
			parsed, err := netip.ParseAddr(cfg.Host)
			if err != nil {
				return ivnp.RouterConfig{}, nil, fmt.Errorf("p2p.listen host %q: %w", cfg.Host, err)
			}
			ip = parsed.Unmap()
		}
		explicitBind = netip.AddrPortFrom(ip, uint16(cfg.Port))
	}

	var nets []ivnp.NetworkConfig
	var dialLegs []ivnp.DialLeg

	// 1. Local LAN direct network ("lan", netId=109).
	if lanEnabled {
		if cfg.Mobile {
			lanNet := ivnp.NewDirectNetwork(
				lanNetworkName,
				lanNetworkID,
				ivnp.WithDisableReseed(),
				ivnp.WithParticipation(ivnp.ParticipationClient),
				ivnp.WithVTLS(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
				}),
				ivnp.WithVQUIC(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
				}),
				ivnp.WithOutboundOnly(),
				ivnp.WithPeerAdmission(h.lanPeerAdmission),
			)
			applyMobileClientCaps(&lanNet)
			nets = append(nets, lanNet)
		} else {
			lanBind := netip.AddrPortFrom(netip.IPv4Unspecified(), 4243)
			if cfg.ExplicitListen {
				lanBind = explicitBind
			} else if cfg.Port > 0 || cfg.Host != "" {
				ip := netip.IPv4Unspecified()
				if cfg.Host != "" {
					parsed, err := netip.ParseAddr(cfg.Host)
					if err != nil {
						return ivnp.RouterConfig{}, nil, fmt.Errorf("p2p.listen host %q: %w", cfg.Host, err)
					}
					ip = parsed.Unmap()
				}
				port := cfg.Port
				if port == 0 {
					port = 4243
				}
				lanBind = netip.AddrPortFrom(ip, uint16(port))
			}

			// Do not attach probeSrv as VTLS FallbackAddr when sharing an
			// internet-facing port with ivnp_net (cfg.ExplicitListen && !h.allowLoopback),
			// otherwise lan's higher FallbackPriority would override ivnp_net REALITY camouflage.
			// An exclusive mesh leaves ivnp_net out, and has no VTLS of its own.
			var probeFallback string
			if !cfg.ExplicitListen || h.allowLoopback || (cfg.Mesh != nil && cfg.Mesh.Exclusive) {
				probeSrv, err := newProbeServer("127.0.0.1:0", h.localProbePayload)
				if err != nil {
					return ivnp.RouterConfig{}, nil, fmt.Errorf("start local probe server: %w", err)
				}
				h.probeSrv = probeSrv
				*cleanup = append(*cleanup, probeSrv.close)
				probeFallback = probeSrv.addr()
			}

			lanOpts := []ivnp.NetworkOption{
				ivnp.WithVTLS(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
					FallbackAddr:   probeFallback,
				}),
				ivnp.WithVQUIC(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
				}),
				ivnp.WithListen(lanBind),
				ivnp.WithDisableReseed(),
				ivnp.WithParticipation(ivnp.ParticipationContributor),
			}
			if !cfg.ExplicitListen {
				lanOpts = append(lanOpts, ivnp.WithSharedPort())
			}
			if !h.allowLoopback {
				lanOpts = append(lanOpts, ivnp.WithPeerAdmission(h.lanPeerAdmission))
			}
			lanNet := ivnp.NewDirectNetwork(lanNetworkName, lanNetworkID, lanOpts...)
			applyDesktopKeepalives(&lanNet)
			primary, ts := applyLANAdvertisedAddrs(&lanNet, lanBind)
			if lanBind.IsValid() && lanBind.Addr().Is4() && lanBind.Addr().IsUnspecified() {
				h.lanDynamic = true
				h.lanLastPrimary = primary
				h.lanLastTailscale = ts
			}
			nets = append(nets, lanNet)
		}
		dialLegs = append(dialLegs, ivnp.DialLeg{Network: lanNetworkName, After: 0})
	} else if !cfg.Mobile && !cfg.ExplicitListen && !cfg.RelayedOnly {
		// LAN transport disabled & p2p.listen unset: keep lightweight {b32} probe on :4243.
		probeBind := net.JoinHostPort(cfg.Host, "4243")
		if srv, err := newProbeServer(probeBind, h.localProbePayload); err != nil {
			h.log.Warn("local b32 probe could not bind :4243; continuing without LAN probe", "err", err)
		} else {
			h.standaloneProbe = srv
			*cleanup = append(*cleanup, srv.close)
		}
	}

	// overlayListen places an internet overlay's listeners: on the
	// explicit p2p.listen address shared by every network, or on one
	// ephemeral port shared by the overlays.
	overlayListen := func() []ivnp.NetworkOption {
		if cfg.ExplicitListen {
			return []ivnp.NetworkOption{ivnp.WithListen(explicitBind)}
		}
		return []ivnp.NetworkOption{
			ivnp.WithListen(netip.AddrPortFrom(netip.IPv4Unspecified(), 0)),
			ivnp.WithPortGroup("overlay"),
		}
	}

	// 2. Optional self-hosted dedicated mesh (p2p.mesh).
	mesh := cfg.Mesh
	if mesh != nil {
		meshNet, err := h.meshNetwork(mesh, overlayListen(), explicitBind)
		if err != nil {
			return ivnp.RouterConfig{}, nil, err
		}
		nets = append(nets, meshNet)
		dialLegs = append(dialLegs, ivnp.DialLeg{Network: mesh.network(), After: 0})
	}
	if mesh != nil && mesh.Exclusive {
		return h.finishRouterAndDestConfig(ident, nets, dialLegs, lanEnabled, false)
	}

	// 3. Official IVNP overlay ("ivnp_net", netId=105).
	ivnpOpts := []ivnp.NetworkOption{
		ivnp.WithParticipation(overlayPart),
	}
	if overlayPart == ivnp.ParticipationLight {
		ivnpOpts = append(ivnpOpts, ivnp.WithTransitLimits(ivnp.TransitLimits{
			MaxTunnels:         lightMaxTransitTunnels,
			MaxBandwidthBytesS: lightMaxTransitBandwidthBytesS,
		}))
	}
	if cfg.Mobile {
		ivnpOpts = append(ivnpOpts,
			ivnp.WithNetworkProfile(ivnp.NetworkProfileClient),
			ivnp.WithOutboundOnly(),
		)
	} else {
		ivnpOpts = append(ivnpOpts, overlayListen()...)
		if !cfg.NoNAT {
			ivnpOpts = append(ivnpOpts, ivnp.WithAutoNAT())
		}
	}
	ivnpNet := ivnp.IVNPNetwork(ivnpOpts...)
	if cfg.Mobile {
		applyMobileClientCaps(&ivnpNet)
	} else {
		applyDesktopKeepalives(&ivnpNet)
		if overlayPart == ivnp.ParticipationLight || overlayPart == ivnp.ParticipationOnDemand {
			capSessions(&ivnpNet, lightMaxSessions)
		}
	}
	nets = append(nets, ivnpNet)
	dialLegs = append(dialLegs, ivnp.DialLeg{Network: ivnp.NetworkNameIVNP, After: 0})

	// 4. Optional public I2P fallback ("i2p", netId=2).
	// Public I2P is strictly fallback-only and never contributes transit or floodfill.
	if cfg.I2PFallback {
		i2pPart := ivnp.ParticipationOnDemand
		if cfg.Mobile {
			i2pPart = ivnp.ParticipationClient
		}
		i2pOpts := []ivnp.NetworkOption{
			ivnp.WithParticipation(i2pPart),
		}
		if cfg.Mobile {
			i2pOpts = append(i2pOpts,
				ivnp.WithOutboundOnly(),
				ivnp.WithExploratoryPool(ivnp.TunnelPoolConfig{
					Inbound:     ivnp.TunnelDirectionConfig{Hops: 2, Count: 1},
					Outbound:    ivnp.TunnelDirectionConfig{Hops: 2, Count: 1},
					RenewBefore: 180 * time.Second,
				}),
				ivnp.WithNetDBConfig(ivnp.NetDBConfig{MinRouters: 16}),
			)
		} else {
			i2pOpts = append(i2pOpts, overlayListen()...)
			if !cfg.NoNAT {
				i2pOpts = append(i2pOpts, ivnp.WithAutoNAT())
			}
		}
		i2pNet := ivnp.I2PNetwork(i2pOpts...)
		if cfg.Mobile {
			applyMobileClientCaps(&i2pNet)
		} else {
			applyDesktopKeepalives(&i2pNet)
			capSessions(&i2pNet, lightMaxSessions)
		}
		nets = append(nets, i2pNet)
		dialLegs = append(dialLegs, ivnp.DialLeg{Network: ivnp.NetworkNamePublicI2P, After: 1500 * time.Millisecond})
	}

	return h.finishRouterAndDestConfig(ident, nets, dialLegs, lanEnabled, true)
}

// finishRouterAndDestConfig assembles the router and destination options
// for the networks built: tunnel pools per network, the dial schedule, and
// the roaming domain. public is whether ivnp_net (and i2p, if on) are among
// them.
func (h *Host) finishRouterAndDestConfig(ident *ivnp.Identity, nets []ivnp.NetworkConfig, dialLegs []ivnp.DialLeg, lanEnabled, public bool) (ivnp.RouterConfig, []ivnp.DestinationOption, error) {
	cfg := h.cfg
	rCfg := ivnp.NewRouterConfig(nets[0], nets[1:]...)
	if cfg.SocketControl != nil {
		rCfg = rCfg.With(ivnp.WithAllNetworks(ivnp.WithSocketControl(ivnp.SocketControlFunc(cfg.SocketControl))))
	}
	rCfg.Logger = h.ivnpLogger()
	if cfg.ExplicitListen && !cfg.Mobile {
		rCfg.SharedPorts = true
	}
	if cfg.Dir != "" {
		ivnpDir := filepath.Join(cfg.Dir, "ivnp")
		tmpDir := filepath.Join(ivnpDir, ".tmp")
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return ivnp.RouterConfig{}, nil, fmt.Errorf("prepare ivnp persistence dir: %w", err)
		}
		rCfg.Persistence = &ivnp.PersistenceConfig{
			Directory: ivnpDir,
			TempDir:   tmpDir,
			LockMode:  ivnp.PersistenceExclusive,
		}
	}

	destOpts := []ivnp.DestinationOption{
		ivnp.WithIdentity(ident),
		ivnp.WithReadyMode(ivnp.ReadyAsync),
		ivnp.WithDialSchedule(ivnp.DialAdvanceFastFail, dialLegs...),
	}
	if lanEnabled {
		destOpts = append(destOpts, ivnp.WithTunnelsOn(lanNetworkName, ivnp.TunnelPoolConfig{
			Inbound:  ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 2},
			Outbound: ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 2},
		}))
	}
	// The dedicated mesh's tunnels are shaped as ivnp_net's: 1-hop inbound
	// through a floodfill for NAT traversal and direct-first outbound, or
	// 1-hop both ways when relayed_only.
	if cfg.Mesh != nil {
		destOpts = append(destOpts, h.overlayTunnels(cfg.Mesh.network())...)
	}
	if public {
		destOpts = append(destOpts, h.overlayTunnels(ivnp.NetworkNameIVNP)...)
		if cfg.I2PFallback {
			inCnt, outCnt := 2, 2
			if cfg.Mobile {
				inCnt, outCnt = 1, 1
			}
			destOpts = append(destOpts, ivnp.WithTunnelsOn(ivnp.NetworkNamePublicI2P, ivnp.TunnelPoolConfig{
				Inbound:  ivnp.TunnelDirectionConfig{Count: inCnt, Backup: 1},
				Outbound: ivnp.TunnelDirectionConfig{Count: outCnt, Backup: 1},
			}))
		}
	}
	if roam := roamingNetworks(lanEnabled, cfg.RelayedOnly, cfg.Mesh, public); len(roam) >= 2 {
		var policy ivnp.RoutePolicy
		if cfg.Mobile {
			policy = ivnp.PreferNetworkOrderRoutePolicy(25 * time.Millisecond)
		} else {
			policy = ivnp.BalancedRoutePolicy(ivnp.DefaultBalancedRoutePolicyConfig())
		}
		destOpts = append(destOpts, ivnp.WithMigrationDomain(ivnp.MigrationDomain{
			Name:     migrationDomainName,
			Networks: roam,
			Policy:   policy,
		}))
	}
	return rCfg, destOpts, nil
}

// roamingNetworks are the networks live streams roam across, in order of
// preference: lan, the dedicated mesh, and ivnp_net. relayed_only keeps
// every stream on the network it opened on, so that no path reveals more
// of a node than the one it chose.
func roamingNetworks(lanEnabled, relayedOnly bool, mesh *MeshConfig, public bool) []string {
	if relayedOnly {
		return nil
	}
	var roam []string
	if lanEnabled {
		roam = append(roam, lanNetworkName)
	}
	if mesh != nil {
		roam = append(roam, mesh.network())
	}
	if public {
		roam = append(roam, ivnp.NetworkNameIVNP)
	}
	return roam
}

// overlayTunnels are the tunnel pools of an overlay network (ivnp_net or
// the dedicated mesh): 1-hop inbound and 0-hop direct-first outbound by
// default, outbound-direct on mobile, and 1-hop both ways when
// relayed_only.
func (h *Host) overlayTunnels(network string) []ivnp.DestinationOption {
	cfg := h.cfg
	inCnt, outCnt := 2, 1
	if cfg.RelayedOnly {
		outCnt = 2
	}
	if cfg.Mobile {
		inCnt, outCnt = 1, 1
	}
	pool := ivnp.WithTunnelsOn(network, ivnp.TunnelPoolConfig{
		Inbound:  ivnp.TunnelDirectionConfig{Count: inCnt, Backup: 2},
		Outbound: ivnp.TunnelDirectionConfig{Count: outCnt, Backup: 2},
	})
	switch {
	case cfg.RelayedOnly:
		return []ivnp.DestinationOption{ivnp.WithHopsOn(network, 1, 1), pool}
	case cfg.Mobile:
		return []ivnp.DestinationOption{ivnp.WithHopsOn(network, 1, 0), ivnp.WithDirectOutboundOn(network), pool}
	default:
		return []ivnp.DestinationOption{ivnp.WithHopsOn(network, 1, 0), ivnp.WithDirectFirstOn(network), pool}
	}
}

func mapParticipation(mode string) ivnp.Participation {
	norm, _ := config.NormalizeParticipation(mode)
	switch norm {
	case config.ParticipationOff:
		return ivnp.ParticipationOnDemand
	case config.ParticipationWarm:
		return ivnp.ParticipationWarm
	case config.ParticipationContributor:
		return ivnp.ParticipationContributor
	default:
		return ivnp.ParticipationLight
	}
}

func applyDesktopKeepalives(netCfg *ivnp.NetworkConfig) {
	if netCfg.NTCP2.Enabled && netCfg.NTCP2.Keepalive == 0 {
		netCfg.NTCP2.Keepalive = 45 * time.Second
	}
	if netCfg.VTLS.Enabled && netCfg.VTLS.Keepalive == 0 {
		netCfg.VTLS.Keepalive = 45 * time.Second
	}
	if netCfg.SSU2.Enabled && netCfg.SSU2.Keepalive == 0 {
		netCfg.SSU2.Keepalive = 22 * time.Second
	}
	if netCfg.VQUIC.Enabled && netCfg.VQUIC.Keepalive == 0 {
		netCfg.VQUIC.Keepalive = 22 * time.Second
	}
}

// capSessions caps the sessions of each transport netCfg enables at
// most, where it would keep more.
func capSessions(netCfg *ivnp.NetworkConfig, most int) {
	for _, tc := range []*ivnp.TransportConfig{&netCfg.NTCP2, &netCfg.SSU2, &netCfg.VTLS.TransportConfig, &netCfg.VQUIC.TransportConfig} {
		if tc.Enabled && (tc.MaxSessions <= 0 || tc.MaxSessions > most) {
			tc.MaxSessions = most
		}
	}
}

func applyMobileClientCaps(netCfg *ivnp.NetworkConfig) {
	const mobileMaxSessions = 16
	if netCfg.NTCP2.Enabled {
		netCfg.NTCP2.OutboundOnly = true
		netCfg.NTCP2.MaxSessions = mobileMaxSessions
		netCfg.NTCP2.Keepalive = 45 * time.Second
	}
	if netCfg.VTLS.Enabled {
		netCfg.VTLS.OutboundOnly = true
		netCfg.VTLS.MaxSessions = mobileMaxSessions
		netCfg.VTLS.Keepalive = 45 * time.Second
	}
	if netCfg.SSU2.Enabled {
		netCfg.SSU2.OutboundOnly = true
		netCfg.SSU2.MaxSessions = mobileMaxSessions
		netCfg.SSU2.Keepalive = 22 * time.Second
	}
	if netCfg.VQUIC.Enabled {
		netCfg.VQUIC.OutboundOnly = true
		netCfg.VQUIC.MaxSessions = mobileMaxSessions
		netCfg.VQUIC.Keepalive = 22 * time.Second
	}
}
