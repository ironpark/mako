package dev.ironpark.mako

import dev.ironpark.mako.MulticastPolicy.Snapshot
import dev.ironpark.mako.v2.Node
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.concurrent.CyclicBarrier
import kotlin.concurrent.thread

class MulticastPolicyTest {
    @Test fun lockIsHeldOnlyOnAUsableLanWithMdnsAndAReasonToLook() {
        data class Case(val mdns: Boolean, val lan: Boolean, val fg: Boolean, val finding: Boolean, val want: Boolean)
        val cases = listOf(
            Case(mdns = true, lan = true, fg = true, finding = false, want = true),
            Case(mdns = true, lan = true, fg = false, finding = true, want = true),
            // In the background, out of a discovery window: never, so a computer
            // switched off does not keep the radio awake.
            Case(mdns = true, lan = true, fg = false, finding = false, want = false),
            // No LAN to multicast on: never, even in the foreground or a window.
            Case(mdns = true, lan = false, fg = true, finding = true, want = false),
            // mDNS off: never.
            Case(mdns = false, lan = true, fg = true, finding = true, want = false),
        )
        for (c in cases) {
            assertEquals(c.toString(), c.want, MulticastPolicy.holds(c.mdns, c.lan, c.fg, c.finding))
        }
    }

    @Test fun discoveryWindowOpensOnStartLanArrivalAndALinkDroppingBesideUnlinkedPeers() {
        fun snap(lan: Boolean = true, linked: Set<String> = emptySet(), unlinked: Boolean = false) =
            Snapshot(lan, linked, unlinked)
        data class Case(val name: String, val prev: Snapshot?, val next: Snapshot, val want: Boolean)
        val cases = listOf(
            Case("service start on a LAN", null, snap(), true),
            Case("service start without a LAN", null, snap(lan = false), false),
            Case("LAN arriving", snap(lan = false), snap(), true),
            Case("LAN leaving", snap(), snap(lan = false), false),
            Case("nothing changed", snap(linked = setOf("a"), unlinked = true), snap(linked = setOf("a"), unlinked = true), false),
            Case("a linked peer drops beside unlinked peers", snap(linked = setOf("a", "b")), snap(linked = setOf("b"), unlinked = true), true),
            Case("the last linked peer drops and stays known", snap(linked = setOf("a")), snap(unlinked = true), true),
            Case("a linked peer is forgotten, none unlinked", snap(linked = setOf("a", "b")), snap(linked = setOf("b")), false),
            Case("a peer links", snap(unlinked = true), snap(linked = setOf("a")), false),
            Case("an unlinked peer appears", snap(linked = setOf("a")), snap(linked = setOf("a"), unlinked = true), false),
            Case("a link drops without a LAN", snap(lan = false, linked = setOf("a")), snap(lan = false, unlinked = true), false),
        )
        for (c in cases) {
            assertEquals(c.name, c.want, MulticastPolicy.opensWindow(c.prev, c.next))
        }
    }

    @Test fun snapshotCountsOnlyTrustedLiveLinksAsLinked() {
        fun node(id: String, trustsUs: Boolean, link: String) =
            Node.newBuilder().setId(id).setTrustsUs(trustsUs).setLink(link).build()
        val snap = MulticastPolicy.snapshot(
            hasUsableLan = true,
            nodes = listOf(
                node("up", trustsUs = true, link = "direct"),
                node("down", trustsUs = true, link = Mesh.LINK_DOWN),
                node("linking", trustsUs = true, link = Mesh.LINK_LINKING),
                node("stranger", trustsUs = false, link = "direct"),
            ),
        )
        assertEquals(Snapshot(hasUsableLan = true, linked = setOf("up"), hasUnlinked = true), snap)
        assertEquals(
            Snapshot(hasUsableLan = false, linked = setOf("up"), hasUnlinked = false),
            MulticastPolicy.snapshot(false, listOf(node("up", trustsUs = true, link = "direct"))),
        )
    }

    @Test fun mdnsFollowsTheNodeConfigurationAndDefaultsOn() {
        val cases = mapOf(
            null to true,
            "" to true,
            "{" to true,
            "{}" to true,
            """{"discovery":{}}""" to true,
            """{"discovery":{"mdns":true,"tailscale":false}}""" to true,
            """{"discovery":{"mdns":false,"tailscale":true}}""" to false,
        )
        for ((json, want) in cases) {
            assertEquals(json.toString(), want, MulticastPolicy.mdnsEnabled(json))
        }
    }

    @Test fun aDiscoveryWindowExpiresOnlyItself() {
        val w = DiscoveryWindow()
        assertFalse(w.isOpen)
        val first = w.open()
        val second = w.open()
        w.expire(first)
        assertTrue("an earlier window expiring closed a newer one", w.isOpen)
        w.expire(second)
        assertFalse(w.isOpen)
        val third = w.open()
        w.close()
        assertFalse(w.isOpen)
        w.expire(third)
        assertFalse(w.isOpen)
        assertTrue("generations only grow", third > second && second > first)
    }

    @Test fun aWindowExpiringOnAnotherThreadNeverClosesOneOpenedMeanwhile() {
        val w = DiscoveryWindow()
        repeat(2_000) {
            val old = w.open()
            val start = CyclicBarrier(2)
            var opened = 0L
            val expirer = thread { start.await(); w.expire(old) }
            val opener = thread { start.await(); opened = w.open() }
            expirer.join()
            opener.join()
            assertTrue("window $opened clobbered by expiring $old", w.isOpen)
            assertEquals(opened, w.generation.value)
        }
    }
}
