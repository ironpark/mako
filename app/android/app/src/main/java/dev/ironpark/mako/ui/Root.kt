package dev.ironpark.mako.ui

import android.content.Context
import androidx.activity.BackEventCompat
import androidx.activity.compose.LocalActivity
import androidx.activity.compose.PredictiveBackHandler
import androidx.compose.foundation.ScrollState
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.outlined.Bolt
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.Devices
import androidx.compose.material.icons.outlined.Folder
import androidx.compose.material.icons.outlined.Search
import androidx.compose.material.icons.outlined.Settings
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.MutableState
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.core.content.edit
import com.mikepenz.markdown.model.State
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.of
import dev.ironpark.mako.sessionOffline
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.view
import kotlin.math.max
import kotlin.math.min
import kotlinx.coroutines.launch

/** The app's four places. Their bar neither moves nor changes, and each is always named. */
internal enum class RootTab(val label: Int, val icon: ImageVector) {
    Now(R.string.tab_now, Icons.Outlined.Bolt),
    Projects(R.string.projects, Icons.Outlined.Folder),
    Computers(R.string.computers, Icons.Outlined.Devices),
    Settings(R.string.settings, Icons.Outlined.Settings),
}

/** Which of the root's tabs shows, how far each is scrolled, and the space its projects are of. */
internal class RootState(
    val tab: MutableState<RootTab>,
    /** The space of the workspace shown, by ID; "" for every project's. */
    val space: MutableState<String>,
    val now: LazyListState, val projects: LazyListState, val computers: LazyListState, val settings: ScrollState,
)

/** The root's state; source gives a preview of the root, behind a session, the same tab and scroll without sharing a layout. */
@Composable
internal fun rememberRootState(source: RootState? = null): RootState {
    @Composable fun list(of: LazyListState?) = rememberLazyListState(of?.firstVisibleItemIndex ?: 0, of?.firstVisibleItemScrollOffset ?: 0)
    val tab = rememberSaveable { mutableStateOf(source?.tab?.value ?: RootTab.Now) }
    // The space shown is kept, as the desktop's window keeps it, by its ID.
    val prefs = LocalContext.current.getSharedPreferences("home", android.content.Context.MODE_PRIVATE)
    val space = remember { mutableStateOf(source?.space?.value ?: prefs.getString("space", null).orEmpty()) }
    LaunchedEffect(space.value) { prefs.edit { putString("space", space.value) } }
    val now = list(source?.now)
    val projects = list(source?.projects)
    val computers = list(source?.computers)
    val settings = rememberScrollState(source?.settings?.value ?: 0)
    return remember(now, projects, computers, settings) { RootState(tab, space, now, projects, computers, settings) }
}

/** Where the root leads. A preview of it leads there too. */
internal class RootActions(
    val session: (String) -> Unit,
    val project: (ProjectItem) -> Unit,
    /** Starts a session in a project, on a computer, or where it is asked. */
    val new: (project: ProjectItem?, node: String) -> Unit,
    val scan: () -> Unit,
    val panels: (node: String) -> Unit,
    val usage: (node: String) -> Unit,
    val routines: (node: String) -> Unit,
    val notifications: () -> Unit,
    val updates: () -> Unit,
)

/**
 * RootScreen is the app's four places over one bar: what asks for you and
 * what goes on now; the projects; the computers and how they are reached;
 * and the settings. last is the session left last, which a swipe from the
 * right edge brings back.
 */
