package dev.ironpark.mako

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.Build
import android.os.ParcelFileDescriptor
import android.util.Log
import dev.ironpark.mako.core.mobile.Mobile
import dev.ironpark.mako.core.mobile.SocketBinder
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import java.net.Inet4Address
import java.net.Inet6Address
import java.util.concurrent.ConcurrentHashMap

internal enum class NetworkTransport {
    WIFI,
    ETHERNET,
    CELLULAR,
    VPN,
    OTHER,
}

internal data class ParsedIp(
    val isV4: Boolean,
    val bytes: ByteArray,
) {
    fun isSkipBinding(): Boolean = if (isV4) {
        val b0 = bytes[0].toInt() and 0xff
        val b1 = bytes[1].toInt() and 0xff
        val b2 = bytes[2].toInt() and 0xff
        val b3 = bytes[3].toInt() and 0xff
        b0 == 0 || // 0.0.0.0/8 unspecified
            b0 == 127 || // 127.0.0.0/8 loopback
            (b0 == 169 && b1 == 254) || // 169.254.0.0/16 link-local
            (b0 == 100 && b1 in 64..127) || // 100.64.0.0/10 CGNAT / Tailscale
            (b0 and 0xf0) == 0xe0 || // 224.0.0.0/4 multicast
            (b0 == 255 && b1 == 255 && b2 == 255 && b3 == 255) // limited broadcast
    } else {
        val b0 = bytes[0].toInt() and 0xff
        val b1 = bytes[1].toInt() and 0xff
        val allZeroPrefix = (0 until 15).all { bytes[it].toInt() == 0 }
        val isUnspecified = allZeroPrefix && bytes[15].toInt() == 0
        val isLoopback = allZeroPrefix && bytes[15].toInt() == 1
        val isLinkLocal = b0 == 0xfe && (b1 and 0xc0) == 0x80
        val isMulticast = b0 == 0xff
        isUnspecified || isLoopback || isLinkLocal || isMulticast
    }

    fun isPrivateLan(): Boolean = if (isV4) {
        val b0 = bytes[0].toInt() and 0xff
        val b1 = bytes[1].toInt() and 0xff
        b0 == 10 ||
            (b0 == 172 && b1 in 16..31) ||
            (b0 == 192 && b1 == 168)
    } else {
        val b0 = bytes[0].toInt() and 0xff
        (b0 and 0xfe) == 0xfc // fc00::/7 IPv6 ULA
    }

    override fun equals(other: Any?): Boolean =
        other is ParsedIp && isV4 == other.isV4 && bytes.contentEquals(other.bytes)

    override fun hashCode(): Int = 31 * isV4.hashCode() + bytes.contentHashCode()
}

internal class LanSubnet(
    bytes: ByteArray,
    val prefixLength: Int,
    val isV4: Boolean,
) {
    // Compare routing prefixes, independent of host bits and privacy address rotation.
    private val bytes = ByteArray(bytes.size) { i ->
        val bits = (prefixLength - 8 * i).coerceIn(0, 8)
        (bytes[i].toInt() and (0xff shl (8 - bits))).toByte()
    }

    fun matches(ip: ParsedIp): Boolean {
        if (ip.isV4 != isV4 || ip.bytes.size != bytes.size) return false
        val maxBits = bytes.size * 8
        if (prefixLength <= 0 || prefixLength > maxBits) return false
        val fullBytes = prefixLength / 8
        for (i in 0 until fullBytes) {
            if (bytes[i] != ip.bytes[i]) return false
        }
        val remBits = prefixLength % 8
        if (remBits != 0) {
            val mask = (0xff shl (8 - remBits)) and 0xff
            if ((bytes[fullBytes].toInt() and mask) != (ip.bytes[fullBytes].toInt() and mask)) {
                return false
            }
        }
        return true
    }

    override fun equals(other: Any?): Boolean =
        other is LanSubnet &&
            isV4 == other.isV4 &&
            prefixLength == other.prefixLength &&
            bytes.contentEquals(other.bytes)

    override fun hashCode(): Int =
        31 * (31 * isV4.hashCode() + prefixLength) + bytes.contentHashCode()
}

internal data class TrackedNetwork(
    val id: Long,
    val transport: NetworkTransport,
    val validated: Boolean = false,
    val blocked: Boolean = false,
    val linkSignature: String = "",
    val hasCapabilities: Boolean = transport != NetworkTransport.OTHER,
    val hasIPv4: Boolean = true,
    val hasIPv6: Boolean = false,
    val lanSubnets: Set<LanSubnet> = emptySet(),
)

