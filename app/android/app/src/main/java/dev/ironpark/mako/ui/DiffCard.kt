package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.IntrinsicSize
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.content.edit
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
import kotlin.math.min
import org.json.JSONObject

/** What a tool call changes in a file, as its arguments say. */
internal data class ToolEdit(val path: String, val lines: List<DiffLine>) {
    val added get() = lines.count { it.mark == '+' }.toLong()
    val removed get() = lines.count { it.mark == '-' }.toLong()
}

/**
 * toolEdit reads what an edit's arguments change: the daemon's names of them,
 * or the agent's own, or a patch as it is; null for what is no edit, and for
 * arguments cut short.
 */
internal fun toolEdit(kind: String, args: String): ToolEdit? {
    if (kind !in EditKinds) return null
    val raw = args.trimStart()
    if (raw.startsWith("*** Begin Patch") || raw.startsWith("--- ") || raw.startsWith("diff ")) return ToolEdit(patchPath(raw), patchLines(raw))
    val input = runCatching { JSONObject(raw) }.getOrNull() ?: return null
    fun JSONObject.first(vararg names: String) = names.firstNotNullOfOrNull { name -> optString(name).takeIf { has(name) } }
    val path = input.first("path", "file_path").orEmpty()
    fun JSONObject.edit(): List<DiffLine>? {
        val new = first("new", "new_string")
        val old = first("old", "old_string")
        return if (new == null && old == null) null else editLines(old.orEmpty(), new.orEmpty())
    }
    val patch = input.first("patch", "input")
    val edits = input.optJSONArray("edits")
    val lines = when {
        patch != null -> patchLines(patch)
        edits != null -> (0 until edits.length()).mapNotNull { edits.optJSONObject(it)?.edit() }
            .flatMapIndexed { i, one -> if (i > 0) listOf(DiffLine(' ', "⋯")) + one else one }
        else -> input.edit() ?: input.first("content")?.let { editLines("", it) }
    } ?: return null
    return ToolEdit(path.ifEmpty { patch?.let(::patchPath).orEmpty() }, lines)
}

private val EditKinds = setOf("edit", "multiedit", "write", "patch")

/** The first file a patch names, one it deletes by what it was; "" where it names none. */
private fun patchPath(patch: String): String = PatchFile.find(patch)?.groupValues?.drop(1)?.firstOrNull { it.isNotBlank() }?.trim().orEmpty()

private val PatchFile = Regex("(?m)^(?:\\*\\*\\* (?:Update|Add|Delete) File: (.+)|--- (?:a/)?(.+)\n\\+\\+\\+ /dev/null.*|\\+\\+\\+ (?:b/)?(.+))$")

/** Lines of a diff, unwrapped, each on the ground of what became of it, scrolled sideways together. */
@Composable
internal fun DiffLines(lines: List<DiffLine>, modifier: Modifier = Modifier) {
    val style = MaterialTheme.typography.bodySmall.copy(fontFamily = MonoFamily, lineHeight = 18.sp)
    val put = MakoColors.statusFill(StatusColors.Good).copy(alpha = 0.13f)
    val out = MakoColors.statusFill(StatusColors.Error).copy(alpha = 0.11f)
    BoxWithConstraints(modifier.fillMaxWidth()) {
        val wide = maxWidth
        // As wide as the longest of them, for the ground under each to reach as far as the rest.
        Column(Modifier.horizontalScroll(rememberScrollState()).width(IntrinsicSize.Max).widthIn(min = wide)) {
            for (l in lines) Row(
                Modifier.fillMaxWidth().background(if (l.mark == '+') put else if (l.mark == '-') out else Color.Transparent).padding(horizontal = 12.dp),
            ) {
                val ink = when (l.mark) {
                    '+' -> MakoColors.statusInk(StatusColors.Good)
                    '-' -> MakoColors.statusInk(StatusColors.Error)
                    else -> MakoColors.faint
                }
                Text(if (l.mark == '-') "−" else l.mark.toString(), Modifier.width(16.dp), style = style, color = ink)
                Text(l.text.replace("\t", "    "), style = style, softWrap = false)
            }
        }
    }
}

/** How many lines of an edit the conversation shows of it. */
private const val DIFF_CARD_LINES = 14

/** DiffCard is an edit in the conversation: its file, how many lines, and the first of them, the rest a tap away. */
@Composable
internal fun DiffCard(edit: ToolEdit, modifier: Modifier = Modifier) {
    var full by remember { mutableStateOf(false) }
    Column(modifier.fillMaxWidth().clip(MakoShapes.Inset).background(MaterialTheme.colorScheme.surfaceContainerLow).padding(vertical = 8.dp)) {
        Row(Modifier.fillMaxWidth().padding(start = 12.dp, end = 12.dp, bottom = 6.dp), verticalAlignment = Alignment.CenterVertically) {
            Text(
                baseName(edit.path), Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium, fontFamily = MonoFamily, fontWeight = FontWeight.Medium,
                maxLines = 1, overflow = TextOverflow.Ellipsis,
            )
            Spacer(Modifier.width(8.dp))
            LineCounts(edit.added, edit.removed)
        }
        DiffLines(edit.lines.take(DIFF_CARD_LINES))
        if (edit.lines.size > DIFF_CARD_LINES) LinkButton(stringResource(R.string.show_all), { full = true }, Modifier.padding(start = 6.dp, top = 4.dp), opens = true)
    }
    if (full) FullText(baseName(edit.path), edit.lines.joinToString("\n") { "${it.mark} ${it.text}" }) { full = false }
}
