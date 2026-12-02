package dev.ironpark.mako

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.ParcelFileDescriptor
import android.util.Log
import dev.ironpark.mako.core.mobile.Mobile
import dev.ironpark.mako.core.mobile.SocketBinder
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import java.net.Inet4Address
import java.util.concurrent.ConcurrentHashMap

internal enum class NetworkTransport {
    WIFI,
    ETHERNET,
    CELLULAR,
    VPN,
    OTHER,
}

internal data class TrackedNetwork(
    val id: Long,
    val transport: NetworkTransport,
    val validated: Boolean = false,
    val linkSignature: String = "",
)

internal data class NetworkChangeDispatch(
    val kind: String,
    val networks: String,
    val resetConnections: Boolean,
)

/**
 * Pure-Kotlin state machine tracking active Android networks, emitting minimal
 * IVNP network-change transitions and selecting per-socket target networks for
 * concurrent Wi-Fi and cellular links.
 */
internal class NetworkTransitionTracker {
    private val tracked = LinkedHashMap<Long, TrackedNetwork>()
    private var initialized = false

    @Synchronized
    fun onAvailable(network: TrackedNetwork): List<NetworkChangeDispatch> {
        val wasEmpty = tracked.isEmpty()
        val hadLan = hasLanNetwork()
        val prevPreferred = preferredInternetNetwork()?.id

        tracked[network.id] = network
        if (!initialized) {
            initialized = true
            return emptyList()
        }
        if (wasEmpty) {
            return listOf(NetworkChangeDispatch(KIND_UP, "", true))
        }
        if (network.transport.isLanCapable() && !hadLan) {
            return listOf(NetworkChangeDispatch(KIND_UP, "", true))
        }
        val nextPreferred = preferredInternetNetwork()?.id
        if (nextPreferred != prevPreferred) {
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, "", true))
        }
        return emptyList()
    }

    @Synchronized
    fun onCapabilitiesChanged(
        id: Long,
        transport: NetworkTransport,
        validated: Boolean,
    ): List<NetworkChangeDispatch> {
        val prev = tracked[id]
            ?: return onAvailable(TrackedNetwork(id = id, transport = transport, validated = validated))
        if (prev.transport == transport && prev.validated == validated) {
            return emptyList()
        }
        val prevPreferred = preferredInternetNetwork()?.id
        tracked[id] = prev.copy(transport = transport, validated = validated)
        val nextPreferred = preferredInternetNetwork()?.id
        if (nextPreferred == prevPreferred) {
            return emptyList()
        }
        if (transport.isLanCapable() && validated && !prev.validated) {
            return listOf(NetworkChangeDispatch(KIND_UP, "", true))
        }
        return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, "", true))
    }

    @Synchronized
    fun onLinkPropertiesChanged(id: Long, linkSignature: String): List<NetworkChangeDispatch> {
        if (linkSignature.isEmpty()) return emptyList()
        val prev = tracked[id] ?: return emptyList()
        if (prev.linkSignature.isEmpty()) {
            // Android emits an initial LinkProperties callback right after onAvailable.
            tracked[id] = prev.copy(linkSignature = linkSignature)
            return emptyList()
        }
        if (prev.linkSignature == linkSignature) {
            return emptyList()
        }
        tracked[id] = prev.copy(linkSignature = linkSignature)
        return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, "", true))
    }

    @Synchronized
    fun onLost(id: Long): List<NetworkChangeDispatch> {
        val prevPreferred = preferredInternetNetwork()?.id
        val removed = tracked.remove(id) ?: return emptyList()
        if (tracked.isEmpty()) {
            return listOf(NetworkChangeDispatch(KIND_DOWN, "", true))
        }
        if (removed.transport.isLanCapable() && !hasLanNetwork()) {
            return listOf(
                NetworkChangeDispatch(KIND_DOWN, LAN_NETWORK, true),
                NetworkChangeDispatch(KIND_TOPOLOGY, "", true),
            )
        }
        if (prevPreferred == id || removed.transport == NetworkTransport.VPN) {
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, "", true))
        }
        return emptyList()
    }

    /**
     * Picks a specific OS network handle to bind a newly created socket to, or
     * returns null to defer to Android's system default routing.
     *
     * When a VPN is active, binding is skipped so Android VPN policies remain
     * intact. When Wi-Fi/Ethernet and cellular are concurrently active, RFC1918
     * LAN targets stay pinned to Wi-Fi/Ethernet while public WAN targets prefer
     * validated Wi-Fi/Ethernet and fail over to validated cellular immediately
     * if Wi-Fi loses validation (for example behind a captive portal).
     */
    @Synchronized
    fun selectNetworkForAddress(address: String?): Long? {
        if (tracked.values.any { it.transport == NetworkTransport.VPN }) {
            return null
        }
        val host = extractHost(address) ?: return null
        val ipv4 = parseIPv4(host) ?: return null
        if (isLoopbackIPv4(ipv4) || isLinkLocalIPv4(ipv4) || isCGNATIPv4(ipv4)) {
            return null
        }
        if (isPrivateLanIPv4(ipv4)) {
            return preferredLanNetwork()?.id
        }
        val lan = preferredLanNetwork()
        val cell = preferredCellularNetwork()
        if (lan != null && cell != null) {
            return when {
                lan.validated -> lan.id
                cell.validated -> cell.id
                else -> lan.id
            }
        }
        return null
    }

    @Synchronized
    fun clear() {
        tracked.clear()
        initialized = false
    }

    private fun hasLanNetwork(): Boolean = tracked.values.any { it.transport.isLanCapable() }

    private fun preferredLanNetwork(): TrackedNetwork? =
        tracked.values
            .filter { it.transport.isLanCapable() }
            .maxWithOrNull(compareBy<TrackedNetwork>({ it.validated }, { it.transport == NetworkTransport.ETHERNET }, { it.id }))

    private fun preferredCellularNetwork(): TrackedNetwork? =
        tracked.values
            .filter { it.transport == NetworkTransport.CELLULAR }
            .maxWithOrNull(compareBy<TrackedNetwork>({ it.validated }, { it.id }))

    private fun preferredInternetNetwork(): TrackedNetwork? =
        tracked.values.maxWithOrNull(
            compareBy<TrackedNetwork>(
                { it.transport == NetworkTransport.VPN },
                { it.validated },
                { it.transport == NetworkTransport.ETHERNET },
                { it.transport == NetworkTransport.WIFI },
                { it.transport == NetworkTransport.CELLULAR },
                { it.id },
            )
        )

    companion object {
        internal const val KIND_TOPOLOGY = "topology"
        internal const val KIND_UP = "up"
        internal const val KIND_DOWN = "down"
        internal const val LAN_NETWORK = "lan"

        private fun NetworkTransport.isLanCapable(): Boolean =
            this == NetworkTransport.WIFI || this == NetworkTransport.ETHERNET

        internal fun extractHost(address: String?): String? {
            val trimmed = address?.trim().orEmpty()
            if (trimmed.isEmpty()) return null
            if (trimmed.startsWith("[")) {
                val close = trimmed.indexOf(']')
                return if (close > 1) trimmed.substring(1, close) else null
            }
            val firstColon = trimmed.indexOf(':')
            val lastColon = trimmed.lastIndexOf(':')
            return when {
                firstColon < 0 -> trimmed
                firstColon == lastColon -> trimmed.substring(0, firstColon)
                else -> trimmed // bare IPv6 literal
            }
        }

        private fun parseIPv4(host: String): IntArray? {
            val parts = host.split('.')
            if (parts.size != 4) return null
            val out = IntArray(4)
            for (i in 0 until 4) {
                val p = parts[i]
                if (p.isEmpty() || p.length > 3) return null
                val v = p.toIntOrNull() ?: return null
                if (v !in 0..255) return null
                out[i] = v
            }
            return out
        }

        private fun isLoopbackIPv4(ip: IntArray): Boolean = ip[0] == 127

        private fun isLinkLocalIPv4(ip: IntArray): Boolean = ip[0] == 169 && ip[1] == 254

        private fun isCGNATIPv4(ip: IntArray): Boolean = ip[0] == 100 && ip[1] in 64..127

        private fun isPrivateLanIPv4(ip: IntArray): Boolean =
            ip[0] == 10 ||
                (ip[0] == 172 && ip[1] in 16..31) ||
                (ip[0] == 192 && ip[1] == 168)
    }
}