internal data class NetworkChangeDispatch(
    val kind: String,
    val networks: String,
    val resetConnections: Boolean,
)

/**
 * Pure-Kotlin state machine tracking active Android networks, emitting minimal
 * IVNP network-change transitions and selecting per-socket target networks for
 * concurrent Wi-Fi/Ethernet and cellular links.
 */
internal class NetworkTransitionTracker {
    private val tracked = LinkedHashMap<Long, TrackedNetwork>()

    /**
     * VPNs the INTERNET callback delivered. AOSP gives every VPN
     * NET_CAPABILITY_INTERNET, split tunnels included, so these only defer
     * socket binding: they say nothing of where the default route is.
     */
    private val internetVpns = LinkedHashSet<Long>()

    /**
     * VPNs the VPN callback tracks, by whether their LinkProperties carry a
     * default route (0.0.0.0/0 or ::/0); null until their routes are known.
     */
    private val vpnDefaultRoutes = LinkedHashMap<Long, Boolean?>()
    private var startupSettled = false

    private fun isVpnTracked(id: Long): Boolean =
        internetVpns.contains(id) || vpnDefaultRoutes.containsKey(id)

    private fun hasActiveVpn(): Boolean =
        internetVpns.isNotEmpty() || vpnDefaultRoutes.isNotEmpty()

    @Synchronized
    fun finishStartup() {
        startupSettled = true
    }

    /** A VPN the INTERNET callback delivered defers socket binding only. */
    private fun onInternetVpn(id: Long): List<NetworkChangeDispatch> {
        tracked.remove(id)
        internetVpns.add(id)
        return emptyList()
    }

    /**
     * A VPN arrived. Whether it takes the default route is not known until
     * its LinkProperties come, which Android delivers right after; it is
     * announced then. Meanwhile socket binding is deferred to it.
     */
    @Synchronized
    fun onVpnAvailable(id: Long): List<NetworkChangeDispatch> {
        tracked.remove(id)
        vpnDefaultRoutes.putIfAbsent(id, null)
        return emptyList()
    }

    /**
     * A VPN's routes changed. Only a default route moving onto or off the
     * tunnel (a full tunnel, or an exit node, coming or going) moves every
     * connection, and resets them; a split tunnel (such as Tailscale without
     * an exit node) leaves the physical networks' connections working and
     * only asks for a topology refresh.
     */
    @Synchronized
    fun onVpnLinkPropertiesChanged(id: Long, hasDefaultRoute: Boolean): List<NetworkChangeDispatch> {
        tracked.remove(id)
        val prev = vpnDefaultRoutes[id]
        vpnDefaultRoutes[id] = hasDefaultRoute
        if (prev == hasDefaultRoute) {
            return emptyList()
        }
        return vpnChange(resetConnections = prev == true || hasDefaultRoute)
    }

    /** A VPN left: connections reset only if the default route leaves with it. */
    @Synchronized
    fun onVpnLost(id: Long): List<NetworkChangeDispatch> {
        tracked.remove(id)
        // A VPN whose routes were never known was never announced.
        val hadDefaultRoute = vpnDefaultRoutes.remove(id) ?: return emptyList()
        return vpnChange(resetConnections = hadDefaultRoute)
    }

