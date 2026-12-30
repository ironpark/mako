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
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBars
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.shadow
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.net.NodeProjectFiles
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.Folder
import dev.ironpark.mako.workspace.Root
import dev.ironpark.mako.workspace.folderName
import dev.ironpark.mako.workspace.view
import java.nio.file.Files
import kotlin.math.min
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.launch

/** What a project's page shows of it. */
private enum class ProjectView(val label: Int) { Sessions(R.string.sessions), Changes(R.string.changes), Files(R.string.files), Panels(R.string.panels) }

/**
 * ProjectScreen is a project: its sessions, its folders on each computer with
 * what has changed in them, and the panels beside it. A project put together
 * of several folders narrows to one of them at a tap; its name opens where
 * each is.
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
            Row(Modifier.fillMaxWidth().height(48.dp).padding(horizontal = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                CircleIconButton(MakoIcons.Back, stringResource(R.string.back), onBack)
                if (project != null) {
                    Row(
                        Modifier.weight(1f).clip(MakoShapes.Inset).clickable(role = Role.Button) { folders = true }.height(44.dp).padding(start = 2.dp, end = 6.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        val many = project.roots.size > 1
                        ProjectTile(project.look, Modifier.shared("tile:$key"), size = 28.dp, merged = many)
                        Spacer(Modifier.width(9.dp))
                        Column(Modifier.weight(1f, fill = false)) {
                            Text(
                                project.label, style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis,
                                modifier = Modifier.semantics { heading() },
                            )
                            Text(
                                dotted(
                                    if (many) pluralStringResource(R.plurals.folders_count, project.roots.size, project.roots.size) else null,
                                    project.nodes.joinToString(", ", transform = mesh::nodeName),
                                ),
                                style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
                            )
                        }
                        Icon(MakoIcons.Down, null, Modifier.padding(start = 6.dp).size(14.dp), tint = MakoColors.faint)
                    }
                    val scope = project.scope
                    if (scope != null && workspace.editable) CircleIconButton(
                        MakoIcons.Pin, stringResource(if (project.pinned) R.string.unpin else R.string.pin_to_top),
                        { act { if (project.pinned) project.pins.forEach { mesh.pinScope(it, false) } else mesh.pinScope(scope, true) } }, selected = project.pinned,
                    )
                }
            }
            if (project == null) {
                if (loaded) Message(stringResource(R.string.project_gone), stringResource(R.string.project_gone_body), stringResource(R.string.back), onBack, icon = MakoIcons.Folder)
                else Loading(stringResource(R.string.reaching_computers))
                return@Column
            }
            val root = project.roots.indexOfFirst { it.id == folder }
            val panels = remember(sources, project) { projectPanels(sources, project.sessions.map { it.id }.toSet()) }
            val views = ProjectView.entries.filter { it != ProjectView.Panels || panels.isNotEmpty() }
            val view = shows.takeIf { it in views } ?: ProjectView.Sessions
            val places = remember(project, root) { if (root < 0) project.folders else project.roots[root].locations }
            val changes = rememberChanges(mesh, o.nodes, places)
            Segments(
                views.map { stringResource(it.label) }, views.indexOf(view), Modifier.padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, bottom = 6.dp),
                counts = views.map { if (it == ProjectView.Changes) changes.values.sumOf { git -> git.filesCount } else 0 },
            ) { shows = views[it] }
            if (project.roots.size > 1 && view != ProjectView.Panels) FolderChips(project, root) { folder = it }
            Box(Modifier.weight(1f)) {
                when (view) {
                    ProjectView.Sessions -> ProjectSessions(mesh, o, project, root, onSession) { onNew(project) }
                    ProjectView.Changes -> ProjectChanges(mesh, project, places, changes, onFiles)
                    ProjectView.Files -> ProjectFolders(mesh, o, project, places, changes, onFiles)
                    ProjectView.Panels -> LazyColumn(Modifier.fillMaxSize(), contentPadding = navigationPadding()) {
                        items(panels, key = { "${it.block}\u0000${it.pinnedScope}" }) { p ->
                            val node = panelsNode ?: return@items
                            val id = key.removePrefix("s:").takeIf { id -> o.view.projects.any { it.id == id } }.orEmpty()
                            PanelRow(p, mesh.nodeName(node)) { onPanel(node, p, id) }
                        }
                    }
                }
                if (view == ProjectView.Sessions && o.nodes.any { it.trustsUs }) Row(
                    Modifier.align(Alignment.BottomEnd).navigationBarsPadding().padding(end = MakoSpace.Gutter, bottom = 14.dp).pressScale()
                        .shadow(if (LocalMakoDark.current) 0.dp else 6.dp, CircleShape).background(MaterialTheme.colorScheme.primary, CircleShape).clip(CircleShape)
                        .clickable(role = Role.Button) { onNew(project) }.height(46.dp).padding(start = 14.dp, end = 18.dp),
                    verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    Icon(MakoIcons.Plus, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onPrimary)
                    Text(stringResource(R.string.new_session), style = MaterialTheme.typography.titleSmall, color = MaterialTheme.colorScheme.onPrimary)
                }
            }
        }
    }
    if (folders && project != null) FoldersSheet(mesh, o, project, workspace.editable, onOpen = { at, changes -> folders = false; onFiles(at.node, at.path, changes) }) { folders = false }
}

/** The space a page's list leaves for the system's own bar. */
@Composable
internal fun navigationPadding(): PaddingValues = PaddingValues(bottom = 76.dp + WindowInsets.navigationBars.asPaddingValues().calculateBottomPadding())

