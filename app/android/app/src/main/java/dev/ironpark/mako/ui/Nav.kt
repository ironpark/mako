package dev.ironpark.mako.ui

import android.content.Context
import android.net.Uri
import android.widget.Toast
import androidx.compose.animation.AnimatedContentTransitionScope
import androidx.compose.animation.EnterTransition
import androidx.compose.animation.ExitTransition
import androidx.compose.animation.ExperimentalSharedTransitionApi
import androidx.compose.animation.SharedTransitionLayout
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.core.content.edit
import androidx.navigation.NavBackStackEntry
import androidx.navigation.NavGraphBuilder
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
import com.mikepenz.markdown.model.State
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.SessionRef
import dev.ironpark.mako.mako
import dev.ironpark.mako.net.GitHubAppUpdates
import dev.ironpark.mako.net.NodeProjectFiles
import dev.ironpark.mako.util.remoteJoin
import dev.ironpark.mako.util.remoteParent
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.workspace.Project
import dev.ironpark.mako.workspace.view
import kotlinx.coroutines.flow.MutableStateFlow

/** The route of a session, which another takes the place of. */
private const val SessionRoute = "session/{id}"

internal enum class PopTransitionKind {
    Modal,
    SharedToHome,
    Drill,
}

internal fun popTransitionKind(fromRoute: String?, toRoute: String?): PopTransitionKind = when {
    fromRoute == "scan" || fromRoute?.startsWith("new") == true -> PopTransitionKind.Modal
    fromRoute?.startsWith("project") == true && toRoute == "home" -> PopTransitionKind.SharedToHome
    else -> PopTransitionKind.Drill
}

private fun NavBackStackEntry.isProjectRoute(): Boolean =
    destination.route?.startsWith("project") == true

private fun NavBackStackEntry.isModalRoute(): Boolean =
    destination.route == "scan" || destination.route?.startsWith("new") == true

/**
 * MakoNav is the app's screens: the root's four tabs; over them a session, a
 * project, reading a pairing code, a new session, a project's files and
 * agents, the panels and the settings' pages. A pairing code another app read
 * comes as pairing, whose computer onPair joins once the user agrees to; a
 * session a notification names opens over the root.
 */