    private fun vpnChange(resetConnections: Boolean): List<NetworkChangeDispatch> {
        if (!startupSettled || tracked.values.none { it.isUsable() }) {
            return emptyList()
        }
        return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, "", resetConnections))
    }

    /** Whether a usable Wi-Fi or Ethernet network, where mDNS can work, is up. */
    @Synchronized
    fun hasUsableLan(): Boolean = hasUsableLanNetwork()

    @Synchronized
    fun onAvailable(network: TrackedNetwork): List<NetworkChangeDispatch> {
        if (network.transport == NetworkTransport.VPN) {
            return onInternetVpn(network.id)
        }
        if (isVpnTracked(network.id)) {
            return emptyList()
        }
        if (!network.hasCapabilities) {
            tracked.putIfAbsent(network.id, network)
            return emptyList()
        }
        return applyNetworkArrival(network)
    }

    @Synchronized
    fun onCapabilitiesChanged(
        id: Long,
        transport: NetworkTransport,
        validated: Boolean,
    ): List<NetworkChangeDispatch> {
        if (transport == NetworkTransport.VPN) {
            return onInternetVpn(id)
        }
        internetVpns.remove(id)
        if (vpnDefaultRoutes.containsKey(id)) {
            return emptyList()
        }
        val prev = tracked[id]
        if (prev == null || !prev.hasCapabilities) {
            val arrived = (prev ?: TrackedNetwork(id = id, transport = transport, validated = validated))
                .copy(transport = transport, validated = validated, hasCapabilities = true)
            return applyNetworkArrival(arrived)
        }
        if (prev.transport == transport && prev.validated == validated) {
            return emptyList()
        }
        val hadLan = hasUsableLanNetwork()
        val prevPreferred = preferredInternetNetwork()?.id
        tracked[id] = prev.copy(transport = transport, validated = validated)
        if (!startupSettled || prev.blocked) {
            return emptyList()
        }
        if (transport.isLanCapable() && !hadLan) {
            return if (validated || !hasOtherValidatedInternet(excludeId = id)) {
                listOf(NetworkChangeDispatch(KIND_UP, "", true))
            } else {
                listOf(NetworkChangeDispatch(KIND_UP, LAN_NETWORK, true))
            }
        }
        val nextPreferred = preferredInternetNetwork()?.id
        if (validated && !prev.validated) {
            if (nextPreferred == id) {
                // The network already preferred merely passing validation keeps
                // every socket where it is: only a switch onto it resets them.
                return listOf(NetworkChangeDispatch(KIND_UP, WAN_NETWORKS, resetConnections = prevPreferred != id))
            }
            if (nextPreferred != prevPreferred) {
                return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true))
            }
            return emptyList()
        }
        if (nextPreferred != prevPreferred) {
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true))
        }
        return emptyList()
    }

    @Synchronized
    fun onBlockedStatusChanged(id: Long, blocked: Boolean): List<NetworkChangeDispatch> {
        if (isVpnTracked(id)) return emptyList()
        val prev = tracked[id] ?: return emptyList()
        if (prev.blocked == blocked) return emptyList()
        val hadAnyUsable = tracked.values.any { it.isUsable() }
        val hadLan = hasUsableLanNetwork()
        val prevPreferred = preferredInternetNetwork()?.id
        tracked[id] = prev.copy(blocked = blocked)
        if (!startupSettled || !prev.hasCapabilities) {
            return emptyList()
        }
        val nextPreferred = preferredInternetNetwork()?.id
        if (!blocked && prev.blocked) {
            if (!hadAnyUsable) {
                return listOf(NetworkChangeDispatch(KIND_UP, "", true))
            }
            if (prev.transport.isLanCapable() && !hadLan) {
                return if (prev.validated || !hasOtherValidatedInternet(excludeId = id)) {
                    listOf(NetworkChangeDispatch(KIND_UP, "", true))
                } else {
                    listOf(NetworkChangeDispatch(KIND_UP, LAN_NETWORK, true))
                }
            }
            if (nextPreferred == id) {
                return listOf(NetworkChangeDispatch(KIND_UP, WAN_NETWORKS, true))
            }
            if (nextPreferred != prevPreferred) {
                return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true))
            }
            return emptyList()
        }
        if (tracked.values.none { it.isUsable() }) {
            return listOf(NetworkChangeDispatch(KIND_DOWN, "", true))
        }
        if (prev.transport.isLanCapable() && !hasUsableLanNetwork()) {
            return if (prevPreferred == id) {
                listOf(
                    NetworkChangeDispatch(KIND_DOWN, LAN_NETWORK, true),
                    NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true),
                )
            } else {
                listOf(NetworkChangeDispatch(KIND_DOWN, LAN_NETWORK, true))
            }
        }
        if (prevPreferred == id || nextPreferred != prevPreferred) {
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true))
        }
        return emptyList()
    }

    @Synchronized
    fun onLinkPropertiesChanged(
        id: Long,
        linkSignature: String,
        hasIPv4: Boolean? = null,
        hasIPv6: Boolean? = null,
        lanSubnets: Set<LanSubnet>? = null,
    ): List<NetworkChangeDispatch> {
        if (isVpnTracked(id)) return emptyList()
        val prev = tracked[id] ?: return emptyList()
        val nextSig = if (linkSignature.isNotEmpty()) linkSignature else prev.linkSignature
        val updated = prev.copy(
            linkSignature = nextSig,
            hasIPv4 = hasIPv4 ?: prev.hasIPv4,
            hasIPv6 = hasIPv6 ?: prev.hasIPv6,
            lanSubnets = lanSubnets ?: prev.lanSubnets,
        )
        tracked[id] = updated
        val sigChanged = linkSignature.isNotEmpty() && prev.linkSignature != linkSignature
        val reachabilityChanged = prev.hasIPv4 != updated.hasIPv4 ||
            prev.hasIPv6 != updated.hasIPv6 ||
            prev.lanSubnets != updated.lanSubnets
        if (prev.linkSignature.isEmpty() || (!sigChanged && !reachabilityChanged)) {
            return emptyList()
        }
        if (!startupSettled || !prev.isUsable()) {
            return emptyList()
        }
        val lanChanged = prev.transport.isLanCapable() && (sigChanged || prev.lanSubnets != updated.lanSubnets)
        if (id == preferredInternetNetwork()?.id) {
            val scope = if (lanChanged) "" else WAN_NETWORKS
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, scope, true))
        }
        if (lanChanged) {
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, LAN_NETWORK, true))
        }
        if (prev.transport == NetworkTransport.CELLULAR && prev.validated && reachabilityChanged) {
            val v4Fallback = prev.hasIPv4 != updated.hasIPv4 && preferredLanNetwork { it.hasIPv4 }?.validated != true
            val v6Fallback = prev.hasIPv6 != updated.hasIPv6 && preferredLanNetwork { it.hasIPv6 }?.validated != true
            if (v4Fallback || v6Fallback) {
                return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true))
            }
        }
        return emptyList()
    }

    @Synchronized
    fun onLost(id: Long): List<NetworkChangeDispatch> {
        if (isVpnTracked(id)) {
            // The VPN callback alone says when a VPN, and its routes, leave.
            tracked.remove(id)
            internetVpns.remove(id)
            return emptyList()
        }
        val prevPreferred = preferredInternetNetwork()?.id
        val removed = tracked.remove(id) ?: return emptyList()
        if (!startupSettled || !removed.isUsable()) {
            return emptyList()
        }
        if (tracked.values.none { it.isUsable() }) {
            return listOf(NetworkChangeDispatch(KIND_DOWN, "", true))
        }
        if (removed.transport.isLanCapable() && !hasUsableLanNetwork()) {
            return if (prevPreferred == id) {
                listOf(
                    NetworkChangeDispatch(KIND_DOWN, LAN_NETWORK, true),
                    NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true),
                )
            } else {
                listOf(NetworkChangeDispatch(KIND_DOWN, LAN_NETWORK, true))
            }
        }
        if (prevPreferred == id) {
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true))
        }
        return emptyList()
    }

    /**
     * Picks a specific OS network handle to bind a newly created socket to, or
     * returns null to defer to Android's system default routing.
     *
     * When a VPN is active, binding is skipped so Android VPN policies remain
     * intact. When LAN and cellular links are concurrently active, RFC1918 and
     * IPv6 ULA targets stay pinned to the matching LAN subnet/interface while
     * public WAN IPv4/IPv6 targets are evaluated per address family: a family
     * supported by validated LAN binds to LAN, and otherwise (when LAN lacks
     * that family or loses validation) binds to validated cellular supporting
     * that family.
     */
    @Synchronized
    fun selectNetworkForAddress(address: String?): Long? {
        if (hasActiveVpn()) {
            return null
        }
        val host = extractHost(address) ?: return null
        val ip = parseIp(host) ?: return null
        if (ip.isSkipBinding()) {
            return null
        }
        val supportsFamily: (TrackedNetwork) -> Boolean = { n ->
            if (ip.isV4) n.hasIPv4 else n.hasIPv6
        }
        if (ip.isPrivateLan()) {
            val subnetMatch = tracked.values
                .filter {
                    it.isUsable() &&
                        it.transport.isLanCapable() &&
                        it.lanSubnets.any { subnet -> subnet.matches(ip) }
                }
                .maxWithOrNull(
                    compareBy<TrackedNetwork>(
                        { it.lanSubnets.filter { s -> s.matches(ip) }.maxOf { s -> s.prefixLength } },
                        { it.validated },
                        { it.transport == NetworkTransport.ETHERNET },
                        { it.id },
                    )
                )
            if (subnetMatch != null) {
                return subnetMatch.id
            }
            return preferredLanNetwork { n ->
                supportsFamily(n) || n.lanSubnets.any { s -> s.isV4 == ip.isV4 }
            }?.id
        }
        val lan = preferredLanNetwork(supportsFamily)
        val cell = preferredCellularNetwork(supportsFamily)
        if (lan != null && cell != null) {
            return when {
                lan.validated -> lan.id
                cell.validated -> cell.id
                else -> lan.id
            }
        }
        if (hasUsableLanNetwork() && hasUsableCellularNetwork()) {
            if (lan != null) {
                return if (lan.validated || !hasValidatedCellularNetwork()) lan.id else null
            }
            if (cell != null) {
                return if (cell.validated) cell.id else null
            }
        }
        return null
    }

    @Synchronized
    fun clear() {
        tracked.clear()
        internetVpns.clear()
        vpnDefaultRoutes.clear()
        startupSettled = false
    }

    private fun applyNetworkArrival(network: TrackedNetwork): List<NetworkChangeDispatch> {
        val hadAnyUsable = tracked.values.any { it.isUsable() }
        val hadLan = hasUsableLanNetwork()
        val prevPreferred = preferredInternetNetwork()?.id

        tracked[network.id] = network
        if (!startupSettled || network.blocked) {
            return emptyList()
        }
        if (!hadAnyUsable) {
            return listOf(NetworkChangeDispatch(KIND_UP, "", true))
        }
        if (network.transport.isLanCapable() && !hadLan) {
            return if (network.validated || !hasOtherValidatedInternet(excludeId = network.id)) {
                listOf(NetworkChangeDispatch(KIND_UP, "", true))
            } else {
                listOf(NetworkChangeDispatch(KIND_UP, LAN_NETWORK, true))
            }
        }
        val nextPreferred = preferredInternetNetwork()?.id
        if (nextPreferred != prevPreferred) {
            return listOf(NetworkChangeDispatch(KIND_TOPOLOGY, WAN_NETWORKS, true))
        }
        return emptyList()
    }

    private fun TrackedNetwork.isUsable(): Boolean = hasCapabilities && !blocked

    private fun hasUsableLanNetwork(): Boolean =
        tracked.values.any { it.isUsable() && it.transport.isLanCapable() }

    private fun hasUsableCellularNetwork(): Boolean =
        tracked.values.any { it.isUsable() && it.transport == NetworkTransport.CELLULAR }

    private fun hasValidatedCellularNetwork(): Boolean =
        tracked.values.any { it.isUsable() && it.transport == NetworkTransport.CELLULAR && it.validated }

    private fun hasOtherValidatedInternet(excludeId: Long): Boolean =
        tracked.values.any { it.isUsable() && it.id != excludeId && it.validated }

    private fun preferredLanNetwork(filter: (TrackedNetwork) -> Boolean): TrackedNetwork? =
        tracked.values
            .filter { it.isUsable() && it.transport.isLanCapable() && filter(it) }
            .maxWithOrNull(compareBy<TrackedNetwork>({ it.validated }, { it.transport == NetworkTransport.ETHERNET }, { it.id }))

    private fun preferredCellularNetwork(filter: (TrackedNetwork) -> Boolean): TrackedNetwork? =
        tracked.values
            .filter { it.isUsable() && it.transport == NetworkTransport.CELLULAR && filter(it) }
            .maxWithOrNull(compareBy<TrackedNetwork>({ it.validated }, { it.id }))

    private fun preferredInternetNetwork(): TrackedNetwork? =
        tracked.values
            .filter { it.isUsable() }
            .maxWithOrNull(
                compareBy<TrackedNetwork>(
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
        // Expanded by mobiled against the host's configured overlays, including private meshes.
        internal const val WAN_NETWORKS = "@wan"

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

        internal fun parseIp(host: String): ParsedIp? {
            val clean = host.substringBefore('%')
            if (clean.isEmpty()) return null
            return if (clean.contains(':')) {
                parseIPv6(clean)
            } else {
                parseIPv4(clean)?.let { ParsedIp(isV4 = true, bytes = it) }
            }
        }

        private fun parseIPv4(host: String): ByteArray? {
            val parts = host.split('.')
            if (parts.size != 4) return null
            val out = ByteArray(4)
            for (i in 0 until 4) {
                val p = parts[i]
                if (p.isEmpty() || p.length > 3 || !p.all { it in '0'..'9' }) return null
                val v = p.toIntOrNull() ?: return null
                if (v !in 0..255) return null
                out[i] = v.toByte()
            }
            return out
        }

        private fun parseIPv6(host: String): ParsedIp? {
            val doubleColon = host.indexOf("::")
            if (doubleColon >= 0 && host.indexOf("::", doubleColon + 2) >= 0) {
                return null // at most one :: compression allowed
            }
            val leftPart = if (doubleColon >= 0) host.substring(0, doubleColon) else host
            val rightPart = if (doubleColon >= 0) host.substring(doubleColon + 2) else ""

            val leftGroups = parseIPv6Half(leftPart, allowTrailingV4 = doubleColon < 0) ?: return null
            val rightGroups = parseIPv6Half(rightPart, allowTrailingV4 = doubleColon >= 0) ?: return null

            val total = leftGroups.size + rightGroups.size
            if (doubleColon < 0) {
                if (total != 8) return null
            } else {
                if (total > 7) return null
            }
            val full = IntArray(8)
            for (i in leftGroups.indices) {
                full[i] = leftGroups[i]
            }
            val rightStart = 8 - rightGroups.size
            for (i in rightGroups.indices) {
                full[rightStart + i] = rightGroups[i]
            }
            val bytes = ByteArray(16)
            for (i in 0 until 8) {
                bytes[i * 2] = ((full[i] ushr 8) and 0xff).toByte()
                bytes[i * 2 + 1] = (full[i] and 0xff).toByte()
            }
            // Unmap IPv4-mapped IPv6 (::ffff:0:0/96) to canonical IPv4.
            val isV4Mapped = (0 until 10).all { bytes[it].toInt() == 0 } &&
                (bytes[10].toInt() and 0xff) == 0xff &&
                (bytes[11].toInt() and 0xff) == 0xff
            if (isV4Mapped) {
                return ParsedIp(isV4 = true, bytes = bytes.copyOfRange(12, 16))
            }
            return ParsedIp(isV4 = false, bytes = bytes)
        }

        private fun parseIPv6Half(part: String, allowTrailingV4: Boolean): List<Int>? {
            if (part.isEmpty()) return emptyList()
            val tokens = part.split(':')
            val out = ArrayList<Int>(tokens.size + 1)
            for (i in tokens.indices) {
                val tok = tokens[i]
                if (tok.isEmpty()) return null
                if (tok.contains('.')) {
                    if (!allowTrailingV4 || i != tokens.lastIndex) return null
                    val v4 = parseIPv4(tok) ?: return null
                    out.add(((v4[0].toInt() and 0xff) shl 8) or (v4[1].toInt() and 0xff))
                    out.add(((v4[2].toInt() and 0xff) shl 8) or (v4[3].toInt() and 0xff))
                    continue
                }
                if (tok.length > 4) return null
                val group = tok.toIntOrNull(16) ?: return null
                if (group !in 0..0xffff) return null
                out.add(group)
            }
            return out
        }

        internal fun formatIPv6Prefix64(bytes: ByteArray): String {
            require(bytes.size == 16)
            return buildString(19) {
                for (i in 0 until 4) {
                    if (i > 0) append(':')
                    val g = ((bytes[i * 2].toInt() and 0xff) shl 8) or (bytes[i * 2 + 1].toInt() and 0xff)
                    append(g.toString(16))
                }
                append("::/64")
            }
        }
    }
}

