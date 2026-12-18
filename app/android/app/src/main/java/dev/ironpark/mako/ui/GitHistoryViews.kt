package dev.ironpark.mako.ui

import android.widget.Toast
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.outlined.Commit
import androidx.compose.material.icons.outlined.Difference
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.ironpark.mako.R
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.v2.GitCommit
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.v2.GitRun
import kotlinx.coroutines.launch

/** Formats a git commit hash cleanly for UI chips. */
internal fun shortCommitHash(hash: String): String = hash.trim().take(7)

@Composable
internal fun GitCommitDialog(
    files: ProjectFiles,
    repoRoot: String,
    changedCount: Int,
    onDismiss: () -> Unit,
    onCommitted: () -> Unit,
) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    var message by remember { mutableStateOf("") }
    var pushAfter by remember { mutableStateOf(false) }
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf("") }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        icon = { Icon(Icons.Outlined.Commit, null) },
        title = { Text(stringResource(R.string.git_commit_title)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(
                    stringResource(R.string.git_commit_summary, changedCount),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = message,
                    onValueChange = { message = it },
                    enabled = !busy,
                    label = { Text(stringResource(R.string.git_commit_message)) },
                    placeholder = { Text(stringResource(R.string.git_commit_message_hint)) },
                    minLines = 2,
                    maxLines = 5,
                    modifier = Modifier.fillMaxWidth(),
                )
                Row(
                    Modifier.fillMaxWidth().clickable(enabled = !busy) { pushAfter = !pushAfter },
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Checkbox(checked = pushAfter, onCheckedChange = { if (!busy) pushAfter = it }, enabled = !busy)
                    Text(stringResource(R.string.git_push_after_commit), style = MaterialTheme.typography.bodyMedium)
                }
                if (error.isNotEmpty()) {
                    Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }
            }
        },
        dismissButton = {
            TextButton(enabled = !busy, onClick = onDismiss) { Text(stringResource(R.string.cancel)) }
        },
        confirmButton = {
            Button(
                enabled = !busy && message.isNotBlank(),
                onClick = {
                    busy = true
                    error = ""
                    scope.launch {
                        try {
                            files.gitRun(
                                GitRun.newBuilder()
                                    .setRoot(repoRoot)
                                    .setOp("commit")
                                    .setMessage(message.trim())
                                    .build(),
                            )
                            if (pushAfter) {
                                files.gitRun(
                                    GitRun.newBuilder()
                                        .setRoot(repoRoot)
                                        .setOp("push")
                                        .build(),
                                )
                            }
                            Toast.makeText(
                                context,
                                if (pushAfter) R.string.git_committed_and_pushed else R.string.git_committed,
                                Toast.LENGTH_SHORT,
                            ).show()
                            onCommitted()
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
                    Spacer(Modifier.width(8.dp))
                }
                Text(stringResource(R.string.git_commit_action))
            }
        },
    )
}

@Composable
internal fun GitCommitRow(commit: GitCommit, onClick: () -> Unit) {
    Column(
        Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick)
            .padding(horizontal = 16.dp, vertical = 10.dp),
        verticalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            Surface(color = MaterialTheme.colorScheme.surfaceContainerHigh, shape = CircleShape) {
                Text(
                    shortCommitHash(commit.hash),
                    style = MaterialTheme.typography.labelSmall,
                    fontFamily = FontFamily.Monospace,
                    modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                )
            }
            Text(
                commit.subject.ifBlank { shortCommitHash(commit.hash) },
                style = MaterialTheme.typography.bodyMedium,
                fontWeight = FontWeight.Medium,
                maxLines = 2,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
        }
        Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            Text(
                dotted(commit.author, if (commit.hasTime()) ago(commit.time.millis()) else ""),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            for (ref in commit.refsList.take(2)) {
                Surface(color = MaterialTheme.colorScheme.secondaryContainer, shape = CircleShape) {
                    Text(
                        ref,
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSecondaryContainer,
                        maxLines = 1,
                        modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                    )
                }
            }
        }
    }
}