@OptIn(ExperimentalSharedTransitionApi::class)
@Composable
fun MakoNav(mesh: Mesh, target: MutableStateFlow<SessionRef?>, pairing: MutableStateFlow<String?>, onPair: (String) -> Unit) {
    val nav = rememberNavController()
    val root = rememberRootState()
    val open by target.collectAsState()
    val pair by pairing.collectAsState()
    val context = LocalContext.current
    val sessions by mesh.sessions.collectAsState()
    val resources = LocalResources.current
    // The session seen last, by its ID, for a swipe from the right edge of the root to bring back. It outlasts the app.
    val homePrefs = remember(context) { context.getSharedPreferences("home", android.content.Context.MODE_PRIVATE) }
    var lastSeen by rememberSaveable { mutableStateOf(homePrefs.getString("lastSession", "").orEmpty()) }
    LaunchedEffect(lastSeen) { homePrefs.edit { putString("lastSession", lastSeen) } }
    val last = sessions.firstOrNull { it.id == lastSeen }
    // The sessions left at their terminal come back to it.
    val terminals = remember { mutableStateMapOf<String, Boolean>() }

    // An answer that did not reach its session says so wherever the user is by then: it was held, and they went on.
    LaunchedEffect(mesh) {
        mesh.answers.failed.collect { (a, e) ->
            Toast.makeText(context, resources.getString(R.string.answer_failed, a.what, e.message ?: e.toString()), Toast.LENGTH_LONG).show()
        }
    }

    pair?.let { link ->
        PairDialog(link, onDismiss = { pairing.value = null }, onJoin = {
            pairing.value = null
            onPair(link)
            nav.popBackStack("home", inclusive = false)
            root.tab.value = RootTab.Computers
        })
    }

    fun openSession(id: String) = nav.navigate("session/${Uri.encode(id)}") {
        // One session at a time: another opened from one takes its place.
        if (nav.currentDestination?.route == SessionRoute) popUpTo(SessionRoute) { inclusive = true }
    }

    fun openProject(key: String) {
        // Back to the project a session was opened from, rather than another page of it.
        val under = nav.previousBackStackEntry
        if (under?.isProjectRoute() == true && keyOfRoute(under.arguments?.getString("key").orEmpty()) == key) nav.popBackStack()
        else nav.navigate("project?key=${routeKey(key)}")
    }

    LaunchedEffect(open) {
        val ref = open ?: return@LaunchedEffect
        target.value = null
        nav.popBackStack("home", inclusive = false)
        openSession(ref.id)
    }

    fun newSession(project: ProjectItem?, node: String = "") =
        nav.navigate("new?project=${routeKey(project?.key.orEmpty())}&node=${Uri.encode(node)}")

    fun openFiles(node: String, path: String, changes: Boolean = false) =
        nav.navigate("files/${Uri.encode(node)}/${Uri.encode(path)}?section=${if (changes) 1 else 0}")

    fun openDiff(node: String, root: String, f: GitFile) = nav.navigate(
        "file/${Uri.encode(node)}/${Uri.encode(root)}/${Uri.encode(remoteJoin(root, f.path))}?line=0&diff=${Uri.encode(f.path)}&from=${Uri.encode(f.from)}&gone=${f.status == "deleted"}",
    )

    val actions = RootActions(
        session = ::openSession,
        project = { openProject(it.key) },
        new = ::newSession,
        scan = { nav.navigate("scan") },
        panels = { node -> nav.navigate("panels/${Uri.encode(node)}") },
        usage = { node -> nav.navigate("usage?node=${Uri.encode(node)}") },
        routines = { node -> nav.navigate("routines?node=${Uri.encode(node)}") },
        notifications = { nav.navigate("notifications") },
        updates = { nav.navigate("updates") },
    )

    @Composable
    fun Project(key: String) = ProjectScreen(
        mesh, key, root.space.value,
        onBack = { nav.popBackStack() },
        onSession = ::openSession,
        onNew = { newSession(it) },
        onFiles = ::openFiles,
        onDiff = ::openDiff,
        onPanel = { node, p, id -> nav.navigate(blockRoute(node, p, space = root.space.value, project = id)) },
    )

    val drillEnter: AnimatedContentTransitionScope<NavBackStackEntry>.() -> EnterTransition = { MakoMotion.drillEnter() }
    val drillExit: AnimatedContentTransitionScope<NavBackStackEntry>.() -> ExitTransition = {
        if (targetState.isModalRoute()) MakoMotion.modalBackgroundExit() else MakoMotion.drillExit()
    }
    val routePopEnter: AnimatedContentTransitionScope<NavBackStackEntry>.() -> EnterTransition = {
        when (popTransitionKind(initialState.destination.route, targetState.destination.route)) {
            PopTransitionKind.Modal -> MakoMotion.modalBackgroundPopEnter()
            PopTransitionKind.SharedToHome -> MakoMotion.sharedEnter()
            PopTransitionKind.Drill -> MakoMotion.drillPopEnter()
        }
    }
    val routePopExit: AnimatedContentTransitionScope<NavBackStackEntry>.() -> ExitTransition = {
        when (popTransitionKind(initialState.destination.route, targetState.destination.route)) {
            PopTransitionKind.Modal -> MakoMotion.modalPopExit()
            PopTransitionKind.SharedToHome -> MakoMotion.sharedPopExit()
            PopTransitionKind.Drill -> MakoMotion.drillPopExit()
        }
    }

    // A screen of what the computers have, which there is none of while this device is disconnected.
    fun NavGraphBuilder.nodeScreen(
        route: String,
        enter: (AnimatedContentTransitionScope<NavBackStackEntry>.() -> EnterTransition)? = null,
        exit: (AnimatedContentTransitionScope<NavBackStackEntry>.() -> ExitTransition)? = null,
        popEnter: (AnimatedContentTransitionScope<NavBackStackEntry>.() -> EnterTransition)? = null,
        content: @Composable (NavBackStackEntry) -> Unit,
    ) = screen(route, enter, exit, popEnter) { entry ->
        val running by mesh.state.collectAsState()
        if (running == Mesh.State.Stopped) Disconnected(onBack = { nav.popBackStack() }) else content(entry)
    }

    val modalEnter: AnimatedContentTransitionScope<NavBackStackEntry>.() -> EnterTransition = { MakoMotion.modalEnter() }
    val modalExit: AnimatedContentTransitionScope<NavBackStackEntry>.() -> ExitTransition = { MakoMotion.modalPopExit() }

    SharedTransitionLayout {
        CompositionLocalProvider(LocalSharedScope provides this) {
            NavHost(
                nav,
                startDestination = "home",
                enterTransition = drillEnter,
                exitTransition = drillExit,
                popEnterTransition = routePopEnter,
                popExitTransition = routePopExit,
                predictivePopEnterTransition = { _ -> routePopEnter() },
                predictivePopExitTransition = { _ -> routePopExit() },
            ) {
                screen(
                    "home",
                    // Home opens into a project: the row's mark and name travel, the rest cross-fades cleanly.
                    exit = {
                        when {
                            targetState.isProjectRoute() -> MakoMotion.sharedExit()
                            targetState.isModalRoute() -> MakoMotion.modalBackgroundExit()
                            else -> MakoMotion.drillExit()
                        }
                    },
                ) {
                    RootScreen(mesh, actions, root, last = last, askNotifications = true)
                }
                nodeScreen(
                    "project?key={key}",
                    enter = { if (initialState.destination.route == "home") MakoMotion.sharedEnter() else MakoMotion.drillEnter() },
                    exit = drillExit,
                ) { entry -> Project(keyOfRoute(entry.arguments?.getString("key").orEmpty())) }
                nodeScreen(SessionRoute) { entry ->
                    val id = entry.arguments?.getString("id").orEmpty()
                    val under = remember(entry) { nav.previousBackStackEntry?.takeIf { it.isProjectRoute() } }
                    val preview = rememberRootState(root)
                    SessionPage(
                        mesh, id, terminal = terminals[id] == true, onView = { terminals[id] = it },
                        onBack = { nav.popBackStack() },
                        // A swipe goes to what it shows behind the session: its project where it was opened there, or else the root.
                        onHome = { if (under != null) nav.popBackStack() else nav.popBackStack("home", inclusive = false) },
                        onOpen = ::openSession,
                        onNew = { newSession(it) },
                        onProject = { openProject(it.key) },
                        onFiles = ::openFiles,
                        onDiff = { s, root, f -> openDiff(s.nodeId, root, f) },
                        onAgents = { s, path -> nav.navigate("agents/${Uri.encode(s.nodeId)}/${Uri.encode(path)}/${Uri.encode(s.id)}") },
                        onFile = { s, link ->
                            if (link.folder) openFiles(s.nodeId, link.path)
                            else nav.navigate("file/${Uri.encode(s.nodeId)}/${Uri.encode(s.project.ifEmpty { remoteParent(link.path) })}/${Uri.encode(link.path)}?line=${link.line}")
                        },
                        onShown = { lastSeen = it },
                        home = {
                            // No element of what is behind the session travels.
                            CompositionLocalProvider(LocalNavScope provides null) {
                                if (under != null) Project(keyOfRoute(under.arguments?.getString("key").orEmpty()))
                                else RootScreen(mesh, actions, preview)
                            }
                        },
                    )
                }
                // The agents of a session's project, on its node.
                nodeScreen("agents/{node}/{path}/{self}") { entry ->
                    val a = entry.arguments
                    ProjectAgentsScreen(mesh, a?.getString("node").orEmpty(), a?.getString("path").orEmpty(), a?.getString("self").orEmpty(),
                        onBack = { nav.popBackStack() }, onOpen = { openSession(it.id) })
                }
                nodeScreen("files/{node}/{root}?section={section}") { entry ->
                    val node = entry.arguments?.getString("node").orEmpty()
                    val folder = entry.arguments?.getString("root").orEmpty()
                    val files = remember(mesh.daemon, node) { NodeProjectFiles(mesh.daemon, node) { mesh.copiesFiles(node) } }
                    FilesScreen(
                        files, folder, mesh.nodeName(node), onBack = { nav.popBackStack() },
                        initialSection = entry.arguments?.getString("section")?.toIntOrNull() ?: 0,
                    )
                }
                // A file a conversation links to, on its session's node.
                nodeScreen("file/{node}/{root}/{path}?line={line}&diff={diff}&from={from}&gone={gone}") { entry ->
                    val a = entry.arguments
                    val node = a?.getString("node").orEmpty()
                    val files = remember(mesh.daemon, node) { NodeProjectFiles(mesh.daemon, node) }
                    ProjectFileScreen(files, a?.getString("root").orEmpty(), a?.getString("path").orEmpty(),
                        a?.getString("line")?.toLongOrNull() ?: 0L,
                        diffPath = a?.getString("diff").orEmpty(), from = a?.getString("from").orEmpty(), deleted = a?.getString("gone") == "true",
                        onBack = { nav.popBackStack() },
                        onFile = { link ->
                            if (link.folder) openFiles(node, link.path)
                            else nav.navigate("file/${Uri.encode(node)}/${Uri.encode(a?.getString("root").orEmpty())}/${Uri.encode(link.path)}?line=${link.line}")
                        })
                }
                // The panels of a computer, and one of them a page of its own.
                nodeScreen("panels/{node}") { entry ->
                    val node = entry.arguments?.getString("node").orEmpty()
                    PanelsScreen(mesh, node, root.space.value, onBack = { nav.popBackStack() }, onOpen = { p ->
                        nav.navigate(blockRoute(node, p, space = root.space.value))
                    })
                }
                nodeScreen("block/{node}/{block}?title={title}&scope={scope}&scopeKind={scopeKind}&space={space}&project={project}&session={session}&instance={instance}&params={params}") { entry ->
                    val a = entry.arguments
                    val blockNode = a?.getString("node").orEmpty()
                    val activeSession = a?.getString("session").orEmpty()
                    val drafts = rememberDrafts()
                    BlockScreen(
                        mesh = mesh,
                        node = blockNode,
                        block = a?.getString("block").orEmpty(),
                        title = a?.getString("title").orEmpty(),
                        pinnedScope = a?.getString("scope").orEmpty(),
                        declaredScope = a?.getString("scopeKind").orEmpty(),
                        activeSpace = a?.getString("space").orEmpty(),
                        activeProject = a?.getString("project").orEmpty(),
                        activeSession = activeSession,
                        instance = a?.getString("instance").orEmpty(),
                        params = a?.getString("params").orEmpty(),
                        onPluginOpen = { intent ->
                            val targetNode = intent.node.takeIf { it.isNotEmpty() && it != "local" } ?: blockNode
                            val folder = intent.folder.ifEmpty { intent.repo }
                            when (intent.kind) {
                                "file" -> if (intent.path.isNotEmpty()) {
                                    val fullPath = if (folder.isNotEmpty() && !intent.path.startsWith("/") && !intent.path.contains(":\\")) {
                                        folder.trimEnd('/') + "/" + intent.path.trimStart('/')
                                    } else intent.path
                                    val root = folder.ifEmpty { remoteParent(fullPath) }
                                    nav.navigate("file/${Uri.encode(targetNode)}/${Uri.encode(root)}/${Uri.encode(fullPath)}?line=${intent.line}")
                                }
                                "diff" -> if (intent.path.isNotEmpty() && folder.isNotEmpty()) {
                                    val fullPath = if (!intent.path.startsWith("/") && !intent.path.contains(":\\")) {
                                        folder.trimEnd('/') + "/" + intent.path.trimStart('/')
                                    } else intent.path
                                    nav.navigate("file/${Uri.encode(targetNode)}/${Uri.encode(folder)}/${Uri.encode(fullPath)}?line=0")
                                }
                                "session" -> if (intent.key.isNotEmpty()) {
                                    openSession(intent.key)
                                }
                                "draft_message" -> if (intent.text.isNotEmpty()) {
                                    val sid = activeSession.ifEmpty { lastSeen }
                                    if (sid.isNotEmpty()) {
                                        val s = sessions.firstOrNull { it.id == sid }
                                        val sNode = s?.nodeId ?: targetNode
                                        val cur = drafts[sNode, sid].trimEnd()
                                        drafts[sNode, sid] = if (cur.isEmpty()) intent.text else "$cur\n\n${intent.text}"
                                        openSession(sid)
                                    }
                                }
                                "new_session" -> if (folder.isNotEmpty()) {
                                    val route = buildString {
                                        append("new?project=")
                                        append("&node=${Uri.encode(targetNode)}")
                                        append("&folder=${Uri.encode(folder)}")
                                        append("&prompt=${Uri.encode(intent.text)}")
                                        append("&worktree=${if (intent.worktree) "1" else "0"}")
                                        append("&branch=${Uri.encode(intent.branch)}")
                                        append("&base=${Uri.encode(intent.base)}")
                                        append("&start=${Uri.encode(intent.commit)}")
                                    }
                                    nav.navigate(route)
                                }
                                "tab" -> if (intent.block.isNotEmpty()) {
                                    val p = Panel(
                                        block = intent.block,
                                        title = intent.title.ifEmpty { intent.block.substringAfterLast('/') },
                                        detail = "",
                                        pinnedScope = intent.scope,
                                    )
                                    nav.navigate(
                                        blockRoute(
                                            node = targetNode,
                                            panel = p,
                                            space = root.space.value,
                                            project = a?.getString("project").orEmpty(),
                                            session = activeSession,
                                            instance = intent.key,
                                            params = intent.params,
                                        ),
                                    )
                                }
                            }
                        },
                        onBack = { nav.popBackStack() },
                    )
                }
                nodeScreen("usage?node={node}") { entry ->
                    AccountUsageScreen(
                        mesh = mesh,
                        initialNode = entry.arguments?.getString("node").orEmpty(),
                        onBack = { nav.popBackStack() },
                    )
                }
                nodeScreen("routines?node={node}") { entry ->
                    RoutinesScreen(
                        mesh = mesh,
                        initialNode = entry.arguments?.getString("node").orEmpty(),
                        onBack = { nav.popBackStack() },
                        onOpenSession = { s -> openSession(s.id) },
                    )
                }
                screen("notifications") {
                    NotificationSettingsScreen(context.mako.notificationPreferences, onBack = { nav.popBackStack() })
                }
                screen("updates") {
                    val updates = remember(context) { GitHubAppUpdates(context.applicationContext) }
                    UpdatesScreen(updates, onBack = { nav.popBackStack() })
                }
                nodeScreen("scan", enter = modalEnter, exit = modalExit, popEnter = modalEnter) {
                    ScanScreen(mesh, onBack = { nav.popBackStack() })
                }
                nodeScreen("new?project={project}&node={node}&folder={folder}&prompt={prompt}&worktree={worktree}&branch={branch}&base={base}&start={start}", enter = modalEnter, exit = modalExit, popEnter = modalEnter) { entry ->
                    val key = keyOfRoute(entry.arguments?.getString("project").orEmpty())
                    val workspace by mesh.workspace.collectAsState()
                    val view = remember(workspace.state) { workspace.state.view() }
                    val project = remember(view, sessions, key) {
                        if (key.isEmpty()) null else projectIndex(view, sessions, mesh::nodeName).firstOrNull { it.key == key }
                    }
                    NewSessionScreen(
                        mesh = mesh,
                        project = project,
                        initialNode = entry.arguments?.getString("node").orEmpty(),
                        initialFolder = entry.arguments?.getString("folder").orEmpty(),
                        initialPrompt = entry.arguments?.getString("prompt").orEmpty(),
                        initialWorktree = entry.arguments?.getString("worktree") == "1",
                        initialBranch = entry.arguments?.getString("branch").orEmpty(),
                        initialBase = entry.arguments?.getString("base").orEmpty(),
                        initialStart = entry.arguments?.getString("start").orEmpty(),
                        onBack = { nav.popBackStack() },
                        onStarted = { s ->
                            nav.popBackStack()
                            openSession(s.id)
                        },
                    )
                }
            }
        }
    }
}