/** The folders a project was put together of: all of them, or one narrowed to, with how many sessions each has. */
@Composable
private fun FolderChips(project: ProjectItem, chosen: Int, onChoose: (String) -> Unit) {
    Row(
        Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, bottom = 2.dp).selectableGroup(),
        horizontalArrangement = Arrangement.spacedBy(6.dp), verticalAlignment = Alignment.CenterVertically,
    ) {
        ChoiceChip(stringResource(R.string.filter_all), chosen = chosen < 0, count = project.sessions.size) { onChoose("") }
        project.roots.forEachIndexed { i, r ->
            val here = project.sessions.filter { project.rootOf[it.id] == i }
            val waits = here.any { it.needsYou() }
            ChoiceChip(r.label(), chosen = i == chosen, color = if (waits) MakoColors.statusFill(StatusColors.Needs) else null, count = here.size) { onChoose(r.id) }
        }
    }
}

/** What is changed and not committed in each folder in reach, asked for as the page shows, and again with another [asOf]. */
@Composable
internal fun rememberChanges(mesh: Mesh, nodes: List<Node>, places: List<Folder>, asOf: Any? = null): Map<Folder, GitChanges> {
    val self by mesh.self.collectAsState()
    val reached = places.filter { at -> at.node == self?.id || nodes.any { it.id == at.node && it.hasSessionRoute() } }
    val changes = remember { mutableStateMapOf<Folder, GitChanges>() }
    LaunchedEffect(reached, asOf) {
        for (at in reached) launch {
            try {
                changes[at] = NodeProjectFiles(mesh.daemon, at.node).changes(at.path)
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
                // The folder still opens, where what is wrong is said.
            }
        }
    }
    return places.mapNotNull { at -> changes[at]?.takeIf { !it.notRepo }?.let { at to it } }.toMap()
}

/** The changed files of a project, folder by folder: a tap opens them where they can be read and committed. */
@Composable
private fun ProjectChanges(mesh: Mesh, project: ProjectItem, places: List<Folder>, changes: Map<Folder, GitChanges>, onFiles: (String, String, Boolean) -> Unit) {
    val changed = places.filter { (changes[it]?.filesCount ?: 0) > 0 }
    LazyColumn(Modifier.fillMaxSize(), contentPadding = navigationPadding()) {
        for (at in changed) {
            val git = changes.getValue(at)
            item(key = "${at.node}\u0000${at.path}") {
                Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 12.dp, bottom = 2.dp), verticalAlignment = Alignment.CenterVertically) {
                    val name = project.roots.firstOrNull { at in it.locations }?.label() ?: folderName(at.path)
                    Text(name, style = MaterialTheme.typography.titleSmall, maxLines = 1)
                    Spacer(Modifier.width(8.dp))
                    LineCounts(git.filesList.sumOf { it.added }, git.filesList.sumOf { it.removed })
                    Spacer(Modifier.weight(1f).widthIn(min = 8.dp))
                    Text(
                        dotted(git.branch, mesh.nodeName(at.node)), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint,
                        maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.atMost(0.5f),
                    )
                }
            }
            itemsIndexed(git.filesList, key = { _, f -> "${at.node}\u0000${at.path}\u0000${f.path}" }) { i, f ->
                ChangedFile(f, Modifier.lineAbove(i > 0, MakoSpace.Gutter + ChangeMark)) { onFiles(at.node, at.path, true) }
            }
        }
        if (changed.isEmpty()) item(key = "none") {
            EmptyState(stringResource(R.string.no_git_changes), "", Modifier.fillMaxWidth().padding(32.dp), icon = MakoIcons.Diff)
        }
    }
}

