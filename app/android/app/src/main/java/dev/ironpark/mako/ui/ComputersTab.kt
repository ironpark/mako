package dev.ironpark.mako.ui

import android.content.ClipData
import android.content.Intent
import android.widget.Toast
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.wrapContentHeight
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.outlined.Add
import androidx.compose.material.icons.outlined.Analytics
import androidx.compose.material.icons.outlined.Close
import androidx.compose.material.icons.outlined.ContentCopy
import androidx.compose.material.icons.outlined.Dashboard
import androidx.compose.material.icons.outlined.Link
import androidx.compose.material.icons.outlined.MoreHoriz
import androidx.compose.material.icons.outlined.QrCodeScanner
import androidx.compose.material.icons.outlined.Refresh
import androidx.compose.material.icons.outlined.Schedule
import androidx.compose.material.icons.outlined.Share
import androidx.compose.material.icons.outlined.Smartphone
import androidx.compose.material3.Button
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.PathEffect
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.ClipEntry
import androidx.compose.ui.platform.LocalClipboard
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.DpOffset
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.v2.Node
import kotlin.math.min
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

/**
 * ComputersTab is the computers this phone reaches and the way to each, drawn
 * and then listed: directly, or through another that lets it further; those
 * it has yet to be let in by; and this phone's own place among them.
 */
@Composable
internal fun ComputersTab(mesh: Mesh, o: Overview, list: LazyListState, actions: RootActions) {
    val self by mesh.self.collectAsState()
    val access by mesh.access.collectAsState()
    val peers by mesh.peers.collectAsState()
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    val resources = LocalResources.current
    val clipboard = LocalClipboard.current
    var adding by remember { mutableStateOf(false) }
    var naming by remember { mutableStateOf(false) }
    var asked by remember { mutableStateOf(setOf<String>()) }
    var advanced by rememberSaveable { mutableStateOf(false) }
    var opened by rememberSaveable { mutableStateOf("") }
    val act = actor()
    // Those that let this device in, or did and cannot be reached, or are reached through one that does; and those found that have yet to.
    val (mine, found) = o.nodes.partition { it.trustsUs || it.relayed() || (it.linkDown() && it.hops == 0) }
    val ways = remember(mine) { routes(mine) }
    fun ask(n: Node) = act {
        mesh.askToJoin(n.id, resources.getString(R.string.ask_note, Mesh.deviceName()))
        asked = asked + n.id
    }

    LazyColumn(Modifier.fillMaxSize(), list, contentPadding = PaddingValues(bottom = MakoSpace.UnderBar)) {
        if (mine.size in 1..MAP_NODES) item(key = "map") { RouteMap(ways, Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 4.dp)) { opened = it } }
        if (mine.isNotEmpty()) {
            item(key = "mine") { ListHeading(stringResource(R.string.my_computers), mine.size) }
            for (w in ways) {
                item(key = w.node.id) { NodeRow(mesh, o, w.node, asked = w.node.id in asked, onOpen = { opened = w.node.id }) }
                items(w.beyond, key = { it.node.id }) { far -> NodeRow(mesh, o, far.node, asked = far.node.id in asked, inset = true, onOpen = { opened = far.node.id }) }
            }
        }
        item(key = "connect") { ListHeading(stringResource(R.string.connect_new)) }
        item(key = "scan") { ActionRow(Icons.Outlined.QrCodeScanner, stringResource(R.string.scan_qr), stringResource(R.string.scan_qr_where), opens = true, onClick = actions.scan) }
        items(found, key = { it.id }) { n -> NodeRow(mesh, o, n, asked = n.id in asked, onAsk = { ask(n) }, onOpen = { opened = n.id }) }
        if (found.isEmpty()) item(key = "nofound") {
            Text(
                stringResource(if (mine.isEmpty()) R.string.no_computers else R.string.no_more_computers), style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.padding(start = MakoSpace.Gutter + MakoSpace.Lead + MakoSpace.RowGap, end = MakoSpace.Gutter, top = 4.dp, bottom = 4.dp),
            )
        }
        item(key = "self") { ListHeading(stringResource(R.string.this_device)) }
        item(key = "name") { ActionRow(Icons.Outlined.Smartphone, self?.name.orEmpty(), stringResource(R.string.device_name_note)) { naming = true } }
        // What pairing by code never needs: the key to copy to a computer by hand, and addresses mDNS does not find.
        item(key = "advanced") { FoldHeading(stringResource(R.string.advanced_mesh), 0, advanced) { advanced = !advanced } }
        if (advanced) item(key = "keys") {
            Column {
            val key = access?.key
            if (key != null && key.line.isNotEmpty()) {
                Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 6.dp, top = 12.dp, bottom = 10.dp), verticalAlignment = Alignment.CenterVertically) {
                    Column(Modifier.weight(1f)) {
                        Text(stringResource(R.string.device_key), style = MaterialTheme.typography.titleSmall)
                        Text(
                            key.fingerprint, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 2.dp),
                        )
                    }
                    IconButton(onClick = {
                        scope.launch {
                            clipboard.setClipEntry(ClipEntry(ClipData.newPlainText("mako", key.line)))
                            Toast.makeText(context, R.string.key_copied, Toast.LENGTH_SHORT).show()
                        }
                    }) { Icon(Icons.Outlined.ContentCopy, stringResource(R.string.copy), Modifier.size(20.dp)) }
                    IconButton(onClick = {
                        val send = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, key.line)
                        context.startActivity(Intent.createChooser(send, null))
                    }) { Icon(Icons.Outlined.Share, stringResource(R.string.share), Modifier.size(20.dp)) }
                }
                HorizontalDivider(Modifier.padding(start = MakoSpace.Gutter), color = MakoColors.hairline)
            }
            Text(stringResource(R.string.addresses), style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(start = MakoSpace.Gutter, end = 16.dp, top = 12.dp))
            Text(
                stringResource(R.string.addresses_note), style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.padding(start = MakoSpace.Gutter, end = 16.dp, top = 2.dp, bottom = 4.dp),
            )
            for (p in peers) Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 6.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(p, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall, modifier = Modifier.weight(1f))
                IconButton(onClick = { act { mesh.removePeer(p) } }) {
                    Icon(Icons.Outlined.Close, stringResource(R.string.remove), Modifier.size(18.dp))
                }
            }
                AddAddressButton { adding = true }
            }
        }
    }

    val node = o.nodes.firstOrNull { it.id == opened }
    if (node != null) NodeSheet(mesh, o, node, asked = node.id in asked, actions, onAsk = { ask(node) }) { opened = "" }
    if (adding) {
        TextDialog(
            title = stringResource(R.string.add_address),
            initial = "",
            hint = stringResource(R.string.address_hint),
            action = stringResource(R.string.add),
            onDismiss = { adding = false },
            onDone = {
                adding = false
                act { mesh.addPeer(it) }
            },
        )
    }
    if (naming) {
        TextDialog(
            title = stringResource(R.string.rename),
            initial = self?.name.orEmpty(),
            onDismiss = { naming = false },
            onDone = {
                naming = false
                act { mesh.rename(it) }
            },
        )
    }
}

