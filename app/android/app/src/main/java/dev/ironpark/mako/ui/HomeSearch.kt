package dev.ironpark.mako.ui

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.outlined.Analytics
import androidx.compose.material.icons.outlined.Dashboard
import androidx.compose.material.icons.outlined.Devices
import androidx.compose.material.icons.outlined.Schedule
import androidx.compose.material.icons.outlined.Settings
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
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
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Routines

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
                                Dot(if (hit.routine.enabled) StatusColors.Good else StatusColors.Idle, size = 8.dp)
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
                            ProjectRow(mesh, hit.project, nodes.size > 1, { onProject(hit.project, null) })
                        }
                    }
                    if (shownSessions.isNotEmpty()) {
                        if (scope == QuickSearchScope.All) {
                            item(key = "hdr-sessions") {
                                SectionLabel(stringResource(R.string.search_scope_sessions), Modifier.padding(horizontal = 16.dp, vertical = 8.dp))
                            }
                        }
                        itemsIndexed(shownSessions, key = { _, hit -> "s:${hit.session!!.nodeId}/${hit.session.id}" }) { _, hit ->
                            SessionRow(mesh, nodes, hit.session!!, hit.project, onClick = { onProject(hit.project, hit.session.id) }, saying = false)
                        }
                    }
                }
            }
        }
    }
}
