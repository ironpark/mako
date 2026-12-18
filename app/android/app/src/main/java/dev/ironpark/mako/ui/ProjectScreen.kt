package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListScope
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.material.icons.filled.KeyboardArrowUp
import androidx.compose.material3.Button
import androidx.compose.ui.graphics.lerp
import androidx.compose.ui.semantics.heading
import androidx.activity.compose.BackHandler
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.core.Animatable
import androidx.compose.animation.core.spring
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.scaleIn
import androidx.compose.animation.scaleOut
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.border
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.gestures.detectHorizontalDragGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBars
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.layout.windowInsetsBottomHeight
import androidx.compose.foundation.lazy.grid.GridCells
import androidx.compose.foundation.lazy.grid.GridItemSpan
import androidx.compose.foundation.lazy.grid.LazyVerticalGrid
import androidx.compose.foundation.lazy.grid.items
import androidx.compose.foundation.lazy.grid.rememberLazyGridState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.DeleteOutline
import androidx.compose.material.icons.outlined.Edit
import androidx.compose.material.icons.outlined.Inbox
import androidx.compose.material.icons.outlined.PushPin
import androidx.compose.material.icons.outlined.StopCircle
import androidx.compose.material3.Badge
import androidx.compose.material3.BadgedBox
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.CustomAccessibilityAction
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.customActions
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.core.content.edit
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.ReadChat
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.view
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch
import kotlin.math.abs
import kotlin.math.roundToInt

/**
 * ProjectScreen is a project as a workspace of tabs, as a phone's browser
 * has them: one tab, a session, fills the screen, with a bar at the bottom
 * to go back, to see every tab, to open a new one and for the session's
 * actions. A swipe along the bar's tab goes to the one beside it. The
 * tabs are the project's sessions on the computers, not the phone's: a
 * tab is never closed here but by stopping its session, which says so and
 * asks. key names the project, tab the session to open on (else the
 * project's choice: what waits for you, else the tab looked at last);
 * picked brings the session a new tab started, to show it.
 */
