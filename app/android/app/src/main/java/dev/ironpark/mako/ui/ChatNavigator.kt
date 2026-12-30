package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.produceState
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.ironpark.mako.R
import kotlin.math.min
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

internal data class ChatHit(
    val key: String,
    val index: Int,
    val preview: String,
    val match: IntRange = IntRange.EMPTY,
    val reply: String = "",
)

private val previewSpace = Regex("""\s+""")

private fun compactPreview(text: String): String =
    text.replace("**", "").replace("`", "").replace(previewSpace, " ")

// Keep the turn key, not a list position that changes when older pages arrive.
// A blank query is the prompt index, with the final reply before the next prompt.
// Prefixing with "tool:" restricts matches to tool calls (excluding secrets),
// matching desktop Mako's chat find syntax.
internal fun chatHits(turns: List<ChatTurn>, query: String): List<ChatHit> = buildList {
    val raw = query.trim()
    val toolsOnly = raw.startsWith("tool:", ignoreCase = true)
    val needle = if (toolsOnly) raw.substring(5).trim() else raw
    var reply = ""
    for (turn in turns.asReversed()) {
        for (i in turn.messages.indices.reversed()) {
            val m = turn.messages[i]
            if (!toolsOnly && needle.isEmpty()) {
                if (m.role == "user") {
                    if (m.text.isNotBlank()) add(ChatHit(turn.key, i, compactPreview(m.text.trim().take(180)), reply = reply))
                    reply = ""
                } else if (!turn.tools && m.role != "handoff" && reply.isEmpty()) {
                    reply = compactPreview(m.text.trim().take(140))
                }
                continue
            }
            if (toolsOnly && !turn.tools) continue
            if (turn.tools && m.kind.equals("secret", ignoreCase = true)) continue
            if (toolsOnly && needle.isEmpty()) {
                val label = toolLabel(m.detail, m.text).ifEmpty { m.tool.ifEmpty { m.kind } }
                add(ChatHit(turn.key, i, label.replace('\n', ' ').replace('\r', ' ')))
                continue
            }
            val fields = if (turn.tools) listOf(m.tool, m.kind, m.detail, m.text, m.result) else listOf(m.text)
            for (field in fields) {
                val at = field.indexOf(needle, ignoreCase = true)
                if (at < 0) continue
                val start = (at - 36).coerceAtLeast(0)
                val end = (at + needle.length + 88).coerceAtMost(field.length)
                val prefix = if (start == 0) "" else "…"
                val before = field.substring(start, at)
                val after = field.substring(at + needle.length, end)
                val leading = prefix + if (turn.tools) before else compactPreview(before)
                val trailing = if (turn.tools) after else compactPreview(after)
                val snippet = leading + field.substring(at, at + needle.length) + trailing + if (end == field.length) "" else "…"
                add(ChatHit(turn.key, i, snippet.replace('\n', ' ').replace('\r', ' '),
                    leading.length until leading.length + needle.length))
                break
            }
        }
    }
}

@Composable
internal fun ChatNavigator(
    turns: List<ChatTurn>, hasOlder: Boolean, paging: Boolean, onOlder: () -> Unit,
    onJump: (ChatHit) -> Unit, onClose: () -> Unit, error: String? = null,
) {
    var query by rememberSaveable { mutableStateOf("") }
    val byKey = remember(turns) { turns.associateBy { it.key } }
    val input = query.trim()
    val hits by key(input) {
        produceState<List<ChatHit>?>(null, turns) {
            value = withContext(Dispatchers.Default) { chatHits(turns, input) }
        }
    }
    Dialog(onDismissRequest = onClose, properties = DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false)) {
        Surface(Modifier.fillMaxSize()) {
            Column(Modifier.safeDrawingPadding().imePadding()) {
                Row(Modifier.padding(end = 12.dp, top = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                    IconButton(onClick = onClose) {
                        Icon(MakoIcons.Back, stringResource(R.string.close_search))
                    }
                    OutlinedTextField(
                        value = query, onValueChange = { query = it }, singleLine = true,
                        modifier = Modifier.weight(1f), shape = MaterialTheme.shapes.extraLarge,
                        placeholder = { Text(stringResource(R.string.search_chat), maxLines = 1) },
                        trailingIcon = if (query.isNotEmpty()) ({
                            IconButton(onClick = { query = "" }) { Icon(MakoIcons.Close, stringResource(R.string.clear_search)) }
                        }) else null,
                    )
                }
                val results = hits
                Row(Modifier.fillMaxWidth().padding(horizontal = 16.dp).heightIn(min = 52.dp), verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        if (query.isBlank()) stringResource(R.string.chat_prompts)
                        else stringResource(R.string.chat_matches, results?.size ?: 0),
                        Modifier.weight(1f), style = MaterialTheme.typography.titleSmall,
                    )
                    if (paging) CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
                    else if (hasOlder) TextButton(onClick = onOlder) { Text(stringResource(R.string.load_earlier)) }
                }
                if (error != null) Text(error, Modifier.padding(horizontal = 16.dp),
                    color = MaterialTheme.colorScheme.error, maxLines = 2, overflow = TextOverflow.Ellipsis)
                if (results == null) LinearProgressIndicator(Modifier.fillMaxWidth())
                else if (results.isEmpty()) Text(
                    stringResource(if (query.isBlank()) R.string.chat_no_prompts else R.string.chat_no_matches),
                    Modifier.padding(16.dp), color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                else key(input) {
                    LazyColumn {
                        items(results, key = { "${it.key}:${it.index}" }) { hit ->
                            val msg = byKey[hit.key]?.messages?.getOrNull(hit.index) ?: return@items
                            Column(Modifier.fillMaxWidth().clickable { onJump(hit) }.padding(horizontal = 18.dp, vertical = 12.dp),
                                verticalArrangement = Arrangement.spacedBy(4.dp)) {
                                if (query.isNotBlank()) Text(
                                    when {
                                        msg.isTool() -> msg.tool.ifBlank { msg.kind }
                                        msg.role == "user" -> stringResource(R.string.chat_you)
                                        else -> stringResource(R.string.agent)
                                    }, style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.primary,
                                )
                                val palette = MaterialTheme.colorScheme
                                Text(buildAnnotatedString {
                                    append(hit.preview)
                                    if (!hit.match.isEmpty()) addStyle(
                                        SpanStyle(Color(0xFF312500), background = Color(0xFFFFE491), fontWeight = FontWeight.Bold),
                                        hit.match.first, hit.match.last + 1,
                                    )
                                }, maxLines = 3, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.bodyMedium)
                                if (hit.reply.isNotEmpty()) Text(hit.reply, maxLines = 2, overflow = TextOverflow.Ellipsis,
                                    style = MaterialTheme.typography.bodySmall, color = palette.onSurfaceVariant)
                            }
                            HorizontalDivider(color = MakoColors.hairline)
                        }
                    }
                }
            }
        }
    }
}
