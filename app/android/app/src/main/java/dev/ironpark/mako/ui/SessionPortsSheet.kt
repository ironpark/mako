package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.OpenInNew
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SessionListeningPort
import kotlin.math.max
import kotlin.math.min
import kotlinx.coroutines.CancellationException

/**
 * Resolves the target URL to open for a detected [SessionListeningPort].
 * Uses the terminal-matched URL when valid http/https; otherwise synthesizes
 * an `http://127.0.0.1:<port>` loopback URL for automatic tunnel forwarding.
 */
internal fun sessionPortUrl(port: SessionListeningPort): String {
    val raw = port.url.trim()
    if (raw.isNotEmpty() && isAllowedBrowserUrl(raw)) return raw
    val host = port.host.trim().let { h ->
        when {
            h.isEmpty() || h == "0.0.0.0" || h == "::" || h == "*" || h == "[::]" -> "127.0.0.1"
            ':' in h && !h.startsWith("[") -> "[$h]"
            else -> h
        }
    }
    return "http://$host:${port.port}"
}

/**
 * Deduplicates detected ports by port number, preferring entries with a detected
 * URL or process name, ordered ascending by port number.
 */
internal fun dedupeSessionPorts(ports: List<SessionListeningPort>): List<SessionListeningPort> {
    val best = LinkedHashMap<Int, SessionListeningPort>()
    for (p in ports) {
        if (p.port !in 1..65535) continue
        val prev = best[p.port]
        if (prev == null) {
            best[p.port] = p
        } else {
            val prevScore = (if (prev.url.isNotBlank()) 2 else 0) + (if (prev.process.isNotBlank()) 1 else 0)
            val nextScore = (if (p.url.isNotBlank()) 2 else 0) + (if (p.process.isNotBlank()) 1 else 0)
            if (nextScore > prevScore) best[p.port] = p
        }
    }
    return best.values.sortedBy { it.port }
}

/**
 * Dialog inspecting listening TCP ports detected for a running session
 * (`DetectSessionPorts`, revision 89) with one-tap preview inside the
 * tunneled in-app WebView browser.
 */
@Composable
internal fun SessionPortsDialog(
    mesh: Mesh,
    session: SessionInfo,
    onOpenUrl: (String, String) -> Unit,
    onDismiss: () -> Unit,
) {
    var ports by remember(session.id) { mutableStateOf<List<SessionListeningPort>>(emptyList()) }
    var loading by remember(session.id) { mutableStateOf(true) }
    var error by remember(session.id) { mutableStateOf("") }
    var refreshNonce by remember(session.id) { mutableIntStateOf(0) }

    LaunchedEffect(session.nodeId, session.id, refreshNonce) {
        loading = true
        error = ""
        try {
            val res = mesh.detectSessionPorts(session)
            ports = dedupeSessionPorts(res.portsList)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Throwable) {
            error = e.message.orEmpty().ifBlank { e.javaClass.simpleName }
        } finally {
            loading = false
        }
    }

    AlertDialog(
        onDismissRequest = onDismiss,
        icon = { Icon(MakoIcons.Globe, null) },
        title = {
            Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.fillMaxWidth()) {
                Text(stringResource(R.string.session_ports_title), Modifier.weight(1f))
                IconButton(enabled = !loading, onClick = { refreshNonce++ }) {
                    Icon(MakoIcons.Refresh, stringResource(R.string.refresh), Modifier.size(20.dp))
                }
            }
        },
        text = {
            Box(Modifier.fillMaxWidth().heightIn(min = 120.dp, max = 380.dp)) {
                when {
                    loading && ports.isEmpty() -> CircularProgressIndicator(Modifier.align(Alignment.Center))
                    error.isNotEmpty() && ports.isEmpty() -> Column(
                        Modifier.align(Alignment.Center),
                        horizontalAlignment = Alignment.CenterHorizontally,
                        verticalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                        OutlinedButton(onClick = { refreshNonce++ }) {
                            Text(stringResource(R.string.retry))
                        }
                    }
                    ports.isEmpty() -> Column(
                        Modifier.align(Alignment.Center).padding(vertical = 12.dp),
                        horizontalAlignment = Alignment.CenterHorizontally,
                        verticalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        Text(stringResource(R.string.session_ports_empty), style = MaterialTheme.typography.titleSmall)
                        Text(
                            stringResource(R.string.session_ports_empty_body),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    else -> LazyColumn(
                        modifier = Modifier.fillMaxWidth(),
                        verticalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        items(ports, key = { it.port }) { p ->
                            val url = remember(p) { sessionPortUrl(p) }
                            val title = p.process.ifBlank { ":${p.port}" }
                            Surface(
                                color = MaterialTheme.colorScheme.surfaceContainerLow,
                                shape = RoundedCornerShape(12.dp),
                                border = BorderStroke(MakoColors.hairlineWidth, MakoColors.hairline),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable {
                                        onDismiss()
                                        onOpenUrl(url, title)
                                    },
                            ) {
                                Row(
                                    Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                    horizontalArrangement = Arrangement.spacedBy(10.dp),
                                ) {
                                    Surface(
                                        color = MaterialTheme.colorScheme.primaryContainer,
                                        shape = RoundedCornerShape(8.dp),
                                    ) {
                                        Text(
                                            ":${p.port}",
                                            style = MaterialTheme.typography.labelLarge,
                                            fontFamily = MonoFamily,
                                            fontWeight = FontWeight.SemiBold,
                                            color = MaterialTheme.colorScheme.onPrimaryContainer,
                                            modifier = Modifier.padding(horizontal = 8.dp, vertical = 4.dp),
                                        )
                                    }
                                    Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                                        Text(
                                            p.process.ifBlank { stringResource(R.string.session_port_server) },
                                            style = MaterialTheme.typography.bodyMedium,
                                            fontWeight = FontWeight.Medium,
                                            maxLines = 1,
                                            overflow = TextOverflow.Ellipsis,
                                        )
                                        Text(
                                            dotted(
                                                url,
                                                p.pid.takeIf { it > 0 }?.let { "PID $it" },
                                                p.source.ifBlank { null },
                                            ),
                                            style = MaterialTheme.typography.labelSmall,
                                            fontFamily = MonoFamily,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            maxLines = 1,
                                            overflow = TextOverflow.Ellipsis,
                                        )
                                    }
                                    Icon(
                                        Icons.AutoMirrored.Filled.OpenInNew,
                                        contentDescription = stringResource(R.string.block_browser_open),
                                        tint = MaterialTheme.colorScheme.primary,
                                        modifier = Modifier.size(18.dp),
                                    )
                                }
                            }
                        }
                    }
                }
            }
        },
        confirmButton = {
            TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) }
        },
    )
}