@Composable
internal fun ProjectScreen(
    mesh: Mesh,
    key: String,
    tab: String?,
    space: String,
    picked: StateFlow<String>,
    onPicked: () -> Unit,
    onBack: () -> Unit,
    onNew: (ProjectItem) -> Unit,
    onBlock: (String, Panel, String, String) -> Unit,
    onFiles: (String, String) -> Unit,
    onAgents: (SessionInfo, String) -> Unit,
    onFile: (SessionInfo, ChatLink.File) -> Unit,
    onShown: (String, String) -> Unit,
    home: @Composable () -> Unit,
) {
    val sessions by mesh.sessions.collectAsState()
    val nodes by mesh.nodes.collectAsState()
    val loaded by mesh.loaded.collectAsState()
    val workspace by mesh.workspace.collectAsState()
    val view = remember(workspace.state) { workspace.state.view() }
    val items = remember(view, sessions, nodes) { projectIndex(view, sessions, mesh::nodeName) }
    var projectKey by rememberSaveable { mutableStateOf(key) }
    var current by rememberSaveable { mutableStateOf(tab.orEmpty()) }
    var overview by rememberSaveable { mutableStateOf(false) }
    // The tabs left on their terminal, by session, for each to open as it was left.
    var onTerminal by rememberSaveable { mutableStateOf(listOf<String>()) }
    // The project as it is now; one whose key changed, as when the workspace
    // comes after the sessions, found again by the tab shown.
    val project = items.firstOrNull { it.key == projectKey } ?: items.projectOf(current)
    LaunchedEffect(project?.key) { if (project != null && project.key != projectKey) projectKey = project.key }
    val pinned = remember(view) { view.pinnedSessions.toSet() }
    val tabs = remember(project, pinned) { tabOrder(project?.sessions.orEmpty(), pinned) }
    val familyIndex = remember(sessions) { SessionFamilyIndex(sessions) }
    val topTabs = remember(tabs, familyIndex) { familyIndex.topLevelTabs(tabs) }
    val context = LocalContext.current
    val last = remember(context) {
        val prefs = context.getSharedPreferences("home", android.content.Context.MODE_PRIVATE)
        LastTabs({ prefs.getString("lastTabs", "").orEmpty() }, { v -> prefs.edit { putString("lastTabs", v) } })
    }
    // Which side a tab came from, for it to come in from there.
    var enterFrom by remember { mutableIntStateOf(0) }
    var order by remember { mutableStateOf(emptyList<String>()) }
    val ids = tabs.map { it.id }
    LaunchedEffect(ids) {
        if (ids.isEmpty()) return@LaunchedEffect
        if (current !in ids) {
            enterFrom = 0
            current = (if (current.isNotEmpty() && current in order) tabAfter(order, current, tabs) else openingTab(tabs, last[projectKey])?.id).orEmpty()
        }
        order = ids
    }
    val pick by picked.collectAsState()
    LaunchedEffect(pick, ids) {
        if (pick.isNotEmpty() && pick in ids) {
            current = pick
            overview = false
            onPicked()
        }
    }
    LaunchedEffect(current, project?.key) {
        if (current.isNotEmpty() && project != null) {
            last[project.key] = current
            onShown(project.key, current)
        }
    }
    val activeHostId = remember(tabs, current, familyIndex) {
        familyIndex.hostIn(tabs.map { it.id }, current).ifEmpty { current }
    }
    val activeFamily = remember(activeHostId, familyIndex) {
        if (activeHostId.isEmpty()) emptyList() else familyIndex.family(activeHostId)
    }
    val haptic = LocalHapticFeedback.current
    fun go(step: Int) {
        val next = neighbourTab(topTabs, activeHostId, step) ?: return
        haptic.performHapticFeedback(HapticFeedbackType.SegmentTick)
        enterFrom = step
        current = familyIndex.waitingMember(next)?.id ?: next
    }
    val shown = tabs.firstOrNull { it.id == current }
    val panelsNode = remember(view, nodes) { mesh.panelsNode() }
    val sources = rememberPanelSources(mesh, panelsNode, space)
    val panels = remember(sources, tabs) { projectPanels(sources, tabs.map { it.id }.toSet()) }
    val act = actor()
    val elsewhere = needYouElsewhere(sessions, project)
    // No tab to show because the computers they are on cannot be reached, rather than none being there:
    // the project's computers, or any while the project is not known yet. Another computer's link is
    // not this project's to report.
    val unavailable = remember(nodes, project) { projectDown(project, nodes) }
    val down = unavailable.filter { it.link == Mesh.LINK_DOWN }
    val offline = tabs.isEmpty() && down.isNotEmpty()
    val noTabs = loaded && tabs.isEmpty() && unavailable.isEmpty() && project != null
    // A project, or a session a notification named, that is no longer there.
    val gone = loaded && project == null && unavailable.isEmpty() && sessions.isNotEmpty()

    BackHandler(overview && shown != null) { overview = false }
    Box(Modifier.fillMaxSize()) {
        if (shown != null) key(shown.id) {
            SessionScreen(
                mesh, shown.nodeId, shown.id, onBack = onBack, home = home,
                onFiles = { root -> onFiles(shown.nodeId, root) },
                onAgents = { path -> onAgents(shown, path) },
                onFile = { link -> onFile(shown, link) },
                project = project, enterFrom = enterFrom,
                pinned = shown.id in pinned,
                terminalFirst = shown.id in onTerminal,
                onView = { t -> onTerminal = if (t) (onTerminal - shown.id + shown.id).takeLast(32) else onTerminal - shown.id },
                onPin = if (workspace.editable && view.held) ({ pin -> act { mesh.pinSession(shown, pin) } }) else null,
                family = activeFamily,
                onSelectMember = { memberId ->
                    enterFrom = 0
                    current = memberId
                },
                onOpenSession = { forked ->
                    enterFrom = 0
                    current = forked.id
                },
                elsewhere = elsewhere,
                footer = {
                    TabBar(
                        topTabs, tabs, shown, activeHostId,
                        onOverview = { overview = true }, onNew = { project?.let(onNew) }, onStep = ::go,
                    )
                },
            )
        } else if (offline) {
            Message(
                stringResource(R.string.unreachable, down.joinToString(", ") { it.name }), stringResource(R.string.offline_body),
                stringResource(R.string.reconnect), { act { down.forEach { mesh.relink(it.id) } } },
                icon = Icons.Outlined.CloudOff, secondary = stringResource(R.string.back), onSecondary = onBack,
            )
        } else if (gone) Message(stringResource(R.string.nothing_here), "", stringResource(R.string.back), onBack, icon = Icons.Outlined.Inbox)
        else if (!noTabs) Loading(stringResource(R.string.reaching_computers))
        AnimatedVisibility(
            (overview || noTabs) && !offline,
            enter = fadeIn(spring(stiffness = 600f)) + scaleIn(spring(stiffness = 600f), initialScale = 1.06f),
            exit = fadeOut(spring(stiffness = 600f)) + scaleOut(spring(stiffness = 600f), targetScale = 1.06f),
        ) {
            TabOverview(
                mesh, project, topTabs, tabs, familyIndex, current, activeHostId, nodes, panels, panelsNode, pinned, workspace.editable && view.held,
                onClose = { if (shown != null) overview = false else onBack() },
                onPick = { id ->
                    enterFrom = 0
                    current = id
                    overview = false
                },
                onNew = { project?.let(onNew) },
                onPanel = { p ->
                    val projectId = project?.key?.removePrefix("s:").orEmpty().takeIf { id -> view.projects.any { it.id == id } }.orEmpty()
                    val sessionId = shown?.takeIf { it.nodeId == panelsNode && !it.ended() }?.id.orEmpty()
                    panelsNode?.let { onBlock(it, p, projectId, sessionId) }
                },
            )
        }
    }
}

