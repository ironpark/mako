package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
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
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.input.nestedscroll.nestedScroll
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.LineBreak
import androidx.compose.ui.text.style.LineHeightStyle
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.content.edit
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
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
            .flatMapIndexed { i, one -> if (i > 0) listOf(DiffLine('@', "⋯")) + one else one }
        else -> input.edit() ?: input.first("content")?.let { editLines("", it) }
    } ?: return null
    return ToolEdit(path.ifEmpty { patch?.let(::patchPath).orEmpty() }, lines)
}

private val EditKinds = setOf("edit", "multiedit", "write", "patch")

/** The first file a patch names, one it deletes by what it was; "" where it names none. */
private fun patchPath(patch: String): String = PatchFile.find(patch)?.groupValues?.drop(1)?.firstOrNull { it.isNotBlank() }?.trim().orEmpty()

private val PatchFile = Regex("(?m)^(?:\\*\\*\\* (?:Update|Add|Delete) File: (.+)|--- (?:a/)?(.+)\n\\+\\+\\+ /dev/null.*|\\+\\+\\+ (?:b/)?(.+))$")

/**
 * DiffLines are lines of a diff, unwrapped, each on the ground of what became
 * of it: their places in the file and their marks stay, and the code is
 * scrolled sideways, all of it together. They are three texts, not one for
 * each line, so that a long one costs little.
 */
@Composable
internal fun DiffLines(lines: List<DiffLine>, lang: Lang?, modifier: Modifier = Modifier) {
    val style = MaterialTheme.typography.bodySmall.copy(
        fontFamily = MonoFamily, lineHeight = 18.sp, lineBreak = LineBreak.Simple,
        lineHeightStyle = LineHeightStyle(LineHeightStyle.Alignment.Center, LineHeightStyle.Trim.None),
    )
    val put = MakoColors.statusFill(StatusColors.Good).copy(alpha = 0.13f)
    val out = MakoColors.statusFill(StatusColors.Error).copy(alpha = 0.11f)
    val ink = codeColors
    val more = MakoColors.statusInk(StatusColors.Good)
    val less = MakoColors.statusInk(StatusColors.Error)
    val code = remember(lines, lang, ink) {
        val texts = lines.map { it.text.take(LONGEST_DIFF_LINE).replace("\t", "    ") }
        val pieces = lang?.let { inkDiff(it, lines.size, { i -> lines[i].mark }, { i -> texts[i] }) }
        buildAnnotatedString {
            texts.forEachIndexed { i, text ->
                if (i > 0) append('\n')
                with(ink) { add(text, pieces?.get(i).orEmpty()) }
            }
        }
    }
    val marks = remember(lines, more, less) {
        buildAnnotatedString {
            lines.forEachIndexed { i, l ->
                if (i > 0) append('\n')
                when (l.mark) {
                    '+' -> withStyle(SpanStyle(more)) { append('+') }
                    '-' -> withStyle(SpanStyle(less)) { append('−') }
                }
            }
        }
    }
    val numbers = remember(lines) { if (lines.any { it.number > 0 }) lines.joinToString("\n") { if (it.number > 0) "${it.number}" else "" } else "" }
    Row(
        modifier.fillMaxWidth().drawBehind {
            val height = size.height / lines.size
            lines.forEachIndexed { i, l ->
                if (l.mark == '+' || l.mark == '-') drawRect(if (l.mark == '+') put else out, Offset(0f, i * height), Size(size.width, height))
            }
        }.padding(start = MakoSpace.Inset),
    ) {
        if (numbers.isNotEmpty()) Text(numbers, Modifier.padding(end = 8.dp).clearAndSetSemantics { }, style = style, color = MakoColors.faint, textAlign = TextAlign.End)
        Text(marks, Modifier.width(16.dp).clearAndSetSemantics { }, style = style)
        Box(Modifier.weight(1f).nestedScroll(SidewaysBoundary).horizontalScroll(rememberScrollState()).padding(end = MakoSpace.Inset)) { Text(code, style = style, softWrap = false) }
    }
}

/** How much of a line is shown: past it is a program's, as a bundle's is. */
private const val LONGEST_DIFF_LINE = 400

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
        DiffLines(edit.lines.take(DIFF_CARD_LINES), remember(edit.path) { langOf(edit.path) })
        if (edit.lines.size > DIFF_CARD_LINES) LinkButton(stringResource(R.string.show_all), { full = true }, Modifier.padding(start = 6.dp, top = 4.dp), opens = true)
    }
    if (full) FullText(baseName(edit.path), edit.lines.joinToString("\n") { "${it.mark} ${it.text}" }) { full = false }
}
