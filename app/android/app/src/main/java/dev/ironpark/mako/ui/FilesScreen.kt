package dev.ironpark.mako.ui

import android.text.format.Formatter
import android.widget.Toast
import androidx.activity.compose.BackHandler
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.clickable
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Image
import androidx.compose.material.icons.outlined.PictureAsPdf
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.saveable.rememberSaveableStateHolder
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.platform.LocalSoftwareKeyboardController
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.net.FileClip
import dev.ironpark.mako.net.FileOps
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.util.relativeRemote
import dev.ironpark.mako.util.remoteJoin
import dev.ironpark.mako.util.remoteParent
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.v2.GitRun
import dev.ironpark.mako.workspace.Folder
import java.io.File
import kotlin.math.max
import kotlin.math.min
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun FilesScreen(files: ProjectFiles, root: String, nodeName: String, onBack: () -> Unit, initialSection: Int = 0) {
    var path by rememberSaveable(root) { mutableStateOf(root.ifBlank { "~" }) }
    var resolvedRoot by rememberSaveable(root) { mutableStateOf("") }
    var refresh by remember { mutableIntStateOf(0) }
    var section by rememberSaveable { mutableIntStateOf(initialSection) }
    var hidden by rememberSaveable { mutableStateOf(false) }
    var searching by rememberSaveable { mutableStateOf(false) }
    var query by rememberSaveable { mutableStateOf("") }
    var contents by rememberSaveable { mutableStateOf(false) }
    var selected by rememberSaveable { mutableStateOf("") }
    var selectedRoot by rememberSaveable { mutableStateOf("") }
    var selectedLine by rememberSaveable { mutableLongStateOf(0L) }
    var diffPath by rememberSaveable { mutableStateOf("") }
    var diffFrom by rememberSaveable { mutableStateOf("") }
    var deleted by rememberSaveable { mutableStateOf(false) }
    // The files a file's links led from, to go back to, latest last, as path and line.
    var trail by rememberSaveable { mutableStateOf(listOf<String>()) }
    val scrolls = rememberSaveableStateHolder()
    val context = LocalContext.current
    val resources = LocalResources.current
    val scope = rememberCoroutineScope()
    val clip by FileOps.clip.collectAsState()
    var ask by remember { mutableStateOf<FileAsk?>(null) }
    var committingRoot by remember { mutableStateOf<Pair<String, Int>?>(null) }
    var inspectCommit by remember { mutableStateOf<Pair<String, String>?>(null) }
    var discardTarget by remember { mutableStateOf<Pair<String, GitFile>?>(null) }
    var branchesTarget by remember { mutableStateOf<GitChanges?>(null) }
    var worktreesTarget by remember { mutableStateOf<GitChanges?>(null) }
    var gitBusy by remember { mutableStateOf(false) }
    // A file operation goes off the screen's thread; the folder is read
    // again after it, and a failure says why.
    fun run(work: suspend () -> Unit) {
        scope.launch {
            try { work() }
            catch (e: CancellationException) { throw e }
            catch (e: Exception) { Toast.makeText(context, e.message ?: e.toString(), Toast.LENGTH_LONG).show() }
            refresh++
        }
    }
    val focus = LocalFocusManager.current
    val keyboard = LocalSoftwareKeyboardController.current
    val directory = remoteLoad(files, path, refresh) { files.list(path) }
    val currentPath = (directory as? RemoteLoad.Ready)?.value?.path ?: path
    LaunchedEffect(currentPath, directory) {
        if (directory is RemoteLoad.Ready && resolvedRoot.isEmpty()) resolvedRoot = currentPath
    }

    fun open(fullPath: String, line: Long = 0, change: GitFile? = null, repoRoot: String = resolvedRoot) {
        focus.clearFocus()
        keyboard?.hide()
        selectedRoot = repoRoot
        selectedLine = line
        diffPath = change?.path.orEmpty()
        diffFrom = change?.from.orEmpty()
        deleted = change?.status == "deleted"
        selected = fullPath
    }
    fun closeSearch() {
        searching = false
        query = ""
        focus.clearFocus()
        keyboard?.hide()
    }
    fun back() {
        when {
            trail.isNotEmpty() -> {
                val (from, line) = trail.last().split('\n', limit = 2).let { it[0] to (it.getOrNull(1)?.toLongOrNull() ?: 0L) }
                trail = trail.dropLast(1)
                open(from, line, repoRoot = selectedRoot)
            }
            selected.isNotEmpty() -> selected = ""
            searching -> closeSearch()
            section == 0 && resolvedRoot.isNotEmpty() && relativeRemote(resolvedRoot, currentPath).isNotEmpty() -> path = remoteParent(currentPath)
            else -> onBack()
        }
    }
    val canStepBack = trail.isNotEmpty() || selected.isNotEmpty() || searching ||
        (section == 0 && resolvedRoot.isNotEmpty() && relativeRemote(resolvedRoot, currentPath).isNotEmpty())
    BackHandler(enabled = canStepBack) { back() }
    if (selected.isNotEmpty()) {
        key(selected, diffPath) {
            ProjectFileScreen(files, selectedRoot, selected, selectedLine, diffPath, diffFrom, deleted, onBack = { back() },
                onFile = { link ->
                    if (link.folder) {
                        trail = emptyList()
                        selected = ""
                        section = 0
                        closeSearch()
                        path = link.path
                    } else {
                        trail = trail + "$selected\n$selectedLine"
                        open(link.path, link.line, repoRoot = selectedRoot)
                    }
                })
        }
        return
    }

    ask?.let { a ->
        FileAskDialog(a, onDismiss = { ask = null }) { name ->
            ask = null
            run {
                when (a) {
                    is FileAsk.Create -> files.op(a.op, remoteJoin(a.dir, name))
                    is FileAsk.Rename -> files.op(FileOps.RENAME, a.path, remoteJoin(remoteParent(a.path), name))
                    is FileAsk.Delete -> {
                        files.op(FileOps.DELETE, a.path)
                        if (FileOps.clip.value?.let { it.node == files.node && it.path == a.path } == true) FileOps.clip.value = null
                    }
                }
            }
        }
    }
    Scaffold(topBar = {
        TopAppBar(
            title = {
                Column {
                    Text(stringResource(R.string.project_files), style = MaterialTheme.typography.titleMedium)
                    Text(dotted(nodeName, baseName(resolvedRoot.ifEmpty { root })), style = MaterialTheme.typography.bodySmall,
                        maxLines = 1, overflow = TextOverflow.Ellipsis)
                }
            },
            navigationIcon = { IconButton(onClick = { back() }) { Icon(MakoIcons.Back, stringResource(R.string.back)) } },
            actions = {
                IconButton(enabled = resolvedRoot.isNotEmpty(), onClick = { if (searching) closeSearch() else searching = true }) {
                    Icon(if (searching) MakoIcons.Close else MakoIcons.Search,
                        stringResource(if (searching) R.string.close_search else R.string.search_files))
                }
                IconButton(onClick = { refresh++ }) { Icon(MakoIcons.Refresh, stringResource(R.string.refresh)) }
                var menu by remember { mutableStateOf(false) }
                IconButton(onClick = { menu = true }) { Icon(MakoIcons.More, stringResource(R.string.file_options)) }
                DropdownMenu(menu, onDismissRequest = { menu = false }) {
                    if (section == 0 && !searching && directory is RemoteLoad.Ready) {
                        DropdownMenuItem(text = { Text(stringResource(R.string.new_file)) }, onClick = { menu = false; ask = FileAsk.Create(currentPath, FileOps.CREATE) })
                        DropdownMenuItem(text = { Text(stringResource(R.string.new_folder)) }, onClick = { menu = false; ask = FileAsk.Create(currentPath, FileOps.MKDIR) })
                        clip?.let { c ->
                            DropdownMenuItem(text = { Text(stringResource(R.string.paste_named, baseName(c.path))) }, onClick = {
                                menu = false
                                if (c.cut) FileOps.clip.value = null // a move is pasted once
                                run {
                                    val left = files.paste(c, currentPath)
                                    if (left.isNotEmpty()) Toast.makeText(
                                        context,
                                        resources.getString(
                                            if (c.cut) R.string.links_left_kept else R.string.links_left,
                                            left.take(3).joinToString(", ") + if (left.size > 3) "…" else "", left.size,
                                        ),
                                        Toast.LENGTH_LONG,
                                    ).show()
                                }
                            })
                        }
                        HorizontalDivider()
                    }
                    DropdownMenuItem(text = { Text(stringResource(R.string.show_hidden_files)) },
                        trailingIcon = { Checkbox(hidden, onCheckedChange = null) },
                        onClick = { hidden = !hidden; menu = false })
                }
            },
        )
    }) { padding ->
        Column(Modifier.fillMaxSize().padding(padding).consumeWindowInsets(padding).imePadding()) {
            if (searching) {
                val requester = remember { FocusRequester() }
                OutlinedTextField(query, onValueChange = { query = it }, singleLine = true,
                    label = { Text(stringResource(if (contents) R.string.search_contents else R.string.search_names)) },
                    trailingIcon = {
                        if (query.isNotEmpty()) IconButton(onClick = { query = "" }) {
                            Icon(MakoIcons.Close, stringResource(R.string.clear_search))
                        }
                    },
                    modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp).focusRequester(requester))
                LaunchedEffect(Unit) { requester.requestFocus() }
                Row(Modifier.padding(horizontal = 12.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    FilterChip(!contents, onClick = { contents = false }, label = { Text(stringResource(R.string.search_names)) })
                    FilterChip(contents, onClick = { contents = true }, label = { Text(stringResource(R.string.search_contents)) })
                }
                FileSearch(files, resolvedRoot, query, contents, refresh, retry = { refresh++ }, onOpen = { name, line -> open(remoteJoin(resolvedRoot, name), line) })
            } else {
                Row(Modifier.padding(horizontal = 12.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    FilterChip(section == 0, onClick = { section = 0 }, label = { Text(stringResource(R.string.files)) })
                    FilterChip(section == 1, onClick = { section = 1 }, label = { Text(stringResource(R.string.git_changes)) })
                    FilterChip(section == 2, onClick = { section = 2 }, label = { Text(stringResource(R.string.git_history)) })
                }
                if (section == 0) {
                    Breadcrumbs(resolvedRoot, currentPath, onOpen = { path = it })
                    RemoteContent(directory, retry = { refresh++ }) { dir ->
                        val entries = remember(dir, hidden) { dir.entriesList.filter { hidden || !it.name.startsWith('.') } }
                        if (entries.isEmpty()) Message(stringResource(R.string.folder_empty), stringResource(R.string.folder_empty_body))
                        else scrolls.SaveableStateProvider("dir:${dir.path}") {
                            LazyColumn(Modifier.fillMaxSize(), contentPadding = PaddingValues(bottom = 16.dp)) {
                                items(entries, key = { it.name }) { entry ->
                                    val size = if (entry.dir) "" else Formatter.formatShortFileSize(LocalContext.current, entry.size)
                                    val full = remoteJoin(dir.path, entry.name)
                                    var actions by remember { mutableStateOf(false) }
                                    Box {
                                        FileRow(entry.name, dotted(size, if (entry.link) stringResource(R.string.symbolic_link) else "",
                                            if (entry.ignored) stringResource(R.string.git_ignored) else ""),
                                            if (entry.dir) MakoIcons.Folder else fileIcon(entry.name),
                                            onLongClick = { actions = true },
                                            onClick = { if (entry.dir) path = full else open(full) })
                                        DropdownMenu(actions, onDismissRequest = { actions = false }) {
                                            val copy = { cut: Boolean -> FileOps.clip.value = FileClip(files.node, full, entry.dir, cut); actions = false }
                                            DropdownMenuItem(text = { Text(stringResource(R.string.copy)) }, onClick = { copy(false) })
                                            DropdownMenuItem(text = { Text(stringResource(R.string.cut)) }, onClick = { copy(true) })
                                            DropdownMenuItem(text = { Text(stringResource(R.string.rename)) }, onClick = { actions = false; ask = FileAsk.Rename(full) })
                                            DropdownMenuItem(text = { Text(stringResource(R.string.delete)) }, onClick = { actions = false; ask = FileAsk.Delete(full) })
                                        }
                                    }
                                }
                            }
                        }
                    }
                } else if (resolvedRoot.isEmpty()) {
                    RemoteContent(directory, retry = { refresh++ }) { }
                } else if (section == 1) {
                    val changes = remoteLoad(files, resolvedRoot, refresh) { files.changes(resolvedRoot, worktrees = true) }
                    RemoteContent(changes, retry = { refresh++ }) { git ->
                        fun runGitOp(op: String, successRes: Int, paths: List<String> = emptyList()) {
                            if (gitBusy) return
                            gitBusy = true
                            scope.launch {
                                try {
                                    val b = GitRun.newBuilder().setRoot(git.root.ifBlank { resolvedRoot }).setOp(op)
                                    if (paths.isNotEmpty()) b.addAllPaths(paths)
                                    files.gitRun(b.build())
                                    Toast.makeText(context, successRes, Toast.LENGTH_SHORT).show()
                                    refresh++
                                } catch (e: Throwable) {
                                    Toast.makeText(context, e.message.orEmpty().ifBlank { e.javaClass.simpleName }, Toast.LENGTH_LONG).show()
                                } finally {
                                    gitBusy = false
                                }
                            }
                        }
                        when {
                            git.notRepo -> Message(stringResource(R.string.not_git_repo), resolvedRoot)
                            else -> Column {
                                Text(dotted(git.branch, git.upstream, if (git.ahead > 0 || git.behind > 0) "↑${git.ahead} ↓${git.behind}" else ""),
                                    Modifier.padding(horizontal = 16.dp, vertical = 6.dp), style = MaterialTheme.typography.labelMedium)
                                Row(
                                    Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(horizontal = 12.dp, vertical = 4.dp),
                                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                                ) {
                                    if (git.filesCount > 0) {
                                        FilledTonalButton(
                                            enabled = !gitBusy,
                                            onClick = { committingRoot = git.root.ifBlank { resolvedRoot } to git.filesCount },
                                        ) { Text(stringResource(R.string.git_commit_action)) }
                                    }
                                    OutlinedButton(enabled = !gitBusy, onClick = { runGitOp("pull", R.string.git_pulled) }) {
                                        Text(stringResource(R.string.git_pull))
                                    }
                                    OutlinedButton(enabled = !gitBusy, onClick = { runGitOp("push", R.string.git_pushed) }) {
                                        Text(stringResource(R.string.git_push))
                                    }
                                    if (git.filesCount > 0) {
                                        OutlinedButton(enabled = !gitBusy, onClick = { runGitOp("stash", R.string.git_stashed) }) {
                                            Text(stringResource(R.string.git_stash))
                                        }
                                    }
                                    if (git.branchesCount > 0 || git.branch.isNotEmpty()) {
                                        OutlinedButton(enabled = !gitBusy, onClick = { branchesTarget = git }) {
                                            Text(stringResource(R.string.git_branches_action))
                                        }
                                    }
                                    if (git.worktreesCount > 0) {
                                        OutlinedButton(enabled = !gitBusy, onClick = { worktreesTarget = git }) {
                                            Text(stringResource(R.string.git_worktrees_action, git.worktreesCount))
                                        }
                                    }
                                }
                                if (git.filesCount == 0) {
                                    Message(stringResource(R.string.no_git_changes), git.branch)
                                } else {
                                    scrolls.SaveableStateProvider("changes") {
                                        LazyColumn {
                                            items(git.filesList, key = { it.path }) { file ->
                                                var rowMenu by remember { mutableStateOf(false) }
                                                Box {
                                                    FileRow(file.path, dotted(gitStatusText(file.status), file.from), MakoIcons.Diff,
                                                        trailing = "+${file.added} −${file.removed}",
                                                        onLongClick = { rowMenu = true },
                                                        onClick = { open(remoteJoin(git.root, file.path), change = file, repoRoot = git.root) })
                                                    DropdownMenu(rowMenu, onDismissRequest = { rowMenu = false }) {
                                                        DropdownMenuItem(
                                                            text = { Text(stringResource(R.string.git_discard_file), color = MaterialTheme.colorScheme.error) },
                                                            onClick = {
                                                                rowMenu = false
                                                                discardTarget = git.root.ifBlank { resolvedRoot } to file
                                                            },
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
                } else {
                    val history = remoteLoad(files, resolvedRoot, refresh) { files.gitLog(resolvedRoot, max = 50L) }
                    RemoteContent(history, retry = { refresh++ }) { hist ->
                        if (hist.commitsCount == 0) {
                            Message(stringResource(R.string.git_history_empty), resolvedRoot)
                        } else {
                            scrolls.SaveableStateProvider("history") {
                                LazyColumn(contentPadding = PaddingValues(bottom = 16.dp)) {
                                    items(hist.commitsList, key = { it.hash }) { commit ->
                                        GitCommitRow(commit) { inspectCommit = resolvedRoot to commit.hash }
                                        HorizontalDivider(color = MakoColors.hairline)
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }
    committingRoot?.let { (repoRoot, count) ->
        GitCommitDialog(
            files = files,
            repoRoot = repoRoot,
            changedCount = count,
            onDismiss = { committingRoot = null },
            onCommitted = {
                committingRoot = null
                refresh++
            },
        )
    }
    branchesTarget?.let { git ->
        GitBranchesDialog(
            files = files,
            git = git,
            onDismiss = { branchesTarget = null },
            onChanged = {
                branchesTarget = null
                refresh++
            },
        )
    }
    worktreesTarget?.let { git ->
        GitWorktreesDialog(
            files = files,
            repoRoot = git.root.ifBlank { resolvedRoot },
            worktrees = git.worktreesList,
            onOpenPath = { wtPath ->
                worktreesTarget = null
                resolvedRoot = wtPath
                path = wtPath
                section = 0
                refresh++
            },
            onDismiss = { worktreesTarget = null },
            onChanged = {
                worktreesTarget = null
                refresh++
            },
        )
    }
    inspectCommit?.let { (repoRoot, hash) ->
        CommitDetailDialog(
            files = files,
            repoRoot = repoRoot,
            hash = hash,
            onDismiss = { inspectCommit = null },
        )
    }
    discardTarget?.let { (repoRoot, file) ->
        AlertDialog(
            onDismissRequest = { discardTarget = null },
            title = { Text(stringResource(R.string.git_discard_file)) },
            text = { Text(stringResource(R.string.git_discard_file_body, file.path)) },
            dismissButton = { TextButton(onClick = { discardTarget = null }) { Text(stringResource(R.string.cancel)) } },
            confirmButton = {
                TextButton(onClick = {
                    discardTarget = null
                    scope.launch {
                        try {
                            files.gitRun(
                                GitRun.newBuilder()
                                    .setRoot(repoRoot)
                                    .setOp("discard_files")
                                    .addPaths(file.path)
                                    .build(),
                            )
                            Toast.makeText(context, R.string.git_discarded, Toast.LENGTH_SHORT).show()
                            refresh++
                        } catch (e: Throwable) {
                            Toast.makeText(context, e.message.orEmpty().ifBlank { e.javaClass.simpleName }, Toast.LENGTH_LONG).show()
                        }
                    }
                }) { Text(stringResource(R.string.git_discard_confirm), color = MaterialTheme.colorScheme.error) }
            },
        )
    }
}

/** A file operation that asks the user first: a name, or whether to delete. */
private sealed interface FileAsk {
    data class Create(val dir: String, val op: String) : FileAsk
    data class Rename(val path: String) : FileAsk
    data class Delete(val path: String) : FileAsk
}

@Composable
private fun FileAskDialog(ask: FileAsk, onDismiss: () -> Unit, onDone: (String) -> Unit) {
    if (ask is FileAsk.Delete) {
        AlertDialog(onDismissRequest = onDismiss,
            title = { Text(stringResource(R.string.delete_named, baseName(ask.path))) },
            text = { Text(stringResource(R.string.delete_file_body)) },
            confirmButton = { TextButton(onClick = { onDone("") }) { Text(stringResource(R.string.delete), color = MaterialTheme.colorScheme.error) } },
            dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } })
        return
    }
    val title = when (ask) {
        is FileAsk.Create -> stringResource(if (ask.op == FileOps.MKDIR) R.string.new_folder else R.string.new_file)
        else -> stringResource(R.string.rename)
    }
    var name by remember { mutableStateOf(if (ask is FileAsk.Rename) baseName(ask.path) else "") }
    val valid = name.isNotBlank() && '/' !in name && '\\' !in name && name != "." && name != ".."
    AlertDialog(onDismissRequest = onDismiss,
        title = { Text(title) },
        text = { OutlinedTextField(name, onValueChange = { name = it }, singleLine = true, label = { Text(stringResource(R.string.file_name)) }) },
        confirmButton = { TextButton(enabled = valid, onClick = { onDone(name.trim()) }) { Text(stringResource(android.R.string.ok)) } },
        dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } })
}

@Composable
private fun Breadcrumbs(root: String, path: String, onOpen: (String) -> Unit) {
    if (root.isEmpty()) return
    Row(Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(horizontal = 8.dp), verticalAlignment = Alignment.CenterVertically) {
        TextButton(onClick = { onOpen(root) }) { Text(baseName(root).ifEmpty { root }) }
        var parent = root
        for (part in relativeRemote(root, path).split('/').filter { it.isNotEmpty() }) {
            parent = remoteJoin(parent, part)
            val destination = parent
            Text("/", color = MaterialTheme.colorScheme.onSurfaceVariant)
            TextButton(onClick = { onOpen(destination) }) { Text(part) }
        }
    }
}

@Composable
private fun FileSearch(files: ProjectFiles, root: String, query: String, contents: Boolean, refresh: Int, retry: () -> Unit, onOpen: (String, Long) -> Unit) {
    if (contents && query.isBlank()) {
        Message(stringResource(R.string.search_contents_hint), stringResource(R.string.search_project_body))
        return
    }
    val result = remoteLoad(files, root, if (contents) query else "", contents, refresh) {
        if (contents) delay(300)
        files.search(root, if (contents) query.trim() else "", names = !contents)
    }
    RemoteContent(result, retry) { found ->
        val names = remember(found, query) { matchingFiles(found.filesList, query) }
        if (names.isEmpty() && found.matchesCount == 0) Message(stringResource(R.string.no_file_results), query)
        else LazyColumn(Modifier.fillMaxSize()) {
            if (found.truncated || names.size > 200) item { FileNotice(stringResource(R.string.search_results_limited)) }
            items(names.take(200), key = { "file:$it" }) { name ->
                FileRow(baseName(name), name, fileIcon(name), onClick = { onOpen(name, 0) })
            }
            items(found.matchesList) { match ->
                FileRow("${match.path}:${match.line}", match.text.trim(), MakoIcons.Search, onClick = { onOpen(match.path, match.line) })
            }
        }
    }
}

@OptIn(ExperimentalFoundationApi::class)
@Composable
internal fun FileRow(title: String, detail: String, icon: ImageVector, trailing: String = "", onLongClick: (() -> Unit)? = null, onClick: () -> Unit) {
    val press = if (onLongClick == null) Modifier.clickable(role = Role.Button, onClick = onClick)
        else Modifier.combinedClickable(role = Role.Button, onLongClick = onLongClick, onClick = onClick)
    Row(Modifier.fillMaxWidth().then(press).heightIn(min = 52.dp).padding(horizontal = 16.dp, vertical = 8.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        Icon(icon, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.primary)
        Column(Modifier.weight(1f)) {
            Text(title, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
            if (detail.isNotEmpty()) Text(detail, style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis)
        }
        if (trailing.isNotEmpty()) Text(trailing, style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

@Composable
internal fun FileNotice(text: String) {
    Surface(color = MaterialTheme.colorScheme.secondaryContainer) {
        Text(text, Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 8.dp), style = MaterialTheme.typography.bodySmall)
    }
}

@Composable
private fun gitStatusText(status: String): String = stringResource(when (status) {
    "added" -> R.string.git_added
    "deleted" -> R.string.git_deleted
    "renamed" -> R.string.git_renamed
    "conflicted" -> R.string.git_conflicted
    else -> R.string.git_modified
})

private fun fileIcon(name: String): ImageVector = when {
    name.endsWith(".pdf", ignoreCase = true) -> Icons.Outlined.PictureAsPdf
    imageFile(name) || webDocumentMime(name) == "image/svg+xml" -> Icons.Outlined.Image
    webDocumentMime(name) != null -> MakoIcons.Globe
    else -> MakoIcons.File
}