@Composable
internal fun RootScreen(
    mesh: Mesh, actions: RootActions, state: RootState = rememberRootState(),
    last: SessionInfo? = null, askNotifications: Boolean = false,
) {
    val o = rememberOverview(mesh)
    var tab by state.tab
    var searching by rememberSaveable { mutableStateOf(false) }
    val panelsNode = remember(o.view, o.nodes) { mesh.panelsNode() }
    if (searching) {
        fun leave(go: () -> Unit) {
            searching = false
            go()
        }
        HomeSearch(
            mesh = mesh, nodes = o.nodes, projects = o.projects, panelsNode = panelsNode,
            onClose = { searching = false },
            onProject = { p, id -> leave { if (id != null) actions.session(id) else actions.project(p) } },
            onNew = { leave { actions.new(null, "") } },
            onMesh = { leave { tab = RootTab.Computers } },
            onSettings = { leave { tab = RootTab.Settings } },
            onPanels = { leave { actions.panels(it) } },
            onUsage = { leave { actions.usage(it) } },
            onRoutines = { leave { actions.routines(it) } },
        )
        return
    }

    // How far a swipe from the right edge has pulled the last session in.
    var pull by remember { mutableFloatStateOf(0f) }
    val haptic = LocalHapticFeedback.current
    val openLast by rememberUpdatedState { last?.let { actions.session(it.id) } }
    val activity = LocalActivity.current
    fun pulled(p: Float) {
        if (last == null) return
        if (p >= 1f && pull < 1f) haptic.performHapticFeedback(HapticFeedbackType.GestureThresholdActivate)
        pull = p
    }
    fun released(open: Boolean) {
        pull = 0f
        if (open) openLast()
    }
    // With gesture navigation the right edge's swipe is the system's back: from
    // that edge it brings the last session back, from the other it goes to the
    // first tab, and from there it leaves.
    PredictiveBackHandler(enabled = LocalNavScope.current != null && (last != null || tab != RootTab.Now)) { events ->
        var edge = BackEventCompat.EDGE_NONE
        try {
            events.collect { e ->
                edge = e.swipeEdge
                if (edge == BackEventCompat.EDGE_RIGHT) pulled(e.progress * 1.5f)
            }
            if (edge == BackEventCompat.EDGE_RIGHT && last != null) released(true)
            else if (tab != RootTab.Now) tab = RootTab.Now
            else activity?.moveTaskToBack(true)
        } finally {
            pull = 0f
        }
    }

    ProvideNow {
        Box(Modifier.fillMaxSize().background(MaterialTheme.colorScheme.background).edgeSwipes(::pulled, ::released)) {
            Column(Modifier.fillMaxSize()) {
                RootHeader(stringResource(tab.label)) {
                    if (o.sessions.isNotEmpty() || o.view.projects.isNotEmpty()) {
                        CircleIconButton(Icons.Outlined.Search, stringResource(R.string.search_home), { searching = true })
                    }
                }
                Box(Modifier.weight(1f)) {
                    when (tab) {
                        RootTab.Now -> NodeContent(mesh, o, actions, { tab = RootTab.Computers }) {
                            NowTab(mesh, o, state.now, actions, askNotifications) { tab = RootTab.Computers }
                        }
                        RootTab.Projects -> NodeContent(mesh, o, actions, { tab = RootTab.Computers }) {
                            ProjectsTab(mesh, o, state, actions, panelsNode)
                        }
                        RootTab.Computers -> {
                            val running by mesh.state.collectAsState()
                            if (running == Mesh.State.Stopped) Disconnected() else ComputersTab(mesh, o, state.computers, actions)
                        }
                        RootTab.Settings -> SettingsScreen(
                            mesh, state.settings, onUsage = actions.usage, onRoutines = actions.routines,
                            onNotifications = actions.notifications, onUpdates = actions.updates,
                        )
                    }
                }
            }
            val ground = MaterialTheme.colorScheme.background
            Column(
                Modifier.align(Alignment.BottomCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(0f to ground.copy(alpha = 0f), 0.45f to ground.copy(alpha = 0.9f), 1f to ground)),
                horizontalAlignment = Alignment.CenterHorizontally,
            ) {
                UndoBar(mesh)
                RootBar(
                    tab, needs = o.now.needs.size, canStart = o.nodes.any { it.trustsUs },
                    onTab = { tab = it }, onNew = { actions.new(null, "") },
                )
            }
            if (last != null) LastSessionPeek(last, o.nodes, pull, Modifier.align(Alignment.CenterEnd))
        }
    }
}

/** RootHeader names the tab shown, large, with what can be done from any of it. */
@Composable
private fun RootHeader(title: String, actions: @Composable RowScope.() -> Unit) {
    Row(
        Modifier.fillMaxWidth().statusBarsPadding().heightIn(min = 52.dp).padding(start = MakoSpace.Gutter, end = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            title, style = MaterialTheme.typography.headlineMedium, maxLines = 1,
            modifier = Modifier.weight(1f).semantics { heading() },
        )
        actions()
    }
}

/**
 * RootBar is the way between the four tabs, over what they list, with a new
 * session beside it. How many sessions wait for you is on the first, from
 * whichever tab shows.
 */
