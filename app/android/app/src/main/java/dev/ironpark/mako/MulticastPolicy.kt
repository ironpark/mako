package dev.ironpark.mako

import dev.ironpark.mako.v2.Node
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import org.json.JSONException
import org.json.JSONObject
import java.util.concurrent.atomic.AtomicLong

/**
 * When MeshService holds the Wi-Fi multicast lock, which mDNS needs to find
 * computers on the local network and which keeps the Wi-Fi radio awake.
 *
 * In the foreground the lock is held for as long as a LAN is up. In the
 * background it is held only through a bounded discovery window, opened when
 * there is something new to find: the service starting, a LAN arriving, or a
 * linked computer dropping while others are still unlinked. A computer that
 * is switched off therefore never keeps the phone's radio awake for good.
 */
internal object MulticastPolicy {
    /** How long a background discovery window holds the lock. */
    const val DISCOVERY_WINDOW_MS = 60_000L

    /** What of the network and the mesh decides whether to look again. */
    data class Snapshot(
        val hasUsableLan: Boolean,
        /** The computers linked to this phone directly. */
        val linked: Set<String>,
        /** Whether a known computer is not linked. */
        val hasUnlinked: Boolean,
    )

    fun snapshot(hasUsableLan: Boolean, nodes: List<Node>): Snapshot {
        val (linked, unlinked) = nodes.partition { it.linked() }
        return Snapshot(hasUsableLan, linked.mapTo(HashSet()) { it.id }, unlinked.isNotEmpty())
    }

    /** A computer trusts this phone over a link that is up. */
    private fun Node.linked(): Boolean =
        trustsUs && link != Mesh.LINK_DOWN && link != Mesh.LINK_LINKING

    /**
     * Whether going from [prev] to [next] opens a discovery window: the first
     * snapshot (the service starting), a LAN arriving, or a linked computer
     * dropping while a known one is unlinked.
     */
    fun opensWindow(prev: Snapshot?, next: Snapshot): Boolean {
        if (!next.hasUsableLan) return false
        if (prev == null || !prev.hasUsableLan) return true
        return next.hasUnlinked && !next.linked.containsAll(prev.linked)
    }

    /** Whether the multicast lock is to be held. */
    fun holds(mdnsEnabled: Boolean, hasUsableLan: Boolean, foreground: Boolean, discovering: Boolean): Boolean =
        mdnsEnabled && hasUsableLan && (foreground || discovering)

    /**
     * Whether the node's configuration (config.json) runs mDNS discovery. A
     * configuration not yet written, or not read, runs it, as the node's
     * defaults do.
     */
    fun mdnsEnabled(configJson: String?): Boolean {
        if (configJson.isNullOrBlank()) return true
        return try {
            JSONObject(configJson).optJSONObject("discovery")?.optBoolean("mdns", true) ?: true
        } catch (_: JSONException) {
            true
        }
    }
}

/**
 * The background discovery window open, by its generation: 0 while none is.
 * Each window opened gets a new generation and expires only itself, so a
 * window running out on another thread as a new one opens never closes the
 * new one.
 */
internal class DiscoveryWindow {
    private val windowGen = AtomicLong()
    private val open = MutableStateFlow(0L)

    /** The generation of the window open, 0 for none. */
    val generation: StateFlow<Long> = open.asStateFlow()

    val isOpen: Boolean get() = open.value != 0L

    /** Opens a new window, superseding any open, and returns its generation. */
    fun open(): Long {
        val gen = windowGen.incrementAndGet()
        open.value = gen
        return gen
    }

    /** Closes the window of generation [gen], if it is still the one open. */
    fun expire(gen: Long) {
        open.compareAndSet(gen, 0L)
    }

    /** Closes whatever window is open. */
    fun close() {
        open.value = 0L
    }
}