private fun blockRoute(
    node: String,
    panel: Panel,
    space: String = "",
    project: String = "",
    session: String = "",
    instance: String = "",
    params: String = "",
): String = buildString {
    append("block/${Uri.encode(node)}/${Uri.encode(panel.block)}")
    append("?title=${Uri.encode(panel.title)}")
    append("&scope=${Uri.encode(panel.pinnedScope)}")
    append("&scopeKind=${Uri.encode(panel.scopeKind)}")
    append("&space=${Uri.encode(space)}")
    append("&project=${Uri.encode(project)}")
    append("&session=${Uri.encode(session)}")
    append("&instance=${Uri.encode(instance)}")
    append("&params=${Uri.encode(params)}")
}

/** A destination whose content knows the transition it is in, for the elements it shares. */
private fun NavGraphBuilder.screen(
    route: String,
    enter: (AnimatedContentTransitionScope<NavBackStackEntry>.() -> EnterTransition)? = null,
    exit: (AnimatedContentTransitionScope<NavBackStackEntry>.() -> ExitTransition)? = null,
    popEnter: (AnimatedContentTransitionScope<NavBackStackEntry>.() -> EnterTransition)? = null,
    popExit: (AnimatedContentTransitionScope<NavBackStackEntry>.() -> ExitTransition)? = null,
    content: @Composable (NavBackStackEntry) -> Unit,
) = composable(
    route, enterTransition = enter, exitTransition = exit, popEnterTransition = popEnter, popExitTransition = popExit,
) { entry ->
    CompositionLocalProvider(LocalNavScope provides this) {
        // The ground each screen is on, and the ink of what is written on it.
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) { content(entry) }
    }
}
