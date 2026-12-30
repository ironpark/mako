package dev.ironpark.mako.ui

import android.widget.Toast
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.ProgramStatus
import dev.ironpark.mako.v2.Worktree
import dev.ironpark.mako.v2.WorktreeLeftover
import dev.ironpark.mako.v2.WorktreeSetupStatus
import kotlin.math.max
import kotlin.math.min
import kotlinx.coroutines.CancellationException

/**
 * Reports whether an OSC 7501 [ProgramStatus] should be displayed as an active
 * banner inside a session header.
 */
internal fun ProgramStatus?.isVisibleProgramStatus(agent: String = ""): Boolean {
    if (this == null) return false
    if (state.isEmpty() || state == "idle") return false
    if (message.isNotBlank() || progress in 0..100) return true
    // Agent CLIs often report only their own name during normal work.
    val label = title.ifBlank { app }
    return label.isNotBlank() && (state != "working" || !label.equals(agent, ignoreCase = true))
}

/**
 * Reports whether a [WorktreeSetupStatus] should be displayed as a banner
 * (active queued/running hook, or failed/interrupted hook that needs attention).
 */
internal fun WorktreeSetupStatus?.isVisibleWorktreeSetup(): Boolean {
    if (this == null) return false
    return state in setOf("queued", "running", "failed", "interrupted")
}

/**
 * Live OSC 7501 Program Status banner rendered in a session header when a CLI
 * program or agent reports structured progress, blocked state, or error.
 */
@Composable
internal fun ProgramStatusBanner(
    status: ProgramStatus,
    modifier: Modifier = Modifier,
) {
    val accent = when (status.state) {
        "error" -> MaterialTheme.colorScheme.error
        "blocked" -> StatusColors.Needs
        "done" -> StatusColors.Good
        else -> MaterialTheme.colorScheme.primary
    }
    val container = when (status.state) {
        "error" -> MaterialTheme.colorScheme.errorContainer.copy(alpha = 0.45f)
        "blocked" -> MaterialTheme.colorScheme.tertiaryContainer.copy(alpha = 0.55f)
        else -> MaterialTheme.colorScheme.surfaceContainerHigh
    }
    val headline = status.title.ifBlank {
        status.app.ifBlank { status.state.replaceFirstChar { it.uppercase() } }
    }
    Surface(
        color = container,
        shape = RoundedCornerShape(12.dp),
        border = BorderStroke(MakoColors.hairlineWidth, accent.copy(alpha = 0.35f)),
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp),
    ) {
        Column(
            Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
            verticalArrangement = Arrangement.spacedBy(4.dp),
        ) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Dot(accent, size = 8.dp)
                Text(
                    headline,
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f),
                )
                if (status.app.isNotBlank() && status.app != headline) {
                    Text(
                        status.app,
                        style = MaterialTheme.typography.labelSmall,
                        fontFamily = MonoFamily,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                if (status.progress in 0..100) {
                    Text(
                        "${status.progress}%",
                        style = MaterialTheme.typography.labelSmall.tabular(),
                        color = accent,
                        fontWeight = FontWeight.SemiBold,
                    )
                }
            }
            if (status.message.isNotBlank()) {
                Text(
                    status.message,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            if (status.progress in 0..100) {
                LinearProgressIndicator(
                    progress = { (status.progress / 100f).coerceIn(0f, 1f) },
                    color = accent,
                    trackColor = accent.copy(alpha = 0.16f),
                    modifier = Modifier.fillMaxWidth().height(4.dp),
                )
            }
        }
    }
}

/**
 * Compact banner showing async worktree `setup_cmd` lifecycle state (rev 64).
 */
