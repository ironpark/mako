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
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.PlayArrow
import androidx.compose.material.icons.outlined.Refresh
import androidx.compose.material.icons.outlined.Schedule
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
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
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.RoutineAction
import dev.ironpark.mako.v2.RoutineRun
import dev.ironpark.mako.v2.Routines
import dev.ironpark.mako.v2.SessionInfo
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
    val act = actor()
    val context = LocalContext.current
    val resources = LocalResources.current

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
}

@Composable
private fun RoutineCard(
    routine: Routine,
    busy: Boolean,
    onToggle: (Boolean) -> Unit,
    onRunNow: () -> Unit,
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
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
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
