package dev.ironpark.mako.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.gestures.detectTransformGestures
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.CenterFocusWeak
import androidx.compose.material.icons.outlined.ZoomIn
import androidx.compose.material.icons.outlined.ZoomOut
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
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.drawscope.withTransform
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.drawText
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.UiCanvasCommand
import dev.ironpark.mako.v2.UiNode
import kotlin.math.hypot
import kotlin.math.max
import kotlin.math.min

private const val MAX_CANVAS_COMMANDS = 1000
private const val MIN_CANVAS_ZOOM = 0.25f
private const val MAX_CANVAS_ZOOM = 4.0f

/**
 * Finds the top-most canvas command with a non-empty `hit_id` containing logical
 * point `(lx, ly)`, or "" when none matches.
 */
internal fun hitTestCanvasCommand(commands: List<UiCanvasCommand>, lx: Float, ly: Float): String {
    val limit = min(commands.size, MAX_CANVAS_COMMANDS)
    for (i in limit - 1 downTo 0) {
        val cmd = commands[i]
        if (cmd.hitId.isEmpty()) continue
        val hit = when (cmd.op) {
            "rect", "round_rect", "roundRect" -> {
                val x = cmd.x.toFloat()
                val y = cmd.y.toFloat()
                val w = cmd.w.toFloat()
                val h = cmd.h.toFloat()
                lx in x..(x + w) && ly in y..(y + h)
            }
            "circle" -> {
                val r = max(cmd.r.toFloat(), 12f)
                hypot((lx - cmd.x.toFloat()).toDouble(), (ly - cmd.y.toFloat()).toDouble()) <= r
            }
            "text", "icon" -> {
                val sz = max(cmd.size.toFloat(), 14f)
                val estW = if (cmd.op == "text") max(cmd.text.length * sz * 0.6f, 24f) else sz
                lx in (cmd.x.toFloat() - 6f)..(cmd.x.toFloat() + estW + 6f) &&
                    ly in (cmd.y.toFloat() - sz)..(cmd.y.toFloat() + sz)
            }
            "line" -> {
                val minX = min(cmd.x1, cmd.x2).toFloat() - 8f
                val maxX = max(cmd.x1, cmd.x2).toFloat() + 8f
                val minY = min(cmd.y1, cmd.y2).toFloat() - 8f
                val maxY = max(cmd.y1, cmd.y2).toFloat() + 8f
                lx in minX..maxX && ly in minY..maxY
            }
            else -> false
        }
        if (hit) return cmd.hitId
    }
    return ""
}

@Composable
private fun resolveCanvasTone(tone: String): Color = when (tone) {
    "muted" -> MaterialTheme.colorScheme.onSurfaceVariant
    "faint" -> MaterialTheme.colorScheme.outline
    "accent" -> MaterialTheme.colorScheme.primary
    "success" -> StatusColors.Done
    "warning" -> StatusColors.Waiting
    "danger" -> MaterialTheme.colorScheme.error
    "surface" -> MaterialTheme.colorScheme.surfaceContainerLow
    "surfaceAlt" -> MaterialTheme.colorScheme.surfaceContainerHigh
    "border" -> MakoColors.cardBorder
    else -> MaterialTheme.colorScheme.onSurface
}

/**
 * Renders a sandboxed 2D vector `kind == "canvas"` plugin UIBlock node using
 * theme-token colors only, with optional pan/zoom and `hit_id` tap events.
 */
