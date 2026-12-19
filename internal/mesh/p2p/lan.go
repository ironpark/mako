package p2p

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"

	"gosuda.org/ivnp"
)

// applyLANAdvertisedAddrs pins up to 2 filtered local interface IPv4 addresses
// on the "lan" network: primary LAN IP on NTCP2 + VQUIC, and Tailscale
// 100.64.0.0/10 IP (falling back to primary LAN IP) on VTLS + SSU2.
func applyLANAdvertisedAddrs(lanNet *ivnp.NetworkConfig, bind netip.AddrPort) (primaryLAN, tailscaleIP netip.Addr) {
	if bind.IsValid() && !bind.Addr().IsUnspecified() {
		lanNet.NTCP2.Advertised = bind
		lanNet.SSU2.Advertised = bind
		lanNet.VTLS.Advertised = bind
		lanNet.VQUIC.Advertised = bind
		return bind.Addr(), netip.Addr{}
	}
	if bind.IsValid() && bind.Addr().Is6() {
		// Do not assign IPv4 addresses onto an IPv6 wildcard bind.
		return netip.Addr{}, netip.Addr{}
	}
	primaryLAN, tailscaleIP = selectLANAddrsFunc()
	if !primaryLAN.IsValid() && !tailscaleIP.IsValid() {
		return netip.Addr{}, netip.Addr{}
	}
	lanIP, tsIP := primaryLAN, tailscaleIP
	if !lanIP.IsValid() {
		lanIP = tsIP
	}
	if !tsIP.IsValid() {
		tsIP = lanIP
	}
	port := bind.Port()
	lanNet.NTCP2.Advertised = netip.AddrPortFrom(lanIP, port)
	lanNet.VQUIC.Advertised = netip.AddrPortFrom(lanIP, port)
	lanNet.VTLS.Advertised = netip.AddrPortFrom(tsIP, port)
	lanNet.SSU2.Advertised = netip.AddrPortFrom(tsIP, port)
	return primaryLAN, tailscaleIP
}

type lanIface struct {
	Name  string
	Flags net.Flags
	Addrs []netip.Addr
}

// selectLANAddrs scans active host interfaces and selects at most one RFC1918
// LAN IPv4 address and one Tailscale CGNAT (100.64.0.0/10) IPv4 address,
// filtering out loopback, link-local, and virtual container/VM bridges.
func selectLANAddrs() (primaryLAN, tailscaleIP netip.Addr) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return netip.Addr{}, netip.Addr{}
	}
	egress4, _ := defaultRouteEgressAddrs()
	list := make([]lanIface, 0, len(ifaces))
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		var ips []netip.Addr
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip, ok := netip.AddrFromSlice(ipNet.IP); ok {
				ips = append(ips, ip.Unmap())
			}
		}
		list = append(list, lanIface{
			Name:  iface.Name,
			Flags: iface.Flags,
			Addrs: ips,
		})
	}
	return pickLANAddrs(list, egress4)
}

// pickLANAddrs selects at most one RFC1918 LAN IPv4 address (preferring egress4
// when it belongs to an active non-virtual interface) and one Tailscale CGNAT
// IPv4 address.
func pickLANAddrs(ifaces []lanIface, egress4 netip.Addr) (primaryLAN, tailscaleIP netip.Addr) {
	if egress4.IsValid() {
		egress4 = egress4.Unmap()
	}
	matchedEgress := false
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		virtual := IsVirtualInterface(iface.Name)
		for _, ip := range iface.Addrs {
			if !ip.IsValid() {
				continue
			}
			ip = ip.Unmap()
			if !ip.Is4() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if isCGNAT(ip) {
				if !tailscaleIP.IsValid() {
					tailscaleIP = ip
				}
				continue
			}
			if virtual || iface.Flags&net.FlagPointToPoint != 0 {
				continue
			}
			if ip.IsPrivate() {
				if egress4.IsValid() && ip == egress4 {
					primaryLAN = ip
					matchedEgress = true
				} else if !matchedEgress && !primaryLAN.IsValid() {
					primaryLAN = ip
				}
			}
		}
	}
	return primaryLAN, tailscaleIP
}

func isContainerOrVMInterface(name string) bool {
	return isContainerOrVMInterfaceForOS(name, runtime.GOOS)
}