@Composable
internal fun CommitDetailDialog(
    files: ProjectFiles,
    repoRoot: String,
    hash: String,
    onDismiss: () -> Unit,
) {
    var selectedFile by remember(hash) { mutableStateOf<GitFile?>(null) }
    var refresh by remember(hash) { mutableIntStateOf(0) }
    val info = remoteLoad(files, repoRoot, hash, refresh) { files.gitShow(repoRoot, hash) }

    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false),
    ) {
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.surface) {
            Column(Modifier.fillMaxSize().safeDrawingPadding()) {
                val activeFile = selectedFile
                Row(
                    Modifier.fillMaxWidth().heightIn(min = 56.dp).padding(horizontal = 4.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    IconButton(onClick = { if (activeFile != null) selectedFile = null else onDismiss() }) {
                        Icon(
                            if (activeFile != null) Icons.AutoMirrored.Filled.ArrowBack else Icons.Filled.Close,
                            stringResource(if (activeFile != null) R.string.back else R.string.close),
                        )
                    }
                    Column(Modifier.weight(1f)) {
                        Text(
                            activeFile?.path ?: shortCommitHash(hash),
                            style = MaterialTheme.typography.titleMedium,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                        if (activeFile != null) {
                            Text(
                                shortCommitHash(hash),
                                style = MaterialTheme.typography.labelSmall,
                                fontFamily = FontFamily.Monospace,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                }
                HorizontalDivider(color = MakoColors.subtleDivider)
                if (activeFile != null) {
                    val diffRes = remoteLoad(files, repoRoot, hash, activeFile.path) {
                        files.diffCommit(repoRoot, activeFile.path, activeFile.from, hash)
                    }
                    RemoteContent(diffRes, retry = { refresh++ }) { d ->
                        when {
                            d.binary -> Message(stringResource(R.string.binary_diff), stringResource(R.string.binary_diff_body))
                            d.linesCount == 0 -> Message(stringResource(R.string.diff_empty), stringResource(R.string.diff_empty_body))
                            else -> SourceViewer(d.linesList.map { SourceLine(it.text, it.new, it.old, it.op) }, diff = true)
                        }
                    }
                } else {
                    RemoteContent(info, retry = { refresh++ }) { detail ->
                        LazyColumn(
                            Modifier.fillMaxSize(),
                            contentPadding = PaddingValues(16.dp),
                            verticalArrangement = Arrangement.spacedBy(10.dp),
                        ) {
                            item {
                                Surface(
                                    color = MaterialTheme.colorScheme.surfaceContainerLow,
                                    shape = RoundedCornerShape(14.dp),
                                    border = MakoColors.cardBorderStroke,
                                    modifier = Modifier.fillMaxWidth(),
                                ) {
                                    Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
                                        Text(detail.commit.subject, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
                                        Text(
                                            dotted(
                                                detail.commit.author,
                                                detail.email,
                                                if (detail.commit.hasTime()) ago(detail.commit.time.millis()) else "",
                                            ),
                                            style = MaterialTheme.typography.bodySmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                        if (detail.body.isNotBlank()) {
                                            HorizontalDivider(color = MakoColors.subtleDivider)
                                            Text(detail.body.trim(), style = MaterialTheme.typography.bodySmall)
                                        }
                                    }
                                }
                            }
                            item {
                                Text(
                                    stringResource(R.string.git_changed_files, detail.filesCount),
                                    style = MaterialTheme.typography.titleSmall,
                                    color = MaterialTheme.colorScheme.primary,
                                )
                            }
                            items(detail.filesList, key = { it.path }) { f ->
                                Surface(
                                    color = MaterialTheme.colorScheme.surfaceContainerLow,
                                    shape = RoundedCornerShape(12.dp),
                                    modifier = Modifier.fillMaxWidth().clickable { selectedFile = f },
                                ) {
                                    Row(
                                        Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                                        verticalAlignment = Alignment.CenterVertically,
                                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                                    ) {
                                        Icon(Icons.Outlined.Difference, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                                        Text(f.path, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f))
                                        Text("+${f.added} −${f.removed}", style = MaterialTheme.typography.labelSmall.tabular(), color = MaterialTheme.colorScheme.onSurfaceVariant)
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}