@Composable
internal fun UiCanvas(n: UiNode, events: BlockEvents, modifier: Modifier = Modifier) {
    val commands = remember(n.canvasCommandsList) { n.canvasCommandsList.take(MAX_CANVAS_COMMANDS) }
    val heightDp = when {
        n.maxHeight in 80.0..1200.0 -> n.maxHeight
        n.canvasHeight in 80.0..1200.0 -> n.canvasHeight
        else -> 220.0
    }
    var zoom by remember(n.id) { mutableFloatStateOf(1f) }
    var pan by remember(n.id) { mutableStateOf(Offset.Zero) }
    val density = LocalDensity.current
    val measurer = rememberTextMeasurer()

    val palette = mapOf(
        "" to resolveCanvasTone(""),
        "text" to resolveCanvasTone("text"),
        "ink" to resolveCanvasTone("ink"),
        "muted" to resolveCanvasTone("muted"),
        "faint" to resolveCanvasTone("faint"),
        "accent" to resolveCanvasTone("accent"),
        "success" to resolveCanvasTone("success"),
        "warning" to resolveCanvasTone("warning"),
        "danger" to resolveCanvasTone("danger"),
        "surface" to resolveCanvasTone("surface"),
        "surfaceAlt" to resolveCanvasTone("surfaceAlt"),
        "border" to resolveCanvasTone("border"),
    )
    val defaultTextStyle = MaterialTheme.typography.labelSmall

    Column(modifier.fillMaxWidth()) {
        if (n.text.isNotEmpty()) {
            Text(
                n.text,
                style = MaterialTheme.typography.bodySmall,
                color = toneColor(n.tone.ifEmpty { "muted" }),
                modifier = Modifier.padding(bottom = 6.dp),
            )
        }
        Surface(
            Modifier.fillMaxWidth(),
            shape = RoundedCornerShape(10.dp),
            color = MaterialTheme.colorScheme.surfaceContainerLow,
            border = MakoColors.cardBorderStroke,
        ) {
            Box(
                Modifier
                    .fillMaxWidth()
                    .height(heightDp.dp)
                    .clipToBounds()
                    .then(
                        if (n.canvasPan || n.canvasZoom) {
                            Modifier.pointerInput(n.id, n.canvasPan, n.canvasZoom) {
                                detectTransformGestures { _, gesturePan, gestureZoom, _ ->
                                    if (n.canvasZoom) zoom = (zoom * gestureZoom).coerceIn(MIN_CANVAS_ZOOM, MAX_CANVAS_ZOOM)
                                    if (n.canvasPan) pan += gesturePan
                                }
                            }
                        } else Modifier,
                    )
                    .pointerInput(n.id, commands, n.change, n.disabled) {
                        detectTapGestures { tap ->
                            if (n.disabled || !n.change) return@detectTapGestures
                            val scale = density.density * zoom
                            val lx = (tap.x - pan.x) / scale
                            val ly = (tap.y - pan.y) / scale
                            val hit = hitTestCanvasCommand(commands, lx, ly)
                            if (hit.isNotEmpty()) events.send(n.id, "change", hit)
                        }
                    },
            ) {
                Canvas(Modifier.fillMaxSize()) {
                    val scale = density.density * zoom
                    withTransform({
                        translate(pan.x, pan.y)
                        scale(scale, scale, pivot = Offset.Zero)
                    }) {
                        for (cmd in commands) {
                            val alpha = if (cmd.hasAlpha()) cmd.alpha.toFloat().coerceIn(0f, 1f) else 1f
                            val fillColor = cmd.fillTone.takeIf { it.isNotEmpty() }?.let { (palette[it] ?: palette.getValue("")).copy(alpha = alpha) }
                            val strokeColor = cmd.strokeTone.takeIf { it.isNotEmpty() }?.let { (palette[it] ?: palette.getValue("")).copy(alpha = alpha) }
                            val mainColor = (palette[cmd.tone] ?: palette.getValue("")).copy(alpha = alpha)
                            val sw = if (cmd.strokeWidth > 0.0) cmd.strokeWidth.toFloat() else 1.5f
                            when (cmd.op) {
                                "rect" -> {
                                    val tl = Offset(cmd.x.toFloat(), cmd.y.toFloat())
                                    val sz = Size(cmd.w.toFloat().coerceAtLeast(0f), cmd.h.toFloat().coerceAtLeast(0f))
                                    if (fillColor != null) drawRect(fillColor, tl, sz)
                                    if (strokeColor != null) drawRect(strokeColor, tl, sz, style = Stroke(sw))
                                }
                                "round_rect", "roundRect" -> {
                                    val tl = Offset(cmd.x.toFloat(), cmd.y.toFloat())
                                    val sz = Size(cmd.w.toFloat().coerceAtLeast(0f), cmd.h.toFloat().coerceAtLeast(0f))
                                    val cr = CornerRadius(cmd.r.toFloat().coerceAtLeast(0f))
                                    if (fillColor != null) drawRoundRect(fillColor, tl, sz, cr)
                                    if (strokeColor != null) drawRoundRect(strokeColor, tl, sz, cr, style = Stroke(sw))
                                }
                                "circle" -> {
                                    val c = Offset(cmd.x.toFloat(), cmd.y.toFloat())
                                    val r = cmd.r.toFloat().coerceAtLeast(0f)
                                    if (fillColor != null) drawCircle(fillColor, r, c)
                                    if (strokeColor != null) drawCircle(strokeColor, r, c, style = Stroke(sw))
                                    if (fillColor == null && strokeColor == null) drawCircle(mainColor, r, c)
                                }
                                "line" -> {
                                    drawLine(
                                        color = strokeColor ?: mainColor,
                                        start = Offset(cmd.x1.toFloat(), cmd.y1.toFloat()),
                                        end = Offset(cmd.x2.toFloat(), cmd.y2.toFloat()),
                                        strokeWidth = sw,
                                        cap = StrokeCap.Round,
                                    )
                                }
                                "bezier" -> {
                                    val p = Path().apply {
                                        moveTo(cmd.x1.toFloat(), cmd.y1.toFloat())
                                        cubicTo(
                                            cmd.cx1.toFloat(), cmd.cy1.toFloat(),
                                            cmd.cx2.toFloat(), cmd.cy2.toFloat(),
                                            cmd.x2.toFloat(), cmd.y2.toFloat(),
                                        )
                                    }
                                    drawPath(p, color = strokeColor ?: mainColor, style = Stroke(sw, cap = StrokeCap.Round))
                                }
                                "text" -> {
                                    if (cmd.text.isNotEmpty()) {
                                        val fontSize = if (cmd.size > 0.0) cmd.size.toFloat().coerceIn(8f, 48f) else 12f
                                        val style = TextStyle(
                                            color = fillColor ?: mainColor,
                                            fontSize = (fontSize / density.fontScale).sp,
                                            fontFamily = defaultTextStyle.fontFamily,
                                        )
                                        val measured = measurer.measure(cmd.text.take(200), style)
                                        drawText(measured, topLeft = Offset(cmd.x.toFloat(), cmd.y.toFloat()))
                                    }
                                }
                            }
                        }
                    }
                }
                if (n.canvasPan || n.canvasZoom) {
                    Surface(
                        Modifier.align(Alignment.TopEnd).padding(8.dp),
                        shape = RoundedCornerShape(8.dp),
                        color = MaterialTheme.colorScheme.surface.copy(alpha = 0.9f),
                        border = MakoColors.cardBorderStroke,
                    ) {
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            if (n.canvasZoom) {
                                IconButton(
                                    onClick = { zoom = (zoom * 1.25f).coerceAtMost(MAX_CANVAS_ZOOM) },
                                    modifier = Modifier.size(30.dp),
                                ) {
                                    Icon(Icons.Outlined.ZoomIn, stringResource(R.string.graph_zoom_in), Modifier.size(16.dp))
                                }
                                IconButton(
                                    onClick = { zoom = (zoom / 1.25f).coerceAtLeast(MIN_CANVAS_ZOOM) },
                                    modifier = Modifier.size(30.dp),
                                ) {
                                    Icon(Icons.Outlined.ZoomOut, stringResource(R.string.graph_zoom_out), Modifier.size(16.dp))
                                }
                            }
                            IconButton(
                                onClick = {
                                    zoom = 1f
                                    pan = Offset.Zero
                                },
                                modifier = Modifier.size(30.dp),
                            ) {
                                Icon(Icons.Outlined.CenterFocusWeak, stringResource(R.string.graph_zoom_reset), Modifier.size(16.dp))
                            }
                        }
                    }
                }
            }
        }
    }
}
