package dev.ironpark.mako.ui

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.Usage

/**
 * HomeSearch finds a session, a project, a routine or a place of the app by
 * any of its words, over whichever tab it was asked from.
 */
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
    val focus = remember { FocusRequester() }
    var allRoutines by remember(nodes) { mutableStateOf<List<QuickRoutineHit>>(emptyList()) }

    val routineNodes = remember(nodes) {
        nodes.filter { it.hasSessionRoute() && it.revision >= Mesh.REVISION_ROUTINES }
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
        nodes.firstOrNull { it.hasSessionRoute() && it.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND }?.id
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

    // Nothing asked for yet: what was last open is the likeliest.
    val asked = query.isNotBlank()
    val shownSessions = if (asked) sessionHits else remember(projects) {
        sessionHits.filter { it.session?.state != "exited" }.sortedByDescending { it.session!!.lastActive() }.take(4)
    }
    val shownRoutines = if (asked && onRoutines != null) routineHits else emptyList()
    val shownActions = if (asked) actionHits else emptyList()

    BackHandler(onBack = onClose)
    Scaffold(containerColor = MaterialTheme.colorScheme.surface) { padding ->
        Column(Modifier.fillMaxSize().padding(padding).consumeWindowInsets(padding).imePadding()) {
            MakoField(
                query, { query = it }, stringResource(R.string.search_home),
                Modifier.padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 8.dp, bottom = 4.dp).focusRequester(focus),
                leading = { Icon(MakoIcons.Search, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant) },
                trailing = {
                    if (query.isNotEmpty()) ClearButton { query = "" }
                    Text(
                        stringResource(R.string.cancel), style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.clip(CircleShape).clickable(role = Role.Button, onClick = onClose).padding(horizontal = 4.dp, vertical = 2.dp),
                    )
                },
            )
            LaunchedEffect(Unit) { focus.requestFocus() }
            key(query) {
                LazyColumn(contentPadding = PaddingValues(bottom = 24.dp)) {
                    if (shownSessions.isNotEmpty()) item(key = "hdr-sessions") {
                        ListHeading(stringResource(if (asked) R.string.sessions else R.string.recent_sessions))
                    }
                    itemsIndexed(shownSessions, key = { _, hit -> "s:${hit.session!!.nodeId}/${hit.session.id}" }) { i, hit ->
                        SessionRow(mesh, nodes, hit.session!!, hit.project, onClick = { onProject(hit.project, hit.session.id) }, Modifier.lineAbove(i > 0))
                    }
                    if (projectHits.isNotEmpty()) item(key = "hdr-projects") { ListHeading(stringResource(R.string.projects)) }
                    itemsIndexed(projectHits, key = { _, hit -> "p:${hit.project.key}" }) { i, hit ->
                        ProjectRow(mesh, hit.project, { onProject(hit.project, null) }, Modifier.lineAbove(i > 0))
                    }
                    if (shownRoutines.isNotEmpty()) item(key = "hdr-routines") { ListHeading(stringResource(R.string.routines)) }
                    itemsIndexed(shownRoutines, key = { _, hit -> "rt:${hit.nodeId}/${hit.routine.id}" }) { i, hit ->
                        ActionRow(
                            MakoIcons.Routine, hit.routine.name.ifEmpty { hit.routine.id },
                            dotted(
                                hit.routine.schedule.ifBlank { hit.routine.trigger }, hit.routine.agent, baseName(hit.routine.project),
                                hit.nodeName.takeIf { routineNodes.size > 1 },
                            ),
                            Modifier.lineAbove(i > 0, ActionInset), opens = true,
                        ) { onRoutines?.invoke(hit.nodeId) }
                    }
                    if (shownActions.isNotEmpty()) item(key = "hdr-actions") { ListHeading(stringResource(R.string.search_scope_actions)) }
                    itemsIndexed(shownActions, key = { _, a -> "act:${a.id}" }) { i, action ->
                        val (label, icon, click) = when (action.id) {
                            "new" -> Triple(newLabel, MakoIcons.Plus) { onNew?.invoke() ?: Unit }
                            "routines" -> Triple(routinesLabel, MakoIcons.Routine) { defaultRoutineNode?.let { onRoutines?.invoke(it) }; Unit }
                            "usage" -> Triple(usageLabel, MakoIcons.Usage) { usageNode?.let { onUsage?.invoke(it) }; Unit }
                            "panels" -> Triple(panelsLabel, MakoIcons.Panel) { panelsNode?.let { onPanels?.invoke(it) }; Unit }
                            "mesh" -> Triple(devicesLabel, MakoIcons.Computer) { onMesh?.invoke() ?: Unit }
                            else -> Triple(settingsLabel, MakoIcons.Settings) { onSettings?.invoke() ?: Unit }
                        }
                        ActionRow(icon, label, modifier = Modifier.lineAbove(i > 0, ActionInset), opens = true, onClick = click)
                    }
                    if (shownSessions.isEmpty() && projectHits.isEmpty() && shownRoutines.isEmpty() && shownActions.isEmpty()) item(key = "none") {
                        Text(stringResource(R.string.search_home_empty), Modifier.padding(24.dp), color = MakoColors.faint)
                    }
                }
            }
        }
    }
}