@Composable
internal fun WorktreeSetupBanner(
    status: WorktreeSetupStatus,
    onDismiss: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val failed = status.state == "failed" || status.state == "interrupted"
    val label = when (status.state) {
        "queued" -> stringResource(R.string.worktree_setup_queued)
        "running" -> stringResource(R.string.worktree_setup_running)
        "failed" -> stringResource(R.string.worktree_setup_failed)
        "interrupted" -> stringResource(R.string.worktree_setup_interrupted)
        else -> status.state
    }
    Surface(
        color = if (failed) MaterialTheme.colorScheme.errorContainer.copy(alpha = 0.5f)
        else MaterialTheme.colorScheme.secondaryContainer.copy(alpha = 0.55f),
        shape = RoundedCornerShape(12.dp),
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp),
    ) {
        Row(
            Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            if (failed) {
                Icon(
                    MakoIcons.Warn,
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.error,
                    modifier = Modifier.size(18.dp),
                )
            } else {
                CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
            }
            Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                Text(
                    label,
                    style = MaterialTheme.typography.labelLarge,
                    color = if (failed) MaterialTheme.colorScheme.onErrorContainer
                    else MaterialTheme.colorScheme.onSecondaryContainer,
                )
                if (status.error.isNotBlank()) {
                    Text(
                        status.error,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 2,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            if (failed) {
                IconButton(onClick = onDismiss, modifier = Modifier.size(28.dp)) {
                    Icon(MakoIcons.Close, stringResource(R.string.close), Modifier.size(16.dp))
                }
            }
        }
    }
}

/**
 * Dialog inspecting orphaned or interrupted worktree promotions (`ListWorktreeLeftovers`,
 * rev 80) with `resume_move`, `keep`, and `retire` resolution actions.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
internal fun WorktreeLeftoversDialog(
    mesh: Mesh,
    node: String,
    repo: String = "",
    sessionId: String = "",
    onDismiss: () -> Unit,
) {
    val act = actor()
    val resources = LocalResources.current
    val context = LocalContext.current
    var items by remember(node, repo, sessionId) { mutableStateOf<List<WorktreeLeftover>>(emptyList()) }
    var loading by remember(node, repo, sessionId) { mutableStateOf(true) }
    var busyToken by remember { mutableStateOf<String?>(null) }
    var error by remember(node, repo, sessionId) { mutableStateOf("") }
    var refreshNonce by remember(node, repo, sessionId) { mutableIntStateOf(0) }

    LaunchedEffect(node, repo, sessionId, refreshNonce) {
        loading = true
        error = ""
        try {
            items = mesh.listWorktreeLeftovers(node = node, repo = repo, sessionId = sessionId).leftoversList
        } catch (e: CancellationException) {
            throw e
        } catch (e: Throwable) {
            error = e.message.orEmpty().ifBlank { e.javaClass.simpleName }
        } finally {
            loading = false
        }
    }

    fun resolve(leftover: WorktreeLeftover, action: String) {
        if (busyToken != null) return
        busyToken = leftover.token
        act {
            try {
                val res = mesh.resolveWorktreeLeftover(
                    node = node,
                    token = leftover.token,
                    action = action,
                    allowModified = action == "retire" && leftover.modifiedFilesCount > 0,
                    allowUntracked = action == "retire" && leftover.untrackedFilesCount > 0,
                )
                val msg = res.message.ifBlank { resources.getString(R.string.worktree_leftover_resolved) }
                Toast.makeText(context, msg, Toast.LENGTH_SHORT).show()
                refreshNonce++
            } finally {
                busyToken = null
            }
        }
    }

    AlertDialog(
        onDismissRequest = { if (busyToken == null) onDismiss() },
        icon = { Icon(MakoIcons.Worktree, null) },
        title = {
            Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.fillMaxWidth()) {
                Text(stringResource(R.string.worktree_leftovers_title), Modifier.weight(1f))
                IconButton(enabled = !loading && busyToken == null, onClick = { refreshNonce++ }) {
                    Icon(MakoIcons.Refresh, stringResource(R.string.refresh), Modifier.size(20.dp))
                }
            }
        },
        text = {
            Box(Modifier.fillMaxWidth().heightIn(min = 120.dp, max = 420.dp)) {
                when {
                    loading && items.isEmpty() -> CircularProgressIndicator(Modifier.align(Alignment.Center))
                    error.isNotEmpty() && items.isEmpty() -> Column(
                        Modifier.align(Alignment.Center),
                        horizontalAlignment = Alignment.CenterHorizontally,
                        verticalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                        OutlinedButton(onClick = { refreshNonce++ }) { Text(stringResource(R.string.retry)) }
                    }
                    items.isEmpty() -> Column(
                        Modifier.align(Alignment.Center).padding(vertical = 12.dp),
                        horizontalAlignment = Alignment.CenterHorizontally,
                        verticalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        Text(stringResource(R.string.worktree_leftovers_empty), style = MaterialTheme.typography.titleSmall)
                        Text(
                            stringResource(R.string.worktree_leftovers_empty_body),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    else -> LazyColumn(
                        modifier = Modifier.fillMaxWidth(),
                        verticalArrangement = Arrangement.spacedBy(10.dp),
                    ) {
                        items(items, key = { it.token }) { item ->
                            val dirtyCount = item.modifiedFilesCount + item.untrackedFilesCount
                            val busy = busyToken == item.token
                            Surface(
                                color = MaterialTheme.colorScheme.surfaceContainerLow,
                                shape = RoundedCornerShape(12.dp),
                                border = BorderStroke(MakoColors.hairlineWidth, MakoColors.hairline),
                                modifier = Modifier.fillMaxWidth(),
                            ) {
                                Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
                                    Text(
                                        item.branch.ifBlank { baseName(item.worktreePath) },
                                        style = MaterialTheme.typography.titleSmall,
                                        fontWeight = FontWeight.SemiBold,
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis,
                                    )
                                    Text(
                                        dotted(
                                            item.phase.ifBlank { null },
                                            item.orphanReason.ifBlank { null },
                                            dirtyCount.takeIf { it > 0 }?.let { stringResource(R.string.worktree_leftover_dirty, it) },
                                        ),
                                        style = MaterialTheme.typography.labelSmall,
                                        fontFamily = MonoFamily,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                    if (item.worktreePath.isNotBlank()) {
                                        Text(
                                            item.worktreePath,
                                            style = MaterialTheme.typography.labelSmall,
                                            fontFamily = MonoFamily,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            maxLines = 1,
                                            overflow = TextOverflow.Ellipsis,
                                        )
                                    }
                                    if (item.inspectError.isNotBlank()) {
                                        Text(
                                            item.inspectError,
                                            style = MaterialTheme.typography.bodySmall,
                                            color = MaterialTheme.colorScheme.error,
                                            maxLines = 2,
                                            overflow = TextOverflow.Ellipsis,
                                        )
                                    }
                                    FlowRow(
                                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                                        verticalArrangement = Arrangement.spacedBy(4.dp),
                                    ) {
                                        if (item.worktreeExists) {
                                            FilledTonalButton(
                                                enabled = busyToken == null,
                                                contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                                                onClick = { resolve(item, "resume_move") },
                                            ) {
                                                if (busy) CircularProgressIndicator(Modifier.size(14.dp), strokeWidth = 2.dp)
                                                else Text(stringResource(R.string.worktree_leftover_resume))
                                            }
                                        }
                                        OutlinedButton(
                                            enabled = busyToken == null,
                                            contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                                            onClick = { resolve(item, "keep") },
                                        ) { Text(stringResource(R.string.worktree_leftover_keep)) }
                                        TextButton(
                                            enabled = busyToken == null,
                                            onClick = { resolve(item, "retire") },
                                        ) {
                                            Text(
                                                stringResource(R.string.worktree_leftover_retire),
                                                color = MaterialTheme.colorScheme.error,
                                            )
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        },
        confirmButton = {
            TextButton(enabled = busyToken == null, onClick = onDismiss) {
                Text(stringResource(R.string.close))
            }
        },
    )
}
