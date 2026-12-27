package dev.ironpark.mako.ui

import android.Manifest
import android.content.pm.PackageManager
import android.os.Build
import androidx.activity.BackEventCompat
import androidx.activity.compose.BackHandler
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.activity.compose.LocalActivity
import androidx.activity.compose.PredictiveBackHandler
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.animateColorAsState
import androidx.compose.animation.animateContentSize
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.filled.ArrowForward
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.outlined.Analytics
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.Dashboard
import androidx.compose.material.icons.outlined.Devices
import androidx.compose.material.icons.outlined.GridView
import androidx.compose.material.icons.outlined.Inbox
import androidx.compose.material.icons.outlined.LaptopMac
import androidx.compose.material.icons.outlined.NotificationsNone
import androidx.compose.material.icons.outlined.PushPin
import androidx.compose.material.icons.outlined.QrCodeScanner
import androidx.compose.material.icons.outlined.Search
import androidx.compose.material.icons.outlined.Wifi
import androidx.compose.material.icons.outlined.Schedule
import androidx.compose.material.icons.outlined.Settings
import androidx.compose.material.icons.outlined.Smartphone
import androidx.compose.material3.OutlinedTextField
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.material3.Button
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.ExtendedFloatingActionButton
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.material3.TopAppBarState
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.material3.rememberTopAppBarState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.MutableState
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.derivedStateOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableLongStateOf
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
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.draw.shadow
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.nestedscroll.nestedScroll
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import androidx.core.content.edit
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.MeshService
import dev.ironpark.mako.R
import dev.ironpark.mako.sessionOffline
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.LOOK_COLORS
import dev.ironpark.mako.workspace.Look
import dev.ironpark.mako.workspace.WorkspaceView
import dev.ironpark.mako.workspace.view
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

/** What home shows of the projects: all, those with a session waiting for you, or one at work. */
internal enum class Filter { All, NeedsYou, Working }

/**
 * Whether this session has unread attention from its daemon.
 * Older nodes leave [SessionInfo.getAttentionSeq] at 0, so this safely returns false for them.
 */
internal fun SessionInfo.isUnread(): Boolean = attentionSeq > 0L && attentionSeq > seenSeq

@OptIn(ExperimentalMaterial3Api::class)
internal class HomeState(
    val list: LazyListState,
    val bar: TopAppBarState,
    val filter: MutableState<Filter>,
    /** The space of the workspace shown, by ID; "" for every project's. */
    val space: MutableState<String>,
)

/** Home's state; source gives a preview of home, behind a session, the same filter and scroll without sharing a layout. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun rememberHomeState(source: HomeState? = null): HomeState {
    val list = rememberLazyListState(source?.list?.firstVisibleItemIndex ?: 0, source?.list?.firstVisibleItemScrollOffset ?: 0)
    val bar = rememberTopAppBarState(
        initialHeightOffsetLimit = source?.bar?.heightOffsetLimit ?: -Float.MAX_VALUE,
        initialHeightOffset = source?.bar?.heightOffset ?: 0f,
        initialContentOffset = source?.bar?.contentOffset ?: 0f,
    )
    val filter = rememberSaveable { mutableStateOf(source?.filter?.value ?: Filter.All) }
    // The space shown is kept, as the desktop's window keeps it, by its ID.
    val prefs = LocalContext.current.getSharedPreferences("home", android.content.Context.MODE_PRIVATE)
    val space = remember { mutableStateOf(source?.space?.value ?: prefs.getString("space", null).orEmpty()) }
    LaunchedEffect(space.value) { prefs.edit { putString("space", space.value) } }
    return remember(list, bar, filter, space) { HomeState(list, bar, filter, space) }
}

/**
 * HomeScreen is the projects on the computers: first what waits for you,
 * answerable here, then what is pinned, then every project of the space
 * shown, each saying how its sessions stand. A project opens as a
 * workspace of tabs, its sessions (onProject, with the tab to open on, or
 * null for the project's own choice).
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun HomeScreen(
    mesh: Mesh,
    onProject: (ProjectItem, String?) -> Unit,
    onMesh: () -> Unit,
    onNew: (ProjectItem?) -> Unit,
    onSettings: () -> Unit,
    onScan: () -> Unit = onMesh,
    onPanels: ((String) -> Unit)? = null,
    onUsage: ((String) -> Unit)? = null,
    onRoutines: ((String) -> Unit)? = null,
    last: SessionInfo? = null, onLast: () -> Unit = {},
    askNotifications: Boolean = false,
    state: HomeState = rememberHomeState(),
) {
    val running by mesh.state.collectAsState()
    val sessions by mesh.sessions.collectAsState()
    val nodes by mesh.nodes.collectAsState()
    val loaded by mesh.loaded.collectAsState()
    val workspace by mesh.workspace.collectAsState()
    val peers by mesh.peers.collectAsState()
    val linked = nodes.filter { it.trustsUs }
    val computers = remember(nodes, sessions, peers) { homeComputers(nodes, sessions, peers) }
    val down = computers.filter { it.sessionOffline() }
    var refreshing by remember { mutableStateOf(false) }
    val scope = rememberCoroutineScope()
    val bar = TopAppBarDefaults.enterAlwaysScrollBehavior(state.bar)
    val view = remember(workspace.state) { workspace.state.view() }
    val spaceAt = if (view.held) view.spaceIndex(state.space.value) else 0
    val panelsNode = remember(view, nodes) { mesh.panelsNode() }
    // The computer's panels by their titles, asked for now and then: home names them, the panels' page follows them.
    val homePanels = rememberPanelSources(mesh, panelsNode.takeIf { onPanels != null }, view.spaceId(spaceAt), poll = HOME_PANELS_POLL)
    val tools = homeTools(mesh, nodes, panelsNode, homePanels, onPanels, onUsage, onRoutines)
    var toolsOpen by remember { mutableStateOf(false) }

    var searching by rememberSaveable { mutableStateOf(false) }
    if (searching) {
        val projects = remember(view, sessions, nodes, spaceAt) {
            projectIndex(view, sessions, mesh::nodeName).mapNotNull { it.inSpace(spaceAt) }
        }
        HomeSearch(
            mesh = mesh,
            nodes = nodes,
            projects = projects,
            panelsNode = panelsNode,
            onClose = { searching = false },
            onProject = { project, tab ->
                searching = false
                onProject(project, tab)
            },
            onNew = {
                searching = false
                onNew(null)
            },
            onMesh = {
                searching = false
                onMesh()
            },
            onSettings = {
                searching = false
                onSettings()
            },
            onPanels = onPanels?.let { cb ->
                { nodeId ->
                    searching = false
                    cb(nodeId)
                }
            },
            onUsage = onUsage?.let { cb ->
                { nodeId ->
                    searching = false
                    cb(nodeId)
                }
            },
            onRoutines = onRoutines?.let { cb ->
                { nodeId ->
                    searching = false
                    cb(nodeId)
                }
            },
        )
        return
    }

    // How far a swipe from the right edge has pulled the last session in.
    var pull by remember { mutableFloatStateOf(0f) }
    val haptic = LocalHapticFeedback.current
    val openLast by rememberUpdatedState(onLast)
    val activity = LocalActivity.current
    fun pulled(p: Float) {
        if (last == null) return
        if (p >= 1f && pull < 1f) haptic.performHapticFeedback(HapticFeedbackType.GestureThresholdActivate)
        pull = p
    }
    fun released(open: Boolean) {
        pull = 0f
        if (open && last != null) openLast()
    }
    // With gesture navigation the right edge's swipe is the system's back:
    // from that edge it brings the last session back, from the other it leaves.
    PredictiveBackHandler(enabled = last != null) { events ->
        var edge = BackEventCompat.EDGE_NONE
        try {
            events.collect { e ->
                edge = e.swipeEdge
                if (edge == BackEventCompat.EDGE_RIGHT) pulled(e.progress * 1.5f)
            }
            if (edge == BackEventCompat.EDGE_RIGHT) released(true) else activity?.moveTaskToBack(true)
        } finally {
            pull = 0f
        }
    }

    Scaffold(
        modifier = Modifier.nestedScroll(bar.nestedScrollConnection).edgeSwipes(::pulled, ::released),
        topBar = {
            TopAppBar(
                expandedHeight = 84.dp,
                title = {
                    Column {
                        if (linked.isNotEmpty()) LinkStatus(linked, sessions.size)
                        if (view.held && view.spaces.isNotEmpty()) SpaceSwitcher(view, spaceAt) { state.space.value = view.spaceId(it) }
                        else Text(stringResource(R.string.app_name), style = MaterialTheme.typography.headlineMedium, maxLines = 1)
                    }
                },
                actions = {
                    if (sessions.isNotEmpty() || view.projects.isNotEmpty()) {
                        CircleIconButton(Icons.Outlined.Search, stringResource(R.string.search_home), { searching = true })
                    }
                    if (tools.isNotEmpty()) CircleIconButton(Icons.Outlined.GridView, stringResource(R.string.tools), { toolsOpen = true })
                    CircleIconButton(
                        Icons.Outlined.Devices, stringResource(R.string.computers), onMesh,
                        marked = linked.isEmpty() || linked.any { it.linkDown() },
                    )
                    CircleIconButton(Icons.Outlined.Settings, stringResource(R.string.settings), onSettings)
                    Spacer(Modifier.width(8.dp))
                },
                scrollBehavior = bar,
                colors = TopAppBarDefaults.topAppBarColors(scrolledContainerColor = MaterialTheme.colorScheme.surface),
            )
        },
        floatingActionButton = {
            // With nothing listed, the empty list's own button starts one.
            if (linked.isNotEmpty() && (sessions.isNotEmpty() || view.projects.isNotEmpty())) {
                // Out at the top of the list, an icon alone once it scrolls.
                val hasHeader = sessions.isNotEmpty() || down.isNotEmpty()
                val firstContentIndex = if (hasHeader) 0 else 2
                val top by remember(firstContentIndex) {
                    derivedStateOf { state.list.firstVisibleItemIndex <= firstContentIndex }
                }
                ExtendedFloatingActionButton(
                    onClick = { onNew(null) }, expanded = top,
                    shape = CircleShape,
                    icon = { Icon(Icons.Filled.Add, null) },
                    text = { Text(stringResource(R.string.new_session), fontWeight = FontWeight.SemiBold) },
                    containerColor = MaterialTheme.colorScheme.primary,
                    contentColor = MaterialTheme.colorScheme.onPrimary,
                )
            }
        },
    ) { pad ->
        Box(Modifier.fillMaxSize().padding(pad)) {
            when (val s = running) {
                Mesh.State.Starting -> Loading(stringResource(R.string.starting_node))
                is Mesh.State.Failed -> Message(
                    stringResource(R.string.node_failed), s.message,
                    stringResource(R.string.retry), mesh::start, icon = Icons.Outlined.CloudOff,
                )
                Mesh.State.Stopped -> Disconnected()
                Mesh.State.Running -> when {
                    !loaded && sessions.isEmpty() -> PlaceholderRows(5, stringResource(R.string.reaching_computers))
                    // Computers known but not reached now: say so, not that there are none.
                    linked.isEmpty() && sessions.isEmpty() && down.isEmpty() && computers.any { it.link == Mesh.LINK_LINKING } ->
                        PlaceholderRows(5, stringResource(R.string.reaching_computers))
                    linked.isEmpty() && sessions.isEmpty() && (down.isNotEmpty() || peers.isNotEmpty()) -> {
                        if (down.isEmpty()) Message(
                            stringResource(R.string.unreachable_any), stringResource(R.string.offline_body),
                            stringResource(R.string.computers), onMesh, icon = Icons.Outlined.CloudOff,
                        ) else Message(
                            stringResource(R.string.unreachable, down.joinToString(", ") { it.name }),
                            stringResource(R.string.offline_body),
                            stringResource(R.string.reconnect), { scope.launch { down.forEach { runCatching { mesh.relink(it.id) } } } },
                            icon = Icons.Outlined.CloudOff,
                            secondary = stringResource(R.string.computers), onSecondary = onMesh,
                        )
                    }
                    linked.isEmpty() && sessions.isEmpty() -> ConnectFirst(onScan = onScan, onFind = onMesh)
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
                    ) {
                        ProjectList(mesh, nodes, down, sessions, view, spaceAt, state, onProject, onNew.takeIf { linked.isNotEmpty() },
                            last = last, onLast = onLast, askNotifications = askNotifications && linked.isNotEmpty(),
                            workspaceEditable = workspace.editable)
                    }
                }
            }
            if (last != null) LastSessionPeek(last, nodes, pull, Modifier.align(Alignment.CenterEnd))
        }
    }
    if (toolsOpen && tools.isNotEmpty()) {
        val owner = panelsNode ?: linked.firstOrNull()?.id
        ToolsSheet(
            if (owner != null) stringResource(R.string.tools_of, mesh.nodeName(owner)) else stringResource(R.string.tools),
            tools, onDismiss = { toolsOpen = false },
        )
    }
}

/** Disconnected says the user stopped this device's node, and connects it again; onBack leaves a screen that needs it. */
@Composable
internal fun Disconnected(onBack: (() -> Unit)? = null) {
    val context = LocalContext.current
    Message(
        stringResource(R.string.disconnected), stringResource(R.string.disconnected_body),
        stringResource(R.string.connect), { MeshService.start(context) }, icon = Icons.Outlined.CloudOff,
        secondary = if (onBack != null) stringResource(R.string.back) else null, onSecondary = { onBack?.invoke() },
    )
}

