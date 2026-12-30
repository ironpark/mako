package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.asPaddingValues
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBars
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.PushPin
import androidx.compose.material.icons.outlined.Bolt
import androidx.compose.material.icons.outlined.Folder
import androidx.compose.material.icons.outlined.FolderCopy
import androidx.compose.material.icons.outlined.PushPin
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.net.NodeProjectFiles
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.Folder
import dev.ironpark.mako.workspace.Root
import dev.ironpark.mako.workspace.folderName
import dev.ironpark.mako.workspace.view
import java.nio.file.Files
import kotlin.math.min
import kotlinx.coroutines.CancellationException

/** What a project's page shows of it. */
private enum class ProjectView(val label: Int) { Sessions(R.string.sessions), Files(R.string.files), Panels(R.string.panels) }

/**
 * ProjectScreen is a project: its sessions, its folders on each computer with
 * what has changed in them, and the panels beside it. A project put together
 * of several folders says so under its name, narrows to one of them at a tap,
 * and shows where each is.
 */
@Composable
internal fun ProjectScreen(
    mesh: Mesh, key: String, space: String,
    onBack: () -> Unit,
    onSession: (String) -> Unit,
    onNew: (ProjectItem) -> Unit,
    onFiles: (node: String, root: String, changes: Boolean) -> Unit,
    onPanel: (node: String, Panel, project: String) -> Unit,
) {
    val o = rememberOverview(mesh)
    val loaded by mesh.loaded.collectAsState()
    val workspace by mesh.workspace.collectAsState()
    val act = actor()
    val project = o.projects.firstOrNull { it.key == key }
    var shows by rememberSaveable { mutableStateOf(ProjectView.Sessions) }
    // The folder narrowed to, by its ID, which outlives the others' coming and going.
    var folder by rememberSaveable { mutableStateOf("") }
    var folders by rememberSaveable { mutableStateOf(false) }
    val panelsNode = remember(o.view, o.nodes) { mesh.panelsNode() }
    val sources = rememberPanelSources(mesh, panelsNode, space)

    ProvideNow {
        Column(Modifier.fillMaxSize().background(MaterialTheme.colorScheme.background).statusBarsPadding()) {
            Row(Modifier.fillMaxWidth().heightIn(min = 48.dp).padding(start = 4.dp, end = 6.dp), verticalAlignment = Alignment.CenterVertically) {
                IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.back)) }
                if (project != null) {
                    ProjectTile(project.look, Modifier.shared("tile:$key"), size = 30.dp)
                    Spacer(Modifier.width(10.dp))
                    Column(Modifier.weight(1f)) {
                        Text(
                            project.label, style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.semantics { heading() },
                        )
                        Text(
                            project.nodes.joinToString(", ", transform = mesh::nodeName), style = MaterialTheme.typography.labelSmall,
                            fontWeight = FontWeight.Normal, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        )
                    }
                    val scope = project.scope
                    if (scope != null && workspace.editable) CircleIconButton(
                        if (project.pinned) Icons.Filled.PushPin else Icons.Outlined.PushPin,
                        stringResource(if (project.pinned) R.string.unpin else R.string.pin_to_top),
                        { act { if (project.pinned) project.pins.forEach { mesh.pinScope(it, false) } else mesh.pinScope(scope, true) } },
                    )
                    if (o.nodes.any { it.trustsUs }) CircleIconButton(Icons.Filled.Add, stringResource(R.string.new_session_here), { onNew(project) })
                }
            }
            if (project == null) {
                if (loaded) Message(stringResource(R.string.project_gone), stringResource(R.string.project_gone_body), stringResource(R.string.back), onBack, icon = Icons.Outlined.Folder)
                else Loading(stringResource(R.string.reaching_computers))
                return@Column
            }
            val root = project.roots.indexOfFirst { it.id == folder }
            if (project.roots.size > 1) FolderChips(project, root, onAll = { folders = true }) { folder = it }
            val panels = remember(sources, project) { projectPanels(sources, project.sessions.map { it.id }.toSet()) }
            val views = ProjectView.entries.filter { it != ProjectView.Panels || panels.isNotEmpty() }
            Segments(views.map { stringResource(it.label) }, views.indexOf(shows).coerceAtLeast(0), Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 6.dp)) { shows = views[it] }
            when (shows.takeIf { it in views } ?: ProjectView.Sessions) {
                ProjectView.Sessions -> ProjectSessions(mesh, o, project, root, onSession) { onNew(project) }
                ProjectView.Files -> ProjectFolders(mesh, o, project, root, onFiles)
                ProjectView.Panels -> LazyColumn(Modifier.fillMaxSize(), contentPadding = navigationPadding()) {
                    items(panels, key = { "${it.block}\u0000${it.pinnedScope}" }) { p ->
                        val node = panelsNode ?: return@items
                        val id = key.removePrefix("s:").takeIf { id -> o.view.projects.any { it.id == id } }.orEmpty()
                        PanelRow(p, mesh.nodeName(node)) { onPanel(node, p, id) }
                    }
                }
            }
        }
    }
    if (folders && project != null) FoldersSheet(mesh, o, project, workspace.editable, onOpen = { at, changes -> folders = false; onFiles(at.node, at.path, changes) }) { folders = false }
}

