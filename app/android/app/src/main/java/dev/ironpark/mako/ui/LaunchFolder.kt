package dev.ironpark.mako.ui

import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.material3.Icon
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Search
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
    Sheet(onDismiss, stringResource(R.string.folder), nodeName) {
        MakoField(
            query, { query = it }, stringResource(R.string.launch_folder_search), Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 4.dp),
            leading = { Icon(MakoIcons.Search, null, Modifier.size(18.dp), tint = MakoColors.faint) },
            trailing = if (query.isEmpty()) null else ({ ClearButton { query = "" } }),
        )
        if (typed.isEmpty()) PickRow(stringResource(R.string.folder_hint), "", selected.isBlank()) { onSelect("") }
        matches.forEachIndexed { i, path ->
            PickRow(baseName(path).ifEmpty { path }, path, path == selected, Modifier.lineAbove(i > 0 || typed.isEmpty(), MakoSpace.Gutter)) { onSelect(path) }
        }
        if (typed.isNotEmpty() && typed !in matches) PickRow(
            stringResource(R.string.launch_folder_use), typed, false, Modifier.lineAbove(matches.isNotEmpty(), MakoSpace.Gutter),
        ) { onSelect(typed) }
    }
}
