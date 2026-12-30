package dev.ironpark.mako.ui

import android.widget.Toast
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Commit
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.ironpark.mako.R
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.GitCommit
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.v2.GitRun
import dev.ironpark.mako.v2.GitWorktreeListEntry
import dev.ironpark.mako.v2.Worktree
import dev.ironpark.mako.workspace.Folder
import kotlin.math.max
import kotlin.math.min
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
                    fontFamily = MonoFamily,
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
                            if (activeFile != null) MakoIcons.Back else MakoIcons.Close,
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
                                fontFamily = MonoFamily,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                }
                HorizontalDivider(color = MakoColors.hairline)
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
                                            HorizontalDivider(color = MakoColors.hairline)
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
                                        Icon(MakoIcons.Diff, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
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

/** Validates a user-entered git branch name against common invalid patterns. */
internal fun isValidGitBranchName(name: String): Boolean {
    val s = name.trim()
    if (s.isEmpty() || s.startsWith("-") || s.startsWith("/") || s.endsWith("/") || s.endsWith(".")) return false
    if (".." in s || "//" in s || "@{" in s || s.endsWith(".lock")) return false
    return s.none { it.isWhitespace() || it in "~^:?*[\\]" || it.code < 0x20 }
}

/** Orders registered git worktrees with the main worktree first, then by branch/path. */
internal fun sortGitWorktrees(worktrees: List<GitWorktreeListEntry>): List<GitWorktreeListEntry> =
    worktrees.sortedWith(
        compareByDescending<GitWorktreeListEntry> { it.main }
            .thenBy { it.branch.ifBlank { it.path }.lowercase() },
    )

/**
 * Dialog for switching local/remote branches or creating a new branch on a repo.
 */
@Composable
internal fun GitBranchesDialog(
    files: ProjectFiles,
    git: GitChanges,
    onDismiss: () -> Unit,
    onChanged: () -> Unit,
) {
    val resources = LocalResources.current
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val repoRoot = git.root
    var newBranch by remember { mutableStateOf("") }
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf("") }

    val localBranches = remember(git.branchesList, git.branch) {
        git.branchesList.distinct().sortedWith(compareByDescending<String> { it == git.branch }.thenBy { it.lowercase() })
    }
    val remoteBranches = remember(git.remoteBranchesList, localBranches) {
        val localSet = localBranches.toSet()
        git.remoteBranchesList.distinct().filter { rb ->
            rb.substringAfter('/', rb) !in localSet
        }.sorted()
    }

    fun runBranchOp(op: String, branchName: String, toastRes: Int) {
        if (busy) return
        busy = true
        error = ""
        scope.launch {
            try {
                files.gitRun(
                    GitRun.newBuilder()
                        .setRoot(repoRoot)
                        .setOp(op)
                        .setBranch(branchName)
                        .build(),
                )
                Toast.makeText(context, resources.getString(toastRes, branchName), Toast.LENGTH_SHORT).show()
                onChanged()
            } catch (e: Throwable) {
                error = e.message.orEmpty().ifBlank { e.javaClass.simpleName }
            } finally {
                busy = false
            }
        }
    }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        icon = { Icon(MakoIcons.Worktree, null) },
        title = { Text(stringResource(R.string.git_branches_title)) },
        text = {
            Column(
                modifier = Modifier.fillMaxWidth().heightIn(max = 420.dp),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    OutlinedTextField(
                        value = newBranch,
                        onValueChange = { newBranch = it; error = "" },
                        label = { Text(stringResource(R.string.git_branch_new)) },
                        placeholder = { Text(stringResource(R.string.git_branch_new_hint)) },
                        singleLine = true,
                        enabled = !busy,
                        modifier = Modifier.weight(1f),
                    )
                    FilledTonalButton(
                        enabled = !busy && isValidGitBranchName(newBranch),
                        onClick = { runBranchOp("branch", newBranch.trim(), R.string.git_branch_switched) },
                    ) { Text(stringResource(R.string.git_branch_create)) }
                }
                if (error.isNotEmpty()) {
                    Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }
                LazyColumn(
                    modifier = Modifier.fillMaxWidth().weight(1f, fill = false),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    if (localBranches.isNotEmpty()) {
                        item(key = "local-h") {
                            Text(
                                stringResource(R.string.git_branches_local),
                                style = MaterialTheme.typography.labelLarge,
                                color = MaterialTheme.colorScheme.primary,
                            )
                        }
                        items(localBranches, key = { "l:$it" }) { b ->
                            val current = b == git.branch
                            Surface(
                                color = if (current) MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.45f)
                                else MaterialTheme.colorScheme.surfaceContainerLow,
                                shape = RoundedCornerShape(10.dp),
                                border = BorderStroke(
                                    MakoColors.hairlineWidth,
                                    if (current) MaterialTheme.colorScheme.primary else MakoColors.hairline,
                                ),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable(enabled = !busy && !current) {
                                        runBranchOp("checkout", b, R.string.git_branch_switched)
                                    },
                            ) {
                                Row(
                                    Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                                ) {
                                    Text(
                                        b,
                                        style = MaterialTheme.typography.bodyMedium,
                                        fontFamily = MonoFamily,
                                        fontWeight = if (current) FontWeight.SemiBold else FontWeight.Normal,
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis,
                                        modifier = Modifier.weight(1f),
                                    )
                                    if (current) {
                                        Icon(MakoIcons.Check, null, Modifier.size(16.dp), tint = MaterialTheme.colorScheme.primary)
                                    }
                                }
                            }
                        }
                    }
                    if (remoteBranches.isNotEmpty()) {
                        item(key = "remote-h") {
                            Text(
                                stringResource(R.string.git_branches_remote),
                                style = MaterialTheme.typography.labelLarge,
                                color = MaterialTheme.colorScheme.primary,
                                modifier = Modifier.padding(top = 6.dp),
                            )
                        }
                        items(remoteBranches, key = { "r:$it" }) { rb ->
                            Surface(
                                color = MaterialTheme.colorScheme.surfaceContainerLow,
                                shape = RoundedCornerShape(10.dp),
                                border = BorderStroke(MakoColors.hairlineWidth, MakoColors.hairline),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable(enabled = !busy) {
                                        runBranchOp("track", rb, R.string.git_branch_switched)
                                    },
                            ) {
                                Text(
                                    rb,
                                    style = MaterialTheme.typography.bodySmall,
                                    fontFamily = MonoFamily,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis,
                                    modifier = Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                                )
                            }
                        }
                    }
                }
            }
        },
        confirmButton = {
            TextButton(enabled = !busy, onClick = onDismiss) { Text(stringResource(R.string.close)) }
        },
    )
}

