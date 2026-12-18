package dev.ironpark.mako.ui

import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.outlined.Edit
import androidx.compose.material.icons.outlined.Folder
import androidx.compose.material.icons.outlined.Home
import androidx.compose.material.icons.outlined.Search
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.WorkspaceView

/** Preserve exact remote paths. Two different repositories can share a directory name. */
internal fun launchFolders(
    nodeId: String,
    sessions: List<SessionInfo>,
    workspace: WorkspaceView,
    preferred: List<String>,
): List<String> = buildSet {
    addAll(preferred)
    sessions.filter { it.nodeId == nodeId }.sortedByDescending { it.startedAt.seconds }.forEach {
        add(it.worktree.repo.ifEmpty { it.project })
    }
    for (project in workspace.projects) for (root in project.roots) {
        for (location in root.locations) if (location.node == nodeId) add(location.path)
    }
}.filter { it.isNotBlank() }

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun LaunchFolderSheet(
    nodeName: String,
    paths: List<String>,
    selected: String,
    onDismiss: () -> Unit,
    onSelect: (String) -> Unit,
) {
    var query by rememberSaveable { mutableStateOf("") }
    val typed = query.trim()
    val matches = remember(paths, typed) { paths.filter { it.contains(typed, ignoreCase = true) } }
    ModalBottomSheet(
        onDismissRequest = onDismiss,
        sheetState = rememberBottomSheetState(
            initialValue = SheetValue.Hidden,
            enabledValues = setOf(SheetValue.Hidden, SheetValue.Expanded),
        ),
    ) {
        Text(
            dotted(stringResource(R.string.folder), nodeName),
            style = MaterialTheme.typography.titleLarge,
            modifier = Modifier.padding(horizontal = 20.dp),
        )
        OutlinedTextField(
            value = query,
            onValueChange = { query = it },
            singleLine = true,
            placeholder = { Text(stringResource(R.string.launch_folder_search)) },
            leadingIcon = { Icon(Icons.Outlined.Search, null) },
            trailingIcon = if (query.isEmpty()) null else ({
                IconButton(onClick = { query = "" }) { Icon(Icons.Filled.Close, stringResource(R.string.clear_search)) }
            }),
            shape = MakoShapes.Card,
            modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 12.dp),
        )
        LazyColumn(
            modifier = Modifier.fillMaxWidth().weight(1f),
            state = key(typed) { rememberLazyListState() },
            contentPadding = PaddingValues(start = 12.dp, end = 12.dp, bottom = 16.dp),
            verticalArrangement = Arrangement.spacedBy(4.dp),
        ) {
            if (typed.isEmpty()) item {
                ListItem(
                    content = { Text(stringResource(R.string.folder_hint)) },
                    leadingContent = { Icon(Icons.Outlined.Home, null) },
                    trailingContent = { if (selected.isBlank()) Icon(Icons.Filled.Check, null) },
                    onClick = { onSelect("") },
                )
            }
            items(matches, key = { it }) { path ->
                ListItem(
                    content = { Text(baseName(path).ifEmpty { path }, maxLines = 1, overflow = TextOverflow.Ellipsis) },
                    supportingContent = { Text(path) },
                    leadingContent = { Icon(Icons.Outlined.Folder, null) },
                    trailingContent = { if (path == selected) Icon(Icons.Filled.Check, null) },
                    onClick = { onSelect(path) },
                )
            }
            if (typed.isNotEmpty() && typed !in matches) item {
                ListItem(
                    content = { Text(stringResource(R.string.launch_folder_use)) },
                    supportingContent = { Text(typed) },
                    leadingContent = { Icon(Icons.Outlined.Edit, null) },
                    onClick = { onSelect(typed) },
                )
            }
        }
    }
}
