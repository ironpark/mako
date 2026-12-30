package dev.ironpark.mako.ui

import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.view
import java.io.File

/**
 * SessionPage is a session, found by its ID, with what is around it: its
 * project, the agents of its family, and the way to the other sessions of the
 * project, which its name opens. A session gone from the list while it shows
 * is left; one not there yet, as when a notification opened it, is waited for.
 */
@Composable
internal fun SessionPage(
    mesh: Mesh, id: String, terminal: Boolean, onView: (terminal: Boolean) -> Unit,
    onBack: () -> Unit,
    onHome: () -> Unit,
    onOpen: (String) -> Unit,
    onNew: (ProjectItem) -> Unit,
    onProject: (ProjectItem) -> Unit,
    onFiles: (node: String, root: String, changes: Boolean) -> Unit,
    onDiff: (SessionInfo, root: String, file: GitFile) -> Unit,
    onAgents: (SessionInfo, String) -> Unit,
    onFile: (SessionInfo, ChatLink.File) -> Unit,
    onShown: (String) -> Unit,
    home: @Composable () -> Unit,
) {
    val o = rememberOverview(mesh)
    val loaded by mesh.loaded.collectAsState()
    val workspace by mesh.workspace.collectAsState()
    val session = o.sessions.firstOrNull { it.id == id }
    var seen by rememberSaveable { mutableStateOf(false) }
    var switching by rememberSaveable { mutableStateOf(false) }
    val leave by rememberUpdatedState(onBack)
    LaunchedEffect(session != null) {
        if (session != null) {
            seen = true
            onShown(id)
        } else if (seen) leave()
    }
    if (session == null) {
        val act = actor()
        val down = projectDown(null, o.nodes).filter { it.link == Mesh.LINK_DOWN }
        when {
            seen || !loaded -> Loading(stringResource(R.string.reaching_computers))
            down.isNotEmpty() -> Message(
                stringResource(R.string.unreachable, down.joinToString(", ") { it.name }), stringResource(R.string.offline_body),
                stringResource(R.string.reconnect), { act { down.forEach { mesh.relink(it.id) } } },
                icon = MakoIcons.Cloud, secondary = stringResource(R.string.back), onSecondary = onBack,
            )
            else -> Message(stringResource(R.string.session_gone), "", stringResource(R.string.back), onBack, icon = MakoIcons.Bolt)
        }
        return
    }
    val project = o.projectOf(session)
    val index = remember(o.sessions) { SessionFamilyIndex(o.sessions) }
    val family = remember(index, id) { index.family(index.ancestors(id).lastOrNull() ?: id) }
    val act = actor()
    val pinned = id in o.view.pinnedSessions
    ProvideNow {
        SessionScreen(
            mesh, session.nodeId, id, onBack = onBack, onHome = onHome, home = home,
            onFiles = { root -> onFiles(session.nodeId, root, false) },
            onChanges = { root -> onFiles(session.nodeId, root, true) },
            onDiff = { root, f -> onDiff(session, root, f) },
            onAgents = { path -> onAgents(session, path) },
            onFile = { link -> onFile(session, link) },
            project = project, pinned = pinned, terminalFirst = terminal, onView = onView,
            onPin = if (workspace.editable && o.view.held) ({ pin -> act { mesh.pinSession(session, pin) } }) else null,
            family = family, onSelectMember = onOpen, onOpenSession = { onOpen(it.id) },
            elsewhere = o.now.needs.count { it.id != id },
            onSwitch = { switching = true },
        )
        if (switching) SessionSwitcher(
            mesh, o, session, project,
            onOpen = { switching = false; if (it != id) onOpen(it) },
            onNew = project?.let { { switching = false; onNew(it) } },
            onProject = project?.let { { switching = false; onProject(it) } },
        ) { switching = false }
    }
}

/**
 * SessionSwitcher is the way from a session to another without going back:
 * those that wait for you wherever they are, for one is worth leaving this
 * for, then those of the project.
 */
@Composable
private fun SessionSwitcher(
    mesh: Mesh, o: Overview, here: SessionInfo, project: ProjectItem?,
    onOpen: (String) -> Unit, onNew: (() -> Unit)?, onProject: (() -> Unit)?, onDismiss: () -> Unit,
) {
    val pins = o.view.pinnedSessions.toSet()
    val ofProject = nowGroups(project?.sessions ?: listOf(here), o.view.pinnedSessions)
    val list = ofProject.needs + ofProject.working + ofProject.ended + ofProject.resting
    val elsewhere = o.now.needs.filter { s -> list.none { it.id == s.id } }
    Sheet(onDismiss, project?.label ?: here.label()) {
        if (elsewhere.isNotEmpty()) {
            ListHeading(stringResource(R.string.needs_you_elsewhere))
            for (s in elsewhere) SessionRow(mesh, o.nodes, s, o.projectOf(s), onClick = { onOpen(s.id) })
            ListHeading(stringResource(R.string.sessions))
        }
        for (s in list) SessionRow(
            mesh, o.nodes, s, project, onClick = { onOpen(s.id) }, named = false, chosen = s.id == here.id, pinned = s.id in pins,
        )
        if (onNew != null) ActionRow(MakoIcons.Plus, stringResource(R.string.new_session_here), onClick = onNew)
        if (onProject != null) ActionRow(MakoIcons.Folder, stringResource(R.string.open_project), opens = true, onClick = onProject)
    }
}
