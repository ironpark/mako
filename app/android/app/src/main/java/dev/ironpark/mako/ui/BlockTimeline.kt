package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.CenterFocusWeak
import androidx.compose.material.icons.outlined.ZoomIn
import androidx.compose.material.icons.outlined.ZoomOut
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.UiNode
import dev.ironpark.mako.v2.UiTimelineLane
import java.util.Locale
import kotlin.math.max
import kotlin.math.min

internal data class TimelineBounds(
    val minMs: Double,
    val maxMs: Double,
    val totalMs: Double,
    val hasSpans: Boolean,
)

/** Formats a millisecond offset matching desktop `formatTimelineMs` (`internal/gui/plugintimeline.go`). */
internal fun formatTimelineMs(ms: Double): String {
    if (!ms.isFinite()) return "0s"
    val sign = if (ms < 0.0) "-" else ""
    val v = if (ms < 0.0) -ms else ms
    return when {
        v < 1000.0 -> String.format(Locale.US, "%s%.0fms", sign, v)
        v < 60_000.0 -> String.format(Locale.US, "%s%.1fs", sign, v / 1000.0)
        v < 3_600_000.0 -> {
            val sec = (v / 1000.0).toLong()
            String.format(Locale.US, "%s%d:%02d", sign, sec / 60, sec % 60)
        }
        v < 86_400_000.0 -> {
            val sec = (v / 1000.0).toLong()
            String.format(Locale.US, "%s%d:%02d:%02d", sign, sec / 3600, (sec % 3600) / 60, sec % 60)
        }
        else -> String.format(Locale.US, "%s%.1fh:00", sign, v / 3_600_000.0)
    }
}

/** Computes `[minMs, maxMs, totalMs]` across all valid spans in [lanes]. */
internal fun computeTimelineBounds(lanes: List<UiTimelineLane>): TimelineBounds {
    var first = true
    var lo = 0.0
    var hi = 1000.0
    for (lane in lanes) {
        for (sp in lane.spansList) {
            val s = sp.startMs
            val e = sp.endMs
            if (!s.isFinite() || !e.isFinite()) continue
            val a = min(s, e)
            val b = max(s, e)
            if (first) {
                lo = a
                hi = b
                first = false
            } else {
                lo = min(lo, a)
                hi = max(hi, b)
            }
        }
    }
    if (first) return TimelineBounds(0.0, 1000.0, 1000.0, hasSpans = false)
    val total = if (hi - lo > 0.0 && (hi - lo).isFinite()) hi - lo else 1.0
    return TimelineBounds(lo, lo + total, total, hasSpans = true)
}

/**
 * Renders a multi-lane timed interval `kind == "timeline"` plugin UIBlock node
 * with a time ruler, zoom controls, colored span bars, and tap selection.
 */