func isContainerOrVMInterfaceForOS(name, goos string) bool {
	lower := strings.ToLower(name)
	if goos == "darwin" && strings.HasPrefix(lower, "bridge") && lower != "bridge0" {
		return true
	}
	for _, prefix := range []string{
		"lo", "docker", "br-", "veth", "vmnet", "vmenet", "vboxnet", "virbr", "bridge100",
		"pktap", "awdl", "llw", "anpi", "ap",
		"vethernet", "virtualbox", "vmware", "hyper-v", "wsl",
		"cni", "flannel", "podman", "lxc", "kube",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// IsVirtualInterface reports whether name identifies a container, VM,
// loopback, or VPN tunnel interface that should be excluded from LAN and mDNS
// binding.
func IsVirtualInterface(name string) bool {
	if isContainerOrVMInterface(name) {
		return true
	}
	lower := strings.ToLower(name)
	for _, prefix := range []string{"utun", "tun", "tap", "wg", "zt", "tailscale"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// networkSnapshot returns a deterministic fingerprint of active non-loopback,
// non-container/VM interfaces (never excluding the interface owning egress4)
// and their IPv4 addresses and IPv6 /64 prefixes.
// Masking IPv6 addresses to /64 ignores RFC 4941 / SLAAC privacy IID rotations
// while still catching Wi-Fi/Ethernet/VPN transitions and prefix renumbering.
func networkSnapshot() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	egress4, egress6 := defaultRouteEgressAddrs()
	var entries []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		var ips []string
		ownsEgress4 := false
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if ip.Is4() {
				if egress4.IsValid() && ip == egress4 {
					ownsEgress4 = true
				}
				ips = append(ips, "4:"+ip.String())
			} else if ip.Is6() {
				prefix := netip.PrefixFrom(ip, 64).Masked()
				ips = append(ips, "6:"+prefix.String())
			}
		}
		if isContainerOrVMInterface(iface.Name) && !ownsEgress4 {
			continue
		}
		if len(ips) == 0 {
			continue
		}
		slices.Sort(ips)
		ips = slices.Compact(ips)
		entries = append(entries, iface.Name+"="+strings.Join(ips, ","))
	}
	slices.Sort(entries)
	if len(entries) == 0 {
		return ""
	}
	if egress := formatDefaultRouteEgress(egress4, egress6); egress != "" {
		entries = append(entries, egress)
	}
	return strings.Join(entries, ";")
}

// defaultRouteEgressAddrs queries the OS routing table via zero-packet UDP
// connect() calls to documentation addresses to learn the default-route IPv4
// address and IPv6 /64 prefix.
func defaultRouteEgressAddrs() (egress4 netip.Addr, egress6 netip.Prefix) {
	if c, err := net.Dial("udp4", "192.0.2.1:80"); err == nil {
		if ua, ok := c.LocalAddr().(*net.UDPAddr); ok {
			if ip, ok := netip.AddrFromSlice(ua.IP); ok {
				ip = ip.Unmap()
				if ip.Is4() && !ip.IsLoopback() && !ip.IsUnspecified() {
					egress4 = ip
				}
			}
		}
		_ = c.Close()
	}
	if c, err := net.Dial("udp6", "[2001:db8::1]:80"); err == nil {
		if ua, ok := c.LocalAddr().(*net.UDPAddr); ok {
			if ip, ok := netip.AddrFromSlice(ua.IP); ok && ip.Is6() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() {
				egress6 = netip.PrefixFrom(ip, 64).Masked()
			}
		}
		_ = c.Close()
	}
	return egress4, egress6
}

func formatDefaultRouteEgress(egress4 netip.Addr, egress6 netip.Prefix) string {
	var parts []string
	if egress4.IsValid() {
		parts = append(parts, "egress4="+egress4.String())
	}
	if egress6.IsValid() {
		parts = append(parts, "egress6="+egress6.String())
	}
	return strings.Join(parts, ";")
}

// defaultRouteEgressSnapshot queries the OS routing table via zero-packet UDP
// connect() calls to documentation addresses so default-gateway or route-metric
// switches between active NICs (with unchanged interface IPs) update the snapshot.
func defaultRouteEgressSnapshot() string {
	egress4, egress6 := defaultRouteEgressAddrs()
	return formatDefaultRouteEgress(egress4, egress6)
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func (h *Host) allowAdmittedLANIP(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	ip = ip.Unmap()
	if ip.IsPrivate() || isCGNAT(ip) || ip.IsLoopback() {
		return
	}
	h.admittedLANMu.Lock()
	if h.admittedLANIPs == nil {
		h.admittedLANIPs = map[netip.Addr]struct{}{}
	}
	h.admittedLANIPs[ip] = struct{}{}
	h.admittedLANMu.Unlock()
}

func (h *Host) isAdmittedLANIP(ip netip.Addr) bool {
	h.admittedLANMu.RLock()
	_, ok := h.admittedLANIPs[ip]
	h.admittedLANMu.RUnlock()
	return ok
}

// IVNP invokes admission both for sockets and synchronously during RouterInfo
// import. Only the latter has no socket address. Bind that approval to the exact
// signed record validated against the probe, never to the peer in general.
type lanImportKey struct{}

func (h *Host) lanPeerAdmission(ctx context.Context, peer ivnp.PeerAdmission) error {
	if h.allowLoopback {
		return nil
	}
	if peer.RemoteAddr == nil {
		raw, _ := ctx.Value(lanImportKey{}).([]byte)
		if !peer.Inbound && len(raw) > 0 && bytes.Equal(raw, peer.RouterInfo.Bytes()) {
			return nil
		}
		return fmt.Errorf("%w: invalid LAN peer address", ivnp.ErrPeerDenied)
	}
	var ip netip.Addr
	switch addr := peer.RemoteAddr.(type) {
	case *net.TCPAddr:
		if a, ok := netip.AddrFromSlice(addr.IP); ok {
			ip = a.Unmap()
		}
	case *net.UDPAddr:
		if a, ok := netip.AddrFromSlice(addr.IP); ok {
			ip = a.Unmap()
		}
	default:
		if ap, err := netip.ParseAddrPort(peer.RemoteAddr.String()); err == nil {
			ip = ap.Addr().Unmap()
		}
	}
	if !ip.IsValid() {
		return fmt.Errorf("%w: invalid LAN peer address", ivnp.ErrPeerDenied)
	}
	if !isBasePermittedIP(ip, h.allowLoopback) {
		return fmt.Errorf("%w: LAN peer address %s denied", ivnp.ErrPeerDenied, ip)
	}
	if ip.IsPrivate() || isCGNAT(ip) || h.isAdmittedLANIP(ip) {
		return nil
	}
	return fmt.Errorf("%w: non-local LAN peer address %s denied", ivnp.ErrPeerDenied, ip)
}

func (h *Host) localProbePayload() (string, []byte) {
	router := h.routerPtr.Load()
	if router == nil || h.id == "" {
		return "", nil
	}
	var ri []byte
	if h.lanEnabled {
		ri, _ = router.ExportLocalRouterInfo(lanNetworkName)
	}
	return h.id.String(), ri
}

// ImportLANRouterInfo validates raw against SSRF/NetDB-poisoning rules and
// imports it into the local "lan" IVNP network context.
func (h *Host) ImportLANRouterInfo(ctx context.Context, raw []byte, probedAddr string) error {
	return h.ImportLANRouterInfoFrom(ctx, raw, probedAddr, netip.Addr{})
}

// ImportLANRouterInfoFrom validates raw using the verified socket IP observed
// during probing (when available) and imports it into the local "lan" context.
func (h *Host) ImportLANRouterInfoFrom(ctx context.Context, raw []byte, probedAddr string, probedIP netip.Addr) error {
	router := h.routerPtr.Load()
	if h == nil || router == nil || !h.lanEnabled || len(raw) == 0 {
		return nil
	}
	if err := validateProbedRouterInfo(raw, probedAddr, probedIP, h.allowLoopback); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, lanImportKey{}, raw)
	if _, err := router.ImportRouterInfo(ctx, lanNetworkName, raw); err != nil {
		return err
	}
	if probedIP.IsValid() {
		h.allowAdmittedLANIP(probedIP)
	} else if probedAddr != "" {
		if host, _, err := net.SplitHostPort(probedAddr); err == nil {
			if ip, err := netip.ParseAddr(host); err == nil {
				h.allowAdmittedLANIP(ip)
			}
		}
	}
	return nil
}

// NotifyNetworkChange forwards an OS-level network transition event to the
// embedded IVNP router, filtering unknown network handles and expanding empty
// NetworkChangeDown targets to all configured host networks.
func (h *Host) NotifyNetworkChange(ctx context.Context, change NetworkChange) error {
	if h == nil {
		return nil
	}
	router := h.routerPtr.Load()
	if router == nil {
		return nil
	}
	if ctx == nil {
		ctx = h.hostCtx()
	}
	var kind ivnp.NetworkChangeKind
	switch change.Kind {
	case NetworkChangeTopology:
		kind = ivnp.NetworkChangeTopology
	case NetworkChangeDown:
		kind = ivnp.NetworkChangeDown
	case NetworkChangeUp:
		kind = ivnp.NetworkChangeUp
	default:
		return fmt.Errorf("p2p: unknown network change kind %d", change.Kind)
	}
	var targets []string
	if len(change.Networks) > 0 {
		seen := make(map[string]struct{}, len(change.Networks))
		for _, raw := range change.Networks {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			if !slices.Contains(h.networkNames, name) {
				continue
			}
			seen[name] = struct{}{}
			targets = append(targets, name)
		}
		if len(targets) == 0 {
			return nil
		}
	} else if kind == ivnp.NetworkChangeDown {
		if len(h.networkNames) == 0 {
			return nil
		}
		targets = append([]string(nil), h.networkNames...)
	}
	err := router.NotifyNetworkChange(ctx, ivnp.NetworkChangeEvent{
		Kind:             kind,
		Networks:         targets,
		ResetConnections: change.ResetConnections,
	})
	if err != nil {
		h.logger().Warn("p2p network change failed",
			"kind", networkChangeKindName(change.Kind),
			"networks", targets,
			"reset", change.ResetConnections,
			"wake", false,
			"err", err,
		)
	} else {
		h.logger().Info("p2p network change",
			"kind", networkChangeKindName(change.Kind),
			"networks", targets,
			"reset", change.ResetConnections,
			"wake", false,
		)
	}
	return err
}

func (h *Host) dispatchNetworkChange(ctx context.Context, change NetworkChange) error {
	if h.notifyNetChangeFunc != nil {
		return h.notifyNetChangeFunc(ctx, change)
	}
	return h.NotifyNetworkChange(ctx, change)
}
