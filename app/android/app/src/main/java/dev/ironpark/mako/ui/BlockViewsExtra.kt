package dev.ironpark.mako.ui

import androidx.compose.animation.core.RepeatMode
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Close
import androidx.compose.material.icons.outlined.MoreVert
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Slider
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TriStateCheckbox
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.state.ToggleableState
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.blocks.BlockForm
import dev.ironpark.mako.v2.UiBadge
import dev.ironpark.mako.v2.UiNode
import kotlin.math.abs
import kotlin.math.roundToInt
import kotlin.math.roundToLong

/** Renders a compact inline row of `UiBadge` tags (revision 46+). */
@Composable
internal fun UiBadgesRow(badges: List<UiBadge>, modifier: Modifier = Modifier) {
    if (badges.isEmpty()) return
    Row(
        modifier,
        horizontalArrangement = Arrangement.spacedBy(4.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        for (b in badges) {
            UiBadgeChip(b)
        }
    }
}

@Composable
internal fun UiBadgeChip(badge: UiBadge) {
    val accent = toneColor(badge.tone.ifEmpty { "muted" })
    val (bg, fg, border) = when (badge.variant) {
        "solid" -> Triple(accent, MaterialTheme.colorScheme.surface, null)
        "outline" -> Triple(Color.Transparent, accent, BorderStroke(MakoColors.hairlineWidth, accent.copy(alpha = 0.6f)))
        "mono" -> Triple(
            MaterialTheme.colorScheme.surfaceContainerHighest,
            if (badge.tone.isNotEmpty()) accent else MaterialTheme.colorScheme.onSurfaceVariant,
            MakoColors.cardBorderStroke,
        )
        else -> Triple(accent.copy(alpha = 0.14f), accent, null) // "soft" or ""
    }
    Surface(
        shape = RoundedCornerShape(6.dp),
        color = bg,
        border = border,
    ) {
        Row(
            Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(3.dp),
        ) {
            if (badge.icon.isNotEmpty()) {
                Icon(blockIcon(badge.icon), null, Modifier.size(11.dp), tint = fg)
            }
            if (badge.text.isNotEmpty()) {
                Text(
                    badge.text,
                    style = MaterialTheme.typography.labelSmall,
                    fontFamily = if (badge.variant == "mono") FontFamily.Monospace else null,
                    fontWeight = FontWeight.Medium,
                    color = fg,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
    }
}

/** Formats a slider value cleanly (integer when step is a whole number). */
internal fun formatSliderValue(value: Double, step: Double): String {
    if (!value.isFinite()) return "0"
    if (step >= 1.0 && abs(step - step.roundToLong().toDouble()) < 1e-9) {
        return value.roundToLong().toString()
    }
    val rounded = (value * 100.0).roundToLong() / 100.0
    return if (abs(rounded - rounded.roundToLong().toDouble()) < 1e-9) {
        rounded.roundToLong().toString()
    } else {
        rounded.toString()
    }
}

/** Converts a UiNode `check` string (`"on"`, `"off"`, `"mixed"`) to [ToggleableState]. */
internal fun checkToToggleState(check: String, checked: Boolean): ToggleableState = when (check) {
    "on" -> ToggleableState.On
    "mixed" -> ToggleableState.Indeterminate
    "off" -> ToggleableState.Off
    else -> if (checked) ToggleableState.On else ToggleableState.Off
}

/** Computes the next `"on"` / `"off"` value when toggling a tri-state checkbox. */
internal fun nextCheckState(current: ToggleableState): String =
    if (current == ToggleableState.On) "off" else "on"

/** Tri-state checkbox node for `kind == "checkbox"` (revision 46). */
@Composable
internal fun UiCheckbox(n: UiNode, form: BlockForm, events: BlockEvents, modifier: Modifier) {
    val raw = form.value(n)
    val state = checkToToggleState(raw.ifEmpty { n.check }, n.checked)
    Row(
        modifier
            .fillMaxWidth()
            .clickable(enabled = !n.disabled) {
                val next = nextCheckState(state)
                form.set(n.id, next)
                events.send(n.id, "check", next)
            }
            .padding(vertical = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        TriStateCheckbox(
            state = state,
            onClick = null,
            enabled = !n.disabled,
        )
        if (n.text.isNotEmpty()) {
            Text(
                n.text,
                style = MaterialTheme.typography.bodyMedium,
                color = toneColor(n.tone),
                modifier = Modifier.weight(1f),
            )
        }
        if (n.badgesCount > 0) UiBadgesRow(n.badgesList)
    }
}

/** Dropdown action menu for `kind == "menu"` (non-context variant, revision 46). */
@Composable
internal fun UiMenu(n: UiNode, events: BlockEvents, modifier: Modifier) {
    var expanded by remember(n.id) { mutableStateOf(false) }
    Box(modifier) {
        if (n.text.isNotEmpty()) {
            OutlinedButton(
                onClick = { expanded = true },
                enabled = !n.disabled,
                border = MakoColors.cardBorderStroke,
            ) {
                if (n.icon.isNotEmpty()) {
                    Icon(blockIcon(n.icon), null, Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                }
                Text(n.text, maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
        } else {
            IconButton(onClick = { expanded = true }, enabled = !n.disabled, modifier = Modifier.size(34.dp)) {
                Icon(
                    if (n.icon.isNotEmpty()) blockIcon(n.icon) else Icons.Outlined.MoreVert,
                    contentDescription = n.placeholder.ifEmpty { stringResource(R.string.menu) },
                    modifier = Modifier.size(18.dp),
                    tint = toneColor(n.tone.ifEmpty { "muted" }),
                )
            }
        }
        DropdownMenu(expanded = expanded, onDismissRequest = { expanded = false }) {
            n.childrenList.forEach { item ->
                if (item.kind == "divider") {
                    HorizontalDivider()
                } else {
                    DropdownMenuItem(
                        text = {
                            Text(
                                item.text,
                                color = if (item.tone.isNotEmpty()) toneColor(item.tone) else MaterialTheme.colorScheme.onSurface,
                            )
                        },
                        leadingIcon = if (item.icon.isNotEmpty()) ({
                            Icon(blockIcon(item.icon), null, Modifier.size(16.dp), tint = toneColor(item.tone.ifEmpty { "muted" }))
                        }) else null,
                        enabled = !item.disabled,
                        onClick = {
                            expanded = false
                            events.send(item.id, "tap", item.value)
                        },
                    )
                }
            }
        }
    }
}

/** Modal dialog node for `kind == "dialog"` (revision 46). */
@Composable
internal fun UiDialog(n: UiNode, form: BlockForm, events: BlockEvents) {
    AlertDialog(
        onDismissRequest = {
            if (n.change) events.send(n.id, "change", "close")
            else if (n.tap) events.send(n.id, "tap", "close")
        },
        title = if (n.text.isNotEmpty()) ({ Text(n.text) }) else null,
        text = {
            Column(
                Modifier.fillMaxWidth().verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                if (n.placeholder.isNotEmpty()) {
                    Text(n.placeholder, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
                n.childrenList.forEach { c ->
                    key(c.id) { UiTree(c, form, events) }
                }
            }
        },
        confirmButton = {
            TextButton(onClick = {
                if (n.change) events.send(n.id, "change", "close")
                else if (n.tap) events.send(n.id, "tap", "close")
            }) { Text(stringResource(R.string.close)) }
        },
    )
}

/** Unified colored diff viewer for `kind == "diff"` (revision 49). */
@Composable
internal fun UiDiff(n: UiNode, events: BlockEvents, modifier: Modifier) {
    val lines = n.diffLinesList
    val added = remember(lines) { lines.count { it.op == "+" } }
    val removed = remember(lines) { lines.count { it.op == "-" } }
    val title = n.text.ifEmpty {
        when {
            n.diffFrom.isNotEmpty() && n.diffTo.isNotEmpty() -> "${n.diffFrom} → ${n.diffTo}"
            else -> n.diffTo.ifEmpty { n.diffFrom }
        }
    }
    var selectedLine by remember(n.id) { mutableIntStateOf(-1) }
    val mono = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace)

    Surface(
        modifier = modifier.fillMaxWidth(),
        shape = RoundedCornerShape(10.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
    ) {
        Column(Modifier.fillMaxWidth()) {
            Row(
                Modifier
                    .fillMaxWidth()
                    .background(MaterialTheme.colorScheme.surfaceContainerHigh)
                    .padding(horizontal = 10.dp, vertical = 6.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Text(
                    title.ifEmpty { stringResource(R.string.diff) },
                    style = MaterialTheme.typography.labelMedium,
                    fontFamily = FontFamily.Monospace,
                    fontWeight = FontWeight.Medium,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f),
                )
                if (added > 0) {
                    Text("+$added", style = MaterialTheme.typography.labelSmall, fontFamily = FontFamily.Monospace, color = StatusColors.Done)
                }
                if (removed > 0) {
                    Text("-$removed", style = MaterialTheme.typography.labelSmall, fontFamily = FontFamily.Monospace, color = MaterialTheme.colorScheme.error)
                }
            }
            HorizontalDivider(color = MakoColors.subtleDivider)
            if (lines.isEmpty()) {
                Text(
                    n.placeholder.ifEmpty { stringResource(R.string.diff_empty) },
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(12.dp),
                )
            } else {
                val maxH = if (n.maxHeight in 80.0..800.0) n.maxHeight.dp else 320.dp
                Column(
                    Modifier
                        .fillMaxWidth()
                        .heightIn(max = maxH)
                        .verticalScroll(rememberScrollState())
                        .horizontalScroll(rememberScrollState())
                        .padding(vertical = 4.dp),
                ) {
                    lines.forEachIndexed { idx, l ->
                        val bg = when {
                            idx == selectedLine -> MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.45f)
                            l.op == "+" -> Color(0x2834C759)
                            l.op == "-" -> Color(0x28FF3B30)
                            l.op == "@" -> MaterialTheme.colorScheme.surfaceContainerHigh
                            else -> Color.Transparent
                        }
                        val fg = when (l.op) {
                            "+" -> StatusColors.Done
                            "-" -> MaterialTheme.colorScheme.error
                            "@" -> MaterialTheme.colorScheme.primary
                            else -> MaterialTheme.colorScheme.onSurface
                        }
                        val lineNo = when {
                            l.op == "@" -> "   "
                            l.newLine > 0 -> l.newLine.toString().padStart(4)
                            l.oldLine > 0 -> l.oldLine.toString().padStart(4)
                            else -> "    "
                        }
                        Text(
                            "$lineNo ${l.op} ${l.text}",
                            style = mono,
                            color = fg,
                            softWrap = false,
                            modifier = Modifier
                                .fillMaxWidth()
                                .background(bg)
                                .then(
                                    if (!n.disabled && n.change) Modifier.clickable {
                                        selectedLine = idx
                                        events.send(n.id, "change", idx.toString())
                                    } else Modifier,
                                )
                                .padding(horizontal = 8.dp, vertical = 1.dp),
                        )
                    }
                }
            }
        }
    }
}

/** Semantic callout banner for `kind == "alert"` (revision 49). */
@Composable
internal fun UiAlert(n: UiNode, form: BlockForm, events: BlockEvents, modifier: Modifier) {
    val tone = n.tone.ifEmpty { "accent" }
    val accent = toneColor(tone)
    val iconName = n.icon.ifEmpty {
        when (tone) {
            "success" -> "circle-check"
            "warning" -> "triangle-alert"
            "danger" -> "circle-alert"
            else -> "info"
        }
    }
    val (bg, border, fg) = when (n.variant) {
        "solid" -> Triple(accent, null, MaterialTheme.colorScheme.surface)
        "outline" -> Triple(Color.Transparent, BorderStroke(1.dp, accent), MaterialTheme.colorScheme.onSurface)
        else -> Triple(accent.copy(alpha = 0.12f), BorderStroke(MakoColors.hairlineWidth, accent.copy(alpha = 0.4f)), MaterialTheme.colorScheme.onSurface)
    }
    val bodyText = n.value.ifEmpty { n.placeholder }

    Surface(
        modifier = modifier.fillMaxWidth(),
        shape = RoundedCornerShape(10.dp),
        color = bg,
        border = border,
    ) {
        Row(
            Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
            verticalAlignment = Alignment.Top,
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            Icon(blockIcon(iconName), null, Modifier.padding(top = 2.dp).size(16.dp), tint = if (n.variant == "solid") fg else accent)
            Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                if (n.text.isNotEmpty()) {
                    Text(n.text, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold, color = fg)
                }
                if (bodyText.isNotEmpty()) {
                    Text(
                        bodyText,
                        style = MaterialTheme.typography.bodySmall,
                        color = if (n.variant == "solid") fg.copy(alpha = 0.9f) else MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                val visibleKids = n.childrenList.filterNot { it.kind == "menu" && it.variant == "context" }
                if (visibleKids.isNotEmpty()) {
                    Row(
                        Modifier.padding(top = 4.dp),
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        visibleKids.forEach { c -> key(c.id) { UiTree(c, form, events, inLine = true) } }
                    }
                }
            }
            if (n.change && !n.disabled) {
                IconButton(onClick = { events.send(n.id, "change", "dismiss") }, modifier = Modifier.size(28.dp)) {
                    Icon(Icons.Outlined.Close, stringResource(R.string.dismiss), Modifier.size(16.dp), tint = fg)
                }
            }
        }
    }
}

/** Centered empty state placeholder for `kind == "empty"` (revision 49). */
@Composable
internal fun UiEmpty(n: UiNode, form: BlockForm, events: BlockEvents, modifier: Modifier) {
    val desc = n.value.ifEmpty { n.placeholder }
    Column(
        modifier.fillMaxWidth().padding(horizontal = 20.dp, vertical = 24.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        Icon(
            blockIcon(n.icon.ifEmpty { "info" }),
            contentDescription = null,
            modifier = Modifier.size(28.dp),
            tint = toneColor(n.tone.ifEmpty { "faint" }),
        )
        if (n.text.isNotEmpty()) {
            Text(n.text, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.Medium)
        }
        if (desc.isNotEmpty()) {
            Text(desc, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
        val visibleKids = n.childrenList.filterNot { it.kind == "menu" && it.variant == "context" }
        if (visibleKids.isNotEmpty()) {
            Row(
                Modifier.padding(top = 6.dp),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                visibleKids.forEach { c -> key(c.id) { UiTree(c, form, events, inLine = true) } }
            }
        }
    }
}

/** KPI metric card for `kind == "stat"` (revision 49). */
@Composable
internal fun UiStat(n: UiNode, events: BlockEvents, modifier: Modifier) {
    val valStyle = when (n.size) {
        "small" -> MaterialTheme.typography.titleMedium
        "large" -> MaterialTheme.typography.headlineMedium
        else -> MaterialTheme.typography.headlineSmall
    }
    Surface(
        modifier = modifier
            .fillMaxWidth()
            .then(if (n.tap && !n.disabled) Modifier.clickable { events.send(n.id, "tap", "") } else Modifier),
        shape = RoundedCornerShape(10.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
    ) {
        Column(Modifier.padding(horizontal = 12.dp, vertical = 10.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                if (n.icon.isNotEmpty()) {
                    Icon(blockIcon(n.icon), null, Modifier.size(14.dp), tint = toneColor(n.tone.ifEmpty { "muted" }))
                }
                Text(
                    n.text,
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f),
                )
                if (n.badgesCount > 0) UiBadgesRow(n.badgesList)
            }
            Text(
                n.value,
                style = valStyle.tabular(),
                fontWeight = FontWeight.SemiBold,
                color = if (n.tone.isNotEmpty()) toneColor(n.tone) else MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            if (n.placeholder.isNotEmpty()) {
                Text(
                    n.placeholder,
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
    }
}

/** Radio option group for `kind == "radio"` (revision 49). */
@OptIn(ExperimentalLayoutApi::class)
@Composable
internal fun UiRadio(n: UiNode, form: BlockForm, events: BlockEvents, modifier: Modifier) {
    val current = form.value(n)
    Column(modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(4.dp)) {
        if (n.text.isNotEmpty()) {
            Text(n.text, style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
        val itemView: @Composable (String) -> Unit = { opt ->
            val selected = opt == current
            Row(
                Modifier
                    .clip(RoundedCornerShape(8.dp))
                    .clickable(enabled = !n.disabled) {
                        form.set(n.id, opt)
                        if (n.change) events.send(n.id, "change", opt)
                    }
                    .padding(end = 8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                RadioButton(selected = selected, onClick = null, enabled = !n.disabled)
                Spacer(Modifier.width(4.dp))
                Text(opt, style = MaterialTheme.typography.bodyMedium)
            }
        }
        if (n.direction == "horizontal") {
            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                n.optionsList.forEach { itemView(it) }
            }
        } else {
            Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
                n.optionsList.forEach { itemView(it) }
            }
        }
    }
}

/** Numeric horizontal slider for `kind == "slider"` (revision 49). */
@Composable
internal fun UiSlider(n: UiNode, form: BlockForm, events: BlockEvents, modifier: Modifier) {
    val lo = if (n.max > n.min) n.min else 0.0
    val hi = if (n.max > n.min) n.max else 100.0
    val step = if (n.step > 0.0) n.step else 0.0
    val raw = form.value(n)
    val current = raw.toDoubleOrNull()?.takeIf { it.isFinite() }?.coerceIn(lo, hi) ?: lo
    val stepsCount = if (step > 0.0 && hi > lo) (((hi - lo) / step).roundToInt() - 1).coerceIn(0, 200) else 0

    Column(modifier.fillMaxWidth()) {
        if (n.text.isNotEmpty()) {
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Text(
                    n.text,
                    style = MaterialTheme.typography.labelMedium,
                    modifier = Modifier.weight(1f),
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                Text(
                    formatSliderValue(current, step),
                    style = MaterialTheme.typography.labelSmall.tabular(),
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
        Slider(
            value = current.toFloat(),
            onValueChange = { v ->
                form.set(n.id, formatSliderValue(v.toDouble().coerceIn(lo, hi), step))
            },
            onValueChangeFinished = {
                if (n.change) events.send(n.id, "change", form.value(n))
            },
            valueRange = lo.toFloat()..hi.toFloat(),
            steps = stepsCount,
            enabled = !n.disabled,
        )
    }
}

/** Keyboard shortcut cap(s) for `kind == "kbd"` (revision 49). */
@Composable
internal fun UiKbd(n: UiNode, modifier: Modifier) {
    val keys = if (n.optionsCount > 0) n.optionsList else listOf(n.text).filter { it.isNotEmpty() }
    Row(modifier, horizontalArrangement = Arrangement.spacedBy(4.dp), verticalAlignment = Alignment.CenterVertically) {
        for (k in keys) {
            Surface(
                shape = RoundedCornerShape(5.dp),
                color = MaterialTheme.colorScheme.surfaceContainerHigh,
                border = MakoColors.cardBorderStroke,
            ) {
                Text(
                    k,
                    style = MaterialTheme.typography.labelSmall,
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                )
            }
        }
    }
}

/** Pulsing loading placeholder for `kind == "skeleton"` (revision 49). */
@Composable
internal fun UiSkeleton(n: UiNode, modifier: Modifier) {
    val transition = rememberInfiniteTransition(label = "skeletonPulse")
    val alpha by transition.animateFloat(
        initialValue = 0.35f,
        targetValue = 0.75f,
        animationSpec = infiniteRepeatable(tween(900), RepeatMode.Reverse),
        label = "skeletonAlpha",
    )
    val color = MaterialTheme.colorScheme.surfaceContainerHighest
    when (n.variant) {
        "circle" -> {
            val d = when (n.size) {
                "small" -> 22.dp
                "large" -> 44.dp
                else -> 32.dp
            }
            Box(modifier.size(d).clip(CircleShape).background(color).alpha(alpha))
        }
        "rect" -> {
            val h = when {
                n.maxHeight > 0 -> n.maxHeight.dp
                n.size == "small" -> 40.dp
                n.size == "large" -> 120.dp
                else -> 72.dp
            }
            Box(modifier.fillMaxWidth().height(h).clip(RoundedCornerShape(8.dp)).background(color).alpha(alpha))
        }
        else -> {
            val h = when {
                n.maxHeight > 0 -> n.maxHeight.dp
                n.size == "small" -> 11.dp
                n.size == "large" -> 18.dp
                else -> 14.dp
            }
            Box(modifier.fillMaxWidth(0.75f).height(h).clip(RoundedCornerShape(6.dp)).background(color).alpha(alpha))
        }
    }
}

/** Spacer node for `kind == "spacer"` (revision 49). */
@Composable
internal fun UiSpacer(n: UiNode, modifier: Modifier) {
    if (n.gap > 0.0) {
        Spacer(modifier.size(n.gap.dp))
    } else {
        Spacer(modifier.size(8.dp))
    }
}
