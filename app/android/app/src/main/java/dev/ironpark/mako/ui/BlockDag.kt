package dev.ironpark.mako.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.IntrinsicSize
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.key
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.DrawScope
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.blocks.BlockForm
import dev.ironpark.mako.v2.UiNode
import dev.ironpark.mako.v2.UiRow
import kotlin.math.max
import kotlin.math.min

/** One line segment drawn inside a DAG commit graph row. */
internal data class DagGraphLine(
    val from: Int,
    val to: Int,
    val lower: Boolean,
    val join: Boolean,
    val color: Int,
)

/** Computed topological lane slice for one row of a `kind == "dag"` node. */
internal data class DagGraphRow(
    val col: Int,
    val color: Int,
    val lanes: Int,
    val lines: List<DagGraphLine>,
)

private val DAG_LANE_COLORS = listOf(
    Color(0xFF3B82F6),
    Color(0xFF22C55E),
    Color(0xFFF59E0B),
    Color(0xFFA855F7),
    Color(0xFFEC4899),
    Color(0xFF06B6D4),
)

private const val DAG_MIN_LANES = 2
private const val DAG_MAX_LANES = 8
private const val DAG_LANE_WIDTH_DP = 12f
private const val DAG_DOT_Y_DP = 18f

/**
 * Port of desktop `dagGraph` (`internal/gui/plugindag.go`): lays out commit/DAG
 * rows into topological lanes, preserving branch colors across lanes and
 * curving joins/forks smoothly.
 */
internal fun computeDagGraph(items: List<UiRow>): List<DagGraphRow> {
    val rows = ArrayList<DagGraphRow>(items.size)
    var lanes = mutableListOf<String>()
    val colors = mutableListOf<Int>()
    var nextColor = 0

    fun free(ls: List<String>, notCol: Int): Int {
        for (i in ls.indices) {
            if (ls[i].isEmpty() && i != notCol) return i
        }
        return ls.size
    }

    fun put(ls: MutableList<String>, i: Int, id: String) {
        while (ls.size <= i) ls += ""
        ls[i] = id
    }

    fun openColor(ls: List<String>, i: Int) {
        while (colors.size <= i) colors += 0
        fun near(c: Int): Boolean {
            for (k in listOf(i - 1, i + 1)) {
                if (k in ls.indices && k in colors.indices && ls[k].isNotEmpty() && colors[k] == c) return true
            }
            return false
        }
        var c = nextColor % DAG_LANE_COLORS.size
        repeat(DAG_LANE_COLORS.size) {
            if (!near(c)) return@repeat
            c = (c + 1) % DAG_LANE_COLORS.size
        }
        colors[i] = c
        nextColor = c + 1
    }

    for (r in items) {
        val rid = r.id
        var col = lanes.indexOf(rid)
        val incoming = col >= 0
        if (!incoming) {
            col = free(lanes, -1)
            put(lanes, col, rid)
            openColor(lanes, col)
        }
        val rowColor = colors[col]
        val lines = mutableListOf<DagGraphLine>()
        val next = lanes.toMutableList()
        for (i in lanes.indices) {
            val h = lanes[i]
            when {
                h.isEmpty() -> Unit
                h == rid -> {
                    if (i != col || incoming) {
                        lines += DagGraphLine(from = i, to = col, lower = false, join = false, color = colors[i])
                    }
                    next[i] = ""
                }
                else -> {
                    lines += DagGraphLine(from = i, to = i, lower = false, join = false, color = colors[i])
                    lines += DagGraphLine(from = i, to = i, lower = true, join = false, color = colors[i])
                }
            }
        }
        r.parentsList.forEachIndexed { k, p ->
            var j = next.indexOf(p)
            if (k == 0 && j > col) {
                for (li in lines.indices) {
                    val l = lines[li]
                    if (l.lower && l.from == j && l.to == j) {
                        lines[li] = l.copy(to = col, join = true)
                    }
                }
                next[j] = ""
                j = -1
            }
            val join = j >= 0
            var lineColor = colors[col]
            if (j < 0) {
                j = if (k > 0 || (col < next.size && next[col].isNotEmpty())) free(next, col) else col
                put(next, j, p)
                if (j != col) {
                    openColor(next, j)
                    lineColor = colors[j]
                }
            }
            lines += DagGraphLine(from = col, to = j, lower = true, join = join && j != col, color = lineColor)
        }
        while (next.isNotEmpty() && next.last().isEmpty()) {
            next.removeAt(next.lastIndex)
        }
        val rowLanes = max(max(lanes.size, next.size), col + 1)
        rows += DagGraphRow(col = col, color = rowColor, lanes = rowLanes, lines = lines)
        lanes = next
    }
    return rows
}

