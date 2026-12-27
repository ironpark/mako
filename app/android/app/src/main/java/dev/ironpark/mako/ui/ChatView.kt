package dev.ironpark.mako.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.widget.Toast
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.relocation.BringIntoViewRequester
import androidx.compose.foundation.relocation.bringIntoViewRequester
import androidx.compose.runtime.withFrameNanos
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.PriorityHigh
import androidx.compose.material3.DropdownMenu
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawWithContent
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.unit.LayoutDirection
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.input.nestedscroll.NestedScrollConnection
import androidx.compose.ui.input.nestedscroll.NestedScrollSource
import androidx.compose.ui.input.nestedscroll.nestedScroll
import androidx.compose.ui.unit.Velocity
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.animateContentSize
import androidx.compose.animation.core.RepeatMode
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.clickable
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.gestures.scrollBy
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.interaction.collectIsDraggedAsState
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
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.outlined.Chat
import androidx.compose.material.icons.filled.ChevronRight
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.KeyboardArrowUp
import androidx.compose.material.icons.outlined.Build
import androidx.compose.material.icons.outlined.Checklist
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.Description
import androidx.compose.material.icons.outlined.Edit
import androidx.compose.material.icons.outlined.Language
import androidx.compose.material.icons.outlined.Layers
import androidx.compose.material.icons.outlined.QuestionAnswer
import androidx.compose.material.icons.outlined.Refresh
import androidx.compose.material.icons.outlined.Search
import androidx.compose.material.icons.outlined.SmartToy
import androidx.compose.material.icons.outlined.Terminal
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.SmallFloatingActionButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.derivedStateOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.repeatOnLifecycle
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.ToolActivityLevel
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.mako
import dev.ironpark.mako.net.NodeProjectFiles
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.sessionOffline
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.AgentModel
import dev.ironpark.mako.v2.BackgroundTask
import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.ListAgentModels
import dev.ironpark.mako.v2.LiveBlock
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.ReadChat
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SubAgent
import dev.ironpark.mako.v2.Usage
import dev.ironpark.mako.workspace.Json
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.filterNotNull
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import java.util.IdentityHashMap

// A fling past the last control must not turn the session pager to Terminal or Home.
private object ControlsScrollBoundary : NestedScrollConnection {
    override fun onPostScroll(consumed: Offset, available: Offset, source: NestedScrollSource) =
        Offset(available.x, 0f)

    override suspend fun onPostFling(consumed: Velocity, available: Velocity) =
        Velocity(available.x, 0f)
}

@Composable
private fun ChatUnavailable(name: String, offline: Boolean, failure: String?, retry: () -> Unit) {
    var details by remember { mutableStateOf(false) }
    Message(
        title = if (offline) stringResource(R.string.unreachable, name) else stringResource(R.string.chat_failed),
        body = when {
            details && failure != null -> failure
            offline -> stringResource(R.string.offline_body)
            else -> stringResource(R.string.chat_retry_body, name)
        },
        action = stringResource(if (offline) R.string.reconnect else R.string.retry),
        onAction = retry,
        icon = Icons.Outlined.CloudOff,
        secondary = if (failure != null) stringResource(if (details) R.string.less else R.string.details) else null,
        onSecondary = { details = !details },
    )
}

/** How long a session's host may take to tell its conversation before it is read without it, in milliseconds. */
private const val HOST_WITHIN = 2_000L

/**
 * ChatView is a session's conversation, as its agent's log has it: as [host]
 * tells it, else streamed live over WatchChat where supported and patched
 * incrementally with ReadChat; scrolling to the top reads further back. Above
 * it, how much of the context window and of the account's limits it has spent.
 */