/**
 * Coalesces rapid bursts of network callbacks over [delayMs] before invoking
 * [onFlush]. Uses an injectable scheduler so JVM unit tests verify debouncing
 * deterministically without real sleeps.
 */
internal class NetworkChangeDebouncer(
    private val delayMs: Long = DEFAULT_DEBOUNCE_MS,
    private val schedule: (delayMs: Long, task: Runnable) -> () -> Unit,
    private val onFlush: (List<NetworkChangeDispatch>) -> Unit,
) {
    private val pending = mutableListOf<NetworkChangeDispatch>()
    private var cancelTimer: (() -> Unit)? = null
    private var cancelled = false

    @Synchronized
    fun submit(events: List<NetworkChangeDispatch>) {
        if (cancelled || events.isEmpty()) return
        for (ev in events) {
            coalesceInto(pending, ev)
        }
        cancelTimer?.invoke()
        cancelTimer = schedule(delayMs, Runnable { flush() })
    }

    fun flush() {
        val batch: List<NetworkChangeDispatch>
        synchronized(this) {
            cancelTimer = null
            if (cancelled || pending.isEmpty()) return
            batch = pending.toList()
            pending.clear()
        }
        onFlush(batch)
    }

    @Synchronized
    fun cancel() {
        cancelled = true
        cancelTimer?.invoke()
        cancelTimer = null
        pending.clear()
    }

    companion object {
        const val DEFAULT_DEBOUNCE_MS = 250L

        internal fun coalesceInto(
            pending: MutableList<NetworkChangeDispatch>,
            next: NetworkChangeDispatch,
        ) {
            val anyReset = next.resetConnections || pending.any { it.resetConnections }
            if (next.networks.isEmpty() &&
                (next.kind == NetworkTransitionTracker.KIND_UP || next.kind == NetworkTransitionTracker.KIND_DOWN)
            ) {
                pending.clear()
                pending.add(next.copy(resetConnections = anyReset))
                return
            }
            if (next.kind == NetworkTransitionTracker.KIND_UP && next.networks.isNotEmpty()) {
                var mergedReset = next.resetConnections
                val iter = pending.iterator()
                while (iter.hasNext()) {
                    val item = iter.next()
                    if (item.kind == NetworkTransitionTracker.KIND_DOWN && item.networks == next.networks) {
                        mergedReset = mergedReset || item.resetConnections
                        iter.remove()
                    }
                }
                val updated = next.copy(resetConnections = mergedReset)
                val existingIdx = pending.indexOfFirst { it.kind == updated.kind && it.networks == updated.networks }
                if (existingIdx >= 0) {
                    val prev = pending[existingIdx]
                    pending[existingIdx] = prev.copy(resetConnections = prev.resetConnections || updated.resetConnections)
                } else {
                    pending.add(updated)
                }
                return
            }
            val existingIdx = pending.indexOfFirst { it.kind == next.kind && it.networks == next.networks }
            if (existingIdx >= 0) {
                val prev = pending[existingIdx]
                pending[existingIdx] = prev.copy(resetConnections = prev.resetConnections || next.resetConnections)
                return
            }
            pending.add(next)
        }
    }
}

