package dev.ironpark.mako.ui

import dev.ironpark.mako.v2.Node

// How this phone reaches each computer. The node says two things of it: how
// many daemons a request goes through, and which it goes to first; those
// between, where there are more, it does not name, and neither is made up.

/** A computer as this phone reaches it: directly, or through another, with [skipped] unnamed ones between the two. */
internal data class Route(val node: Node, val skipped: Int = 0, val beyond: List<Route> = emptyList())

/** Whether requests to this computer go through another. */
internal fun Node.relayed(): Boolean = hops > 1 && via.isNotEmpty() && via != id

/** The computers this phone reaches, those it reaches through another under that one; one whose way there is not among them stands by itself. */
internal fun routes(nodes: List<Node>): List<Route> {
    // Those with others beyond them last, so that what lies beyond stands at the end of the list and the map.
    val passed = nodes.filter { it.relayed() }.map { it.via }.toSet()
    val order = nodes.sortedWith(compareBy<Node> { it.id in passed }.thenBy(String.CASE_INSENSITIVE_ORDER) { it.name })
    val near = order.filterNot { it.relayed() }.map { it.id }.toSet()
    val far = order.filter { it.relayed() && it.via in near }.groupBy { it.via }
    return order.filter { it.id in near || it.via !in near }.map { n ->
        if (n.id in near) Route(n, beyond = far[n.id].orEmpty().map { Route(it, it.hops - 2) }) else Route(n, n.hops - 1)
    }
}

/** A stop on the way to a computer: a computer by name, or so many that are not named. */
internal sealed interface Stop {
    data object Phone : Stop
    data class At(val node: Node) : Stop
    data class Unnamed(val count: Int) : Stop
}

/** The way from this phone to a computer. */
internal fun trail(node: Node, nodes: List<Node>): List<Stop> = buildList {
    add(Stop.Phone)
    if (node.relayed()) {
        val first = nodes.firstOrNull { it.id == node.via }
        if (first != null) add(Stop.At(first))
        val between = node.hops - if (first != null) 2 else 1
        if (between > 0) add(Stop.Unnamed(between))
    }
    add(Stop.At(node))
}
