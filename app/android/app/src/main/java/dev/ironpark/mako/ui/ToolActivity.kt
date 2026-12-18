package dev.ironpark.mako.ui

import androidx.compose.animation.animateContentSize
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.KeyboardArrowUp
import androidx.compose.material.icons.outlined.AutoAwesome
import androidx.compose.material.icons.outlined.SwapHoriz
import androidx.compose.material.icons.outlined.Tune
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.ToolActivityLevel
import dev.ironpark.mako.v2.ChatMessage

/**
 * How a tool run renders for a given ToolActivityLevel:
 * - Expanded: every tool call shown individually (verbose)
 * - Grouped: consecutive identical tools collapsed into count pills (compact)
 * - Card: standard Mako multi-step folding card (balanced)
 * - Footer: single-line minimal footer chip, tap to expand (quiet)
 * - Hidden: suppressed unless containing an error, pending call, or focused search hit (ghost)
 */
internal enum class ToolRunPresentation {
    Expanded,
    Grouped,
    Card,
    Footer,
    Hidden,
}

internal data class CompactToolGroup(
    val name: String,
    val count: Int,
    val pending: Boolean,
    val failed: Int,
    val indices: IntRange,
)

/** Groups consecutive tool calls with the same tool/kind name for Compact mode. */
internal fun groupCompactTools(messages: List<ChatMessage>): List<CompactToolGroup> {
    if (messages.isEmpty()) return emptyList()
    val out = ArrayList<CompactToolGroup>()
    var start = 0
    while (start < messages.size) {
        val name = messages[start].tool.ifEmpty { messages[start].kind }.ifEmpty { "tool" }
        var end = start
        var pending = messages[start].pending
        var failed = if (messages[start].error) 1 else 0
        while (end + 1 < messages.size) {
            val nextName = messages[end + 1].tool.ifEmpty { messages[end + 1].kind }.ifEmpty { "tool" }
            if (nextName != name) break
            end++
            if (messages[end].pending) pending = true
            if (messages[end].error) failed++
        }
        out += CompactToolGroup(
            name = name,
            count = end - start + 1,
            pending = pending,
            failed = failed,
            indices = start..end,
        )
        start = end + 1
    }
    return out
}

/**
 * Determines how a tool run should be presented given the active ToolActivityLevel
 * and whether a search jump explicitly targeted a call inside this run.
 */
internal fun toolRunPresentation(
    turn: ChatTurn,
    level: ToolActivityLevel,
    hasFocusedTarget: Boolean,
): ToolRunPresentation {
    if (hasFocusedTarget) return ToolRunPresentation.Card
    val hasIssueOrLive = turn.messages.any { it.error || it.pending }
    return when (level) {
        ToolActivityLevel.Verbose -> ToolRunPresentation.Expanded
        ToolActivityLevel.Compact -> ToolRunPresentation.Grouped
        ToolActivityLevel.Balanced -> ToolRunPresentation.Card
        ToolActivityLevel.Quiet -> if (hasIssueOrLive) ToolRunPresentation.Card else ToolRunPresentation.Footer
        ToolActivityLevel.Ghost -> if (hasIssueOrLive) ToolRunPresentation.Card else ToolRunPresentation.Hidden
    }
}

/**
 * Escapes isolated single `~` characters outside code fences and inline code
 * spans so GFM parsers treat only `~~text~~` (double-tilde) as strikethrough,
 * matching desktop Mako's Markdown rules.
 */
internal fun escapeSingleTildes(src: String): String {
    if ('~' !in src) return src
    val out = StringBuilder(src.length + 8)
    val len = src.length
    var i = 0
    var inFence = false
    var fenceChar = '\u0000'
    var fenceLen = 0
    var atLineStart = true

    while (i < len) {
        val ch = src[i]
        if (atLineStart) {
            var j = i
            var spaces = 0
            while (j < len && src[j] == ' ' && spaces < 3) {
                j++
                spaces++
            }
            if (j < len && (src[j] == '`' || src[j] == '~')) {
                val fc = src[j]
                var k = j
                while (k < len && src[k] == fc) k++
                val run = k - j
                if (run >= 3) {
                    if (!inFence) {
                        inFence = true
                        fenceChar = fc
                        fenceLen = run
                        var lineEnd = k
                        while (lineEnd < len && src[lineEnd] != '\n') lineEnd++
                        if (lineEnd < len) lineEnd++
                        out.append(src, i, lineEnd)
                        i = lineEnd
                        atLineStart = true
                        continue
                    } else if (fc == fenceChar && run >= fenceLen) {
                        var rest = k
                        while (rest < len && (src[rest] == ' ' || src[rest] == '\t' || src[rest] == '\r')) rest++
                        if (rest == len || src[rest] == '\n') {
                            inFence = false
                            val lineEnd = if (rest < len) rest + 1 else rest
                            out.append(src, i, lineEnd)
                            i = lineEnd
                            atLineStart = true
                            continue
                        }
                    }
                }
            }
        }

        if (inFence) {
            out.append(ch)
            atLineStart = (ch == '\n')
            i++
            continue
        }

        // Preserve backslash escapes verbatim (e.g. \~).
        if (ch == '\\' && i + 1 < len) {
            out.append(ch).append(src[i + 1])
            atLineStart = (src[i + 1] == '\n')
            i += 2
            continue
        }

        // Skip inline code spans (`...`, ``...``).
        if (ch == '`') {
            var ticks = 0
            while (i + ticks < len && src[i + ticks] == '`') ticks++
            val opener = src.substring(i, i + ticks)
            val closeIdx = findClosingBackticks(src, i + ticks, ticks)
            if (closeIdx >= 0) {
                val end = closeIdx + ticks
                out.append(src, i, end)
                atLineStart = src.substring(i, end).endsWith('\n')
                i = end
                continue
            } else {
                out.append(opener)
                atLineStart = false
                i += ticks
                continue
            }
        }

        if (ch == '~') {
            var run = 0
            while (i + run < len && src[i + run] == '~') run++
            if (run == 1) {
                out.append("\\~")
            } else {
                out.append(src, i, i + run)
            }
            atLineStart = false
            i += run
            continue
        }

        out.append(ch)
        atLineStart = (ch == '\n')
        i++
    }
    return out.toString()
}

