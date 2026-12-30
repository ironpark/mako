package dev.ironpark.mako.ui

import android.widget.Toast
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.repeatOnLifecycle
import com.mikepenz.markdown.model.State
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SessionProcess
import java.util.Locale
import kotlin.math.min
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

internal fun formatRssBytes(bytes: Long): String {
    if (bytes <= 0L) return "0 MB"
    val mb = bytes.toDouble() / (1024.0 * 1024.0)
    return if (mb >= 1024.0) String.format(Locale.US, "%.1f GB", mb / 1024.0)
    else if (mb >= 10.0) String.format(Locale.US, "%.0f MB", mb)
    else String.format(Locale.US, "%.1f MB", mb)
}

internal fun formatCpuPercent(cpu: Double): String =
    if (cpu < 0.05) "0%" else String.format(Locale.US, "%.1f%%", cpu)

/**
 * Sonar-style session process inspector (`ListSessionProcesses` / `KillSessionProcess`,
 * revision 84) displaying live OS processes spawned under a session with CPU/RSS
 * stats and one-tap termination for non-leader child processes.
 */
@Composable
internal fun SessionProcessesDialog(
    mesh: Mesh,
    session: SessionInfo,
    onDismiss: () -> Unit,
) {
    val scope = rememberCoroutineScope()
    val resources = LocalResources.current
    val context = LocalContext.current
    var processes by remember { mutableStateOf<List<SessionProcess>>(emptyList()) }
    var supported by remember { mutableStateOf(true) }
    var loading by remember { mutableStateOf(true) }
    var error by remember { mutableStateOf<String?>(null) }
    var killingPid by remember { mutableStateOf<Int?>(null) }

    suspend fun refresh() {
        try {
            val res = mesh.listSessionProcesses(session)
            supported = res.supported
            processes = res.sessionsList.firstOrNull { it.sessionId == session.id }?.processesList
                ?: res.sessionsList.firstOrNull()?.processesList.orEmpty()
            error = null
        } catch (e: CancellationException) {
            throw e
        } catch (e: Throwable) {
            error = e.message.orEmpty().ifBlank { e.javaClass.simpleName }
        } finally {
            loading = false
        }
    }

    val lifecycle = LocalLifecycleOwner.current
    LaunchedEffect(lifecycle, session.nodeId, session.id) {
        lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            while (true) {
                refresh()
                delay(3_000L)
            }
        }
    }

    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false),
    ) {
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.surface) {
            Column(Modifier.fillMaxSize().safeDrawingPadding()) {
                Row(
                    Modifier.fillMaxWidth().heightIn(min = 56.dp).padding(horizontal = 4.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    IconButton(onClick = onDismiss) {
                        Icon(MakoIcons.Close, stringResource(R.string.close))
                    }
                    Column(Modifier.weight(1f)) {
                        Text(stringResource(R.string.processes_title), style = MaterialTheme.typography.titleMedium)
                        Text(
                            session.name.ifBlank { session.agent },
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                    IconButton(onClick = { scope.launch { loading = true; refresh() } }) {
                        Icon(MakoIcons.Refresh, stringResource(R.string.retry))
                    }
                }
                HorizontalDivider(color = MakoColors.hairline)
                when {
                    loading && processes.isEmpty() -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                        CircularProgressIndicator()
                    }
                    error != null && processes.isEmpty() -> Message(
                        stringResource(R.string.processes_load_failed),
                        error.orEmpty(),
                        stringResource(R.string.retry),
                        { scope.launch { loading = true; refresh() } },
                        icon = MakoIcons.Cpu,
                    )
                    !supported -> Message(
                        stringResource(R.string.processes_unsupported),
                        stringResource(R.string.processes_unsupported_body),
                        icon = MakoIcons.Cpu,
                    )
                    processes.isEmpty() -> Message(
                        stringResource(R.string.processes_empty),
                        stringResource(R.string.processes_empty_body),
                        icon = MakoIcons.Cpu,
                    )
                    else -> LazyColumn(
                        contentPadding = PaddingValues(16.dp),
                        verticalArrangement = Arrangement.spacedBy(10.dp),
                    ) {
                        items(processes, key = { it.pid }) { proc ->
                            Surface(
                                color = MaterialTheme.colorScheme.surfaceContainerLow,
                                shape = RoundedCornerShape(14.dp),
                                modifier = Modifier.fillMaxWidth(),
                            ) {
                                Row(
                                    Modifier.padding(12.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                    horizontalArrangement = Arrangement.spacedBy(10.dp),
                                ) {
                                    Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                                        Row(
                                            verticalAlignment = Alignment.CenterVertically,
                                            horizontalArrangement = Arrangement.spacedBy(6.dp),
                                        ) {
                                            Text(
                                                proc.name.ifBlank { "pid ${proc.pid}" },
                                                style = MaterialTheme.typography.labelLarge,
                                                fontWeight = FontWeight.SemiBold,
                                                maxLines = 1,
                                                overflow = TextOverflow.Ellipsis,
                                            )
                                            Surface(
                                                color = MaterialTheme.colorScheme.surfaceContainerHigh,
                                                shape = CircleShape,
                                            ) {
                                                Text(
                                                    "PID ${proc.pid}",
                                                    style = MaterialTheme.typography.labelSmall.tabular(),
                                                    fontFamily = MonoFamily,
                                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                                    modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                                                )
                                            }
                                            if (proc.leader) {
                                                Surface(
                                                    color = MaterialTheme.colorScheme.secondaryContainer,
                                                    shape = CircleShape,
                                                ) {
                                                    Text(
                                                        stringResource(R.string.process_leader),
                                                        style = MaterialTheme.typography.labelSmall,
                                                        color = MaterialTheme.colorScheme.onSecondaryContainer,
                                                        modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                                                    )
                                                }
                                            }
                                        }
                                        if (proc.command.isNotBlank()) {
                                            Text(
                                                proc.command,
                                                style = MaterialTheme.typography.bodySmall,
                                                fontFamily = MonoFamily,
                                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                                maxLines = 2,
                                                overflow = TextOverflow.Ellipsis,
                                            )
                                        }
                                        Text(
                                            dotted(
                                                "CPU ${formatCpuPercent(proc.cpu)}",
                                                "RSS ${formatRssBytes(proc.rss)}",
                                            ),
                                            style = MaterialTheme.typography.labelSmall.tabular(),
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                    if (!proc.leader) {
                                        val killing = killingPid == proc.pid
                                        IconButton(
                                            enabled = killingPid == null,
                                            onClick = {
                                                killingPid = proc.pid
                                                scope.launch {
                                                    try {
                                                        mesh.killSessionProcess(session, proc.pid)
                                                        Toast.makeText(
                                                            context,
                                                            resources.getString(R.string.process_stopped, proc.pid),
                                                            Toast.LENGTH_SHORT,
                                                        ).show()
                                                        refresh()
                                                    } catch (e: Throwable) {
                                                        Toast.makeText(
                                                            context,
                                                            e.message.orEmpty().ifBlank { e.javaClass.simpleName },
                                                            Toast.LENGTH_SHORT,
                                                        ).show()
                                                    } finally {
                                                        killingPid = null
                                                    }
                                                }
                                            },
                                        ) {
                                            if (killing) CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                                            else Icon(
                                                MakoIcons.Stop,
                                                stringResource(R.string.process_stop),
                                                tint = MaterialTheme.colorScheme.error,
                                            )
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}
