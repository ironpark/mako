package dev.ironpark.mako.ui

import android.widget.Toast
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.Delete
import androidx.compose.material.icons.outlined.PlayArrow
import androidx.compose.material.icons.outlined.Refresh
import androidx.compose.material.icons.outlined.Schedule
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.RoutineAction
import dev.ironpark.mako.v2.RoutineRun
import dev.ironpark.mako.v2.Routines
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.view
import kotlinx.coroutines.CancellationException

/** Formats a routine's trigger summary string (cron schedule or forge trigger). */
internal fun routineTriggerSummary(
    routine: Routine,
    cronFallback: String,
    prLabel: String,
    ciLabel: String,
): String = when (routine.trigger) {
    "cron" -> routine.schedule.ifEmpty { cronFallback }
    "forge_pr_opened" -> prLabel
    "forge_ci_failed" -> ciLabel
    else -> routine.trigger
}

internal val ROUTINE_TRIGGERS = listOf("cron", "forge_pr_opened", "forge_ci_failed")
internal val ROUTINE_CRON_PRESETS = listOf("@hourly", "@daily", "@weekly", "@every 30m")

/** Builds selectable `agent` / `agent:profile` specs for routines on [node]. */
internal fun routineAgentOptions(node: Node?): List<String> {
    val out = mutableListOf<String>()
    node?.agentsList?.forEach { ag ->
        if (ag.name.isNotEmpty() && ag.name != "shell") {
            if (ag.name !in out) out += ag.name
            ag.profilesList.forEach { p ->
                val spec = "${ag.name}:$p"
                if (spec !in out) out += spec
            }
        }
    }
    return out
}

/**
 * Validates and builds a [Routine] spec for `RoutineAction(op="add")`.
 * Returns null if required fields (name, project, prompt, or cron schedule) are blank.
 */
internal fun buildRoutineSpec(
    name: String,
    trigger: String,
    schedule: String,
    project: String,
    agent: String,
    prompt: String,
    worktree: Boolean,
    enabled: Boolean = true,
): Routine? {
    val cleanName = name.trim()
    val cleanTrigger = trigger.trim().ifEmpty { "cron" }
    val cleanSchedule = if (cleanTrigger == "cron") schedule.trim() else ""
    val cleanProject = project.trim()
    val cleanAgent = agent.trim()
    val cleanPrompt = prompt.trim()
    if (cleanName.isEmpty() || cleanProject.isEmpty() || cleanPrompt.isEmpty()) return null
    if (cleanTrigger == "cron" && cleanSchedule.isEmpty()) return null
    return Routine.newBuilder()
        .setName(cleanName)
        .setEnabled(enabled)
        .setTrigger(cleanTrigger)
        .setSchedule(cleanSchedule)
        .setProject(cleanProject)
        .setAgent(cleanAgent)
        .setWorktree(worktree)
        .setPrompt(cleanPrompt)
        .build()
}

/**
 * RoutinesScreen lists scheduled (cron) and Forge-triggered routines on a node
 * (protocol revision 53+), lets the user toggle them on/off or trigger an
 * immediate run, and inspects recent run history.
 */
