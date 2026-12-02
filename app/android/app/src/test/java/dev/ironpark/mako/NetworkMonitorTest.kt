package dev.ironpark.mako

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class NetworkMonitorTest {
    @Test fun initialNetworkAndInitialLinkPropertiesDoNotEmitSpuriousReset() {
        val tracker = NetworkTransitionTracker()
        val wifi = TrackedNetwork(id = 1L, transport = NetworkTransport.WIFI, validated = true)

        assertTrue(tracker.onAvailable(wifi).isEmpty())
        assertTrue(tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.10/24").isEmpty())
        // Identical link properties remain silent.
        assertTrue(tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.10/24").isEmpty())
    }

    @Test fun dhcpOrSsidIpChangeEmitsTopologyReset() {
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(TrackedNetwork(id = 1L, transport = NetworkTransport.WIFI, validated = true))
        tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.1.10/24")

        val events = tracker.onLinkPropertiesChanged(1L, "wlan0|4:192.168.2.44/24")
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", true)),
            events,
        )
    }

    @Test fun wifiToCellularFailoverEmitsLanDownThenTopologyAndWifiReturnEmitsUp() {
        val tracker = NetworkTransitionTracker()
        val wifi = TrackedNetwork(id = 10L, transport = NetworkTransport.WIFI, validated = true)
        val cell = TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true)

        assertTrue(tracker.onAvailable(wifi).isEmpty())
        // Secondary cellular coming online while validated Wi-Fi stays primary must not disrupt streams.
        assertTrue(tracker.onAvailable(cell).isEmpty())

        // Losing Wi-Fi while cellular stays up immediately fails over off "lan" and resets stale overlay sockets.
        assertEquals(
            listOf(
                NetworkChangeDispatch("down", "lan", true),
                NetworkChangeDispatch("topology", "", true),
            ),
            tracker.onLost(10L),
        )

        // Regaining Wi-Fi emits "up" so IVNP clears "lan" suppression and re-evaluates device-mesh.
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(wifi),
        )
    }

    @Test fun offlineAndReconnectEmitGlobalDownAndUp() {
        val tracker = NetworkTransitionTracker()
        val cell = TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true)
        assertTrue(tracker.onAvailable(cell).isEmpty())

        assertEquals(
            listOf(NetworkChangeDispatch("down", "", true)),
            tracker.onLost(20L),
        )
        assertEquals(
            listOf(NetworkChangeDispatch("up", "", true)),
            tracker.onAvailable(cell),
        )
    }

    @Test fun socketSelectionPinsLanToWifiFailsWanOverOnUnvalidatedWifiAndDefersOnVpn() {
        val tracker = NetworkTransitionTracker()
        tracker.onAvailable(TrackedNetwork(id = 10L, transport = NetworkTransport.WIFI, validated = true))
        tracker.onAvailable(TrackedNetwork(id = 20L, transport = NetworkTransport.CELLULAR, validated = true))

        // Concurrent validated Wi-Fi + cellular: both LAN and WAN prefer Wi-Fi; loopback/CGNAT stay system-default.
        assertEquals(10L, tracker.selectNetworkForAddress("192.168.1.50:4243"))
        assertEquals(10L, tracker.selectNetworkForAddress("10.0.0.5:4243"))
        assertEquals(10L, tracker.selectNetworkForAddress("203.0.113.10:443"))
        assertNull(tracker.selectNetworkForAddress("127.0.0.1:4243"))
        assertNull(tracker.selectNetworkForAddress("100.80.1.5:4243"))

        // Wi-Fi loses validation (captive portal): topology triggers failover and WAN binds to validated cellular
        // while local RFC1918 LAN probes stay pinned to Wi-Fi.
        assertEquals(
            listOf(NetworkChangeDispatch("topology", "", true)),
            tracker.onCapabilitiesChanged(10L, NetworkTransport.WIFI, validated = false),
        )
        assertEquals(10L, tracker.selectNetworkForAddress("192.168.1.50:4243"))
        assertEquals(20L, tracker.selectNetworkForAddress("203.0.113.10:443"))

        // Active VPN defers all socket binding to Android's VPN routing table.
        tracker.onAvailable(TrackedNetwork(id = 30L, transport = NetworkTransport.VPN, validated = true))
        assertNull(tracker.selectNetworkForAddress("192.168.1.50:4243"))
        assertNull(tracker.selectNetworkForAddress("203.0.113.10:443"))
    }

    @Test fun debouncerCoalescesBurstsPreservesWifiFailoverAndCancelsCleanly() {
        var scheduled: Runnable? = null
        var scheduleCalls = 0
        var cancelCalls = 0
        val flushed = mutableListOf<List<NetworkChangeDispatch>>()

        val debouncer = NetworkChangeDebouncer(
            delayMs = 250L,
            schedule = { _, task ->
                scheduleCalls++
                scheduled = task
                { cancelCalls++ }
            },
            onFlush = { flushed.add(it) },
        )

        // Wi-Fi loss burst + duplicate topology notification coalesces to [down(lan), topology("")].
        debouncer.submit(
            listOf(
                NetworkChangeDispatch("down", "lan", true),
                NetworkChangeDispatch("topology", "", false),
            )
        )
        debouncer.submit(listOf(NetworkChangeDispatch("topology", "", true)))
        assertEquals(2, scheduleCalls)
        assertEquals(1, cancelCalls)
        assertTrue(flushed.isEmpty())

        scheduled!!.run()
        assertEquals(1, flushed.size)
        assertEquals(
            listOf(
                NetworkChangeDispatch("down", "lan", true),
                NetworkChangeDispatch("topology", "", true),
            ),
            flushed[0],
        )

        // Rapid Wi-Fi flap (down lan -> up all) collapses to single global up.
        debouncer.submit(listOf(NetworkChangeDispatch("down", "lan", true)))
        debouncer.submit(listOf(NetworkChangeDispatch("up", "", false)))
        scheduled.run()
        assertEquals(2, flushed.size)
        assertEquals(listOf(NetworkChangeDispatch("up", "", true)), flushed[1])

        // Cancelled debouncer drops pending dispatches.
        debouncer.submit(listOf(NetworkChangeDispatch("topology", "", true)))
        debouncer.cancel()
        scheduled.run()
        assertEquals(2, flushed.size)
    }
}
