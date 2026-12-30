package dev.ironpark.mako.ui

import androidx.compose.animation.animateContentSize
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.ToolActivityLevel
import dev.ironpark.mako.v2.ChatMessage
import kotlin.math.min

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

/** ToolActivitySheet picks how much of its tools' work a conversation shows, for this one alone, or as the app's settings say. */
@Composable
internal fun ToolActivitySheet(level: ToolActivityLevel, overridden: Boolean, onPick: (ToolActivityLevel?) -> Unit, onDismiss: () -> Unit) {
    Sheet(onDismiss, stringResource(R.string.settings_tool_activity), stringResource(R.string.tool_activity_here)) {
        ToolActivityLevel.entries.forEachIndexed { i, l ->
            PickRow(stringResource(toolActivityLabelRes(l)), stringResource(toolActivityDescriptionRes(l)), l == level, Modifier.lineAbove(i > 0, MakoSpace.Gutter)) { onPick(l) }
        }
        if (overridden) ActionRow(MakoIcons.Undo, stringResource(R.string.tool_activity_reset_default), modifier = Modifier.lineAbove(start = MakoSpace.Gutter)) { onPick(null) }
    }
}

/**
 * QuietHead is a line of the conversation that folds what is under it: what
 * it is, a word on what is in it, and whether it is open. It has no ground of
 * its own, for what an agent did is read past more often than read.
 */
@Composable
internal fun QuietHead(
    title: String, note: String, open: Boolean, modifier: Modifier = Modifier, icon: ImageVector? = null, working: Boolean = false, failed: String = "",
    onClickLabel: String? = null, onToggle: () -> Unit,
) {
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    val turn by animateFloatAsState(if (open) 180f else 0f, MakoMotion.SnappySpring, label = "fold")
    Row(
        modifier.clip(MakoShapes.Inset).clickable(role = Role.Button, onClickLabel = onClickLabel, onClick = onToggle).heightIn(min = 27.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(7.dp),
    ) {
        if (working) PulsingStatusDot(StatusColors.Working, active = true, size = 7.dp)
        if (icon != null) Icon(icon, null, Modifier.size(15.dp), tint = muted)
        Text(title, style = MaterialTheme.typography.bodyMedium.tabular(), fontWeight = FontWeight.Medium, color = muted, maxLines = 1)
        if (note.isNotEmpty()) Text(
            note, style = MaterialTheme.typography.bodyMedium, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f, fill = false),
        )
        if (failed.isNotEmpty()) Text(failed, style = MaterialTheme.typography.bodySmall.tabular(), fontWeight = FontWeight.Medium, color = MakoColors.statusInk(StatusColors.Error), maxLines = 1)
        Icon(MakoIcons.Down, null, Modifier.size(13.dp).rotate(turn), tint = MakoColors.faint)
    }
}

/** What an agent thought on the way (`role == "thinking"`), folded to its first line. */
@Composable
internal fun ThinkingCard(text: String, modifier: Modifier = Modifier) {
    var open by rememberSaveable(text.hashCode()) { mutableStateOf(false) }
    val preview = remember(text) { text.lineSequence().map { it.trim() }.firstOrNull { it.isNotEmpty() }.orEmpty() }
    Column(modifier.fillMaxWidth().animateContentSize(animationSpec = MakoMotion.GentleIntSizeSpring)) {
        QuietHead(stringResource(R.string.chat_thought_process), if (open) "" else preview, open) { open = !open }
        if (open) Text(text.trim(), style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 2.dp, bottom = 4.dp))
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
        HorizontalDivider(Modifier.weight(1f), color = MakoColors.hairline)
        Surface(
            color = MaterialTheme.colorScheme.surfaceContainerHigh,
            shape = CircleShape,
        ) {
            Row(
                Modifier.padding(horizontal = 10.dp, vertical = 4.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(5.dp),
            ) {
                Icon(MakoIcons.Swap, null, Modifier.size(14.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                Text(
                    label,
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
        HorizontalDivider(Modifier.weight(1f), color = MakoColors.hairline)
    }
}
