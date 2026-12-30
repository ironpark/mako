package dev.ironpark.mako.ui

import androidx.compose.animation.animateColorAsState
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.foundation.LocalIndication
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.layout.layout
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import kotlin.math.min

// The app's controls, one of each kind: a button, a link, a switch, a
// choice among a few. They are drawn smaller than a finger; what is
// touched reaches past what is drawn, as Compose has it for whatever is
// clicked.

/** How much a button asks to be pressed: the one thing to do, another, one that ends something, or one hardly there. */
internal enum class Weight { Primary, Tonal, Danger, Plain }

/** MakoButton is a button in the app's shape: its words, after an icon if it has one. */
@Composable
internal fun MakoButton(
    text: String, onClick: () -> Unit, modifier: Modifier = Modifier, weight: Weight = Weight.Primary,
    icon: ImageVector? = null, enabled: Boolean = true, small: Boolean = false,
) {
    val colors = MaterialTheme.colorScheme
    val (ground, ink) = when {
        !enabled -> colors.surfaceContainerHigh to MakoColors.faint
        weight == Weight.Primary -> colors.primary to colors.onPrimary
        weight == Weight.Tonal -> colors.surfaceContainerHighest to colors.onSurface
        weight == Weight.Danger -> colors.errorContainer to colors.error
        else -> Color.Transparent to colors.onSurfaceVariant
    }
    val touch = remember { MutableInteractionSource() }
    Row(
        modifier.pressScale(touch, enabled = enabled).height(if (small) 32.dp else 42.dp).clip(CircleShape).background(ground)
            .clickable(touch, LocalIndication.current, enabled = enabled, role = Role.Button, onClick = onClick)
            .padding(horizontal = if (small) 12.dp else 16.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp, Alignment.CenterHorizontally),
    ) {
        if (icon != null) Icon(icon, null, Modifier.size(16.dp), tint = ink)
        Text(
            text, color = ink, maxLines = 1, overflow = TextOverflow.Ellipsis,
            style = if (small) MaterialTheme.typography.labelLarge else MaterialTheme.typography.titleSmall,
        )
    }
}