private val ChangeMark = 22.dp

/** How many lines were put in and taken out. */
@Composable
internal fun LineCounts(added: Long, removed: Long, modifier: Modifier = Modifier) {
    val style = MaterialTheme.typography.bodySmall.copy(fontFamily = MonoFamily)
    Row(modifier, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        Text("+$added", style = style, color = MakoColors.statusInk(StatusColors.Good), maxLines = 1)
        Text("−$removed", style = style, color = MakoColors.statusInk(StatusColors.Error), maxLines = 1)
    }
}

/** A changed file: what became of it, its name over the folder it is in, and how many lines. */
@Composable
internal fun ChangedFile(f: GitFile, modifier: Modifier = Modifier, onClick: () -> Unit) {
    val (mark, tone) = when (f.status) {
        "added" -> "A" to MakoColors.statusInk(StatusColors.Good)
        "deleted" -> "D" to MakoColors.statusInk(StatusColors.Error)
        "renamed" -> "R" to MakoColors.faint
        "conflicted" -> "!" to MakoColors.statusInk(StatusColors.Needs)
        else -> "M" to MakoColors.faint
    }
    Row(
        modifier.fillMaxWidth().clickable(role = Role.Button, onClick = onClick).padding(horizontal = MakoSpace.Gutter, vertical = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(mark, Modifier.width(ChangeMark), style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily, fontWeight = FontWeight.Bold, color = tone)
        Column(Modifier.weight(1f)) {
            Text(baseName(f.path), style = MaterialTheme.typography.bodyMedium, fontFamily = MonoFamily, maxLines = 1, overflow = TextOverflow.Ellipsis)
            val folder = f.path.substringBeforeLast('/', "")
            if (folder.isNotEmpty()) Text(
                "$folder/", style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.MiddleEllipsis,
            )
        }
        Spacer(Modifier.width(8.dp))
        if (!f.binary) LineCounts(f.added, f.removed)
        Icon(MakoIcons.Chevron, null, Modifier.padding(start = 8.dp).size(14.dp), tint = MakoColors.faint)
    }
}

/** A project's sessions: what goes on now, what there was last, and, folded, those whose program does not run. */
@Composable
private fun ProjectSessions(mesh: Mesh, o: Overview, project: ProjectItem, root: Int, onSession: (String) -> Unit, onNew: () -> Unit) {
    val sessions = remember(project, root) { if (root < 0) project.sessions else project.sessions.filter { project.rootOf[it.id] == root } }
    val groups = remember(sessions, o) { nowGroups(sessions, o.view.pinnedSessions) }
    val away = remember(o) { o.lost.keys.map { it.id }.toSet() }
    val (lost, near) = sessions.partition { it.nodeId in away }
    val now = (groups.needs + groups.working).filter { it in near }
    val (cold, warm) = (groups.ended + groups.resting + sessions.filter { it.state == "exited" && !it.isUnread() }.sortedByDescending { it.lastActive() })
        .filter { it in near }.partition { it.ended() && !it.isUnread() }
    val family = remember(o.sessions) { SessionFamilyIndex(o.sessions) }
    val pins = remember(o.view) { o.view.pinnedSessions.toSet() }
    var unfolded by rememberSaveable { mutableStateOf(false) }
    LazyColumn(Modifier.fillMaxSize(), contentPadding = navigationPadding()) {
        fun rows(name: String, list: List<SessionInfo>) = itemsIndexed(list, key = { _, s -> "$name:${s.nodeId}/${s.id}" }) { i, s ->
            SessionRow(
                mesh, o.nodes, s, project, onClick = { onSession(s.id) }, Modifier.animateItem().lineAbove(i > 0), named = false,
                pinned = s.id in pins, kids = remember(family, s.id) { family.spawned(s.id) },
            )
        }
        fun group(name: String, heading: Int, list: List<SessionInfo>) {
            if (list.isEmpty()) return
            item(key = name) { ListHeading(stringResource(heading), Modifier.animateItem()) }
            rows(name, list)
        }
        group("now", R.string.tab_now, now)
        group("recent", R.string.recent, warm)
        group("lost", R.string.out_of_reach, lost)
        if (cold.isNotEmpty()) {
            item(key = "cold") { FoldHeading(pluralStringResource(R.plurals.cold_sessions, cold.size, cold.size), unfolded, Modifier.animateItem()) { unfolded = !unfolded } }
            if (unfolded) rows("cold", cold)
        }
        if (sessions.isEmpty()) item(key = "none") {
            EmptyState(
                stringResource(R.string.no_sessions), stringResource(R.string.no_sessions_body), Modifier.fillMaxWidth().padding(32.dp),
                action = if (o.nodes.any { it.trustsUs }) stringResource(R.string.new_session_here) else null, onAction = onNew, icon = MakoIcons.Bolt,
            )
        }
    }
}

/** Where a project's files are, a row to a folder on a computer, with what has changed there. */
@Composable
private fun ProjectFolders(mesh: Mesh, o: Overview, project: ProjectItem, places: List<Folder>, changes: Map<Folder, GitChanges>, onFiles: (String, String, Boolean) -> Unit) {
    val self by mesh.self.collectAsState()
    LazyColumn(Modifier.fillMaxSize(), contentPadding = navigationPadding()) {
        itemsIndexed(places, key = { _, at -> "${at.node}\u0000${at.path}" }) { i, at ->
            val name = project.roots.firstOrNull { at in it.locations }?.label() ?: folderName(at.path)
            val reached = at.node == self?.id || o.nodes.any { it.id == at.node && it.hasSessionRoute() }
            Row(
                Modifier.fillMaxWidth().lineAbove(i > 0, ActionInset).clickable(enabled = reached, role = Role.Button) { onFiles(at.node, at.path, false) }
                    .alpha(if (reached) 1f else 0.5f).padding(horizontal = MakoSpace.Gutter, vertical = 7.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Icon(MakoIcons.Folder, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                Spacer(Modifier.width(MakoSpace.RowGap))
                Column(Modifier.weight(1f)) {
                    Text(dotted(name, mesh.nodeName(at.node)), style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.Medium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    Text(
                        at.path.ifEmpty { "~" }, style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily, color = MakoColors.faint,
                        maxLines = 1, overflow = TextOverflow.StartEllipsis,
                    )
                }
                Spacer(Modifier.width(10.dp))
                Text(changes[at]?.branch.orEmpty(), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.atMost(0.45f))
                Icon(MakoIcons.Chevron, null, Modifier.padding(start = 6.dp).size(14.dp), tint = MakoColors.faint)
            }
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
    val many = project.roots.size > 1
    Sheet(onDismiss, stringResource(R.string.folders_of, project.label), if (many) stringResource(R.string.folders_note) else "") {
        project.roots.forEachIndexed { i, r ->
            Column(Modifier.fillMaxWidth().lineAbove(i > 0, MakoSpace.Gutter).padding(vertical = 8.dp)) {
                Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 10.dp), verticalAlignment = Alignment.CenterVertically) {
                    Icon(MakoIcons.Folder, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                    Spacer(Modifier.width(MakoSpace.RowGap))
                    Column(Modifier.weight(1f)) {
                        Text(r.label(), style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        val n = project.rootOf.values.count { it == i }
                        Text(
                            dotted(r.remote, pluralStringResource(R.plurals.sessions_count, n, n)), style = MaterialTheme.typography.bodySmall,
                            color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        )
                    }
                    if (editable && many) LinkButton(stringResource(R.string.take_out), { out = r; act { mesh.takeOut(id, r.id) } })
                }
                for (at in r.locations) {
                    val reached = o.nodes.firstOrNull { it.id == at.node }?.hasSessionRoute() == true
                    Row(
                        Modifier.fillMaxWidth().clickable(enabled = reached, role = Role.Button) { onOpen(at, false) }.heightIn(min = 30.dp)
                            .alpha(if (reached) 1f else 0.5f).padding(start = ActionInset, end = MakoSpace.Gutter),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            mesh.nodeName(at.node), Modifier.width(104.dp).padding(end = 8.dp), style = MaterialTheme.typography.bodyMedium,
                            maxLines = 1, overflow = TextOverflow.Ellipsis,
                        )
                        Text(
                            at.path.ifEmpty { "~" }, style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily, color = MakoColors.faint,
                            maxLines = 1, overflow = TextOverflow.StartEllipsis, modifier = Modifier.weight(1f),
                        )
                    }
                }
            }
        }
        out?.let { r ->
            Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 10.dp, top = 6.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.taken_out, r.label()), style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f))
                LinkButton(stringResource(R.string.undo), { out = null; act { mesh.putBack(id, r.id) } })
            }
        }
        if (editable && many) SwitchRow(
            stringResource(R.string.give_dirs), stringResource(R.string.give_dirs_note), project.giveDirs, Modifier.lineAbove(start = MakoSpace.Gutter),
        ) { on -> act { mesh.giveDirs(id, on) } }
    }
}
