package dev.ironpark.mako.term

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowForward
import androidx.compose.material3.Icon
import androidx.compose.material3.Text
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.mutableStateOf
import androidx.compose.ui.Alignment
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.sp
import dev.ironpark.mako.R
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import android.graphics.Typeface
import androidx.compose.ui.platform.LocalContext
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.gestures.calculateCentroidSize
import androidx.compose.foundation.gestures.calculatePan
import androidx.compose.foundation.gestures.calculateZoom
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.drawscope.drawIntoCanvas
import androidx.compose.ui.graphics.nativeCanvas
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.input.pointer.positionChanged
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.unit.dp
import com.termux.terminal.TextStyle
import com.termux.view.TerminalRenderer
import kotlin.math.floor
import kotlin.math.abs
import kotlin.math.roundToInt

/**
 * TerminalPane draws a session's screen at the session's own size, which
 * its desktop window set: the text is sized for its columns to fill the
 * width, unless textSp sets a size, in sp, to read at; onShown hears the
 * size drawn. One finger scrolls vertically, and across a screen wider
 * than the pane until its edge, past which the drag is the session's page
 * navigation's; two fingers zoom and pan. Tapped twice it goes back to
 * its size and its start, and says so to onReset.
 */
@Composable
fun TerminalPane(
    term: TermSession, modifier: Modifier = Modifier, textSp: Int = 0,
    onShown: (Int) -> Unit = {}, onReset: () -> Unit = {}, onTap: () -> Unit = {},
) {
    val frame by term.frame.collectAsState()
    val grid by term.size.collectAsState()
    val density = LocalDensity.current
    val context = LocalContext.current
    val font = remember(context) { terminalTypeface(context) }
    var zoom by remember(term) { mutableFloatStateOf(1f) }
    var panX by remember(term) { mutableFloatStateOf(0f) }
    var scroll by remember(term) { mutableFloatStateOf(0f) } // rows back into the scrollback

    BoxWithConstraints(modifier) {
        val width = constraints.maxWidth.toFloat()
        val height = constraints.maxHeight.toFloat()
        val columns = grid.cols
        val fit = remember(columns, width, density, font) { fitTextSize(width, columns, with(density) { 7.dp.toPx() }, font) }
        val base = if (textSp > 0) with(density) { textSp.sp.toPx() } else fit.toFloat()
        val size = (base * zoom).roundToInt().coerceIn(4, 96)
        val shownSp = with(density) { size.toSp().value.roundToInt() }
        LaunchedEffect(shownSp) { onShown(shownSp) }
        // A size set anew is read from the start of the lines, unzoomed.
        LaunchedEffect(textSp) { zoom = 1f; panX = 0f }
        val renderer = remember(size, font) { TerminalRenderer(size, font) }
        val maxPan = (renderer.fontWidth * columns - width).coerceAtLeast(0f)
        var panned by remember(term) { mutableStateOf(false) }
        val reset by rememberUpdatedState(onReset)
        // The gestures go on through a pinch, as the renderer changes under them.
        val current by rememberUpdatedState(renderer)
        val bound by rememberUpdatedState(maxPan)

        Canvas(
            Modifier
                .fillMaxSize()
                .pointerInput(term) {
                    detectTapGestures(
                        onTap = { onTap() },
                        onDoubleTap = { zoom = 1f; panX = 0f; scroll = 0f; reset() },
                    )
                }
                .pointerInput(term) {
                    awaitEachGesture {
                        awaitFirstDown(requireUnconsumed = false)
                        var totalPan = Offset.Zero
                        var totalZoom = 1f
                        var transforming = false
                        var owned = false
                        var across = false
                        do {
                            val event = awaitPointerEvent()
                            if (event.changes.any { it.isConsumed }) break
                            val pan = event.calculatePan()
                            val gesture = event.calculateZoom()
                            transforming = transforming || event.changes.count { it.pressed } > 1
                            totalPan += pan
                            totalZoom *= gesture
                            if (!owned) {
                                val slop = viewConfiguration.touchSlop
                                if (transforming) {
                                    val zoomMotion = abs(1 - totalZoom) * event.calculateCentroidSize(useCurrent = false)
                                    owned = totalPan.getDistance() > slop || zoomMotion > slop
                                } else if (abs(totalPan.x) > slop || abs(totalPan.y) > slop) {
                                    if (abs(totalPan.x) >= abs(totalPan.y)) {
                                        // Across a wider screen until its edge; past it, and on one that fits, the pager's.
                                        val room = if (totalPan.x < 0) panX < bound - 0.5f else panX > 0.5f
                                        if (!room) break
                                        across = true
                                    }
                                    owned = true
                                }
                            }
                            if (owned) {
                                if (transforming) {
                                    zoom = (zoom * gesture).coerceIn(0.5f, 4f)
                                    panX = (panX - pan.x).coerceIn(0f, bound)
                                } else if (across) {
                                    panX = (panX - pan.x).coerceIn(0f, bound)
                                    panned = true
                                }
                                if (!across || transforming) {
                                    val back = synchronized(term.lock) { term.emulator.screen.activeTranscriptRows }
                                    scroll = (scroll + pan.y / current.fontLineSpacing).coerceIn(0f, back.toFloat())
                                }
                                event.changes.forEach { if (it.positionChanged()) it.consume() }
                            }
                        } while (event.changes.any { it.pressed })
                    }
                }
        ) {
            frame // drawn again on each change
            drawIntoCanvas { canvas ->
                val native = canvas.nativeCanvas
                synchronized(term.lock) {
                    val emu = term.emulator
                    native.drawColor(emu.mColors.mCurrentColors[TextStyle.COLOR_INDEX_BACKGROUND])
                    val back = emu.screen.activeTranscriptRows
                    val top = -scroll.roundToInt().coerceIn(0, back)
                    // A screen taller than the pane shows its bottom, where the cursor is.
                    val over = (renderer.fontLineSpacing * emu.mRows - height).coerceAtLeast(0f)
                    native.save()
                    native.translate(-panX.coerceAtMost(maxPan), -over)
                    renderer.render(emu, native, top, -1, -1, -1, -1)
                    native.restore()
                }
            }
        }
        // Said until it is done once: there is more of the lines to the right.
        androidx.compose.animation.AnimatedVisibility(
            visible = maxPan > 1f && !panned && panX == 0f,
            enter = androidx.compose.animation.fadeIn(), exit = androidx.compose.animation.fadeOut(),
            modifier = Modifier.align(Alignment.BottomCenter).padding(bottom = 12.dp),
        ) {
            Row(
                Modifier.background(Color(0xEB27272A), RoundedCornerShape(15.dp)).padding(start = 10.dp, end = 12.dp).heightIn(min = 30.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Icon(Icons.AutoMirrored.Filled.ArrowForward, null, Modifier.size(14.dp), tint = Color(0xFFE4E4E7))
                Spacer(Modifier.width(6.dp))
                Text(
                    stringResource(R.string.terminal_pan_hint), color = Color(0xFFE4E4E7),
                    fontSize = 12.sp, fontWeight = FontWeight.Medium, maxLines = 1,
                )
            }
        }
    }
}

/** The text size whose cells lay columns across width, no smaller than min. */
private fun fitTextSize(width: Float, columns: Int, min: Float, font: Typeface): Int {
    val perPixel = cell(100f, font).width / 100f
    return floor(width / columns / perPixel).toInt().coerceAtLeast(min.roundToInt())
}