internal fun dagGraphLaneCount(rows: List<DagGraphRow>): Int =
    rows.fold(DAG_MIN_LANES) { acc, r -> max(acc, r.lanes) }.coerceAtMost(DAG_MAX_LANES)

/**
 * Renders a `kind == "dag"` plugin UIBlock node (revisions 46 & 57): topological
 * lane graph with curved branches/merges, row badges & meta_badges, tap selection,
 * and inline selected-row detail children (`n.childrenList` under the row whose
 * `id == n.value`).
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
internal fun UiDag(n: UiNode, form: BlockForm, events: BlockEvents, modifier: Modifier = Modifier) {
    val rows = n.rowsList
    val graphRows = remember(rows) { computeDagGraph(rows) }
    val shownLanes = remember(graphRows) { dagGraphLaneCount(graphRows) }
    val selectedId = n.value
    val surfaceBg = MaterialTheme.colorScheme.surfaceContainerLow
    val selectedBg = MaterialTheme.colorScheme.secondaryContainer.copy(alpha = 0.55f)
    val faintColor = MaterialTheme.colorScheme.outline.copy(alpha = 0.55f)

    Surface(
        modifier = modifier.fillMaxWidth(),
        shape = RoundedCornerShape(10.dp),
        color = surfaceBg,
        border = MakoColors.cardBorderStroke,
    ) {
        if (rows.isEmpty()) {
            Box(Modifier.fillMaxWidth().padding(16.dp), contentAlignment = Alignment.Center) {
                Text(
                    n.placeholder.ifEmpty { n.text },
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        } else {
            Column(Modifier.fillMaxWidth()) {
                rows.forEachIndexed { idx, row ->
                    val gr = graphRows[idx]
                    val isSelected = selectedId.isNotEmpty() && row.id == selectedId
                    val rowBg = if (isSelected) selectedBg else Color.Transparent
                    val dotHoleBg = if (isSelected) selectedBg else surfaceBg
                    val clickable = !n.disabled && (n.change || n.tap)

                    key(row.id.ifEmpty { idx }) {
                        if (idx > 0) HorizontalDivider(color = MakoColors.subtleDivider)
                        Column(
                            Modifier
                                .fillMaxWidth()
                                .background(rowBg),
                        ) {
                            Row(
                                Modifier
                                    .fillMaxWidth()
                                    .height(IntrinsicSize.Min)
                                    .then(
                                        if (clickable) Modifier.clickable {
                                            if (n.change) events.send(n.id, "change", row.id)
                                            else if (n.tap) events.send(n.id, "tap", row.id)
                                        } else Modifier,
                                    )
                                    .padding(end = 10.dp),
                                verticalAlignment = Alignment.Top,
                            ) {
                                Canvas(
                                    Modifier
                                        .width((shownLanes * DAG_LANE_WIDTH_DP + 8f).dp)
                                        .fillMaxHeight(),
                                ) {
                                    drawDagCell(
                                        row = gr,
                                        shownLanes = shownLanes,
                                        strong = row.strong,
                                        merge = row.parentsCount > 1,
                                        holeColor = dotHoleBg,
                                        faintColor = faintColor,
                                    )
                                }
                                Column(
                                    Modifier
                                        .weight(1f)
                                        .padding(top = 8.dp, bottom = 8.dp),
                                    verticalArrangement = Arrangement.spacedBy(3.dp),
                                ) {
                                    Row(
                                        Modifier.fillMaxWidth(),
                                        verticalAlignment = Alignment.CenterVertically,
                                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                                    ) {
                                        Text(
                                            row.text,
                                            style = MaterialTheme.typography.bodyMedium,
                                            fontWeight = if (row.strong || isSelected) FontWeight.SemiBold else FontWeight.Normal,
                                            color = if (row.tone.isNotEmpty()) toneColor(row.tone) else MaterialTheme.colorScheme.onSurface,
                                            maxLines = 2,
                                            overflow = TextOverflow.Ellipsis,
                                            modifier = Modifier.weight(1f),
                                        )
                                        if (row.badgesCount > 0) {
                                            UiBadgesRow(row.badgesList)
                                        }
                                    }
                                    if (row.detail.isNotEmpty()) {
                                        Text(
                                            row.detail,
                                            style = MaterialTheme.typography.bodySmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            maxLines = 2,
                                            overflow = TextOverflow.Ellipsis,
                                        )
                                    }
                                    if (row.meta.isNotEmpty() || row.metaBadgesCount > 0) {
                                        FlowRow(
                                            horizontalArrangement = Arrangement.spacedBy(6.dp),
                                            verticalArrangement = Arrangement.spacedBy(4.dp),
                                            itemVerticalAlignment = Alignment.CenterVertically,
                                        ) {
                                            if (row.meta.isNotEmpty()) {
                                                Text(
                                                    row.meta,
                                                    style = MaterialTheme.typography.labelSmall,
                                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                                    maxLines = 1,
                                                    overflow = TextOverflow.Ellipsis,
                                                )
                                            }
                                            if (row.metaBadgesCount > 0) {
                                                UiBadgesRow(row.metaBadgesList)
                                            }
                                        }
                                    }
                                }
                            }
                            if (isSelected && n.childrenCount > 0) {
                                Column(
                                    Modifier
                                        .fillMaxWidth()
                                        .padding(start = 14.dp, end = 10.dp, bottom = 10.dp)
                                        .clip(RoundedCornerShape(8.dp))
                                        .background(MaterialTheme.colorScheme.surface)
                                        .padding(10.dp),
                                    verticalArrangement = Arrangement.spacedBy(6.dp),
                                ) {
                                    n.childrenList.forEach { child ->
                                        key(child.id) {
                                            UiTree(child, form, events)
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

private fun DrawScope.drawDagCell(
    row: DagGraphRow,
    shownLanes: Int,
    strong: Boolean,
    merge: Boolean,
    holeColor: Color,
    faintColor: Color,
) {
    val laneW = DAG_LANE_WIDTH_DP.dp.toPx()
    val strokeW = 2.dp.toPx()
    val dotY = min(DAG_DOT_Y_DP.dp.toPx(), size.height / 2f)
    val band = min(size.height - dotY, 20.dp.toPx())
    fun laneX(lane: Int): Float = 4.dp.toPx() + min(lane, shownLanes - 1) * laneW + laneW / 2f

    val upperSet = row.lines.filter { !it.lower && it.from == it.to }.mapTo(HashSet()) { it.from }
    val through = row.lines.filter { it.lower && it.from == it.to && it.from in upperSet }.mapTo(HashSet()) { it.from }

    fun drawS(a: Offset, b: Offset, c: Color) {
        if (a.x == b.x) {
            drawLine(c, a, b, strokeWidth = strokeW, cap = StrokeCap.Round)
            return
        }
        val midY = (a.y + b.y) / 2f
        val path = Path().apply {
            moveTo(a.x, a.y)
            cubicTo(a.x, midY, b.x, midY, b.x, b.y)
        }
        drawPath(path, c, style = Stroke(width = strokeW, cap = StrokeCap.Round))
    }

    for (l in row.lines) {
        val c = if (l.from >= shownLanes || l.to >= shownLanes) faintColor else DAG_LANE_COLORS[l.color % DAG_LANE_COLORS.size]
        val ax = laneX(l.from)
        val bx = laneX(l.to)
        when {
            l.from == l.to && l.from in through -> {
                if (!l.lower) drawLine(c, Offset(ax, 0f), Offset(ax, size.height), strokeWidth = strokeW)
            }
            !l.lower -> drawS(Offset(ax, 0f), Offset(bx, dotY), c)
            ax == bx -> drawLine(c, Offset(ax, dotY), Offset(ax, size.height), strokeWidth = strokeW)
            l.join -> {
                drawLine(c, Offset(ax, dotY), Offset(ax, size.height - band), strokeWidth = strokeW)
                drawS(Offset(ax, size.height - band), Offset(bx, size.height), c)
            }
            else -> {
                drawS(Offset(ax, dotY), Offset(bx, dotY + band), c)
                drawLine(c, Offset(bx, dotY + band), Offset(bx, size.height), strokeWidth = strokeW)
            }
        }
    }

    val dotCenter = Offset(laneX(row.col), dotY)
    val dotColor = if (row.col >= shownLanes) faintColor else DAG_LANE_COLORS[row.color % DAG_LANE_COLORS.size]
    val r = (if (merge) 3.8f else 4.8f).dp.toPx()
    drawCircle(holeColor, radius = r + 1.5.dp.toPx(), center = dotCenter)
    if (strong) {
        drawCircle(dotColor, radius = r, center = dotCenter, style = Stroke(width = 2.dp.toPx()))
    } else {
        drawCircle(dotColor, radius = r, center = dotCenter)
    }
}
