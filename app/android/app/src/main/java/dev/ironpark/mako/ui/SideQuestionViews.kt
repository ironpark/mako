package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.outlined.Send
import androidx.compose.material.icons.outlined.AutoAwesome
import androidx.compose.material.icons.outlined.Close
import androidx.compose.material.icons.outlined.ContentCopy
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R

/** Result of parsing a composer draft for a `/btw` (or Codex `/side`) side question command. */
internal data class SideQuestionCommand(val question: String)

/**
 * Checks whether [draft] starts with `/btw` (or `/side` for Codex). Returns a
 * [SideQuestionCommand] with an empty question for bare `/btw` (which opens the
 * inline side-question input) or the trimmed question text when provided.
 * Mirrors desktop `internal/gui/sidequestion.go`.
 */
internal fun parseSideQuestionCommand(agentName: String, draft: String): SideQuestionCommand? {
    val trimmed = draft.trim()
    if (trimmed.isEmpty() || !trimmed.startsWith('/')) return null
    val body = trimmed.substring(1)
    val splitIdx = body.indexOfFirst { it == ' ' || it == '\n' || it == '\t' }
    val cmd = (if (splitIdx < 0) body else body.substring(0, splitIdx)).trim().lowercase()
    val matched = when (cmd) {
        "btw" -> true
        "side" -> agentName.equals("codex", ignoreCase = true)
        else -> false
    }
    if (!matched) return null
    val question = if (splitIdx < 0) "" else body.substring(splitIdx + 1).trim()
    return SideQuestionCommand(question)
}

/** UI state for an active session's ephemeral side-question (`/btw`) card. */
internal data class SideQuestionUiState(
    val open: Boolean = false,
    val asking: Boolean = false,
    val draft: String = "",
    val loading: Boolean = false,
    val question: String = "",
    val answer: String = "",
    val mode: String = "",
    val error: String = "",
)

/**
 * Dismissible side-question (`/btw`) card displayed above the Composer so the
 * user can ask a quick question without interrupting an active turn or adding
 * to the session's conversation history.
 */
@Composable
internal fun SideQuestionCard(
    state: SideQuestionUiState,
    onDraftChange: (String) -> Unit,
    onSubmit: (String) -> Unit,
    onAskAnother: () -> Unit,
    onCopy: (String) -> Unit,
    onSendToComposer: (String) -> Unit,
    onDismiss: () -> Unit,
    modifier: Modifier = Modifier,
    onLink: (String) -> Unit = {},
) {
    val modeLabel = when (state.mode) {
        "fallback" -> stringResource(R.string.side_question_mode_fallback)
        "appserver" -> stringResource(R.string.side_question_mode_appserver)
        else -> ""
    }
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(16.dp),
        border = BorderStroke(1.dp, MaterialTheme.colorScheme.primary.copy(alpha = 0.35f)),
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 6.dp),
    ) {
        Column(
            Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                Icon(
                    Icons.Outlined.AutoAwesome,
                    contentDescription = null,
                    modifier = Modifier.size(15.dp),
                    tint = MaterialTheme.colorScheme.primary,
                )
                Text(
                    stringResource(R.string.side_question_title),
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                    color = MaterialTheme.colorScheme.primary,
                )
                Surface(
                    shape = RoundedCornerShape(5.dp),
                    color = MaterialTheme.colorScheme.surfaceContainerHighest,
                ) {
                    Text(
                        "/btw",
                        style = MaterialTheme.typography.labelSmall,
                        fontFamily = FontFamily.Monospace,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.padding(horizontal = 5.dp, vertical = 1.dp),
                    )
                }
                if (modeLabel.isNotEmpty()) {
                    Surface(
                        shape = RoundedCornerShape(5.dp),
                        color = MaterialTheme.colorScheme.surfaceContainerHighest,
                    ) {
                        Text(
                            modeLabel,
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.padding(horizontal = 5.dp, vertical = 1.dp),
                        )
                    }
                }
                Spacer(Modifier.weight(1f))
                IconButton(onClick = onDismiss, modifier = Modifier.size(28.dp)) {
                    Icon(
                        Icons.Outlined.Close,
                        contentDescription = stringResource(R.string.dismiss),
                        modifier = Modifier.size(16.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }

            Text(
                stringResource(R.string.side_question_not_logged),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )

            if (state.asking) {
                Row(
                    Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    OutlinedTextField(
                        value = state.draft,
                        onValueChange = onDraftChange,
                        placeholder = {
                            Text(
                                stringResource(R.string.side_question_hint),
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis,
                            )
                        },
                        singleLine = true,
                        shape = RoundedCornerShape(10.dp),
                        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Send),
                        keyboardActions = KeyboardActions(onSend = {
                            if (state.draft.isNotBlank()) onSubmit(state.draft.trim())
                        }),
                        modifier = Modifier.weight(1f),
                    )
                    Button(
                        onClick = { if (state.draft.isNotBlank()) onSubmit(state.draft.trim()) },
                        enabled = state.draft.isNotBlank() && !state.loading,
                    ) {
                        Text(stringResource(R.string.side_question_ask))
                    }
                }
            }

            if (state.question.isNotEmpty() && (!state.asking || state.loading || state.answer.isNotEmpty() || state.error.isNotEmpty())) {
                Surface(
                    color = MaterialTheme.colorScheme.surfaceContainerHighest,
                    shape = RoundedCornerShape(8.dp),
                    modifier = Modifier.fillMaxWidth(),
                ) {
                    Text(
                        state.question,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.padding(horizontal = 10.dp, vertical = 6.dp),
                    )
                }
            }

            if (state.loading) {
                Row(
                    Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                    Text(
                        stringResource(R.string.side_question_loading),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.weight(1f),
                    )
                    TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) }
                }
            }

            if (state.error.isNotEmpty()) {
                Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                    Text(
                        state.error,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        if (state.question.isNotEmpty()) {
                            OutlinedButton(onClick = { onSubmit(state.question) }) {
                                Text(stringResource(R.string.retry))
                            }
                        }
                        TextButton(onClick = onAskAnother) {
                            Text(stringResource(R.string.side_question_ask_another))
                        }
                    }
                }
            }

            if (state.answer.isNotEmpty()) {
                Column(
                    Modifier
                        .fillMaxWidth()
                        .heightIn(max = 240.dp)
                        .verticalScroll(rememberScrollState()),
                ) {
                    MarkdownMessage(state.answer, onLink = onLink)
                }
                Row(
                    Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    TextButton(onClick = { onCopy(state.answer) }) {
                        Icon(Icons.Outlined.ContentCopy, null, Modifier.size(15.dp))
                        Spacer(Modifier.width(4.dp))
                        Text(stringResource(R.string.copy))
                    }
                    OutlinedButton(onClick = { onSendToComposer(state.answer) }) {
                        Icon(Icons.AutoMirrored.Outlined.Send, null, Modifier.size(15.dp))
                        Spacer(Modifier.width(4.dp))
                        Text(stringResource(R.string.side_question_to_composer))
                    }
                    Spacer(Modifier.weight(1f))
                    TextButton(onClick = onAskAnother) {
                        Text(stringResource(R.string.side_question_ask_another))
                    }
                }
            }
        }
    }
}
