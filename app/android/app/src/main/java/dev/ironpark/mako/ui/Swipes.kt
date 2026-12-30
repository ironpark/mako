package dev.ironpark.mako.ui

import androidx.compose.animation.animateColorAsState
import androidx.compose.animation.core.Animatable
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.foundation.background
import androidx.compose.foundation.gestures.detectHorizontalDragGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.scale
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.RectangleShape
import androidx.compose.ui.graphics.Shape
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.nestedscroll.NestedScrollConnection
import androidx.compose.ui.input.nestedscroll.NestedScrollSource
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.Velocity
import androidx.compose.ui.unit.dp
import kotlin.math.abs
import kotlin.math.roundToInt
import kotlinx.coroutines.launch

/** What letting go of a swiped row does: how it is told, and in which status's colour. */
internal class SwipeAct(val label: String, val icon: ImageVector, val status: Color, val act: () -> Unit)

/** How far a row is swiped before letting go does it. */
private val SwipeDistance = 92.dp

/**
 * SwipeRow does one thing by a swipe to the right and another by one to the
 * left, naming under the finger what letting go there does. The row comes
 * back where it was: it leaves the list by what was done, not by being thrown
 * off it. A side with nothing to do gives way a little, and no more.
 */
@Composable
internal fun SwipeRow(right: SwipeAct?, left: SwipeAct?, modifier: Modifier = Modifier, shape: Shape = RectangleShape, content: @Composable () -> Unit) {
    val offset = remember { Animatable(0f) }
    val scope = rememberCoroutineScope()
    val haptic = LocalHapticFeedback.current
    val toRight by rememberUpdatedState(right)
    val toLeft by rememberUpdatedState(left)
    val distance = with(LocalDensity.current) { SwipeDistance.toPx() }
    Box(
        if (right == null && left == null) modifier else modifier.pointerInput(Unit) {
            fun settle(answer: Boolean) {
                val at = offset.value
                scope.launch { offset.animateTo(0f, MakoMotion.SnappySpring) }
                if (answer && abs(at) >= distance) (if (at > 0) toRight else toLeft)?.act?.invoke()
            }
            detectHorizontalDragGestures(onDragEnd = { settle(true) }, onDragCancel = { settle(false) }) { change, amount ->
                change.consume()
                val before = offset.value
                val side = before + amount
                val does = if (side > 0) toRight else toLeft
                // Past where it does it, and where it does nothing, it resists.
                val gives = if (does == null) 0.12f else if (abs(before) > distance && amount * before > 0) 0.3f else 1f
                val now = before + amount * gives
                if (does != null && abs(before) < distance && abs(now) >= distance) haptic.performHapticFeedback(HapticFeedbackType.GestureThresholdActivate)
                scope.launch { offset.snapTo(now) }
            }
        },
    ) {
        val at = offset.value
        val does = if (at > 0) right else left
        if (at != 0f && does != null) {
            val ready = abs(at) >= distance
            val ground by animateColorAsState(MakoColors.statusFill(does.status).copy(alpha = if (ready) 1f else 0.16f), MakoMotion.fastTween(), label = "swipe")
            val grown by animateFloatAsState(if (ready) 1f else 0.85f, MakoMotion.SnappySpring, label = "swipe")
            val ink = if (ready) (if (LocalMakoDark.current) Color.Black else Color.White) else MakoColors.statusInk(does.status)
            Row(
                Modifier.matchParentSize().clip(shape).background(ground).padding(horizontal = MakoSpace.Gutter),
                verticalAlignment = Alignment.CenterVertically, horizontalArrangement = if (at > 0) Arrangement.Start else Arrangement.End,
            ) {
                Icon(does.icon, null, Modifier.size(18.dp).scale(grown), tint = ink)
                Spacer(Modifier.width(8.dp))
                Text(does.label, color = ink, style = MaterialTheme.typography.titleSmall)
            }
        }
        Box(Modifier.offset { IntOffset(offset.value.roundToInt(), 0) }) { content() }
    }
}

/** What scrolls sideways within a page that is itself swiped keeps its swipes, at its ends too. */
internal val SidewaysBoundary = object : NestedScrollConnection {
    override fun onPostScroll(consumed: Offset, available: Offset, source: NestedScrollSource): Offset = Offset(available.x, 0f)
    override suspend fun onPostFling(consumed: Velocity, available: Velocity): Velocity = Velocity(available.x, 0f)
}