/** The space a page's list leaves for the system's own bar. */
@Composable
internal fun navigationPadding(): PaddingValues = PaddingValues(bottom = 16.dp + WindowInsets.navigationBars.asPaddingValues().calculateBottomPadding())

/** Segments is a page's few views, the one shown raised. */
@Composable
internal fun Segments(labels: List<String>, chosen: Int, modifier: Modifier = Modifier, onChoose: (Int) -> Unit) {
    val colors = MaterialTheme.colorScheme
    Row(modifier.fillMaxWidth().clip(CircleShape).background(colors.surfaceContainerHigh).padding(3.dp).selectableGroup()) {
        labels.forEachIndexed { i, label ->
            val on = i == chosen
            Box(
                Modifier.weight(1f).clip(CircleShape).background(if (on) (if (LocalMakoDark.current) colors.outline else colors.surface) else Color.Transparent)
                    .selectable(on, role = Role.Tab) { onChoose(i) }.heightIn(min = 34.dp),
                contentAlignment = Alignment.Center,
            ) { Text(label, style = MaterialTheme.typography.labelLarge, color = if (on) colors.onSurface else colors.onSurfaceVariant, maxLines = 1) }
        }
    }
}

/** The folders a project was put together of: all of them, or one narrowed to; and, at the end, where they are. */
@Composable
private fun FolderChips(project: ProjectItem, chosen: Int, onAll: () -> Unit, onChoose: (String) -> Unit) {
    Row(
        Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(horizontal = MakoSpace.Gutter),
        horizontalArrangement = Arrangement.spacedBy(6.dp), verticalAlignment = Alignment.CenterVertically,
    ) {
        ChoiceChip(stringResource(R.string.filter_all), chosen = chosen < 0) { onChoose("") }
        project.roots.forEachIndexed { i, r ->
            val waits = project.sessions.any { project.rootOf[it.id] == i && it.needsYou() }
            ChoiceChip("#" + r.label(), chosen = i == chosen, color = if (waits) MakoColors.statusFill(StatusColors.Needs) else null) { onChoose(r.id) }
        }
        TextButton(onClick = onAll) {
            Icon(Icons.Outlined.FolderCopy, null, Modifier.size(16.dp))
            Spacer(Modifier.width(6.dp))
            Text(pluralStringResource(R.plurals.folders_count, project.roots.size, project.roots.size))
        }
    }
}