@OptIn(ExperimentalMaterial3Api::class, ExperimentalLayoutApi::class)
@Composable
internal fun RoutinesScreen(
    mesh: Mesh,
    initialNode: String = "",
    onBack: () -> Unit,
    onOpenSession: (SessionInfo) -> Unit,
) {
    val nodes by mesh.nodes.collectAsState()
    val sessions by mesh.sessions.collectAsState()
    val workspace by mesh.workspace.collectAsState()
    val capable = remember(nodes) {
        nodes.filter { it.trustsUs && it.revision >= Mesh.REVISION_ROUTINES }
    }
    var selectedNodeId by rememberSaveable {
        mutableStateOf(
            initialNode.takeIf { id -> id.isNotEmpty() && capable.any { it.id == id } }
                ?: capable.firstOrNull()?.id.orEmpty(),
        )
    }
    val node = capable.firstOrNull { it.id == selectedNodeId } ?: capable.firstOrNull()
    if (node != null && node.id != selectedNodeId) selectedNodeId = node.id

    var data by remember(node?.id) { mutableStateOf<Routines?>(null) }
    var loading by remember(node?.id) { mutableStateOf(false) }
    var busy by remember(node?.id) { mutableStateOf(false) }
    var error by remember(node?.id) { mutableStateOf("") }
    var refreshNonce by remember(node?.id) { mutableIntStateOf(0) }
    var creating by remember(node?.id) { mutableStateOf(false) }
    var deleting by remember(node?.id) { mutableStateOf<Routine?>(null) }
    val act = actor()
    val context = LocalContext.current
    val resources = LocalResources.current

    val projectSuggestions = remember(node?.id, sessions, workspace, data) {
        val list = linkedSetOf<String>()
        val targetId = node?.id.orEmpty()
        sessions.filter { it.nodeId == targetId && it.project.isNotEmpty() }.forEach { list += it.project }
        data?.routinesList.orEmpty().filter { it.project.isNotEmpty() }.forEach { list += it.project }
        workspace.state.view().projects.forEach { p ->
            p.roots.forEach { root ->
                root.locations.filter { it.node == targetId && it.path.isNotEmpty() }.forEach { list += it.path }
            }
        }
        list.toList().take(8)
    }

    LaunchedEffect(node?.id, refreshNonce) {
        val target = node ?: return@LaunchedEffect
        loading = true
        error = ""
        try {
            data = mesh.listRoutines(target.id, runs = 20)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            error = e.message ?: e.toString()
        } finally {
            loading = false
        }
    }

    fun performAction(op: String, routineId: String, onDone: (Routines) -> Unit = {}) {
        val target = node ?: return
        if (busy) return
        busy = true
        act {
            try {
                val res = mesh.routineAction(
                    RoutineAction.newBuilder()
                        .setNodeId(target.id)
                        .setOp(op)
                        .setRoutine(routineId)
                        .setRuns(20)
                        .build(),
                )
                data = res
                error = ""
                onDone(res)
            } finally {
                busy = false
            }
        }
    }

    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Column {
                        Text(stringResource(R.string.routines), maxLines = 1, overflow = TextOverflow.Ellipsis)
                        if (node != null) {
                            Text(
                                node.name,
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis,
                            )
                        }
                    }
                },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.back))
                    }
                },
                actions = {
                    if (node != null) {
                        IconButton(enabled = !busy, onClick = { creating = true }) {
                            Icon(Icons.Filled.Add, stringResource(R.string.routine_create))
                        }
                        IconButton(enabled = !loading && !busy, onClick = { refreshNonce++ }) {
                            Icon(Icons.Outlined.Refresh, stringResource(R.string.refresh))
                        }
                    }
                },
            )
        },
    ) { pad ->
        Box(Modifier.fillMaxSize().padding(pad)) {
            when {
                node == null -> Message(
                    stringResource(R.string.routines),
                    stringResource(R.string.routines_unsupported),
                    icon = Icons.Outlined.Schedule,
                )
                data == null && loading -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                    CircularProgressIndicator()
                }
                data == null && error.isNotEmpty() -> Message(
                    stringResource(R.string.routines),
                    error,
                    action = stringResource(R.string.retry),
                    onAction = { refreshNonce++ },
                    icon = Icons.Outlined.CloudOff,
                )
                else -> PullToRefreshBox(
                    isRefreshing = loading,
                    onRefresh = { refreshNonce++ },
                    modifier = Modifier.fillMaxSize(),
                ) {
                    val routines = data?.routinesList.orEmpty()
                    val runs = data?.runsList.orEmpty()
                    LazyColumn(
                        Modifier.fillMaxSize(),
                        contentPadding = PaddingValues(horizontal = 16.dp, vertical = 12.dp),
                        verticalArrangement = Arrangement.spacedBy(10.dp),
                    ) {
                        if (capable.size > 1) {
                            item(key = "nodes") {
                                FlowRow(
                                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                                    verticalArrangement = Arrangement.spacedBy(4.dp),
                                ) {
                                    for (n in capable) {
                                        FilterChip(
                                            selected = n.id == node.id,
                                            onClick = { selectedNodeId = n.id },
                                            label = { Text(n.name) },
                                        )
                                    }
                                }
                            }
                        }
                        if (error.isNotEmpty()) {
                            item(key = "err") {
                                Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                            }
                        }
                        if (routines.isEmpty()) {
                            item(key = "empty") {
                                EmptyState(
                                    stringResource(R.string.routines_empty),
                                    stringResource(R.string.routines_empty_body),
                                    icon = Icons.Outlined.Schedule,
                                    modifier = Modifier.fillMaxWidth().padding(vertical = 32.dp),
                                )
                            }
                        } else {
                            items(routines, key = { "r:${it.id}" }) { r ->
                                RoutineCard(
                                    routine = r,
                                    busy = busy,
                                    onToggle = { enable ->
                                        performAction(if (enable) "enable" else "disable", r.id)
                                    },
                                    onRunNow = {
                                        performAction("run", r.id) { res ->
                                            Toast.makeText(
                                                context,
                                                resources.getString(R.string.routine_started, r.name),
                                                Toast.LENGTH_SHORT,
                                            ).show()
                                            if (res.hasSession() && res.session.id.isNotEmpty()) {
                                                onOpenSession(res.session)
                                            }
                                        }
                                    },
                                    onDelete = { deleting = r },
                                )
                            }
                        }
                        if (data?.runsError?.isNotEmpty() == true) {
                            item(key = "runs-err") {
                                Text(
                                    data?.runsError.orEmpty(),
                                    style = MaterialTheme.typography.bodySmall,
                                    color = MaterialTheme.colorScheme.error,
                                )
                            }
                        }
                        if (runs.isNotEmpty()) {
                            item(key = "runs-head") {
                                SectionLabel(
                                    stringResource(R.string.routines_recent_runs),
                                    Modifier.padding(top = 8.dp),
                                )
                            }
                            items(runs, key = { "run:${it.id}" }) { run ->
                                val liveSession = sessions.firstOrNull { it.id == run.sessionId }
                                RoutineRunRow(
                                    run = run,
                                    onClick = liveSession?.let { s -> { onOpenSession(s) } },
                                )
                            }
                        }
                    }
                }
            }
        }
    }

    if (creating && node != null) {
        CreateRoutineDialog(
            node = node,
            projectSuggestions = projectSuggestions,
            busy = busy,
            onDismiss = { if (!busy) creating = false },
            onCreate = { spec ->
                busy = true
                act {
                    try {
                        val res = mesh.routineAction(
                            RoutineAction.newBuilder()
                                .setNodeId(node.id)
                                .setOp("add")
                                .setSpec(spec)
                                .setRuns(20)
                                .build(),
                        )
                        data = res
                        error = ""
                        creating = false
                        Toast.makeText(
                            context,
                            resources.getString(R.string.routine_created, spec.name),
                            Toast.LENGTH_SHORT,
                        ).show()
                    } finally {
                        busy = false
                    }
                }
            },
        )
    }

    val pendingDelete = deleting
    if (pendingDelete != null) {
        AlertDialog(
            onDismissRequest = { if (!busy) deleting = null },
            icon = { Icon(Icons.Outlined.Delete, null, tint = MaterialTheme.colorScheme.error) },
            title = { Text(stringResource(R.string.routine_delete_title)) },
            text = {
                Text(stringResource(R.string.routine_delete_body, pendingDelete.name.ifEmpty { pendingDelete.id }))
            },
            confirmButton = {
                Button(
                    enabled = !busy,
                    colors = ButtonDefaults.buttonColors(
                        containerColor = MaterialTheme.colorScheme.error,
                        contentColor = MaterialTheme.colorScheme.onError,
                    ),
                    onClick = {
                        val target = pendingDelete
                        deleting = null
                        performAction("remove", target.id) {
                            Toast.makeText(
                                context,
                                resources.getString(R.string.routine_deleted, target.name.ifEmpty { target.id }),
                                Toast.LENGTH_SHORT,
                            ).show()
                        }
                    },
                ) { Text(stringResource(R.string.routine_delete_confirm)) }
            },
            dismissButton = {
                TextButton(enabled = !busy, onClick = { deleting = null }) {
                    Text(stringResource(R.string.cancel))
                }
            },
        )
    }
}