private fun findClosingBackticks(src: String, from: Int, count: Int): Int {
    var idx = from
    val len = src.length
    while (idx < len) {
        if (src[idx] == '`') {
            var run = 0
            while (idx + run < len && src[idx + run] == '`') run++
            if (run == count) return idx
            idx += run
        } else {
            idx++
        }
    }
    return -1
}

internal fun toolActivityLabelRes(level: ToolActivityLevel): Int = when (level) {
    ToolActivityLevel.Verbose -> R.string.tool_activity_verbose
    ToolActivityLevel.Compact -> R.string.tool_activity_compact
    ToolActivityLevel.Balanced -> R.string.tool_activity_balanced
    ToolActivityLevel.Quiet -> R.string.tool_activity_quiet
    ToolActivityLevel.Ghost -> R.string.tool_activity_ghost
}

internal fun toolActivityDescriptionRes(level: ToolActivityLevel): Int = when (level) {
    ToolActivityLevel.Verbose -> R.string.tool_activity_verbose_body
    ToolActivityLevel.Compact -> R.string.tool_activity_compact_body
    ToolActivityLevel.Balanced -> R.string.tool_activity_balanced_body
    ToolActivityLevel.Quiet -> R.string.tool_activity_quiet_body
    ToolActivityLevel.Ghost -> R.string.tool_activity_ghost_body
}