/** The most computers drawn as a map; more are listed alone, where a map would be a knot. */
private const val MAP_NODES = 8

private val MapRow = 58.dp
private val MapStop = 36.dp

/**
 * RouteMap is the way from this phone to each computer, from left to right:
 * a line to each it is linked to, on from there to those reached through it,
 * dotted where there is none now. A line through computers the node does not
 * name says how many.
 */
@Composable
private fun RouteMap(ways: List<Route>, modifier: Modifier = Modifier, onOpen: (String) -> Unit) {
    val rows = ways.sumOf { it.beyond.size.coerceAtLeast(1) }
    val lit = MakoColors.statusFill(StatusColors.Good)
    val dim = MaterialTheme.colorScheme.outline
    val relays = ways.any { it.beyond.isNotEmpty() }
    val described = stringResource(R.string.route_map)
    BoxWithConstraints(modifier.fillMaxWidth().height(MapRow * rows).semantics { contentDescription = described }) {
        val near = if (relays) maxWidth * 0.36f else maxWidth * 0.5f
        val far = maxWidth * 0.72f
        val middle = MapRow * rows / 2
        val lines = mutableListOf<Triple<DpOffset, DpOffset, Boolean>>()
        val stops = mutableListOf<Triple<DpOffset, Route, Boolean>>()
        val counts = mutableListOf<Pair<DpOffset, Int>>()
        var row = 0
        val phone = DpOffset(0.dp, middle)
        for (w in ways) {
            val span = w.beyond.size.coerceAtLeast(1)
            val at = DpOffset(near, MapRow * row + MapRow * span / 2)
            val up = w.node.hasSessionRoute()
            lines += Triple(DpOffset(phone.x + MapStop, phone.y), at, up)
            if (w.skipped > 0) counts += DpOffset((phone.x + MapStop + at.x) / 2, (phone.y + at.y) / 2) to w.skipped
            stops += Triple(at, w, up)
            w.beyond.forEachIndexed { i, b ->
                val end = DpOffset(far, MapRow * (row + i) + MapRow / 2)
                lines += Triple(DpOffset(at.x + MapStop, at.y), end, b.node.hasSessionRoute())
                if (b.skipped > 0) counts += DpOffset((at.x + MapStop + end.x) / 2, (at.y + end.y) / 2) to b.skipped
                stops += Triple(end, b, b.node.hasSessionRoute())
            }
            row += span
        }
        Canvas(Modifier.matchParentSize()) {
            for ((from, to, up) in lines) {
                val a = Offset(from.x.toPx(), from.y.toPx())
                val b = Offset(to.x.toPx(), to.y.toPx())
                val bend = (b.x - a.x) * 0.5f
                val path = Path().apply {
                    moveTo(a.x, a.y)
                    cubicTo(a.x + bend, a.y, b.x - bend, b.y, b.x, b.y)
                }
                drawPath(
                    path, if (up) lit else dim,
                    style = Stroke(2.dp.toPx(), cap = StrokeCap.Round, pathEffect = if (up) null else PathEffect.dashPathEffect(floatArrayOf(4.dp.toPx(), 5.dp.toPx()))),
                )
            }
        }
        @Composable
        fun disc(at: DpOffset, icon: ImageVector, ink: Color, ground: Color, modifier: Modifier = Modifier) = Box(
            Modifier.offset(at.x, at.y - MapStop / 2).size(MapStop).clip(CircleShape).background(ground).then(modifier), contentAlignment = Alignment.Center,
        ) { Icon(icon, null, Modifier.size(19.dp), tint = ink) }
        disc(phone, Icons.Outlined.Smartphone, MaterialTheme.colorScheme.onPrimary, MaterialTheme.colorScheme.primary)
        for ((at, way, up) in stops) {
            disc(
                at, osIcon(way.node.os), if (up) MaterialTheme.colorScheme.onSurface else MakoColors.faint, MaterialTheme.colorScheme.surfaceContainerHigh,
                Modifier.clearAndSetSemantics {}.clickable { onOpen(way.node.id) },
            )
            val room = (if (way.beyond.isEmpty()) maxWidth - at.x else far - at.x) - MapStop - 8.dp
            // Beside it, or under it where the line goes on.
            if (way.beyond.isEmpty()) Text(
                way.node.name, style = MaterialTheme.typography.labelMedium, maxLines = 2, overflow = TextOverflow.Ellipsis,
                color = if (up) MaterialTheme.colorScheme.onSurface else MakoColors.faint,
                modifier = Modifier.offset(at.x + MapStop + 7.dp, at.y - 17.dp).width(room).height(34.dp).wrapContentHeight().clearAndSetSemantics {},
            ) else Text(
                way.node.name, style = MaterialTheme.typography.labelSmall, maxLines = 1, overflow = TextOverflow.Ellipsis,
                textAlign = TextAlign.Center, modifier = Modifier.offset(at.x - 22.dp, at.y + MapStop / 2 + 1.dp).width(MapStop + 44.dp).clearAndSetSemantics {},
            )
        }
        for ((at, n) in counts) Text(
            "+$n", style = MaterialTheme.typography.labelSmall.tabular(), color = MaterialTheme.colorScheme.onSurfaceVariant, textAlign = TextAlign.Center,
            modifier = Modifier.offset(at.x - 14.dp, at.y - 10.dp).width(28.dp).clip(CircleShape)
                .background(MaterialTheme.colorScheme.surfaceContainerHighest).padding(vertical = 2.dp).clearAndSetSemantics {},
        )
    }
}

