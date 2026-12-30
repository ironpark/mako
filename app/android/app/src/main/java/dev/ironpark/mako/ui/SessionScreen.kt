package dev.ironpark.mako.ui

import android.app.Activity
import android.content.ClipData
import android.content.ClipboardManager
import android.content.ContextWrapper
import android.widget.Toast
import androidx.activity.compose.BackHandler
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.animateColorAsState
import androidx.compose.animation.core.tween
import androidx.compose.foundation.LocalIndication
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBars
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.pager.rememberPagerState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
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
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.platform.LocalSoftwareKeyboardController
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.view.WindowCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.repeatOnLifecycle
import androidx.lifecycle.viewmodel.compose.viewModel
import com.google.protobuf.ByteString
import com.mikepenz.markdown.model.State
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.mako
import dev.ironpark.mako.net.HostFrame
import dev.ironpark.mako.net.MakoException
import dev.ironpark.mako.net.SecretSeal
import dev.ironpark.mako.net.applyHostEvent
import dev.ironpark.mako.net.applyHostSubscribed
import dev.ironpark.mako.of
import dev.ironpark.mako.term.TermSession
import dev.ironpark.mako.v2.AuthError
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.HostCancelQueued
import dev.ironpark.mako.v2.HostSendPrompt
import dev.ironpark.mako.v2.HostSetDraft
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.RunMetaPrompt
import dev.ironpark.mako.v2.ScreenDialog
import dev.ironpark.mako.v2.Search
import dev.ironpark.mako.v2.SessionAction
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SubmitMode
import dev.ironpark.mako.v2.SubscribeSession
import dev.ironpark.mako.v2.Worktree
import dev.ironpark.mako.workspace.Folder
import java.io.File
import kotlin.math.max
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull

/**
 * SessionScreen is one session: its conversation, where its agent's driver
 * reads one, and its terminal, attached while it shows, with what its agent
 * waits for you on under either. The conversation's composer types into
 * the session without the terminal, on a node that can.
 */