/** One of a computer's tools home opens from its header: its panels, the accounts' usage, its routines. */
private class HomeTool(val icon: ImageVector, val title: String, val note: String, val open: () -> Unit)

/** The tools the computers offer, each only where a computer has it. */
@Composable
private fun homeTools(
    mesh: Mesh, nodes: List<Node>, panelsNode: String?, panels: PanelSources,
    onPanels: ((String) -> Unit)?, onUsage: ((String) -> Unit)?, onRoutines: ((String) -> Unit)?,
): List<HomeTool> {
    val panelTitles = panels.listed?.let { panels.panels.filter { it.kind != KIND_MISSING }.map { it.title } }
    // A computer that lists its panels and has none offers none; an older one is offered, as it cannot say.
    val anyPanels = panelTitles == null || panels.panels.isNotEmpty()
    val usageNode = nodes.firstOrNull { it.id == panelsNode && it.trustsUs && it.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND }?.id
        ?: nodes.firstOrNull { it.trustsUs && it.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND }?.id
    val routinesNode = nodes.firstOrNull { it.id == panelsNode && it.trustsUs && it.revision >= Mesh.REVISION_ROUTINES }?.id
        ?: nodes.firstOrNull { it.trustsUs && it.revision >= Mesh.REVISION_ROUTINES }?.id
    val out = mutableListOf<HomeTool>()
    if (onPanels != null && panelsNode != null && mesh.showsBlocks(panelsNode) && anyPanels) out += HomeTool(
        Icons.Outlined.Dashboard, stringResource(R.string.panels),
        panelTitles?.takeIf { it.isNotEmpty() }?.joinToString(" · ") ?: stringResource(R.string.panels_note),
    ) { onPanels(panelsNode) }
    if (onUsage != null && usageNode != null) out += HomeTool(
        Icons.Outlined.Analytics, stringResource(R.string.account_usage), stringResource(R.string.account_usage_summary),
    ) { onUsage(usageNode) }
    if (onRoutines != null && routinesNode != null) out += HomeTool(
        Icons.Outlined.Schedule, stringResource(R.string.routines), stringResource(R.string.routines_summary),
    ) { onRoutines(routinesNode) }
    return out
}

/** ToolsSheet is the computer's tools, from home's header: each a row that opens it. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ToolsSheet(title: String, tools: List<HomeTool>, onDismiss: () -> Unit) {
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)) {
        Column(Modifier.fillMaxWidth().padding(start = 12.dp, end = 12.dp, bottom = 20.dp)) {
            Text(
                title, style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis,
                modifier = Modifier.padding(start = 8.dp, end = 8.dp, bottom = 6.dp).semantics { heading() },
            )
            for (t in tools) Row(
                Modifier.fillMaxWidth().clip(RoundedCornerShape(16.dp)).clickable(role = Role.Button) { onDismiss(); t.open() }
                    .heightIn(min = 68.dp).padding(horizontal = 8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Box(
                    Modifier.size(44.dp).clip(RoundedCornerShape(14.dp)).background(MaterialTheme.colorScheme.surfaceContainerHigh),
                    contentAlignment = Alignment.Center,
                ) { Icon(t.icon, null, Modifier.size(22.dp)) }
                Spacer(Modifier.width(14.dp))
                Column(Modifier.weight(1f)) {
                    Text(t.title, style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    Text(
                        t.note, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                    )
                }
                Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = MaterialTheme.colorScheme.outline)
            }
        }
    }
}

/** LinkStatus says, over home's title, which computers this device is linked to and how many sessions they have. */
@Composable
private fun LinkStatus(linked: List<Node>, sessions: Int) {
    val down = linked.any { it.linkDown() }
    val who = if (linked.size == 1) linked[0].name else pluralStringResource(R.plurals.computers_count, linked.size, linked.size)
    Row(verticalAlignment = Alignment.CenterVertically) {
        Dot(if (down) StatusColors.Waiting else StatusColors.Done, size = 7.dp)
        Spacer(Modifier.width(6.dp))
        Text(
            dotted(
                stringResource(if (down) R.string.home_link_down else R.string.home_linked, who),
                pluralStringResource(R.plurals.sessions_count, sessions, sessions),
            ),
            style = MaterialTheme.typography.labelMedium.tabular(),
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = 1, overflow = TextOverflow.Ellipsis,
        )
    }
}

