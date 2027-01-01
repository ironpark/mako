package dev.ironpark.mako.ui

import android.content.Context
import androidx.activity.BackEventCompat
import androidx.activity.compose.LocalActivity
import androidx.activity.compose.PredictiveBackHandler
import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.ScrollState
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.material3.pulltorefresh.PullToRefreshDefaults
import androidx.compose.material3.pulltorefresh.rememberPullToRefreshState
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
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.content.edit
import com.mikepenz.markdown.model.State
import dev.ironpark.mako.BuildConfig
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.of
import dev.ironpark.mako.sessionOffline
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.LOOK_COLORS
import dev.ironpark.mako.workspace.Look
import dev.ironpark.mako.workspace.WorkspaceView
import dev.ironpark.mako.workspace.view
import kotlin.math.max
import kotlin.math.min
import kotlinx.coroutines.launch

/** The app's four places. Their bar neither moves nor changes, and each is always named. */
internal enum class RootTab(val label: Int, val icon: ImageVector) {
    Now(R.string.tab_now, MakoIcons.Now),
    Projects(R.string.projects, MakoIcons.Projects),
    Computers(R.string.computers, MakoIcons.Computer),
    Settings(R.string.settings, MakoIcons.Settings),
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
    var choosing by rememberSaveable { mutableStateOf(false) }
    var adding by rememberSaveable { mutableStateOf(false) }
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
            // The tab gone to comes in from its side of the bar.
            AnimatedContent(
                tab, Modifier.fillMaxSize(), label = "tab",
                transitionSpec = { MakoMotion.besideEnter(targetState > initialState) togetherWith MakoMotion.besideExit(targetState > initialState) using null },
            ) { shown ->
                when (shown) {
                    RootTab.Now -> NodeContent(mesh, o, actions, { tab = RootTab.Computers }) {
                        NowTab(mesh, o, state, actions, askNotifications) { tab = RootTab.Computers }
                    }
                    RootTab.Projects -> NodeContent(mesh, o, actions, { tab = RootTab.Computers }) {
                        ProjectsTab(mesh, o, state, actions, panelsNode)
                    }
                    RootTab.Computers -> {
                        val running by mesh.state.collectAsState()
                        if (running == Mesh.State.Stopped) UnderHeader { Disconnected() }
                        else Refreshed(mesh) { ComputersTab(mesh, o, state.computers, actions, adding) { adding = it } }
                    }
                    RootTab.Settings -> SettingsScreen(
                        mesh, state.settings, onUsage = actions.usage, onRoutines = actions.routines,
                        onNotifications = actions.notifications, onUpdates = actions.updates,
                    )
                }
            }
            RootHeader(tab, o, state, onComputers = { tab = RootTab.Computers }, onSpaces = { choosing = true }, onAdd = { adding = true }) { searching = true }
            val ground = MaterialTheme.colorScheme.background
            Column(
                Modifier.align(Alignment.BottomCenter).fillMaxWidth()
                    .background(Brush.verticalGradient(0f to ground.copy(alpha = 0f), 0.45f to ground.copy(alpha = 0.9f), 1f to ground)),
                horizontalAlignment = Alignment.CenterHorizontally,
            ) {
                UndoBar(mesh)
                RootBar(
                    tab, needs = o.now.needs.size, canStart = o.nodes.any { it.hasSessionRoute() },
                    onTab = { tab = it }, onNew = { actions.new(null, "") },
                )
            }
            if (choosing) SpacesSheet(o, state.space) { choosing = false }
            if (last != null) LastSessionPeek(last, o.nodes, pull, Modifier.align(Alignment.CenterEnd))
        }
    }
}

/**
 * RootHeader is the header of the tab that shows: what it comes to in a few
 * words and a line on it, told from the space of the workspace shown, which
 * the words open where there are several.
 */