/**
 * Dialog listing registered git worktrees for the current repository (`GitStatus.worktrees=true`,
 * rev 82) with one-tap navigation into a worktree folder and safe worktree removal.
 */
@Composable
internal fun GitWorktreesDialog(
    files: ProjectFiles,
    repoRoot: String,
    worktrees: List<GitWorktreeListEntry>,
    onOpenPath: (String) -> Unit,
    onDismiss: () -> Unit,
    onChanged: () -> Unit,
) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val sorted = remember(worktrees) { sortGitWorktrees(worktrees) }
    var busyPath by remember { mutableStateOf<String?>(null) }
    var confirmRemove by remember { mutableStateOf<GitWorktreeListEntry?>(null) }
    var error by remember { mutableStateOf("") }

    AlertDialog(
        onDismissRequest = { if (busyPath == null) onDismiss() },
        icon = { Icon(MakoIcons.Worktree, null) },
        title = { Text(stringResource(R.string.git_worktrees_title)) },
        text = {
            Column(
                modifier = Modifier.fillMaxWidth().heightIn(max = 400.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                if (error.isNotEmpty()) {
                    Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }
                if (sorted.isEmpty()) {
                    Text(
                        stringResource(R.string.git_worktrees_empty),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                } else {
                    LazyColumn(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                        items(sorted, key = { it.path }) { wt ->
                            val isCurrent = wt.path == repoRoot
                            Surface(
                                color = if (isCurrent) MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.4f)
                                else MaterialTheme.colorScheme.surfaceContainerLow,
                                shape = RoundedCornerShape(12.dp),
                                border = BorderStroke(
                                    MakoColors.hairlineWidth,
                                    if (isCurrent) MaterialTheme.colorScheme.primary else MakoColors.hairline,
                                ),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable(enabled = busyPath == null && wt.path.isNotBlank()) {
                                        onDismiss()
                                        onOpenPath(wt.path)
                                    },
                            ) {
                                Row(
                                    Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                                ) {
                                    Icon(
                                        MakoIcons.Folder,
                                        null,
                                        Modifier.size(18.dp),
                                        tint = if (isCurrent) MaterialTheme.colorScheme.primary
                                        else MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                    Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                                        Text(
                                            wt.branch.ifBlank { baseName(wt.path) },
                                            style = MaterialTheme.typography.bodyMedium,
                                            fontWeight = FontWeight.SemiBold,
                                            maxLines = 1,
                                            overflow = TextOverflow.Ellipsis,
                                        )
                                        Text(
                                            dotted(
                                                shortCommitHash(wt.head).takeIf { it.isNotEmpty() },
                                                if (wt.main) stringResource(R.string.git_worktree_main) else null,
                                                if (wt.dirty) stringResource(R.string.git_worktree_dirty) else null,
                                                if (wt.locked) stringResource(R.string.git_worktree_locked) else null,
                                                if (wt.prunable) stringResource(R.string.git_worktree_prunable) else null,
                                            ),
                                            style = MaterialTheme.typography.labelSmall,
                                            fontFamily = MonoFamily,
                                            color = if (wt.dirty) StatusColors.Needs else MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                        Text(
                                            wt.path,
                                            style = MaterialTheme.typography.labelSmall,
                                            fontFamily = MonoFamily,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            maxLines = 1,
                                            overflow = TextOverflow.Ellipsis,
                                        )
                                    }
                                    if (!wt.main && !wt.bare) {
                                        IconButton(
                                            enabled = busyPath == null,
                                            onClick = { confirmRemove = wt },
                                        ) {
                                            if (busyPath == wt.path) {
                                                CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                                            } else {
                                                Icon(
                                                    MakoIcons.Trash,
                                                    stringResource(R.string.git_worktree_remove),
                                                    tint = MaterialTheme.colorScheme.error,
                                                    modifier = Modifier.size(18.dp),
                                                )
                                            }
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
            TextButton(enabled = busyPath == null, onClick = onDismiss) { Text(stringResource(R.string.close)) }
        },
    )

    val pending = confirmRemove
    if (pending != null) {
        AlertDialog(
            onDismissRequest = { if (busyPath == null) confirmRemove = null },
            title = { Text(stringResource(R.string.git_worktree_remove)) },
            text = {
                Text(
                    stringResource(
                        if (pending.dirty) R.string.git_worktree_remove_dirty_body else R.string.git_worktree_remove_body,
                        pending.branch.ifBlank { baseName(pending.path) },
                    ),
                )
            },
            confirmButton = {
                TextButton(
                    enabled = busyPath == null,
                    onClick = {
                        val target = pending
                        confirmRemove = null
                        busyPath = target.path
                        error = ""
                        scope.launch {
                            try {
                                files.gitRun(
                                    GitRun.newBuilder()
                                        .setRoot(repoRoot)
                                        .setOp("remove_worktree")
                                        .setWorktree(
                                            Worktree.newBuilder()
                                                .setRepo(repoRoot)
                                                .setPath(target.path)
                                                .setBranch(target.branch)
                                                .build(),
                                        )
                                        .setForce(target.dirty)
                                        .build(),
                                )
                                Toast.makeText(context, R.string.git_worktree_removed, Toast.LENGTH_SHORT).show()
                                onChanged()
                            } catch (e: Throwable) {
                                error = e.message.orEmpty().ifBlank { e.javaClass.simpleName }
                            } finally {
                                busyPath = null
                            }
                        }
                    },
                ) {
                    Text(stringResource(R.string.delete), color = MaterialTheme.colorScheme.error)
                }
            },
            dismissButton = {
                TextButton(onClick = { confirmRemove = null }) { Text(stringResource(R.string.cancel)) }
            },
        )
    }
}