/**
 * ConnectFirst is home before any computer lets this device in: where on
 * the computer its pairing code is, and the two ways to it, the code first.
 */
@Composable
private fun ConnectFirst(onScan: () -> Unit, onFind: () -> Unit) {
    BoxWithConstraints(Modifier.fillMaxSize()) {
        Column(
            Modifier.verticalScroll(rememberScrollState()).heightIn(min = maxHeight).fillMaxWidth()
                .padding(start = 24.dp, end = 24.dp, top = 8.dp, bottom = 24.dp),
            verticalArrangement = Arrangement.SpaceBetween,
        ) {
            Spacer(Modifier.height(1.dp))
            Column(horizontalAlignment = Alignment.CenterHorizontally, modifier = Modifier.fillMaxWidth()) {
                Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                    Box(
                        Modifier.size(76.dp).background(MakoColors.hero, MakoShapes.Hero),
                        contentAlignment = Alignment.Center,
                    ) { Icon(Icons.Outlined.LaptopMac, null, Modifier.size(40.dp), tint = MakoColors.onHero) }
                    repeat(3) { Dot(MaterialTheme.colorScheme.outline, size = 4.dp) }
                    Surface(shape = MakoShapes.Card, color = MaterialTheme.colorScheme.surfaceContainerLow, border = MakoColors.cardBorderStroke) {
                        Box(Modifier.size(64.dp), contentAlignment = Alignment.Center) {
                            Icon(Icons.Outlined.Smartphone, null, Modifier.size(32.dp))
                        }
                    }
                }
                Spacer(Modifier.height(24.dp))
                Text(
                    stringResource(R.string.connect_title), style = MaterialTheme.typography.headlineMedium,
                    modifier = Modifier.semantics { heading() },
                )
                Spacer(Modifier.height(24.dp))
                Surface(shape = MakoShapes.Card, color = MaterialTheme.colorScheme.surfaceContainerLow, border = MakoColors.cardBorderStroke) {
                    Column(Modifier.padding(18.dp), verticalArrangement = Arrangement.spacedBy(16.dp)) {
                        ConnectionStep(1, R.string.connect_computer, R.string.connect_open)
                        HorizontalDivider(Modifier.padding(start = 40.dp), color = MakoColors.subtleDivider)
                        ConnectionStep(2, R.string.connect_phone, R.string.connect_scan)
                    }
                }
            }
            Column(Modifier.padding(top = 32.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = onScan, shape = CircleShape, modifier = Modifier.fillMaxWidth().heightIn(min = 56.dp)) {
                    Icon(Icons.Outlined.QrCodeScanner, null, Modifier.size(20.dp))
                    Spacer(Modifier.width(10.dp))
                    Text(stringResource(R.string.scan_qr), style = MaterialTheme.typography.titleMedium)
                }
                OutlinedButton(
                    onClick = onFind, shape = CircleShape, border = MakoColors.cardBorderStroke,
                    colors = androidx.compose.material3.ButtonDefaults.outlinedButtonColors(
                        containerColor = MaterialTheme.colorScheme.surfaceContainerLow,
                        contentColor = MaterialTheme.colorScheme.onSurface,
                    ),
                    modifier = Modifier.fillMaxWidth().heightIn(min = 56.dp),
                ) {
                    Icon(Icons.Outlined.Wifi, null, Modifier.size(20.dp))
                    Spacer(Modifier.width(10.dp))
                    Text(stringResource(R.string.connect_find), style = MaterialTheme.typography.titleMedium)
                }
            }
        }
    }
}