@Composable
private fun RootHeader(
    tab: RootTab, o: Overview, state: RootState, onComputers: () -> Unit, onSpaces: () -> Unit, onAdd: () -> Unit, onSearch: () -> Unit,
) {
    val range = with(LocalDensity.current) { HeaderRange.toPx() }
    val spaced = (tab == RootTab.Now || tab == RootTab.Projects) && o.view.held && o.view.spaces.isNotEmpty()
    val (title, note) = tabWords(tab, o, state)
    TabHeader(
        title, note,
        scrolled = {
            when (tab) {
                RootTab.Now -> state.now.under(range)
                RootTab.Projects -> state.projects.under(range)
                RootTab.Computers -> state.computers.under(range)
                RootTab.Settings -> (state.settings.value / range).coerceIn(0f, 1f)
            }
        },
        lead = if (spaced) spaceName(o.view, o.view.spaceIndex(state.space.value)) else "", onTitle = if (spaced) onSpaces else null,
    ) {
        val linked = o.nodes.count { it.hasSessionRoute() }
        if (tab == RootTab.Now && linked > 0) {
            val words = pluralStringResource(R.plurals.n_linked, linked, linked)
            Row(
                Modifier.height(44.dp).clip(CircleShape).clickable(role = Role.Button, onClick = onComputers).semantics { contentDescription = words }.padding(horizontal = 8.dp),
                verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                Dot(MakoColors.statusFill(StatusColors.Good), size = 7.dp)
                Icon(MakoIcons.Computer, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                Text("$linked", style = MaterialTheme.typography.titleSmall.tabular(), color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.clearAndSetSemantics { })
            }
        }
        when {
            tab == RootTab.Computers -> CircleIconButton(MakoIcons.Plus, stringResource(R.string.connect_new), onAdd)
            tab != RootTab.Settings && (o.sessions.isNotEmpty() || o.view.projects.isNotEmpty()) ->
                CircleIconButton(MakoIcons.Search, stringResource(R.string.search_home), onSearch)
        }
    }
}

/** What a tab comes to, in a few words, and a line on it. */
@Composable
private fun tabWords(tab: RootTab, o: Overview, state: RootState): Pair<String, String> {
    val at = if (o.view.held) o.view.spaceIndex(state.space.value) else 0
    return when (tab) {
        RootTab.Now -> {
            if (o.sessions.isEmpty()) return stringResource(R.string.tab_now) to ""
            val groups = remember(o, at) { o.within(at) }
            val (needs, working, ended) = Triple(groups.needs.size, groups.working.size, groups.ended.size)
            when {
                needs > 0 -> pluralStringResource(R.plurals.waiting_title, needs, needs)
                working > 0 -> stringResource(R.string.now_smooth)
                else -> stringResource(R.string.now_quiet)
            } to listOfNotNull(
                pluralStringResource(R.plurals.agents_working, working, working).takeIf { working > 0 },
                pluralStringResource(R.plurals.new_results, ended, ended).takeIf { ended > 0 },
            ).joinToString(", ").ifEmpty { stringResource(R.string.nothing_waits) }
        }
        RootTab.Projects -> {
            val shown = remember(o, at) { homeProjects(o.projects, at, o.view.pinnedProjects) }
            val sessions = shown.sumOf { it.sessions.size }
            stringResource(R.string.projects) to if (shown.isEmpty()) "" else dotted(
                pluralStringResource(R.plurals.projects_count, shown.size, shown.size), pluralStringResource(R.plurals.sessions_count, sessions, sessions),
            )
        }
        RootTab.Computers -> {
            val mine = o.nodes.filter { it.mine() }
            val linked = mine.count { it.hasSessionRoute() }
            val relayed = mine.count { it.relayed() && it.hasSessionRoute() }
            stringResource(R.string.computers) to if (mine.isEmpty()) "" else listOfNotNull(
                stringResource(R.string.computers_linked, linked, mine.size),
                if (relayed > 0) pluralStringResource(R.plurals.computers_relayed, relayed, relayed) else null,
            ).joinToString(" ")
        }
        RootTab.Settings -> stringResource(R.string.settings) to dotted(stringResource(R.string.app_name), BuildConfig.VERSION_NAME)
    }
}

/** What the space at an index of the workspace is called; 0 is every project's. */
@Composable
internal fun spaceName(view: WorkspaceView, at: Int): String {
    val space = view.spaces.getOrNull(at - 1)
    return if (space == null) stringResource(R.string.all_spaces) else space.name.ifEmpty { stringResource(R.string.space_n, at) }
}

/** SpacesSheet is the desktop's spaces, to show one of them here. */
@Composable
private fun SpacesSheet(o: Overview, shown: MutableState<String>, onDismiss: () -> Unit) {
    val view = o.view
    val current = view.spaceIndex(shown.value)
    Sheet(onDismiss, stringResource(R.string.spaces), stringResource(R.string.spaces_note)) {
        for (i in view.firstSpace()..view.spaces.size) {
            val projects = homeProjects(o.projects, i, view.pinnedProjects)
            val sessions = projects.sumOf { it.sessions.size }
            val color = view.spaces.getOrNull(i - 1)?.color?.takeIf { c -> LOOK_COLORS.any { it.first == c } }?.let { Look("", it).tint() }
            Row(
                Modifier.fillMaxWidth().lineAbove(i > view.firstSpace(), ActionInset).selectable(i == current, role = Role.RadioButton) {
                    shown.value = view.spaceId(i)
                    onDismiss()
                }.heightIn(min = 44.dp).padding(horizontal = MakoSpace.Gutter, vertical = 4.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Icon(MakoIcons.Layers, null, Modifier.size(20.dp), tint = color ?: MaterialTheme.colorScheme.onSurfaceVariant)
                Spacer(Modifier.width(MakoSpace.RowGap))
                Column(Modifier.weight(1f)) {
                    Text(
                        spaceName(view, i), style = MaterialTheme.typography.titleSmall, fontWeight = if (i == current) FontWeight.Bold else FontWeight.Medium,
                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                    )
                    Text(
                        dotted(pluralStringResource(R.plurals.projects_count, projects.size, projects.size), pluralStringResource(R.plurals.sessions_count, sessions, sessions)),
                        style = MaterialTheme.typography.bodySmall, color = MakoColors.faint,
                    )
                }
                if (i == current) Icon(MakoIcons.Check, null, Modifier.size(18.dp))
            }
        }
        Text(
            stringResource(R.string.spaces_hint), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint,
            modifier = Modifier.padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 10.dp),
        )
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
    Row(
        Modifier.navigationBarsPadding().padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 4.dp, bottom = 8.dp).widthIn(max = 480.dp).fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Surface(shape = CircleShape, color = colors.surfaceContainer, modifier = Modifier.weight(1f).lifted(Lift.Float, CircleShape)) {
            val at by animateFloatAsState(tab.ordinal.toFloat(), MakoMotion.SnappySpring, label = "tab")
            val thumb = if (LocalMakoDark.current) Color(0xFF3A3A40) else colors.surfaceContainerHigh
            Row(
                Modifier.height(54.dp).padding(4.dp).drawBehind {
                    val width = size.width / RootTab.entries.size
                    drawRoundRect(thumb, Offset(width * at, 0f), Size(width, size.height), CornerRadius(size.height / 2))
                }.selectableGroup(),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                for (t in RootTab.entries) {
                    val on = t == tab
                    val ink = if (on) colors.onSurface else colors.onSurfaceVariant
                    val waiting = if (t == RootTab.Now && needs > 0) pluralStringResource(R.plurals.n_need_you, needs, needs) else ""
                    Column(
                        Modifier.weight(1f).fillMaxHeight().clip(CircleShape)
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
        if (canStart) Surface(onClick = onNew, shape = CircleShape, color = colors.primary, modifier = Modifier.size(54.dp).pressScale(pressedScale = 0.94f).lifted(Lift.Float, CircleShape)) {
            Box(contentAlignment = Alignment.Center) { Icon(MakoIcons.Plus, stringResource(R.string.new_session), Modifier.size(22.dp)) }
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
    val none = o.sessions.isEmpty() && o.nodes.none { it.hasSessionRoute() }
    if (running == Mesh.State.Running && (loaded || o.sessions.isNotEmpty()) && !none) Refreshed(mesh, content)
    else UnderHeader { when (val s = running) {
        Mesh.State.Starting -> Loading(stringResource(R.string.starting_node))
        is Mesh.State.Failed -> Message(
            stringResource(R.string.node_failed), s.message, stringResource(R.string.retry), mesh::start, icon = MakoIcons.Cloud,
        )
        Mesh.State.Stopped -> Disconnected()
        Mesh.State.Running -> when {
            !loaded && o.sessions.isEmpty() -> PlaceholderRows(5, stringResource(R.string.reaching_computers))
            // Computers known but not reached now: say so, not that there are none.
            none && down.isEmpty() && computers.any { it.link == Mesh.LINK_LINKING } -> PlaceholderRows(5, stringResource(R.string.reaching_computers))
            none && down.isNotEmpty() -> Message(
                stringResource(R.string.unreachable, down.joinToString(", ") { it.name }), stringResource(R.string.offline_body),
                stringResource(R.string.reconnect), { scope.launch { down.forEach { runCatching { mesh.relink(it.id) } } } },
                icon = MakoIcons.Cloud, secondary = stringResource(R.string.computers), onSecondary = onComputers,
            )
            none && peers.isNotEmpty() -> Message(
                stringResource(R.string.unreachable_any), stringResource(R.string.offline_body), stringResource(R.string.computers), onComputers,
                icon = MakoIcons.Cloud,
            )
            else -> ConnectFirst(onScan = actions.scan, onFind = onComputers)
        }
    } }
}

/** What stands in a tab's place of its list, clear of the header over it. */
@Composable
private fun UnderHeader(content: @Composable () -> Unit) = Box(Modifier.fillMaxSize().padding(top = underHeader(), bottom = MakoSpace.UnderBar)) { content() }

/** A tab that is asked for again by pulling it down. */
@Composable
private fun Refreshed(mesh: Mesh, content: @Composable () -> Unit) {
    val scope = rememberCoroutineScope()
    val pull = rememberPullToRefreshState()
    var refreshing by remember { mutableStateOf(false) }
    PullToRefreshBox(
        isRefreshing = refreshing, state = pull, modifier = Modifier.fillMaxSize(),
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
        indicator = {
            PullToRefreshDefaults.Indicator(
                pull, refreshing, Modifier.align(Alignment.TopCenter).padding(top = underHeader()),
                containerColor = MaterialTheme.colorScheme.surfaceContainer, color = MaterialTheme.colorScheme.onSurface,
            )
        },
    ) { content() }
}