@Composable
internal fun ChatView(
    mesh: Mesh, session: SessionInfo, modifier: Modifier = Modifier,
    agent: String = "", onQuestion: (String, List<Question>) -> Unit = { _, _ -> }, onAnswer: () -> Unit = {},
    onFile: (ChatLink.File) -> Unit = {},
    pending: List<PendingMessage> = emptyList(),
    onInsert: ((String) -> Unit)? = null,
    onMessages: (List<ChatMessage>) -> Unit = {},
    onSuggestion: (String) -> Unit = {},
    canRewindTurn: ((ChatMessage, Int, Boolean, TurnSegmentMeta?) -> Boolean)? = null,
    onRewindUserTurn: ((ChatMessage, Int, Boolean, TurnSegmentMeta?) -> Unit)? = null,
    extraWorkingSubagents: Int = 0,
    host: HostedSession? = null,
) {
    var selectedAgent by rememberSaveable(session.id, agent) { mutableStateOf("") }
    var agentsExpanded by rememberSaveable(session.id, agent) { mutableStateOf(false) }
    var tasksExpanded by rememberSaveable(session.id, agent) { mutableStateOf(false) }
    val questionChanged by rememberUpdatedState(onQuestion)
    val messagesChanged by rememberUpdatedState(onMessages)
    var chat by remember(session.id, agent) { mutableStateOf<Chat?>(null) } // the latest messages
    var older by remember(session.id, agent) { mutableStateOf<List<ChatMessage>>(emptyList()) }
    var olderTruncated by remember(session.id, agent) { mutableStateOf(false) }
    var start by remember(session.id, agent) { mutableLongStateOf(0L) } // of what has been read, the earliest
    var error by remember(session.id, agent) { mutableStateOf<String?>(null) }
    var paging by remember(session.id, agent) { mutableStateOf(false) }
    var watched by remember(session.id, agent) { mutableStateOf<List<LiveBlock>>(emptyList()) }
    var hosted by remember(session.id, agent) { mutableStateOf<List<LiveBlock>>(emptyList()) }
    var watchConnected by remember(session.id, agent) { mutableStateOf(false) }
    val readMutex = remember(session.id, agent) { Mutex() }
    val scope = rememberCoroutineScope()
    val lifecycle = LocalLifecycleOwner.current
    // The session's host tells the whole of its conversation. It is read and
    // watched here only without one, or while the host does not answer.
    var unhosted by remember(session.id, agent) { mutableStateOf(false) }
    val direct = host == null || unhosted
    LaunchedEffect(lifecycle, host) {
        if (host == null) return@LaunchedEffect
        lifecycle.lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            snapshotFlow { host.conversation != null }.collectLatest { told ->
                if (!told) delay(HOST_WITHIN)
                unhosted = !told
            }
        }
    }

    // Observe node revisions so WatchChat and model catalog capabilities react as nodes connect.
    val nodes by mesh.nodes.collectAsState()
    val canWatch = remember(nodes, session.nodeId) { mesh.watchesChat(session.nodeId) }
    val supportsCatalog = remember(nodes, session.nodeId) { mesh.supportsOpenOverrides(session.nodeId) }

    var modelCatalog by remember(session.nodeId, session.agent) { mutableStateOf<List<AgentModel>>(emptyList()) }
    LaunchedEffect(session.nodeId, session.agent, session.hasControls(), supportsCatalog) {
        if (!session.hasControls() || !supportsCatalog || session.agent.isEmpty() || modelCatalog.isNotEmpty()) return@LaunchedEffect
        try {
            modelCatalog = mesh.daemon.call(
                envelope {
                    listAgentModels = ListAgentModels.newBuilder()
                        .setNodeId(session.nodeId)
                        .setAgent(session.agent)
                        .build()
                }
            ).agentModels.modelsList
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            // Optional catalog: fall back to AgentControls lists when unavailable.
        }
    }

    /**
     * Reads the messages before the offset [before], or with 0 the latest;
     * [seen] is the digest of the chat on show, which comes back unchanged
     * when the conversation is, or as a compact patch when [patch] is set.
     */
    suspend fun fetch(before: Long = 0, seen: Long = 0, patch: Boolean = false): Chat? = try {
        val req = ReadChat.newBuilder()
            .setNodeId(session.nodeId)
            .setSessionId(session.id)
            .setAgent(agent)
            .setBefore(before)
            .setSeen(seen)
            .apply { if (patch && before == 0L && seen != 0L) setPatch(true) }
            .build()
        mesh.daemon.chat(req).also { error = null }
    } catch (e: CancellationException) {
        throw e
    } catch (e: Exception) {
        error = e.message ?: e.javaClass.simpleName
        null
    }

    /** Shows the conversation as it is now, its messages read before they show. */
    suspend fun show(merged: Chat) {
        MarkdownCache.load(merged.messagesList.filter { it.isMarkdown() }.map { it.text })
        val previous = chat
        // Do not silently skip records when the latest window moves forward.
        if (older.isNotEmpty() && previous != null && merged.start > previous.start) {
            older = emptyList()
            olderTruncated = false
        }
        chat = merged
        if (older.isEmpty()) start = merged.start
    }

    suspend fun read() = readMutex.withLock {
        val previous = chat
        val seen = previous?.digest ?: 0L
        val reply = fetch(before = 0L, seen = seen, patch = seen != 0L) ?: return@withLock
        if (reply.unchanged) return@withLock
        val merged = if (reply.base != 0L && (previous == null || previous.digest != reply.base)) {
            // Base digest drifted: request a full latest snapshot.
            fetch(before = 0L, seen = 0L, patch = false) ?: return@withLock
        } else {
            applyChatPatch(previous, reply)
        }
        show(merged)
    }

    // Read immediately on lifecycle resume and state/status/approval changes.
    val computer = nodes.firstOrNull { it.id == session.nodeId }
    val offline = computer?.sessionOffline() == true
    LaunchedEffect(lifecycle, session.id, agent, direct, session.state, session.status, session.approval.id, computer?.hasSessionRoute()) {
        if (!direct) return@LaunchedEffect
        lifecycle.lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            read()
        }
    }

    // Follow the host: a state of it is whole, its messages and what streams after them.
    LaunchedEffect(lifecycle, host) {
        if (host == null) return@LaunchedEffect
        lifecycle.lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            snapshotFlow { host.conversation }.filterNotNull().collect { told ->
                readMutex.withLock {
                    if (told.chat !== chat) show(told.chat)
                    hosted = told.live
                    error = null
                }
            }
        }
    }

    // Stream live reply blocks and log growth notifications while running on capable nodes.
    LaunchedEffect(lifecycle, session.nodeId, session.id, agent, direct, session.state, canWatch) {
        if (!direct || session.state != "running" || !canWatch) {
            watchConnected = false
            watched = emptyList()
            return@LaunchedEffect
        }
        lifecycle.lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            var backoffMs = 1_000L
            var hadDisconnect = false
            try {
                while (isActive) {
                    var waitingLoggedReads = 0
                    var heldLiveBlocks: List<LiveBlock> = emptyList()
                    try {
                        coroutineScope {
                            mesh.daemon.watchChat(session.nodeId, session.id, agent).collect { live ->
                                val reconnected = !watchConnected && hadDisconnect
                                watchConnected = true
                                backoffMs = 1_000L
                                if (reconnected) {
                                    hadDisconnect = false
                                    // Catch up on any messages logged while disconnected instead of
                                    // waiting up to 15s for the safety poll.
                                    if (!live.logged) {
                                        launch { read() }
                                    }
                                }
                                if (live.logged) {
                                    waitingLoggedReads++
                                    heldLiveBlocks = live.blocksList
                                    launch {
                                        try {
                                            read()
                                        } finally {
                                            waitingLoggedReads = (waitingLoggedReads - 1).coerceAtLeast(0)
                                            if (waitingLoggedReads == 0) {
                                                watched = heldLiveBlocks
                                            }
                                        }
                                    }
                                } else if (waitingLoggedReads > 0) {
                                    heldLiveBlocks = live.blocksList
                                } else {
                                    watched = live.blocksList
                                }
                            }
                        }
                    } catch (e: CancellationException) {
                        throw e
                    } catch (_: Exception) {
                        // Transient stream failure; reconnect with backoff while safety poll covers updates.
                    } finally {
                        watchConnected = false
                        watched = emptyList()
                    }
                    hadDisconnect = true
                    mesh.awaitReconnectOrDelay(session.nodeId, backoffMs)
                    backoffMs = (backoffMs * 2L).coerceAtMost(10_000L)
                }
            } finally {
                watchConnected = false
                watched = emptyList()
            }
        }
    }

    // Light safety poll while WatchChat is connected (15s), or 3s fallback when disconnected/unsupported.
    LaunchedEffect(lifecycle, session.id, agent, direct, session.state, watchConnected) {
        if (!direct || session.state != "running") return@LaunchedEffect
        lifecycle.lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            val intervalMs = if (watchConnected) 15_000L else 3_000L
            while (true) {
                delay(intervalMs)
                read()
            }
        }
    }

    val latest = chat?.messagesList.orEmpty()
    val messages = remember(older, latest) { joinMessages(older, latest) }
    val turns = remember(messages) { chatTurns(messages) }
    val userTurnIndices = remember(messages) { computeUserTurnIndices(messages) }
    val fullHistory = chat != null && start == 0L
    val outerTruncated = olderTruncated || (chat?.truncated == true)
    val currentConvId = chat?.conversation?.ifEmpty { session.conversationId } ?: session.conversationId
    val turnSegmentMeta = remember(messages, fullHistory, outerTruncated, currentConvId) {
        computeTurnSegmentMeta(messages, fullHistory, outerTruncated, currentConvId)
    }
    LaunchedEffect(messages) { messagesChanged(messages) }

    val activeLiveBlocks = if (session.state != "running") emptyList() else if (direct) watched else hosted
    val promptSuggestion = remember(activeLiveBlocks) { extractPromptSuggestion(activeLiveBlocks) }
    LaunchedEffect(promptSuggestion, agent) {
        if (agent.isEmpty()) onSuggestion(promptSuggestion)
    }
    val streamBlocks = remember(activeLiveBlocks) {
        activeLiveBlocks.filter { (it.kind == "text" && it.text.isNotBlank()) || (it.kind == "tool" && it.tool.isNotBlank()) }
    }
    val thinkingBlock = activeLiveBlocks.lastOrNull()?.takeIf { it.kind == "thinking" }
    val showThinking = thinkingBlock != null
    val hasFeedContent = messages.isNotEmpty() || pending.isNotEmpty() || streamBlocks.isNotEmpty() || showThinking

    val links = rememberLinkOpener(mesh, session, onFile)
    val currentFile by rememberUpdatedState(onFile)
    val pictures = remember(mesh, session.nodeId, session.project) {
        ChatPictures(NodeProjectFiles(mesh.daemon, session.nodeId), session.project) { currentFile(ChatLink.File(it)) }
    }
    val (activeAgents, endedAgents) = remember(session.state, chat?.agentsList) {
        partitionSubagents(session, chat?.agentsList.orEmpty())
    }
    val request = if (agent.isEmpty()) questionRequest(session, latest) else ""
    val keyed = remember(session.caps, request, latest) { if (agent.isEmpty()) keyedQuestions(session, latest) else emptyList() }
    LaunchedEffect(request, keyed) { if (agent.isEmpty()) questionChanged(request, keyed) }
    val list = rememberLazyListState()
    var navigating by rememberSaveable(session.id, agent) { mutableStateOf(false) }
    var target by remember(session.id, agent) { mutableStateOf<ChatHit?>(null) }
    LaunchedEffect(target) {
        if (target != null) {
            delay(2400)
            target = null
        }
    }
    val atEnd by remember { derivedStateOf { !list.canScrollForward } }
    val dragging by list.interactionSource.collectIsDraggedAsState()
    var follow by remember(session.id, agent) { mutableStateOf(true) }
    var lastPendingCount by remember(session.id, agent) { mutableIntStateOf(0) }
    LaunchedEffect(pending.size) {
        if (pending.size > lastPendingCount) follow = true
        lastPendingCount = pending.size
    }
    LaunchedEffect(atEnd, dragging) {
        if (atEnd) follow = true else if (dragging) follow = false
    }
    LaunchedEffect(list, follow) {
        if (!follow) return@LaunchedEffect
        // Markdown parses off-thread: follow layout growth as well as new messages.
        snapshotFlow { list.layoutInfo to list.isScrollInProgress }.collect { (layout, scrolling) ->
            if (!scrolling && layout.totalItemsCount > 0) {
                val last = layout.visibleItemsInfo.lastOrNull()
                if (last?.index != layout.totalItemsCount - 1) list.scrollToItem(layout.totalItemsCount - 1)
                else {
                    val overflow = last.offset + last.size + layout.afterContentPadding - layout.viewportEndOffset
                    if (overflow > 0) list.scrollBy(overflow.toFloat())
                }
            }
        }
    }

    /**
     * Reads the messages before those on show, keeping in place the message
     * at the top, which the earlier ones then come in above.
     */
    val shownTurns by rememberUpdatedState(turns)
    fun loadOlder() {
        if (paging || start <= 0) return
        paging = true
        scope.launch {
            val anchor = if (navigating) null else list.layoutInfo.visibleItemsInfo.firstOrNull { (it.key as? String)?.startsWith("m:") == true }
            val before = shownTurns
            try {
                val offset = start
                val read = fetch(before = offset, seen = 0L, patch = false) ?: return@launch
                MarkdownCache.load(read.messagesList.filter { it.isMarkdown() }.map { it.text })
                if (offset != start) return@launch
                val joined = joinMessages(read.messagesList, older)
                val grew = joined.size > older.size
                older = joined
                olderTruncated = olderTruncated || read.truncated
                start = read.start
                if (anchor == null || !grew) return@launch
                // Once the list has the earlier messages, the anchor's key is further down.
                val now = snapshotFlow { shownTurns }.first { it !== before }
                val i = now.indexOfFirst { "m:" + it.key == anchor.key }
                if (i < 0) return@launch
                list.scrollToItem(i + if (start > 0) 1 else 0)
                if (anchor.offset != 0) list.scrollBy(-anchor.offset.toFloat())
            } finally {
                paging = false
            }
        }
    }
    // At the top of what has been read, the earlier messages come by themselves.
    LaunchedEffect(list, start) {
        snapshotFlow { !navigating && !follow && start > 0 && list.firstVisibleItemIndex == 0 && list.layoutInfo.totalItemsCount > 1 }
            .collect { top -> if (top) loadOlder() }
    }

    val sortedTasks = remember(session.tasksList) { sortBackgroundTasks(session.tasksList) }
    var lastTasks by remember(session.id, agent) { mutableStateOf<List<BackgroundTask>>(emptyList()) }
    if (sortedTasks.isNotEmpty()) lastTasks = sortedTasks

    val uiOptions by LocalContext.current.mako.uiPreferences.options.collectAsState()
    var activityOverrideKey by rememberSaveable(session.id, agent) { mutableStateOf<String?>(null) }
    val effectiveActivity = activityOverrideKey?.let { ToolActivityLevel.fromKey(it) } ?: uiOptions.toolActivity

    if (navigating) ChatNavigator(
        turns, start > 0, paging, ::loadOlder,
        onJump = { hit ->
            val index = turns.indexOfFirst { it.key == hit.key }
            if (index >= 0) {
                follow = false
                target = hit
                list.requestScrollToItem(index + if (start > 0) 1 else 0)
                navigating = false
            }
        },
        onClose = { navigating = false },
        error = error,
    )
    Column(modifier) {
        // One row over the conversation: what the agent may do, its model, tool verbosity, and how full its context is.
        val usage = chat?.takeIf { it.hasUsage() }?.usage
        if (session.hasControls() || usage != null || turns.isNotEmpty()) Row(
            Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically,
        ) {
            val controlsScroll = rememberScrollState()
            val background = MaterialTheme.colorScheme.surface
            Row(
                Modifier.weight(1f)
                    .drawWithContent {
                        drawContent()
                        val rtl = layoutDirection == LayoutDirection.Rtl
                        val left = if (rtl) controlsScroll.canScrollForward else controlsScroll.canScrollBackward
                        val right = if (rtl) controlsScroll.canScrollBackward else controlsScroll.canScrollForward
                        val edge = 18.dp.toPx()
                        val clear = background.copy(alpha = 0f)
                        if (left) {
                            drawRect(Brush.horizontalGradient(listOf(background, clear), endX = edge))
                        }
                        if (right) {
                            drawRect(Brush.horizontalGradient(listOf(clear, background), startX = size.width - edge))
                        }
                    }
                    .nestedScroll(ControlsScrollBoundary)
                    .horizontalScroll(controlsScroll)
                    .padding(start = 12.dp, end = 4.dp, top = 6.dp, bottom = 6.dp),
                horizontalArrangement = Arrangement.spacedBy(6.dp), verticalAlignment = Alignment.CenterVertically,
            ) {
                if (session.hasControls()) {
                    val fastModeActive = session.fastMode || (chat?.usage?.hasFastMode() == true && chat?.usage?.fastMode == true)
                    AgentControlsRow(
                        c = session.controls,
                        usage = chat?.usage,
                        catalog = modelCatalog,
                        fastMode = fastModeActive,
                        onSetFastMode = if (session.controls.fastMode) ({ on ->
                            scope.launch { runCatching { mesh.configure(session, fastMode = on) }.onFailure { error = it.message } }
                        }) else null,
                    ) { mode, model, effort ->
                        scope.launch { runCatching { mesh.configure(session, mode, model, effort) }.onFailure { error = it.message } }
                    }
                }
                if (usage != null) UsageChip(usage)
                if (turns.any { it.tools } || activityOverrideKey != null) {
                    ToolActivityChip(
                        effective = effectiveActivity,
                        overridden = activityOverrideKey != null,
                        onSelect = { next -> activityOverrideKey = next?.key },
                    )
                }
            }
            if (turns.isNotEmpty()) IconButton(onClick = { navigating = true }) {
                Icon(Icons.Outlined.Search, stringResource(R.string.search_chat))
            }
        }
        AnimatedVisibility(
            visible = error != null && hasFeedContent,
            enter = MakoMotion.cardEnter,
            exit = MakoMotion.cardExit,
        ) {
            var details by remember(error) { mutableStateOf(false) }
            Column(Modifier.fillMaxWidth().padding(horizontal = 14.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        if (offline) stringResource(R.string.unreachable, mesh.nodeName(session.nodeId))
                        else stringResource(R.string.chat_failed),
                        Modifier.weight(1f), color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall,
                    )
                    TextButton(onClick = { details = !details }) {
                        Text(stringResource(if (details) R.string.less else R.string.details))
                    }
                    IconButton(onClick = { scope.launch { read() } }) {
                        Icon(Icons.Outlined.Refresh, stringResource(R.string.retry))
                    }
                }
                if (details) {
                    Text(error.orEmpty(), style = MaterialTheme.typography.bodySmall, maxLines = 6, overflow = TextOverflow.Ellipsis)
                }
            }
        }
        AnimatedVisibility(
            visible = request.isNotEmpty(),
            enter = MakoMotion.cardEnter,
            exit = MakoMotion.cardExit,
        ) {
            val asked = remember(request, latest) {
                latest.lastOrNull { request == "question:" + it.id.ifEmpty { it.text } }?.let { it.detail.ifEmpty { it.text } }.orEmpty()
            }
            QuestionBanner(asked, onAnswer)
        }
        Box(Modifier.weight(1f).fillMaxWidth()) {
            val c = chat
            when {
                !hasFeedContent && (error != null || (offline && c == null)) -> {
                    val act = actor()
                    ChatUnavailable(mesh.nodeName(session.nodeId), offline, error) {
                        if (offline) act { mesh.relink(session.nodeId) }
                        else {
                            error = null
                            scope.launch { read() }
                        }
                    }
                }
                c == null && !hasFeedContent -> Loading(stringResource(R.string.chat_loading_from, mesh.nodeName(session.nodeId)))
                c != null && !c.supported -> Message(stringResource(R.string.chat_unsupported), stringResource(R.string.chat_unsupported_body),
                    icon = Icons.Outlined.Terminal)
                !hasFeedContent -> Message(stringResource(R.string.chat_empty), stringResource(R.string.chat_empty_body),
                    icon = Icons.AutoMirrored.Outlined.Chat)
                else -> SelectionContainer {
                    LazyColumn(
                        state = list,
                        contentPadding = PaddingValues(horizontal = 12.dp, vertical = 8.dp),
                        verticalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        if (start > 0) {
                            item(key = "older") {
                                Box(Modifier.fillMaxWidth().heightIn(min = 48.dp), contentAlignment = Alignment.Center) {
                                    if (paging) CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
                                    else TextButton(onClick = ::loadOlder) { Text(stringResource(R.string.load_earlier)) }
                                }
                            }
                        }
                        items(turns, key = { "m:" + it.key }, contentType = { if (it.tools) "tools" else it.messages.first().role }) { t ->
                            val hit = target?.takeIf { it.key == t.key }
                            val itemMod = Modifier.animateItem(
                                fadeInSpec = MakoMotion.fastTween(),
                                placementSpec = MakoMotion.SnappyIntOffsetSpring,
                            )
                            if (t.tools) ToolRun(t, itemMod, hit?.index, pictures, effectiveActivity)
                            else {
                                val msg = t.messages.first()
                                val uIdx = userTurnIndices[msg] ?: -1
                                val segMeta = turnSegmentMeta[msg]
                                val rewindAllowed = agent.isEmpty() && msg.role == "user" && (uIdx >= 0 || segMeta != null) &&
                                    onRewindUserTurn != null &&
                                    (canRewindTurn == null || canRewindTurn(msg, uIdx, fullHistory, segMeta))
                                MessageItem(
                                    msg, pictures, links,
                                    onAnchor = { follow = false },
                                    onInsert = onInsert,
                                    onRewind = if (rewindAllowed) ({
                                        onRewindUserTurn(msg, uIdx, fullHistory, segMeta)
                                    }) else null,
                                    modifier = if (hit == null) itemMod else itemMod.background(
                                        MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.48f), RoundedCornerShape(12.dp),
                                    ),
                                )
                            }
                        }
                        if (agent.isEmpty() && pending.isNotEmpty()) {
                            items(pending, key = { "pending:${it.id}" }, contentType = { "pending_user" }) { p ->
                                PendingUserBubble(
                                    p,
                                    Modifier.animateItem(
                                        fadeInSpec = MakoMotion.fastTween(),
                                        placementSpec = MakoMotion.SnappyIntOffsetSpring,
                                    ),
                                )
                            }
                        }
                        if (streamBlocks.isNotEmpty()) {
                            items(streamBlocks, key = { "live:${it.index}:${it.kind}" }, contentType = { "live_${it.kind}" }) { block ->
                                val itemMod = Modifier.animateItem(
                                    fadeInSpec = MakoMotion.fastTween(),
                                    placementSpec = MakoMotion.SnappyIntOffsetSpring,
                                )
                                when (block.kind) {
                                    "text" -> Box(itemMod) {
                                        MarkdownMessage(block.text, onLink = links, onAnchor = { follow = false }, images = pictures)
                                    }
                                    "tool" -> LiveToolCard(block, itemMod)
                                }
                            }
                        }
                        if (thinkingBlock != null) {
                            item(key = "live:thinking", contentType = "live_thinking") {
                                LiveThinkingPill(
                                    label = thinkingBlock.text.ifBlank { stringResource(R.string.chat_thinking) },
                                    modifier = Modifier.animateItem(
                                        fadeInSpec = MakoMotion.fastTween(),
                                        placementSpec = MakoMotion.SnappyIntOffsetSpring,
                                    ),
                                )
                            }
                        }
                        if (agent.isEmpty() && (activeAgents.isNotEmpty() || endedAgents.isNotEmpty())) {
                            item(key = "agents") {
                                SubagentSummary(
                                    activeAgents.size,
                                    endedAgents.size,
                                    agentsExpanded,
                                    Modifier.animateItem(
                                        fadeInSpec = MakoMotion.fastTween(),
                                        placementSpec = MakoMotion.SnappyIntOffsetSpring,
                                    ),
                                ) {
                                    agentsExpanded = !agentsExpanded
                                }
                            }
                            if (agentsExpanded) {
                                items(activeAgents + endedAgents, key = { "agent:" + it.id }) { sub ->
                                    SubagentRow(
                                        sub,
                                        session.state == "running",
                                        Modifier.animateItem(
                                            fadeInSpec = MakoMotion.fastTween(),
                                            placementSpec = MakoMotion.SnappyIntOffsetSpring,
                                        ),
                                        onClick = { selectedAgent = sub.id },
                                    )
                                }
                            }
                        }
                        if (agent.isEmpty() && session.working() && streamBlocks.isEmpty() && !showThinking) {
                            item(key = "working") {
                                Working(
                                    activeAgents.size + extraWorkingSubagents,
                                    Modifier.animateItem(
                                        fadeInSpec = MakoMotion.fastTween(),
                                        placementSpec = MakoMotion.SnappyIntOffsetSpring,
                                    ),
                                )
                            }
                        }
                    }
                }
            }
            // The overload of no scope: this one sits in a Box, in a Column.
            androidx.compose.animation.AnimatedVisibility(
                visible = !atEnd && hasFeedContent,
                enter = MakoMotion.scaleFadeEnter,
                exit = MakoMotion.scaleFadeExit,
                modifier = Modifier.align(Alignment.BottomEnd).padding(16.dp),
            ) {
                val fabInteraction = remember { MutableInteractionSource() }
                SmallFloatingActionButton(
                    interactionSource = fabInteraction,
                    modifier = Modifier.pressScale(fabInteraction, pressedScale = 0.92f),
                    onClick = {
                        follow = true
                        scope.launch { list.animateScrollToItem(list.layoutInfo.totalItemsCount.coerceAtLeast(1) - 1) }
                    },
                ) { Icon(Icons.Filled.KeyboardArrowDown, stringResource(R.string.to_latest)) }
            }
        }
        AnimatedVisibility(
            visible = agent.isEmpty() && session.state == "running" && session.status == "compacting",
            enter = MakoMotion.cardEnter,
            exit = MakoMotion.cardExit,
        ) {
            CompactingBanner()
        }
        AnimatedVisibility(
            visible = agent.isEmpty() && sortedTasks.isNotEmpty(),
            enter = MakoMotion.cardEnter,
            exit = MakoMotion.cardExit,
        ) {
            val shown = if (sortedTasks.isNotEmpty()) sortedTasks else lastTasks
            if (shown.isNotEmpty()) {
                BackgroundTasksCard(
                    tasks = shown,
                    expanded = tasksExpanded,
                    onToggle = { tasksExpanded = !tasksExpanded },
                )
            }
        }
    }
    if (selectedAgent.isNotEmpty()) {
        val sub = chat?.agentsList?.firstOrNull { it.id == selectedAgent }
        Dialog(onDismissRequest = { selectedAgent = "" }, properties = DialogProperties(usePlatformDefaultWidth = false)) {
            Surface(Modifier.fillMaxSize()) {
                Column(Modifier.safeDrawingPadding()) {
                    Row(Modifier.fillMaxWidth().padding(8.dp), verticalAlignment = Alignment.CenterVertically) {
                        IconButton(onClick = { selectedAgent = "" }) {
                            Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.back))
                        }
                        Column(Modifier.weight(1f)) {
                            Text(sub?.description?.ifEmpty { sub.kind } ?: stringResource(R.string.subagent),
                                style = MaterialTheme.typography.titleMedium, maxLines = 2, overflow = TextOverflow.Ellipsis)
                            Text(stringResource(R.string.subagent_read_only), style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                    }
                    key(selectedAgent) {
                        ChatView(mesh, session, Modifier.weight(1f), agent = selectedAgent, onFile = onFile)
                    }
                }
            }
        }
    }
}

