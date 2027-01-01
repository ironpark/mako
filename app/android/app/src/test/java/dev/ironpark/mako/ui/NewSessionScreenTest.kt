package dev.ironpark.mako.ui

import dev.ironpark.mako.Mesh
import dev.ironpark.mako.v2.AgentInfo
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.workspace.WorkspaceView
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class NewSessionScreenTest {
    private fun node(
        id: String,
        name: String = id,
        trustsUs: Boolean = false,
        hops: Int = 0,
        via: String = "",
        link: String = "",
        agents: List<String> = listOf("claude", "shell"),
    ): Node = Node.newBuilder()
        .setId(id)
        .setName(name)
        .setTrustsUs(trustsUs)
        .setHops(hops)
        .setVia(via)
        .setLink(link)
        .addAllAgents(agents.map { AgentInfo.newBuilder().setName(it).build() })
        .build()

    @Test
    fun launchableNodesIncludesRelayedPeerAndExcludesUnreachableOrAgentless() {
        val a = node("a", "Node A", trustsUs = true, hops = 1)
        val b = node("b", "Node B", trustsUs = false, hops = 2, via = "a")
        val offlineDirect = node("c", "Node C", trustsUs = true, hops = 0, link = Mesh.LINK_DOWN)
        val agentlessRelayed = node("d", "Node D", trustsUs = false, hops = 2, via = "a", agents = emptyList())
        val stranger = node("e", "Stranger", trustsUs = false, hops = 0)

        val usable = launchableNodes(listOf(a, b, offlineDirect, agentlessRelayed, stranger))
        assertEquals(listOf("a", "b"), usable.map { it.id })
    }

    @Test
    fun initialLaunchNodeIdSelectsRelayedNodeWhenPassedFromNodeSheet() {
        val a = node("a", "Node A", trustsUs = true, hops = 1)
        val b = node("b", "Node B", trustsUs = false, hops = 2, via = "a")
        val usable = launchableNodes(listOf(a, b))

        assertEquals("b", initialLaunchNodeId(usable, initialNode = "b"))
        assertEquals("a", initialLaunchNodeId(usable, initialNode = ""))
        assertEquals("a", initialLaunchNodeId(usable, initialNode = "missing"))
        // Preserve requested initialNode while the node list has not populated yet.
        assertEquals("b", initialLaunchNodeId(emptyList(), initialNode = "b"))
    }

    @Test
    fun overviewManyNodesCountsRelayedReachableComputers() {
        val a = node("a", "Node A", trustsUs = true, hops = 1)
        val b = node("b", "Node B", trustsUs = false, hops = 2, via = "a")
        val overview = Overview(emptyList(), listOf(a, b), WorkspaceView(), emptyList())
        assertTrue(overview.manyNodes)
    }
}
