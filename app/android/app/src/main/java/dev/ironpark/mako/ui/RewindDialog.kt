package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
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
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.outlined.CallSplit
import androidx.compose.material.icons.outlined.History
import androidx.compose.material.icons.outlined.Restore
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.Json
import kotlinx.coroutines.CancellationException
import java.security.MessageDigest

/** One code checkpoint returned by `git_run` `list_checkpoints` (revision 53). */
internal data class CodeCheckpoint(
    val key: String,
    val kind: String,
    val commit: String,
    val sessionId: String,
    val prompt: String,
    val createdAtMs: Long,
)

/** Target user turn chosen for conversation/code rewind or verified-anchor branching. */
internal data class RewindTarget(
    val message: ChatMessage,
    val userTurnIndex: Int,
    val fullHistory: Boolean = false,
    val expectedConversationId: String = "",
    val segmentIndex: Int? = null,
    val segmentUserTurn: Int = userTurnIndex,
    val segmentContiguous: Boolean = fullHistory,
)

/**
 * Computes the `user_turn_index` to send in `RewindSession`.
 * On revision >= 77 daemons, partial-history message-ID rewinds pass `-1` so
 * the daemon never mistakes a truncated-window offset for an absolute turn.
 * Pre-77 daemons reject negative turn indices and expect the non-negative
 * [RewindTarget.userTurnIndex] alongside `message_id`.
 */
internal fun rewindConversationTurnIndex(target: RewindTarget, supportsProviderParity: Boolean): Int =
    if (!target.fullHistory && target.message.id.isNotEmpty() && supportsProviderParity) -1 else target.userTurnIndex

/**
 * Computes the 16-hex-char SHA-256 prompt key matching `gitstat.PromptKey`.
 */
internal fun checkpointPromptKey(text: String): String {
    val norm = text.replace("\r\n", "\n").trim()
    if (norm.isEmpty()) return ""
    val digest = MessageDigest.getInstance("SHA-256").digest(norm.toByteArray(Charsets.UTF_8))
    return buildString(16) {
        for (i in 0 until 8) {
            append("%02x".format(digest[i].toInt() and 0xff))
        }
    }
}

/** Parses JSON array output from `git_run` `list_checkpoints`. */
internal fun parseCheckpointsJson(raw: String): List<CodeCheckpoint> {
    val trimmed = raw.trim()
    if (trimmed.isEmpty()) return emptyList()
    val items = runCatching { Json.raw(trimmed).items() }.getOrNull() ?: return emptyList()
    val out = ArrayList<CodeCheckpoint>(items.size)
    for (item in items) {
        val obj = item.members() ?: continue
        val key = obj["key"]?.string().orEmpty()
        val commit = obj["commit"]?.string().orEmpty()
        if (key.isEmpty() || commit.isEmpty()) continue
        out += CodeCheckpoint(
            key = key,
            kind = obj["kind"]?.string().orEmpty(),
            commit = commit,
            sessionId = obj["session_id"]?.string().orEmpty(),
            prompt = obj["prompt"]?.string().orEmpty(),
            createdAtMs = obj["created_at"]?.number()?.toLongOrNull() ?: 0L,
        )
    }
    return out
}

/** Parses safety snapshot commit hash returned by `git_run` `restore_checkpoint`. */
internal fun parseSafetySnapshotCommit(raw: String): String =
    runCatching { Json.raw(raw.trim()).members()?.get("commit")?.string() }.getOrNull().orEmpty()

/**
 * Finds the matching turn checkpoint key for the user message at [userTurnIndex]
 * among [messages], matching desktop `turnCheckpoint` (`internal/gui/rewind.go`).
 */
internal fun findTurnCheckpointKey(
    messages: List<ChatMessage>,
    userTurnIndex: Int,
    checkpoints: List<CodeCheckpoint>,
): String {
    val lastHandoff = messages.indexOfLast { it.role == "handoff" }
    val keys = messages.drop(lastHandoff + 1).filter { it.role == "user" }.map { checkpointPromptKey(it.text) }
    if (userTurnIndex !in keys.indices) return ""
    val targetKey = keys[userTurnIndex]
    if (targetKey.isEmpty()) return ""
    val laterSame = keys.drop(userTurnIndex + 1).count { it == targetKey }
    var seen = 0
    for (cp in checkpoints) {
        if (cp.kind != "turn" || cp.prompt != targetKey) continue
        if (seen == laterSame) return cp.key
        seen++
    }
    return ""
}