/**
 * QuestionBanner is the agent's question, waiting for an answer it reads
 * from its terminal: what it asks, and a way there.
 */
@Composable
private fun QuestionBanner(question: String, onAnswer: () -> Unit) {
    Surface(
        onClick = onAnswer,
        color = MaterialTheme.colorScheme.tertiaryContainer,
        shape = RoundedCornerShape(16.dp),
        border = MakoColors.cardBorderStroke,
        modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 6.dp),
    ) {
        Row(Modifier.padding(start = 14.dp, end = 8.dp, top = 10.dp, bottom = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            Icon(Icons.Outlined.QuestionAnswer, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.onTertiaryContainer)
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Text(stringResource(R.string.agent_asks), style = MaterialTheme.typography.labelLarge,
                    color = MaterialTheme.colorScheme.onTertiaryContainer)
                Text(question.lines().firstOrNull { it.isNotBlank() }?.trim() ?: stringResource(R.string.agent_asks_body),
                    style = MaterialTheme.typography.bodySmall, maxLines = 2, overflow = TextOverflow.Ellipsis,
                    color = MaterialTheme.colorScheme.onTertiaryContainer.copy(alpha = 0.8f))
            }
            Spacer(Modifier.width(8.dp))
            FilledTonalButton(onClick = onAnswer) { Text(stringResource(R.string.answer)) }
        }
    }
}

