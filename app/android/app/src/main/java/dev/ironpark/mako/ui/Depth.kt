package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.material3.ColorScheme
import androidx.compose.material3.LocalContentColor
import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.draw.dropShadow
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Shape
import androidx.compose.ui.graphics.shadow.Shadow
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.DpOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.zIndex

/**
 * How far something stands over the page. A card rests on it; what floats
 * is over what scrolls. On a light ground the shadow says it, on a dark one
 * the step of tone and a line of light round it, for no shadow is seen there.
 */
internal enum class Lift { Rest, Float }

/** The shadow of what is lifted: a wide soft one, and a thin one that keeps the edge. */
@Composable
internal fun Modifier.lifted(lift: Lift, shape: Shape): Modifier = if (LocalMakoDark.current) {
    border(1.dp, Color.White.copy(alpha = if (lift == Lift.Float) 0.09f else 0.05f), shape)
} else when (lift) {
    Lift.Rest -> dropShadow(shape, Shadow(radius = 12.dp, color = ShadowInk, offset = DpOffset(0.dp, 3.dp), alpha = 0.05f))
        .dropShadow(shape, Shadow(radius = 2.dp, color = ShadowInk, offset = DpOffset(0.dp, 1.dp), alpha = 0.06f))
    Lift.Float -> dropShadow(shape, Shadow(radius = 24.dp, color = ShadowInk, offset = DpOffset(0.dp, 8.dp), alpha = 0.10f))
        .dropShadow(shape, Shadow(radius = 3.dp, color = ShadowInk, offset = DpOffset(0.dp, 1.dp), alpha = 0.08f))
}

private val ShadowInk = Color(0xFF14141F)

/**
 * Raised is a surface over the page, a card or what floats: lifted, and with
 * the tones set into it a step on from its own ground.
 */
@Composable
internal fun Raised(
    modifier: Modifier = Modifier, shape: Shape = MakoShapes.Card, lift: Lift = Lift.Rest, onClick: (() -> Unit)? = null, content: @Composable () -> Unit,
) {
    val colors = raisedColors()
    Box(
        modifier.lifted(lift, shape).clip(shape).background(colors.surface)
            .then(if (onClick != null) Modifier.clickable(role = Role.Button, onClick = onClick) else Modifier),
        propagateMinConstraints = true,
    ) { OnRaised(colors, content) }
}

/** The colours of what stands over the page: its ground, and the tones set into it. */
@Composable
@ReadOnlyComposable
internal fun raisedColors(): ColorScheme = MaterialTheme.colorScheme.let {
    if (LocalMakoDark.current) it.copy(
        surface = RaisedDark, surfaceContainerLow = Color(0xFF242428), surfaceContainerHigh = Color(0xFF29292D), surfaceContainerHighest = Color(0xFF323237),
    ) else it.copy(
        surface = Color.White, surfaceContainerLow = Color(0xFFF6F6F8), surfaceContainerHigh = Color(0xFFF1F1F4), surfaceContainerHighest = Color(0xFFE9E9ED),
    )
}

private val RaisedDark = Color(0xFF1A1A1D)

@Composable
internal fun OnRaised(colors: ColorScheme = raisedColors(), content: @Composable () -> Unit) = MaterialTheme(colorScheme = colors) {
    CompositionLocalProvider(LocalContentColor provides colors.onSurface, content = content)
}

/** Under what stays while a page scrolls: what goes under it fades out, where a line would cut it off. */
@Composable
internal fun Modifier.fadesUnder(ground: Color = MaterialTheme.colorScheme.background, height: Dp = 12.dp): Modifier = zIndex(1f).drawBehind {
    val fade = height.toPx()
    drawRect(ground)
    drawRect(Brush.verticalGradient(listOf(ground, ground.copy(alpha = 0f)), startY = size.height, endY = size.height + fade), Offset(0f, size.height), Size(size.width, fade))
}
