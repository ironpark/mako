package dev.ironpark.mako.ui

import android.net.Uri
import androidx.compose.animation.AnimatedContentTransitionScope
import androidx.compose.animation.EnterTransition
import androidx.compose.animation.ExitTransition
import androidx.compose.animation.ExperimentalSharedTransitionApi
import androidx.compose.animation.SharedTransitionLayout
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.platform.LocalContext
import androidx.core.content.edit
import androidx.navigation.NavBackStackEntry
import androidx.navigation.NavGraphBuilder
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.SessionRef
import dev.ironpark.mako.mako
import dev.ironpark.mako.net.GitHubAppUpdates
import dev.ironpark.mako.net.NodeProjectFiles
import dev.ironpark.mako.util.remoteParent
import dev.ironpark.mako.workspace.view
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.first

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
 * MakoNav is the app's screens: home, the projects; a project, its tabs;
 * the mesh, reading a pairing code, a new session, a project's files and
 * agents, the panels. A pairing code another app read comes as pairing,
 * which joins its computer; a session a notification names opens in its
 * project.
 */
@OptIn(ExperimentalSharedTransitionApi::class)
@Composable
fun MakoNav(mesh: Mesh, target: MutableStateFlow<SessionRef?>, pairing: MutableStateFlow<String?>) {
    val nav = rememberNavController()
    val homeState = rememberHomeState()
    val open by target.collectAsState()
    val pair by pairing.collectAsState()
    val join = rememberJoin(mesh)
    val context = LocalContext.current
    val sessions by mesh.sessions.collectAsState()
    // The project and tab seen last, as "key\ntab", for a swipe from the right edge of home to bring back.
    // It outlasts the app, for home to lead with the session left last.
    val homePrefs = remember(context) { context.getSharedPreferences("home", android.content.Context.MODE_PRIVATE) }
    var lastSeen by rememberSaveable { mutableStateOf(homePrefs.getString("lastSeen", "").orEmpty()) }
    LaunchedEffect(lastSeen) { homePrefs.edit { putString("lastSeen", lastSeen) } }
    val last = lastSeen.substringAfter('\n').takeIf { it.isNotEmpty() }?.let { id -> sessions.firstOrNull { it.id == id } }

    LaunchedEffect(pair) {
        val link = pair ?: return@LaunchedEffect
        pairing.value = null
        nav.popBackStack("home", inclusive = false)
        nav.navigate("mesh")
        // Opened by the link, the app may not have its node running yet.
        mesh.state.first { it == Mesh.State.Running }
        join(link) {}
    }

    fun openProject(key: String, tab: String?) {
        // One project at a time: another opened from one's home preview takes its place.
        if (nav.currentDestination?.route?.startsWith("project") == true) nav.popBackStack()
        nav.navigate("project?key=${routeKey(key)}&tab=${Uri.encode(tab.orEmpty())}")
    }

    LaunchedEffect(open) {
        val ref = open ?: return@LaunchedEffect
        target.value = null
        nav.popBackStack("home", inclusive = false)
        // The session's project is found once its session is known.
        openProject("", ref.id)
    }

    fun newSession(project: ProjectItem?) =
        nav.navigate("new?project=${routeKey(project?.key.orEmpty())}")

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
                    HomeScreen(
                        mesh,
                        onProject = { p, tab -> openProject(p.key, tab) },
                        onMesh = { nav.navigate("mesh") },
                        onNew = ::newSession,
                        onSettings = { nav.navigate("settings") },
                        onScan = { nav.navigate("scan") },
                        onPanels = { node -> nav.navigate("panels/${Uri.encode(node)}") },
                        onUsage = { node -> nav.navigate("usage?node=${Uri.encode(node)}") },
                        onRoutines = { node -> nav.navigate("routines?node=${Uri.encode(node)}") },
                        last = last,
                        onLast = { last?.let { openProject(lastSeen.substringBefore('\n'), it.id) } },
                        askNotifications = true,
                        state = homeState,
                    )
                }
                nodeScreen(
                    "project?key={key}&tab={tab}",
                    enter = { if (initialState.destination.route == "home") MakoMotion.sharedEnter() else MakoMotion.drillEnter() },
                    exit = drillExit,
                ) { entry ->
                    val key = keyOfRoute(entry.arguments?.getString("key").orEmpty())
                    val tab = entry.arguments?.getString("tab").orEmpty().ifEmpty { null }
                    val picked = remember(entry) { entry.savedStateHandle.getStateFlow("tab", "") }
                    val previewState = rememberHomeState(homeState)
                    ProjectScreen(
                        mesh, key, tab, homeState.space.value, picked,
                        onPicked = { entry.savedStateHandle["tab"] = "" },
                        onBack = { nav.popBackStack() },
                        onNew = ::newSession,
                        onBlock = { node, p, projectId, sessionId ->
                            nav.navigate(blockRoute(node, p, space = homeState.space.value, project = projectId, session = sessionId))
                        },
                        onFiles = { node, root -> nav.navigate("files/${Uri.encode(node)}/${Uri.encode(root)}") },
                        onAgents = { s, path -> nav.navigate("agents/${Uri.encode(s.nodeId)}/${Uri.encode(path)}/${Uri.encode(s.id)}") },
                        onFile = { s, link ->
                            val node = Uri.encode(s.nodeId)
                            if (link.folder) nav.navigate("files/$node/${Uri.encode(link.path)}")
                            else nav.navigate("file/$node/${Uri.encode(s.project.ifEmpty { remoteParent(link.path) })}/${Uri.encode(link.path)}?line=${link.line}")
                        },
                        onShown = { k, id -> lastSeen = k + "\n" + id },
                        home = {
                            // Home behind the session, as a swipe from its chat shows it: no element of it travels.
                            CompositionLocalProvider(LocalNavScope provides null) {
                                HomeScreen(
                                    mesh,
                                    onProject = { p, t -> openProject(p.key, t) },
                                    onMesh = { nav.navigate("mesh") },
                                    onNew = ::newSession,
                                    onSettings = { nav.navigate("settings") },
                                    onScan = { nav.navigate("scan") },
                                    state = previewState,
                                )
                            }
                        },
                    )
                }
                // The agents of a session's project, on its node.
                nodeScreen("agents/{node}/{path}/{self}") { entry ->
                    val a = entry.arguments
                    ProjectAgentsScreen(mesh, a?.getString("node").orEmpty(), a?.getString("path").orEmpty(), a?.getString("self").orEmpty(),
                        onBack = { nav.popBackStack() }, onOpen = { openProject("", it.id) })
                }
                nodeScreen("files/{node}/{root}") { entry ->
                    val node = entry.arguments?.getString("node").orEmpty()
                    val root = entry.arguments?.getString("root").orEmpty()
                    val files = remember(mesh.daemon, node) { NodeProjectFiles(mesh.daemon, node) { mesh.copiesFiles(node) } }
                    FilesScreen(files, root, mesh.nodeName(node), onBack = { nav.popBackStack() })
                }
                // A file a conversation links to, on its session's node.
                nodeScreen("file/{node}/{root}/{path}?line={line}") { entry ->
                    val a = entry.arguments
                    val node = a?.getString("node").orEmpty()
                    val files = remember(mesh.daemon, node) { NodeProjectFiles(mesh.daemon, node) }
                    ProjectFileScreen(files, a?.getString("root").orEmpty(), a?.getString("path").orEmpty(),
                        a?.getString("line")?.toLongOrNull() ?: 0L, diffPath = "", from = "", deleted = false,
                        onBack = { nav.popBackStack() },
                        onFile = { link ->
                            if (link.folder) nav.navigate("files/${Uri.encode(node)}/${Uri.encode(link.path)}")
                            else nav.navigate("file/${Uri.encode(node)}/${Uri.encode(a?.getString("root").orEmpty())}/${Uri.encode(link.path)}?line=${link.line}")
                        })
                }
                // The panels of a computer, and one of them a page of its own.
                nodeScreen("panels/{node}") { entry ->
                    val node = entry.arguments?.getString("node").orEmpty()
                    PanelsScreen(mesh, node, homeState.space.value, onBack = { nav.popBackStack() }, onOpen = { p ->
                        nav.navigate(blockRoute(node, p, space = homeState.space.value))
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
                                    openProject("", intent.key)
                                }
                                "draft_message" -> if (intent.text.isNotEmpty()) {
                                    val sid = activeSession.ifEmpty { lastSeen.substringAfter('\n') }
                                    if (sid.isNotEmpty()) {
                                        val s = sessions.firstOrNull { it.id == sid }
                                        val sNode = s?.nodeId ?: targetNode
                                        val cur = drafts[sNode, sid].trimEnd()
                                        drafts[sNode, sid] = if (cur.isEmpty()) intent.text else "$cur\n\n${intent.text}"
                                        openProject("", sid)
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
                                            space = homeState.space.value,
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
                        onOpenSession = { s -> openProject("", s.id) },
                    )
                }
                screen("settings") {
                    SettingsScreen(onBack = { nav.popBackStack() }, onComputers = { nav.navigate("mesh") }, onNotifications = { nav.navigate("notifications") }, onUpdates = { nav.navigate("updates") })
                }
                screen("notifications") {
                    NotificationSettingsScreen(context.mako.notificationPreferences, onBack = { nav.popBackStack() })
                }
                screen("updates") {
                    val updates = remember(context) { GitHubAppUpdates(context.applicationContext) }
                    UpdatesScreen(updates, onBack = { nav.popBackStack() })
                }
                nodeScreen("mesh") { MeshScreen(mesh, onBack = { nav.popBackStack() }, onScan = { nav.navigate("scan") }) }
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
                            // Back in its project, the new session is the tab shown; from home, its project opens on it.
                            val back = nav.currentBackStackEntry
                            if (back?.destination?.route?.startsWith("project") == true) back.savedStateHandle["tab"] = s.id
                            else openProject(project?.key.orEmpty(), s.id)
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
    CompositionLocalProvider(LocalNavScope provides this) { content(entry) }
}
