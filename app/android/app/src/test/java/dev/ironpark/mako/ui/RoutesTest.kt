package dev.ironpark.mako.ui

import dev.ironpark.mako.v2.Node
import org.junit.Assert.assertEquals
import org.junit.Test
import kotlin.random.Random

class RoutesTest {
    private fun node(id: String, hops: Int = 1, via: String = "") =
        Node.newBuilder().setId(id).setName(id).setHops(hops).setVia(via).setTrustsUs(true).build()

    @Test fun aComputerStandsUnderTheOneItIsReachedThrough() {
        val ways = routes(listOf(node("far", 2, "hub"), node("hub"), node("alone"), node("deep", 4, "hub")))
        assertEquals(listOf("alone", "hub"), ways.map { it.node.id })
        assertEquals(listOf("deep" to 2, "far" to 0), ways[1].beyond.map { it.node.id to it.skipped })
    }

    @Test fun theWayNamesOnlyWhatTheNodeNames() {
        val hub = node("hub")
        val far = node("far", 2, "hub")
        val deep = node("deep", 4, "hub")
        val nodes = listOf(hub, far, deep)
        assertEquals(listOf(Stop.Phone, Stop.At(hub)), trail(hub, nodes))
        assertEquals(listOf(Stop.Phone, Stop.At(hub), Stop.At(far)), trail(far, nodes))
        assertEquals(listOf(Stop.Phone, Stop.At(hub), Stop.Unnamed(2), Stop.At(deep)), trail(deep, nodes))
        // Through one that is not in the list: it is one more that has no name.
        assertEquals(listOf(Stop.Phone, Stop.Unnamed(3), Stop.At(deep)), trail(deep, listOf(deep)))
        assertEquals(3, routes(listOf(deep)).single().skipped)
    }

    @Test fun whateverTheNodesSayEachIsDrawnOnceAndTheWayIsAsLongAsItsHops() {
        val r = Random(7)
        repeat(2_000) {
            val ids = List(r.nextInt(1, 9)) { i -> "n$i" }
            // via may name itself, one that is relayed too, one not listed, or nothing.
            val nodes = ids.map { node(it, hops = r.nextInt(0, 6), via = (ids + "gone" + "").random(r)) }
            val ways = routes(nodes)
            assertEquals(ids.sorted(), (ways.map { it.node.id } + ways.flatMap { w -> w.beyond.map { it.node.id } }).sorted())
            for (n in nodes) {
                val steps = trail(n, nodes).drop(1).sumOf { if (it is Stop.Unnamed) it.count else 1 }
                assertEquals(if (n.relayed()) n.hops else 1, steps)
            }
        }
    }
}
