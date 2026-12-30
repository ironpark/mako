package dev.ironpark.mako.ui

import android.content.ClipData
import android.os.Build
import android.text.format.DateUtils
import android.widget.Toast
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.ClipEntry
import androidx.compose.ui.platform.LocalClipboard
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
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

/** Under a message: when it was said, and what can be done with it, small and quiet, for it stands under every one. */
@Composable
internal fun ChatMessageActions(text: String, user: Boolean, onInsert: ((String) -> Unit)?, onRewind: (() -> Unit)?, at: Long = 0L) {
    val clipboard = LocalClipboard.current
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    Row(verticalAlignment = Alignment.CenterVertically) {
        if (at > 0L) Text(
            remember(at, context) { DateUtils.formatDateTime(context, at, DateUtils.FORMAT_SHOW_TIME) },
            style = MaterialTheme.typography.bodySmall.tabular(), color = MakoColors.faint, modifier = Modifier.padding(horizontal = 5.dp),
        )
        MessageAction(MakoIcons.Copy, stringResource(R.string.copy_message)) {
            scope.launch {
                clipboard.setClipEntry(ClipEntry(ClipData.newPlainText("mako", text)))
                if (android.os.Build.VERSION.SDK_INT < 33) Toast.makeText(context, R.string.copied, Toast.LENGTH_SHORT).show()
            }
        }
        if (onInsert != null) MessageAction(
            if (user) MakoIcons.Edit else MakoIcons.Comment, stringResource(if (user) R.string.reuse_prompt else R.string.quote_reply),
        ) { onInsert(if (user) text else quoteReply(text)) }
        if (onRewind != null) MessageAction(MakoIcons.Rewind, stringResource(R.string.rewind_title), onRewind)
    }
}

@Composable
private fun MessageAction(icon: ImageVector, description: String, onClick: () -> Unit) {
    Box(Modifier.size(32.dp, 26.dp).clip(CircleShape).clickable(role = Role.Button, onClick = onClick), contentAlignment = Alignment.Center) {
        Icon(icon, description, Modifier.size(14.dp), tint = MakoColors.faint)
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