/** A project's sessions as the first tab groups all of them, with those whose program has ended after them, folded. */
@Composable
private fun ProjectSessions(mesh: Mesh, o: Overview, project: ProjectItem, root: Int, onSession: (String) -> Unit, onNew: () -> Unit) {
    val sessions = remember(project, root) { if (root < 0) project.sessions else project.sessions.filter { project.rootOf[it.id] == root } }
    val groups = remember(sessions, o) { nowGroups(sessions, o.view.pinnedSessions) }
    val exited = sessions.filter { it.state == "exited" && !it.isUnread() }.sortedByDescending { it.lastActive() }
    val family = remember(o.sessions) { SessionFamilyIndex(o.sessions) }
    val pins = remember(o.view) { o.view.pinnedSessions.toSet() }
    var ended by rememberSaveable { mutableStateOf(false) }
    LazyColumn(Modifier.fillMaxSize(), contentPadding = navigationPadding()) {
        fun group(name: String, heading: Int, list: List<SessionInfo>, lines: Int = 1) {
            if (list.isEmpty()) return
            item(key = name) { ListHeading(stringResource(heading), list.size, Modifier.animateItem()) }
            items(list, key = { "$name:${it.nodeId}/${it.id}" }) { s ->
                SessionRow(
                    mesh, o.nodes, s, project, onClick = { onSession(s.id) }, Modifier.animateItem(), lines = lines, named = false,
                    pinned = s.id in pins, kids = remember(family, s.id) { family.spawned(s.id) },
                )
            }
        }
        group("needs", R.string.needs_you, groups.needs, 2)
        group("working", R.string.filter_working, groups.working)
        group("ended", R.string.newly_ended, groups.ended, 2)
        group("resting", R.string.resting, groups.resting)
        if (exited.isNotEmpty()) {
            item(key = "exited") { FoldHeading(stringResource(R.string.group_ended), exited.size, ended, Modifier.animateItem()) { ended = !ended } }
            if (ended) items(exited, key = { "exited:${it.nodeId}/${it.id}" }) { s ->
                SessionRow(mesh, o.nodes, s, project, onClick = { onSession(s.id) }, Modifier.animateItem(), saying = false, named = false)
            }
        }
        if (sessions.isEmpty()) item(key = "none") {
            EmptyState(
                stringResource(R.string.no_sessions), stringResource(R.string.no_sessions_body), Modifier.fillMaxWidth().padding(32.dp),
                action = if (o.nodes.any { it.trustsUs }) stringResource(R.string.new_session_here) else null, onAction = onNew, icon = Icons.Outlined.Bolt,
            )
        }
    }
}

/** Where a project's files are, a row to a folder on a computer, with what has changed there. */
@Composable
private fun ProjectFolders(mesh: Mesh, o: Overview, project: ProjectItem, root: Int, onFiles: (String, String, Boolean) -> Unit) {
    val places = remember(project, root) { if (root < 0) project.folders else project.roots[root].locations }
    LazyColumn(Modifier.fillMaxSize(), contentPadding = navigationPadding()) {
        items(places, key = { "${it.node}\u0000${it.path}" }) { at ->
            val name = project.roots.firstOrNull { at in it.locations }?.label() ?: folderName(at.path)
            FolderPlace(mesh, o, at, name, onFiles)
        }
    }
}

/** FolderPlace is a folder on a computer: its files at a tap, and its uncommitted changes, which are asked for as it shows. */
@Composable
private fun FolderPlace(mesh: Mesh, o: Overview, at: Folder, name: String, onFiles: (String, String, Boolean) -> Unit) {
    val self by mesh.self.collectAsState()
    val reached = at.node == self?.id || o.nodes.any { it.id == at.node && it.hasSessionRoute() }
    val files = remember(mesh.daemon, at.node) { NodeProjectFiles(mesh.daemon, at.node) }
    var changes by remember(at) { mutableStateOf<GitChanges?>(null) }
    LaunchedEffect(at, reached) {
        if (reached) changes = try {
            files.changes(at.path)
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            // The row still opens the folder, where what is wrong is said.
            null
        }
    }
    ActionRow(
        Icons.Outlined.Folder, name, dotted(mesh.nodeName(at.node), at.path.ifEmpty { "~" }), enabled = reached, opens = true,
    ) { onFiles(at.node, at.path, false) }
    val git = changes
    if (git != null && !git.notRepo) Row(
        Modifier.fillMaxWidth().clickable(role = Role.Button) { onFiles(at.node, at.path, true) }.heightIn(min = 40.dp)
            .padding(start = MakoSpace.Gutter + MakoSpace.Lead + MakoSpace.RowGap, end = MakoSpace.Gutter),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            dotted(
                git.branch,
                if (git.filesCount == 0) stringResource(R.string.no_git_changes) else pluralStringResource(R.plurals.files_changed, git.filesCount, git.filesCount),
            ),
            style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis,
            modifier = Modifier.weight(1f, fill = false),
        )
        if (git.filesCount > 0) {
            Spacer(Modifier.width(8.dp))
            Text("+${git.filesList.sumOf { it.added }}", style = MaterialTheme.typography.labelSmall.tabular(), color = MakoColors.statusInk(StatusColors.Good))
            Spacer(Modifier.width(5.dp))
            Text("−${git.filesList.sumOf { it.removed }}", style = MaterialTheme.typography.labelSmall.tabular(), color = MakoColors.statusInk(StatusColors.Error))
        }
    }
}