@Composable
private fun RootBar(tab: RootTab, needs: Int, canStart: Boolean, onTab: (RootTab) -> Unit, onNew: () -> Unit) {
    val colors = MaterialTheme.colorScheme
    val lift = if (LocalMakoDark.current) 0.dp else 8.dp
    Row(
        Modifier.navigationBarsPadding().padding(start = 12.dp, end = 12.dp, top = 4.dp, bottom = 8.dp).widthIn(max = 480.dp).fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Surface(shape = CircleShape, color = colors.surfaceContainer, shadowElevation = lift, modifier = Modifier.weight(1f)) {
            Row(Modifier.height(54.dp).padding(horizontal = 4.dp).selectableGroup(), verticalAlignment = Alignment.CenterVertically) {
                for (t in RootTab.entries) {
                    val on = t == tab
                    val ink = if (on) colors.onSurface else colors.onSurfaceVariant
                    val waiting = if (t == RootTab.Now && needs > 0) pluralStringResource(R.plurals.n_need_you, needs, needs) else ""
                    Column(
                        Modifier.weight(1f).fillMaxHeight().padding(vertical = 4.dp).clip(CircleShape)
                            .background(if (on) colors.surfaceContainerHighest else Color.Transparent)
                            .selectable(on, role = Role.Tab) { onTab(t) }
                            .semantics { if (waiting.isNotEmpty()) stateDescription = waiting },
                        horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.Center,
                    ) {
                        Box {
                            Icon(t.icon, null, Modifier.size(20.dp), tint = ink)
                            if (waiting.isNotEmpty()) CountBadge(
                                needs, MakoColors.statusFill(StatusColors.Needs),
                                Modifier.align(Alignment.TopEnd).offset(x = 13.dp, y = (-5).dp).clearAndSetSemantics {},
                            )
                        }
                        Text(
                            stringResource(t.label), style = MaterialTheme.typography.labelSmall, color = ink, maxLines = 1, softWrap = false,
                            fontWeight = if (on) FontWeight.SemiBold else FontWeight.Medium,
                        )
                    }
                }
            }
        }
        if (canStart) Surface(onClick = onNew, shape = CircleShape, color = colors.primary, shadowElevation = lift, modifier = Modifier.size(54.dp)) {
            Box(contentAlignment = Alignment.Center) { Icon(Icons.Filled.Add, stringResource(R.string.new_session), Modifier.size(24.dp)) }
        }
    }
}

/** NodeContent is what the computers have, or why there is none of it: this device's node, or no computer it is let in by. */
@Composable
private fun NodeContent(mesh: Mesh, o: Overview, actions: RootActions, onComputers: () -> Unit, content: @Composable () -> Unit) {
    val running by mesh.state.collectAsState()
    val loaded by mesh.loaded.collectAsState()
    val peers by mesh.peers.collectAsState()
    val scope = rememberCoroutineScope()
    val computers = remember(o, peers) { homeComputers(o.nodes, o.sessions, peers) }
    val down = computers.filter { it.sessionOffline() }
    val none = o.sessions.isEmpty() && o.nodes.none { it.trustsUs }
    var refreshing by remember { mutableStateOf(false) }
    when (val s = running) {
        Mesh.State.Starting -> Loading(stringResource(R.string.starting_node))
        is Mesh.State.Failed -> Message(
            stringResource(R.string.node_failed), s.message, stringResource(R.string.retry), mesh::start, icon = Icons.Outlined.CloudOff,
        )
        Mesh.State.Stopped -> Disconnected()
        Mesh.State.Running -> when {
            !loaded && o.sessions.isEmpty() -> PlaceholderRows(5, stringResource(R.string.reaching_computers))
            // Computers known but not reached now: say so, not that there are none.
            none && down.isEmpty() && computers.any { it.link == Mesh.LINK_LINKING } -> PlaceholderRows(5, stringResource(R.string.reaching_computers))
            none && down.isNotEmpty() -> Message(
                stringResource(R.string.unreachable, down.joinToString(", ") { it.name }), stringResource(R.string.offline_body),
                stringResource(R.string.reconnect), { scope.launch { down.forEach { runCatching { mesh.relink(it.id) } } } },
                icon = Icons.Outlined.CloudOff, secondary = stringResource(R.string.computers), onSecondary = onComputers,
            )
            none && peers.isNotEmpty() -> Message(
                stringResource(R.string.unreachable_any), stringResource(R.string.offline_body), stringResource(R.string.computers), onComputers,
                icon = Icons.Outlined.CloudOff,
            )
            none -> ConnectFirst(onScan = actions.scan, onFind = onComputers)
            else -> PullToRefreshBox(
                isRefreshing = refreshing,
                onRefresh = {
                    refreshing = true
                    scope.launch {
                        try {
                            mesh.refreshAll()
                        } finally {
                            refreshing = false
                        }
                    }
                },
                modifier = Modifier.fillMaxSize(),
            ) { content() }
        }
    }
}
