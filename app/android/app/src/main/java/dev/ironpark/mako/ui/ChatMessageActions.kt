package dev.ironpark.mako.ui

import android.content.ClipData
import android.widget.Toast
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.size
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.ContentCopy
import androidx.compose.material.icons.outlined.Edit
import androidx.compose.material.icons.outlined.FormatQuote
import androidx.compose.material.icons.outlined.History
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.ClipEntry
import androidx.compose.ui.platform.LocalClipboard
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.LinkAnnotation
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.TextLinkStyles
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.style.TextDecoration
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import kotlinx.coroutines.launch

internal fun appendToDraft(draft: String, addition: String): String {
    val separator = when {
        draft.isEmpty() || draft.endsWith("\n\n") -> ""
        draft.endsWith('\n') -> "\n"
        else -> "\n\n"
    }
    return draft + separator + addition
}

internal fun quoteReply(text: String): String = text.lineSequence().joinToString("\n", postfix = "\n\n") { "> $it" }

@Composable
internal fun ChatMessageActions(text: String, user: Boolean, onInsert: ((String) -> Unit)?, onRewind: (() -> Unit)?) {
    val clipboard = LocalClipboard.current
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val tint = MaterialTheme.colorScheme.onSurfaceVariant
    Row {
        IconButton(onClick = {
            scope.launch {
                clipboard.setClipEntry(ClipEntry(ClipData.newPlainText("mako", text)))
                if (android.os.Build.VERSION.SDK_INT < 33) Toast.makeText(context, R.string.copied, Toast.LENGTH_SHORT).show()
            }
        }) { Icon(Icons.Outlined.ContentCopy, stringResource(R.string.copy_message), Modifier.size(18.dp), tint) }
        if (onInsert != null) IconButton(onClick = { onInsert(if (user) text else quoteReply(text)) }) {
            Icon(if (user) Icons.Outlined.Edit else Icons.Outlined.FormatQuote,
                stringResource(if (user) R.string.reuse_prompt else R.string.quote_reply), Modifier.size(19.dp), tint)
        }
        if (onRewind != null) IconButton(onClick = onRewind) {
            Icon(Icons.Outlined.History, stringResource(R.string.rewind_title), Modifier.size(19.dp), tint)
        }
    }
}

// Leave the original prompt intact, including punctuation outside a URL.
private val promptURL = Regex("""(?i)(?<![a-z0-9])(?:https?://|file://|mailto:)[^\s<>"`]+""")

internal fun promptLinks(text: String): List<IntRange> = promptURL.findAll(text).mapNotNull { match ->
    var extra = match.value.count { it == ')' } - match.value.count { it == '(' }
    val url = match.value.trimEnd { it in ".,;:!?]。，" || (it == ')' && extra-- > 0) }
    if (url.substringAfter(':', "").removePrefix("//").isEmpty()) null
    else match.range.first until match.range.first + url.length
}.toList()

@Composable
internal fun linkedPrompt(text: String, onLink: (String) -> Unit): AnnotatedString {
    val context = LocalContext.current
    val open = rememberUpdatedState(onLink)
    return remember(text, context) {
        buildAnnotatedString {
            append(text)
            for (range in promptLinks(text)) {
                val url = text.substring(range)
                val style = TextLinkStyles(SpanStyle(textDecoration = TextDecoration.Underline))
                val link = LinkAnnotation.Clickable(url, style) {
                    runCatching { open.value(url) }.onFailure {
                        Toast.makeText(context, R.string.link_open_failed, Toast.LENGTH_SHORT).show()
                    }
                }
                addLink(link, range.first, range.last + 1)
            }
        }
    }
}
