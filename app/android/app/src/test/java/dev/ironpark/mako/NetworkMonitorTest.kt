package dev.ironpark.mako

import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

class NetworkMonitorTest {
    @Test fun validationFlapsKeepPrivateTrafficOnTheSameWifi() {
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(TrackedNetwork(1L, NetworkTransport.WIFI, validated = true))
        tracker.onAvailable(TrackedNetwork(2L, NetworkTransport.CELLULAR, validated = true))
        tracker.finishStartup()
        for (valid in listOf(false, true)) {
            val events = tracker.onCapabilitiesChanged(1L, NetworkTransport.WIFI, valid)
            assertEquals(listOf(NetworkChangeDispatch(if (valid) "up" else "topology", "@wan", true)), events)
            assertEquals(1L, tracker.selectNetworkForAddress("192.168.0.3:4243"))
            assertEquals(if (valid) 1L else 2L, tracker.selectNetworkForAddress("203.0.113.10:443"))
        }
    }

    @Test fun subnetComparisonIgnoresAddressOrderAndHostBitsButKeepsPartialPrefixes() {
        fun subnet(ip: String) = LanSubnet(NetworkTransitionTracker.parseIp(ip)!!.bytes, 65, false)
        val first = subnet("fd00::1")
        val second = subnet("fd01::1")
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(TrackedNetwork(1L, NetworkTransport.WIFI, validated = true,
            linkSignature = "wlan0", lanSubnets = setOf(first, second)))
        tracker.finishStartup()
        val rotated = setOf(second, subnet("fd00::7fff:0:0:1"), first)
        assertEquals(2, rotated.size)
        assertTrue(tracker.onLinkPropertiesChanged(1L, "wlan0", lanSubnets = rotated).isEmpty())
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", true)),
            tracker.onLinkPropertiesChanged(1L, "wlan0", lanSubnets = setOf(second, subnet("fd00::8000:0:0:1"))),
        )
    }

    @Test fun multiNetworkStartupSettlingEmitsNoSpuriousReset() {
        val tracker = NetworkTransitionTracker()
        val wifi = TrackedNetwork(id = 1L, transport = NetworkTransport.WIFI, validated = true)
        val cell = TrackedNetwork(id = 2L, transport = NetworkTransport.CELLULAR, validated = true)

        // Even when cellular arrives before Wi-Fi during initial callback replay,
        // startup settling suppresses spurious connection resets.
        assertTrue(tracker.onAvailable(cell).isEmpty())
        assertTrue(tracker.onAvailable(wifi).isEmpty())
        assertTrue(tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.10/24").isEmpty())
        assertTrue(tracker.onLinkPropertiesChanged(2L, "rmnet0|4:10.1.2.3/32").isEmpty())

        tracker.finishStartup()

        // Identical link properties remain silent after startup settles.
        assertTrue(tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.10/24").isEmpty())
    }

    @Test fun offlineStartupSettlingEmitsUpWhenFirstNetworkConnects() {
        val tracker = NetworkTransitionTracker()
        // Boot offline: 0 networks arrive before startup settles.
        tracker.finishStartup()

        // Two-step Android 11+ arrival: onAvailable placeholder followed by onCapabilitiesChanged.
        assertTrue(
            tracker.onAvailable(
                TrackedNetwork(id = 1L, transport = NetworkTransport.OTHER, hasCapabilities = false)
            ).isEmpty()
        )
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onCapabilitiesChanged(1L, NetworkTransport.WIFI, validated = true),
        )
    }

    @Test fun dhcpOrPreferredPrefixChangeEmitsTopologyAndSecondaryCellularChangeIsIgnored() {
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(TrackedNetwork(id = 1L, transport = NetworkTransport.WIFI, validated = true))
        tracker.onAvailable(TrackedNetwork(id = 2L, transport = NetworkTransport.CELLULAR, validated = true))
        tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.10/24,6:2001:db8:1:2::/64")
        tracker.onLinkPropertiesChanged(2L, "rmnet0|6:2001:db8:9:9::/64")
        tracker.finishStartup()

        // Idle secondary cellular link renumbering must not reset preferred Wi-Fi sessions.
        assertTrue(tracker.onLinkPropertiesChanged(2L, "rmnet0|6:2001:db8:9:a::/64").isEmpty())

        // Preferred Wi-Fi DHCP or IPv6 /64 prefix change emits global topology reset.
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", true)),
            tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.2.44/24,6:2001:db8:1:2::/64"),
        )
    }

    @Test fun ipv6Prefix64FormattingIgnoresPrivacyIidRotations() {
        val addr1 = NetworkTransitionTracker.parseIp("2001:db8:abcd:1234:1111:2222:3333:4444")!!
        val addr2 = NetworkTransitionTracker.parseIp("2001:db8:abcd:1234:aaaa:bbbb:cccc:dddd")!!
        val otherPrefix = NetworkTransitionTracker.parseIp("2001:db8:abcd:5678::1")!!

        val p1 = NetworkTransitionTracker.formatIPv6Prefix64(addr1.bytes)
        val p2 = NetworkTransitionTracker.formatIPv6Prefix64(addr2.bytes)
        val p3 = NetworkTransitionTracker.formatIPv6Prefix64(otherPrefix.bytes)
        assertEquals("2001:db8:abcd:1234::/64", p1)
        assertEquals(p1, p2)
        assertFalse(p1 == p3)
    }

    @Test fun wifiToCellularFailoverAndUnvalidatedCaptivePortalWifiBehavior() {
        val tracker = NetworkTransitionTracker()
        val cell = TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true)
        tracker.onAvailable(cell)
        tracker.finishStartup()

        // Joining an unvalidated Wi-Fi (captive portal) while cellular is validated
        // must only notify "lan" without resetting active cellular WAN streams.
        assertEquals(
            listOf(NetworkChangeDispatch("up", "lan", true)),
            tracker.onAvailable(TrackedNetwork(id = 10L, transport = NetworkTransport.WIFI, validated = false)),
        )

        // Link renumbering on non-preferred Wi-Fi stays LAN-scoped.
        assertTrue(tracker.onLinkPropertiesChanged(10L, "wlan0|4:192.168.1.10/24").isEmpty())
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "lan", true)),
            tracker.onLinkPropertiesChanged(10L, "wlan0|4:192.168.1.20/24"),
        )

        // Losing unvalidated Wi-Fi while cellular stays preferred only emits down("lan").
        assertEquals(
            listOf(NetworkChangeDispatch("down", "lan", true)),
            tracker.onLost(10L),
        )

        // Joining validated Wi-Fi promotes preferred internet route and emits global up.
        val validatedWifi = TrackedNetwork(id = 11L, transport = NetworkTransport.WIFI, validated = true)
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(validatedWifi),
        )

        // Losing validated Wi-Fi while cellular remains emits down("lan") then WAN topology.
        assertEquals(
            listOf(
                NetworkChangeDispatch("down", "lan", true),
                NetworkChangeDispatch("topology", "@wan", true),
            ),
            tracker.onLost(11L),
        )
    }

    @Test fun validationOnlyRestartsWanButDozeUnblockRestoresAllNetworks() {
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(TrackedNetwork(id = 1L, transport = NetworkTransport.WIFI, validated = false))
        tracker.finishStartup()

        // Single active network passing captive-portal validation emits WAN up,
        // keeping the sockets already on it.
        assertEquals(
            listOf(NetworkChangeDispatch("up", "@wan", false)),
            tracker.onCapabilitiesChanged(1L, NetworkTransport.WIFI, validated = true),
        )

        // Blocking sole network (Doze/standby) emits global down; unblocking emits global up.
        assertEquals(
            listOf(NetworkChangeDispatch("down", "", true)),
            tracker.onBlockedStatusChanged(1L, blocked = true),
        )
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onBlockedStatusChanged(1L, blocked = false),
        )
    }

    @Test fun offlineAndReconnectEmitGlobalDownAndUp() {
        val tracker = NetworkTransitionTracker()
        val cell = TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true)
        tracker.onAvailable(cell)
        tracker.finishStartup()

        assertEquals(
            listOf(NetworkChangeDispatch("down", "", true)),
            tracker.onLost(20L),
        )
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(cell),
        )
    }

    @Test fun socketSelectionSupportsIPv4IPv6DualLanAddressFamilyAndVpnDeferral() {
        val tracker = NetworkTransitionTracker()
        val ethSubnet = LanSubnet(NetworkTransitionTracker.parseIp("10.0.0.5")!!.bytes, 24, isV4 = true)
        val wifiSubnet = LanSubnet(NetworkTransitionTracker.parseIp("192.168.1.10")!!.bytes, 24, isV4 = true)
        val wifiUlaSubnet = LanSubnet(NetworkTransitionTracker.parseIp("fd12:3456:789a::1")!!.bytes, 64, isV4 = false)

        tracker.onAvailable(
            TrackedNetwork(
                id = 5L,
                transport = NetworkTransport.ETHERNET,
                validated = true,
                hasIPv4 = true,
                hasIPv6 = false,
                lanSubnets = setOf(ethSubnet),
            )
        )
        tracker.onAvailable(
            TrackedNetwork(
                id = 10L,
                transport = NetworkTransport.WIFI,
                validated = true,
                hasIPv4 = true,
                hasIPv6 = true,
                lanSubnets = setOf(wifiSubnet, wifiUlaSubnet),
            )
        )
        tracker.onAvailable(
            TrackedNetwork(
                id = 20L,
                transport = NetworkTransport.CELLULAR,
                validated = true,
                hasIPv4 = false,
                hasIPv6 = true,
            )
        )
        tracker.finishStartup()

        // Dual-LAN subnet matching routes each RFC1918/ULA peer to its owning LAN interface.
        assertEquals(5L, tracker.selectNetworkForAddress("10.0.0.42:4243"))
        assertEquals(10L, tracker.selectNetworkForAddress("192.168.1.50:4243"))
        assertEquals(10L, tracker.selectNetworkForAddress("[::ffff:192.168.1.50]:4243"))
        assertEquals(10L, tracker.selectNetworkForAddress("[fd12:3456:789a::99]:4243"))

        // Public IPv6 and NAT64 targets prefer validated Wi-Fi (Ethernet has no IPv6).
        assertEquals(10L, tracker.selectNetworkForAddress("[2001:db8::1]:443"))
        assertEquals(10L, tracker.selectNetworkForAddress("[64:ff9b::203.0.113.10]:443"))

        // Special addresses always defer to Android default routing.
        for (skip in listOf(
            "127.0.0.1:4243",
            "[::1]:4243",
            "0.0.0.0:4243",
            "[::]:4243",
            "169.254.1.2:4243",
            "[fe80::1%wlan0]:4243",
            "224.0.0.251:5353",
            "[ff02::fb]:5353",
            "255.255.255.255:4243",
            "100.80.1.5:4243",
        )) {
            assertNull("expected null binding for $skip", tracker.selectNetworkForAddress(skip))
        }

        // Wi-Fi loses validation: IPv6 WAN fails over to validated IPv6 cellular while
        // IPv4 WAN stays on validated Ethernet and Wi-Fi LAN stays pinned to Wi-Fi.
        assertTrue(tracker.onCapabilitiesChanged(10L, NetworkTransport.WIFI, validated = false).isEmpty())
        assertEquals(20L, tracker.selectNetworkForAddress("[2001:db8::1]:443"))
        assertEquals(5L, tracker.selectNetworkForAddress("203.0.113.10:443"))
        assertEquals(10L, tracker.selectNetworkForAddress("192.168.1.50:4243"))

        // Active VPN (full or split-tunnel) defers all socket binding to Android's VPN policy,
        // though the INTERNET callback seeing it does not say where the default route is.
        assertTrue(
            tracker.onAvailable(TrackedNetwork(id = 30L, transport = NetworkTransport.VPN, validated = true)).isEmpty(),
        )
        assertNull(tracker.selectNetworkForAddress("192.168.1.50:4243"))
        assertNull(tracker.selectNetworkForAddress("[2001:db8::1]:443"))
        assertNull(tracker.selectNetworkForAddress("203.0.113.10:443"))
    }

    @Test fun eventForwarderPreservesStrictFifoOrder() {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
        val received = CopyOnWriteArrayList<NetworkChangeDispatch>()
        val expected = listOf(
            NetworkChangeDispatch("down", "lan", true),
            NetworkChangeDispatch("topology", "", true),
            NetworkChangeDispatch("up", "", true),
        )
        val latch = CountDownLatch(expected.size)
        val forwarder = NetworkEventForwarder(scope) { ev ->
            received.add(ev)
            latch.countDown()
        }
        try {
            forwarder.submit(expected)
            assertTrue(latch.await(2, TimeUnit.SECONDS))
            assertEquals(expected, received.toList())
        } finally {
            forwarder.close()
            scope.cancel()
        }
    }

    @Test fun parseIpHandlesEdgeCases() {
        val mapped = NetworkTransitionTracker.parseIp("::ffff:192.168.1.1")
        assertNotNull(mapped)
        assertTrue(mapped!!.isV4)
        assertTrue(mapped.isPrivateLan())

        assertNull(NetworkTransitionTracker.parseIp("not-an-ip"))
        assertNull(NetworkTransitionTracker.parseIp("1::2::3"))
        assertNull(NetworkTransitionTracker.parseIp("256.0.0.1"))
    }

    @Test fun activeVpnPreservesPhysicalNetworkRoamingAndDeduplicatesFullTunnelCallbacks() {
        val tracker = NetworkTransitionTracker()
        val wifi = TrackedNetwork(id = 10L, transport = NetworkTransport.WIFI, validated = true)
        val cell = TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true)

        tracker.onAvailable(wifi)
        tracker.onAvailable(cell)
        tracker.onLinkPropertiesChanged(10L, "wlan0|4:192.168.1.10/24")
        tracker.onLinkPropertiesChanged(20L, "rmnet0|4:10.1.2.3/32")
        tracker.finishStartup()

        // Full-tunnel VPN matching both callback and vpnCallback emits topology once,
        // when vpnCallback learns its default route.
        assertTrue(tracker.onVpnAvailable(30L).isEmpty())
        assertTrue(tracker.onCapabilitiesChanged(30L, NetworkTransport.VPN, validated = true).isEmpty())
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", true)),
            tracker.onVpnLinkPropertiesChanged(30L, hasDefaultRoute = true),
        )
        assertTrue(tracker.onVpnLinkPropertiesChanged(30L, hasDefaultRoute = true).isEmpty())

        // While VPN is active, socket binding is completely deferred.
        assertNull(tracker.selectNetworkForAddress("192.168.1.50:4243"))
        assertNull(tracker.selectNetworkForAddress("203.0.113.10:443"))

        // Physical Wi-Fi DHCP renumbering still emits global topology while VPN is active.
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", true)),
            tracker.onLinkPropertiesChanged(10L, "wlan0|4:192.168.2.50/24"),
        )

        // Wi-Fi -> Cellular failover still emits down("lan") AND WAN topology while VPN is active.
        assertEquals(
            listOf(
                NetworkChangeDispatch("down", "lan", true),
                NetworkChangeDispatch("topology", "@wan", true),
            ),
            tracker.onLost(10L),
        )

        // Doze block/unblock on remaining physical cellular still fires while VPN is active.
        assertEquals(
            listOf(NetworkChangeDispatch("down", "", true)),
            tracker.onBlockedStatusChanged(20L, blocked = true),
        )
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onBlockedStatusChanged(20L, blocked = false),
        )

        // Losing last physical network emits global down even though VPN TUN handle stays open;
        // regaining physical network emits global up.
        assertEquals(
            listOf(NetworkChangeDispatch("down", "", true)),
            tracker.onLost(20L),
        )
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(cell),
        )

        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(wifi),
        )

        // Disabling the exit node while keeping split-tunnel Tailscale connected takes
        // the default route off the tunnel: connections reset, and socket binding stays
        // deferred to the VPN still up.
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", true)),
            tracker.onVpnLinkPropertiesChanged(30L, hasDefaultRoute = false),
        )
        assertNull(tracker.selectNetworkForAddress("192.168.1.50:4243"))
        assertNull(tracker.selectNetworkForAddress("203.0.113.10:443"))
        // The INTERNET callback losing it says nothing: vpnCallback owns its lifecycle.
        assertTrue(tracker.onLost(30L).isEmpty())
        assertNull(tracker.selectNetworkForAddress("203.0.113.10:443"))
        // The split tunnel leaving only refreshes topology.
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", false)),
            tracker.onVpnLost(30L),
        )
        assertEquals(10L, tracker.selectNetworkForAddress("203.0.113.10:443"))
    }

    @Test fun routeReachabilityChangeWithoutAddressRenumberingEmitsTopology() {
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(
            TrackedNetwork(id = 10L, transport = NetworkTransport.WIFI, validated = true, hasIPv4 = true, hasIPv6 = true)
        )
        tracker.onAvailable(
            TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true, hasIPv4 = false, hasIPv6 = true)
        )
        tracker.onLinkPropertiesChanged(10L, "wlan0|4:192.168.1.10/24", hasIPv4 = true, hasIPv6 = true)
        tracker.onLinkPropertiesChanged(20L, "rmnet0|6:2001:db8:9::/64", hasIPv4 = false, hasIPv6 = true)
        tracker.finishStartup()

        assertEquals(10L, tracker.selectNetworkForAddress("[2001:db8::1]:443"))

        // Losing Wi-Fi IPv6 default route without changing interface addresses flips
        // IPv6 WAN selection to cellular and notifies existing IVNP sessions.
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "@wan", true)),
            tracker.onLinkPropertiesChanged(10L, "wlan0|4:192.168.1.10/24", hasIPv4 = true, hasIPv6 = false),
        )
        assertEquals(20L, tracker.selectNetworkForAddress("[2001:db8::1]:443"))
    }

    @Test fun ipv6UlaOnlyWifiDoesNotHijackPublicIpv6WanFromIpv6Cellular() {
        val tracker = NetworkTransitionTracker()
        val ulaSubnet = LanSubnet(NetworkTransitionTracker.parseIp("fd12:3456:789a::1")!!.bytes, 64, isV4 = false)

        // IPv4-only Wi-Fi with local ULA subnet (hasIPv6 = false because no global IPv6 or ::/0 route).
        tracker.onAvailable(
            TrackedNetwork(
                id = 10L,
                transport = NetworkTransport.WIFI,
                validated = true,
                hasIPv4 = true,
                hasIPv6 = false,
                lanSubnets = setOf(ulaSubnet),
            )
        )
        // IPv6-capable cellular.
        tracker.onAvailable(
            TrackedNetwork(
                id = 20L,
                transport = NetworkTransport.CELLULAR,
                validated = true,
                hasIPv4 = false,
                hasIPv6 = true,
            )
        )
        tracker.finishStartup()

        // ULA LAN target stays pinned to Wi-Fi, while public IPv6 WAN binds to cellular.
        assertEquals(10L, tracker.selectNetworkForAddress("[fd12:3456:789a::42]:4243"))
        assertEquals(10L, tracker.selectNetworkForAddress("[fd99:1111::1]:4243"))
        assertEquals(20L, tracker.selectNetworkForAddress("[2001:db8::1]:443"))
        assertEquals(10L, tracker.selectNetworkForAddress("203.0.113.10:443"))
    }

    @Test fun blockedNetworkConsistencyOnArrivalAndLoss() {
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(TrackedNetwork(id = 10L, transport = NetworkTransport.WIFI, validated = true))
        tracker.onAvailable(TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true, blocked = true))
        tracker.finishStartup()

        // Losing the sole unblocked network while only a blocked network remains emits global down.
        assertEquals(
            listOf(NetworkChangeDispatch("down", "", true)),
            tracker.onLost(10L),
        )
        // Subsequently losing the already-blocked network must not emit a duplicate global down.
        assertTrue(tracker.onLost(20L).isEmpty())

        // An unblocked cellular network arriving while offline emits global up.
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(TrackedNetwork(id = 21L, transport = NetworkTransport.CELLULAR, validated = true)),
        )

        // Blocking and unblocking Wi-Fi while cellular stays usable emits symmetric LAN down/up.
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(TrackedNetwork(id = 11L, transport = NetworkTransport.WIFI, validated = true)),
        )
        assertEquals(
            listOf(
                NetworkChangeDispatch("down", "lan", true),
                NetworkChangeDispatch("topology", "@wan", true),
            ),
            tracker.onBlockedStatusChanged(11L, blocked = true),
        )
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onBlockedStatusChanged(11L, blocked = false),
        )
    }

    /** One transition from a settled starting state, and what it must dispatch. */
    private class Transition(
        val name: String,
        val setup: NetworkTransitionTracker.() -> Unit,
        val act: NetworkTransitionTracker.() -> List<NetworkChangeDispatch>,
        val want: List<NetworkChangeDispatch>,
        val lanAfter: Boolean,
    )

    @Test fun connectionResetsAreKeptForRouteChangesOnly() {
        fun wifi(validated: Boolean = true) = TrackedNetwork(1L, NetworkTransport.WIFI, validated = validated)
        fun cell(validated: Boolean = true) = TrackedNetwork(2L, NetworkTransport.CELLULAR, validated = validated)
        val wanUp = { reset: Boolean -> listOf(NetworkChangeDispatch("up", "@wan", reset)) }
        val topology = { reset: Boolean -> listOf(NetworkChangeDispatch("topology", "", reset)) }
        val cases = listOf(
            Transition(
                "the preferred Wi-Fi passing validation keeps its sockets",
                setup = { onAvailable(wifi(validated = false)) },
                act = { onCapabilitiesChanged(1L, NetworkTransport.WIFI, validated = true) },
                want = wanUp(false), lanAfter = true,
            ),
            Transition(
                "the preferred cellular passing validation keeps its sockets",
                setup = { onAvailable(cell(validated = false)) },
                act = { onCapabilitiesChanged(2L, NetworkTransport.CELLULAR, validated = true) },
                want = wanUp(false), lanAfter = false,
            ),
            Transition(
                "validation moving the preference onto Wi-Fi resets",
                setup = { onAvailable(wifi(validated = false)); onAvailable(cell()) },
                act = { onCapabilitiesChanged(1L, NetworkTransport.WIFI, validated = true) },
                want = wanUp(true), lanAfter = true,
            ),
            Transition(
                "validation of a network not preferred is silent",
                setup = { onAvailable(wifi()); onAvailable(cell(validated = false)) },
                act = { onCapabilitiesChanged(2L, NetworkTransport.CELLULAR, validated = true) },
                want = emptyList(), lanAfter = true,
            ),
            Transition(
                "losing validation moves the preference and resets",
                setup = { onAvailable(wifi()); onAvailable(cell()) },
                act = { onCapabilitiesChanged(1L, NetworkTransport.WIFI, validated = false) },
                want = listOf(NetworkChangeDispatch("topology", "@wan", true)), lanAfter = true,
            ),
            Transition(
                "an INTERNET-capable split-tunnel VPN arriving keeps connections",
                setup = { onAvailable(wifi()) },
                act = { splitTunnel(30L) },
                want = topology(false), lanAfter = true,
            ),
            Transition(
                "a split-tunnel VPN leaving keeps connections",
                setup = { onAvailable(wifi()); splitTunnel(30L) },
                act = { onLost(30L) + onVpnLost(30L) },
                want = topology(false), lanAfter = true,
            ),
            Transition(
                "a split-tunnel VPN's routes changing without a default route is silent",
                setup = { onAvailable(wifi()); splitTunnel(30L) },
                act = { onVpnLinkPropertiesChanged(30L, hasDefaultRoute = false) },
                want = emptyList(), lanAfter = true,
            ),
            Transition(
                "a full-tunnel exit-node VPN arriving resets",
                setup = { onAvailable(wifi()) },
                act = { fullTunnel(30L) },
                want = topology(true), lanAfter = true,
            ),
            Transition(
                "a split tunnel gaining an exit node resets",
                setup = { onAvailable(wifi()); splitTunnel(30L) },
                act = { onVpnLinkPropertiesChanged(30L, hasDefaultRoute = true) },
                want = topology(true), lanAfter = true,
            ),
            Transition(
                "a full tunnel losing its exit node resets",
                setup = { onAvailable(wifi()); fullTunnel(30L) },
                act = { onVpnLinkPropertiesChanged(30L, hasDefaultRoute = false) },
                want = topology(true), lanAfter = true,
            ),
            Transition(
                "a full tunnel seen by both callbacks resets once it leaves either way",
                setup = { onAvailable(wifi()); fullTunnel(30L) },
                act = { onVpnLost(30L) + onLost(30L) },
                want = topology(true), lanAfter = true,
            ),
            Transition(
                "a VPN whose routes are not yet known is not announced",
                setup = { onAvailable(wifi()) },
                act = { onVpnAvailable(30L) + onCapabilitiesChanged(30L, NetworkTransport.VPN, validated = true) + onVpnLost(30L) },
                want = emptyList(), lanAfter = true,
            ),
            Transition(
                "the preferred Wi-Fi renumbering resets",
                setup = { onAvailable(wifi()); onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.10/24") },
                act = { onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.11/24") },
                want = topology(true), lanAfter = true,
            ),
            Transition(
                "losing Wi-Fi resets and leaves no LAN",
                setup = { onAvailable(wifi()); onAvailable(cell()) },
                act = { onLost(1L) },
                want = listOf(NetworkChangeDispatch("down", "lan", true), NetworkChangeDispatch("topology", "@wan", true)),
                lanAfter = false,
            ),
            Transition(
                "blocking Wi-Fi resets and leaves no LAN",
                setup = { onAvailable(wifi()); onAvailable(cell()) },
                act = { onBlockedStatusChanged(1L, blocked = true) },
                want = listOf(NetworkChangeDispatch("down", "lan", true), NetworkChangeDispatch("topology", "@wan", true)),
                lanAfter = false,
            ),
            Transition(
                "Wi-Fi arriving beside cellular resets and brings a LAN",
                setup = { onAvailable(cell()) },
                act = { onAvailable(wifi()) },
                want = listOf(NetworkChangeDispatch("up", "", true)), lanAfter = true,
            ),
        )
        for (c in cases) {
            val tracker = NetworkTransitionTracker()
            c.setup(tracker)
            tracker.finishStartup()
            assertEquals(c.name, c.want, c.act(tracker))
            assertEquals("${c.name}: usable LAN", c.lanAfter, tracker.hasUsableLan())
        }
    }

    // A VPN as Android reports it: vpnCallback's arrival and routes, and the
    // INTERNET callback's capabilities, which every VPN carries.
    private fun NetworkTransitionTracker.vpn(id: Long, hasDefaultRoute: Boolean): List<NetworkChangeDispatch> =
        onVpnAvailable(id) +
            onAvailable(TrackedNetwork(id, NetworkTransport.OTHER, hasCapabilities = false)) +
            onCapabilitiesChanged(id, NetworkTransport.VPN, validated = true) +
            onVpnLinkPropertiesChanged(id, hasDefaultRoute)

    private fun NetworkTransitionTracker.splitTunnel(id: Long) = vpn(id, hasDefaultRoute = false)

    private fun NetworkTransitionTracker.fullTunnel(id: Long) = vpn(id, hasDefaultRoute = true)

    @Test fun vpnsDeferSocketBindingWhateverTheirRoutes() {
        for (hasDefaultRoute in listOf(false, true)) {
            val tracker = NetworkTransitionTracker()
            tracker.onAvailable(TrackedNetwork(10L, NetworkTransport.WIFI, validated = true))
            tracker.onLinkPropertiesChanged(10L, "wlan0|4:192.168.1.10/24", lanSubnets = setOf(LanSubnet(byteArrayOf(192.toByte(), 168.toByte(), 1, 0), 24, isV4 = true)))
            tracker.onAvailable(TrackedNetwork(20L, NetworkTransport.CELLULAR, validated = true))
            tracker.finishStartup()
            assertEquals(10L, tracker.selectNetworkForAddress("192.168.1.50:4243"))
            tracker.vpn(30L, hasDefaultRoute)
            assertNull("default route $hasDefaultRoute", tracker.selectNetworkForAddress("192.168.1.50:4243"))
            assertNull("default route $hasDefaultRoute", tracker.selectNetworkForAddress("203.0.113.10:443"))
            tracker.onLost(30L)
            tracker.onVpnLost(30L)
            assertEquals(10L, tracker.selectNetworkForAddress("192.168.1.50:4243"))
        }
    }

    @Test fun usableLanFollowsWifiAndEthernetButNotPlaceholdersOrVpns() {
        val tracker = NetworkTransitionTracker()
        assertFalse(tracker.hasUsableLan())
        // A network whose capabilities are not yet known is not a LAN yet.
        tracker.onAvailable(TrackedNetwork(1L, NetworkTransport.OTHER, hasCapabilities = false))
        assertFalse(tracker.hasUsableLan())
        tracker.onCapabilitiesChanged(1L, NetworkTransport.WIFI, validated = false)
        assertTrue("an unvalidated Wi-Fi still carries multicast", tracker.hasUsableLan())
        tracker.onVpnAvailable(30L)
        assertTrue(tracker.hasUsableLan())
        tracker.onBlockedStatusChanged(1L, blocked = true)
        assertFalse(tracker.hasUsableLan())
        tracker.onBlockedStatusChanged(1L, blocked = false)
        tracker.onAvailable(TrackedNetwork(2L, NetworkTransport.ETHERNET, validated = true))
        tracker.onLost(1L)
        assertTrue(tracker.hasUsableLan())
        tracker.clear()
        assertFalse(tracker.hasUsableLan())
    }
}
