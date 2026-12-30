package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.LiveBlock
import dev.ironpark.mako.v2.SessionInfo

/** LiveBlock.kind carrying an agent CLI's inline prompt suggestion (protocol.LiveKindSuggestion). */
internal const val LIVE_KIND_SUGGESTION = "suggestion"

/**
 * Extracts the current prompt suggestion from [blocks], or "" when none is present.
 */
internal fun extractPromptSuggestion(blocks: List<LiveBlock>): String =
    blocks.firstOrNull { it.kind == LIVE_KIND_SUGGESTION && it.text.isNotBlank() }?.text?.trim().orEmpty()

/**
 * Whether [session] rests at its prompt ready for a suggestion: running, not
 * working/compacting/waiting, and free of pending approvals, dialogs, or auth errors.
 * Mirrors desktop `internal/gui/ghost.go`.
 */
internal fun restsAtPrompt(session: SessionInfo): Boolean =
    session.state == "running" &&
        !session.working() &&
        session.status != "waiting" &&
        !session.hasApproval() &&
        !session.hasDialog() &&
        !session.hasAuthError()

/**
 * Returns the remaining completion suffix of [suggestion] after [draft] using
 * Unicode case-insensitive code-point matching, or "" if [draft] does not
 * prefix-match [suggestion] or already equals it.
 */
internal fun ghostSuffix(draft: String, suggestion: String): String {
    val clean = suggestion.trim()
    if (clean.isEmpty()) return ""
    var di = 0
    var si = 0
    while (di < draft.length) {
        if (si >= clean.length) return ""
        val dCp = Character.codePointAt(draft, di)
        val sCp = Character.codePointAt(clean, si)
        if (Character.toLowerCase(dCp) != Character.toLowerCase(sCp)) return ""
        di += Character.charCount(dCp)
        si += Character.charCount(sCp)
    }
    if (si >= clean.length) return ""
    return clean.substring(si)
}

/**
 * Compact tappable ghost-text prompt suggestion strip shown above the Composer
 * when the agent suggests a follow-up prompt. Tapping accepts the suggestion
 * into the draft without automatically sending it.
 */
@Composable
internal fun PromptSuggestionStrip(
    draft: String,
    suggestion: String,
    suffix: String,
    onAccept: () -> Unit,
    onDismiss: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val clean = suggestion.trim()
    val prefixLen = (clean.length - suffix.length).coerceAtLeast(0)
    val matchedPrefix = if (draft.isNotEmpty() && prefixLen > 0) clean.substring(0, prefixLen) else ""
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(12.dp),
        border = BorderStroke(MakoColors.hairlineWidth, MaterialTheme.colorScheme.primary.copy(alpha = 0.28f)),
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp)
            .clickable(onClick = onAccept),
    ) {
        Row(
            Modifier.padding(start = 10.dp, end = 4.dp, top = 6.dp, bottom = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            Icon(
                MakoIcons.Sparkle,
                contentDescription = stringResource(R.string.prompt_suggestion),
                modifier = Modifier.size(15.dp),
                tint = MaterialTheme.colorScheme.primary,
            )
            Text(
                text = buildAnnotatedString {
                    if (matchedPrefix.isNotEmpty()) {
                        withStyle(SpanStyle(color = MaterialTheme.colorScheme.onSurface)) {
                            append(matchedPrefix)
                        }
                    }
                    withStyle(SpanStyle(color = MaterialTheme.colorScheme.onSurfaceVariant)) {
                        append(suffix)
                    }
                },
                style = MaterialTheme.typography.bodySmall,
                maxLines = 2,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            IconButton(onClick = onDismiss, modifier = Modifier.size(28.dp)) {
                Icon(
                    MakoIcons.Close,
                    contentDescription = stringResource(R.string.dismiss),
                    modifier = Modifier.size(15.dp),
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }
}
