package dev.ironpark.mako

import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo

/**
 * HeldSessions keeps the sessions a computer last reported while this device
 * cannot reach it, as the list says it does ("What shows is what it last
 * said"). The node lists only the sessions of computers it has a route to,
 * and it forgets a peer's report the moment that peer's link drops. Without
 * this, a link that drops for a moment would empty the computer's sessions,
 * and a session open on screen would close.
 *
 * A computer the node cannot reach (hops == 0) keeps its sessions as held.
 * A computer it reaches is described by the node's list, except that when
 * every one of its sessions is missing from the list at once they are held
 * for [SETTLE_MS] more: a computer that just linked again has not sent its
 * first report yet, and the list of nodes this is checked against may be a
 * moment older than the list of sessions. A computer the node no longer
 * lists at all loses its held sessions.
 */
internal class HeldSessions {
    private var last: Map<String, List<SessionInfo>> = emptyMap()
    private val missingSince = HashMap<String, Long>()

    /**
     * Returns [listed] plus the held sessions of computers in [nodes] whose
     * sessions it leaves out, and remembers the result for the next call.
     */
    @Synchronized
    fun merge(listed: List<SessionInfo>, nodes: List<Node>, now: Long): List<SessionInfo> {
        val listedBy = listed.groupBy { it.nodeId }
        val known = nodes.associateBy { it.id }
        missingSince.keys.retainAll { it in known && it !in listedBy }
        val out = listed.toMutableList()
        for ((id, held) in last) {
            val node = known[id] ?: continue
            if (id in listedBy) continue
            if (node.hops == 0) {
                // The clock starts again when it is reached again.
                missingSince.remove(id)
                out += held
            } else if (now - missingSince.getOrPut(id) { now } < SETTLE_MS) {
                out += held
            }
        }
        last = out.groupBy { it.nodeId }
        return out
    }

    /** Forgets session [id], closed on purpose, so it is not held. */
    @Synchronized
    fun forget(id: String) {
        last = last.mapValues { (_, ss) -> ss.filterNot { it.id == id } }.filterValues { it.isNotEmpty() }
    }

    companion object {
        /** How long a reachable computer's sessions are held after all of them leave the list. */
        const val SETTLE_MS = 10_000L
    }
}