/**
 * Bridges Android's [ConnectivityManager.NetworkCallback] and multi-NIC
 * [Network.bindSocket] into the embedded Go IVNP daemon.
 */
internal class AndroidNetworkMonitor(
    context: Context,
    private val scope: CoroutineScope,
) {
    private val cm = context.getSystemService(ConnectivityManager::class.java)
    private val tracker = NetworkTransitionTracker()
    private val networks = ConcurrentHashMap<Long, Network>()
    private val debouncer = NetworkChangeDebouncer(
        schedule = { delayMs, task ->
            val job: Job = scope.launch(Dispatchers.IO) {
                delay(delayMs)
                task.run()
            }
            val cancel: () -> Unit = { job.cancel() }
            cancel
        },
        onFlush = { batch ->
            for (ev in batch) {
                try {
                    Mobile.notifyNetworkChange(ev.kind, ev.networks, ev.resetConnections)
                } catch (e: Exception) {
                    Log.d(TAG, "notifyNetworkChange(${ev.kind}, ${ev.networks}) failed: ${e.message}")
                }
            }
        },
    )

    @Volatile
    private var registered = false

    val socketBinder: SocketBinder = object : SocketBinder {
        override fun bindSocket(fd: Int, network: String?, address: String?) {
            val targetId = tracker.selectNetworkForAddress(address) ?: return
            val target = networks[targetId] ?: return
            try {
                // ParcelFileDescriptor.fromFd duplicates fd onto the same kernel socket
                // so closing the duplicate never closes Go's underlying file descriptor.
                ParcelFileDescriptor.fromFd(fd).use { dup ->
                    target.bindSocket(dup.fileDescriptor)
                }
            } catch (e: Exception) {
                Log.d(TAG, "bindSocket($address -> $targetId) skipped: ${e.message}")
            }
        }
    }

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            val id = network.networkHandle
            networks[id] = network
            val caps = cm?.getNetworkCapabilities(network)
            val lp = cm?.getLinkProperties(network)
            val tracked = TrackedNetwork(
                id = id,
                transport = classifyTransport(caps),
                validated = caps?.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED) == true,
                linkSignature = formatLinkSignature(lp),
            )
            debouncer.submit(tracker.onAvailable(tracked))
        }

        override fun onCapabilitiesChanged(network: Network, networkCapabilities: NetworkCapabilities) {
            val id = network.networkHandle
            networks[id] = network
            val events = tracker.onCapabilitiesChanged(
                id = id,
                transport = classifyTransport(networkCapabilities),
                validated = networkCapabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED),
            )
            debouncer.submit(events)
        }

        override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
            val id = network.networkHandle
            networks[id] = network
            val events = tracker.onLinkPropertiesChanged(id, formatLinkSignature(linkProperties))
            debouncer.submit(events)
        }

        override fun onLost(network: Network) {
            val id = network.networkHandle
            networks.remove(id)
            debouncer.submit(tracker.onLost(id))
        }
    }

    fun start() {
        if (registered) return
        val manager = cm ?: return
        val req = NetworkRequest.Builder()
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .build()
        try {
            manager.registerNetworkCallback(req, callback)
            registered = true
        } catch (e: Exception) {
            Log.w(TAG, "registerNetworkCallback failed: ${e.message}")
        }
    }

    fun stop() {
        if (registered) {
            registered = false
            try {
                cm?.unregisterNetworkCallback(callback)
            } catch (_: Exception) {
            }
        }
        debouncer.cancel()
        networks.clear()
        tracker.clear()
    }

    companion object {
        private const val TAG = "MakoNetMonitor"

        private fun classifyTransport(caps: NetworkCapabilities?): NetworkTransport = when {
            caps == null -> NetworkTransport.OTHER
            caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) -> NetworkTransport.VPN
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> NetworkTransport.ETHERNET
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> NetworkTransport.WIFI
            caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> NetworkTransport.CELLULAR
            else -> NetworkTransport.OTHER
        }

        private fun formatLinkSignature(lp: LinkProperties?): String {
            if (lp == null) return ""
            val iface = lp.interfaceName.orEmpty()
            val addrs = lp.linkAddresses
                .mapNotNull { la ->
                    val addr = la.address ?: return@mapNotNull null
                    if (addr.isLoopbackAddress || addr.isLinkLocalAddress) return@mapNotNull null
                    val host = addr.hostAddress ?: return@mapNotNull null
                    if (addr is Inet4Address) "4:$host/${la.prefixLength}" else "6:$host/${la.prefixLength}"
                }
                .sorted()
            if (iface.isEmpty() && addrs.isEmpty()) return ""
            return "$iface|${addrs.joinToString(",")}"
        }
    }
}