/**
 * FoldersSheet is what a project was put together of: each folder or
 * repository, the computers it is on, and taking it out again, which gives it
 * back its own place in the list and can be taken back at once.
 */
@Composable
private fun FoldersSheet(mesh: Mesh, o: Overview, project: ProjectItem, editable: Boolean, onOpen: (Folder, changes: Boolean) -> Unit, onDismiss: () -> Unit) {
    val act = actor()
    val id = project.key.removePrefix("s:")
    // What was taken out while the sheet is up, to be put back.
    var out by remember { mutableStateOf<Root?>(null) }
    Sheet(onDismiss, stringResource(R.string.folders_of, project.label), stringResource(R.string.folders_note)) {
        project.roots.forEachIndexed { i, r ->
            Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 6.dp, top = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text("#" + r.label(), style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    val n = project.rootOf.values.count { it == i }
                    Text(
                        dotted(r.remote, pluralStringResource(R.plurals.sessions_count, n, n)), style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis,
                    )
                }
                if (editable && project.roots.size > 1) TextButton(onClick = { out = r; act { mesh.takeOut(id, r.id) } }) { Text(stringResource(R.string.take_out)) }
            }
            for (at in r.locations) {
                val node = o.nodes.firstOrNull { it.id == at.node }
                val reached = node?.hasSessionRoute() == true
                Row(
                    Modifier.fillMaxWidth().clickable(enabled = reached, role = Role.Button) { onOpen(at, false) }.heightIn(min = 40.dp)
                        .padding(horizontal = MakoSpace.Gutter),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Dot(MakoColors.statusFill(if (reached) StatusColors.Good else StatusColors.Idle), size = 6.dp)
                    Spacer(Modifier.width(8.dp))
                    Text(mesh.nodeName(at.node), style = MaterialTheme.typography.bodyMedium, maxLines = 1)
                    Spacer(Modifier.width(8.dp))
                    Text(
                        at.path.ifEmpty { "~" }, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace, color = MakoColors.faint,
                        maxLines = 1, overflow = TextOverflow.StartEllipsis, modifier = Modifier.weight(1f),
                    )
                }
            }
        }
        out?.let { r ->
            Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 6.dp, top = 6.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.taken_out, r.label()), style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f))
                TextButton(onClick = { out = null; act { mesh.putBack(id, r.id) } }) { Text(stringResource(R.string.undo)) }
            }
        }
        if (editable) Row(
            Modifier.fillMaxWidth().padding(top = 8.dp).toggleable(project.giveDirs, role = Role.Switch) { on -> act { mesh.giveDirs(id, on) } }
                .padding(horizontal = MakoSpace.Gutter, vertical = 10.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Column(Modifier.weight(1f)) {
                Text(stringResource(R.string.give_dirs), style = MaterialTheme.typography.titleSmall)
                Text(stringResource(R.string.give_dirs_note), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            Spacer(Modifier.width(12.dp))
            Switch(project.giveDirs, onCheckedChange = null)
        }
    }
}