private data class UsageMetric(val name: String, val used: Float, val resetText: String = "")

/** The colour of a share used: as it is, a warning past seven tenths, red past nine. */
@Composable
private fun usageColor(used: Float): Color = when {
    used >= 0.9f -> StatusColors.Approval
    used >= 0.7f -> StatusColors.Waiting
    else -> MaterialTheme.colorScheme.primary
}

/**
 * UsageChip is how full the conversation's context is, as a ring and its
 * percent, beside the agent's controls; tapped, it lists the context and
 * the account's limits, each with when it resets, and what the session
 * has cost.
 */
@Composable
private fun UsageChip(u: Usage) {
    val hasResets = remember(u.limitsList) { u.limitsList.any { it.resets > 0L } }
    var nowMs by remember { mutableLongStateOf(System.currentTimeMillis()) }
    LaunchedEffect(hasResets) {
        if (!hasResets) return@LaunchedEffect
        while (true) {
            nowMs = System.currentTimeMillis()
            delay(60_000L)
        }
    }

    val quotaLabel = stringResource(R.string.usage_quota)
    val fiveHoursLabel = stringResource(R.string.usage_5h)
    val weekLabel = stringResource(R.string.usage_week)
    val contextLabel = stringResource(R.string.usage_context)

    val parts = buildList {
        if (u.window > 0L) add(UsageMetric(contextLabel, (u.context.toFloat() / u.window).coerceIn(0f, 1f)))
        for (l in u.limitsList) {
            val resetText = formatReset(l.resets, nowMs)
            val expired = l.resets > 0L && l.resets * 1000L <= nowMs
            val fraction = if (expired) 0f else (l.used / 100.0).toFloat().coerceIn(0f, 1f)
            add(UsageMetric(limitLabel(l.minutes, quotaLabel, fiveHoursLabel, weekLabel), fraction, resetText))
        }
    }
    val costText = remember(u.costUsd) { formatCost(u.costUsd) }
    if (parts.isEmpty() && costText.isEmpty()) return

    var open by remember { mutableStateOf(false) }
    val lead = parts.firstOrNull()
    val said = stringResource(R.string.usage_title) + lead?.let { ", ${it.name} ${pct(it.used)}%" }.orEmpty()
    Box {
        Surface(
            onClick = { open = true },
            shape = CircleShape,
            color = MaterialTheme.colorScheme.surfaceContainerLow,
            border = MakoColors.cardBorderStroke,
            modifier = Modifier.clearAndSetSemantics { contentDescription = said; role = Role.Button },
        ) {
            Row(Modifier.heightIn(min = 36.dp).padding(start = 10.dp, end = 12.dp), verticalAlignment = Alignment.CenterVertically) {
                if (lead != null) {
                    val color = usageColor(lead.used)
                    val track = MaterialTheme.colorScheme.surfaceContainerHighest
                    val sweep by animateFloatAsState(lead.used, MakoMotion.GentleSpring, label = "usageRing")
                    Canvas(Modifier.size(16.dp)) {
                        val stroke = Stroke(2.5.dp.toPx(), cap = StrokeCap.Round)
                        val inset = stroke.width / 2
                        val arc = Size(size.width - stroke.width, size.height - stroke.width)
                        drawArc(track, 0f, 360f, false, Offset(inset, inset), arc, style = stroke)
                        drawArc(color, -90f, 360f * sweep, false, Offset(inset, inset), arc, style = stroke)
                    }
                    Spacer(Modifier.width(7.dp))
                    Text(
                        "${pct(lead.used)}%", style = MaterialTheme.typography.labelMedium.tabular(), fontWeight = FontWeight.Medium,
                        color = if (lead.used >= 0.7f) MakoColors.statusInk(color) else MaterialTheme.colorScheme.onSurface,
                    )
                } else Text(costText, style = MaterialTheme.typography.labelMedium.tabular(), fontWeight = FontWeight.Medium)
            }
        }
        DropdownMenu(open, onDismissRequest = { open = false }) {
            Column(Modifier.width(248.dp).padding(horizontal = 16.dp, vertical = 8.dp), verticalArrangement = Arrangement.spacedBy(14.dp)) {
                for (metric in parts) {
                    val color = usageColor(metric.used)
                    Column(Modifier.semantics(mergeDescendants = true) {}) {
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            Text(metric.name, style = MaterialTheme.typography.labelLarge, modifier = Modifier.weight(1f))
                            Text(
                                "${pct(metric.used)}%", style = MaterialTheme.typography.labelLarge.tabular(), fontWeight = FontWeight.SemiBold,
                                color = if (metric.used >= 0.7f) MakoColors.statusInk(color) else MaterialTheme.colorScheme.onSurface,
                            )
                        }
                        Spacer(Modifier.height(6.dp))
                        LinearProgressIndicator(
                            progress = { metric.used },
                            modifier = Modifier.fillMaxWidth().height(5.dp),
                            color = color,
                            trackColor = MaterialTheme.colorScheme.surfaceContainerHighest,
                            strokeCap = StrokeCap.Round,
                            gapSize = 0.dp,
                            drawStopIndicator = {},
                        )
                        Text(
                            dotted(
                                stringResource(R.string.usage_left_pct, 100 - pct(metric.used)),
                                metric.resetText.takeIf { it.isNotEmpty() }?.let { stringResource(R.string.usage_resets_in, it) },
                            ),
                            style = MaterialTheme.typography.labelSmall.tabular(), color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(top = 5.dp),
                        )
                    }
                }
                if (costText.isNotEmpty()) Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.usage_cost), style = MaterialTheme.typography.labelLarge, modifier = Modifier.weight(1f))
                    Text(costText, style = MaterialTheme.typography.labelLarge.tabular(), fontWeight = FontWeight.SemiBold)
                }
            }
        }
    }
}