@OptIn(ExperimentalMaterial3Api::class, ExperimentalLayoutApi::class)
@Composable
internal fun SessionScreen(
    mesh: Mesh, node: String, id: String, onBack: () -> Unit, home: @Composable () -> Unit, onFiles: (String) -> Unit,
    onChanges: (String) -> Unit = onFiles,
    /** Where a swipe past the conversation goes, which is what home shows. */
    onHome: () -> Unit = onBack,
    onAgents: (String) -> Unit = {},
    onFile: (ChatLink.File) -> Unit = {},
    project: ProjectItem? = null,
    onPin: ((Boolean) -> Unit)? = null,
    pinned: Boolean = false,
    terminalFirst: Boolean = false,
    onView: (terminal: Boolean) -> Unit = {},
    family: List<SessionInfo> = emptyList(),
    onSelectMember: (String) -> Unit = {},
    onOpenSession: (SessionInfo) -> Unit = {},
    elsewhere: Int = 0,
    onSwitch: () -> Unit = {},
) {
    val sessions by mesh.sessions.collectAsState()
    val selfNode by mesh.self.collectAsState()
    val nodes by mesh.nodes.collectAsState()
    val session = sessions.firstOrNull { it.id == id }
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    val resources = LocalResources.current
    val lifecycle = LocalLifecycleOwner.current
    val term = remember(node, id) {
        TermSession(
            daemon = mesh.daemon,
            sessionId = id,
            nodeId = node,
            scope = scope,
            onCopy = { text ->
                context.getSystemService(ClipboardManager::class.java)?.setPrimaryClip(ClipData.newPlainText("mako", text))
            },
            awaitReconnect = { waitMs -> mesh.awaitReconnectOrDelay(node, waitMs) },
        )
    }
    val chat = session == null || session.caps and CAP_CHAT != 0
    // An agent whose conversation is not read shows its terminal alone.
    val terminalPage = if (chat) 2 else 1
    val folder = session?.project.orEmpty()
    val pager = rememberPagerState(initialPage = if (terminalFirst) terminalPage else 1) { terminalPage + if (folder.isEmpty()) 1 else 2 }
    // Each tab keeps the view it was left on, as a browser's tab keeps its place.
    LaunchedEffect(pager.settledPage) { if (pager.settledPage > 0) onView(pager.settledPage == terminalPage && chat) }
    val focus = LocalFocusManager.current
    val keyboard = LocalSoftwareKeyboardController.current
    LaunchedEffect(pager.settledPage) {
        focus.clearFocus(force = true)
        keyboard?.hide()
    }
    // An older node takes typing only on an attach, which the composer then
    // needs as well.
    val canSend = remember(nodes, node) { mesh.canSend(node) }
    val canSee = remember(nodes, node) { mesh.seesSession(node) }
    val canSleep = remember(nodes, node) { mesh.sleepsSession(node) }
    val canGoal = remember(selfNode, nodes, node) { mesh.supportsGoal(node) }
    val canRewind = remember(selfNode, nodes, node) { mesh.supportsRewind(node) }
    val supportsParity = remember(selfNode, nodes, node) { mesh.supportsProviderParity(node) }
    val supportsBranch = remember(selfNode, nodes, node) { mesh.supportsBranchSession(node) }
    val supportsLegacyOmpControls = remember(selfNode, nodes, node) { mesh.supportsOmpRpcControls(node) }
    val canCodeCheckpoints = remember(selfNode, nodes, node, session?.branch, session?.project) {
        session != null && session.branch.isNotEmpty() && session.project.isNotEmpty() && mesh.supportsCodeCheckpoints(node)
    }
    val canBranch = remember(supportsBranch, session?.caps, session?.agent) {
        session?.supportsBranching(supportsBranch) == true
    }
    val canForkTip = session?.canForkConversationTip(supportsParity) == true
    val canSideQuestion = remember(nodes, node, session?.caps) {
        session != null && mesh.supportsSideQuestion(node) && session.supportsSideQuestion()
    }
    val canSessionHost = remember(nodes, node) { mesh.supportsSessionHost(node) }
    val canRepoTrust = remember(nodes, node) { mesh.supportsRepoTrust(node) }
    val canSwitchAgent = remember(nodes, node, session?.agent) {
        session != null && session.agent != "shell" && mesh.supportsSwitchAgent(node)
    }
    val canResume = remember(nodes, node) { mesh.supportsResumeSession(node) }
    val canProcesses = remember(nodes, node) { mesh.supportsSessionProcesses(node) }
    val canMetaPrompts = remember(nodes, node) { mesh.supportsMetaPrompts(node) }
    val canSteer = remember(nodes, node) { mesh.supportsQueueSteer(node) }
    val canPromoteWorktree = remember(nodes, node, session?.repo, session?.hasWorktree(), session?.worktree?.path) {
        canPromoteSessionToWorktree(session, mesh.supportsPromoteWorktree(node))
    }
    val canSessionPorts = remember(nodes, node) { mesh.supportsSessionPorts(node) }
    val canWorktreeLeftovers = remember(nodes, node) { mesh.supportsWorktreeLeftovers(node) }
    val openInNodeBrowser = rememberNodeBrowserOpener(mesh, node)

    // Mark session attention as seen across the mesh while this screen is visible.
    LaunchedEffect(lifecycle, session?.id, session?.attentionSeq, session?.seenSeq, canSee) {
        lifecycle.lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            val current = session
            if (current != null && canSee && current.attentionSeq > current.seenSeq) {
                mesh.seeSession(current)
            }
        }
    }

    // Optimistic pending user messages for this session until logged or expired.
    var pendingMessages by remember(node, id) { mutableStateOf<List<PendingMessage>>(emptyList()) }
    var latestMessages by remember(node, id) { mutableStateOf<List<ChatMessage>>(emptyList()) }
    var pendingSeq by remember(node, id) { mutableLongStateOf(0L) }
    LaunchedEffect(pendingMessages) {
        val waitMs = nextPendingExpiryDelayMs(pendingMessages, System.currentTimeMillis()) ?: return@LaunchedEffect
        delay(waitMs)
        pendingMessages = settlePending(pendingMessages, latestMessages, System.currentTimeMillis())
    }

    // What was typed and not sent outlasts this screen and the app.
    val drafts = rememberDrafts()
    val draft = drafts[node, id]

    // Session host subscription (rev 54): sync shared draft and prompt queue across devices.
    val clientId = remember(mesh) { mesh.clientId() }
    val clientName = remember(mesh) { mesh.clientName() }
    val host = remember(node, id) { HostedSession() }
    val sendAttempt = remember(node, id) { dev.ironpark.mako.net.IdempotentAttempt(mesh::nextClientSeq) }
    val queueAttempt = remember(node, id) { dev.ironpark.mako.net.IdempotentAttempt(mesh::nextClientSeq) }
    var sendingPrompt by remember(node, id) { mutableStateOf(false) }
    var lastAdoptedHostDraft by remember(node, id) { mutableStateOf<String?>(null) }
    fun editDraft(text: String) {
        if (text == drafts[node, id]) return
        lastAdoptedHostDraft = null
        drafts[node, id] = text
        if (canSessionHost && host.draft?.text == text) {
            drafts.reconcile(node, id, text, fromSelf = true)
        }
    }
    fun insertInComposer(text: String) {
        editDraft(appendToDraft(drafts[node, id], text))
    }
    fun submitted(text: String) {
        val other = host.draft?.takeIf { it.clientId != clientId }?.text
        drafts.submitted(node, id, text, other)
    }
    LaunchedEffect(lifecycle, node, id, session?.state, canSessionHost) {
        if (!canSessionHost || session?.state != "running") {
            host.take(null)
            return@LaunchedEffect
        }
        lifecycle.lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            var backoffMs = 1_000L
            while (isActive) {
                try {
                    val lastSeq = host.state?.seq ?: 0L
                    val req = SubscribeSession.newBuilder()
                        .setNodeId(node)
                        .setSessionId(id)
                        .setClientId(clientId)
                        .setClientName(clientName)
                        .setLastSeenSeq(lastSeq)
                        .setApprovals(false)
                        .build()
                    mesh.daemon.subscribeSession(req).collect { frame ->
                        backoffMs = 1_000L
                        val previous = host.state
                        val next = when (frame) {
                            is HostFrame.Subscribed -> applyHostSubscribed(previous, frame.value)
                            is HostFrame.Event -> previous?.let { applyHostEvent(it, frame.value) }
                        }
                        host.take(next)
                        if (next == null) throw IllegalStateException("host state diverged")
                        // Queue and presence events carry the previous draft unchanged.
                        if (!next.hasDraft() && drafts[node, id].isEmpty() && frame is HostFrame.Subscribed) {
                            drafts.reconcile(node, id, "", fromSelf = false)
                        } else if (next.hasDraft() && (frame is HostFrame.Subscribed || previous?.draft != next.draft)) {
                            val before = drafts[node, id]
                            drafts.reconcile(node, id, next.draft.text, next.draft.clientId == clientId)
                            if (before != drafts[node, id]) lastAdoptedHostDraft = next.draft.text
                        }
                    }
                } catch (e: CancellationException) {
                    throw e
                } catch (_: Exception) {
                    // Reconnect silently: the conversation is read by itself meanwhile.
                } finally {
                    host.unfollowed()
                }
                mesh.awaitReconnectOrDelay(node, backoffMs)
                backoffMs = (backoffMs * 2L).coerceAtMost(10_000L)
            }
        }
    }
    LaunchedEffect(draft, canSessionHost, session?.state, sendingPrompt, host.known, host.draft?.text) {
        if (lastAdoptedHostDraft == draft) {
            lastAdoptedHostDraft = null
            return@LaunchedEffect
        }
        val pinned = sendAttempt.isPinned(draft) || queueAttempt.isPinned(draft)
        if (!shouldSyncLocalDraftToHost(
                canSessionHost = canSessionHost,
                sessionRunning = session?.state == "running",
                sendingPrompt = sendingPrompt,
                hasHostSnapshot = host.known,
                draft = draft,
                hostDraftText = host.draft?.text.orEmpty(),
                lastAdoptedHostDraft = lastAdoptedHostDraft,
                pinnedInFlight = pinned,
                localDraftDirty = drafts.pending(node, id),
            )
        ) {
            return@LaunchedEffect
        }
        delay(350L)
        if (!shouldSyncLocalDraftToHost(
                canSessionHost = canSessionHost,
                sessionRunning = session?.state == "running",
                sendingPrompt = sendingPrompt,
                hasHostSnapshot = host.known,
                draft = draft,
                hostDraftText = host.draft?.text.orEmpty(),
                lastAdoptedHostDraft = lastAdoptedHostDraft,
                pinnedInFlight = sendAttempt.isPinned(draft) || queueAttempt.isPinned(draft),
                localDraftDirty = drafts.pending(node, id),
            )
        ) {
            return@LaunchedEffect
        }
        runCatching {
            val seq = mesh.nextClientSeq()
            mesh.daemon.sessionAction(
                SessionAction.newBuilder()
                    .setNodeId(node)
                    .setSessionId(id)
                    .setClientId(clientId)
                    .setClientSeq(seq)
                    .setSetDraft(HostSetDraft.newBuilder().setText(draft).build())
                    .build(),
            )
        }
    }

    // New rev 50-59 session features state.
    var goalEditorOpen by remember(node, id) { mutableStateOf(false) }
    var promptSuggestion by remember(node, id) { mutableStateOf("") }
    var dismissedSuggestion by remember(node, id) { mutableStateOf("") }
    var sideQuestion by remember(node, id) { mutableStateOf(SideQuestionUiState()) }
    var sideQuestionJob by remember(node, id) { mutableStateOf<Job?>(null) }
    var rewindTarget by remember(node, id) { mutableStateOf<RewindTarget?>(null) }
    var branchTarget by remember(node, id) { mutableStateOf<RewindTarget?>(null) }
    var skippedHooksDismissed by remember(node, id) { mutableStateOf(false) }
    var repoTrustPath by remember(node, id) { mutableStateOf("") }

    fun dismissSideQuestion() {
        sideQuestionJob?.cancel()
        sideQuestionJob = null
        sideQuestion = SideQuestionUiState()
    }

    fun submitSideQuestion(q: String) {
        val currentSession = session ?: return
        val clean = q.trim()
        if (clean.isEmpty()) return
        sideQuestionJob?.cancel()
        sideQuestion = sideQuestion.copy(
            open = true,
            asking = false,
            draft = "",
            loading = true,
            question = clean,
            answer = "",
            mode = "",
            error = "",
        )
        sideQuestionJob = scope.launch {
            try {
                val res = mesh.askSideQuestion(currentSession, clean)
                sideQuestion = sideQuestion.copy(
                    loading = false,
                    answer = res.answer.trim(),
                    mode = res.mode,
                    error = "",
                )
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                sideQuestion = sideQuestion.copy(
                    loading = false,
                    error = e.message ?: e.toString(),
                )
            }
        }
    }

    fun openSideQuestion(initialQuestion: String = "") {
        if (initialQuestion.isNotBlank()) {
            submitSideQuestion(initialQuestion)
        } else {
            sideQuestion = sideQuestion.copy(open = true, asking = true, error = "")
        }
    }
    var question by rememberSaveable(node, id) { mutableStateOf(false) }
    var request by remember(node, id) { mutableStateOf("") }
    // Questions answered in a form: those of the approval, or those the
    // agent asks in its terminal's dialog, which its node types answers to.
    var keyed by remember(node, id) { mutableStateOf(emptyList<Question>()) }
    var form by rememberSaveable(node, id) { mutableStateOf(false) }
    var planning by rememberSaveable(node, id) { mutableStateOf(false) }
    val asked = if (session?.asks() == true) session.approval.questionsList else keyed
    // A session asleep, or restored, starts again on its conversation once
    // attached. Opening it wakes it, so what is typed in chat reaches it, as
    // sending to it does; one put to sleep while it shows is left asleep.
    val asleep = session?.state == "stopped"
    var waking by rememberSaveable(node, id) { mutableStateOf(true) }
    LaunchedEffect(session?.state) { if (session != null && !asleep) waking = false }
    val attached = if (asleep) waking
    else pager.currentPage == terminalPage || pager.targetPage == terminalPage || question || !canSend
    val shown by rememberUpdatedState(session)
    /** Wakes the session if it is asleep, and says whether it was. */
    suspend fun awaken(): Boolean {
        if (shown?.state != "stopped") return false
        waking = true
        withTimeoutOrNull(WAKE_WITHIN) {
            snapshotFlow { shown?.state }.first { it != "stopped" && it != "starting" }
            // What is sent to it goes by its terminal where its computer takes no more than that.
            if (!canSend) term.status.first { it == TermSession.Status.Live }
        } ?: throw MakoException(resources.getString(R.string.session_wake_failed))
        return true
    }
    LaunchedEffect(request, pager.settledPage, pager.isScrollInProgress) {
        if (request.isNotEmpty() && chat && pager.settledPage == 1 && !pager.isScrollInProgress) {
            if (keyed.isNotEmpty()) form = true else question = true
        }
    }
    LaunchedEffect(session?.state, session?.status) {
        if (session?.ended() == true || session?.status == "done" || session?.status == "idle") {
            question = false
            form = false
        }
    }
    LaunchedEffect(asked.isEmpty()) { if (asked.isEmpty()) form = false }
    val swipeHint = stringResource(R.string.swipe_tabs)
    LaunchedEffect(lifecycle, term, attached) {
        if (attached) lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
            while (true) {
                val run = shown?.startedAt
                term.run()
                // The session's program ended: it is attached again once it has another.
                snapshotFlow { shown?.startedAt }.first { it != run }
            }
        }
    }
    LaunchedEffect(session?.cols, session?.rows) {
        if (session != null) term.follow(session.cols, session.rows)
    }
    var renaming by remember { mutableStateOf(false) }
    var stopping by remember { mutableStateOf(false) }
    var switchingAgent by remember { mutableStateOf(false) }
    var inspectingProcesses by remember { mutableStateOf(false) }
    var inspectingPorts by remember { mutableStateOf(false) }
    var inspectingLeftovers by remember { mutableStateOf(false) }
    var worktreeSetupDismissed by remember(node, id) { mutableStateOf(false) }
    var promotingWorktree by remember { mutableStateOf(false) }
    var metaPromptRunning by remember(node, id) { mutableStateOf<String?>(null) }
    var metaPromptJob by remember(node, id) { mutableStateOf<Job?>(null) }
    var fits by remember { mutableIntStateOf(0) } // asked to fit the session to the pane, so many times
    val approvalId = session?.approval?.id.orEmpty()
    var approvalExpanded by remember(approvalId) { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    LaunchedEffect(approvalId) {
        if (approvalId.isNotEmpty()) haptic.performHapticFeedback(HapticFeedbackType.LongPress)
    }
    val act = actor()

    // Secrets typed and not yet sent, in memory alone: kept across a
    // rotation, never in saved state, dropped once their approval is gone.
    val secretDrafts = viewModel { SecretDrafts() }
    LaunchedEffect(sessions) { secretDrafts.retain(sessions) }
    val secretTooLong = stringResource(R.string.secret_too_long)

    // Preserve last dialog/approval/auth-error snapshot so cardExit collapses smoothly instead of snapping empty.
    var lastAuthError by remember(node, id) { mutableStateOf<AuthError?>(null) }
    if (session != null && session.hasAuthError()) lastAuthError = session.authError
    var lastDialog by remember(node, id) { mutableStateOf<ScreenDialog?>(null) }
    if (session != null && session.hasDialog()) lastDialog = session.dialog
    var lastApprovalSession by remember(node, id) { mutableStateOf<SessionInfo?>(null) }
    if (session != null && session.hasApproval()) lastApprovalSession = session

    val chatState = rememberChatViewState(node, id)
    var choosingActivity by remember { mutableStateOf(false) }
    // Read again as the agent turns to its work and from it: that is when its files change.
    val places = remember(node, folder) { if (folder.isEmpty()) emptyList() else listOf(Folder(node, folder)) }
    val changes = rememberChanges(mesh, nodes, places, session?.status)[places.firstOrNull()]

    val onTerminalPage = pager.currentPage == terminalPage
    // The session's actions, which its header opens.
    val menu = SessionMenu { close ->
        val runs = session?.state == "running"
        Row(Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 8.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            if (onPin != null) QuickAction(MakoIcons.Pin, stringResource(if (pinned) R.string.unpin else R.string.pin)) { close(); onPin(!pinned) }
            QuickAction(MakoIcons.Edit, stringResource(R.string.rename), enabled = session != null) { close(); renaming = true }
            if (canResume && session != null && session.ended()) QuickAction(MakoIcons.Play, stringResource(R.string.resume)) { close(); act { mesh.resumeSession(session) } }
            else QuickAction(MakoIcons.Sleep, stringResource(R.string.put_to_sleep), enabled = runs && canSleep) { close(); session?.let { act { mesh.sleepSession(it) } } }
            QuickAction(MakoIcons.Stop, stringResource(R.string.stop), enabled = session != null && !session.ended(), danger = true) { close(); stopping = true }
        }
        ListHeading(stringResource(R.string.menu_conversation))
        ActionRow(MakoIcons.Question, stringResource(R.string.answer_agent), enabled = runs, opens = true) { close(); question = true }
        if (canSideQuestion) ActionRow(
            MakoIcons.Sparkle, stringResource(R.string.side_question_menu), stringResource(R.string.side_question_note), MenuLine, enabled = runs, opens = true,
        ) { close(); openSideQuestion() }
        if (canSwitchAgent && session != null) ActionRow(
            MakoIcons.Swap, stringResource(R.string.switch_agent_menu), stringResource(R.string.switch_agent_about), MenuLine, enabled = runs, opens = true,
        ) { close(); switchingAgent = true }
        if (canForkTip && session != null) ActionRow(
            MakoIcons.Fork, stringResource(R.string.fork_conversation), stringResource(R.string.fork_conversation_note), MenuLine, opens = true,
        ) {
            close()
            act {
                val forked = mesh.forkConversationTip(session)
                Toast.makeText(context, R.string.fork_conversation_done, Toast.LENGTH_SHORT).show()
                onOpenSession(forked)
            }
        }
        val editsGoal = session.canEditGoal(canGoal)
        if (editsGoal || session.canSetGoal(canGoal, supportsBranch)) ActionRow(
            MakoIcons.Target, stringResource(if (editsGoal) R.string.goal_edit else R.string.goal_set), modifier = MenuLine, opens = true,
        ) { close(); goalEditorOpen = true }
        if (chat && !onTerminalPage) {
            ActionRow(MakoIcons.Search, stringResource(R.string.search_chat), modifier = MenuLine, opens = true) { close(); chatState.searching = true }
            ActionRow(MakoIcons.Layers, stringResource(R.string.settings_tool_activity), modifier = MenuLine, opens = true) { close(); choosingActivity = true }
        }
        ListHeading(stringResource(R.string.menu_project))
        ActionRow(MakoIcons.Folder, stringResource(R.string.project_files), enabled = session != null, opens = true) {
            close(); onFiles(session?.project.orEmpty().ifBlank { "~" })
        }
        if (session != null && session.project.isNotEmpty()) {
            ActionRow(MakoIcons.Diff, stringResource(R.string.git_changes), modifier = MenuLine, opens = true) { close(); onChanges(session.project) }
            if (mesh.readsProjectAgents(node)) ActionRow(MakoIcons.Agents, stringResource(R.string.project_agents), modifier = MenuLine, opens = true) { close(); onAgents(session.project) }
        }
        if (canProcesses && session != null) ActionRow(MakoIcons.Cpu, stringResource(R.string.processes_menu), modifier = MenuLine, enabled = runs, opens = true) {
            close(); inspectingProcesses = true
        }
        if (canSessionPorts && session != null) ActionRow(MakoIcons.Globe, stringResource(R.string.session_ports_menu), modifier = MenuLine, enabled = runs, opens = true) {
            close(); inspectingPorts = true
        }
        if (canWorktreeLeftovers && session != null && session.repo.isNotEmpty()) ActionRow(
            MakoIcons.Worktree, stringResource(R.string.worktree_leftovers_menu), modifier = MenuLine, opens = true,
        ) { close(); inspectingLeftovers = true }
        ListHeading(stringResource(R.string.menu_session))
        ActionRow(MakoIcons.Expand, stringResource(R.string.fit_screen)) {
            close()
            scope.launch { pager.animateScrollToPage(terminalPage) }
            fits++
        }
        if (canPromoteWorktree && session != null) ActionRow(MakoIcons.Worktree, stringResource(R.string.promote_worktree_menu), modifier = MenuLine, opens = true) {
            close(); promotingWorktree = true
        }
    }
    // What the agent waits for you on, in reach of the thumb that answers it: over the composer, or the terminal's keys.
    val answers by mesh.answers.held.collectAsState()
    val answered = session?.let(answers::of)
    val dock: @Composable () -> Unit = {
        Column(Modifier.heightIn(max = (LocalConfiguration.current.screenHeightDp * 0.62f).dp).verticalScroll(rememberScrollState())) {
            val showAuthError = session != null && session.hasAuthError()
            AnimatedVisibility(
                visible = showAuthError,
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                val activeAuthError = if (showAuthError) session.authError else lastAuthError
                if (activeAuthError != null) {
                    AuthErrorCard(
                        session ?: return@AnimatedVisibility, activeAuthError,
                        onTerminal = { if (showAuthError) question = true },
                        onCopyCommand = { cmd ->
                            context.getSystemService(ClipboardManager::class.java)
                                ?.setPrimaryClip(ClipData.newPlainText("command", cmd))
                            Toast.makeText(context, R.string.command_copied, Toast.LENGTH_SHORT).show()
                        },
                    )
                }
            }
            val showDialog = session != null && !session.hasApproval() && session.hasDialog()
            AnimatedVisibility(
                visible = showDialog,
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                val activeDialog = if (showDialog) session.dialog else lastDialog
                if (activeDialog != null) {
                    DialogCard(
                        session ?: return@AnimatedVisibility, activeDialog,
                        onTerminal = { if (showDialog) question = true },
                    ) { option ->
                        if (showDialog) act { mesh.answerDialog(session, option) }
                    }
                }
            }
            val showApproval = session != null && session.hasApproval() && answered == null
            AnimatedVisibility(
                visible = showApproval,
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                val active = if (showApproval) session else lastApprovalSession
                if (active != null && active.hasApproval()) {
                    val decide = { decision: String ->
                        if (showApproval) {
                            act { mesh.answer(session, decision); if (decision == "terminal") question = true }
                        }
                    }
                    when {
                        active.wantsSecret() -> {
                            val draft = secretDrafts.of(active, keep = showApproval)
                            SecretPromptCard(
                                active, draft,
                                canSeal = active.approval.secretPub.size() == SecretSeal.PUB_LEN,
                                nodeName = mesh.nodeName(active.nodeId),
                                onSend = {
                                    if (showApproval) {
                                        secretDrafts.submit(session, secretTooLong) { secret -> mesh.answerSecret(session, secret) }
                                    }
                                },
                                onDeny = {
                                    if (showApproval) {
                                        secretDrafts.deny(session) { mesh.answer(session, "deny") }
                                    }
                                },
                            )
                        }
                        active.asks() -> QuestionCard(
                            active,
                            onPick = { option -> if (showApproval) mesh.pick(session, option) },
                            onAnswer = { if (showApproval) form = true },
                            onDecision = decide,
                        )
                        active.plans() -> PlanCard(
                            active,
                            onReview = { if (showApproval) planning = true },
                            onApprove = { option -> if (showApproval) mesh.give(session, true, option) },
                            onTerminal = { decide("terminal") },
                        )
                        else -> ApprovalCard(
                            active,
                            approvalExpanded,
                            onExpand = { approvalExpanded = !approvalExpanded },
                        ) { decision, option, message ->
                            when {
                                !showApproval -> {}
                                decision == "terminal" -> act { mesh.answer(session, decision); question = true }
                                else -> mesh.give(session, decision == "allow", option, message)
                            }
                        }
                    }
                }
            }
        }
        if (session != null) UndoBar(mesh, session = session)
    }
    // Over its terminal the session's header and bar are dark with it, and the system's bars read light.
    val terminalText = rememberTerminalText()
    val systemDark = LocalMakoDark.current
    val darkChrome = onTerminalPage
    val chrome by animateColorAsState(if (darkChrome) TerminalGround else MaterialTheme.colorScheme.surface, tween(180), label = "chrome")
    val hostView = LocalView.current
    DisposableEffect(darkChrome, systemDark) {
        val bars = generateSequence(hostView.context) { (it as? ContextWrapper)?.baseContext }
            .filterIsInstance<Activity>().firstOrNull()?.window?.let { WindowCompat.getInsetsController(it, hostView) }
        bars?.isAppearanceLightStatusBars = !(darkChrome || systemDark)
        bars?.isAppearanceLightNavigationBars = !(darkChrome || systemDark)
        onDispose {
            bars?.isAppearanceLightStatusBars = !systemDark
            bars?.isAppearanceLightNavigationBars = !systemDark
        }
    }
    // Back from the terminal, or the changes, is to the conversation.
    BackHandler(pager.currentPage > 1 && chat) { scope.launch { pager.animateScrollToPage(1) } }
    // The insets beneath are the panes' own: the keyboard's, or the navigation bar's.
    SessionPager(pager, onHome = onHome, modifier = Modifier.semantics { contentDescription = swipeHint },
        header = {
        // One header over chat and terminal, which stays as they change.
        MakoTheme(dark = darkChrome || systemDark) {
        Surface(color = chrome, contentColor = MaterialTheme.colorScheme.onSurface) {
            Column {
                SessionHeader(
                    mesh, nodes, node, session, project, elsewhere,
                    terminal = onTerminalPage, text = terminalText, menu = menu,
                    onBack = onBack,
                    onProject = onSwitch,
                )
                if (pager.pageCount > 2) Segments(
                    listOfNotNull(
                        if (chat) stringResource(R.string.tab_chat) else null, stringResource(R.string.tab_terminal),
                        if (folder.isNotEmpty()) stringResource(R.string.changes) else null,
                    ),
                    pager.targetPage.coerceAtLeast(1) - 1, Modifier.padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, bottom = 6.dp),
                    counts = listOf(0, 0, changes?.filesCount ?: 0).takeLast(pager.pageCount - 1),
                ) { scope.launch { pager.animateScrollToPage(it + 1) } }
                AnimatedVisibility(
                    visible = family.size >= 2,
                    enter = MakoMotion.cardEnter,
                    exit = MakoMotion.cardExit,
                ) {
                    AgentFamilyLane(
                        family = family,
                        activeId = id,
                        nodes = nodes,
                        onSelect = onSelectMember,
                        onOpenAgents = if (session != null && session.project.isNotEmpty() && mesh.readsProjectAgents(node)) {
                            { onAgents(session.project) }
                        } else null,
                    )
                }
                val showSkippedHooks = canRepoTrust &&
                    !skippedHooksDismissed &&
                    session != null &&
                    session.hasWorktree() &&
                    session.worktree.skippedHooks.isNotEmpty()
                AnimatedVisibility(
                    visible = showSkippedHooks,
                    enter = MakoMotion.cardEnter,
                    exit = MakoMotion.cardExit,
                ) {
                    val skippedPath = session?.worktree?.skippedHooks.orEmpty()
                    if (skippedPath.isNotEmpty()) {
                        SkippedHooksBanner(
                            path = skippedPath,
                            onReview = { repoTrustPath = skippedPath },
                            onDismiss = { skippedHooksDismissed = true },
                        )
                    }
                }
                val showWorktreeSetup = !worktreeSetupDismissed &&
                    session != null &&
                    session.hasWorktreeSetup() &&
                    session.worktreeSetup.isVisibleWorktreeSetup()
                AnimatedVisibility(
                    visible = showWorktreeSetup,
                    enter = MakoMotion.cardEnter,
                    exit = MakoMotion.cardExit,
                ) {
                    if (showWorktreeSetup) {
                        WorktreeSetupBanner(
                            status = session.worktreeSetup,
                            onDismiss = { worktreeSetupDismissed = true },
                        )
                    }
                }
                val showProgramStatus = session != null &&
                    session.state == "running" &&
                    session.hasProgramStatus() &&
                    session.programStatus.isVisibleProgramStatus(session.agent)
                AnimatedVisibility(
                    visible = showProgramStatus,
                    enter = MakoMotion.cardEnter,
                    exit = MakoMotion.cardExit,
                ) {
                    if (showProgramStatus) {
                        ProgramStatusBanner(status = session.programStatus)
                    }
                }
                val showGoal = session != null && session.state == "running" && session.goal.isActiveGoal()
                AnimatedVisibility(
                    visible = showGoal,
                    enter = MakoMotion.cardEnter,
                    exit = MakoMotion.cardExit,
                ) {
                    if (showGoal) {
                        val goal = session.goal
                        val legacyOmpGoal = !supportsParity && supportsLegacyOmpControls && session.isOmpRpc() && goal.sourceRevision.isNotEmpty()
                        GoalBanner(
                            goal = goal,
                            onEdit = if (session.canEditGoal(canGoal)) ({ goalEditorOpen = true }) else null,
                            onClear = if (session.canClearGoal(canGoal)) ({
                                val rev = if (supportsParity) goal.sourceRevision else ""
                                act { mesh.goalAction(session, GOAL_ACTION_CLEAR, targetRevision = rev) }
                            }) else null,
                            onPauseResume = when {
                                supportsParity && goal.canPause && !goal.isBudgetLimited() -> ({
                                    val op = if (goal.providerStatus == "paused") GOAL_ACTION_RESUME else GOAL_ACTION_PAUSE
                                    act { mesh.goalAction(session, op, targetRevision = goal.sourceRevision) }
                                })
                                legacyOmpGoal && !goal.isBudgetLimited() -> ({
                                    val op = if (goal.providerStatus == "paused") "resume_goal" else "pause_goal"
                                    act { mesh.ompWorkGoalAction(session, op, goal.sourceRevision) }
                                })
                                else -> null
                            },
                            onDrop = when {
                                supportsParity && goal.canDrop -> ({
                                    act { mesh.goalAction(session, GOAL_ACTION_DROP, targetRevision = goal.sourceRevision) }
                                })
                                legacyOmpGoal -> ({
                                    act { mesh.ompWorkGoalAction(session, "drop_goal", goal.sourceRevision) }
                                })
                                else -> null
                            },
                        )
                    }
                }
            }
        }
        }
    }) { page ->
        if (page == 0) {
            home()
            return@SessionPager
        }
        val pageTab = if (chat) page - 1 else page
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
            Column(Modifier.fillMaxSize().consumeWindowInsets(WindowInsets.statusBars).navigationBarsPadding().imePadding()) {
                Box(Modifier.weight(1f)) {
                    if (pageTab == 0 && session != null) ChatView(
                        mesh, session, Modifier.fillMaxSize(),
                        host = host.takeIf { canSessionHost && session.state == "running" },
                        onQuestion = { r, qs -> request = r; keyed = qs },
                        onAnswer = { if (keyed.isNotEmpty()) form = true else question = true },
                        onFile = onFile,
                        pending = pendingMessages,
                        onInsert = ::insertInComposer,
                        onMessages = { msgs ->
                            latestMessages = msgs
                            pendingMessages = settlePending(pendingMessages, msgs, System.currentTimeMillis())
                        },
                        onSuggestion = { s ->
                            promptSuggestion = s
                            if (s.isEmpty() || s != dismissedSuggestion) dismissedSuggestion = ""
                        },
                        canRewindTurn = if ((canRewind || canCodeCheckpoints || canBranch) && session.caps and CAP_CHAT != 0) ({ msg, idx, fullHistory, segMeta ->
                            val currentSeg = idx >= 0
                            (currentSeg && canRewind && session.canRewindConversation(msg, idx, fullHistory, supportsParity)) ||
                                (currentSeg && canCodeCheckpoints) ||
                                (segMeta != null && session.canBranchFromTurn(msg, segMeta.segmentUserTurn, supportsBranch))
                        }) else null,
                        onRewindUserTurn = if ((canRewind || canCodeCheckpoints || canBranch) && session.caps and CAP_CHAT != 0) ({ msg, idx, fullHistory, segMeta ->
                            haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                            val target = RewindTarget(
                                message = msg,
                                userTurnIndex = idx,
                                fullHistory = fullHistory,
                                expectedConversationId = segMeta?.segmentConvId ?: session.conversationId,
                                segmentIndex = segMeta?.segmentIndex,
                                segmentUserTurn = segMeta?.segmentUserTurn ?: idx,
                                segmentContiguous = segMeta?.segmentContiguous ?: fullHistory,
                            )
                            val currentSeg = idx >= 0
                            val convAllowed = currentSeg && canRewind && session.canRewindConversation(msg, idx, fullHistory, supportsParity)
                            val codeAllowed = currentSeg && canCodeCheckpoints
                            if (!convAllowed && !codeAllowed && segMeta != null && session.canBranchFromTurn(msg, segMeta.segmentUserTurn, supportsBranch)) {
                                branchTarget = target
                            } else {
                                rewindTarget = target
                            }
                        }) else null,
                        extraWorkingSubagents = if (family.firstOrNull()?.id == session.id) {
                            family.drop(1).count { it.working() }
                        } else 0,
                        state = chatState,
                    )
                    else if (pageTab == 2) SessionChanges(changes) { onChanges(folder) }
                    else if (pageTab == 1) TerminalTab(term, fits, Modifier.fillMaxSize(), terminalText)
                }
                // On the page shown alone: what is typed into it is in one place.
                if (page == pager.currentPage) MakoTheme(dark = pageTab == 1 || systemDark) { dock() }
                AnimatedVisibility(
                    visible = asleep,
                    enter = MakoMotion.cardEnter,
                    exit = MakoMotion.cardExit,
                ) {
                    val attach by term.status.collectAsState()
                    val failed = (attach as? TermSession.Status.Failed)?.message.takeIf { waking }
                    MakoTheme(dark = pageTab == 1 || systemDark) {
                        RestingBanner(
                            stringResource(R.string.session_asleep_banner), failed ?: stringResource(R.string.session_asleep_hint),
                            stringResource(if (waking) R.string.session_waking else R.string.session_wake), enabled = !waking,
                        ) { waking = true }
                    }
                }
                if (pageTab == 0 && session != null) {
                    val links = rememberLinkOpener(mesh, session, onFile)
                    AnimatedVisibility(
                        visible = sideQuestion.open,
                        enter = MakoMotion.cardEnter,
                        exit = MakoMotion.cardExit,
                    ) {
                        if (sideQuestion.open) {
                            SideQuestionCard(
                                state = sideQuestion,
                                onDraftChange = { sideQuestion = sideQuestion.copy(draft = it) },
                                onSubmit = ::submitSideQuestion,
                                onAskAnother = { sideQuestion = sideQuestion.copy(asking = true, error = "") },
                                onCopy = { answer ->
                                    context.getSystemService(ClipboardManager::class.java)
                                        ?.setPrimaryClip(ClipData.newPlainText("mako", answer))
                                    Toast.makeText(context, R.string.copied, Toast.LENGTH_SHORT).show()
                                },
                                onSendToComposer = ::insertInComposer,
                                onDismiss = ::dismissSideQuestion,
                                onLink = links,
                            )
                        }
                    }
                    AnimatedVisibility(
                        visible = metaPromptRunning != null,
                        enter = MakoMotion.cardEnter,
                        exit = MakoMotion.cardExit,
                    ) {
                        val status = metaPromptRunning.orEmpty()
                        if (status.isNotEmpty()) {
                            Surface(
                                color = MaterialTheme.colorScheme.secondaryContainer,
                                shape = RoundedCornerShape(12.dp),
                                modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 4.dp),
                            ) {
                                Row(
                                    Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                                ) {
                                    CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                                    Text(
                                        status,
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSecondaryContainer,
                                        maxLines = 2,
                                        overflow = TextOverflow.Ellipsis,
                                        modifier = Modifier.weight(1f),
                                    )
                                    TextButton(onClick = {
                                        metaPromptJob?.cancel()
                                        metaPromptJob = null
                                        metaPromptRunning = null
                                    }) {
                                        Text(stringResource(R.string.cancel))
                                    }
                                }
                            }
                        }
                    }
                    AnimatedVisibility(
                        visible = canResume && session.state == "exited",
                        enter = MakoMotion.cardEnter,
                        exit = MakoMotion.cardExit,
                    ) {
                        RestingBanner(
                            stringResource(R.string.session_ended_banner), stringResource(R.string.session_ended_resume_hint),
                            stringResource(R.string.resume_session_menu),
                        ) { act { mesh.resumeSession(session) } }
                    }
                    val activeSuggestion = if (promptSuggestion.isNotEmpty() && promptSuggestion != dismissedSuggestion) promptSuggestion else ""
                    val queued = host.queue
                    suspend fun queuePrompt(text: String) {
                        sendingPrompt = true
                        try {
                            val seq = queueAttempt.seqFor(text)
                            mesh.daemon.sessionAction(
                                SessionAction.newBuilder()
                                    .setNodeId(node)
                                    .setSessionId(id)
                                    .setClientId(clientId)
                                    .setClientSeq(seq)
                                    .setSendPrompt(
                                        HostSendPrompt.newBuilder()
                                            .setText(text)
                                            .setQueue(true)
                                            .setClearDraft(true)
                                            .setKeys(ByteString.copyFromUtf8("\r"))
                                            .setSubmitMode(if (canSteer) SubmitMode.SUBMIT_MODE_QUEUE else SubmitMode.SUBMIT_MODE_UNSPECIFIED)
                                            .build(),
                                    )
                                    .build(),
                            )
                            queueAttempt.onSuccess()
                            submitted(text)
                        } catch (e: Throwable) {
                            queueAttempt.onError(e)
                            throw e
                        } finally {
                            sendingPrompt = false
                        }
                    }
                    suspend fun submitPrompt(text: String, submitMode: SubmitMode = SubmitMode.SUBMIT_MODE_UNSPECIFIED) {
                        // An agent just woken is not at its prompt yet: its host types what is queued once it is.
                        if (awaken() && canSessionHost) return queuePrompt(text)
                        val now = System.currentTimeMillis()
                        val msgId = ++pendingSeq
                        pendingMessages = notePending(pendingMessages, latestMessages, text, nowMs = now, id = msgId)
                        sendingPrompt = true
                        try {
                            if (canSessionHost) {
                                val seq = sendAttempt.seqFor(text)
                                mesh.daemon.sessionAction(
                                    SessionAction.newBuilder()
                                        .setNodeId(node)
                                        .setSessionId(id)
                                        .setClientId(clientId)
                                        .setClientSeq(seq)
                                        .setSendPrompt(
                                            HostSendPrompt.newBuilder()
                                                .setText(text)
                                                .setQueue(false)
                                                .setClearDraft(true)
                                                .setKeys(ByteString.copyFromUtf8("\r"))
                                                .setSubmitMode(submitMode)
                                                .build(),
                                        )
                                        .build(),
                                )
                                sendAttempt.onSuccess()
                            } else if (canSend) {
                                mesh.send(session, text, keys = "\r")
                            } else {
                                term.submit(text)
                            }
                            submitted(text)
                        } catch (e: Throwable) {
                            if (canSessionHost) sendAttempt.onError(e)
                            if (e is MakoException && e.code == MakoException.DELIVERY_UNCERTAIN) submitted(text)
                            pendingMessages = pendingMessages.filterNot { it.id == msgId }
                            throw e
                        } finally {
                            sendingPrompt = false
                        }
                    }
                    Composer(
                        mesh = mesh, session = session, text = draft, onText = ::editDraft,
                        onSend = { text ->
                            val trimmed = text.trim()
                            if (canSwitchAgent && (trimmed == "/switch" || trimmed.startsWith("/switch "))) {
                                submitted(text)
                                switchingAgent = true
                                return@Composer
                            }
                            val metaCall = if (canMetaPrompts) parseMetaPromptInvocation(trimmed) else null
                            if (metaCall != null) {
                                submitted(text)
                                metaPromptJob?.cancel()
                                metaPromptRunning = resources.getString(R.string.meta_prompt_running, metaCall.first)
                                metaPromptJob = scope.launch {
                                    try {
                                        var finalOutput = ""
                                        var finalMode = "prompt"
                                        mesh.runMetaPrompt(
                                            RunMetaPrompt.newBuilder()
                                                .setNodeId(node)
                                                .setSessionId(id)
                                                .setProjectDir(session.project)
                                                .setName(metaCall.first)
                                                .setArgs(metaCall.second)
                                                .build(),
                                        ).collect { ev ->
                                            if (ev.message.isNotBlank()) metaPromptRunning = ev.message
                                            if (ev.done) {
                                                finalOutput = ev.output
                                                finalMode = ev.mode.ifBlank { "prompt" }
                                            }
                                        }
                                        metaPromptRunning = null
                                        if (finalMode == "prompt" && finalOutput.isNotBlank()) {
                                            submitPrompt(finalOutput)
                                        } else {
                                            Toast.makeText(
                                                context,
                                                resources.getString(R.string.meta_prompt_done, metaCall.first),
                                                Toast.LENGTH_SHORT,
                                            ).show()
                                        }
                                    } catch (e: CancellationException) {
                                        metaPromptRunning = null
                                        throw e
                                    } catch (e: Throwable) {
                                        metaPromptRunning = null
                                        Toast.makeText(
                                            context,
                                            e.message.orEmpty().ifBlank { e.javaClass.simpleName },
                                            Toast.LENGTH_LONG,
                                        ).show()
                                    }
                                }
                                return@Composer
                            }
                            submitPrompt(text)
                        },
                        onInterrupt = { if (canSend) act { mesh.send(session, keys = "\u001b") } else term.send("\u001b") },
                        onOpen = { path -> onFile(ChatLink.File(path)) },
                        suggestion = activeSuggestion,
                        onDismissSuggestion = { dismissedSuggestion = promptSuggestion },
                        queuedPrompts = queued,
                        onCancelQueued = if (canSessionHost) ({ qid ->
                            act {
                                val seq = mesh.nextClientSeq()
                                mesh.daemon.sessionAction(
                                    SessionAction.newBuilder()
                                        .setNodeId(node)
                                        .setSessionId(id)
                                        .setClientId(clientId)
                                        .setClientSeq(seq)
                                        .setCancelQueued(HostCancelQueued.newBuilder().setId(qid).build())
                                        .build(),
                                )
                            }
                        }) else null,
                        canQueue = canSessionHost,
                        onQueue = if (canSessionHost) ({ text -> queuePrompt(text) }) else null,
                        canSteer = canSessionHost && canSteer,
                        onSteer = if (canSessionHost && canSteer) ({ text ->
                            submitPrompt(text, SubmitMode.SUBMIT_MODE_STEER)
                        }) else null,
                        canMetaPrompts = canMetaPrompts,
                        canSideQuestion = canSideQuestion,
                        onSideQuestion = if (canSideQuestion) ({ q -> openSideQuestion(q) }) else null,
                        compact = answered == null && (session.hasApproval() || session.hasDialog() || session.hasAuthError()),
                        controls = { SessionControls(mesh, session, chatState.usage) },
                        gauge = { chatState.usage?.let { UsageRing(it) } },
                    )
                }
            }
        }
    }

    if (question && session != null) {
        ModalBottomSheet(
            onDismissRequest = { question = false },
            sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
            sheetGesturesEnabled = false,
        ) {
            Column(Modifier.fillMaxHeight(0.85f).imePadding()) {
                Row(Modifier.fillMaxWidth().padding(horizontal = 16.dp), verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.answer_agent), Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
                    TextButton(onClick = { question = false }) { Text(stringResource(R.string.close)) }
                }
                Text(stringResource(R.string.answer_hint), Modifier.padding(horizontal = 16.dp, vertical = 8.dp),
                    style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                TerminalTab(term, 0, Modifier.weight(1f))
            }
        }
    }

    if (planning && session != null && session.plans()) {
        ModalBottomSheet(
            onDismissRequest = { planning = false },
            sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        ) {
            Column(Modifier.fillMaxHeight(0.9f).imePadding().padding(horizontal = 16.dp)) {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.plan_ready), Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
                    TextButton(onClick = {
                        planning = false
                        act { mesh.answer(session, "terminal"); question = true }
                    }) { Text(stringResource(R.string.in_terminal)) }
                }
                PlanReview(
                    session.approval, modifier = Modifier.weight(1f).padding(bottom = 16.dp),
                    onApprove = { option -> planning = false; act { mesh.answer(session, "allow", option = option) } },
                    onKeepPlanning = { why ->
                        planning = false
                        act { mesh.answer(session, "deny", message = why) }
                    },
                )
            }
        }
    }

    if (form && session != null && asked.isNotEmpty()) {
        val approval = session.asks()
        ModalBottomSheet(
            onDismissRequest = { form = false },
            sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        ) {
            Column(Modifier.fillMaxHeight(0.85f).imePadding()) {
                Row(Modifier.fillMaxWidth().padding(horizontal = 16.dp), verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.agent_asks), Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
                    TextButton(onClick = {
                        form = false
                        if (approval) act { mesh.answer(session, "terminal") }
                        question = true
                    }) { Text(stringResource(R.string.in_terminal)) }
                }
                QuestionForm(
                    asked,
                    onSubmit = { answers ->
                        form = false
                        act {
                            if (approval) mesh.answer(session, "allow", answers)
                            else mesh.answerQuestions(session, asked, answers)
                        }
                    },
                    modifier = Modifier.weight(1f).verticalScroll(rememberScrollState()).padding(16.dp),
                )
            }
        }
    }

    if (choosingActivity) {
        val shownAs by context.mako.uiPreferences.options.collectAsState()
        ToolActivitySheet(
            chatState.activity ?: shownAs.toolActivity, chatState.activity != null, onPick = { chatState.activity = it; choosingActivity = false },
        ) { choosingActivity = false }
    }
    if (renaming && session != null) RenameDialog(mesh, session, onDismiss = { renaming = false })
    if (stopping && session != null) StopDialog(session, onDismiss = { stopping = false }) { act { mesh.closeSession(session) } }
    if (switchingAgent && session != null) {
        val currentNode = nodes.firstOrNull { it.id == node } ?: selfNode?.takeIf { it.id == node }
        SwitchAgentDialog(
            mesh = mesh,
            session = session,
            node = currentNode,
            onDismiss = { switchingAgent = false },
            onSwitched = { res ->
                switchingAgent = false
                Toast.makeText(
                    context,
                    resources.getString(R.string.switch_agent_done, res.session.agent.ifBlank { session.agent }),
                    Toast.LENGTH_SHORT,
                ).show()
            },
        )
    }
    if (inspectingProcesses && session != null) {
        SessionProcessesDialog(
            mesh = mesh,
            session = session,
            onDismiss = { inspectingProcesses = false },
        )
    }
    if (inspectingPorts && session != null) {
        SessionPortsDialog(
            mesh = mesh,
            session = session,
            onOpenUrl = { url, _ -> openInNodeBrowser(url) },
            onDismiss = { inspectingPorts = false },
        )
    }
    if (inspectingLeftovers && session != null) {
        WorktreeLeftoversDialog(
            mesh = mesh,
            node = node,
            repo = session.repo,
            onDismiss = { inspectingLeftovers = false },
        )
    }
    if (promotingWorktree && session != null) {
        PromoteWorktreeDialog(
            mesh = mesh,
            session = session,
            onDismiss = { promotingWorktree = false },
            onPromoted = { res ->
                promotingWorktree = false
                val targetBranch = res.session.branch.ifEmpty { res.session.worktree.branch }
                val message = if (res.movedFiles > 0) {
                    resources.getString(R.string.promote_worktree_done_moved, targetBranch, res.movedFiles)
                } else {
                    resources.getString(R.string.promote_worktree_done, targetBranch)
                }
                Toast.makeText(context, message, Toast.LENGTH_LONG).show()
            },
        )
    }
    if (goalEditorOpen && session != null && (session.canEditGoal(canGoal) || session.canSetGoal(canGoal, supportsBranch))) {
        val active = session.goal.isActiveGoal()
        GoalEditorDialog(
            initial = if (active) session.goal.text else "",
            isActive = active,
            onDismiss = { goalEditorOpen = false },
            onSave = { objective ->
                goalEditorOpen = false
                act {
                    mesh.goalAction(session, if (active) GOAL_ACTION_EDIT else GOAL_ACTION_SET, objective)
                }
            },
        )
    }
    val activeRewind = rewindTarget
    if (activeRewind != null && session != null) {
        val canConvRewind = canRewind && session.canRewindConversation(
            activeRewind.message,
            activeRewind.userTurnIndex,
            activeRewind.fullHistory,
            supportsParity,
        )
        RewindSessionDialog(
            mesh = mesh,
            session = session,
            target = activeRewind,
            messages = latestMessages,
            canRewindConversation = canConvRewind,
            supportsProviderParity = supportsParity,
            canBranch = session.canBranchFromTurn(activeRewind.message, activeRewind.segmentUserTurn, supportsBranch),
            onBranch = {
                rewindTarget = null
                branchTarget = activeRewind
            },
            onDismiss = { rewindTarget = null },
            onForked = { forked ->
                Toast.makeText(context, R.string.rewind_forked, Toast.LENGTH_SHORT).show()
                onOpenSession(forked)
            },
            onCodeRestored = { commit ->
                Toast.makeText(context, resources.getString(R.string.rewind_code_restored, commit), Toast.LENGTH_SHORT).show()
            },
            onCodeRestoreError = { err ->
                Toast.makeText(context, resources.getString(R.string.rewind_code_restore_failed, err), Toast.LENGTH_LONG).show()
            },
        )
    }
    val activeBranch = branchTarget
    if (activeBranch != null && session != null) {
        val hostNode = remember(nodes, selfNode, session.nodeId) {
            if (selfNode?.id == session.nodeId) selfNode else nodes.firstOrNull { it.id == session.nodeId }
        }
        BranchSessionDialog(
            mesh = mesh,
            session = session,
            node = hostNode,
            target = activeBranch,
            onDismiss = { branchTarget = null },
            onBranched = { branched ->
                Toast.makeText(context, R.string.branch_created, Toast.LENGTH_SHORT).show()
                onOpenSession(branched)
            },
        )
    }
    if (repoTrustPath.isNotEmpty()) {
        RepoTrustDialog(
            mesh = mesh,
            node = node,
            path = repoTrustPath,
            onDismiss = { repoTrustPath = "" },
            onTrusted = {
                skippedHooksDismissed = true
                Toast.makeText(context, R.string.repo_trust_trusted, Toast.LENGTH_SHORT).show()
            },
        )
    }
}