/**
 * Dialog letting the user rewind a session from before a chosen user turn:
 * conversation fork only (`RewindSession`, rev 50), code checkpoint restore
 * (`restore_checkpoint`, rev 53), or both together.
 */
@Composable
internal fun RewindSessionDialog(
    mesh: Mesh,
    session: SessionInfo,
    target: RewindTarget,
    messages: List<ChatMessage>,
    canRewindConversation: Boolean,
    supportsProviderParity: Boolean,
    canBranch: Boolean = false,
    onBranch: (() -> Unit)? = null,
    onDismiss: () -> Unit,
    onForked: (SessionInfo) -> Unit,
    onCodeRestored: (String) -> Unit,
    onCodeRestoreError: (String) -> Unit = {},
) {
    val canCode = remember(session.nodeId, session.branch, session.project) {
        session.branch.isNotEmpty() && session.project.isNotEmpty() && mesh.supportsCodeCheckpoints(session.nodeId)
    }
    var checkpoints by remember(target) { mutableStateOf<List<CodeCheckpoint>>(emptyList()) }
    var selectedKey by remember(target) { mutableStateOf("") }
    var loading by remember(target) { mutableStateOf(canCode) }
    var busy by remember(target) { mutableStateOf(false) }
    var error by remember(target) { mutableStateOf("") }
    val act = actor()

    LaunchedEffect(target, canCode) {
        if (!canCode) {
            loading = false
            return@LaunchedEffect
        }
        loading = true
        try {
            val res = mesh.listCheckpoints(session)
            val list = parseCheckpointsJson(res.output)
            checkpoints = list
            selectedKey = findTurnCheckpointKey(messages, target.userTurnIndex, list)
            error = ""
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            error = e.message ?: e.toString()
        } finally {
            loading = false
        }
    }

    val selectedCheckpoint = checkpoints.firstOrNull { it.key == selectedKey }
    val promptPreview = remember(target.message.text) {
        target.message.text.replace(Regex("\\s+"), " ").trim().take(160)
    }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        icon = { Icon(Icons.Outlined.History, null) },
        title = { Text(stringResource(R.string.rewind_title)) },
        text = {
            Column(
                Modifier.fillMaxWidth().verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                Text(
                    stringResource(if (canRewindConversation) R.string.rewind_body else R.string.rewind_code_only_body),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (promptPreview.isNotEmpty()) {
                    Surface(
                        color = MaterialTheme.colorScheme.surfaceContainerHighest,
                        shape = RoundedCornerShape(10.dp),
                        modifier = Modifier.fillMaxWidth(),
                    ) {
                        Text(
                            promptPreview,
                            style = MaterialTheme.typography.bodySmall,
                            maxLines = 3,
                            overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.padding(10.dp),
                        )
                    }
                }
                if (canCode) {
                    Text(
                        stringResource(R.string.rewind_code_checkpoints),
                        style = MaterialTheme.typography.labelLarge,
                        fontWeight = FontWeight.Medium,
                    )
                    when {
                        loading -> Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                        ) {
                            CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                            Text(
                                stringResource(R.string.rewind_loading_checkpoints),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                        checkpoints.isEmpty() -> Text(
                            stringResource(R.string.rewind_no_checkpoints),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                        else -> Column(
                            Modifier.fillMaxWidth().heightIn(max = 180.dp).verticalScroll(rememberScrollState()),
                            verticalArrangement = Arrangement.spacedBy(4.dp),
                        ) {
                            checkpoints.take(12).forEach { cp ->
                                val chosen = cp.key == selectedKey
                                Surface(
                                    shape = RoundedCornerShape(10.dp),
                                    color = if (chosen) MaterialTheme.colorScheme.secondaryContainer else MaterialTheme.colorScheme.surfaceContainerLow,
                                    border = BorderStroke(
                                        MakoColors.hairlineWidth,
                                        if (chosen) MaterialTheme.colorScheme.primary else MakoColors.cardBorder,
                                    ),
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .clickable(enabled = !busy) { selectedKey = if (chosen) "" else cp.key },
                                ) {
                                    Row(
                                        Modifier.padding(horizontal = 8.dp, vertical = 6.dp),
                                        verticalAlignment = Alignment.CenterVertically,
                                    ) {
                                        RadioButton(selected = chosen, onClick = null, enabled = !busy)
                                        Spacer(Modifier.width(6.dp))
                                        Column(Modifier.weight(1f)) {
                                            Text(
                                                if (cp.kind == "pre_restore") stringResource(R.string.rewind_safety_snapshot)
                                                else stringResource(R.string.rewind_turn_checkpoint),
                                                style = MaterialTheme.typography.labelMedium,
                                                fontWeight = FontWeight.Medium,
                                            )
                                            Text(
                                                dotted(cp.commit.take(8), if (cp.createdAtMs > 0L) ago(cp.createdAtMs) else null),
                                                style = MaterialTheme.typography.labelSmall,
                                                fontFamily = FontFamily.Monospace,
                                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            )
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
                if (error.isNotEmpty()) {
                    Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }
                if (canRewindConversation && selectedCheckpoint != null) {
                    OutlinedButton(
                        enabled = !busy,
                        onClick = {
                            busy = true
                            act {
                                try {
                                    val res = mesh.restoreCheckpoint(session, selectedCheckpoint.commit)
                                    val safety = parseSafetySnapshotCommit(res.output)
                                    onDismiss()
                                    onCodeRestored(safety.ifEmpty { selectedCheckpoint.commit.take(8) })
                                } finally {
                                    busy = false
                                }
                            }
                        },
                        modifier = Modifier.fillMaxWidth(),
                    ) {
                        Icon(Icons.Outlined.Restore, null, Modifier.size(16.dp))
                        Spacer(Modifier.width(6.dp))
                        Text(stringResource(R.string.rewind_code_only))
                    }
                }
                if (canBranch && onBranch != null) {
                    OutlinedButton(
                        enabled = !busy,
                        onClick = onBranch,
                        modifier = Modifier.fillMaxWidth(),
                    ) {
                        Icon(Icons.AutoMirrored.Outlined.CallSplit, null, Modifier.size(16.dp))
                        Spacer(Modifier.width(6.dp))
                        Text(stringResource(R.string.branch_from_here))
                    }
                }
            }
        },
        confirmButton = {
            if (canRewindConversation) {
                Button(
                    enabled = !busy,
                    onClick = {
                        busy = true
                        act {
                            try {
                                val expectedConv = if (supportsProviderParity) target.expectedConversationId else ""
                                val convTurnIndex = rewindConversationTurnIndex(target, supportsProviderParity)
                                // Rewind the conversation FIRST so a rejected conversation RPC
                                // never leaves working-tree files restored out of sync.
                                val forked = mesh.rewindSession(
                                    session,
                                    target.message.id,
                                    convTurnIndex,
                                    expectedConversationId = expectedConv,
                                )
                                if (selectedCheckpoint != null) {
                                    try {
                                        val res = mesh.restoreCheckpoint(session, selectedCheckpoint.commit)
                                        val safety = parseSafetySnapshotCommit(res.output)
                                        onCodeRestored(safety.ifEmpty { selectedCheckpoint.commit.take(8) })
                                    } catch (e: CancellationException) {
                                        throw e
                                    } catch (e: Exception) {
                                        onCodeRestoreError(e.message ?: e.toString())
                                    }
                                }
                                onDismiss()
                                onForked(forked)
                            } finally {
                                busy = false
                            }
                        }
                    },
                ) {
                    if (busy) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp, color = MaterialTheme.colorScheme.onPrimary)
                    else Text(
                        stringResource(
                            if (selectedCheckpoint != null) R.string.rewind_both else R.string.rewind_conversation,
                        ),
                    )
                }
            } else if (selectedCheckpoint != null) {
                Button(
                    enabled = !busy,
                    onClick = {
                        busy = true
                        act {
                            try {
                                val res = mesh.restoreCheckpoint(session, selectedCheckpoint.commit)
                                val safety = parseSafetySnapshotCommit(res.output)
                                onDismiss()
                                onCodeRestored(safety.ifEmpty { selectedCheckpoint.commit.take(8) })
                            } finally {
                                busy = false
                            }
                        }
                    },
                ) {
                    if (busy) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp, color = MaterialTheme.colorScheme.onPrimary)
                    else Text(stringResource(R.string.rewind_code_only))
                }
            }
        },
        dismissButton = {
            TextButton(enabled = !busy, onClick = onDismiss) { Text(stringResource(R.string.cancel)) }
        },
    )
}

/**
 * Dialog for non-destructively branching a new session strictly before [target]
 * (revision 78) with optional target agent/profile selection.
 */
@Composable
internal fun BranchSessionDialog(
    mesh: Mesh,
    session: SessionInfo,
    node: Node?,
    target: RewindTarget,
    onDismiss: () -> Unit,
    onBranched: (SessionInfo) -> Unit,
) {
    val act = actor()
    var busy by remember { mutableStateOf(false) }

    val targets = remember(node, session.agent, session.profile) {
        val list = mutableListOf<Pair<String, String>>()
        val current = session.agent to session.profile
        if (current.first.isNotEmpty() && current.first != "shell") {
            list += current
        }
        node?.agentsList?.forEach { ag ->
            if (ag.name.isNotEmpty() && ag.name != "shell") {
                val base = ag.name to ""
                if (base !in list) list += base
                ag.profilesList.forEach { p ->
                    val pair = ag.name to p
                    if (pair !in list) list += pair
                }
            }
        }
        list
    }
    var selected by remember(session.agent, session.profile) {
        mutableStateOf(session.agent to session.profile)
    }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        icon = { Icon(Icons.AutoMirrored.Outlined.CallSplit, null) },
        title = { Text(stringResource(R.string.branch_from_here)) },
        text = {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 380.dp)
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                Text(
                    stringResource(R.string.branch_body),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (target.message.text.isNotBlank()) {
                    Surface(
                        color = MaterialTheme.colorScheme.surfaceContainerLow,
                        shape = RoundedCornerShape(10.dp),
                    ) {
                        Text(
                            target.message.text.trim().lineSequence().firstOrNull().orEmpty(),
                            style = MaterialTheme.typography.bodySmall,
                            maxLines = 2,
                            overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.padding(horizontal = 10.dp, vertical = 8.dp),
                        )
                    }
                }
                if (targets.size > 1) {
                    Text(
                        stringResource(R.string.branch_target_agent),
                        style = MaterialTheme.typography.labelLarge,
                        fontWeight = FontWeight.SemiBold,
                    )
                    targets.forEach { pair ->
                        val isSelected = selected == pair
                        val label = if (pair.second.isEmpty()) pair.first else "${pair.first} · ${pair.second}"
                        Surface(
                            color = if (isSelected) MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.45f)
                            else MaterialTheme.colorScheme.surfaceContainerLow,
                            shape = RoundedCornerShape(10.dp),
                            border = BorderStroke(
                                MakoColors.hairlineWidth,
                                if (isSelected) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.outlineVariant,
                            ),
                            modifier = Modifier
                                .fillMaxWidth()
                                .clickable(enabled = !busy) { selected = pair },
                        ) {
                            Row(
                                Modifier.padding(horizontal = 8.dp, vertical = 6.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                RadioButton(
                                    selected = isSelected,
                                    onClick = if (!busy) ({ selected = pair }) else null,
                                )
                                Text(
                                    label,
                                    style = MaterialTheme.typography.bodySmall,
                                    fontWeight = FontWeight.Medium,
                                )
                            }
                        }
                    }
                }
            }
        },
        confirmButton = {
            Button(
                enabled = !busy,
                onClick = {
                    busy = true
                    act {
                        try {
                            val res = mesh.branchSessionFromTurn(
                                s = session,
                                messageId = target.message.id,
                                promptSha256 = promptSha256(target.message.text),
                                segmentIndex = target.segmentIndex,
                                segmentUserTurn = if (target.segmentContiguous && target.segmentUserTurn >= 0) target.segmentUserTurn else null,
                                expectedConversationId = target.expectedConversationId,
                                targetAgent = selected.first,
                                targetProfile = selected.second,
                            )
                            onDismiss()
                            if (res.hasSession()) {
                                onBranched(res.session)
                            }
                        } finally {
                            busy = false
                        }
                    }
                },
            ) {
                if (busy) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp, color = MaterialTheme.colorScheme.onPrimary)
                else Text(stringResource(R.string.branch_action))
            }
        },
        dismissButton = {
            TextButton(enabled = !busy, onClick = onDismiss) { Text(stringResource(R.string.cancel)) }
        },
    )
}
