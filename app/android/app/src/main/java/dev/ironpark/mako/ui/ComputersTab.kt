package dev.ironpark.mako.ui

import android.content.ClipData
import android.content.Intent
import android.os.Build
import android.widget.Toast
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.layout.wrapContentHeight
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Share
import androidx.compose.material3.Button
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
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
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.isSpecified
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.PathEffect
import androidx.compose.ui.graphics.PathMeasure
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
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Density
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.DpOffset
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.Usage
import kotlin.math.max
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

/**
 * ComputersTab is the computers this phone reaches and the way to each, drawn
 * and then listed: directly, or through another that lets it further; those
 * it has yet to be let in by; and this phone's own place among them.
 */
@Composable
internal fun ComputersTab(mesh: Mesh, o: Overview, list: LazyListState, actions: RootActions, adding: Boolean, onAdding: (Boolean) -> Unit) {
    val self by mesh.self.collectAsState()
    val access by mesh.access.collectAsState()
    val peers by mesh.peers.collectAsState()
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    val resources = LocalResources.current
    val clipboard = LocalClipboard.current
    var addressing by remember { mutableStateOf(false) }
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
        item(key = "title") {
            val linked = mine.count { it.hasSessionRoute() }
            val relayed = mine.count { it.relayed() && it.hasSessionRoute() }
            TabTitle(
                stringResource(R.string.computers),
                if (mine.isEmpty()) stringResource(R.string.no_computers) else listOfNotNull(
                    stringResource(R.string.computers_linked, linked, mine.size),
                    if (relayed > 0) pluralStringResource(R.plurals.computers_relayed, relayed, relayed) else null,
                ).joinToString(" "),
            )
        }
        if (mine.size in 1..MAP_NODES) item(key = "map") {
            RouteMap(ways, busy = remember(o.now) { o.now.working.map { it.nodeId }.toSet() }, Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 8.dp)) { opened = it }
        }
        if (mine.isNotEmpty()) {
            item(key = "mine") { ListHeading(stringResource(R.string.my_computers)) }
            ways.forEachIndexed { w, way ->
                item(key = way.node.id) { NodeRow(mesh, o, way.node, asked = way.node.id in asked, Modifier.lineAbove(w > 0), onOpen = { opened = way.node.id }) }
                itemsIndexed(way.beyond, key = { _, r -> r.node.id }) { i, far ->
                    NodeRow(
                        mesh, o, far.node, asked = far.node.id in asked, Modifier.lineAbove(start = MakoSpace.Gutter + BeyondInset + 30.dp + MakoSpace.RowGap).branch(last = i == way.beyond.lastIndex),
                        beyond = true, onOpen = { opened = far.node.id },
                    )
                }
            }
        }
        if (found.isNotEmpty()) {
            item(key = "connect") { ListHeading(stringResource(R.string.found_computers)) }
            itemsIndexed(found, key = { _, n -> n.id }) { i, n ->
                NodeRow(mesh, o, n, asked = n.id in asked, Modifier.lineAbove(i > 0), onAsk = { ask(n) }, onOpen = { opened = n.id })
            }
        }
        if (mine.isEmpty()) item(key = "first") {
            MakoButton(
                stringResource(R.string.connect_new), { onAdding(true) }, Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 14.dp), icon = MakoIcons.Plus,
            )
        }
        item(key = "self") { ListHeading(stringResource(R.string.this_device)) }
        item(key = "name") {
            Row(
                Modifier.fillMaxWidth().clickable(role = Role.Button) { naming = true }.padding(horizontal = MakoSpace.Gutter, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                NodeSquare(MakoIcons.Phone)
                Spacer(Modifier.width(MakoSpace.RowGap))
                Column(Modifier.weight(1f)) {
                    Text(self?.name.orEmpty().ifEmpty { Build.MODEL }, style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    Text(stringResource(R.string.phone_note), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint)
                }
                val line = access?.key?.line.orEmpty()
                if (line.isNotEmpty()) {
                    Spacer(Modifier.width(8.dp))
                    MakoButton(stringResource(R.string.copy_key), {
                        scope.launch {
                            clipboard.setClipEntry(ClipEntry(ClipData.newPlainText("mako", line)))
                            Toast.makeText(context, R.string.key_copied, Toast.LENGTH_SHORT).show()
                        }
                    }, weight = Weight.Tonal, small = true)
                }
            }
        }
        // What pairing by code never needs: the key to copy to a computer by hand, and addresses mDNS does not find.
        item(key = "advanced") { FoldHeading(stringResource(R.string.advanced_mesh), advanced) { advanced = !advanced } }
        if (advanced) item(key = "keys") {
            Column {
            val key = access?.key
            if (key != null && key.line.isNotEmpty()) {
                Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 6.dp, top = 12.dp, bottom = 10.dp), verticalAlignment = Alignment.CenterVertically) {
                    Column(Modifier.weight(1f)) {
                        Text(stringResource(R.string.device_key), style = MaterialTheme.typography.titleSmall)
                        Text(
                            key.fingerprint, fontFamily = MonoFamily, style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 2.dp),
                        )
                    }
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
                Text(p, fontFamily = MonoFamily, style = MaterialTheme.typography.bodySmall, modifier = Modifier.weight(1f))
                IconButton(onClick = { act { mesh.removePeer(p) } }) {
                    Icon(MakoIcons.Close, stringResource(R.string.remove), Modifier.size(18.dp))
                }
            }
                LinkButton(stringResource(R.string.add_address), { addressing = true }, Modifier.padding(horizontal = 10.dp, vertical = 4.dp))
            }
        }
    }

    val node = o.nodes.firstOrNull { it.id == opened }
    if (node != null) NodeSheet(mesh, o, node, asked = node.id in asked, actions, onAsk = { ask(node) }, onNode = { opened = it }) { opened = "" }
    if (adding) ConnectSheet(onScan = { onAdding(false); actions.scan() }, onAddress = { onAdding(false); addressing = true }) { onAdding(false) }
    if (addressing) {
        TextDialog(
            title = stringResource(R.string.add_address),
            initial = "",
            hint = stringResource(R.string.address_hint),
            action = stringResource(R.string.add),
            onDismiss = { addressing = false },
            onDone = {
                addressing = false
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

private val MapRow = 36.dp
private val MapMark = 40.dp
private val MapPill = 28.dp

/** A computer on the map: where its name starts, how many computers a request passes on the way, and which it goes on from. */
private class Spot(val node: Node, val depth: Int, val y: Dp, val from: Spot?, val skipped: Int)

/** Lays the computers out from left to right by how many a request passes, a row to each that nothing lies beyond. */
private fun spots(ways: List<Route>): List<Spot> = buildList {
    var row = 0
    for (w in ways) {
        val rows = w.beyond.size.coerceAtLeast(1)
        val near = Spot(w.node, 1 + minOf(w.skipped, 1), MapRow * row + MapRow * rows / 2, null, w.skipped)
        add(near)
        w.beyond.forEachIndexed { i, b -> add(Spot(b.node, near.depth + 1 + minOf(b.skipped, 1), MapRow * (row + i) + MapRow / 2, near, b.skipped)) }
        row += rows
    }
}

/**
 * RouteMap is the way from this phone to each computer, from left to right: a
 * thin line to each it is linked to, a thick one on from there to those that
 * one passes requests on to, dotted where there is none now. Computers on the
 * way that the node does not name are a number. What a busy one sends comes
 * back along it.
 */
@Composable
private fun RouteMap(ways: List<Route>, busy: Set<String>, modifier: Modifier = Modifier, onOpen: (String) -> Unit) {
    val spots = remember(ways) { spots(ways) }
    val colors = MaterialTheme.colorScheme
    val direct = colors.onSurfaceVariant
    val passed = MakoColors.strong
    val cut = MakoColors.faint.copy(alpha = 0.6f)
    val lit = MakoColors.statusFill(StatusColors.Working)
    val described = stringResource(R.string.route_map)
    val height = MapRow * ways.sumOf { it.beyond.size.coerceAtLeast(1) }
    val beat = rememberInfiniteTransition(label = "map").animateFloat(0f, 1f, infiniteRepeatable(tween(2200, easing = LinearEasing)), label = "beat")
    Column(modifier) {
        BoxWithConstraints(Modifier.fillMaxWidth().height(height).semantics { contentDescription = described }) {
            val depth = spots.maxOf { it.depth }
            val first = MapMark + 44.dp
            val step = if (depth <= 1) 0.dp else minOf((maxWidth - first - 76.dp) / (depth - 1), 130.dp)
            fun col(d: Int) = first + step * (d - 1)
            val phone = DpOffset(MapMark / 2, height / 2)
            fun stops(s: Spot) = listOfNotNull(if (s.skipped > 0) DpOffset(col(s.depth - 1), s.y) else null, DpOffset(col(s.depth), s.y))
            fun Density.way(s: Spot, whole: Boolean = false): Path = Path().apply {
                val before = s.from?.let(::stops).orEmpty()
                val all = listOf(phone) + before + stops(s)
                val passing = if (whole) all else all.drop(before.size)
                moveTo(passing[0].x.toPx(), passing[0].y.toPx())
                var at = passing[0]
                for (stop in passing.drop(1)) {
                    val bend = stop.x - minOf(30.dp, (stop.x - at.x) / 2)
                    cubicTo(bend.toPx(), at.y.toPx(), bend.toPx(), stop.y.toPx(), stop.x.toPx(), stop.y.toPx())
                    at = stop
                }
            }
            Canvas(Modifier.matchParentSize()) {
                val dots = PathEffect.dashPathEffect(floatArrayOf(2.dp.toPx(), 5.dp.toPx()))
                for (s in spots.sortedBy { it.from == null }) {
                    val up = s.node.hasSessionRoute()
                    val far = s.from != null || s.skipped > 0
                    drawPath(
                        way(s), if (!up) cut else if (far) passed else direct,
                        style = Stroke(if (up && far) 5.dp.toPx() else 1.4.dp.toPx(), cap = StrokeCap.Round, pathEffect = if (up) null else dots),
                    )
                }
                for ((i, s) in spots.withIndex()) if (s.node.id in busy && s.node.hasSessionRoute()) {
                    // One path, for a measure reads the first of several.
                    val whole = way(s, whole = true)
                    val lengths = PathMeasure().apply { setPath(whole, false) }
                    val at = lengths.getPosition(lengths.length * (1f - (beat.value + i * 0.37f) % 1f))
                    if (at.isSpecified) drawCircle(lit, 2.8.dp.toPx(), at)
                }
            }
            Box(
                Modifier.offset(0.dp, phone.y - MapMark / 2).size(MapMark).background(colors.surfaceContainerLow, CircleShape), contentAlignment = Alignment.Center,
            ) { Icon(MakoIcons.Mark, null, Modifier.size(28.dp, 26.dp), tint = Color.Unspecified) }
            for (s in spots) {
                val up = s.node.hasSessionRoute()
                if (s.skipped > 0) Text(
                    "+${s.skipped}", style = MaterialTheme.typography.labelSmall.tabular(), color = colors.onSurfaceVariant,
                    modifier = Modifier.offset(col(s.depth - 1), s.y - 11.dp).background(passed, CircleShape).height(22.dp).wrapContentHeight()
                        .padding(horizontal = 7.dp).clearAndSetSemantics {},
                )
                // As wide as the way to the next one leaves it.
                val room = (if (spots.any { it.from === s }) step else maxWidth - col(s.depth)) - 8.dp
                Box(
                    Modifier.offset(col(s.depth), s.y - MapRow / 2).height(MapRow).widthIn(max = room.coerceAtLeast(48.dp))
                        .clearAndSetSemantics {}.clickable(remember { MutableInteractionSource() }, null) { onOpen(s.node.id) },
                    contentAlignment = Alignment.Center,
                ) {
                    Text(
                        s.node.name, style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.Medium, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        color = if (up) colors.onSurface else MakoColors.faint,
                        modifier = Modifier.background(if (up) colors.surfaceContainerHighest else colors.surfaceContainerLow, CircleShape)
                            .height(MapPill).wrapContentHeight().padding(horizontal = 11.dp),
                    )
                }
            }
        }
        if (spots.any { it.from != null || it.skipped > 0 }) Row(
            Modifier.fillMaxWidth().padding(top = 8.dp), horizontalArrangement = Arrangement.spacedBy(16.dp, Alignment.CenterHorizontally),
        ) {
            for ((label, thick) in listOf(R.string.route_direct to false, R.string.route_relayed to true)) {
                Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    Box(Modifier.size(18.dp, if (thick) 5.dp else 1.5.dp).background(if (thick) passed else direct, CircleShape))
                    Text(stringResource(label), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint)
                }
            }
        }
    }
}

/** What stands for a computer in a list, by its system. */
@Composable
internal fun NodeIcon(n: Node, modifier: Modifier = Modifier, size: Dp = MakoSpace.Lead, dim: Boolean = false) = NodeSquare(osIcon(n.os), modifier, size, dim)

@Composable
private fun NodeSquare(icon: ImageVector, modifier: Modifier = Modifier, size: Dp = MakoSpace.Lead, dim: Boolean = false) {
    Box(modifier.size(size).background(MaterialTheme.colorScheme.surfaceContainerHigh, RoundedCornerShape(10.dp)), contentAlignment = Alignment.Center) {
        Icon(icon, null, Modifier.size(if (size < MakoSpace.Lead) 17.dp else 19.dp), tint = if (dim) MakoColors.faint else MaterialTheme.colorScheme.onSurface)
    }
}

/** How far in a computer stands under the one it is reached through. */
private val BeyondInset = 32.dp

/** The line down from a computer to one reached through it, going on to the next unless it is the last. */
@Composable
private fun Modifier.branch(last: Boolean): Modifier {
    val line = MaterialTheme.colorScheme.outline
    return drawBehind {
        val x = (MakoSpace.Gutter + MakoSpace.Lead / 2).toPx()
        val bend = 9.dp.toPx()
        val middle = size.height / 2
        val path = Path().apply {
            moveTo(x, 0f)
            lineTo(x, middle - bend)
            quadraticTo(x, middle, x + bend, middle)
            if (!last) {
                moveTo(x, middle - bend)
                lineTo(x, size.height)
            }
        }
        drawPath(path, line, style = Stroke(1.dp.toPx()))
    }
}

/** NodeRow is a computer in the list: its name, what it is at, and, at the end, how it is reached or what to do where it is not. */
@Composable
private fun NodeRow(
    mesh: Mesh, o: Overview, n: Node, asked: Boolean, modifier: Modifier = Modifier, beyond: Boolean = false, onAsk: (() -> Unit)? = null, onOpen: () -> Unit,
) {
    val act = actor()
    val up = n.hasSessionRoute()
    val here = remember(o.sessions, n.id) { o.sessions.filter { it.nodeId == n.id && it.state != "exited" } }
    val needs = here.count { it.needsYou() }
    val working = here.count { it.working() && !it.needsYou() }
    val (text, tone) = reachText(mesh, n, asked)
    Row(
        modifier.fillMaxWidth().clickable(role = Role.Button, onClick = onOpen)
            .padding(start = if (beyond) MakoSpace.Gutter + BeyondInset else MakoSpace.Gutter, end = MakoSpace.Gutter, top = 8.dp, bottom = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        NodeIcon(n, size = if (beyond) 30.dp else MakoSpace.Lead, dim = !up)
        Spacer(Modifier.width(MakoSpace.RowGap))
        Column(Modifier.weight(1f)) {
            Text(
                n.name, style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis,
                color = if (up || onAsk != null) MaterialTheme.colorScheme.onSurface else MakoColors.faint,
            )
            Text(
                if (!up) text else dotted(
                    pluralStringResource(R.plurals.sessions_count, here.size, here.size),
                    if (needs > 0) pluralStringResource(R.plurals.n_need_you, needs, needs) else null,
                    if (working > 0) pluralStringResource(R.plurals.n_working, working, working) else null,
                ),
                style = MaterialTheme.typography.bodySmall.tabular(), color = if (up) MakoColors.faint else MakoColors.statusInk(tone),
                maxLines = 2, overflow = TextOverflow.Ellipsis,
            )
        }
        Spacer(Modifier.width(10.dp))
        when {
            onAsk != null && !asked && !n.linkDown() -> MakoButton(stringResource(R.string.ask_to_join), onAsk, weight = Weight.Tonal, small = true)
            !up && n.linkDown() -> MakoButton(
                stringResource(R.string.reconnect), { act { mesh.relink(n.id) } }, weight = Weight.Tonal, small = true, enabled = n.link != Mesh.LINK_LINKING,
            )
            up -> Text(text, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.atMost(0.6f))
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

/** ConnectSheet is the ways to a computer this phone does not know: its code, or its address. */
@Composable
private fun ConnectSheet(onScan: () -> Unit, onAddress: () -> Unit, onDismiss: () -> Unit) {
    Sheet(onDismiss, stringResource(R.string.connect_new), stringResource(R.string.scan_qr_where)) {
        ActionRow(MakoIcons.Qr, stringResource(R.string.scan_qr), opens = true, onClick = onScan)
        ActionRow(MakoIcons.Link, stringResource(R.string.add_address), stringResource(R.string.address_hint), Modifier.lineAbove(start = ActionInset), opens = true, onClick = onAddress)
    }
}

/** The way to a computer, stop by stop, as far as it is known. */
@Composable
private fun Trail(n: Node, nodes: List<Node>, modifier: Modifier = Modifier) {
    val stops = trail(n, nodes)
    val colors = MaterialTheme.colorScheme
    val up = n.hasSessionRoute()
    val direct = colors.onSurfaceVariant
    val passed = MakoColors.strong
    val cut = MakoColors.faint
    Row(modifier.fillMaxWidth().background(colors.surfaceContainerHigh, MakoShapes.Inset).padding(start = 10.dp, end = 10.dp, top = 12.dp, bottom = 9.dp)) {
        stops.forEachIndexed { i, stop ->
            val to = i == stops.lastIndex
            // Straight there is a line; what another passes on is a pipe.
            if (i > 0) Box(Modifier.weight(1f).height(34.dp).drawBehind {
                val y = size.height / 2
                val reach = 15.dp.toPx()
                val far = i > 1 || stop is Stop.Unnamed
                drawLine(
                    if (!up) cut else if (far) passed else direct, Offset(-reach, y), Offset(size.width + reach, y), if (up && far) 5.dp.toPx() else 1.5.dp.toPx(),
                    pathEffect = if (up) null else PathEffect.dashPathEffect(floatArrayOf(2.dp.toPx(), 5.dp.toPx())),
                )
            })
            Column(Modifier.width(68.dp), horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.spacedBy(4.dp)) {
                val ground = if (to && up) colors.primary else colors.surfaceContainerHighest
                val ink = if (to && up) colors.onPrimary else if (up) colors.onSurfaceVariant else MakoColors.faint
                Box(Modifier.size(34.dp).background(ground, RoundedCornerShape(10.dp)), contentAlignment = Alignment.Center) {
                    when (stop) {
                        Stop.Phone -> Icon(MakoIcons.Phone, null, Modifier.size(18.dp), tint = ink)
                        is Stop.At -> Icon(osIcon(stop.node.os), null, Modifier.size(18.dp), tint = ink)
                        is Stop.Unnamed -> Text("+${stop.count}", style = MaterialTheme.typography.labelLarge, color = ink)
                    }
                }
                Text(
                    when (stop) {
                        Stop.Phone -> stringResource(R.string.this_device)
                        is Stop.At -> stop.node.name
                        is Stop.Unnamed -> stringResource(R.string.between)
                    },
                    style = MaterialTheme.typography.bodySmall, maxLines = 1, overflow = TextOverflow.Ellipsis, textAlign = TextAlign.Center,
                    fontWeight = if (to) FontWeight.SemiBold else FontWeight.Normal, color = if (to) colors.onSurface else colors.onSurfaceVariant,
                )
            }
        }
    }
}

/**
 * NodeSheet is a computer: the way to it; what it runs; the computers it
 * passes requests on to; and what it has to open.
 */
@Composable
private fun NodeSheet(mesh: Mesh, o: Overview, n: Node, asked: Boolean, actions: RootActions, onAsk: () -> Unit, onNode: (String) -> Unit, onDismiss: () -> Unit) {
    val act = actor()
    fun go(to: () -> Unit) {
        onDismiss()
        to()
    }
    val up = n.hasSessionRoute()
    Sheet(onDismiss, n.name, dotted(osName(n.os), reachText(mesh, n, asked).first)) {
        Trail(n, o.nodes, Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 4.dp))
        Text(
            if (n.relayed()) stringResource(R.string.relayed_note, mesh.nodeName(n.via))
            else dotted(n.arch, n.version.takeIf { it.isNotEmpty() }?.let { "mako $it" }, n.addr.ifEmpty { n.source }),
            style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, modifier = Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 4.dp),
        )
        val behind = o.nodes.filter { it.relayed() && it.via == n.id }
        if (behind.isNotEmpty()) {
            ListHeading(stringResource(R.string.reached_through))
            behind.forEachIndexed { i, b ->
                ActionRow(osIcon(b.os), b.name, reachText(mesh, b, false).first, Modifier.lineAbove(i > 0, ActionInset), opens = true) { onNode(b.id) }
            }
        }
        val here = o.sessions.filter { it.nodeId == n.id && it.state != "exited" }.sortedByDescending { it.lastActive() }
        if (here.isNotEmpty()) {
            ListHeading(stringResource(R.string.sessions))
            here.take(6).forEachIndexed { i, s ->
                SessionRow(mesh, o.nodes, s, o.projectOf(s), onClick = { go { actions.session(s.id) } }, Modifier.lineAbove(i > 0))
            }
        }
        val links = buildList<@Composable (Modifier) -> Unit> {
            if (n.linkDown()) add { m ->
                ActionRow(MakoIcons.Refresh, stringResource(R.string.reconnect), n.linkError, m, enabled = n.link != Mesh.LINK_LINKING) { act { mesh.relink(n.id) } }
            }
            if (!n.trustsUs && !n.linkDown() && !n.relayed()) add { m -> ActionRow(MakoIcons.Link, stringResource(R.string.ask_to_join), modifier = m, enabled = !asked, onClick = onAsk) }
            if (up) {
                add { m -> ActionRow(MakoIcons.Plus, stringResource(R.string.new_session_here), modifier = m) { go { actions.new(null, n.id) } } }
                if (mesh.showsBlocks(n.id)) add { m -> ActionRow(MakoIcons.Panel, stringResource(R.string.panels), modifier = m, opens = true) { go { actions.panels(n.id) } } }
                if (n.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND) add { m ->
                    ActionRow(MakoIcons.Usage, stringResource(R.string.account_usage), modifier = m, opens = true) { go { actions.usage(n.id) } }
                }
                if (n.revision >= Mesh.REVISION_ROUTINES) add { m -> ActionRow(MakoIcons.Routine, stringResource(R.string.routines), modifier = m, opens = true) { go { actions.routines(n.id) } } }
            }
        }
        if (links.isNotEmpty()) ListHeading(stringResource(R.string.computer_actions))
        links.forEachIndexed { i, row -> row(Modifier.lineAbove(i > 0, ActionInset)) }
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