/** How long a message waits for the session it wakes, in milliseconds. */
private const val WAKE_WITHIN = 30_000L

/** RestingBanner says that a session's program does not run, and offers to start it again. */
@Composable
private fun RestingBanner(title: String, hint: String, action: String, enabled: Boolean = true, onAction: () -> Unit) {
    Row(
        Modifier.fillMaxWidth().padding(horizontal = 8.dp, vertical = 3.dp).clip(MakoShapes.Card).background(MaterialTheme.colorScheme.surfaceContainerHigh)
            .padding(horizontal = 14.dp, vertical = 10.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        Column(Modifier.weight(1f)) {
            Text(title, style = MaterialTheme.typography.titleSmall)
            Text(hint, style = MaterialTheme.typography.bodySmall, color = MakoColors.faint)
        }
        MakoButton(action, onAction, enabled = enabled, small = true)
    }
}

/**
 * QuestionCard is what an agent asks you: answered with one of its options at
 * a tap, where it asks one thing of a few choices, or in a form; declined; or
 * left to its own dialog in its terminal, from the corner.
 */
@Composable
private fun QuestionCard(s: SessionInfo, onPick: (Int) -> Unit, onAnswer: () -> Unit, onDecision: (String) -> Unit) {
    val questions = s.approval.questionsList
    val quick = s.quickQuestion()
    WaitCard(s, questions.first().question, onTerminal = { onDecision("terminal") }) {
        if (questions.size > 1) Text(
            pluralStringResource(R.plurals.more_questions, questions.size - 1, questions.size - 1),
            style = MaterialTheme.typography.bodySmall, color = MakoColors.faint,
        )
        if (quick != null) {
            Column(Modifier.padding(top = 9.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                quick.optionsList.forEachIndexed { i, o -> Choice(o.label, o.description) { onPick(i) } }
            }
            Row(Modifier.fillMaxWidth().padding(top = 6.dp), horizontalArrangement = Arrangement.SpaceBetween) {
                LinkButton(stringResource(R.string.other_answer), onAnswer)
                LinkButton(stringResource(R.string.decline), { onDecision("deny") })
            }
        } else Row(Modifier.fillMaxWidth().padding(top = 10.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            MakoButton(stringResource(R.string.decline), { onDecision("deny") }, weight = Weight.Tonal)
            MakoButton(stringResource(R.string.answer), onAnswer, Modifier.weight(1f))
        }
    }
}

/** SessionChanges is what is changed and not committed where a session works; a file opens where it can be read and committed. */
@Composable
private fun SessionChanges(changes: GitChanges?, onOpen: () -> Unit) {
    val files = changes?.filesList.orEmpty()
    if (changes == null || files.isEmpty()) {
        EmptyState(stringResource(R.string.no_git_changes), "", Modifier.fillMaxSize().padding(32.dp), icon = MakoIcons.Diff)
        return
    }
    Column(Modifier.fillMaxSize()) {
        Row(Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 6.dp), verticalAlignment = Alignment.CenterVertically) {
            Text(pluralStringResource(R.plurals.files_changed, files.size, files.size), style = MaterialTheme.typography.titleSmall)
            Spacer(Modifier.width(8.dp))
            LineCounts(files.sumOf { it.added }, files.sumOf { it.removed })
            Spacer(Modifier.weight(1f))
            val into = changes.defaultBranch.takeIf { it.isNotEmpty() && it != changes.branch }
            Text(
                if (into == null) changes.branch else "${changes.branch} → $into", style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily,
                color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.atMost(0.6f),
            )
        }
        LazyColumn(Modifier.weight(1f)) {
            itemsIndexed(files, key = { _, f -> f.path }) { i, f -> ChangedFile(f, Modifier.lineAbove(i > 0, MakoSpace.Gutter), onClick = onOpen) }
        }
        MakoButton(
            stringResource(R.string.git_commit_action), onOpen, Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 8.dp), weight = Weight.Tonal,
        )
    }
}

/** SessionMenu is a session's actions, as what a sheet that close closes has in it. */
private val MenuLine: Modifier @Composable get() = Modifier.lineAbove(start = ActionInset)

/** QuickAction is one of the few things done to a session most, side by side over the rest of its menu. */
@Composable
private fun RowScope.QuickAction(icon: ImageVector, text: String, enabled: Boolean = true, danger: Boolean = false, onClick: () -> Unit) {
    val touch = remember { MutableInteractionSource() }
    val ink = if (danger) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurface
    Column(
        Modifier.weight(1f).pressScale(touch, enabled = enabled).height(56.dp).clip(MakoShapes.Inset).background(MaterialTheme.colorScheme.surfaceContainerHigh)
            .clickable(touch, LocalIndication.current, enabled = enabled, role = Role.Button, onClick = onClick).alpha(if (enabled) 1f else 0.4f),
        horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.spacedBy(4.dp, Alignment.CenterVertically),
    ) {
        Icon(icon, null, Modifier.size(19.dp), tint = ink)
        Text(text, style = MaterialTheme.typography.labelMedium, color = ink, maxLines = 1, overflow = TextOverflow.Ellipsis)
    }
}

internal class SessionMenu(val items: @Composable ColumnScope.(close: () -> Unit) -> Unit)

/**
 * SessionHeader is over the session shown: back, marked when a session
 * elsewhere waits for you; who it is, how it stands and where, which opens the
 * way to the others; and its actions, among them the size of its terminal's
 * text.
 */
@Composable
private fun SessionHeader(
    mesh: Mesh, nodes: List<Node>, node: String, session: SessionInfo?, project: ProjectItem?, elsewhere: Int,
    terminal: Boolean, text: TerminalText, menu: SessionMenu,
    onBack: () -> Unit, onProject: () -> Unit,
) {
    var open by remember { mutableStateOf(false) }
    Row(Modifier.fillMaxWidth().statusBarsPadding().height(48.dp).padding(horizontal = 4.dp), verticalAlignment = Alignment.CenterVertically) {
        // Back says, to TalkBack too, when a session elsewhere waits for you.
        val back = stringResource(R.string.back) + (if (elsewhere > 0) ", " + pluralStringResource(R.plurals.n_need_you, elsewhere, elsewhere) else "")
        CircleIconButton(MakoIcons.Back, back, onBack, marked = elsewhere > 0)
        val others = stringResource(R.string.switch_session)
        Row(
            Modifier.weight(1f).clip(MakoShapes.Inset).clickable(role = Role.Button, onClickLabel = others, onClick = onProject).height(44.dp).padding(end = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            if (session != null) {
                SessionAvatar(session, nodes, size = 28.dp)
                Spacer(Modifier.width(9.dp))
            }
            Column(Modifier.weight(1f, fill = false)) {
                Text(
                    session?.label() ?: project?.label.orEmpty(), maxLines = 1, overflow = TextOverflow.Ellipsis,
                    style = MaterialTheme.typography.titleMedium, modifier = Modifier.semantics { heading() },
                )
                Row {
                    val style = MaterialTheme.typography.bodySmall.tabular()
                    if (terminal && text.shown > 0) Text(stringResource(R.string.terminal_text_size, text.shown), style = style, color = MakoColors.faint, maxLines = 1)
                    else {
                        val stands = session?.let { if (it.needsYou()) it.waitText() else it.statusText() }.orEmpty()
                        if (stands.isNotEmpty()) Text("$stands · ", style = style, color = MakoColors.statusInk(session!!.statusColor()), maxLines = 1)
                        Text(
                            if (session == null) mesh.nodeName(node) else placeOf(project, session, mesh.nodeName(node)),
                            style = style, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
            }
            Icon(MakoIcons.Down, null, Modifier.padding(start = 6.dp).size(14.dp), tint = MakoColors.faint)
        }
        CircleIconButton(MakoIcons.More, stringResource(R.string.session_actions), { open = true })
    }
    if (open) Sheet({ open = false }) {
        if (session != null) Row(Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter), verticalAlignment = Alignment.CenterVertically) {
            SessionAvatar(session, nodes)
            Spacer(Modifier.width(MakoSpace.RowGap))
            Column(Modifier.weight(1f)) {
                Text(session.label(), style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                Text(
                    placeOf(project, session, mesh.nodeName(node)), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint,
                    maxLines = 1, overflow = TextOverflow.Ellipsis,
                )
            }
            Text(
                if (session.needsYou()) session.waitText() else session.statusText(), Modifier.padding(start = 12.dp), maxLines = 1,
                style = MaterialTheme.typography.labelMedium, fontWeight = FontWeight.SemiBold, color = MakoColors.statusInk(session.statusColor()),
            )
        }
        if (terminal) Row(Modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 8.dp), verticalAlignment = Alignment.CenterVertically) {
            Text(stringResource(R.string.text_size), style = MaterialTheme.typography.titleSmall, modifier = Modifier.weight(1f))
            TextSizeSteps(text)
        }
        menu.items(this) { open = false }
    }
}

/** TextSizeSteps is the terminal's text a size smaller and a size larger, as two halves of a pill. */
@Composable
private fun TextSizeSteps(text: TerminalText) {
    val glyph = stringResource(R.string.text_size_glyph)
    Surface(shape = CircleShape, color = MaterialTheme.colorScheme.surfaceContainerHigh) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            val smaller = stringResource(R.string.text_smaller)
            val larger = stringResource(R.string.text_larger)
            Box(
                Modifier.size(46.dp, 40.dp).clickable(enabled = !text.smallest, role = Role.Button) { text.step(-1) }
                    .clearAndSetSemantics { contentDescription = smaller },
                contentAlignment = Alignment.Center,
            ) { Text("$glyph\u2212", fontSize = 12.5.sp, fontWeight = FontWeight.SemiBold, modifier = Modifier.alpha(if (text.smallest) 0.4f else 1f)) }
            Box(Modifier.size(1.dp, 16.dp).background(MaterialTheme.colorScheme.outlineVariant))
            Box(
                Modifier.size(46.dp, 40.dp).clickable(enabled = !text.largest, role = Role.Button) { text.step(1) }
                    .clearAndSetSemantics { contentDescription = larger },
                contentAlignment = Alignment.Center,
            ) { Text("$glyph+", fontSize = 15.5.sp, fontWeight = FontWeight.SemiBold, modifier = Modifier.alpha(if (text.largest) 0.4f else 1f)) }
        }
    }
}

/**
 * Decides whether a local composer draft change should be pushed to the
 * session host via `HostSetDraft`. Crucially returns `false` before the initial
 * host subscription snapshot arrives (`!hasHostSnapshot`), preventing the
 * debounce effect from pushing an initial empty local draft and wiping a
 * daemon-seeded draft (such as `seedSessionDraft` on a newly branched session).
 */
internal fun shouldSyncLocalDraftToHost(
    canSessionHost: Boolean,
    sessionRunning: Boolean,
    sendingPrompt: Boolean,
    hasHostSnapshot: Boolean,
    draft: String,
    hostDraftText: String,
    lastAdoptedHostDraft: String?,
    pinnedInFlight: Boolean,
    localDraftDirty: Boolean,
): Boolean {
    if (!canSessionHost || !sessionRunning || sendingPrompt || pinnedInFlight) return false
    if (!hasHostSnapshot) return false
    if (lastAdoptedHostDraft == draft) return false
    if (hostDraftText == draft) return false
    return localDraftDirty || draft.isNotEmpty()
}