/** Compact chip in the chat controls row to inspect or override the active ToolActivityLevel. */
@Composable
internal fun ToolActivityChip(
    effective: ToolActivityLevel,
    overridden: Boolean,
    onSelect: (ToolActivityLevel?) -> Unit,
) {
    var open by remember { mutableStateOf(false) }
    Box {
        Surface(
            onClick = { open = true },
            shape = CircleShape,
            color = if (overridden) MaterialTheme.colorScheme.secondaryContainer else MaterialTheme.colorScheme.surfaceContainerHigh,
            border = if (overridden) BorderStroke(1.dp, MaterialTheme.colorScheme.primary.copy(alpha = 0.25f)) else null,
        ) {
            Row(
                Modifier.padding(horizontal = 10.dp, vertical = 6.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(5.dp),
            ) {
                Icon(Icons.Outlined.Tune, null, Modifier.size(14.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                Text(
                    stringResource(toolActivityLabelRes(effective)),
                    style = MaterialTheme.typography.labelMedium,
                    maxLines = 1,
                )
            }
        }
        DropdownMenu(expanded = open, onDismissRequest = { open = false }) {
            for (lvl in ToolActivityLevel.entries) {
                DropdownMenuItem(
                    text = {
                        Column {
                            Text(stringResource(toolActivityLabelRes(lvl)), fontWeight = if (lvl == effective) FontWeight.SemiBold else FontWeight.Normal)
                            Text(
                                stringResource(toolActivityDescriptionRes(lvl)),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                maxLines = 2,
                                overflow = TextOverflow.Ellipsis,
                            )
                        }
                    },
                    trailingIcon = if (lvl == effective) ({ Icon(Icons.Filled.Check, null, Modifier.size(16.dp)) }) else null,
                    onClick = {
                        open = false
                        onSelect(lvl)
                    },
                )
            }
            if (overridden) {
                HorizontalDivider(color = MakoColors.subtleDivider)
                DropdownMenuItem(
                    text = { Text(stringResource(R.string.tool_activity_reset_default)) },
                    onClick = {
                        open = false
                        onSelect(null)
                    },
                )
            }
        }
    }
}

/** Collapsible card for historical assistant reasoning (`role == "thinking"`). */
@Composable
internal fun ThinkingCard(text: String, modifier: Modifier = Modifier) {
    var expanded by rememberSaveable(text.hashCode()) { mutableStateOf(false) }
    val preview = remember(text) {
        text.lineSequence().map { it.trim() }.firstOrNull { it.isNotEmpty() }.orEmpty()
    }
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(14.dp),
        border = MakoColors.cardBorderStroke,
        modifier = modifier.fillMaxWidth(),
    ) {
        Column(Modifier.animateContentSize(animationSpec = MakoMotion.GentleIntSizeSpring)) {
            Row(
                Modifier
                    .fillMaxWidth()
                    .clickable(role = Role.Button) { expanded = !expanded }
                    .padding(horizontal = 12.dp, vertical = 9.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Icon(Icons.Outlined.AutoAwesome, null, Modifier.size(15.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                Text(
                    stringResource(R.string.chat_thought_process),
                    style = MaterialTheme.typography.labelMedium,
                    fontWeight = FontWeight.Medium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (!expanded && preview.isNotEmpty()) {
                    Text(
                        preview,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.78f),
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f),
                    )
                } else {
                    Spacer(Modifier.weight(1f))
                }
                Icon(
                    if (expanded) Icons.Filled.KeyboardArrowUp else Icons.Filled.KeyboardArrowDown,
                    null,
                    Modifier.size(18.dp),
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (expanded) {
                HorizontalDivider(color = MakoColors.subtleDivider)
                Text(
                    text.trim(),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                )
            }
        }
    }
}

/** Centered pill divider for mid-session agent handoffs (`role == "handoff"`). */
@Composable
internal fun HandoffDivider(text: String, modifier: Modifier = Modifier) {
    val label = remember(text) {
        text.trim().removePrefix("---").removeSuffix("---").trim().ifEmpty { "Handoff" }
    }
    Row(
        modifier.fillMaxWidth().padding(vertical = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        HorizontalDivider(Modifier.weight(1f), color = MakoColors.subtleDivider)
        Surface(
            color = MaterialTheme.colorScheme.surfaceContainerHigh,
            shape = CircleShape,
            border = MakoColors.cardBorderStroke,
        ) {
            Row(
                Modifier.padding(horizontal = 10.dp, vertical = 4.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(5.dp),
            ) {
                Icon(Icons.Outlined.SwapHoriz, null, Modifier.size(14.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                Text(
                    label,
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
        HorizontalDivider(Modifier.weight(1f), color = MakoColors.subtleDivider)
    }
}

/** Compact inline chip used in Quiet mode (single line per completed tool run; tap to expand). */
@Composable
internal fun QuietToolFooter(t: ChatTurn, onExpand: () -> Unit, modifier: Modifier = Modifier) {
    val names = remember(t.messages) {
        t.messages.map { it.tool.ifEmpty { it.kind } }.filter { it.isNotEmpty() }.distinct().take(3)
    }
    Surface(
        onClick = onExpand,
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = CircleShape,
        border = MakoColors.cardBorderStroke,
        modifier = modifier,
    ) {
        Row(
            Modifier.padding(horizontal = 10.dp, vertical = 5.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(6.dp),
        ) {
            Icon(Icons.Filled.Check, null, Modifier.size(13.dp), tint = MakoColors.statusInk(StatusColors.Done))
            Text(
                dotted(
                    pluralStringResource(R.plurals.tool_steps, t.messages.size, t.messages.size),
                    names.joinToString(", "),
                ),
                style = MaterialTheme.typography.labelSmall.tabular(),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            Icon(Icons.Filled.KeyboardArrowDown, null, Modifier.size(14.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

/** Compact summary pills for grouped identical consecutive tools in Compact mode. */
@OptIn(ExperimentalLayoutApi::class)
@Composable
internal fun CompactToolSummaryRow(
    groups: List<CompactToolGroup>,
    onToggleExpand: () -> Unit,
    modifier: Modifier = Modifier,
) {
    Surface(
        onClick = onToggleExpand,
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(14.dp),
        border = MakoColors.cardBorderStroke,
        modifier = modifier.fillMaxWidth(),
    ) {
        Row(
            Modifier.padding(horizontal = 10.dp, vertical = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            FlowRow(
                Modifier.weight(1f),
                horizontalArrangement = Arrangement.spacedBy(6.dp),
                verticalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                for (g in groups) {
                    val tone = when {
                        g.pending -> StatusColors.Working
                        g.failed > 0 -> StatusColors.Approval
                        else -> MaterialTheme.colorScheme.onSurfaceVariant
                    }
                    Surface(
                        color = MaterialTheme.colorScheme.surfaceContainerHigh,
                        shape = CircleShape,
                    ) {
                        Row(
                            Modifier.padding(horizontal = 8.dp, vertical = 3.dp),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(4.dp),
                        ) {
                            Text(
                                g.name,
                                style = MaterialTheme.typography.labelSmall,
                                fontFamily = FontFamily.Monospace,
                                color = if (g.failed > 0 || g.pending) MakoColors.statusInk(tone) else MaterialTheme.colorScheme.onSurface,
                                maxLines = 1,
                            )
                            if (g.count > 1) {
                                Text(
                                    "×${g.count}",
                                    style = MaterialTheme.typography.labelSmall.tabular(),
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                            }
                        }
                    }
                }
            }
            Icon(Icons.Filled.KeyboardArrowDown, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}
