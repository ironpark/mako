package dev.ironpark.mako.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.PromoteToWorktree
import dev.ironpark.mako.v2.PromoteToWorktreeResult
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.Worktree

/**
 * Reports whether [session] is eligible to be promoted from a repository's main
 * checkout into a dedicated git worktree (protocol revision 64+).
 */
internal fun canPromoteSessionToWorktree(session: SessionInfo?, supportsPromote: Boolean): Boolean {
    if (!supportsPromote || session == null) return false
    if (session.repo.isEmpty()) return false
    return !session.hasWorktree() || session.worktree.path.isEmpty()
}

/** Builds a sanitized [PromoteToWorktree] request for [session]. */
internal fun buildPromoteToWorktreeRequest(
    session: SessionInfo,
    branch: String,
    base: String,
    keepMainChanges: Boolean,
): PromoteToWorktree = PromoteToWorktree.newBuilder()
    .setNodeId(session.nodeId)
    .setSessionId(session.id)
    .setBranch(branch.trim())
    .setBase(base.trim())
    .setKeepMainChanges(keepMainChanges)
    .build()

/**
 * Dialog for promoting an existing main-checkout session into a dedicated git
 * worktree in place (`PromoteToWorktree`, revision 64).
 */
@Composable
internal fun PromoteWorktreeDialog(
    mesh: Mesh,
    session: SessionInfo,
    onDismiss: () -> Unit,
    onPromoted: (PromoteToWorktreeResult) -> Unit,
) {
    val act = actor()
    var branch by remember { mutableStateOf("") }
    var base by remember { mutableStateOf("") }
    var keepMainChanges by remember { mutableStateOf(false) }
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf("") }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        icon = { Icon(MakoIcons.Worktree, null) },
        title = { Text(stringResource(R.string.promote_worktree_title)) },
        text = {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                Text(
                    stringResource(R.string.promote_worktree_body),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = branch,
                    onValueChange = { branch = it; error = "" },
                    label = { Text(stringResource(R.string.promote_worktree_branch)) },
                    placeholder = { Text(stringResource(R.string.promote_worktree_branch_hint)) },
                    singleLine = true,
                    enabled = !busy,
                    modifier = Modifier.fillMaxWidth(),
                )
                OutlinedTextField(
                    value = base,
                    onValueChange = { base = it; error = "" },
                    label = { Text(stringResource(R.string.promote_worktree_base)) },
                    placeholder = {
                        Text(
                            session.branch.ifEmpty { stringResource(R.string.promote_worktree_base_hint) },
                        )
                    },
                    singleLine = true,
                    enabled = !busy,
                    modifier = Modifier.fillMaxWidth(),
                )
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable(enabled = !busy) { keepMainChanges = !keepMainChanges },
                ) {
                    Checkbox(
                        checked = keepMainChanges,
                        onCheckedChange = { keepMainChanges = it },
                        enabled = !busy,
                    )
                    Column(Modifier.weight(1f)) {
                        Text(
                            stringResource(R.string.promote_worktree_keep_main),
                            style = MaterialTheme.typography.bodyMedium,
                        )
                        Text(
                            stringResource(R.string.promote_worktree_keep_main_hint),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                }
                if (error.isNotEmpty()) {
                    Text(
                        error,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }
            }
        },
        confirmButton = {
            Button(
                enabled = !busy,
                onClick = {
                    busy = true
                    error = ""
                    act {
                        try {
                            val res = mesh.promoteToWorktree(
                                s = session,
                                branch = branch,
                                base = base,
                                keepMainChanges = keepMainChanges,
                            )
                            onPromoted(res)
                        } catch (e: Throwable) {
                            error = e.message.orEmpty().ifBlank { e.javaClass.simpleName }
                        } finally {
                            busy = false
                        }
                    }
                },
            ) {
                if (busy) {
                    CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                } else {
                    Text(stringResource(R.string.promote_worktree_confirm))
                }
            }
        },
        dismissButton = {
            TextButton(enabled = !busy, onClick = onDismiss) {
                Text(stringResource(R.string.cancel))
            }
        },
    )
}