/**
 * TabBar is the project's dock at the bottom, in reach of a thumb: its
 * sessions as one pill, which opens them all and goes to the one beside
 * the one shown when swiped, and a new session beside it. Back and the
 * session's actions are in the session's header.
 */
@Composable
private fun TabBar(
    topTabs: List<SessionInfo>, allTabs: List<SessionInfo>, shown: SessionInfo, activeHostId: String,
    onOverview: () -> Unit, onNew: () -> Unit, onStep: (Int) -> Unit,
) {
    Row(
        Modifier.fillMaxWidth().navigationBarsPadding().padding(start = 12.dp, end = 12.dp, top = 2.dp, bottom = 8.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        // As wide as the bar allows on a phone, not wider than reads on a tablet or turned.
        Box(Modifier.weight(1f)) {
            TabPill(topTabs, allTabs, shown, activeHostId, Modifier.widthIn(max = 520.dp).fillMaxWidth(), onOverview, onStep)
        }
        Surface(
            onClick = onNew, shape = CircleShape, color = MaterialTheme.colorScheme.surfaceContainerLow,
            border = MakoColors.cardBorderStroke, modifier = Modifier.size(46.dp),
        ) {
            Box(contentAlignment = Alignment.Center) { Icon(Icons.Filled.Add, stringResource(R.string.new_tab), Modifier.size(20.dp)) }
        }
    }
}

/** How many of a project's sessions the dock marks each with a dot. */
private const val DOCK_DOTS = 8

/**
 * TabPill is the project's sessions in a line: how many there are, how
 * many wait for you or are at work, and a dot for each in its status's
 * colour, the one shown larger. Tapped it shows them all; swiped, the
 * dots follow the finger and it goes to the session on that side.
 */
@Composable
private fun TabPill(
    topTabs: List<SessionInfo>, allTabs: List<SessionInfo>, shown: SessionInfo, activeHostId: String,
    modifier: Modifier, onOverview: () -> Unit, onStep: (Int) -> Unit,
) {
    val drag = remember { Animatable(0f) }
    val scope = rememberCoroutineScope()
    val threshold = with(LocalDensity.current) { 56.dp.toPx() }
    val waiting = allTabs.count { it.needsYou() }
    val working = allTabs.count { it.working() }
    val at = topTabs.indexOfFirst { it.id == activeHostId }.coerceAtLeast(0)
    val label = stringResource(R.string.tabs_of, at + 1, topTabs.size.coerceAtLeast(1), shown.label())
    val previous = stringResource(R.string.previous_tab)
    val next = stringResource(R.string.next_tab)
    Surface(
        onClick = onOverview,
        shape = RoundedCornerShape(16.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
        modifier = modifier.heightIn(min = 46.dp)
            .semantics {
                contentDescription = label
                customActions = listOfNotNull(
                    CustomAccessibilityAction(previous) { onStep(-1); true }.takeIf { at > 0 },
                    CustomAccessibilityAction(next) { onStep(1); true }.takeIf { at < topTabs.size - 1 },
                )
            }
            .pointerInput(topTabs.size, at) {
                detectHorizontalDragGestures(
                    onDragEnd = {
                        val d = drag.value
                        scope.launch { drag.animateTo(0f, spring(stiffness = 800f)) }
                        if (d < -threshold) onStep(1) else if (d > threshold) onStep(-1)
                    },
                    onDragCancel = { scope.launch { drag.animateTo(0f) } },
                ) { change, amount ->
                    change.consume()
                    // Resists towards a side with no tab.
                    val blocked = (amount < 0 && at >= topTabs.size - 1) || (amount > 0 && at <= 0)
                    scope.launch { drag.snapTo(drag.value + amount * if (blocked) 0.25f else 0.6f) }
                }
            },
    ) {
        Row(Modifier.padding(start = 16.dp, end = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            val n = topTabs.size.coerceAtLeast(1)
            Text(
                pluralStringResource(R.plurals.sessions_count, n, n), style = MaterialTheme.typography.labelLarge.tabular(),
                fontWeight = FontWeight.SemiBold, maxLines = 1,
            )
            val live = when {
                waiting > 0 -> pluralStringResource(R.plurals.n_need_you, waiting, waiting) to StatusColors.Approval
                working > 0 -> pluralStringResource(R.plurals.n_working, working, working) to StatusColors.Working
                else -> null
            }
            if (live != null) Text(
                live.first, style = MaterialTheme.typography.labelLarge.tabular(), fontWeight = FontWeight.SemiBold,
                color = if (LocalMakoDark.current) lerp(live.second, Color.White, 0.4f) else MakoColors.statusInk(live.second),
                maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(start = 8.dp).weight(1f, fill = false),
            )
            Spacer(Modifier.weight(1f))
            // The dots about the one shown, when there are more than fit.
            val from = (at - DOCK_DOTS / 2).coerceIn(0, (topTabs.size - DOCK_DOTS).coerceAtLeast(0))
            Row(
                Modifier.padding(start = 8.dp).offset { IntOffset((drag.value * 0.5f).roundToInt(), 0) }
                    .graphicsLayer { alpha = 1f - (abs(drag.value) / (threshold * 3)).coerceIn(0f, 0.6f) },
                verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(4.dp),
            ) {
                for (s in topTabs.drop(from).take(DOCK_DOTS)) {
                    val here = s.id == activeHostId
                    val size = if (here) 9.dp else 6.dp
                    if (s.ended() || s.state == "stopped") Box(Modifier.size(size).border(1.5.dp, MaterialTheme.colorScheme.outline, CircleShape))
                    else Dot(s.statusColor(), size = size)
                }
            }
            Spacer(Modifier.width(8.dp))
            Icon(Icons.Filled.KeyboardArrowUp, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

/**
 * TabOverview is every session of the project: the one shown, leading as
 * a card; the others in a list, those that wait for you first as they
 * come; those asleep and those whose program has ended folded after
 * them; and the panels beside the project. A session's menu renames it,
 * pins it, or stops it, which ends its agent on its computer, after
 * asking.
 */
@Composable
private fun TabOverview(
    mesh: Mesh, project: ProjectItem?, topTabs: List<SessionInfo>, allTabs: List<SessionInfo>,
    familyIndex: SessionFamilyIndex, current: String, activeHostId: String, nodes: List<Node>,
    panels: List<Panel>, panelsNode: String?, pinned: Set<String>, canPin: Boolean,
    onClose: () -> Unit, onPick: (String) -> Unit, onNew: () -> Unit, onPanel: (Panel) -> Unit,
) {
    val here = topTabs.firstOrNull { it.id == activeHostId }
    val others = topTabs.filter { it.id != activeHostId }
    val ended = others.filter { it.state == "exited" }
    val asleep = others.filter { it.state == "stopped" }
    val live = others.filter { it.state != "exited" && it.state != "stopped" }
    var showAsleep by rememberSaveable { mutableStateOf(false) }
    var showEnded by rememberSaveable { mutableStateOf(false) }
    val sum = remember(project) { project?.summary() }
    val cardBorder = MakoColors.cardBorder
    val subtleDivider = MakoColors.subtleDivider
    Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.surface) {
        Column(Modifier.fillMaxSize()) {
            Row(
                Modifier.fillMaxWidth().statusBarsPadding().heightIn(min = 64.dp).padding(start = 4.dp, end = 16.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                IconButton(onClick = onClose) { Icon(Icons.Filled.Close, stringResource(R.string.close)) }
                Column(Modifier.weight(1f).padding(start = 2.dp, end = 10.dp)) {
                    Text(
                        project?.label.orEmpty(), style = MaterialTheme.typography.titleLarge, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.semantics { heading() },
                    )
                    if (sum != null && project != null) {
                        // Its computers when it is on several: one or two by name, more as the first and how many besides.
                        val names = project.nodes.map(mesh::nodeName)
                        val on = when {
                            names.size < 2 -> emptyList()
                            names.size == 2 -> names
                            else -> listOf(stringResource(R.string.computers_and_more, names[0], names.size - 1))
                        }
                        StatusLine(sum, on, dot = false)
                    }
                }
                Button(
                    onClick = onNew, shape = CircleShape, contentPadding = PaddingValues(start = 12.dp, end = 16.dp),
                    modifier = Modifier.heightIn(min = 40.dp),
                ) {
                    Icon(Icons.Filled.Add, null, Modifier.size(18.dp))
                    Spacer(Modifier.width(4.dp))
                    Text(stringResource(R.string.new_session), fontWeight = FontWeight.SemiBold)
                }
            }
            LazyColumn(
                contentPadding = PaddingValues(top = 8.dp, bottom = 24.dp),
                modifier = Modifier.fillMaxSize(),
            ) {
                if (topTabs.isEmpty()) item(key = "empty") {
                    EmptyState(
                        stringResource(R.string.no_tabs, project?.label.orEmpty()), stringResource(R.string.no_tabs_body),
                        action = stringResource(R.string.new_session_here), onAction = onNew, icon = Icons.Outlined.Inbox,
                        modifier = Modifier.padding(horizontal = 24.dp, vertical = 48.dp),
                    )
                }
                if (here != null) item(key = "here") {
                    val kids = remember(familyIndex, here.id) { familyIndex.spawned(here.id) }
                    TabEntry(
                        mesh, here, kids, project, nodes, hero = true, pinned = here.id in pinned, canPin = canPin,
                        modifier = Modifier.padding(horizontal = 16.dp).animateItem(),
                    ) { onPick(familyIndex.waitingMember(here.id)?.id ?: current) }
                }
                fun rows(list: List<SessionInfo>) {
                    itemsIndexed(list, key = { _, s -> s.id }) { i, s ->
                        val kids = remember(familyIndex, s.id) { familyIndex.spawned(s.id) }
                        Column(
                            Modifier.animateItem().padding(horizontal = 16.dp).clip(groupShape(i, list.size))
                                .background(MaterialTheme.colorScheme.surfaceContainerLow).groupedCardBorder(i, list.size, cardBorder),
                        ) {
                            if (i > 0) HorizontalDivider(Modifier.padding(start = 66.dp), color = subtleDivider)
                            TabEntry(mesh, s, kids, project, nodes, hero = false, pinned = s.id in pinned, canPin = canPin) {
                                onPick(familyIndex.waitingMember(s.id)?.id ?: s.id)
                            }
                        }
                    }
                }
                if (live.isNotEmpty()) {
                    item(key = "live-h") {
                        SectionLabel(
                            stringResource(R.string.recent_sessions), Modifier.padding(start = 22.dp, end = 22.dp, top = 22.dp, bottom = 8.dp),
                            color = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.78f),
                        )
                    }
                    rows(live)
                }
                if (asleep.isNotEmpty()) {
                    item(key = "asleep-h") {
                        FoldHeading(pluralStringResource(R.plurals.n_asleep_sessions, asleep.size, asleep.size), 0, showAsleep) { showAsleep = !showAsleep }
                    }
                    if (showAsleep) rows(asleep)
                }
                if (ended.isNotEmpty()) {
                    item(key = "ended-h") {
                        FoldHeading(stringResource(R.string.group_ended), ended.size, showEnded) { showEnded = !showEnded }
                    }
                    if (showEnded) rows(ended)
                }
                if (panels.isNotEmpty() && panelsNode != null) {
                    item(key = "panels-h") {
                        SectionLabel(
                            stringResource(R.string.panels), Modifier.padding(start = 22.dp, end = 22.dp, top = 22.dp, bottom = 8.dp),
                            color = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.78f),
                        )
                    }
                    item(key = "panels") {
                        Surface(
                            shape = MakoShapes.Card, color = MaterialTheme.colorScheme.surfaceContainerLow, border = MakoColors.cardBorderStroke,
                            modifier = Modifier.padding(horizontal = 16.dp),
                        ) {
                            Column {
                                panels.forEachIndexed { i, p ->
                                    if (i > 0) HorizontalDivider(Modifier.padding(start = 56.dp), color = subtleDivider)
                                    // An agent's panel is named by its session rather than its ID.
                                    val owner = allTabs.firstOrNull { p.block.startsWith("agent:" + it.id + "/") }
                                    PanelRow(if (owner != null) p.copy(detail = dotted(owner.agent, owner.label())) else p, mesh.nodeName(panelsNode)) { onPanel(p) }
                                }
                            }
                        }
                    }
                }
                item(key = "inset") { Spacer(Modifier.windowInsetsBottomHeight(WindowInsets.navigationBars)) }
            }
        }
    }
}

/**
 * TabEntry is a session in the overview: its agent and status, its name,
 * and what it shows now, the question it waits on, what was typed to it
 * and not sent, or the last it said. The one shown is a card that leads,
 * dark; the others are rows. When the session has Mako-spawned subagents
 * it shows their status dots, and what one of them waits on in its stead.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun TabEntry(
    mesh: Mesh, s: SessionInfo, kids: List<SessionInfo>, project: ProjectItem?, nodes: List<Node>, hero: Boolean, pinned: Boolean, canPin: Boolean,
    modifier: Modifier = Modifier, onClick: () -> Unit,
) {
    var menu by remember { mutableStateOf(false) }
    var renaming by remember { mutableStateOf(false) }
    var stopping by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    val act = actor()
    val waitingKid = remember(kids) { kids.filter { it.needsYou() }.maxByOrNull { it.waitingSince() } }
    val focus = if (s.needsYou()) s else (waitingKid ?: s)
    // What was typed and not sent shows in the last words' stead, as messengers have it.
    val draft = rememberDrafts()[s.nodeId, s.id].trim().replace(Regex("\\s+"), " ")
    val preview = rememberPreview(mesh, focus)
    val showDraft = draft.isNotEmpty() && !focus.needsYou()
    val draftLabel = stringResource(R.string.draft)
    val draftInk = if (hero) Color(0xFFFCA5A5) else MaterialTheme.colorScheme.error
    val words = if (showDraft) buildAnnotatedString {
        withStyle(SpanStyle(color = draftInk, fontWeight = FontWeight.Medium)) { append(draftLabel) }
        append(" ")
        append(draft)
    } else AnnotatedString(preview.text)
    val mono = if (preview.code && !showDraft) FontFamily.Monospace else null
    val meta = dotted(project?.tags?.get(s.id), s.agent.takeUnless { s.label().equals(it, true) }, ago(s.lastActive()))
    val hold = {
        haptic.performHapticFeedback(HapticFeedbackType.LongPress)
        menu = true
    }
    Box(modifier) {
        if (hero) Surface(
            shape = MakoShapes.Hero, color = MakoColors.hero, contentColor = MakoColors.onHero,
            shadowElevation = if (LocalMakoDark.current) 0.dp else 6.dp,
            modifier = Modifier.fillMaxWidth().clip(MakoShapes.Hero)
                .semantics { selected = true; role = Role.Button }
                .combinedClickable(onClick = onClick, onLongClick = hold),
        ) {
            Column(Modifier.padding(start = 18.dp, end = 6.dp, top = 8.dp, bottom = 16.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    StatusChip(focus.statusText(), focus.statusColor(), live = focus.hasActivePulse(), onDark = true)
                    Spacer(Modifier.width(8.dp))
                    Text(
                        stringResource(R.string.session_shown), style = MaterialTheme.typography.labelMedium, color = MakoColors.onHeroMuted,
                        maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f),
                    )
                    if (pinned) Icon(Icons.Outlined.PushPin, stringResource(R.string.pinned), Modifier.size(14.dp), tint = MakoColors.onHeroMuted)
                    IconButton(onClick = { menu = true }) {
                        Icon(Icons.Filled.MoreVert, stringResource(R.string.session_actions), Modifier.size(20.dp), tint = MakoColors.onHeroMuted)
                    }
                }
                Text(
                    s.label(), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.SemiBold,
                    maxLines = 2, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(end = 12.dp),
                )
                Text(
                    meta, style = MaterialTheme.typography.bodySmall.tabular(), color = MakoColors.onHeroMuted,
                    maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 2.dp, end = 12.dp),
                )
                if (words.isNotEmpty()) Text(
                    words, style = MaterialTheme.typography.bodyMedium, color = Color(0xFFD4D4D8), fontFamily = mono,
                    maxLines = 2, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 12.dp, end = 12.dp),
                )
                if (kids.isNotEmpty()) Row(
                    Modifier.padding(top = 10.dp, end = 12.dp),
                    verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    FamilyDotsPill(kids)
                    Text(
                        pluralStringResource(R.plurals.subagents_spawned_count, kids.size, kids.size),
                        style = MaterialTheme.typography.labelSmall.tabular(), color = MakoColors.onHeroMuted, maxLines = 1,
                    )
                }
            }
        } else Row(
            Modifier.fillMaxWidth()
                .semantics { role = Role.Button }
                .combinedClickable(onClick = onClick, onLongClick = hold)
                .heightIn(min = 66.dp).padding(start = 14.dp, top = 10.dp, bottom = 10.dp)
                .alpha(if (s.ended()) 0.7f else 1f),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            AgentAvatar(s.agent, agentColor(nodes, s.nodeId, s.agent), focus.statusColor().takeIf { !s.ended() }, size = 40.dp)
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        s.label(), style = MaterialTheme.typography.titleMedium,
                        fontWeight = if (focus.needsYou()) FontWeight.Bold else FontWeight.SemiBold,
                        maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f, fill = false),
                    )
                    if (pinned) Icon(
                        Icons.Outlined.PushPin, stringResource(R.string.pinned), Modifier.padding(start = 6.dp).size(14.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                    if (kids.isNotEmpty()) {
                        Spacer(Modifier.width(6.dp))
                        FamilyDotsPill(kids)
                    }
                }
                Text(
                    if (words.isNotEmpty()) words else AnnotatedString(meta),
                    style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, fontFamily = mono,
                    maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 2.dp),
                )
            }
            Spacer(Modifier.width(10.dp))
            Column(horizontalAlignment = Alignment.End, verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Text(ago(s.lastActive()), style = MaterialTheme.typography.labelSmall.tabular(), color = MaterialTheme.colorScheme.onSurfaceVariant)
                Text(
                    focus.statusText(), style = MaterialTheme.typography.labelSmall, maxLines = 1,
                    fontWeight = if (focus.needsYou() || focus.working()) FontWeight.SemiBold else FontWeight.Medium,
                    color = MakoColors.statusInk(focus.statusColor()),
                )
            }
            IconButton(onClick = { menu = true }, modifier = Modifier.padding(start = 2.dp, end = 2.dp).size(40.dp)) {
                Icon(Icons.Filled.MoreVert, stringResource(R.string.session_actions), Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
        Box(Modifier.align(Alignment.TopEnd)) {
            DropdownMenu(expanded = menu, onDismissRequest = { menu = false }) {
                DropdownMenuItem(text = { Text(stringResource(R.string.rename)) }, leadingIcon = { Icon(Icons.Outlined.Edit, null) },
                    onClick = { menu = false; renaming = true })
                if (canPin) DropdownMenuItem(text = { Text(stringResource(if (pinned) R.string.unpin else R.string.pin_to_top)) },
                    leadingIcon = { Icon(Icons.Outlined.PushPin, null) }, onClick = { menu = false; act { mesh.pinSession(s, !pinned) } })
                HorizontalDivider()
                if (s.state == "exited") DropdownMenuItem(text = { Text(stringResource(R.string.remove_from_list)) },
                    leadingIcon = { Icon(Icons.Outlined.DeleteOutline, null) }, onClick = { menu = false; act { mesh.closeSession(s) } })
                else DropdownMenuItem(
                    text = { Text(stringResource(R.string.stop_session_menu), color = MaterialTheme.colorScheme.error) },
                    leadingIcon = { Icon(Icons.Outlined.StopCircle, null, tint = MaterialTheme.colorScheme.error) },
                    onClick = { menu = false; stopping = true },
                )
            }
        }
    }
    if (renaming) RenameDialog(mesh, s, onDismiss = { renaming = false })
    if (stopping) StopDialog(s, onDismiss = { stopping = false }) { act { mesh.closeSession(s) } }
}

/** What a tab card shows of its session: words, and whether they are a command's. */
internal data class Preview(val text: String, val code: Boolean = false)

/** The last thing each session said, by its ID, with when, so that the overview asks again only after it says more. */
private val said = java.util.concurrent.ConcurrentHashMap<String, Pair<Long, String>>()

/**
 * What a tab's card shows: what it waits for you on, an approval's command
 * or a question, else the dialog in its terminal, else the last its agent
 * wrote, read once from its conversation and again only after it writes.
 */
@Composable
internal fun rememberPreview(mesh: Mesh, s: SessionInfo): Preview {
    val asks = when {
        s.asks() -> Preview(s.approval.getQuestions(0).question)
        s.plans() -> Preview(s.approval.detail.lineSequence().firstOrNull { it.isNotBlank() }.orEmpty().trimStart('#', ' '))
        s.hasApproval() -> Preview(s.approval.detail.ifEmpty { s.approval.tool }, code = true)
        s.hasDialog() -> Preview(s.dialog.text)
        else -> null
    }
    if (asks != null) return asks
    val stamp = maxOf(s.lastMessage.millis(), s.statusAt.millis())
    var text by remember(s.id) { mutableStateOf(said[s.id]?.second.orEmpty()) }
    LaunchedEffect(s.id, stamp) {
        if (s.caps and CAP_CHAT == 0) return@LaunchedEffect
        val known = said[s.id]
        if (known != null && known.first >= stamp) return@LaunchedEffect
        try {
            val chat = mesh.daemon.chat(ReadChat.newBuilder().setNodeId(s.nodeId).setSessionId(s.id).build())
            val last = chat.messagesList.lastOrNull { it.role != "tool" && it.tool.isEmpty() && it.text.isNotBlank() }
            // A link reads as its words, without where it leads.
            val words = last?.text.orEmpty().replace(Regex("\\[([^\\]]*)]\\([^)]*\\)"), "$1")
                .replace(Regex("[*_`#>]"), "").replace(Regex("\\s+"), " ").trim().take(240)
            said[s.id] = stamp to words
            text = words
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
        }
    }
    return Preview(text.ifEmpty { s.notice.body.ifEmpty { s.title } })
}