/** A share as a whole percent. */
private fun pct(used: Float): Int = (used * 100f + 0.5f).toInt().coerceIn(0, 100)

/** Working says the agent is at work, and how many of its subagents. */
@Composable
private fun Working(subagents: Int, modifier: Modifier = Modifier) {
    Row(modifier.padding(start = 6.dp, top = 4.dp), verticalAlignment = Alignment.CenterVertically) {
        PulsingStatusDot(StatusColors.Working, active = true, size = 8.dp)
        Spacer(Modifier.width(10.dp))
        Text(
            if (subagents > 0) stringResource(R.string.working_with, subagents) else stringResource(R.string.status_working),
            style = MaterialTheme.typography.bodySmall, color = StatusColors.Working,
        )
    }
}

/** Optimistic user bubble shown immediately while waiting for the agent log to include the sent prompt. */
@Composable
private fun PendingUserBubble(pending: PendingMessage, modifier: Modifier = Modifier) {
    val transition = rememberInfiniteTransition(label = "sendingPulse")
    val sendingAlpha by transition.animateFloat(
        initialValue = 0.45f,
        targetValue = 0.9f,
        animationSpec = infiniteRepeatable(
            animation = tween(durationMillis = 900),
            repeatMode = RepeatMode.Reverse,
        ),
        label = "sendingAlpha",
    )
    Column(
        modifier.fillMaxWidth(),
        horizontalAlignment = Alignment.End,
        verticalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        Surface(
            color = MakoColors.userBubble.copy(alpha = 0.62f),
            shape = RoundedCornerShape(20.dp, 20.dp, 6.dp, 20.dp),
            modifier = Modifier.widthIn(max = 320.dp),
        ) {
            Text(
                pending.text,
                modifier = Modifier.padding(horizontal = 14.dp, vertical = 10.dp),
                color = MakoColors.onUserBubble.copy(alpha = 0.9f),
                style = MaterialTheme.typography.bodyMedium,
            )
        }
        Row(
            modifier = Modifier.padding(end = 6.dp).alpha(sendingAlpha),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(5.dp),
        ) {
            PulsingStatusDot(MaterialTheme.colorScheme.onSurfaceVariant, active = true, size = 5.dp)
            Text(
                stringResource(R.string.chat_sending),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

/** Subtle breathing pill shown while the model streams a thinking or activity status block. */
@Composable
private fun LiveThinkingPill(label: String, modifier: Modifier = Modifier) {
    val transition = rememberInfiniteTransition(label = "thinkingBreath")
    val textAlpha by transition.animateFloat(
        initialValue = 0.55f,
        targetValue = 1.0f,
        animationSpec = infiniteRepeatable(
            animation = tween(durationMillis = 1100),
            repeatMode = RepeatMode.Reverse,
        ),
        label = "thinkingAlpha",
    )
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(50),
        border = MakoColors.cardBorderStroke,
        modifier = modifier,
    ) {
        Row(
            Modifier.padding(horizontal = 12.dp, vertical = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            PulsingStatusDot(StatusColors.Working, active = true, size = 7.dp)
            Text(
                label,
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.alpha(textAlpha),
            )
        }
    }
}

/** Live card for a tool call whose arguments are still streaming in before being logged. */
@Composable
private fun LiveToolCard(block: LiveBlock, modifier: Modifier = Modifier) {
    val preview = remember(block.text) { liveToolArgsPreview(block.text) }
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(12.dp),
        border = MakoColors.cardBorderStroke,
        modifier = modifier.fillMaxWidth(),
    ) {
        Row(
            Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 9.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            PulsingStatusDot(StatusColors.Working, active = true, size = 8.dp)
            Spacer(Modifier.width(10.dp))
            Text(
                block.tool,
                style = MaterialTheme.typography.labelLarge,
                color = MaterialTheme.colorScheme.onSurface,
            )
            if (preview.isNotEmpty()) {
                Spacer(Modifier.width(8.dp))
                Text(
                    preview,
                    style = MaterialTheme.typography.bodySmall,
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f),
                )
            }
        }
    }
}

/** Compact banner shown while the session's agent is compacting its conversation context. */
@Composable
private fun CompactingBanner() {
    Surface(
        color = StatusColors.Compacting.copy(alpha = 0.10f),
        shape = RoundedCornerShape(12.dp),
        border = BorderStroke(MakoColors.hairlineWidth, StatusColors.Compacting.copy(alpha = 0.28f)),
        modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 4.dp),
    ) {
        Row(
            Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            PulsingStatusDot(StatusColors.Compacting, active = true, size = 8.dp)
            Text(
                stringResource(R.string.chat_compacting),
                style = MaterialTheme.typography.labelMedium,
                color = StatusColors.Compacting,
            )
        }
    }
}

/** Collapsible card listing running and recently finished background shell commands. */
@Composable
private fun BackgroundTasksCard(
    tasks: List<BackgroundTask>,
    expanded: Boolean,
    onToggle: () -> Unit,
) {
    val runningCount = remember(tasks) { tasks.count { it.running } }
    val headline = if (runningCount > 0) {
        pluralStringResource(R.plurals.tasks_running_count, runningCount, runningCount)
    } else {
        pluralStringResource(R.plurals.tasks_total_count, tasks.size, tasks.size)
    }
    val topPreview = remember(tasks) {
        val first = tasks.first()
        first.description.ifBlank { first.command.lineSequence().firstOrNull()?.trim().orEmpty() }.ifBlank { first.id }
    }
    val chevronRotation by animateFloatAsState(
        targetValue = if (expanded) 180f else 0f,
        animationSpec = MakoMotion.SnappySpring,
        label = "tasksChevron",
    )

    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(12.dp),
        border = MakoColors.cardBorderStroke,
        modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 4.dp),
    ) {
        Column(Modifier.animateContentSize(animationSpec = MakoMotion.GentleIntSizeSpring)) {
            Row(
                Modifier
                    .fillMaxWidth()
                    .clickable(
                        role = Role.Button,
                        onClickLabel = stringResource(if (expanded) R.string.tasks_collapse else R.string.tasks_expand),
                        onClick = onToggle,
                    )
                    .heightIn(min = 42.dp)
                    .padding(horizontal = 12.dp, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                if (runningCount > 0) {
                    PulsingStatusDot(StatusColors.Working, active = true, size = 8.dp)
                } else {
                    Icon(
                        Icons.Outlined.Terminal,
                        contentDescription = null,
                        modifier = Modifier.size(16.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                Text(
                    headline,
                    style = MaterialTheme.typography.labelLarge.tabular(),
                    color = if (runningCount > 0) StatusColors.Working else MaterialTheme.colorScheme.onSurface,
                )
                if (!expanded && topPreview.isNotEmpty()) {
                    Text(
                        topPreview,
                        style = MaterialTheme.typography.bodySmall,
                        fontFamily = FontFamily.Monospace,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f),
                    )
                } else {
                    Spacer(Modifier.weight(1f))
                }
                Icon(
                    Icons.Filled.KeyboardArrowDown,
                    contentDescription = null,
                    modifier = Modifier.size(18.dp).rotate(chevronRotation),
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            AnimatedVisibility(
                visible = expanded,
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                Column {
                    HorizontalDivider(color = MakoColors.subtleDivider)
                    Column(
                        Modifier
                            .fillMaxWidth()
                            .heightIn(max = 200.dp)
                            .verticalScroll(rememberScrollState())
                            .padding(horizontal = 12.dp, vertical = 6.dp),
                        verticalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        for (task in tasks) {
                            key(task.id.ifEmpty { task.command }) {
                                BackgroundTaskRow(task)
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun BackgroundTaskRow(task: BackgroundTask) {
    val failed = !task.running && (task.status == "failed" || (task.hasExitCode() && task.exitCode != 0))
    val dotColor = when {
        task.running -> StatusColors.Working
        failed -> StatusColors.Approval
        task.status == "completed" || task.status.isEmpty() -> StatusColors.Done
        else -> StatusColors.Idle
    }
    val commandLine = remember(task.command) { task.command.lineSequence().firstOrNull()?.trim().orEmpty() }
    val hasDesc = task.description.isNotBlank()
    val statusText = when {
        task.running -> stringResource(R.string.task_running)
        task.hasExitCode() && task.exitCode != 0 -> stringResource(R.string.task_exit_code, task.exitCode)
        task.status == "failed" -> stringResource(R.string.task_failed)
        task.status == "killed" -> stringResource(R.string.task_killed)
        task.status == "stopped" -> stringResource(R.string.task_stopped)
        else -> stringResource(R.string.task_finished)
    }

    Row(
        Modifier.fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        PulsingStatusDot(dotColor, active = task.running, size = 7.dp)
        Column(Modifier.weight(1f)) {
            Text(
                if (hasDesc) task.description else commandLine.ifEmpty { task.id },
                style = MaterialTheme.typography.bodySmall,
                fontFamily = if (hasDesc) null else FontFamily.Monospace,
                fontWeight = if (hasDesc) FontWeight.Medium else FontWeight.Normal,
                color = MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            if (hasDesc && commandLine.isNotEmpty()) {
                Text(
                    commandLine,
                    style = MaterialTheme.typography.labelSmall,
                    fontFamily = FontFamily.Monospace,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
        Text(
            statusText,
            style = MaterialTheme.typography.labelSmall.tabular(),
            color = if (failed) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

@OptIn(ExperimentalLayoutApi::class, ExperimentalFoundationApi::class)
@Composable
internal fun MessageItem(
    m: ChatMessage, pictures: ChatPictures, onLink: (String) -> Unit,
    onAnchor: () -> Unit = {},
    onRewind: (() -> Unit)? = null,
    onInsert: ((String) -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val documents = remember(m.text, pictures.project) { documentRefs(m.text, pictures.project) }
    @Composable
    fun Documents() {
        if (documents.isNotEmpty()) FlowRow(
            horizontalArrangement = Arrangement.spacedBy(6.dp),
            verticalArrangement = Arrangement.spacedBy(6.dp),
        ) {
            for (path in documents) FileChip(baseName(path), onClick = { pictures.open(path) })
        }
    }
    when {
        m.role == "user" -> Column(modifier.fillMaxWidth(), horizontalAlignment = Alignment.End, verticalArrangement = Arrangement.spacedBy(6.dp)) {
            MessagePictures(m, pictures)
            Documents()
            if (m.text.isNotBlank()) Surface(
                color = MakoColors.userBubble,
                shape = RoundedCornerShape(20.dp, 20.dp, 6.dp, 20.dp),
                modifier = Modifier
                    .widthIn(max = 320.dp)
                    .then(
                        if (onRewind != null) Modifier.combinedClickable(
                            onClick = {},
                            onLongClick = onRewind,
                            onLongClickLabel = stringResource(R.string.rewind_title),
                        ) else Modifier,
                    ),
            ) {
                Text(
                    linkedPrompt(m.text, onLink), modifier = Modifier.padding(horizontal = 15.dp, vertical = 10.dp),
                    color = MakoColors.onUserBubble, style = MaterialTheme.typography.bodyMedium,
                )
            }
            if (m.text.isNotBlank()) ChatMessageActions(m.text, true, onInsert, onRewind)
        }
        m.role == "handoff" -> HandoffDivider(m.text, modifier)
        m.role == "thinking" -> if (m.text.isNotBlank()) ThinkingCard(m.text, modifier)
        else -> Column(modifier, verticalArrangement = Arrangement.spacedBy(6.dp)) {
            if (m.text.isNotBlank()) MarkdownMessage(m.text, onLink = onLink, onAnchor = onAnchor, images = pictures)
            MessagePictures(m, pictures)
            Documents()
            if (m.text.isNotBlank()) ChatMessageActions(m.text, false, onInsert, null)
        }
    }
}

/**
 * ToolRun is a run of tool calls in a row, as one card: how the run
 * stands, what it is at, and how many steps it took, over the steps as a
 * timeline. A long run folds into that head, as on the desktop; the last
 * run starts open, as the agent's work in hand.
 */
@Composable
internal fun ToolRun(
    t: ChatTurn,
    modifier: Modifier = Modifier,
    target: Int? = null,
    pictures: ChatPictures? = null,
    activityLevel: ToolActivityLevel = ToolActivityLevel.Balanced,
) {
    // Unless it is turned by hand, a run's fold follows the active ToolActivityLevel.
    var turned by rememberSaveable(t.key) { mutableStateOf<Boolean?>(null) }
    LaunchedEffect(target) { if (target != null) turned = true }
    val presentation = toolRunPresentation(t, activityLevel, hasFocusedTarget = target != null)
    if (presentation == ToolRunPresentation.Hidden && turned != true) return
    if (presentation == ToolRunPresentation.Footer && turned != true) {
        QuietToolFooter(t, onExpand = { turned = true }, modifier = modifier)
        return
    }
    if (presentation == ToolRunPresentation.Grouped && turned != true) {
        val groups = remember(t.messages) { groupCompactTools(t.messages) }
        CompactToolSummaryRow(groups, onToggleExpand = { turned = true }, modifier = modifier)
        return
    }
    val folds = presentation != ToolRunPresentation.Expanded && (t.messages.size >= FOLD_RUN || turned != null)
    val open = !folds || (turned ?: !t.folded)
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(16.dp),
        border = MakoColors.cardBorderStroke,
        modifier = modifier.fillMaxWidth(),
    ) {
        Column(Modifier.animateContentSize(animationSpec = MakoMotion.GentleIntSizeSpring)) {
            if (folds) {
                val names = remember(t.messages) { t.messages.map { it.tool.ifEmpty { it.kind } }.filter { it.isNotEmpty() }.distinct() }
                val pending = t.messages.any { it.pending }
                val failed = t.messages.count { it.error }
                // What it is at now, else what it did last.
                val lead = remember(t.messages) { t.messages.lastOrNull { it.pending } ?: t.messages.last() }
                val title = remember(lead) { toolLabel(lead.detail, lead.text) }.ifEmpty { names.joinToString(", ") }
                Row(
                    Modifier.fillMaxWidth().clickable(
                        role = Role.Button,
                        onClickLabel = stringResource(if (open) R.string.tool_run_collapse else R.string.tool_run_expand),
                    ) { turned = !open }.heightIn(min = 54.dp).padding(start = 12.dp, end = 10.dp, top = 8.dp, bottom = 8.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    ToolNode(pending, failed > 0)
                    Spacer(Modifier.width(10.dp))
                    Column(Modifier.weight(1f)) {
                        Text(title, style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.SemiBold, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Text(
                            dotted(pluralStringResource(R.plurals.tool_steps, t.messages.size, t.messages.size), names.joinToString(", ")),
                            style = MaterialTheme.typography.labelSmall.tabular(), color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1, overflow = TextOverflow.Ellipsis,
                        )
                    }
                    if (failed > 0) {
                        Spacer(Modifier.width(8.dp))
                        ToneChip(stringResource(R.string.tool_calls_failed, failed), StatusColors.Approval)
                    }
                    Spacer(Modifier.width(4.dp))
                    Icon(if (open) Icons.Filled.KeyboardArrowUp else Icons.Filled.KeyboardArrowDown, null,
                        Modifier.size(20.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
                }
                if (open) HorizontalDivider(Modifier.padding(start = 12.dp), color = MakoColors.subtleDivider)
            }
            if (open) Column(Modifier.padding(vertical = 4.dp)) {
                for ((i, m) in t.messages.withIndex()) key(messageKey(m)) {
                    ToolItem(m, target == i)
                    if (pictures != null) MessagePictures(m, pictures, Modifier.padding(start = 48.dp, end = 8.dp))
                }
            }
        }
    }
}

/** ToolNode is how a run of tool calls stands, as a mark on a tint: at work, with a failure, or done. */
@Composable
private fun ToolNode(pending: Boolean, failed: Boolean) {
    val color = when {
        pending -> StatusColors.Working
        failed -> StatusColors.Approval
        else -> StatusColors.Done
    }
    Box(Modifier.size(28.dp).background(color.copy(alpha = 0.14f), CircleShape), contentAlignment = Alignment.Center) {
        when {
            pending -> PulsingStatusDot(color, active = true, size = 8.dp)
            failed -> Icon(Icons.Filled.PriorityHigh, null, Modifier.size(15.dp), tint = MakoColors.statusInk(color))
            else -> Icon(Icons.Filled.Check, null, Modifier.size(15.dp), tint = MakoColors.statusInk(color))
        }
    }
}

/** A word in a status's colour on a tint of it. */
@Composable
private fun ToneChip(text: String, color: Color, modifier: Modifier = Modifier) {
    Text(
        text, style = MaterialTheme.typography.labelSmall.tabular(), fontWeight = FontWeight.SemiBold,
        color = MakoColors.statusInk(color), maxLines = 1,
        modifier = modifier.background(color.copy(alpha = 0.14f), CircleShape).padding(horizontal = 8.dp, vertical = 3.dp),
    )
}

/**
 * ToolItem is one tool call, a step of its run: how it stands, its tool,
 * and what it was for. Tapped, it shows what was given it and what came
 * back, each short, with the whole a tap away rather than scrolled within
 * the conversation.
 */
@Composable
private fun ToolItem(m: ChatMessage, focused: Boolean) {
    var open by remember(m.id, m.text) { mutableStateOf(m.error) }
    val anchor = remember { BringIntoViewRequester() }
    LaunchedEffect(focused) {
        if (focused) {
            open = true
            withFrameNanos { }
            anchor.bringIntoView()
        }
    }
    val label = remember(m.detail, m.text) { toolLabel(m.detail, m.text) }
    Column(
        Modifier.fillMaxWidth().background(if (focused) MaterialTheme.colorScheme.primaryContainer else Color.Transparent)
            .clickable(enabled = m.result.isNotEmpty() || m.text.isNotEmpty()) { open = !open }
            .padding(start = 12.dp, end = 12.dp, top = 7.dp, bottom = 7.dp)
    ) {
        Row(Modifier.bringIntoViewRequester(anchor).heightIn(min = 22.dp), verticalAlignment = Alignment.CenterVertically) {
            Box(Modifier.width(28.dp), contentAlignment = Alignment.Center) {
                when {
                    m.pending -> PulsingStatusDot(StatusColors.Working, active = true, size = 7.dp)
                    m.error -> Dot(StatusColors.Approval, size = 7.dp)
                    else -> Dot(MaterialTheme.colorScheme.outline, size = 6.dp)
                }
            }
            Spacer(Modifier.width(10.dp))
            Text(
                m.tool.ifEmpty { m.kind }, style = MaterialTheme.typography.labelMedium, fontFamily = FontFamily.Monospace,
                fontWeight = FontWeight.Medium, maxLines = 1,
                color = if (m.error) MakoColors.statusInk(StatusColors.Approval) else MaterialTheme.colorScheme.onSurface,
            )
            Spacer(Modifier.width(8.dp))
            Text(
                label, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f),
            )
            if (m.hasExitCode() && m.exitCode != 0) {
                Spacer(Modifier.width(8.dp))
                ToneChip(stringResource(R.string.tool_exit, m.exitCode), StatusColors.Approval)
            }
        }
        if (open) Column(Modifier.padding(start = 38.dp, top = 8.dp, bottom = 4.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            val shell = m.kind == "shell" || m.kind == "command"
            if (m.text.isNotBlank()) ToolDetail(stringResource(if (shell) R.string.tool_command else R.string.tool_input), m.text)
            if (m.result.isNotBlank()) ToolDetail(stringResource(R.string.tool_result), m.result)
        }
    }
}

/** How many lines of what a tool was given, or gave back, the conversation shows of it. */
private const val TOOL_DETAIL_LINES = 10

/**
 * ToolDetail is what a tool call was given, or what came back, under its
 * name: its first lines, and the whole on a screen of its own when there
 * is more, so that nothing scrolls within the conversation.
 */
@Composable
private fun ToolDetail(name: String, body: String) {
    val text = remember(body) { body.trimEnd() }
    var more by remember(body) { mutableStateOf(false) }
    var full by remember { mutableStateOf(false) }
    Column {
        Row(Modifier.heightIn(min = 24.dp), verticalAlignment = Alignment.CenterVertically) {
            Text(
                name, style = MaterialTheme.typography.labelSmall, fontWeight = FontWeight.SemiBold,
                color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.weight(1f),
            )
            if (more) Text(
                stringResource(R.string.show_all), style = MaterialTheme.typography.labelSmall, fontWeight = FontWeight.SemiBold,
                modifier = Modifier.clip(CircleShape).clickable(role = Role.Button) { full = true }.padding(horizontal = 8.dp, vertical = 5.dp),
            )
        }
        Surface(color = MaterialTheme.colorScheme.surfaceContainerHigh, shape = MakoShapes.Inset, modifier = Modifier.fillMaxWidth()) {
            Text(
                text, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace,
                maxLines = TOOL_DETAIL_LINES, overflow = TextOverflow.Ellipsis,
                onTextLayout = { more = it.hasVisualOverflow },
                modifier = Modifier.padding(horizontal = 10.dp, vertical = 8.dp),
            )
        }
    }
    if (full) FullText(name, text) { full = false }
}

/** FullText is the whole of a long text on a screen of its own, to read, select and copy. */
@Composable
private fun FullText(title: String, text: String, onClose: () -> Unit) {
    val context = LocalContext.current
    Dialog(onDismissRequest = onClose, properties = DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false)) {
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.surface) {
            Column(Modifier.fillMaxSize().safeDrawingPadding()) {
                Row(Modifier.fillMaxWidth().heightIn(min = 56.dp).padding(horizontal = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                    IconButton(onClick = onClose) { Icon(Icons.Filled.Close, stringResource(R.string.close)) }
                    Text(title, style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f))
                    TextButton(onClick = {
                        context.getSystemService(ClipboardManager::class.java)?.setPrimaryClip(ClipData.newPlainText("mako", text))
                        Toast.makeText(context, R.string.copied, Toast.LENGTH_SHORT).show()
                    }) { Text(stringResource(R.string.copy)) }
                }
                HorizontalDivider(color = MakoColors.subtleDivider)
                SelectionContainer(Modifier.weight(1f).fillMaxWidth().verticalScroll(rememberScrollState())) {
                    Text(text, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace, modifier = Modifier.padding(16.dp))
                }
            }
        }
    }
}

private fun toolIcon(kind: String): ImageVector = when (kind) {
    "shell", "command" -> Icons.Outlined.Terminal
    "edit", "multiedit", "write", "patch" -> Icons.Outlined.Edit
    "read" -> Icons.Outlined.Description
    "search" -> Icons.Outlined.Search
    "fetch", "websearch" -> Icons.Outlined.Language
    "todo", "plan" -> Icons.Outlined.Checklist
    "task" -> Icons.Outlined.SmartToy
    else -> Icons.Outlined.Build
}

@Composable
private fun SubagentSummary(active: Int, ended: Int, expanded: Boolean, modifier: Modifier = Modifier, onClick: () -> Unit) {
    Surface(
        shape = RoundedCornerShape(10.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
        modifier = modifier,
    ) {
        Row(
            Modifier.fillMaxWidth().clickable(
                role = Role.Button,
                onClickLabel = stringResource(if (expanded) R.string.subagents_collapse else R.string.subagents_expand),
                onClick = onClick,
            ).heightIn(min = 48.dp).padding(horizontal = 10.dp, vertical = 6.dp),
            horizontalArrangement = Arrangement.spacedBy(8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            if (active > 0) PulsingStatusDot(StatusColors.Working, active = true, size = 8.dp)
            else Icon(Icons.Outlined.SmartToy, null, Modifier.size(16.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
            Text(stringResource(R.string.subagents), Modifier.weight(1f), style = MaterialTheme.typography.labelLarge,
                maxLines = 1, overflow = TextOverflow.Ellipsis)
            Text(stringResource(R.string.subagents_counts, active, ended), style = MaterialTheme.typography.labelSmall.tabular(),
                color = MaterialTheme.colorScheme.onSurfaceVariant)
            Icon(if (expanded) Icons.Filled.KeyboardArrowUp else Icons.Filled.KeyboardArrowDown,
                null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

@Composable
private fun SubagentRow(sub: SubAgent, sessionRunning: Boolean, modifier: Modifier = Modifier, onClick: () -> Unit) {
    val active = sub.running && sessionRunning
    val tint = if (active) StatusColors.Working else MaterialTheme.colorScheme.onSurfaceVariant
    Surface(
        shape = RoundedCornerShape(10.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
        modifier = modifier,
    ) {
        Row(
            Modifier.fillMaxWidth().clickable(role = Role.Button, onClick = onClick)
                .heightIn(min = 48.dp).padding(horizontal = 10.dp, vertical = 8.dp),
            horizontalArrangement = Arrangement.spacedBy(8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            if (active) PulsingStatusDot(tint, active = true, size = 8.dp)
            else Icon(Icons.Outlined.SmartToy, stringResource(R.string.subagent_ended), Modifier.size(16.dp), tint = tint)
            Column(Modifier.weight(1f)) {
                Text(sub.description.ifEmpty { sub.kind }.ifEmpty { stringResource(R.string.subagent) },
                    style = MaterialTheme.typography.bodySmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                Text(dotted(sub.kind, stringResource(R.string.tool_calls, sub.toolCalls), sub.tool, sub.detail),
                    style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
            Icon(Icons.Filled.ChevronRight, null, Modifier.size(16.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

/**
 * Computes 0-based visible user turn indices only for user messages AFTER the
 * last `role == "handoff"` divider, assigning `-1` to archived pre-handoff
 * turns and non-user messages so archived turns cannot trigger conversation
 * rewind with shifted ordinals. Mirrors Desktop `chatTurns` (`gui/chat.go`).
 */
internal fun computeUserTurnIndices(messages: List<ChatMessage>): Map<ChatMessage, Int> {
    val lastHandoff = messages.indexOfLast { it.role == "handoff" }
    val indices = IdentityHashMap<ChatMessage, Int>(messages.size)
    var uIdx = 0
    messages.forEachIndexed { i, m ->
        indices[m] = if (m.role == "user" && i > lastHandoff) uIdx++ else -1
    }
    return indices
}

/**
 * Verified-anchor segment metadata for a user turn in the chat feed, covering
 * both archived pre-handoff segments (from `"handoff"` divider Result JSON)
 * and the current live segment (`segmentIndex == null`).
 */
data class TurnSegmentMeta(
    val segmentIndex: Int?,
    val segmentConvId: String,
    val segmentUserTurn: Int,
    val segmentContiguous: Boolean,
)

private data class HandoffDividerMeta(
    val segment: Int,
    val conversationId: String,
    val truncated: Boolean,
)

private fun parseHandoffDividerMeta(msg: ChatMessage): HandoffDividerMeta? {
    if (msg.role != "handoff") return null
    val raw = msg.result.trim()
    if (raw.isEmpty()) return null
    val obj = runCatching { Json.raw(raw).members() }.getOrNull() ?: return null
    val seg = obj["segment"]?.number()?.toIntOrNull() ?: return null
    if (seg < 0) return null
    return HandoffDividerMeta(
        segment = seg,
        conversationId = obj["conversation_id"]?.string().orEmpty(),
        truncated = obj["truncated"]?.bool() == true,
    )
}

/**
 * Computes per-turn segment anchor metadata across `"handoff"` dividers,
 * mirroring Desktop `chatTurnsWithSegments` (`gui/chat.go`). Archived turns
 * carry explicit `segmentIndex` and `conversation_id` from their following
 * divider; current-segment turns leave `segmentIndex == null` and use
 * [currentConvId]. When [outerTruncated] is true or [fullHistory] is false,
 * the earliest visible segment is marked non-contiguous so `segment_user_turn`
 * is omitted on `BranchSessionFromTurn`.
 */
internal fun computeTurnSegmentMeta(
    messages: List<ChatMessage>,
    fullHistory: Boolean,
    outerTruncated: Boolean,
    currentConvId: String,
): Map<ChatMessage, TurnSegmentMeta> {
    val out = IdentityHashMap<ChatMessage, TurnSegmentMeta>(messages.size)
    val dividers = ArrayList<Int>()
    messages.forEachIndexed { i, m ->
        if (m.role == "handoff") dividers += i
    }
    var runStart = 0
    for ((r, divIdx) in dividers.withIndex()) {
        val meta = parseHandoffDividerMeta(messages[divIdx])
        if (meta != null) {
            val contiguous = !meta.truncated && !(r == 0 && (outerTruncated || !fullHistory))
            var segTurn = 0
            for (j in runStart until divIdx) {
                val m = messages[j]
                if (m.role == "user") {
                    out[m] = TurnSegmentMeta(
                        segmentIndex = meta.segment,
                        segmentConvId = meta.conversationId,
                        segmentUserTurn = segTurn++,
                        segmentContiguous = contiguous,
                    )
                }
            }
        }
        runStart = divIdx + 1
    }
    val curContiguous = if (dividers.isEmpty()) (fullHistory && !outerTruncated) else fullHistory
    var segTurn = 0
    for (j in runStart until messages.size) {
        val m = messages[j]
        if (m.role == "user") {
            out[m] = TurnSegmentMeta(
                segmentIndex = null,
                segmentConvId = currentConvId,
                segmentUserTurn = segTurn++,
                segmentContiguous = curContiguous,
            )
        }
    }
    return out
}