/**
 * Delivers tracker transitions to Go sequentially in FIFO order off Android's
 * ConnectivityManager callback thread so Go's single debouncer coalesces bursts
 * without adding a redundant second debounce delay.
 */
internal class NetworkEventForwarder(
    scope: CoroutineScope,
    private val send: (NetworkChangeDispatch) -> Unit,
) {
    private val channel = Channel<NetworkChangeDispatch>(Channel.UNLIMITED)
    private val job: Job = scope.launch(Dispatchers.IO) {
        for (event in channel) {
            send(event)
        }
    }

    fun submit(events: List<NetworkChangeDispatch>) {
        for (ev in events) {
            channel.trySend(ev)
        }
    }

    fun close() {
        channel.close()
        job.cancel()
    }
}

internal data class LinkMetadata(
    val signature: String,
    val hasIPv4: Boolean,
    val hasIPv6: Boolean,
    val lanSubnets: Set<LanSubnet>,
)

/**
 * Bridges Android's [ConnectivityManager.NetworkCallback] and multi-NIC
 * [Network.bindSocket] into the embedded Go IVNP daemon.
 */
internal class AndroidNetworkMonitor(
    context: Context,
    private val scope: CoroutineScope,
) {
    private val appContext = context.applicationContext
    private val cm = appContext.getSystemService(ConnectivityManager::class.java)
    private val tracker = NetworkTransitionTracker()
    private val networks = ConcurrentHashMap<Long, Network>()
    @Volatile
    private var forwarder: NetworkEventForwarder? = null
    private var startupJob: Job? = null

    @Volatile
    private var registered = false

    @Volatile
    private var vpnRegistered = false

    private val _hasUsableLan = MutableStateFlow(false)

    /**
     * Whether a usable Wi-Fi or Ethernet network is up, where multicast, and so
     * mDNS discovery, can reach other computers.
     */
    val hasUsableLan: StateFlow<Boolean> = _hasUsableLan.asStateFlow()

    /** Hands the tracker's transitions to Go and republishes LAN usability. */
    private fun dispatch(events: List<NetworkChangeDispatch>) {
        _hasUsableLan.value = tracker.hasUsableLan()
        forwarder?.submit(events)
    }

    val socketBinder: SocketBinder = object : SocketBinder {
        override fun bindSocket(fd: Int, network: String?, address: String?) {
            if (!registered) return
            val targetId = tracker.selectNetworkForAddress(address) ?: return
            val target = networks[targetId] ?: return
            // Defense-in-depth check only when a specific target NIC was chosen:
            // never bypass an active VPN even if callbacks race.
            val activeCaps = try {
                cm?.getNetworkCapabilities(cm.activeNetwork)
            } catch (_: Exception) {
                null
            }
            if (activeCaps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true) {
                return
            }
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
            if (!registered) return
            val id = network.networkHandle
            networks[id] = network
            // Follow Android 11+ callback guidance: avoid synchronous getNetworkCapabilities /
            // getLinkProperties inside onAvailable; Android delivers onCapabilitiesChanged
            // and onLinkPropertiesChanged immediately after onAvailable.
            val placeholder = TrackedNetwork(
                id = id,
                transport = NetworkTransport.OTHER,
                hasCapabilities = false,
            )
            dispatch(tracker.onAvailable(placeholder))
        }

        override fun onCapabilitiesChanged(network: Network, networkCapabilities: NetworkCapabilities) {
            if (!registered) return
            val id = network.networkHandle
            val transport = classifyTransport(networkCapabilities)
            // Every VPN carries NET_CAPABILITY_INTERNET, split tunnels too: a
            // VPN delivered here only defers socket binding, and vpnCallback
            // tells full from split tunnels by their default route.
            if (transport == NetworkTransport.VPN) {
                networks.remove(id)
            } else {
                networks[id] = network
            }
            dispatch(
                tracker.onCapabilitiesChanged(
                    id = id,
                    transport = transport,
                    validated = networkCapabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED),
                )
            )
        }

        override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
            if (!registered) return
            val id = network.networkHandle
            if (!networks.containsKey(id)) return
            val meta = extractLinkMetadata(linkProperties)
            dispatch(
                tracker.onLinkPropertiesChanged(
                    id = id,
                    linkSignature = meta.signature,
                    hasIPv4 = meta.hasIPv4,
                    hasIPv6 = meta.hasIPv6,
                    lanSubnets = meta.lanSubnets,
                )
            )
        }

        override fun onBlockedStatusChanged(network: Network, blocked: Boolean) {
            if (!registered) return
            val id = network.networkHandle
            if (!networks.containsKey(id)) return
            dispatch(tracker.onBlockedStatusChanged(id, blocked))
        }

        override fun onLost(network: Network) {
            if (!registered) return
            val id = network.networkHandle
            networks.remove(id)
            dispatch(tracker.onLost(id))
        }
    }

    // Tracks every VPN and tells a full tunnel (or an exit node) from a split
    // tunnel (such as Tailscale without one) by whether its routes include a
    // default route. NET_CAPABILITY_INTERNET cannot tell them apart: AOSP's
    // VpnService gives it to every VPN.
    private val vpnCallback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            if (!registered) return
            val id = network.networkHandle
            networks.remove(id)
            dispatch(tracker.onVpnAvailable(id))
        }

        override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
            if (!registered) return
            val id = network.networkHandle
            networks.remove(id)
            dispatch(tracker.onVpnLinkPropertiesChanged(id, linkProperties.routes.any { it.isDefaultRoute }))
        }

        override fun onLost(network: Network) {
            if (!registered) return
            val id = network.networkHandle
            networks.remove(id)
            dispatch(tracker.onVpnLost(id))
        }
    }

    fun start() {
        if (registered) return
        val manager = cm ?: return
        networks.clear()
        tracker.clear()
        _hasUsableLan.value = false
        val fwd = NetworkEventForwarder(scope) { ev ->
            try {
                Mobile.notifyNetworkChange(ev.kind, ev.networks, ev.resetConnections)
            } catch (e: Exception) {
                Log.d(TAG, "notifyNetworkChange(${ev.kind}, ${ev.networks}) failed: ${e.message}")
            }
        }
        forwarder = fwd
        // Explicitly remove default NET_CAPABILITY_NOT_VPN so full-tunnel VPNs are
        // delivered and socketBinder never bypasses an active VPN tunnel.
        val req = NetworkRequest.Builder()
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()
        val vpnReq = NetworkRequest.Builder()
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .addTransportType(NetworkCapabilities.TRANSPORT_VPN)
            .build()
        try {
            registered = true
            manager.registerNetworkCallback(req, callback)
            try {
                manager.registerNetworkCallback(vpnReq, vpnCallback)
                vpnRegistered = true
            } catch (e: Exception) {
                Log.d(TAG, "registerNetworkCallback(VPN) skipped: ${e.message}")
            }
            startupJob = scope.launch {
                delay(STARTUP_SETTLE_MS)
                tracker.finishStartup()
            }
        } catch (e: Exception) {
            registered = false
            fwd.close()
            forwarder = null
            Log.w(TAG, "registerNetworkCallback failed: ${e.message}")
        }
    }

    fun stop() {
        val wasRegistered = registered
        val wasVpnRegistered = vpnRegistered
        registered = false
        vpnRegistered = false
        startupJob?.cancel()
        startupJob = null
        if (wasVpnRegistered) {
            try {
                cm?.unregisterNetworkCallback(vpnCallback)
            } catch (_: Exception) {
            }
        }
        if (wasRegistered) {
            try {
                cm?.unregisterNetworkCallback(callback)
            } catch (_: Exception) {
            }
        }
        forwarder?.close()
        forwarder = null
        networks.clear()
        tracker.clear()
        _hasUsableLan.value = false
    }

    companion object {
        private const val TAG = "MakoNetMonitor"
        internal const val STARTUP_SETTLE_MS = 400L

        private fun classifyTransport(caps: NetworkCapabilities?): NetworkTransport = when {
            caps == null -> NetworkTransport.OTHER
            caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) -> NetworkTransport.VPN
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> NetworkTransport.ETHERNET
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> NetworkTransport.WIFI
            caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> NetworkTransport.CELLULAR
            else -> NetworkTransport.OTHER
        }

        private fun extractLinkMetadata(lp: LinkProperties): LinkMetadata {
            val iface = lp.interfaceName.orEmpty()
            val sigParts = LinkedHashSet<String>()
            val lanSubnets = mutableSetOf<LanSubnet>()
            var hasIPv4 = false
            var hasIPv6 = false

            for (la in lp.linkAddresses) {
                val addr = la.address ?: continue
                if (addr.isLoopbackAddress || addr.isLinkLocalAddress || addr.isAnyLocalAddress || addr.isMulticastAddress) {
                    continue
                }
                when (addr) {
                    is Inet4Address -> {
                        hasIPv4 = true
                        val host = addr.hostAddress ?: continue
                        sigParts.add("4:$host/${la.prefixLength}")
                        val parsed = ParsedIp(isV4 = true, bytes = addr.address)
                        if (parsed.isPrivateLan()) {
                            lanSubnets.add(LanSubnet(addr.address, la.prefixLength, isV4 = true))
                        }
                    }
                    is Inet6Address -> {
                        val raw = addr.address
                        if (raw.size == 16) {
                            // Hash the /64 prefix rather than full 128-bit address so RFC 4941
                            // privacy IID rotations do not trigger spurious connection resets.
                            sigParts.add("6:${NetworkTransitionTracker.formatIPv6Prefix64(raw)}")
                            val parsed = ParsedIp(isV4 = false, bytes = raw)
                            if (parsed.isPrivateLan()) {
                                // ULA (fc00::/7) provides local LAN reachability only; do not
                                // mark the link as having public WAN IPv6 unless a global
                                // unicast address or IPv6 default route (::/0) is present.
                                lanSubnets.add(LanSubnet(raw, la.prefixLength, isV4 = false))
                            } else {
                                hasIPv6 = true
                            }
                        }
                    }
                }
            }
            // Check routes and NAT64/CLAT prefix so IPv4 reachability over IPv6-only
            // cellular links (464XLAT) is accurately reflected via public SDK APIs.
            for (route in lp.routes) {
                when (route.destination.address) {
                    is Inet4Address -> if (route.isDefaultRoute) hasIPv4 = true
                    is Inet6Address -> if (route.isDefaultRoute) hasIPv6 = true
                }
            }
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R && lp.nat64Prefix != null) {
                hasIPv4 = true
            }
            val sortedSig = sigParts.sorted()
            val signature = if (iface.isEmpty() && sortedSig.isEmpty()) "" else "$iface|${sortedSig.joinToString(",")}"
            return LinkMetadata(
                signature = signature,
                hasIPv4 = hasIPv4,
                hasIPv6 = hasIPv6,
                lanSubnets = lanSubnets,
            )
        }
    }
}
