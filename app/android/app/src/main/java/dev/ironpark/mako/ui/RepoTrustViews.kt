package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.horizontalScroll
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
import androidx.compose.material.icons.outlined.Close
import androidx.compose.material.icons.outlined.Security
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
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
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.net.MakoException
import dev.ironpark.mako.v2.RepoTrust
import dev.ironpark.mako.v2.TrustedFile
import kotlinx.coroutines.CancellationException

/**
 * Escapes control and bidirectional reordering characters so repository command
 * files shown for user trust cannot disguise hidden commands (matching
 * `protocol.Printable` requirement in docs/protocol.md).
 */
internal fun printableRepoContent(raw: String): String = buildString(raw.length) {
    for (ch in raw) {
        when {
            ch == '\n' || ch == '\t' -> append(ch)
            ch == '\r' -> append("\\r")
            Character.isISOControl(ch) || ch in '\u200e'..'\u200f' || ch in '\u202a'..'\u202e' || ch in '\u2066'..'\u2069' ->
                append("\\u%04x".format(ch.code))
            else -> append(ch)
        }
    }
}

/**
 * Notice banner shown in SessionScreen when a worktree's `.mako/worktree.toml`
 * `setup_cmd` was skipped because the repository command file is not trusted yet.
 */
@Composable
internal fun SkippedHooksBanner(
    path: String,
    onReview: () -> Unit,
    onDismiss: () -> Unit,
    modifier: Modifier = Modifier,
) {
    Surface(
        color = StatusColors.Waiting.copy(alpha = 0.10f),
        shape = RoundedCornerShape(12.dp),
        border = BorderStroke(MakoColors.hairlineWidth, StatusColors.Waiting.copy(alpha = 0.35f)),
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp),
    ) {
        Row(
            Modifier.padding(start = 12.dp, end = 4.dp, top = 8.dp, bottom = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(
                Icons.Outlined.Security,
                contentDescription = null,
                modifier = Modifier.size(18.dp),
                tint = StatusColors.Waiting,
            )
            Spacer(Modifier.width(8.dp))
            Column(Modifier.weight(1f)) {
                Text(
                    stringResource(R.string.repo_trust_skipped_title),
                    style = MaterialTheme.typography.labelMedium,
                    fontWeight = FontWeight.SemiBold,
                    color = StatusColors.Waiting,
                )
                Text(
                    baseName(path),
                    style = MaterialTheme.typography.bodySmall,
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            TextButton(onClick = onReview) { Text(stringResource(R.string.review)) }
            IconButton(onClick = onDismiss, modifier = Modifier.size(30.dp)) {
                Icon(
                    Icons.Outlined.Close,
                    contentDescription = stringResource(R.string.dismiss),
                    modifier = Modifier.size(16.dp),
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }
}

/**
 * Dialog displaying a repository command file in full (with control characters
 * escaped) and trusting it by its SHA-256 on [node] (revision 55). If the file
 * changes before the user confirms, handles `CodeChanged` by requiring reload.
 */
@Composable
internal fun RepoTrustDialog(
    mesh: Mesh,
    node: String,
    path: String,
    onDismiss: () -> Unit,
    onTrusted: () -> Unit,
) {
    var file by remember(node, path) { mutableStateOf<TrustedFile?>(null) }
    var loading by remember(node, path) { mutableStateOf(true) }
    var busy by remember(node, path) { mutableStateOf(false) }
    var changed by remember(node, path) { mutableStateOf(false) }
    var error by remember(node, path) { mutableStateOf("") }
    var reloadNonce by remember(node, path) { mutableIntStateOf(0) }
    val act = actor()

    LaunchedEffect(node, path, reloadNonce) {
        loading = true
        error = ""
        try {
            val info = mesh.repoTrust(
                RepoTrust.newBuilder()
                    .setNodeId(node)
                    .setOp("")
                    .setPath(path)
                    .build(),
            )
            val f = info.filesList.firstOrNull()
            if (f == null) {
                error = "No command file returned"
            } else {
                file = f
                changed = false
            }
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            error = e.message ?: e.toString()
        } finally {
            loading = false
        }
    }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        icon = { Icon(Icons.Outlined.Security, null) },
        title = { Text(stringResource(R.string.repo_trust_dialog_title)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    stringResource(R.string.repo_trust_dialog_body),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                val shown = file
                when {
                    loading -> Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                        Text(stringResource(R.string.loading), style = MaterialTheme.typography.bodySmall)
                    }
                    shown != null -> {
                        Text(
                            shown.path.ifEmpty { path },
                            style = MaterialTheme.typography.labelSmall,
                            fontFamily = FontFamily.Monospace,
                            color = MaterialTheme.colorScheme.onSurface,
                        )
                        if (shown.sha256.isNotEmpty()) {
                            Text(
                                "SHA-256: ${shown.sha256.take(16)}…",
                                style = MaterialTheme.typography.labelSmall,
                                fontFamily = FontFamily.Monospace,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                        Surface(
                            color = MaterialTheme.colorScheme.surfaceContainerHighest,
                            shape = RoundedCornerShape(10.dp),
                            border = MakoColors.cardBorderStroke,
                            modifier = Modifier.fillMaxWidth().heightIn(max = 220.dp),
                        ) {
                            val text = remember(shown.content) {
                                printableRepoContent(shown.content.toStringUtf8())
                            }
                            Text(
                                text,
                                style = MaterialTheme.typography.bodySmall,
                                fontFamily = FontFamily.Monospace,
                                softWrap = false,
                                modifier = Modifier
                                    .verticalScroll(rememberScrollState())
                                    .horizontalScroll(rememberScrollState())
                                    .padding(10.dp),
                            )
                        }
                        if (changed) {
                            Text(
                                stringResource(R.string.repo_trust_changed),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.error,
                            )
                        }
                    }
                }
                if (error.isNotEmpty()) {
                    Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }
            }
        },
        confirmButton = {
            val shown = file
            when {
                changed -> OutlinedButton(enabled = !loading && !busy, onClick = { reloadNonce++ }) {
                    Text(stringResource(R.string.reload))
                }
                shown != null && !shown.trusted -> Button(
                    enabled = !loading && !busy,
                    onClick = {
                        busy = true
                        error = ""
                        act {
                            try {
                                mesh.repoTrust(
                                    RepoTrust.newBuilder()
                                        .setNodeId(node)
                                        .setOp("trust")
                                        .setPath(path)
                                        .setSha256(shown.sha256)
                                        .build(),
                                )
                                onTrusted()
                                onDismiss()
                            } catch (e: MakoException) {
                                if (e.code == MakoException.CHANGED) {
                                    changed = true
                                } else {
                                    error = e.message ?: e.toString()
                                }
                            } finally {
                                busy = false
                            }
                        }
                    },
                ) {
                    if (busy) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp, color = MaterialTheme.colorScheme.onPrimary)
                    else Text(stringResource(R.string.repo_trust_allow))
                }
                shown != null && shown.trusted -> TextButton(onClick = onDismiss) {
                    Text(stringResource(R.string.repo_trust_already))
                }
            }
        },
        dismissButton = {
            TextButton(enabled = !busy, onClick = onDismiss) { Text(stringResource(R.string.close)) }
        },
    )
}
