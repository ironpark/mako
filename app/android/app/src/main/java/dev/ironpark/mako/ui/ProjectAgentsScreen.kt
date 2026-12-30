package dev.ironpark.mako.ui

import android.widget.Toast
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.mako
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.AgentMessage
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.ProjectAgent
import dev.ironpark.mako.v2.ProjectAgents
import dev.ironpark.mako.v2.SessionInfo
import kotlin.math.max
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

/** How often the project's agents are read again while the screen shows. */
private const val AGENTS_POLL = 2_000L

/** Merges streamed messages into a snapshot list, preserving ascending ID order without duplicates. */
internal fun mergeAgentMessages(base: List<AgentMessage>, streamed: List<AgentMessage>): List<AgentMessage> {
    if (streamed.isEmpty()) return base
    if (base.isEmpty()) return streamed.sortedBy { it.id }
    val byId = LinkedHashMap<Long, AgentMessage>(base.size + streamed.size)
    for (m in base) byId[m.id] = m
    for (m in streamed) byId[m.id] = m
    return byId.values.sortedBy { it.id }
}

/**
 * ProjectAgentsScreen is the agents of the project the session self works
 * in, on node: each under the agent that spawned it, with what it is
 * doing, and the messages they sent each other, the latest first, Mako's
 * notes of an agent stuck or gone among them. An agent opens its session.
 * On nodes supporting revision 83+, live messages stream via WatchMessages
 * and users can message any project agent directly via SendAgentMessage.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun ProjectAgentsScreen(mesh: Mesh, node: String, path: String, self: String, onBack: () -> Unit, onOpen: (SessionInfo) -> Unit) {
    val context = LocalContext.current
    val shown by context.mako.foreground.collectAsState()
    val nodes by mesh.nodes.collectAsState()
    val sessions by mesh.sessions.collectAsState()
    val scope = rememberCoroutineScope()
    val supported = mesh.readsProjectAgents(node)
    val canMessage = remember(nodes, node) { mesh.supportsSessionMessages(node) }
    var data by remember(node, path) { mutableStateOf<ProjectAgents?>(null) }
    var streamed by remember(node, path, self) { mutableStateOf<List<AgentMessage>>(emptyList()) }
    var error by remember(node, path) { mutableStateOf("") }
    var targetId by remember(node, path) { mutableStateOf("") }
    var draft by remember(node, path) { mutableStateOf("") }
    var sending by remember(node, path) { mutableStateOf(false) }

    LaunchedEffect(node, path, shown, supported) {
        while (shown && supported) {
            try {
                data = mesh.daemon.projectAgents(node, path)
                error = ""
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                error = e.message ?: e.toString()
            }
            delay(if (canMessage) 5_000L else AGENTS_POLL)
        }
    }

    LaunchedEffect(node, self, shown, canMessage) {
        if (!shown || !canMessage || self.isEmpty()) return@LaunchedEffect
        while (shown) {
            try {
                val afterId = streamed.maxOfOrNull { it.id } ?: 0L
                mesh.watchMessages(node, self, afterId).collect { batch ->
                    if (batch.messagesList.isNotEmpty()) {
                        streamed = mergeAgentMessages(streamed, batch.messagesList)
                    }
                }
            } catch (e: CancellationException) {
                throw e
            } catch (_: Throwable) {
                delay(2_000L)
            }
        }
    }

    var expanded by remember { mutableLongStateOf(0L) }
    val snapshot = data
    val agentsList = snapshot?.agentsList.orEmpty()
    val resolvedTarget = remember(agentsList, targetId, self) {
        agentsList.firstOrNull { it.session.id == targetId }
            ?: agentsList.firstOrNull { it.session.id != self && it.session.state == "running" }
            ?: agentsList.firstOrNull { it.session.id != self }
            ?: agentsList.firstOrNull()
    }

    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Column {
                        Text(stringResource(R.string.project_agents), maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Text(dotted(mesh.nodeName(node), baseName(path)), style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    }
                },
                navigationIcon = { IconButton(onClick = onBack) { Icon(MakoIcons.Back, stringResource(R.string.back)) } },
            )
        },
        bottomBar = {
            if (canMessage && resolvedTarget != null) {
                var pickerOpen by remember { mutableStateOf(false) }
                Surface(
                    tonalElevation = 2.dp,
                    modifier = Modifier.fillMaxWidth().navigationBarsPadding().imePadding(),
                ) {
                    Column {
                        HorizontalDivider(color = MakoColors.hairline)
                        Row(
                            Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 8.dp),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                        ) {
                            Box {
                                Surface(
                                    onClick = { pickerOpen = true },
                                    shape = CircleShape,
                                    color = MaterialTheme.colorScheme.secondaryContainer,
                                ) {
                                    Row(
                                        Modifier.padding(start = 10.dp, end = 6.dp, top = 6.dp, bottom = 6.dp),
                                        verticalAlignment = Alignment.CenterVertically,
                                    ) {
                                        Text(
                                            resolvedTarget.session.label(),
                                            style = MaterialTheme.typography.labelMedium,
                                            maxLines = 1,
                                            overflow = TextOverflow.Ellipsis,
                                            modifier = Modifier.widthIn(max = 110.dp),
                                        )
                                        Icon(MakoIcons.Down, null, Modifier.size(16.dp))
                                    }
                                }
                                DropdownMenu(expanded = pickerOpen, onDismissRequest = { pickerOpen = false }) {
                                    for (ag in agentsList) {
                                        DropdownMenuItem(
                                            text = { Text(ag.session.label(), maxLines = 1, overflow = TextOverflow.Ellipsis) },
                                            onClick = {
                                                targetId = ag.session.id
                                                pickerOpen = false
                                            },
                                        )
                                    }
                                }
                            }
                            OutlinedTextField(
                                value = draft,
                                onValueChange = { draft = it },
                                placeholder = { Text(stringResource(R.string.agent_message_placeholder), maxLines = 1) },
                                singleLine = true,
                                shape = RoundedCornerShape(24.dp),
                                modifier = Modifier.weight(1f),
                            )
                            IconButton(
                                enabled = draft.isNotBlank() && !sending,
                                onClick = {
                                    val text = draft.trim()
                                    val dest = resolvedTarget.session
                                    sending = true
                                    scope.launch {
                                        try {
                                            val sent = mesh.sendAgentMessage(dest.nodeId.ifBlank { node }, dest.id, text)
                                            streamed = mergeAgentMessages(streamed, listOf(sent))
                                            draft = ""
                                        } catch (e: Throwable) {
                                            Toast.makeText(
                                                context,
                                                e.message.orEmpty().ifBlank { e.javaClass.simpleName },
                                                Toast.LENGTH_SHORT,
                                            ).show()
                                        } finally {
                                            sending = false
                                        }
                                    }
                                },
                            ) {
                                if (sending) CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                                else Icon(MakoIcons.Send, stringResource(R.string.send))
                            }
                        }
                    }
                }
            }
        },
    ) { padding ->
        Box(Modifier.fillMaxSize().padding(padding)) {
            when {
                !supported -> Message(stringResource(R.string.project_agents), stringResource(R.string.project_agents_unsupported))
                snapshot == null && error.isNotEmpty() -> Message(stringResource(R.string.project_agents), error)
                snapshot == null -> CircularProgressIndicator(Modifier.align(Alignment.Center))
                else -> {
                    val byID = snapshot.agentsList.associateBy { it.session.id }
                    val label = { id: String -> byID[id]?.session?.label() ?: id }
                    val counts = projectAgentCounts(snapshot)
                    val mergedMessages = remember(snapshot.messagesList, streamed) {
                        mergeAgentMessages(snapshot.messagesList, streamed).asReversed()
                    }
                    LazyColumn(Modifier.fillMaxSize(), contentPadding = PaddingValues(bottom = 16.dp)) {
                        if (error.isNotEmpty()) item {
                            Text(error, Modifier.padding(16.dp, 8.dp), color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
                        }
                        item { SectionHead(stringResource(R.string.agents), stringResource(R.string.project_agents_counts, counts.working, counts.waiting, counts.pending)) }
                        val rows = projectAgentRows(snapshot.agentsList)
                        if (rows.isEmpty()) item { Hint(stringResource(R.string.no_agents)) }
                        items(rows, key = { "agent:" + it.agent.session.id }) { row ->
                            // The mesh's copy is newer than the snapshot's.
                            val live = sessions.firstOrNull { it.id == row.agent.session.id && it.nodeId == row.agent.session.nodeId }
                            AgentRow(mesh, row, live ?: row.agent.session, nodes, self, onOpen = live?.let { { onOpen(it) } })
                        }
                        item { SectionHead(stringResource(R.string.recent_messages), "") }
                        if (mergedMessages.isEmpty()) item { Hint(stringResource(R.string.no_messages)) }
                        items(mergedMessages, key = { "message:" + it.id }) { m ->
                            MessageRow(m, label, self, open = expanded == m.id, onToggle = { expanded = if (expanded == m.id) 0L else m.id })
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun SectionHead(title: String, meta: String) {
    Row(Modifier.fillMaxWidth().padding(16.dp, 16.dp, 16.dp, 4.dp), verticalAlignment = Alignment.CenterVertically) {
        Text(title, Modifier.weight(1f), style = MaterialTheme.typography.titleSmall, color = MaterialTheme.colorScheme.primary)
        if (meta.isNotEmpty()) Text(meta, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

@Composable
private fun Hint(text: String) {
    Text(text, Modifier.padding(16.dp, 8.dp), style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
}

@Composable
private fun AgentRow(mesh: Mesh, row: ProjectAgentRow, s: SessionInfo, nodes: List<dev.ironpark.mako.v2.Node>, self: String, onOpen: (() -> Unit)?) {
    val pending = row.agent.pendingMessages
    Row(
        Modifier.fillMaxWidth().then(if (onOpen != null) Modifier.clickable(onClick = onOpen) else Modifier)
            .padding(start = 16.dp + 20.dp * row.depth, end = 16.dp, top = 8.dp, bottom = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        AgentAvatar(s.agent, agentColor(nodes, s.nodeId, s.agent), s.statusColor(), size = 32.dp)
        Spacer(Modifier.width(12.dp))
        Column(Modifier.weight(1f)) {
            Text(s.label(), maxLines = 1, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.bodyLarge)
            Text(
                dotted(
                    s.statusText(), mesh.nodeName(s.nodeId),
                    if (pending > 0) stringResource(R.string.pending_messages, pending) else null,
                ),
                maxLines = 1, overflow = TextOverflow.Ellipsis,
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        if (s.id == self) Pill(stringResource(R.string.this_session), MaterialTheme.colorScheme.primary)
    }
}

@Composable
private fun MessageRow(m: AgentMessage, label: (String) -> String, self: String, open: Boolean, onToggle: () -> Unit) {
    val who = when {
        m.note -> stringResource(R.string.mako_note_about, label(m.fromSessionId))
        else -> label(m.fromSessionId) + " → " + label(m.toSessionId)
    }
    val state = when (m.state) {
        "acknowledged", "delivered" -> null
        "removed" -> stringResource(R.string.message_removed)
        else -> stringResource(R.string.message_pending)
    }
    val container = when {
        m.note -> MaterialTheme.colorScheme.tertiaryContainer
        self.isNotEmpty() && m.fromSessionId == self -> MaterialTheme.colorScheme.secondaryContainer
        else -> MaterialTheme.colorScheme.surfaceContainerHigh
    }
    Surface(
        Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 4.dp).clickable(onClick = onToggle),
        color = container, shape = MaterialTheme.shapes.medium,
    ) {
        Column(Modifier.padding(12.dp, 8.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                if (m.note) {
                    Icon(MakoIcons.Info, null, Modifier.size(14.dp))
                    Spacer(Modifier.width(4.dp))
                }
                Text(who, Modifier.weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.labelMedium)
                if (state != null) {
                    Text(state, style = MaterialTheme.typography.labelSmall, color = StatusColors.Needs)
                    Spacer(Modifier.width(6.dp))
                }
                Text(ago(m.createdAt.millis()), style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            Spacer(Modifier.height(2.dp))
            Text(m.text, maxLines = if (open) Int.MAX_VALUE else 4, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.bodyMedium)
        }
    }
}

internal data class ProjectAgentCounts(val working: Int, val waiting: Int, val pending: Int)

/** How many of the project's agents work, wait on the user, and how many messages wait for them. */
internal fun projectAgentCounts(snapshot: ProjectAgents): ProjectAgentCounts {
    var working = 0
    var waiting = 0
    var pending = 0
    for (a in snapshot.agentsList) {
        val s = a.session
        if (s.state == "running") {
            if (s.status == "working" || s.status == "compacting" || (s.status.isEmpty() && s.busy)) working++
            if (s.needsYou()) waiting++
        }
        pending += a.pendingMessages
    }
    return ProjectAgentCounts(working, waiting, pending)
}

internal data class ProjectAgentRow(val agent: ProjectAgent, val depth: Int)

/**
 * agents in order, each spawned one under its parent, a level in. One whose
 * parent is not among them heads a tree of its own, and a cycle, which
 * should not be, still shows each agent once.
 */
internal fun projectAgentRows(agents: List<ProjectAgent>): List<ProjectAgentRow> {
    val ids = agents.mapTo(HashSet()) { it.session.id }
    val children = agents.groupBy { it.parentSessionId }
    val seen = HashSet<String>()
    val out = ArrayList<ProjectAgentRow>()
    fun visit(a: ProjectAgent, depth: Int) {
        val id = a.session.id
        if (id.isEmpty() || !seen.add(id)) return
        out += ProjectAgentRow(a, depth)
        for (child in children[id].orEmpty()) visit(child, depth + 1)
    }
    for (a in agents) if (a.parentSessionId.isEmpty() || a.parentSessionId !in ids) visit(a, 0)
    for (a in agents) visit(a, 0)
    return out
}