/** LinkButton is what can be done of a group, said beside its heading; with a chevron where it leads somewhere. */
@Composable
internal fun LinkButton(text: String, onClick: () -> Unit, modifier: Modifier = Modifier, opens: Boolean = false) {
    Row(
        modifier.clip(MakoShapes.Inset).clickable(role = Role.Button, onClick = onClick).heightIn(min = 28.dp).padding(horizontal = 6.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        Text(
            text, style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.Medium, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1,
        )
        if (opens) Icon(MakoIcons.Chevron, null, Modifier.size(13.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

/** MakoSwitch is on in ink. Where a whole row is what is switched, onChange is null and the row says so itself. */
@Composable
internal fun MakoSwitch(on: Boolean, onChange: ((Boolean) -> Unit)?, modifier: Modifier = Modifier, enabled: Boolean = true) {
    val colors = MaterialTheme.colorScheme
    val at by animateFloatAsState(if (on) 1f else 0f, MakoMotion.SnappySpring, label = "switch")
    val track by animateColorAsState(if (on) colors.primary else colors.surfaceContainerHighest, label = "track")
    val thumb = if (on) colors.onPrimary else if (LocalMakoDark.current) colors.onSurfaceVariant else Color.White
    Box(
        modifier.size(42.dp, 25.dp).alpha(if (enabled) 1f else 0.5f).clip(CircleShape).background(track)
            .then(if (onChange == null) Modifier else Modifier.toggleable(on, enabled = enabled, role = Role.Switch, onValueChange = onChange))
            .drawBehind {
                val r = 9.5.dp.toPx()
                val edge = 3.dp.toPx() + r
                drawCircle(thumb, r, Offset(edge + (size.width - 2 * edge) * at, size.height / 2))
            },
    )
}

/** SwitchRow is a row that switches something: its name, what that means, and whether it is on. */
@Composable
internal fun SwitchRow(
    title: String, note: String, on: Boolean, modifier: Modifier = Modifier, enabled: Boolean = true, icon: ImageVector? = null, onChange: (Boolean) -> Unit,
) {
    Row(
        modifier.fillMaxWidth().toggleable(on, enabled = enabled, role = Role.Switch, onValueChange = onChange).heightIn(min = 44.dp)
            .padding(horizontal = MakoSpace.Gutter, vertical = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        if (icon != null) {
            Icon(icon, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
            Spacer(Modifier.width(MakoSpace.RowGap))
        }
        Column(Modifier.weight(1f)) {
            Text(title, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.Medium)
            if (note.isNotEmpty()) Text(note, style = MaterialTheme.typography.bodySmall, color = MakoColors.faint)
        }
        Spacer(Modifier.width(12.dp))
        MakoSwitch(on, null, enabled = enabled)
    }
}

/** PickRow is one of a sheet's choices, the one taken ticked. */
@Composable
internal fun PickRow(title: String, note: String, on: Boolean, modifier: Modifier = Modifier, onPick: () -> Unit) {
    Row(
        modifier.fillMaxWidth().selectable(on, role = Role.RadioButton, onClick = onPick).heightIn(min = 44.dp).padding(horizontal = MakoSpace.Gutter, vertical = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f)) {
            Text(title, style = MaterialTheme.typography.titleSmall, fontWeight = if (on) FontWeight.Bold else FontWeight.Medium)
            if (note.isNotEmpty()) Text(note, style = MaterialTheme.typography.bodySmall, color = MakoColors.faint)
        }
        if (on) Icon(MakoIcons.Check, null, Modifier.padding(start = 12.dp).size(18.dp))
    }
}

/** Segments is a page's few views, the one shown raised; [counts] says how much is in each, where that is worth saying, and [at] where the raised one is while a page is swiped to another. */
@Composable
internal fun Segments(labels: List<String>, chosen: Int, modifier: Modifier = Modifier, counts: List<Int> = emptyList(), at: (() -> Float)? = null, onChoose: (Int) -> Unit) {
    val colors = MaterialTheme.colorScheme
    val dark = LocalMakoDark.current
    val settled by animateFloatAsState(chosen.toFloat(), MakoMotion.SnappySpring, label = "segment")
    val raised = if (dark) SegmentThumb else Color.White
    Row(
        modifier.fillMaxWidth().clip(CircleShape).background(colors.surfaceContainerHigh).padding(4.dp).drawBehind {
            val width = size.width / labels.size
            val corner = CornerRadius(size.height / 2)
            val at = (at?.invoke() ?: settled).coerceIn(0f, labels.lastIndex.toFloat())
            if (!dark) drawRoundRect(Color.Black.copy(alpha = 0.08f), Offset(width * at, 1.dp.toPx()), Size(width, size.height), corner)
            drawRoundRect(raised, Offset(width * at, 0f), Size(width, size.height), corner)
        }.selectableGroup(),
    ) {
        labels.forEachIndexed { i, label ->
            val on = i == chosen
            Row(
                Modifier.weight(1f).height(30.dp).clip(CircleShape).selectable(on, role = Role.Tab) { onChoose(i) },
                horizontalArrangement = Arrangement.spacedBy(4.dp, Alignment.CenterHorizontally), verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    label, style = MaterialTheme.typography.bodyMedium, fontWeight = if (on) FontWeight.SemiBold else FontWeight.Medium,
                    color = if (on) colors.onSurface else MakoColors.faint, maxLines = 1,
                )
                val count = counts.getOrElse(i) { 0 }
                if (count > 0) Text("$count", style = MaterialTheme.typography.bodyMedium.tabular(), color = MakoColors.faint, maxLines = 1)
            }
        }
    }
}

private val SegmentThumb = Color(0xFF3A3A40)

/** ChoiceChip is one choice among several in a line, the one taken in ink. */
@Composable
internal fun ChoiceChip(text: String, chosen: Boolean, modifier: Modifier = Modifier, color: Color? = null, count: Int = 0, onClick: () -> Unit) {
    val colors = MaterialTheme.colorScheme
    val ink = if (chosen) colors.onPrimary else colors.onSurfaceVariant
    Row(
        modifier.height(30.dp).clip(CircleShape).background(if (chosen) colors.primary else colors.surfaceContainerHigh)
            .selectable(chosen, role = Role.RadioButton, onClick = onClick).padding(horizontal = 12.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        if (color != null) Dot(color, size = 7.dp)
        Text(
            text, style = MaterialTheme.typography.bodyMedium, color = ink, maxLines = 1,
            fontWeight = if (chosen) FontWeight.SemiBold else FontWeight.Medium,
        )
        if (count > 0) Text("$count", style = MaterialTheme.typography.bodyMedium.tabular(), color = ink.copy(alpha = 0.65f), maxLines = 1)
    }
}

/** Choice is an answer to pick: what it is, and what picking it means. */
@Composable
internal fun Choice(title: String, note: String = "", modifier: Modifier = Modifier, onClick: () -> Unit) {
    val touch = remember { MutableInteractionSource() }
    Column(
        modifier.fillMaxWidth().pressScale(touch).clip(MakoShapes.Inset).background(MaterialTheme.colorScheme.surfaceContainerHighest)
            .clickable(touch, LocalIndication.current, role = Role.Button, onClick = onClick).heightIn(min = 42.dp).padding(horizontal = 12.dp, vertical = 8.dp),
        verticalArrangement = Arrangement.Center,
    ) {
        Text(title, style = MaterialTheme.typography.titleSmall, maxLines = 2, overflow = TextOverflow.Ellipsis)
        if (note.isNotEmpty()) Text(
            note, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 2, overflow = TextOverflow.Ellipsis,
        )
    }
}

/**
 * MakoField is a field on a tone of its own, without a box or a label
 * floating over it: what it is for is its placeholder.
 */
@Composable
internal fun MakoField(
    value: String, onChange: (String) -> Unit, hint: String, modifier: Modifier = Modifier,
    singleLine: Boolean = true, maxLines: Int = if (singleLine) 1 else 6, minLines: Int = 1, enabled: Boolean = true,
    ground: Color = MaterialTheme.colorScheme.surfaceContainerHigh,
    keyboard: KeyboardOptions = KeyboardOptions.Default, actions: KeyboardActions = KeyboardActions.Default,
    visual: VisualTransformation = VisualTransformation.None,
    leading: (@Composable () -> Unit)? = null, trailing: (@Composable () -> Unit)? = null,
) {
    val colors = MaterialTheme.colorScheme
    val style = MaterialTheme.typography.bodyLarge.copy(color = colors.onSurface)
    BasicTextField(
        value, onChange, modifier.fillMaxWidth(), enabled = enabled, textStyle = style, singleLine = singleLine, maxLines = maxLines, minLines = minLines,
        keyboardOptions = keyboard, keyboardActions = actions, visualTransformation = visual, cursorBrush = SolidColor(colors.primary),
    ) { field ->
        Row(
            Modifier.clip(if (singleLine) CircleShape else MakoShapes.Inset).background(ground).heightIn(min = 42.dp)
                .padding(horizontal = if (singleLine) 12.dp else 12.dp, vertical = 8.dp),
            verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            leading?.invoke()
            Box(Modifier.weight(1f)) {
                if (value.isEmpty()) Text(hint, style = style, color = MakoColors.faint, maxLines = if (singleLine) 1 else 2, overflow = TextOverflow.Ellipsis)
                field()
            }
            trailing?.invoke()
        }
    }
}

/** ClearButton empties the search it stands in. */
@Composable
internal fun ClearButton(onClick: () -> Unit) {
    Icon(
        MakoIcons.Close, stringResource(R.string.clear_search), tint = MakoColors.faint,
        modifier = Modifier.clip(CircleShape).clickable(role = Role.Button, onClick = onClick).padding(4.dp).size(16.dp),
    )
}

/** A line over a row that is not its list's first, from where the row's text starts. */
@Composable
internal fun Modifier.lineAbove(show: Boolean = true, start: Dp = MakoSpace.Gutter + MakoSpace.Lead + MakoSpace.RowGap): Modifier {
    if (!show) return this
    val line = MakoColors.hairline
    return drawBehind {
        drawRect(line, Offset(start.toPx(), 0f), Size(size.width - start.toPx() - MakoSpace.Gutter.toPx(), MakoColors.hairlineWidth.toPx()))
    }
}

/** At most this much of the width there is, for what stands beside something longer. */
internal fun Modifier.atMost(share: Float): Modifier = layout { measurable, constraints ->
    val placed = measurable.measure(constraints.copy(minWidth = 0, maxWidth = (constraints.maxWidth * share).toInt()))
    layout(placed.width, placed.height) { placed.placeRelative(0, 0) }
}