/** NodeRow is a computer in the list: its name, how it is reached or why it is not, and what it is at. */
@Composable
private fun NodeRow(
    mesh: Mesh, o: Overview, n: Node, asked: Boolean, inset: Boolean = false, onAsk: (() -> Unit)? = null, onOpen: () -> Unit,
) {
    val act = actor()
    val up = n.hasSessionRoute()
    val here = remember(o.sessions, n.id) { o.sessions.filter { it.nodeId == n.id } }
    val needs = here.count { it.needsYou() }
    val working = here.count { it.working() && !it.needsYou() }
    Row(
        Modifier.fillMaxWidth().clickable(role = Role.Button, onClick = onOpen).heightIn(min = 54.dp)
            .padding(start = if (inset) MakoSpace.Gutter + 22.dp else MakoSpace.Gutter, end = 10.dp, top = 8.dp, bottom = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Box(Modifier.size(MakoSpace.Lead).background(MaterialTheme.colorScheme.surfaceContainerHigh, CircleShape), contentAlignment = Alignment.Center) {
            Icon(osIcon(n.os), null, Modifier.size(19.dp), tint = if (up) MaterialTheme.colorScheme.onSurface else MakoColors.faint)
        }
        Spacer(Modifier.width(MakoSpace.RowGap))
        Column(Modifier.weight(1f)) {
            Text(n.name, style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
            val (text, tone) = reachText(mesh, n, asked)
            Text(text, style = MaterialTheme.typography.bodySmall, color = MakoColors.statusInk(tone), maxLines = 2, overflow = TextOverflow.Ellipsis)
            if (needs > 0 || working > 0) Text(
                dotted(
                    if (needs > 0) pluralStringResource(R.plurals.n_need_you, needs, needs) else null,
                    if (working > 0) pluralStringResource(R.plurals.n_working, working, working) else null,
                ),
                style = MaterialTheme.typography.labelSmall.tabular(), fontWeight = FontWeight.Normal, color = MakoColors.faint, maxLines = 1,
            )
        }
        Spacer(Modifier.width(8.dp))
        when {
            onAsk != null && !asked && !n.linkDown() -> FilledTonalButton(onClick = onAsk, contentPadding = SmallButton) { Text(stringResource(R.string.ask_to_join)) }
            !up && n.linkDown() -> TextButton(onClick = { act { mesh.relink(n.id) } }, enabled = n.link != Mesh.LINK_LINKING) { Text(stringResource(R.string.reconnect)) }
        }
    }
}

/** How this phone stands with a computer, in words and their colour. */
@Composable
private fun reachText(mesh: Mesh, n: Node, asked: Boolean): Pair<String, Color> = when {
    asked -> stringResource(R.string.asked, n.name) to StatusColors.Needs
    n.relayed() -> {
        val way = if (n.hops > 2) pluralStringResource(R.plurals.via_and_more, n.hops - 2, mesh.nodeName(n.via), n.hops - 2) else stringResource(R.string.via_node, mesh.nodeName(n.via))
        (if (n.linkDown()) dotted(way, stringResource(R.string.direct_link_down)) else way) to StatusColors.Idle
    }
    n.hasSessionRoute() -> stringResource(R.string.linked_directly) to StatusColors.Good
    n.linkDown() -> linkText(n) to StatusColors.Needs
    else -> dotted(osName(n.os), n.addr.ifEmpty { n.source }) to StatusColors.Idle
}

/**
 * NodeSheet is a computer: the way to it, stop by stop, with how it stands
 * at each this phone knows of; what it runs; and what it has to open.
 */
@Composable
private fun NodeSheet(mesh: Mesh, o: Overview, n: Node, asked: Boolean, actions: RootActions, onAsk: () -> Unit, onDismiss: () -> Unit) {
    val act = actor()
    val (text, tone) = reachText(mesh, n, asked)
    fun go(to: () -> Unit) {
        onDismiss()
        to()
    }
    Sheet(onDismiss, n.name) {
        Text(text, style = MaterialTheme.typography.bodyMedium, color = MakoColors.statusInk(tone), modifier = Modifier.padding(horizontal = MakoSpace.Gutter))
        Column(Modifier.padding(vertical = 10.dp)) {
            val stops = trail(n, o.nodes)
            val up = n.hasSessionRoute()
            stops.forEachIndexed { i, stop ->
                val (icon, name) = when (stop) {
                    Stop.Phone -> Icons.Outlined.Smartphone to stringResource(R.string.this_device)
                    is Stop.At -> osIcon(stop.node.os) to stop.node.name
                    is Stop.Unnamed -> Icons.Outlined.MoreHoriz to pluralStringResource(R.plurals.unnamed_stops, stop.count, stop.count)
                }
                val line = MakoColors.statusFill(if (up) StatusColors.Good else StatusColors.Idle)
                Row(
                    Modifier.fillMaxWidth().drawBehind {
                        val x = (MakoSpace.Gutter + 14.dp).toPx()
                        if (i > 0) drawLine(line, Offset(x, 0f), Offset(x, size.height / 2 - 14.dp.toPx()), 2.dp.toPx())
                        if (i < stops.lastIndex) drawLine(line, Offset(x, size.height / 2 + 14.dp.toPx()), Offset(x, size.height), 2.dp.toPx())
                    }.heightIn(min = 42.dp).padding(horizontal = MakoSpace.Gutter),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Box(Modifier.size(28.dp).background(MaterialTheme.colorScheme.surfaceContainerHigh, CircleShape), contentAlignment = Alignment.Center) { Icon(icon, null, Modifier.size(16.dp)) }
                    Spacer(Modifier.width(10.dp))
                    Text(name, style = if (i == stops.lastIndex) MaterialTheme.typography.titleSmall else MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                }
            }
        }
        Text(
            dotted(osName(n.os), n.arch, n.version.takeIf { it.isNotEmpty() }?.let { "mako $it" }, n.addr.ifEmpty { n.source }),
            style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, modifier = Modifier.padding(horizontal = MakoSpace.Gutter),
        )
        Spacer(Modifier.height(6.dp))
        if (n.linkDown()) ActionRow(Icons.Outlined.Refresh, stringResource(R.string.reconnect), n.linkError, enabled = n.link != Mesh.LINK_LINKING) { act { mesh.relink(n.id) } }
        if (!n.trustsUs && !n.linkDown() && !n.relayed()) {
            ActionRow(Icons.Outlined.Link, stringResource(R.string.ask_to_join), enabled = !asked, onClick = onAsk)
        }
        if (n.hasSessionRoute()) {
            ActionRow(Icons.Filled.Add, stringResource(R.string.new_session_here)) { go { actions.new(null, n.id) } }
            if (mesh.showsBlocks(n.id)) ActionRow(Icons.Outlined.Dashboard, stringResource(R.string.panels), opens = true) { go { actions.panels(n.id) } }
            if (n.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND) ActionRow(Icons.Outlined.Analytics, stringResource(R.string.account_usage), opens = true) { go { actions.usage(n.id) } }
            if (n.revision >= Mesh.REVISION_ROUTINES) ActionRow(Icons.Outlined.Schedule, stringResource(R.string.routines), opens = true) { go { actions.routines(n.id) } }
        }
        val here = o.sessions.filter { it.nodeId == n.id && it.state != "exited" }.sortedByDescending { it.lastActive() }
        if (here.isNotEmpty()) ListHeading(stringResource(R.string.sessions), here.size)
        for (s in here.take(8)) SessionRow(mesh, o.nodes, s, o.projectOf(s), onClick = { go { actions.session(s.id) } }, saying = false)
    }
}

@Composable
private fun AddAddressButton(onClick: () -> Unit) {
    TextButton(onClick = onClick, modifier = Modifier.padding(horizontal = 6.dp, vertical = 4.dp)) {
        Icon(Icons.Outlined.Add, null, Modifier.size(18.dp))
        Spacer(Modifier.width(6.dp))
        Text(stringResource(R.string.add_address))
    }
}

/** Whether this device's link to n is down or being made again; an older daemon does not say. */
internal fun Node.linkDown(): Boolean = link == Mesh.LINK_DOWN || link == Mesh.LINK_LINKING

/**
 * How a link down stands: being made, or when it is tried again, counting
 * down, with why the last try failed.
 */
@Composable
private fun linkText(n: Node): String {
    var now by remember { mutableLongStateOf(System.currentTimeMillis()) }
    LaunchedEffect(n.relinkAt) {
        // Counts down to the next try, and stops there.
        while (n.link == Mesh.LINK_DOWN && n.relinkAt.millis() > now) {
            delay(1_000)
            now = System.currentTimeMillis()
        }
    }
    val wait = if (n.hasRelinkAt()) (n.relinkAt.millis() - now + 999) / 1000 else 0
    val text = when {
        n.link == Mesh.LINK_LINKING -> stringResource(R.string.connecting)
        wait > 0 -> stringResource(R.string.offline_retry_in, wait)
        else -> stringResource(R.string.offline_retrying)
    }
    return dotted(text, n.linkError)
}