@Composable
private fun RoutineCard(
    routine: Routine,
    busy: Boolean,
    onToggle: (Boolean) -> Unit,
    onRunNow: () -> Unit,
    onDelete: () -> Unit,
) {
    val triggerText = routineTriggerSummary(
        routine = routine,
        cronFallback = stringResource(R.string.routine_trigger_cron),
        prLabel = stringResource(R.string.routine_trigger_pr),
        ciLabel = stringResource(R.string.routine_trigger_ci),
    )
    Surface(
        shape = RoundedCornerShape(16.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
        modifier = Modifier.fillMaxWidth(),
    ) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Dot(if (routine.enabled) StatusColors.Done else StatusColors.Idle, size = 8.dp)
                Column(Modifier.weight(1f)) {
                    Text(
                        routine.name.ifEmpty { routine.id },
                        style = MaterialTheme.typography.titleMedium,
                        fontWeight = FontWeight.SemiBold,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                    Text(
                        dotted(triggerText, routine.agent, baseName(routine.project)),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
                Switch(
                    checked = routine.enabled,
                    onCheckedChange = onToggle,
                    enabled = !busy,
                )
            }
            if (routine.prompt.isNotBlank()) {
                Text(
                    routine.prompt.lineSequence().firstOrNull { it.isNotBlank() }?.trim().orEmpty(),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            HorizontalDivider(color = MakoColors.subtleDivider)
            Row(
                Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                IconButton(enabled = !busy, onClick = onDelete) {
                    Icon(
                        Icons.Outlined.Delete,
                        contentDescription = stringResource(R.string.routine_delete_title),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                FilledTonalButton(
                    onClick = onRunNow,
                    enabled = !busy,
                    contentPadding = PaddingValues(horizontal = 12.dp, vertical = 6.dp),
                ) {
                    Icon(Icons.Outlined.PlayArrow, null, Modifier.size(16.dp))
                    Spacer(Modifier.width(4.dp))
                    Text(stringResource(R.string.routine_run_now))
                }
            }
        }
    }
}

@Composable
private fun RoutineRunRow(
    run: RoutineRun,
    onClick: (() -> Unit)?,
) {
    val statusColor = when (run.status) {
        "started" -> StatusColors.Done
        "error" -> StatusColors.Approval
        else -> StatusColors.Waiting
    }
    Surface(
        shape = RoundedCornerShape(12.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
        modifier = Modifier
            .fillMaxWidth()
            .then(if (onClick != null) Modifier.clickable(onClick = onClick) else Modifier),
    ) {
        Column(Modifier.padding(horizontal = 12.dp, vertical = 10.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Dot(statusColor, size = 7.dp)
                Text(
                    run.routineName.ifEmpty { run.routineId },
                    style = MaterialTheme.typography.labelLarge,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f),
                )
                if (run.hasStarted()) {
                    Text(
                        ago(run.started.millis()),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
            Text(
                dotted(run.status, run.trigger, run.sessionId.take(8).takeIf { it.isNotEmpty() }),
                style = MaterialTheme.typography.labelSmall,
                fontFamily = FontFamily.Monospace,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            if (run.error.isNotEmpty()) {
                Text(
                    run.error,
                    style = MaterialTheme.typography.bodySmall,
                    color = if (run.status == "error") MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun CreateRoutineDialog(
    node: Node,
    projectSuggestions: List<String>,
    busy: Boolean,
    onDismiss: () -> Unit,
    onCreate: (Routine) -> Unit,
) {
    val agentOptions = remember(node) { routineAgentOptions(node) }
    var name by remember { mutableStateOf("") }
    var trigger by remember { mutableStateOf("cron") }
    var schedule by remember { mutableStateOf("@daily") }
    var project by remember { mutableStateOf(projectSuggestions.firstOrNull().orEmpty()) }
    var agent by remember { mutableStateOf(agentOptions.firstOrNull().orEmpty()) }
    var prompt by remember { mutableStateOf("") }
    var worktree by remember { mutableStateOf(false) }

    val spec = remember(name, trigger, schedule, project, agent, prompt, worktree) {
        buildRoutineSpec(
            name = name,
            trigger = trigger,
            schedule = schedule,
            project = project,
            agent = agent,
            prompt = prompt,
            worktree = worktree,
        )
    }

    AlertDialog(
        onDismissRequest = onDismiss,
        icon = { Icon(Icons.Outlined.Schedule, null) },
        title = { Text(stringResource(R.string.routine_create)) },
        text = {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                OutlinedTextField(
                    value = name,
                    onValueChange = { name = it },
                    label = { Text(stringResource(R.string.routine_name_label)) },
                    placeholder = { Text(stringResource(R.string.routine_name_hint)) },
                    singleLine = true,
                    enabled = !busy,
                    modifier = Modifier.fillMaxWidth(),
                )
                Text(
                    stringResource(R.string.routine_trigger_label),
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                )
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                    verticalArrangement = Arrangement.spacedBy(4.dp),
                ) {
                    ROUTINE_TRIGGERS.forEach { trig ->
                        val label = when (trig) {
                            "cron" -> stringResource(R.string.routine_trigger_cron)
                            "forge_pr_opened" -> stringResource(R.string.routine_trigger_pr)
                            "forge_ci_failed" -> stringResource(R.string.routine_trigger_ci)
                            else -> trig
                        }
                        FilterChip(
                            selected = trigger == trig,
                            onClick = { if (!busy) trigger = trig },
                            label = { Text(label) },
                        )
                    }
                }
                if (trigger == "cron") {
                    OutlinedTextField(
                        value = schedule,
                        onValueChange = { schedule = it },
                        label = { Text(stringResource(R.string.routine_schedule_label)) },
                        placeholder = { Text("@daily") },
                        singleLine = true,
                        enabled = !busy,
                        modifier = Modifier.fillMaxWidth(),
                    )
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalArrangement = Arrangement.spacedBy(4.dp),
                    ) {
                        ROUTINE_CRON_PRESETS.forEach { preset ->
                            FilterChip(
                                selected = schedule.trim() == preset,
                                onClick = { if (!busy) schedule = preset },
                                label = { Text(preset, fontFamily = FontFamily.Monospace) },
                            )
                        }
                    }
                }
                OutlinedTextField(
                    value = project,
                    onValueChange = { project = it },
                    label = { Text(stringResource(R.string.routine_project_label)) },
                    placeholder = { Text("/path/to/repo") },
                    singleLine = true,
                    enabled = !busy,
                    modifier = Modifier.fillMaxWidth(),
                )
                if (projectSuggestions.isNotEmpty()) {
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalArrangement = Arrangement.spacedBy(4.dp),
                    ) {
                        projectSuggestions.forEach { path ->
                            FilterChip(
                                selected = project == path,
                                onClick = { if (!busy) project = path },
                                label = {
                                    Text(
                                        baseName(path),
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis,
                                    )
                                },
                            )
                        }
                    }
                }
                if (agentOptions.isNotEmpty()) {
                    Text(
                        stringResource(R.string.routine_agent_label),
                        style = MaterialTheme.typography.labelLarge,
                        fontWeight = FontWeight.SemiBold,
                    )
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalArrangement = Arrangement.spacedBy(4.dp),
                    ) {
                        agentOptions.forEach { opt ->
                            FilterChip(
                                selected = agent == opt,
                                onClick = { if (!busy) agent = opt },
                                label = { Text(opt) },
                            )
                        }
                    }
                } else {
                    OutlinedTextField(
                        value = agent,
                        onValueChange = { agent = it },
                        label = { Text(stringResource(R.string.routine_agent_label)) },
                        singleLine = true,
                        enabled = !busy,
                        modifier = Modifier.fillMaxWidth(),
                    )
                }
                OutlinedTextField(
                    value = prompt,
                    onValueChange = { prompt = it },
                    label = { Text(stringResource(R.string.routine_prompt_label)) },
                    placeholder = { Text(stringResource(R.string.routine_prompt_hint)) },
                    minLines = 3,
                    maxLines = 6,
                    enabled = !busy,
                    modifier = Modifier.fillMaxWidth(),
                )
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable(enabled = !busy) { worktree = !worktree },
                ) {
                    Checkbox(
                        checked = worktree,
                        onCheckedChange = { worktree = it },
                        enabled = !busy,
                    )
                    Text(
                        stringResource(R.string.routine_worktree_label),
                        style = MaterialTheme.typography.bodyMedium,
                    )
                }
            }
        },
        confirmButton = {
            Button(
                enabled = !busy && spec != null,
                onClick = { spec?.let(onCreate) },
            ) {
                if (busy) {
                    CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                } else {
                    Text(stringResource(R.string.routine_create_confirm))
                }
            }
        },
        dismissButton = {
            TextButton(enabled = !busy, onClick = onDismiss) {
                Text(stringResource(R.string.cancel))
            }
        },
    )
}