@Composable
internal fun UiTimeline(n: UiNode, events: BlockEvents, modifier: Modifier = Modifier) {
    val lanes = n.timelineLanesList
    val bounds = remember(lanes) { computeTimelineBounds(lanes) }
    var zoom by remember(n.id) { mutableFloatStateOf(1f) }
    var selectedSpan by remember(n.id, n.value) { mutableStateOf(n.value) }
    val trackWidthDp = (280f * zoom).coerceIn(240f, 3600f)

    Column(modifier.fillMaxWidth()) {
        Row(
            Modifier.fillMaxWidth().padding(bottom = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            Text(
                n.text.ifEmpty { stringResource(R.string.timeline) },
                style = MaterialTheme.typography.bodySmall,
                color = toneColor(n.tone.ifEmpty { "muted" }),
                modifier = Modifier.weight(1f),
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            Surface(
                shape = RoundedCornerShape(8.dp),
                color = MaterialTheme.colorScheme.surfaceContainerLow,
                border = MakoColors.cardBorderStroke,
            ) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    IconButton(onClick = { zoom = (zoom * 1.5f).coerceAtMost(12f) }, modifier = Modifier.size(28.dp)) {
                        Icon(Icons.Outlined.ZoomIn, stringResource(R.string.graph_zoom_in), Modifier.size(15.dp))
                    }
                    IconButton(onClick = { zoom = (zoom / 1.5f).coerceAtLeast(1f) }, modifier = Modifier.size(28.dp)) {
                        Icon(Icons.Outlined.ZoomOut, stringResource(R.string.graph_zoom_out), Modifier.size(15.dp))
                    }
                    IconButton(onClick = { zoom = 1f }, modifier = Modifier.size(28.dp)) {
                        Icon(Icons.Outlined.CenterFocusWeak, stringResource(R.string.graph_zoom_reset), Modifier.size(15.dp))
                    }
                }
            }
        }
        Surface(
            Modifier.fillMaxWidth(),
            shape = RoundedCornerShape(10.dp),
            color = MaterialTheme.colorScheme.surfaceContainerLow,
            border = MakoColors.cardBorderStroke,
        ) {
            if (lanes.isEmpty()) {
                Box(Modifier.fillMaxWidth().padding(16.dp), contentAlignment = Alignment.Center) {
                    Text(
                        stringResource(R.string.timeline_empty),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            } else {
                val hScroll = rememberScrollState()
                Column(Modifier.fillMaxWidth()) {
                    // Time ruler row
                    Row(
                        Modifier
                            .fillMaxWidth()
                            .background(MaterialTheme.colorScheme.surfaceContainerHigh)
                            .padding(vertical = 4.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Spacer(Modifier.width(88.dp))
                        Row(
                            Modifier
                                .weight(1f)
                                .horizontalScroll(hScroll)
                                .width(trackWidthDp.dp)
                                .padding(horizontal = 6.dp),
                            horizontalArrangement = Arrangement.SpaceBetween,
                        ) {
                            Text("0s", style = MaterialTheme.typography.labelSmall, fontFamily = FontFamily.Monospace, color = MaterialTheme.colorScheme.onSurfaceVariant)
                            Text(
                                formatTimelineMs(bounds.totalMs / 2.0),
                                style = MaterialTheme.typography.labelSmall,
                                fontFamily = FontFamily.Monospace,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                            Text(
                                formatTimelineMs(bounds.totalMs),
                                style = MaterialTheme.typography.labelSmall,
                                fontFamily = FontFamily.Monospace,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                    HorizontalDivider(color = MakoColors.subtleDivider)
                    lanes.forEachIndexed { idx, lane ->
                        if (idx > 0) HorizontalDivider(color = MakoColors.subtleDivider)
                        Row(
                            Modifier.fillMaxWidth().height(40.dp),
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text(
                                lane.label.ifEmpty { lane.id },
                                style = MaterialTheme.typography.labelSmall,
                                fontWeight = FontWeight.Medium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis,
                                modifier = Modifier.width(88.dp).padding(horizontal = 8.dp),
                            )
                            Box(
                                Modifier
                                    .weight(1f)
                                    .fillMaxHeight()
                                    .horizontalScroll(hScroll),
                            ) {
                                Box(Modifier.width(trackWidthDp.dp).fillMaxHeight().padding(vertical = 6.dp)) {
                                    for (sp in lane.spansList) {
                                        val s = sp.startMs
                                        val e = sp.endMs
                                        if (!s.isFinite() || !e.isFinite()) continue
                                        val startFrac = ((min(s, e) - bounds.minMs) / bounds.totalMs).toFloat().coerceIn(0f, 1f)
                                        val endFrac = ((max(s, e) - bounds.minMs) / bounds.totalMs).toFloat().coerceIn(startFrac, 1f)
                                        val leftDp = startFrac * trackWidthDp
                                        val widthDp = max((endFrac - startFrac) * trackWidthDp, 18f)
                                        val barColor = toneColor(sp.tone.ifEmpty { "accent" })
                                        val isSelected = selectedSpan.isNotEmpty() && sp.id == selectedSpan
                                        Surface(
                                            shape = RoundedCornerShape(6.dp),
                                            color = barColor.copy(alpha = if (isSelected) 0.34f else 0.18f),
                                            border = BorderStroke(
                                                if (isSelected) 1.5.dp else MakoColors.hairlineWidth,
                                                barColor.copy(alpha = if (isSelected) 0.95f else 0.55f),
                                            ),
                                            modifier = Modifier
                                                .offset(x = leftDp.dp)
                                                .width(widthDp.dp)
                                                .fillMaxHeight()
                                                .clip(RoundedCornerShape(6.dp))
                                                .clickable(enabled = !n.disabled && sp.id.isNotEmpty()) {
                                                    selectedSpan = sp.id
                                                    if (n.change) events.send(n.id, "change", sp.id)
                                                },
                                        ) {
                                            Box(Modifier.padding(horizontal = 5.dp), contentAlignment = Alignment.CenterStart) {
                                                Text(
                                                    sp.label.ifEmpty { sp.id },
                                                    style = MaterialTheme.typography.labelSmall,
                                                    color = MaterialTheme.colorScheme.onSurface,
                                                    maxLines = 1,
                                                    overflow = TextOverflow.Ellipsis,
                                                )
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
}