@Composable
private fun ConnectionStep(number: Int, title: Int, detail: Int) {
    Row(Modifier.fillMaxWidth().semantics(mergeDescendants = true) {}, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        Box(Modifier.size(28.dp).background(MaterialTheme.colorScheme.surfaceContainerHigh, CircleShape), contentAlignment = Alignment.Center) {
            Text(number.toString(), style = MaterialTheme.typography.labelLarge)
        }
        Column {
            Text(stringResource(title), style = MaterialTheme.typography.titleMedium)
            Text(stringResource(detail), Modifier.padding(top = 4.dp), style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

@Composable
private fun ProjectList(
    mesh: Mesh,
    nodes: List<Node>,
    down: List<Node>,
    sessions: List<SessionInfo>,
    view: WorkspaceView,
    spaceAt: Int,
    state: HomeState,
    onProject: (ProjectItem, String?) -> Unit,
    onNew: ((ProjectItem?) -> Unit)?,
    last: SessionInfo?,
    onLast: () -> Unit,
    askNotifications: Boolean,
    workspaceEditable: Boolean,
) {
    // Times shown as "ago" move on with the clock.
    var now by remember { mutableLongStateOf(System.currentTimeMillis()) }
    LaunchedEffect(Unit) {
        while (true) {
            delay(30_000)
            now = System.currentTimeMillis()
        }
    }
    var filter by state.filter
    val items = remember(view, sessions, nodes) { projectIndex(view, sessions, mesh::nodeName) }
    val inSpace = remember(items, spaceAt, view.pinnedProjects) { homeProjects(items, spaceAt, view.pinnedProjects) }
    // The tray keeps its order while it shows, so a row does not move under a finger: what comes in
    // goes on top, what is answered leaves; it sorts afresh when home is opened again.
    var trayOrder by remember { mutableStateOf(emptyList<String>()) }
    val tray = remember(sessions, trayOrder) { keptOrder(trayOrder, needingYou(sessions)) { it.id } }
    LaunchedEffect(tray.map { it.id }) { trayOrder = tray.map { it.id } }
    val working = remember(inSpace) { workingSessions(inSpace) }
    val shown = if (filter == Filter.All) inSpace else emptyList()
    val pinnedSessions = remember(view, sessions) {
        view.pinnedSessions.mapNotNull { id -> sessions.firstOrNull { it.id == id } }
    }
    val manyNodes = nodes.count { it.trustsUs } > 1 || sessions.map { it.nodeId }.distinct().size > 1
    val prefs = LocalContext.current.getSharedPreferences("home", android.content.Context.MODE_PRIVATE)
    var trayOpen by remember { mutableStateOf(!prefs.getBoolean("trayFolded", false)) }
    var trayAll by rememberSaveable { mutableStateOf(false) }
    val act = actor()
    // Asked once, after a computer is linked, with what the notifications are for.
    val context = LocalContext.current
    var notifyAsked by remember { mutableStateOf(prefs.getBoolean("notifyAsked", false)) }
    val wantsNotify = askNotifications && !notifyAsked && Build.VERSION.SDK_INT >= 33 &&
        ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
    // The session left last leads home, unless the tray has it already.
    val resume = last?.takeIf { filter == Filter.All && !it.needsYou() }
    val cardBorder = MakoColors.cardBorder
    val subtleDivider = MakoColors.subtleDivider
    // Cache last non-empty lists so AnimatedVisibility exit transitions stay populated while shrinking out.
    var lastDown by remember { mutableStateOf(down) }
    if (down.isNotEmpty()) lastDown = down
    var lastTray by remember { mutableStateOf(tray) }
    if (tray.isNotEmpty()) lastTray = tray

    LazyColumn(state = state.list, contentPadding = PaddingValues(bottom = 112.dp), modifier = Modifier.fillMaxSize()) {
        item(key = "header") {
            Column(Modifier.fillMaxWidth()) {
                AnimatedVisibility(
                    visible = down.isNotEmpty(),
                    enter = MakoMotion.cardEnter,
                    exit = MakoMotion.cardExit,
                ) {
                    val shownDown = if (down.isNotEmpty()) down else lastDown
                    if (shownDown.isNotEmpty()) {
                        LinkBanner(shownDown) { node -> act { mesh.relink(node) } }
                    }
                }
                if (sessions.isNotEmpty()) FilterTabs(
                    filter, needs = tray.size, working = working.size, onPick = { filter = it },
                    modifier = Modifier.padding(start = 16.dp, end = 16.dp, top = 6.dp, bottom = 2.dp),
                )
                AnimatedVisibility(visible = wantsNotify, enter = MakoMotion.cardEnter, exit = MakoMotion.cardExit) {
                    NotifyCard(
                        onDone = {
                            notifyAsked = true
                            prefs.edit { putBoolean("notifyAsked", true) }
                        },
                        modifier = Modifier.padding(top = 12.dp),
                    )
                }
                if (resume != null) ContinueCard(
                    mesh, resume, items.projectOf(resume.id), now, onLast,
                    Modifier.padding(top = 14.dp),
                )
            }
        }
        // What waits for you, from every space, answerable here.
        item(key = "tray-section") {
            val showTray = filter != Filter.Working && tray.isNotEmpty()
            AnimatedVisibility(
                visible = showTray,
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                val visibleTray = if (tray.isNotEmpty()) tray else lastTray
                if (visibleTray.isNotEmpty()) {
                    Column(Modifier.fillMaxWidth()) {
                        if (filter == Filter.NeedsYou) {
                            Label(stringResource(R.string.needs_you), count = visibleTray.size.toString())
                        } else FoldHeading(
                            stringResource(R.string.needs_you),
                            visibleTray.size,
                            trayOpen,
                            color = StatusColors.Approval,
                            pulsing = true,
                        ) {
                            trayOpen = !trayOpen
                            prefs.edit { putBoolean("trayFolded", !trayOpen) }
                        }
                        AnimatedVisibility(
                            visible = trayOpen || filter == Filter.NeedsYou,
                            enter = MakoMotion.cardEnter,
                            exit = MakoMotion.cardExit,
                        ) {
                            val cap = if (trayAll || filter == Filter.NeedsYou) visibleTray.size else TRAY_CAP
                            val list = visibleTray.take(cap)
                            Column(Modifier.fillMaxWidth()) {
                                Surface(
                                    shape = MakoShapes.Card,
                                    color = MaterialTheme.colorScheme.surfaceContainerLow,
                                    border = MakoColors.cardBorderStroke,
                                    modifier = Modifier
                                        .padding(horizontal = 16.dp)
                                        .fillMaxWidth()
                                        .animateContentSize(animationSpec = MakoMotion.GentleIntSizeSpring),
                                ) {
                                    Column {
                                        list.forEachIndexed { i, s ->
                                            key(s.id) {
                                                val p = items.projectOf(s.id)
                                                val parent = remember(sessions, s.id) { SessionFamilyIndex(sessions).parent(s) }
                                                if (i > 0) HorizontalDivider(Modifier.padding(start = 62.dp), color = subtleDivider)
                                                AttentionRow(mesh, nodes, s, p, parent, now, onOpen = { if (p != null) onProject(p, s.id) })
                                            }
                                        }
                                    }
                                }
                                if (visibleTray.size > cap) {
                                    TextButton(
                                        onClick = { trayAll = true },
                                        modifier = Modifier.padding(start = 12.dp, top = 2.dp),
                                    ) {
                                        Text(stringResource(R.string.show_all_n, visibleTray.size))
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
        val sessionRows = when (filter) {
            Filter.All -> pinnedSessions
            Filter.Working -> working
            Filter.NeedsYou -> emptyList()
        }
        if (sessionRows.isNotEmpty()) {
            item(key = "sessions:$filter") {
                Label(
                    if (filter == Filter.Working) pluralStringResource(R.plurals.n_sessions_working, working.size, working.size)
                    else stringResource(R.string.pinned_sessions),
                    Modifier.animateItem(
                        fadeInSpec = MakoMotion.standardTween(),
                        placementSpec = MakoMotion.SnappyIntOffsetSpring,
                        fadeOutSpec = MakoMotion.fastTween(),
                    ),
                )
            }
            itemsIndexed(sessionRows, key = { _, s -> "session:$filter:${s.id}" }) { i, s ->
                val p = items.projectOf(s.id)
                val shape = groupShape(i, sessionRows.size)
                Column(
                    Modifier
                        .animateItem(
                            fadeInSpec = MakoMotion.standardTween(),
                            placementSpec = MakoMotion.SnappyIntOffsetSpring,
                            fadeOutSpec = MakoMotion.fastTween(),
                        )
                        .padding(horizontal = 16.dp)
                        .clip(shape)
                        .background(MaterialTheme.colorScheme.surfaceContainerLow)
                        .groupedCardBorder(i, sessionRows.size, cardBorder),
                ) {
                    if (i > 0) HorizontalDivider(Modifier.padding(start = 66.dp), color = subtleDivider)
                    HomeSessionRow(mesh, nodes, s, p, now,
                        onClick = { if (p != null) onProject(p, s.id) },
                        onUnpin = { act { mesh.pinSession(s, false) } }.takeIf { filter == Filter.All && workspaceEditable })
                }
            }
        }
        val (pinned, rest) = shown.partition { it.pinned }
        val pinnedLabel = if (pinnedSessions.isNotEmpty()) R.string.pinned_projects else R.string.pinned
        for ((label, list) in listOf(pinnedLabel to pinned, R.string.projects to rest)) {
            if (list.isEmpty()) continue
            item(key = "h:$label") {
                Label(
                    stringResource(label),
                    Modifier.animateItem(
                        fadeInSpec = MakoMotion.standardTween(),
                        placementSpec = MakoMotion.SnappyIntOffsetSpring,
                        fadeOutSpec = MakoMotion.fastTween(),
                    ),
                    count = list.size.takeIf { it > 1 }?.toString(),
                )
            }
            itemsIndexed(list, key = { _, p -> "p:" + p.key }) { i, p ->
                val shape = groupShape(i, list.size)
                Column(
                    Modifier
                        .animateItem(
                            fadeInSpec = MakoMotion.standardTween(),
                            placementSpec = MakoMotion.SnappyIntOffsetSpring,
                            fadeOutSpec = MakoMotion.fastTween(),
                        )
                        .padding(horizontal = 16.dp)
                        .clip(shape)
                        .background(MaterialTheme.colorScheme.surfaceContainerLow)
                        .groupedCardBorder(i, list.size, cardBorder),
                ) {
                    if (i > 0) HorizontalDivider(Modifier.padding(start = 66.dp), color = subtleDivider)
                    ProjectRow(
                        mesh, p, now, manyNodes,
                        onClick = { onProject(p, null) },
                        onPin = if (workspaceEditable && p.scope != null) ({
                            act {
                                if (p.pinned) p.pins.forEach { mesh.pinScope(it, false) } else mesh.pinScope(p.scope, true)
                            }
                        }) else null,
                        onNew = onNew?.let { { it(p) } },
                    )
                }
            }
        }
        // Under the filter for what waits for you, the tray is the list: empty only when it is.
        if (shown.isEmpty() && sessionRows.isEmpty() && (filter == Filter.Working || tray.isEmpty())) item(key = "empty") {
            val all = filter == Filter.All
            EmptyState(
                stringResource(
                    when (filter) {
                        Filter.All -> R.string.no_sessions
                        Filter.NeedsYou -> R.string.nothing_needs_you
                        Filter.Working -> R.string.nothing_working
                    },
                ),
                when (filter) {
                    Filter.All -> stringResource(R.string.no_sessions_body)
                    Filter.NeedsYou -> stringResource(R.string.nothing_needs_you_body)
                    Filter.Working -> ""
                },
                action = if (all && onNew != null) stringResource(R.string.new_session) else null,
                onAction = { onNew?.invoke(null) },
                icon = if (filter == Filter.NeedsYou) Icons.Filled.Check else Icons.Outlined.Inbox,
                modifier = Modifier
                    .animateItem(
                        fadeInSpec = MakoMotion.standardTween(),
                        placementSpec = MakoMotion.SnappyIntOffsetSpring,
                        fadeOutSpec = MakoMotion.fastTween(),
                    )
                    .fillMaxWidth()
                    .padding(horizontal = 32.dp, vertical = 56.dp),
            )
        }
    }
}

/**
 * FilterTabs is what home shows of the projects, as three segments of one
 * control: all, those with a session waiting for you, those at work, the
 * last two counting theirs.
 */
@Composable
private fun FilterTabs(filter: Filter, needs: Int, working: Int, onPick: (Filter) -> Unit, modifier: Modifier = Modifier) {
    val colors = MaterialTheme.colorScheme
    val dark = LocalMakoDark.current
    val thumb = if (dark) colors.surfaceContainerHighest else colors.surfaceContainerLow
    Row(
        modifier.fillMaxWidth().clip(RoundedCornerShape(15.dp))
            .background(if (dark) colors.surfaceContainerLow else colors.surfaceContainerHighest)
            .padding(3.dp).selectableGroup(),
        horizontalArrangement = Arrangement.spacedBy(3.dp),
    ) {
        for (f in Filter.entries) {
            val selected = filter == f
            val label = stringResource(
                when (f) {
                    Filter.All -> R.string.filter_all
                    Filter.NeedsYou -> R.string.filter_needs_you
                    Filter.Working -> R.string.filter_working
                },
            )
            val count = when (f) {
                Filter.All -> 0
                Filter.NeedsYou -> needs
                Filter.Working -> working
            }
            val fill by animateColorAsState(if (selected) thumb else thumb.copy(alpha = 0f), MakoMotion.fastTween(), label = "segment")
            val shape = RoundedCornerShape(12.dp)
            Row(
                Modifier.weight(1f).heightIn(min = 44.dp)
                    .then(if (selected && !dark) Modifier.shadow(1.5.dp, shape) else Modifier)
                    .clip(shape).background(fill)
                    .selectable(selected = selected, role = Role.Tab, onClick = { onPick(f) })
                    .padding(horizontal = 6.dp),
                horizontalArrangement = Arrangement.Center, verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    label, style = MaterialTheme.typography.labelLarge, maxLines = 1, overflow = TextOverflow.Ellipsis,
                    fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Medium,
                    color = if (selected) colors.onSurface else colors.onSurfaceVariant,
                    modifier = Modifier.weight(1f, fill = false),
                )
                if (count > 0) {
                    Spacer(Modifier.width(6.dp))
                    TintBadge(count, if (f == Filter.NeedsYou) StatusColors.Approval else StatusColors.Working)
                }
            }
        }
    }
}

/** A count in its status's colour on a tint of it, quieter than [CountBadge]. */
@Composable
private fun TintBadge(count: Int, color: Color) {
    Box(
        Modifier.heightIn(min = 18.dp).clip(CircleShape).background(color.copy(alpha = 0.16f)).padding(horizontal = 5.5.dp),
        contentAlignment = Alignment.Center,
    ) {
        Text(
            "$count", style = MaterialTheme.typography.labelSmall.tabular(), fontWeight = FontWeight.SemiBold,
            color = MakoColors.statusInk(color),
        )
    }
}

/**
 * ContinueCard is the session left last, leading home: how it stands, its
 * name and project, and the last it said, to go on with it in one tap.
 */
@Composable
private fun ContinueCard(mesh: Mesh, s: SessionInfo, project: ProjectItem?, now: Long, onClick: () -> Unit, modifier: Modifier = Modifier) {
    val preview = rememberPreview(mesh, s)
    val interaction = remember { MutableInteractionSource() }
    Surface(
        onClick = onClick,
        interactionSource = interaction,
        shape = MakoShapes.Hero,
        color = MakoColors.hero,
        contentColor = MakoColors.onHero,
        shadowElevation = 6.dp,
        modifier = modifier.padding(horizontal = 16.dp).fillMaxWidth().pressScale(interaction, pressedScale = 0.985f),
    ) {
        Column(Modifier.padding(start = 18.dp, end = 16.dp, top = 16.dp, bottom = 16.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                StatusChip(s.statusText(), s.statusColor(), live = s.hasActivePulse(), onDark = true)
                Spacer(Modifier.weight(1f))
                Text(stringResource(R.string.continue_session), style = MaterialTheme.typography.labelMedium, color = MakoColors.onHeroMuted)
            }
            Spacer(Modifier.height(12.dp))
            Text(
                s.label(), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.SemiBold,
                maxLines = 1, overflow = TextOverflow.Ellipsis,
            )
            now // the time below follows the clock
            Text(
                dotted(project?.label, s.agent.takeUnless { s.label().equals(it, true) }, ago(s.lastActive())),
                style = MaterialTheme.typography.bodySmall.tabular(), color = MakoColors.onHeroMuted,
                maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 2.dp),
            )
            Spacer(Modifier.height(12.dp))
            HorizontalDivider(color = Color.White.copy(alpha = 0.10f))
            Spacer(Modifier.height(12.dp))
            Row(verticalAlignment = Alignment.Bottom) {
                Text(
                    preview.text, style = MaterialTheme.typography.bodyMedium, color = Color(0xFFD4D4D8),
                    fontFamily = if (preview.code) FontFamily.Monospace else null,
                    maxLines = 2, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f),
                )
                Spacer(Modifier.width(14.dp))
                Box(Modifier.size(36.dp).background(Color.White, CircleShape), contentAlignment = Alignment.Center) {
                    Icon(Icons.AutoMirrored.Filled.ArrowForward, null, Modifier.size(18.dp), tint = Color(0xFF18181B))
                }
            }
        }
    }
}

/**
 * NotifyCard asks, once a computer is linked, whether this device may say
 * when an agent waits for you: what the notifications are for, before
 * Android asks.
 */
@Composable
private fun NotifyCard(onDone: () -> Unit, modifier: Modifier = Modifier) {
    val ask = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { onDone() }
    Surface(
        shape = MakoShapes.Card,
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
        modifier = modifier.padding(horizontal = 16.dp).fillMaxWidth(),
    ) {
        Column(Modifier.padding(start = 16.dp, end = 12.dp, top = 14.dp, bottom = 8.dp)) {
            Row {
                Icon(Icons.Outlined.NotificationsNone, null, Modifier.padding(top = 1.dp).size(20.dp))
                Spacer(Modifier.width(12.dp))
                Column(Modifier.weight(1f)) {
                    Text(stringResource(R.string.notify_ask_title), style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
                    Text(
                        stringResource(R.string.notify_ask_body), style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 2.dp),
                    )
                }
            }
            Row(Modifier.fillMaxWidth().padding(top = 6.dp), horizontalArrangement = Arrangement.spacedBy(4.dp, Alignment.End)) {
                TextButton(onClick = onDone) { Text(stringResource(R.string.later)) }
                Button(
                    onClick = { if (Build.VERSION.SDK_INT >= 33) ask.launch(Manifest.permission.POST_NOTIFICATIONS) else onDone() },
                    shape = CircleShape, contentPadding = SmallButton,
                ) { Text(stringResource(R.string.enable_notifications)) }
            }
        }
    }
}

// A failed dial to a computer merely discovered on the network belongs on
// the Computers screen. Home reports saved peers and hosts of held sessions.
internal fun homeComputers(nodes: List<Node>, sessions: List<SessionInfo>, peers: List<String>): List<Node> {
    val saved = peers.mapTo(hashSetOf()) { it.substringBefore('@') }
    val hosts = sessions.mapTo(hashSetOf()) { it.nodeId }
    return nodes.filter {
        it.os != "android" && (it.trustsUs || it.peerId in saved || it.id in hosts)
    }
}

/** How often home asks the computer for its panels' titles: they change seldom, and home is on screen long. */
private const val HOME_PANELS_POLL = 20_000L

/** How many of the sessions waiting for you the tray shows before it offers the rest. */
private const val TRAY_CAP = 3

@Composable
private fun Label(text: String, modifier: Modifier = Modifier, count: String? = null) {
    Row(modifier.fillMaxWidth().padding(start = 22.dp, end = 22.dp, top = 22.dp, bottom = 8.dp), verticalAlignment = Alignment.CenterVertically) {
        SectionLabel(text, Modifier.weight(1f), color = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.78f))
        if (count != null) {
            Text(
                count,
                style = MaterialTheme.typography.labelMedium.tabular(),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

/** A heading that folds what is under it away when tapped, and says whether it has. */
@Composable
internal fun FoldHeading(
    text: String,
    count: Int,
    open: Boolean,
    modifier: Modifier = Modifier,
    color: Color? = null,
    pulsing: Boolean = false,
    onToggle: () -> Unit,
) {
    val state = stringResource(if (open) R.string.expanded else R.string.collapsed)
    val turn by animateFloatAsState(
        targetValue = if (open) 0f else -90f,
        animationSpec = MakoMotion.SnappySpring,
        label = "fold",
    )
    Row(
        modifier.fillMaxWidth().semantics { stateDescription = state }.clickable(role = Role.Button, onClick = onToggle)
            .padding(start = 22.dp, end = 16.dp, top = 18.dp, bottom = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        if (color != null) {
            PulsingStatusDot(color, active = pulsing, size = 8.dp)
            Spacer(Modifier.width(8.dp))
        }
        SectionLabel(text)
        // A heading that counts in its own words is given none.
        if (count > 0) {
            Spacer(Modifier.width(6.dp))
            Text(
                "$count",
                style = MaterialTheme.typography.labelLarge.tabular(),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Spacer(Modifier.weight(1f))
        Icon(Icons.Filled.KeyboardArrowDown, null, Modifier.size(20.dp).rotate(turn), tint = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

/**
 * ProjectRow is a project on home: its mark, its name, how its sessions
 * stand, and the one it would open on. A long press pins it, or starts a
 * session in it.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun ProjectRow(
    mesh: Mesh, p: ProjectItem, now: Long, manyNodes: Boolean,
    onClick: () -> Unit, onPin: (() -> Unit)?, onNew: (() -> Unit)?,
) {
    val sum = remember(p) { p.summary() }
    val unread = remember(p.sessions) { p.sessions.count { it.isUnread() } }
    var menu by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    val empty = sum.total == 0
    val interaction = remember { MutableInteractionSource() }
    val live = when {
        sum.needsYou > 0 -> StatusColors.Approval
        sum.working > 0 -> StatusColors.Working
        else -> null
    }
    Box {
        Row(
            Modifier
                .fillMaxWidth()
                .combinedClickable(
                    interactionSource = interaction,
                    indication = androidx.compose.material3.ripple(),
                    onClick = onClick,
                    onLongClick = if (onPin != null || onNew != null) ({
                        haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                        menu = true
                    }) else null,
                )
                .pressScale(interactionSource = interaction, pressedScale = 0.99f)
                .heightIn(min = 66.dp)
                .padding(start = 14.dp, end = 16.dp, top = 11.dp, bottom = 11.dp)
                .alpha(if (empty) 0.6f else 1f),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            ProjectTile(p.look)
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        p.label,
                        style = MaterialTheme.typography.titleMedium,
                        fontWeight = if (unread > 0 || sum.needsYou > 0) FontWeight.Bold else FontWeight.SemiBold,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f, fill = false),
                    )
                    if (p.pinned) {
                        Icon(
                            Icons.Outlined.PushPin,
                            stringResource(R.string.pinned),
                            Modifier.padding(start = 6.dp).size(14.dp),
                            tint = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                }
                Spacer(Modifier.height(2.dp))
                // One line under the name: how its sessions stand, then the one it would open on.
                StatusLine(
                    sum, if (manyNodes) p.nodes.map(mesh::nodeName) else emptyList(),
                    dot = false, headline = sum.headline?.label(),
                )
            }
            Spacer(Modifier.width(10.dp))
            Column(horizontalAlignment = Alignment.End, verticalArrangement = Arrangement.spacedBy(6.dp)) {
                now // the time below follows the clock
                if (sum.latest > 0) {
                    Text(
                        ago(sum.latest),
                        style = MaterialTheme.typography.labelSmall.tabular(),
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                // What is new in it counts; else a dot breathes while it is live.
                val unreadLabel = pluralStringResource(R.plurals.n_unread, unread, unread)
                when {
                    unread > 0 -> CountBadge(
                        unread,
                        if (sum.needsYou > 0) StatusColors.Approval else MaterialTheme.colorScheme.primary,
                        Modifier.clearAndSetSemantics { contentDescription = unreadLabel },
                        contentColor = if (sum.needsYou > 0) Color.White else MaterialTheme.colorScheme.onPrimary,
                    )
                    live != null -> PulsingStatusDot(live, active = true, modifier = Modifier.padding(end = 2.dp), size = 8.dp)
                }
            }
        }
        DropdownMenu(expanded = menu, onDismissRequest = { menu = false }) {
            if (onNew != null) DropdownMenuItem(text = { Text(stringResource(R.string.new_session_here)) },
                leadingIcon = { Icon(Icons.Filled.Add, null) }, onClick = { menu = false; onNew() })
            if (onPin != null) DropdownMenuItem(text = { Text(stringResource(if (p.pinned) R.string.unpin else R.string.pin_to_top)) },
                leadingIcon = { Icon(Icons.Outlined.PushPin, null) }, onClick = { menu = false; onPin() })
        }
    }
}

/**
 * StatusLine says how a project's sessions stand, what needs you first, in
 * the colours of their statuses, then how many there are and where.
 */
@Composable
internal fun StatusLine(
    sum: ProjectSummary, nodes: List<String>, modifier: Modifier = Modifier,
    dot: Boolean = true, headline: String? = null,
) {
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    val needs = if (sum.needsYou > 0) pluralStringResource(R.plurals.n_need_you, sum.needsYou, sum.needsYou) else null
    val working = if (sum.working > 0) pluralStringResource(R.plurals.n_working, sum.working, sum.working) else null
    val total = if (sum.total == 0) stringResource(R.string.no_sessions_short)
    else pluralStringResource(R.plurals.sessions_count, sum.total, sum.total)
    val liveColor = when {
        sum.needsYou > 0 -> StatusColors.Approval
        sum.working > 0 -> StatusColors.Working
        else -> null
    }
    val needsInk = MakoColors.statusInk(StatusColors.Approval)
    val workingInk = MakoColors.statusInk(StatusColors.Working)
    Row(modifier, verticalAlignment = Alignment.CenterVertically) {
        if (dot && liveColor != null) {
            PulsingStatusDot(liveColor, active = true, size = 6.dp)
            Spacer(Modifier.width(6.dp))
        }
        Text(
            buildAnnotatedString {
                fun sep() { if (length > 0) append(" · ") }
                if (needs != null) withStyle(SpanStyle(color = needsInk, fontWeight = FontWeight.SemiBold)) { append(needs) }
                if (working != null) { sep(); withStyle(SpanStyle(color = workingInk, fontWeight = FontWeight.SemiBold)) { append(working) } }
                sep(); append(total)
                if (!headline.isNullOrEmpty() && sum.total > 0) { sep(); append(headline) }
                if (nodes.isNotEmpty()) { sep(); append(nodes.joinToString(", ")) }
            },
            style = MaterialTheme.typography.bodySmall.tabular(),
            color = muted,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
        )
    }
}

/** Pinned and working rows open the exact session, independent of the project’s default tab. */
@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun HomeSessionRow(
    mesh: Mesh, nodes: List<Node>, s: SessionInfo, p: ProjectItem?, now: Long, onClick: () -> Unit, onUnpin: (() -> Unit)?,
) {
    var menu by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    val interaction = remember { MutableInteractionSource() }
    val unread = s.isUnread()
    Box {
        Row(
            Modifier
                .fillMaxWidth()
                .combinedClickable(
                    interactionSource = interaction,
                    indication = androidx.compose.material3.ripple(),
                    onClick = onClick,
                    onLongClick = onUnpin?.let {
                        {
                            haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                            menu = true
                        }
                    },
                )
                .pressScale(interactionSource = interaction, pressedScale = 0.99f)
                .heightIn(min = 66.dp)
                .padding(horizontal = 14.dp, vertical = 11.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            AgentAvatar(s.agent, agentColor(nodes, s.nodeId, s.agent), s.statusColor().takeIf { !s.ended() }, size = 40.dp)
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        s.label(),
                        style = MaterialTheme.typography.titleMedium,
                        fontWeight = if (unread) FontWeight.Bold else FontWeight.SemiBold,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f, fill = false),
                    )
                    if (unread) {
                        Spacer(Modifier.width(6.dp))
                        Dot(if (s.needsYou()) StatusColors.Approval else StatusColors.Unread, size = 6.5.dp)
                    }
                }
                Row(verticalAlignment = Alignment.CenterVertically) {
                    if (p != null) {
                        LookGlyph(p.look, size = 12.dp)
                        Spacer(Modifier.width(4.dp))
                    }
                    Text(
                        dotted(p?.label, p?.tags?.get(s.id), s.agent.takeUnless { s.label().equals(it, true) }, mesh.nodeName(s.nodeId)),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
                if (s.state == "running" && s.hasProgramStatus() && s.programStatus.isVisibleProgramStatus(s.agent)) {
                    val ps = s.programStatus
                    val psColor = when (ps.state) {
                        "error" -> MaterialTheme.colorScheme.error
                        "blocked" -> StatusColors.Approval
                        "done" -> StatusColors.Done
                        else -> MaterialTheme.colorScheme.primary
                    }
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(5.dp),
                        modifier = Modifier.padding(top = 2.dp),
                    ) {
                        Dot(psColor, size = 6.dp)
                        Text(
                            dotted(
                                ps.title.ifBlank { ps.message.ifBlank { ps.app.ifBlank { ps.state } } },
                                ps.progress.takeIf { it in 0..100 }?.let { "$it%" },
                            ),
                            style = MaterialTheme.typography.labelSmall,
                            color = psColor,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
            }
            Spacer(Modifier.width(8.dp))
            now
            StatusText(s)
        }
        DropdownMenu(expanded = menu, onDismissRequest = { menu = false }) {
            if (onUnpin != null) DropdownMenuItem(text = { Text(stringResource(R.string.unpin)) },
                leadingIcon = { Icon(Icons.Outlined.PushPin, null) }, onClick = { menu = false; onUnpin() })
        }
    }
}

/** A session's status as a word in its colour; an idle one says when it last did anything instead. */
@Composable
internal fun StatusText(s: SessionInfo) {
    if (s.hasApproval() || s.ended() || s.status in setOf("working", "waiting", "done", "error")) {
        val active = s.hasActivePulse()
        val tone = s.statusColor()
        Row(verticalAlignment = Alignment.CenterVertically) {
            if (active) {
                PulsingStatusDot(tone, active = true, size = 6.dp)
                Spacer(Modifier.width(6.dp))
            }
            Text(
                s.statusText(),
                style = MaterialTheme.typography.labelMedium,
                color = MakoColors.statusInk(tone),
                fontWeight = if (s.working() || s.needsYou()) FontWeight.SemiBold else FontWeight.Medium,
            )
        }
    } else {
        Text(
            ago(s.lastActive()),
            style = MaterialTheme.typography.labelSmall.tabular(),
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

/**
 * AttentionRow is a session waiting for you, a row of the tray: its agent,
 * name and project, and what it waits on; an approval of a command is
 * answered on the row, anything else opens the session, where it is.
 */
@Composable
private fun AttentionRow(mesh: Mesh, nodes: List<Node>, s: SessionInfo, p: ProjectItem?, parent: SessionInfo?, now: Long, onOpen: () -> Unit) {
    val act = actor()
    val tone = s.statusColor()
    // A secret is typed into its card in the session, never allowed from here.
    val approves = s.hasApproval() && !s.asks() && !s.plans() && !s.wantsSecret()
    val unread = s.isUnread()
    val interaction = remember { MutableInteractionSource() }
    Column(
        Modifier
            .fillMaxWidth()
            .clickable(
                interactionSource = interaction,
                indication = androidx.compose.material3.ripple(),
                onClick = onOpen,
            )
            .pressScale(interactionSource = interaction, pressedScale = 0.99f)
            .padding(start = 14.dp, end = 14.dp, top = 12.dp, bottom = 12.dp),
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            AgentAvatar(s.agent, agentColor(nodes, s.nodeId, s.agent), tone, size = 36.dp)
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Row(Modifier.weight(1f), verticalAlignment = Alignment.CenterVertically) {
                        Text(
                            s.label(),
                            style = MaterialTheme.typography.bodyLarge,
                            fontWeight = if (unread) FontWeight.SemiBold else FontWeight.Medium,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.weight(1f, fill = false),
                        )
                        if (unread) {
                            Spacer(Modifier.width(6.dp))
                            Dot(tone, size = 6.5.dp)
                        }
                    }
                    Spacer(Modifier.width(8.dp))
                    PulsingStatusDot(tone, active = true, size = 6.5.dp)
                    Spacer(Modifier.width(5.dp))
                    Text(
                        s.waitText(),
                        style = MaterialTheme.typography.labelMedium,
                        color = MakoColors.statusInk(tone),
                        fontWeight = FontWeight.SemiBold,
                    )
                }
                Row(verticalAlignment = Alignment.CenterVertically) {
                    if (p != null) {
                        LookGlyph(p.look, size = 12.dp)
                        Spacer(Modifier.width(4.dp))
                    }
                    now
                    val parentTag = parent?.let { stringResource(R.string.subagent_of, it.label()) }
                    Text(
                        dotted(parentTag, p?.label ?: baseName(s.project), ago(s.waitingSince())),
                        style = MaterialTheme.typography.bodySmall.tabular(),
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }
        }
        val ask = when {
            s.asks() -> s.approval.getQuestions(0).question
            s.plans() -> s.approval.detail.lineSequence().firstOrNull { it.isNotBlank() }.orEmpty().trimStart('#', ' ')
            s.wantsSecret() -> stringResource(R.string.secret_wanted, s.approval.detail)
            else -> ""
        }
        if (ask.isNotEmpty()) Text(ask, style = MaterialTheme.typography.bodyMedium, maxLines = 2, overflow = TextOverflow.Ellipsis,
            modifier = Modifier.padding(start = 48.dp, top = 6.dp))
        if (approves) {
            Surface(
                color = MaterialTheme.colorScheme.surfaceContainerHigh,
                shape = MakoShapes.Inset,
                modifier = Modifier.padding(start = 48.dp, top = 8.dp).fillMaxWidth(),
            ) {
                Text(
                    dotted(s.approval.tool, s.approval.detail.lineSequence().firstOrNull().orEmpty()),
                    style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace, maxLines = 2, overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.padding(horizontal = 10.dp, vertical = 7.dp),
                )
            }
            Row(Modifier.fillMaxWidth().padding(start = 48.dp, top = 8.dp), horizontalArrangement = Arrangement.spacedBy(8.dp, Alignment.End)) {
                OutlinedButton(onClick = { act { mesh.answer(s, "deny") } }, shape = CircleShape, contentPadding = SmallButton, modifier = Modifier.heightIn(min = 40.dp)) {
                    Text(stringResource(R.string.deny))
                }
                Button(onClick = { act { mesh.answer(s, "allow") } }, shape = CircleShape, contentPadding = SmallButton, modifier = Modifier.heightIn(min = 40.dp)) {
                    Text(stringResource(R.string.allow))
                }
            }
        }
    }
}

internal val SmallButton = PaddingValues(horizontal = 18.dp, vertical = 6.dp)

/** What a session waiting for you waits on, in a word or two. */
@Composable
internal fun SessionInfo.waitText(): String = when {
    wantsSecret() -> stringResource(R.string.status_secret)
    asks() -> stringResource(R.string.status_asks)
    plans() -> stringResource(R.string.status_plan)
    else -> statusText()
}

/** LinkBanner says which computers cannot be reached now, what the list shows of them being what they last said. */
@Composable
private fun LinkBanner(down: List<Node>, modifier: Modifier = Modifier, onRetry: (String) -> Unit) {
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = MakoShapes.Card,
        border = MakoColors.cardBorderStroke,
        modifier = modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp),
    ) {
        Row(Modifier.padding(start = 16.dp, end = 8.dp, top = 10.dp, bottom = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            Icon(Icons.Outlined.CloudOff, null, tint = StatusColors.Waiting, modifier = Modifier.size(20.dp))
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Text(stringResource(R.string.unreachable, down.joinToString(", ") { it.name }), style = MaterialTheme.typography.bodyMedium,
                    fontWeight = FontWeight.Medium)
                Text(stringResource(R.string.unreachable_body), style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            TextButton(onClick = { down.forEach { onRetry(it.id) } }) {
                Text(stringResource(R.string.reconnect))
            }
        }
    }
}

/**
 * SpaceSwitcher is the title of home: the space shown, as the desktop's
 * sidebar heads its list, opening the others; every project's first,
 * unless the workspace leaves it out.
 */
@Composable
private fun SpaceSwitcher(view: WorkspaceView, current: Int, onChoose: (Int) -> Unit) {
    var open by remember { mutableStateOf(false) }
    val chevronRotation by animateFloatAsState(
        targetValue = if (open) 180f else 0f,
        animationSpec = MakoMotion.SnappySpring,
        label = "spaceChevron",
    )
    @Composable
    fun name(i: Int): String {
        val sp = view.spaces.getOrNull(i - 1)
        return when {
            sp == null -> stringResource(R.string.all_spaces)
            sp.name.isNotEmpty() -> sp.name
            else -> stringResource(R.string.space_n, i)
        }
    }
    fun color(i: Int): Color? = view.spaces.getOrNull(i - 1)?.color
        ?.takeIf { c -> LOOK_COLORS.any { it.first == c } }?.let { Look("", it).tint() }
    val label = name(current)
    val chooseSpace = stringResource(R.string.choose_space)
    Box {
        Row(
            Modifier.clip(RoundedCornerShape(8.dp)).clickable(role = Role.DropdownList) { open = true }
                .clearAndSetSemantics { contentDescription = "$chooseSpace, $label" }
                .heightIn(min = 40.dp).padding(end = 4.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text(
                label, style = MaterialTheme.typography.headlineMedium, maxLines = 1, overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f, fill = false),
            )
            Icon(
                Icons.Filled.KeyboardArrowDown, null, Modifier.padding(start = 4.dp).size(22.dp).rotate(chevronRotation),
                tint = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        DropdownMenu(expanded = open, onDismissRequest = { open = false }) {
            for (i in view.firstSpace()..view.spaces.size) {
                DropdownMenuItem(
                    text = { Text(name(i)) },
                    leadingIcon = { Box(Modifier.size(24.dp), contentAlignment = Alignment.Center) { color(i)?.let { Dot(it, size = 10.dp) } } },
                    trailingIcon = { if (i == current) Icon(Icons.Filled.Check, null) },
                    onClick = { open = false; onChoose(i) },
                )
            }
        }
    }
}

@Composable
internal fun HomeSearch(
    mesh: Mesh,
    nodes: List<Node>,
    projects: List<ProjectItem>,
    panelsNode: String? = null,
    onClose: () -> Unit,
    onProject: (ProjectItem, String?) -> Unit,
    onNew: (() -> Unit)? = null,
    onMesh: (() -> Unit)? = null,
    onSettings: (() -> Unit)? = null,
    onPanels: ((String) -> Unit)? = null,
    onUsage: ((String) -> Unit)? = null,
    onRoutines: ((String) -> Unit)? = null,
) {
    var query by rememberSaveable { mutableStateOf("") }
    var scope by rememberSaveable { mutableStateOf(QuickSearchScope.All) }
    val focus = remember { FocusRequester() }
    var allRoutines by remember(nodes) { mutableStateOf<List<QuickRoutineHit>>(emptyList()) }

    val routineNodes = remember(nodes) {
        nodes.filter { it.trustsUs && it.revision >= Mesh.REVISION_ROUTINES }
    }
    LaunchedEffect(routineNodes) {
        val loaded = mutableListOf<QuickRoutineHit>()
        for (n in routineNodes) {
            runCatching { mesh.listRoutines(n.id, runs = 0) }.getOrNull()?.routinesList?.forEach { r ->
                loaded += QuickRoutineHit(n.id, n.name, r)
            }
        }
        allRoutines = loaded
    }

    val homeHits = remember(projects, query) { searchHome(projects, query) }
    val sessionHits = remember(homeHits) { homeHits.filter { it.session != null } }
    val projectHits = remember(homeHits) { homeHits.filter { it.session == null } }
    val routineHits = remember(allRoutines, query) { searchRoutines(allRoutines, query) }

    val usageNode = remember(nodes) {
        nodes.firstOrNull { it.trustsUs && it.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND }?.id
    }
    val defaultRoutineNode = routineNodes.firstOrNull()?.id

    val newLabel = stringResource(R.string.new_session)
    val routinesLabel = stringResource(R.string.routines)
    val usageLabel = stringResource(R.string.account_usage)
    val panelsLabel = stringResource(R.string.panels)
    val devicesLabel = stringResource(R.string.devices)
    val settingsLabel = stringResource(R.string.settings)

    val allActions = remember(
        newLabel, routinesLabel, usageLabel, panelsLabel, devicesLabel, settingsLabel,
        onNew, onRoutines, onUsage, onPanels, onMesh, onSettings,
        defaultRoutineNode, usageNode, panelsNode,
    ) {
        buildList {
            if (onNew != null) add(QuickActionItem("new", "$newLabel new session start agent 새 세션 시작"))
            if (onRoutines != null && defaultRoutineNode != null) add(QuickActionItem("routines", "$routinesLabel routines cron schedule automation 루틴 스케줄"))
            if (onUsage != null && usageNode != null) add(QuickActionItem("usage", "$usageLabel usage quota tokens limits 사용량 쿼터"))
            if (onPanels != null && panelsNode != null) add(QuickActionItem("panels", "$panelsLabel panels blocks plugins 패널 블록"))
            if (onMesh != null) add(QuickActionItem("mesh", "$devicesLabel devices computers mesh nodes pair 기기 컴퓨터"))
            if (onSettings != null) add(QuickActionItem("settings", "$settingsLabel settings theme preferences notifications 설정 테마 알림"))
        }
    }
    val actionHits = remember(allActions, query) { filterQuickActions(allActions, query) }

    val showSessions = scope == QuickSearchScope.All || scope == QuickSearchScope.Sessions
    val showProjects = scope == QuickSearchScope.All || scope == QuickSearchScope.Projects
    val showRoutines = (scope == QuickSearchScope.All || scope == QuickSearchScope.Routines) && onRoutines != null
    val showActions = scope == QuickSearchScope.All || scope == QuickSearchScope.Actions

    val shownSessions = if (showSessions) sessionHits else emptyList()
    val shownProjects = if (showProjects) projectHits else emptyList()
    val shownRoutines = if (showRoutines) routineHits else emptyList()
    val shownActions = if (showActions && (scope == QuickSearchScope.Actions || query.isNotBlank())) actionHits else emptyList()

    val hasResults = shownSessions.isNotEmpty() || shownProjects.isNotEmpty() || shownRoutines.isNotEmpty() || shownActions.isNotEmpty()
    val now = remember { System.currentTimeMillis() }

    BackHandler(onBack = onClose)
    Scaffold { padding ->
        Column(Modifier.fillMaxSize().padding(padding).consumeWindowInsets(padding).imePadding()) {
            OutlinedTextField(
                value = query, onValueChange = { query = it }, singleLine = true,
                modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 8.dp).focusRequester(focus),
                shape = CircleShape,
                placeholder = { Text(stringResource(R.string.search_home), maxLines = 1, overflow = TextOverflow.Ellipsis) },
                leadingIcon = {
                    CircleIconButton(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.close_search), onClose)
                },
                trailingIcon = {
                    if (query.isNotEmpty()) CircleIconButton(Icons.Filled.Close, stringResource(R.string.clear_search), { query = "" })
                },
            )
            Row(
                Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(horizontal = 12.dp, vertical = 2.dp),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                FilterChip(scope == QuickSearchScope.All, onClick = { scope = QuickSearchScope.All }, label = { Text(stringResource(R.string.search_scope_all)) })
                FilterChip(scope == QuickSearchScope.Sessions, onClick = { scope = QuickSearchScope.Sessions }, label = { Text(stringResource(R.string.search_scope_sessions)) })
                FilterChip(scope == QuickSearchScope.Projects, onClick = { scope = QuickSearchScope.Projects }, label = { Text(stringResource(R.string.search_scope_projects)) })
                if (onRoutines != null && routineNodes.isNotEmpty()) {
                    FilterChip(scope == QuickSearchScope.Routines, onClick = { scope = QuickSearchScope.Routines }, label = { Text(stringResource(R.string.routines)) })
                }
                FilterChip(scope == QuickSearchScope.Actions, onClick = { scope = QuickSearchScope.Actions }, label = { Text(stringResource(R.string.search_scope_actions)) })
            }
            LaunchedEffect(Unit) { focus.requestFocus() }
            if (!hasResults) {
                Text(stringResource(R.string.search_home_empty), Modifier.padding(24.dp), color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            key(query, scope) {
                LazyColumn(contentPadding = PaddingValues(bottom = 24.dp)) {
                    if (shownActions.isNotEmpty()) {
                        item(key = "hdr-actions") {
                            SectionLabel(stringResource(R.string.search_scope_actions), Modifier.padding(horizontal = 16.dp, vertical = 8.dp))
                        }
                        itemsIndexed(shownActions, key = { _, a -> "act:${a.id}" }) { _, action ->
                            val (label, icon, click) = when (action.id) {
                                "new" -> Triple(newLabel, Icons.Filled.Add) { onNew?.invoke() ?: Unit }
                                "routines" -> Triple(routinesLabel, Icons.Outlined.Schedule) { defaultRoutineNode?.let { onRoutines?.invoke(it) }; Unit }
                                "usage" -> Triple(usageLabel, Icons.Outlined.Analytics) { usageNode?.let { onUsage?.invoke(it) }; Unit }
                                "panels" -> Triple(panelsLabel, Icons.Outlined.Dashboard) { panelsNode?.let { onPanels?.invoke(it) }; Unit }
                                "mesh" -> Triple(devicesLabel, Icons.Outlined.Devices) { onMesh?.invoke() ?: Unit }
                                else -> Triple(settingsLabel, Icons.Outlined.Settings) { onSettings?.invoke() ?: Unit }
                            }
                            Row(
                                Modifier.fillMaxWidth().clickable { click() }.padding(horizontal = 16.dp, vertical = 12.dp),
                                verticalAlignment = Alignment.CenterVertically,
                                horizontalArrangement = Arrangement.spacedBy(12.dp),
                            ) {
                                Icon(icon, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.primary)
                                Text(label, style = MaterialTheme.typography.bodyLarge, modifier = Modifier.weight(1f))
                                Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                            }
                        }
                    }
                    if (shownRoutines.isNotEmpty()) {
                        item(key = "hdr-routines") {
                            SectionLabel(stringResource(R.string.routines), Modifier.padding(horizontal = 16.dp, vertical = 8.dp))
                        }
                        itemsIndexed(shownRoutines, key = { _, hit -> "rt:${hit.nodeId}/${hit.routine.id}" }) { _, hit ->
                            Row(
                                Modifier.fillMaxWidth().clickable { onRoutines?.invoke(hit.nodeId) }.padding(horizontal = 16.dp, vertical = 10.dp),
                                verticalAlignment = Alignment.CenterVertically,
                                horizontalArrangement = Arrangement.spacedBy(12.dp),
                            ) {
                                Dot(if (hit.routine.enabled) StatusColors.Done else StatusColors.Idle, size = 8.dp)
                                Column(Modifier.weight(1f)) {
                                    Text(
                                        hit.routine.name.ifEmpty { hit.routine.id },
                                        style = MaterialTheme.typography.titleSmall,
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis,
                                    )
                                    Text(
                                        dotted(
                                            hit.routine.schedule.ifBlank { hit.routine.trigger },
                                            hit.routine.agent,
                                            baseName(hit.routine.project),
                                            hit.nodeName.takeIf { routineNodes.size > 1 },
                                        ),
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis,
                                    )
                                }
                            }
                        }
                    }
                    if (shownProjects.isNotEmpty()) {
                        if (scope == QuickSearchScope.All) {
                            item(key = "hdr-projects") {
                                SectionLabel(stringResource(R.string.search_scope_projects), Modifier.padding(horizontal = 16.dp, vertical = 8.dp))
                            }
                        }
                        itemsIndexed(shownProjects, key = { _, hit -> "p:${hit.project.key}" }) { _, hit ->
                            ProjectRow(mesh, hit.project, now, nodes.size > 1, { onProject(hit.project, null) }, null, null)
                        }
                    }
                    if (shownSessions.isNotEmpty()) {
                        if (scope == QuickSearchScope.All) {
                            item(key = "hdr-sessions") {
                                SectionLabel(stringResource(R.string.search_scope_sessions), Modifier.padding(horizontal = 16.dp, vertical = 8.dp))
                            }
                        }
                        itemsIndexed(shownSessions, key = { _, hit -> "s:${hit.session!!.nodeId}/${hit.session.id}" }) { _, hit ->
                            HomeSessionRow(mesh, nodes, hit.session!!, hit.project, now, { onProject(hit.project, hit.session.id) }, null)
                        }
                    }
                }
            }
        }
    }
}
