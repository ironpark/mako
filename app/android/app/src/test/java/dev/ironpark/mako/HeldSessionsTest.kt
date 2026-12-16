package dev.ironpark.mako

import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import kotlin.random.Random

class HeldSessionsTest {
    private fun s(id: String, node: String) = SessionInfo.newBuilder().setId(id).setNodeId(node).build()
    private fun n(id: String, hops: Int) = Node.newBuilder().setId(id).setHops(hops).build()
    private fun ids(l: List<SessionInfo>) = l.map { it.id }.sorted()

    private val a1 = s("a1", "A")
    private val a2 = s("a2", "A")
    private val b1 = s("b1", "B")

    @Test fun aComputerThatCannotBeReachedKeepsWhatItLastSaid() {
        val h = HeldSessions()
        h.merge(listOf(a1, a2, b1), listOf(n("A", 1), n("B", 1)), 0)
        // B's link drops: the node forgets its report at once.
        assertEquals(listOf("a1", "a2", "b1"), ids(h.merge(listOf(a1, a2), listOf(n("A", 1), n("B", 0)), 1_000)))
        // However long it stays away.
        assertEquals(listOf("a1", "a2", "b1"), ids(h.merge(listOf(a1, a2), listOf(n("A", 1), n("B", 0)), 600_000)))
    }

    @Test fun aComputerLinkedAgainHasAMomentToReport() {
        val h = HeldSessions()
        h.merge(listOf(a1, a2), listOf(n("A", 1)), 0)
        h.merge(emptyList(), listOf(n("A", 0)), 1_000)
        // Linked again, its report not yet in.
        assertEquals(listOf("a1", "a2"), ids(h.merge(emptyList(), listOf(n("A", 1)), 60_000)))
        assertEquals(listOf("a1", "a2"), ids(h.merge(emptyList(), listOf(n("A", 1)), 60_000 + HeldSessions.SETTLE_MS - 1)))
        // Reached, and still saying none: it has none.
        assertEquals(emptyList<String>(), ids(h.merge(emptyList(), listOf(n("A", 1)), 60_000 + HeldSessions.SETTLE_MS)))
    }

    @Test fun aReachableComputersListIsTakenAsItSays() {
        val h = HeldSessions()
        h.merge(listOf(a1, a2), listOf(n("A", 1)), 0)
        // One session ended; the other is still listed.
        assertEquals(listOf("a2"), ids(h.merge(listOf(a2), listOf(n("A", 1)), 1_000)))
        // And it stays ended when the link then drops.
        assertEquals(listOf("a2"), ids(h.merge(emptyList(), listOf(n("A", 0)), 2_000)))
    }

    @Test fun aComputerNoLongerKnownTakesItsSessionsWithIt() {
        val h = HeldSessions()
        h.merge(listOf(a1, b1), listOf(n("A", 1), n("B", 1)), 0)
        h.merge(listOf(a1), listOf(n("A", 1), n("B", 0)), 1_000)
        assertEquals(listOf("a1"), ids(h.merge(listOf(a1), listOf(n("A", 1)), 2_000)))
    }

    @Test fun aClosedSessionIsNotHeld() {
        val h = HeldSessions()
        h.merge(listOf(a1, a2), listOf(n("A", 1)), 0)
        h.forget("a1")
        assertEquals(listOf("a2"), ids(h.merge(emptyList(), listOf(n("A", 0)), 1_000)))
    }

    /**
     * Whatever lists and links come, in any order: what is listed shows; a
     * session shows only if listed, or last shown with its computer still
     * known and none of that computer's listed; and a computer no longer
     * known shows only what is listed of it.
     */
    @Test fun heldSessionsNeverHideOrInventSessions() {
        val nodeIds = listOf("A", "B", "C")
        val all = nodeIds.flatMap { node -> (1..3).map { s("$node$it", node) } }
        repeat(500) { seed ->
            val rnd = Random(seed)
            val h = HeldSessions()
            var shown = emptyList<SessionInfo>()
            var now = 0L
            repeat(40) {
                now += rnd.nextLong(0, 2 * HeldSessions.SETTLE_MS)
                val nodes = nodeIds.filter { rnd.nextInt(5) != 0 }.map { n(it, if (rnd.nextBoolean()) 1 else 0) }
                val known = nodes.map { it.id }.toSet()
                val listed = all.filter { it.nodeId in known && nodes.first { n -> n.id == it.nodeId }.hops > 0 && rnd.nextBoolean() }
                val out = h.merge(listed, nodes, now)
                val listedNodes = listed.map { it.nodeId }.toSet()
                assertTrue("seed $seed: listed sessions show", out.containsAll(listed))
                for (x in out - listed.toSet()) {
                    assertTrue("seed $seed: ${x.id} was shown before", x in shown)
                    assertTrue("seed $seed: ${x.id}'s computer is known", x.nodeId in known)
                    assertTrue("seed $seed: none of ${x.nodeId}'s is listed", x.nodeId !in listedNodes)
                }
                assertEquals("seed $seed: no session twice", out.size, out.map { it.id }.toSet().size)
                shown = out
            }
        }
    }
}
