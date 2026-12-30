package dev.ironpark.mako.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.asPaddingValues
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBars
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.layout.wrapContentHeight
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.text.TextAutoSize
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.TransformOrigin
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.graphics.lerp
import androidx.compose.ui.layout.layout
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.lerp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.zIndex
import dev.ironpark.mako.R

/** How tall a tab's header is as it opens, and once the tab has gone on under it. */
private val HeaderTall = 64.dp
private val HeaderShort = 48.dp

/** How far a tab scrolls until its header is at its shortest. Its first line is taller than that. */
internal val HeaderRange = 28.dp

/** What a tab leaves over its first line for the header that stands over it. */
@Composable
internal fun underHeader(): Dp = HeaderTall + WindowInsets.statusBars.asPaddingValues().calculateTopPadding()

/** A tab's own margins: what stands over it and under it. */
@Composable
internal fun tabPadding(): PaddingValues = PaddingValues(top = underHeader(), bottom = MakoSpace.UnderBar)

/** How far a list has gone on under its header, from 0 to 1. */
internal fun LazyListState.under(range: Float): Float = if (firstVisibleItemIndex > 0) 1f else (firstVisibleItemScrollOffset / range).coerceIn(0f, 1f)

/**
 * TabHeader is what a tab comes to in a few words, a line on it, and what the
 * tab is searched or added to by, all in one bar over it. As the tab goes on
 * under it the line leaves, the words shrink, and the bar lifts off the page.
 * [onTitle] opens what the words are of, as the space they are told from.
 */
@Composable
internal fun TabHeader(
    title: String, note: String, scrolled: () -> Float, modifier: Modifier = Modifier,
    lead: String = "", onTitle: (() -> Unit)? = null, actions: @Composable RowScope.() -> Unit = {},
) {
    val ground = MaterialTheme.colorScheme.background
    val dark = LocalMakoDark.current
    val line = MakoColors.hairline
    Row(
        modifier.fillMaxWidth().zIndex(1f).drawBehind {
            val at = scrolled()
            drawRect(ground)
            if (at > 0f) {
                val fall = 10.dp.toPx()
                if (!dark) drawRect(
                    Brush.verticalGradient(listOf(Color.Black.copy(alpha = 0.05f * at), Color.Transparent), startY = size.height, endY = size.height + fall),
                    Offset(0f, size.height), Size(size.width, fall),
                )
                drawRect(line, Offset(0f, size.height - 1f), Size(size.width, 1f), alpha = at)
            }
        }.statusBarsPadding().layout { measurable, constraints ->
            val height = lerp(HeaderTall, HeaderShort, scrolled()).roundToPx()
            val placed = measurable.measure(constraints.copy(minHeight = height, maxHeight = height))
            layout(placed.width, height) { placed.place(0, 0) }
        }.padding(start = MakoSpace.Gutter, end = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        val words = Modifier.weight(1f).fillMaxHeight()
        val alone = note.isEmpty() && lead.isEmpty()
        Box(if (onTitle == null) words else words.clickable(remember { MutableInteractionSource() }, null, role = Role.DropdownList, onClick = onTitle)) {
            val scale = MaterialTheme.typography.headlineMedium
            Text(
                title, maxLines = 1, softWrap = false, overflow = TextOverflow.Ellipsis, style = scale,
                autoSize = TextAutoSize.StepBased(minFontSize = 16.sp, maxFontSize = scale.fontSize, stepSize = 1.sp),
                modifier = Modifier.height(32.dp).wrapContentHeight().graphicsLayer {
                    val at = scrolled()
                    val to = 1f - 0.28f * at
                    transformOrigin = TransformOrigin(0f, 0.5f)
                    scaleX = to
                    scaleY = to
                    translationY = lerp(if (alone) 16.dp else 6.dp, 8.dp, at).toPx()
                }.semantics { heading() },
            )
            Row(
                Modifier.graphicsLayer {
                    translationY = 39.dp.toPx() - 7.dp.toPx() * scrolled()
                    alpha = (1f - 2f * scrolled()).coerceAtLeast(0f)
                },
                verticalAlignment = Alignment.CenterVertically,
            ) {
                val style = MaterialTheme.typography.bodyMedium
                if (lead.isNotEmpty()) {
                    Text(lead, style = style, fontWeight = FontWeight.SemiBold, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.widthIn(max = 120.dp))
                    if (onTitle != null) Icon(MakoIcons.Down, null, Modifier.padding(start = 4.dp).size(12.dp), tint = MakoColors.faint)
                    if (note.isNotEmpty()) Text(" · ", style = style, color = MakoColors.faint)
                }
                Text(note, style = style, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
        }
        Spacer(Modifier.width(8.dp))
        actions()
    }
}

/**
 * ScreenBar is the bar over every page but the four tabs: the way back, what
 * leads the page where it is of one thing, its name over a line on it, and
 * what is done with it. [onTitle] opens what the page may be changed to. A
 * transparent [ground] is that of what the bar is set in.
 */
@Composable
internal fun ScreenBar(
    title: String, onBack: () -> Unit, modifier: Modifier = Modifier, note: String = "", back: String = stringResource(R.string.back), marked: Boolean = false,
    lead: (@Composable () -> Unit)? = null, onTitle: (() -> Unit)? = null, titleAction: String? = null,
    ground: Color = MaterialTheme.colorScheme.background,
    under: @Composable () -> Unit = { if (note.isNotEmpty()) BarNote(note) }, actions: @Composable RowScope.() -> Unit = {},
) {
    Row(
        modifier.fillMaxWidth().then(if (ground == Color.Transparent) Modifier else Modifier.fadesUnder(ground))
            .statusBarsPadding().height(52.dp).padding(horizontal = 4.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        CircleIconButton(MakoIcons.Back, back, onBack, marked = marked)
        val words = Modifier.weight(1f)
        Row(
            if (onTitle == null) words else words.clip(MakoShapes.Inset).clickable(role = Role.Button, onClickLabel = titleAction, onClick = onTitle).height(44.dp).padding(horizontal = 4.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            if (lead != null) {
                lead()
                Spacer(Modifier.width(8.dp))
            }
            Column(Modifier.weight(1f, fill = false)) {
                Text(
                    title, maxLines = 1, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleMedium.copy(fontSize = 16.sp),
                    modifier = Modifier.semantics { heading() },
                )
                under()
            }
            if (onTitle != null) Icon(MakoIcons.Down, null, Modifier.padding(start = 6.dp).size(14.dp), tint = MakoColors.faint)
        }
        actions()
    }
}

@Composable
private fun BarNote(text: String) = Text(
    text, style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
)
