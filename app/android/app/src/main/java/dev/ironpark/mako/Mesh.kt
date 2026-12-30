package dev.ironpark.mako

import android.content.Context
import android.os.Build
import android.util.Log
import androidx.core.content.edit
import dev.ironpark.mako.core.mobile.Mobile
import com.google.protobuf.ByteString
import dev.ironpark.mako.net.Daemon
import dev.ironpark.mako.net.SecretSeal
import dev.ironpark.mako.v2.Access
import dev.ironpark.mako.v2.AccessInfo
import dev.ironpark.mako.v2.AccountUsage
import dev.ironpark.mako.v2.AgentMessage
import dev.ironpark.mako.v2.AnswerApproval
import dev.ironpark.mako.v2.AnswerDialog
import dev.ironpark.mako.v2.ConfigureAgent
import dev.ironpark.mako.v2.AnswerQuestion
import dev.ironpark.mako.v2.DetectedSessionPorts
import dev.ironpark.mako.v2.GitResult
import dev.ironpark.mako.v2.GitRun
import dev.ironpark.mako.v2.BranchSessionFromTurn
import dev.ironpark.mako.v2.BranchSessionResult
import dev.ironpark.mako.v2.GoalAction
import dev.ironpark.mako.v2.KillSessionProcessResult
import dev.ironpark.mako.v2.ListWorktreeLeftovers
import dev.ironpark.mako.v2.MetaPromptEvent
import dev.ironpark.mako.v2.MetaPrompts
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.QuestionAnswer
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.OMPAction
import dev.ironpark.mako.v2.PromoteToWorktree
import dev.ironpark.mako.v2.PromoteToWorktreeResult
import dev.ironpark.mako.v2.RepoTrust
import dev.ironpark.mako.v2.RepoTrustInfo
import dev.ironpark.mako.v2.ResolveWorktreeLeftover
import dev.ironpark.mako.v2.ResolveWorktreeLeftoverResult
import dev.ironpark.mako.v2.RewindSession
import dev.ironpark.mako.v2.RoutineAction
import dev.ironpark.mako.v2.Routines
import dev.ironpark.mako.v2.RunMetaPrompt
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SessionMessages
import dev.ironpark.mako.v2.SessionProcesses
import dev.ironpark.mako.v2.SideQuestionAnswer
import dev.ironpark.mako.v2.SwitchSessionAgent
import dev.ironpark.mako.v2.SwitchSessionAgentResult
import dev.ironpark.mako.v2.WorktreeLeftovers
import dev.ironpark.mako.v2.WorkspaceState
import dev.ironpark.mako.workspace.Scope
import dev.ironpark.mako.workspace.ShownWorkspace
import dev.ironpark.mako.workspace.chooseWorkspace
import dev.ironpark.mako.workspace.giveDirsDelta
import dev.ironpark.mako.workspace.pinScopeDelta
import dev.ironpark.mako.workspace.pinSessionDelta
import dev.ironpark.mako.workspace.putBackDelta
import dev.ironpark.mako.workspace.takeOutDelta
import dev.ironpark.mako.workspace.workspaceComputers
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharedFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asSharedFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.dropWhile
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import java.io.File
import java.io.IOException
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong

/**
 * Mesh is what the app knows of the mesh, through the node it runs: the
 * nodes, their sessions, who lets this device in, and the workspace. It starts the node,
 * then follows the node's watch, asking again for what changed; the watch
 * also keeps the daemons waiting for this device's answers to approvals.
 * While the app is on screen, the sessions are asked for now and then
 * besides, for when each last printed, which the watch does not report.
 */
class Mesh(
    private val context: Context,
    private val scope: CoroutineScope,
    private val foreground: StateFlow<Boolean>,
) {
    sealed interface State {
        data object Starting : State
        data object Running : State
        data class Failed(val message: String) : State

        /** Disconnected by the user, and so until they connect again. */
        data object Stopped : State
    }

    /** Outlasts the app, for its next run not to connect a device its user disconnected. */
    private val prefs = context.getSharedPreferences("mesh", Context.MODE_PRIVATE)

    private val _state = MutableStateFlow(if (prefs.getBoolean(STOPPED, false)) State.Stopped else State.Starting)
    val state: StateFlow<State> = _state.asStateFlow()

    private val _self = MutableStateFlow<Node?>(null)
    /** This device's node. */
    val self: StateFlow<Node?> = _self.asStateFlow()

    private val _nodes = MutableStateFlow<List<Node>>(emptyList())
    /** The other nodes, as this device's node knows them. */
    val nodes: StateFlow<List<Node>> = _nodes.asStateFlow()

    private val _sessions = MutableStateFlow<List<SessionInfo>>(emptyList())
    val sessions: StateFlow<List<SessionInfo>> = _sessions.asStateFlow()

    private val _loaded = MutableStateFlow(false)
    /** Whether the sessions have come since the node started, or long enough has passed for none to mean none. */
    val loaded: StateFlow<Boolean> = _loaded.asStateFlow()

    private val _access = MutableStateFlow<AccessInfo?>(null)
    val access: StateFlow<AccessInfo?> = _access.asStateFlow()

    private val _workspace = MutableStateFlow(ShownWorkspace())
    /**
     * The workspace shown: this device's node's, or a computer's, as
     * [chooseWorkspace] picks it. Asked for as the watch starts, when this
     * node's changes, and when the computers that may be shown, or what
     * their records say of their workspaces, change. Empty while none
     * holds one, or none is new enough to say.
     */
    val workspace: StateFlow<ShownWorkspace> = _workspace.asStateFlow()

    private val _peers = MutableStateFlow<List<String>>(emptyList())
    /** The addresses this device always links to. */
    val peers: StateFlow<List<String>> = _peers.asStateFlow()

    private val _nodeRecovered = MutableSharedFlow<String>(extraBufferCapacity = 32)
    /**
     * Emits a node ID whenever that peer transitions from unreachable/linking to
     * reachable, or `"*"` when the local daemon watch reconnects, so streaming
     * subscribers can wake immediately from reconnect backoff.
     */
    val nodeRecovered: SharedFlow<String> = _nodeRecovered.asSharedFlow()

    /**
     * Monotonic client_seq generator for idempotent SessionActions, seeded from
     * wall time so re-entering a session or restarting the app never collides
     * with recently remembered server sequence numbers.
     */
    private val clientSeqGen = AtomicLong(System.currentTimeMillis() * 1_000L)
    fun nextClientSeq(): Long = clientSeqGen.incrementAndGet()

    /**
     * Sleeps up to [delayMs], returning early if [nodeId] (or the local node watch)
     * recovers connectivity in the meantime.
     */
    suspend fun awaitReconnectOrDelay(nodeId: String, delayMs: Long) {
        if (delayMs <= 0L) return
        withTimeoutOrNull(delayMs) {
            nodeRecovered.first { it == "*" || it == nodeId }
        }
    }

    val daemon = Daemon { Mobile.socket().ifEmpty { null } }

    /** What was allowed or denied on this phone, held a moment to be taken back. */
    val answers = AnswerQueue(scope) { a ->
        answer(a.node, a.session, a.approval, if (a.allow) "allow" else "deny", a.picked, option = a.option, message = a.message)
    }

    /** Other nodes' loopback ports, forwarded to this phone's. */
    val tunnels = dev.ironpark.mako.net.Tunnels(daemon)

    private var job: Job? = null
    private val lifecycleMutex = Mutex()
    @Volatile
    private var wantRunning = false

    /** Starts the node, unless it runs, and follows it. */
    @Synchronized
    fun start() {
        wantRunning = true
        if (job?.isActive == true) return
        prefs.edit { remove(STOPPED) }
        _state.value = State.Starting
        job = scope.launch(Dispatchers.IO) {
            val started = lifecycleMutex.withLock {
                if (!wantRunning || !isActive) return@withLock false
                try {
                    val dir = File(context.filesDir, "mako").apply { mkdirs() }
                    Mobile.start(dir.path, context.cacheDir.path, deviceName())
                } catch (e: Exception) {
                    enter(State.Failed(e.message ?: e.toString()))
                    return@withLock false
                }
                if (!wantRunning) {
                    Mobile.stop()
                    return@withLock false
                }
                isActive
            }
            if (!started || !enter(State.Running)) return@launch
            refreshPeers()
            // Peers' sessions come with their state, a moment after they
            // link: until then, none may yet mean some.
            launch {
                delay(SETTLE)
                _loaded.value = true
            }
            launch { follow() }
            launch { for (w in workspaceWanted) refreshWorkspace() }
            var resuming = false
            foreground.collectLatest { shown ->
                if (shown && resuming) Mobile.refreshDiscovery()
                resuming = !shown
                while (shown) {
                    refreshSessions()
                    // A computer whose record says nothing of its workspace,
                    // reached through another or too old, is asked again too.
                    if (workspaceUnheard()) askWorkspace()
                    delay(POLL)
                }
            }
        }
    }

    /** Shows how the start under way went, unless it was stopped meanwhile; returns whether it did. */
    private fun CoroutineScope.enter(state: State): Boolean = synchronized(this@Mesh) {
        if (isActive) _state.value = state
        isActive
    }

    /** Stops following the node, and the node, as the user asks: it stays stopped until [start]. */
    @Synchronized
    fun stop() {
        wantRunning = false
        job?.cancel()
        job = null
        prefs.edit { putBoolean(STOPPED, true) }
        _state.value = State.Stopped
        scope.launch(Dispatchers.IO) {
            lifecycleMutex.withLock {
                if (!wantRunning) {
                    tunnels.closeAll()
                    Mobile.stop()
                    forget()
                }
            }
        }
    }

    /** Lets go of what the node told, once it is stopped; what was asked of it before is too late to show. */
    private fun forget() {
        _self.value = null
        _nodes.value = emptyList()
        _access.value = null
        synchronized(closed) {
            sessionsShown = sessionsAsked.get()
            _sessions.value = emptyList()
        }
        _loaded.value = false
        synchronized(workspaceAsked) {
            workspaceShown = workspaceAsked.get()
            _workspace.value = ShownWorkspace()
        }
    }

    /**
     * Follows the node's watch, starting it again when it breaks. What
     * changes while the last change is asked for is asked for together,
     * once.
     */
    private suspend fun follow() {
        var backoffMs = 250L
        var hadDisconnect = false
        while (true) {
            refreshAll()
            try {
                coroutineScope {
                    val changed = AtomicInteger(0)
                    val wake = Channel<Unit>(Channel.CONFLATED)
                    val asking = launch {
                        for (w in wake) {
                            val c = changed.getAndSet(0)
                            if (c and NODES != 0) refreshNodes()
                            // A computer that came or went, or says its workspace changed.
                            val workspace = c and WORKSPACE != 0 || computersNow() != workspaceAskedOf
                            if (c and SESSIONS != 0) refreshSessions()
                            if (c and ACCESS != 0) refreshAccess()
                            if (workspace) askWorkspace()
                        }
                    }
                    try {
                        daemon.watch().collect { c ->
                            backoffMs = 250L
                            if (hadDisconnect) {
                                hadDisconnect = false
                                _nodeRecovered.tryEmit("*")
                            }
                            changed.updateAndGet {
                                it or (if (c.nodes) NODES else 0) or (if (c.sessions) SESSIONS else 0) or
                                    (if (c.access) ACCESS else 0) or (if (c.workspace) WORKSPACE else 0)
                            }
                            wake.trySend(Unit)
                        }
                    } finally {
                        asking.cancel()
                    }
                }
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                Log.d(TAG, "watch ended: ${e.message}")
            }
            hadDisconnect = true
            delay(backoffMs)
            backoffMs = (backoffMs * 2L).coerceAtMost(5_000L)
        }
    }

    /**
     * Asks for the nodes, the sessions and the access again, and for the
     * workspace, which comes on its own ([askWorkspace]).
     */
    suspend fun refreshAll() {
        refreshNodes()
        refreshSessions()
        refreshAccess()
        askWorkspace()
    }

    suspend fun refreshNodes() {
        quietly {
            val prevById = _nodes.value.associateBy { it.id }
            val all = daemon.nodes()
            val me = all.firstOrNull { it.source == "self" }
            val others = all.filter { it.source != "self" }.sortedBy { it.name.lowercase() }
            _self.value = me
            _nodes.value = others
            for (n in others) {
                if (n.hasSessionRoute() && prevById[n.id]?.hasSessionRoute() != true) {
                    _nodeRecovered.tryEmit(n.id)
                }
            }
        }
    }

    /**
     * The computers whose workspace may be shown, with the digest each
     * one's record gives of it: when these change, the workspace is asked
     * for again. [workspaceAskedOf] is theirs as the last ask found them.
     */
    private fun computersNow(): List<Pair<String, String>> = workspaceComputers(_nodes.value).map { n ->
        n.id to n.workspaceDigest.toByteArray().joinToString("") { "%02x".format(it) }
    }

    @Volatile private var workspaceAskedOf: List<Pair<String, String>>? = null

    /** Whether the computer whose workspace is shown says nothing of it in its record, which then cannot say it changed. */
    private fun workspaceUnheard(): Boolean {
        val node = _workspace.value.node ?: return false
        return _nodes.value.firstOrNull { it.id == node }?.workspaceDigest?.isEmpty ?: true
    }

    private val closed = ClosedSessions()
    private val held = HeldSessions()
    private val seenTracker = SeenTracker()
    private val sessionsAsked = java.util.concurrent.atomic.AtomicLong()
    private var sessionsShown = 0L

    /**
     * Lists the sessions again. Lists asked for at once, by the watch and
     * after a close, can come back in any order; only one asked for after
     * the list shown replaces it, so an older one never brings back what a
     * newer one left out. The sessions of a computer that cannot be
     * reached now stay as it last reported them ([HeldSessions]).
     */
    suspend fun refreshSessions() {
        quietly {
            val asked = sessionsAsked.incrementAndGet()
            val list = daemon.sessions()
            synchronized(closed) {
                if (asked > sessionsShown) {
                    sessionsShown = asked
                    val now = System.currentTimeMillis()
                    _sessions.value = held.merge(closed.filter(list, now), _nodes.value, now)
                }
            }
            seenTracker.retain(_sessions.value)
            if (_sessions.value.isNotEmpty()) _loaded.value = true
        }
    }

    suspend fun refreshAccess() {
        quietly { _access.value = daemon.access(Access.getDefaultInstance()) }
    }

    private val workspaceAsked = java.util.concurrent.atomic.AtomicLong()
    private var workspaceShown = 0L

    /**
     * Asks for the workspace again, asked for on its own: reading it may
     * wait on a computer whose link has silently died until the request
     * times out, and the nodes and the sessions must not wait with it.
     * Asks made while one is under way come together, as one after it.
     */
    private val workspaceWanted = Channel<Unit>(Channel.CONFLATED)

    fun askWorkspace() {
        workspaceWanted.trySend(Unit)
    }

    /**
     * Asks for the workspace again. As with the sessions, only an answer
     * to a request made after the one shown replaces it, so an edit's
     * answer and a watch's are taken in the order they were asked.
     */
    private suspend fun refreshWorkspace() {
        quietly {
            workspaceAskedOf = computersNow()
            showWorkspace {
                val own = daemon.workspace().state
                chooseWorkspace(own, workspaceComputers(_nodes.value), _workspace.value) { node ->
                    try {
                        daemon.workspaceOf(node).state
                    } catch (e: CancellationException) {
                        throw e
                    } catch (e: Exception) {
                        Log.d(TAG, "workspace of $node: ${e.message}")
                        null
                    }
                }
            }
        }
    }

    /** Shows the workspace ask gives, unless an answer to a later request is shown already. */
    private suspend fun showWorkspace(ask: suspend () -> ShownWorkspace) {
        val asked = workspaceAsked.incrementAndGet()
        val shown = ask()
        synchronized(workspaceAsked) {
            if (asked > workspaceShown) {
                workspaceShown = asked
                _workspace.value = shown
            }
        }
    }

    /**
     * Gives the node holding the workspace shown the edit delta makes of
     * its state, and shows what it holds after.
     */
    private suspend fun edit(delta: (WorkspaceState) -> WorkspaceState) {
        val shown = _workspace.value
        if (!shown.editable) return
        val d = delta(shown.state)
        if (d.serializedSize > 0) showWorkspace { shown.copy(state = daemon.updateWorkspace(d, shown.node.orEmpty()).state) }
    }

    /** Pins a session to the top of the list on every node sharing the workspace, or unpins it. */
    suspend fun pinSession(s: SessionInfo, pin: Boolean) = edit { pinSessionDelta(it, s.id, pin) }

    /** Pins a project, or a folder of one, to the top of the list, or unpins it. */
    suspend fun pinScope(scope: Scope, pin: Boolean) = edit { pinScopeDelta(it, scope, pin) }

    /** Has an agent started in one of a project's folders given the others, or not. */
    suspend fun giveDirs(project: String, on: Boolean) = edit { giveDirsDelta(it, project, on) }

    /** Takes a folder, or a repository, out of the project it was put together into. */
    suspend fun takeOut(project: String, root: String) = edit { takeOutDelta(it, project, root) }

    /** Puts back what was taken out of a project. */
    suspend fun putBack(project: String, root: String) = edit { putBackDelta(it, project, root) }

    private fun refreshPeers() {
        _peers.value = runCatching { Mobile.peers().lines().filter { it.isNotBlank() } }.getOrDefault(emptyList())
    }

    /** Has the node link to addr from now on, without restarting it. */
    suspend fun addPeer(addr: String) = withContext(Dispatchers.IO) {
        Mobile.addPeer(addr)
        refreshPeers()
    }

    suspend fun removePeer(addr: String) = withContext(Dispatchers.IO) {
        Mobile.removePeer(addr)
        refreshPeers()
    }

    suspend fun rename(name: String) = withContext(Dispatchers.IO) {
        Mobile.rename(name)
        refreshNodes()
    }

    /** Asks node to let this device in, saying note. */
    suspend fun askToJoin(node: String, note: String) {
        _access.value = daemon.access(Access.newBuilder().setOp("request").setNodeId(node).setNote(note).build())
    }

    /**
     * Joins the computer whose pairing code's link is link: asks it, with
     * the code's token, to let this device in, which it does at once, and
     * links to it from then on. Returns the computer's name.
     */
    suspend fun join(link: String, note: String): String {
        val info = daemon.access(Access.newBuilder().setOp("join").setKey(link).setNote(note).build())
        _access.value = info
        withContext(Dispatchers.IO) { refreshPeers() }
        refreshNodes()
        return info.joined
    }

    suspend fun answer(
        s: SessionInfo, decision: String, answers: List<QuestionAnswer> = emptyList(), option: String = "", message: String = "",
    ) = answer(s.nodeId, s.id, s.approval.id, decision, answers, option, message)

    /**
     * Answers the approval of a session, and its questions, if it asks
     * any, with answers, one each; allowed with the approval's option of
     * that id, or denied telling the agent message. The node refuses one
     * answered or withdrawn.
     */
    suspend fun answer(
        node: String, session: String, approval: String, decision: String,
        answers: List<QuestionAnswer> = emptyList(), option: String = "", message: String = "",
        withinMs: Int = Daemon.DEFAULT_CALL_TIMEOUT_MS,
    ) {
        daemon.answer(
            AnswerApproval.newBuilder()
                .setNodeId(node)
                .setSessionId(session)
                .setApprovalId(approval)
                .setDecision(decision)
                .addAllAnswers(answers)
                .setOption(option)
                .setMessage(message)
                .build(),
            withinMs = withinMs,
        )
        refreshSessions()
    }

    /**
     * Answers the secret the approval of s asks for with secret, sealed to
     * the approval's one-time key so that only the session's daemon opens
     * it (docs/protocol.md, Secrets). Unlike other answers, it waits for the
     * node's reply: a refusal throws, and the card keeps what was typed.
     * The caller clears secret once this returns.
     */
    suspend fun answerSecret(s: SessionInfo, secret: ByteArray) {
        val a = s.approval
        val sealed = withContext(Dispatchers.Default) {
            SecretSeal.seal(a.secretPub.toByteArray(), s.id, a.id, secret)
        }
        try {
            daemon.answer(
                AnswerApproval.newBuilder()
                    .setNodeId(s.nodeId)
                    .setSessionId(s.id)
                    .setApprovalId(a.id)
                    .setDecision("allow")
                    .setSecret(ByteString.copyFrom(sealed))
                    .build()
            )
        } finally {
            sealed.fill(0)
        }
        refreshSessions()
    }

    /** Sets the session's agent's permission mode, model, effort, or fast mode. */
    suspend fun configure(
        s: SessionInfo,
        mode: String = "",
        model: String = "",
        effort: String = "",
        fastMode: Boolean? = null,
    ) {
        val req = ConfigureAgent.newBuilder()
            .setNodeId(s.nodeId)
            .setSessionId(s.id)
            .setMode(mode)
            .setModel(model)
            .setEffort(effort)
        if (fastMode != null) req.setFastMode(fastMode)
        val updated = daemon.configure(req.build())
        if (updated.id.isNotEmpty()) replaceSession(updated)
        refreshSessions()
    }

    /** Sets, edits, clears, pauses, resumes, or drops a session's tracked long-running goal (rev 51; pause/resume/drop rev 77). */
    suspend fun goalAction(
        s: SessionInfo,
        action: String,
        objective: String = "",
        targetRevision: String = "",
    ): SessionInfo {
        val builder = GoalAction.newBuilder()
            .setNodeId(s.nodeId)
            .setSessionId(s.id)
            .setAction(action)
            .setObjective(objective)
        if (targetRevision.isNotEmpty()) {
            builder.setTargetRevision(targetRevision)
        }
        val updated = daemon.goalAction(builder.build())
        if (updated.id.isNotEmpty()) replaceSession(updated)
        refreshSessions()
        return updated
    }

    /**
     * Legacy (< rev 77) OMP RPC goal control via OMPAction ("pause_goal",
     * "resume_goal", "drop_goal") for peers running rev 75..76.
     */
    suspend fun ompWorkGoalAction(s: SessionInfo, op: String, goalId: String) {
        val escaped = buildString(goalId.length + 2) {
            append('"')
            for (ch in goalId) {
                when (ch) {
                    '"' -> append("\\\"")
                    '\\' -> append("\\\\")
                    '\n' -> append("\\n")
                    '\r' -> append("\\r")
                    '\t' -> append("\\t")
                    else -> append(ch)
                }
            }
            append('"')
        }
        val req = OMPAction.newBuilder()
            .setNodeId(s.nodeId)
            .setSessionId(s.id)
            .setCommand("work.$op")
            .setInput(ByteString.copyFromUtf8("{\"id\":$escaped}"))
            .build()
        daemon.ompAction(req)
        refreshSessions()
    }

    /** Reads session-independent account usage/quotas on [node] (revision 50). */
    suspend fun accountUsage(node: String, refresh: Boolean = false): AccountUsage =
        daemon.accountUsage(node, refresh)

    /** Non-destructively forks a session's conversation before a chosen user turn (revision 50). */
    suspend fun rewindSession(
        s: SessionInfo,
        messageId: String,
        userTurnIndex: Int,
        expectedConversationId: String = "",
    ): SessionInfo {
        val builder = RewindSession.newBuilder()
            .setNodeId(s.nodeId)
            .setSessionId(s.id)
            .setMessageId(messageId)
            .setUserTurnIndex(userTurnIndex)
        if (expectedConversationId.isNotEmpty()) {
            builder.setExpectedConversationId(expectedConversationId)
        }
        val forked = daemon.rewindSession(builder.build())
        refreshSessions()
        return forked
    }

    /** Clones the session's current conversation tip into a new session (revision 77). */
    suspend fun forkConversationTip(s: SessionInfo): SessionInfo {
        val forked = daemon.rewindSession(
            RewindSession.newBuilder()
                .setNodeId(s.nodeId)
                .setSessionId(s.id)
                .setForkTip(true)
                .setExpectedConversationId(s.conversationId)
                .build(),
        )
        refreshSessions()
        return forked
    }

    /**
     * Non-destructively branches a new session from strictly before a verified
     * user turn without stopping or mutating [s] (revision 78).
     */
    suspend fun branchSessionFromTurn(
        s: SessionInfo,
        messageId: String,
        promptSha256: String,
        segmentIndex: Int? = null,
        segmentUserTurn: Int? = null,
        expectedConversationId: String = "",
        targetAgent: String = "",
        targetProfile: String = "",
    ): BranchSessionResult {
        val req = buildBranchSessionRequest(
            nodeId = s.nodeId,
            sourceSessionId = s.id,
            messageId = messageId,
            promptSha256 = promptSha256,
            segmentIndex = segmentIndex,
            segmentUserTurn = segmentUserTurn,
            expectedConversationId = expectedConversationId,
            targetAgent = targetAgent,
            targetProfile = targetProfile,
        )
        val res = daemon.branchSessionFromTurn(req)
        refreshSessions()
        return res
    }

    /** Lists code checkpoints for session [s] at its project root (revision 53). */
    suspend fun listCheckpoints(s: SessionInfo): GitResult =
        daemon.gitRun(
            GitRun.newBuilder()
                .setNodeId(s.nodeId)
                .setRoot(s.project)
                .setOp("list_checkpoints")
                .setMessage(s.id)
                .build(),
        )

    /** Restores code at session [s]'s project root to checkpoint [commit] (revision 53). */
    suspend fun restoreCheckpoint(s: SessionInfo, commit: String): GitResult =
        daemon.gitRun(
            GitRun.newBuilder()
                .setNodeId(s.nodeId)
                .setRoot(s.project)
                .setOp("restore_checkpoint")
                .setCommit(commit)
                .build(),
        )

    /** Asks a quick side question (/btw) without interrupting an active turn (revision 59). */
    suspend fun askSideQuestion(s: SessionInfo, question: String): SideQuestionAnswer =
        daemon.askSideQuestion(s.nodeId, s.id, question)

    /** Hands off a session mid-flight to another agent/profile/model (revision 60). */
    suspend fun switchSessionAgent(
        s: SessionInfo,
        agent: String,
        profile: String = "",
        model: String = "",
        effort: String = "",
        budgetTokens: Int = 0,
        note: String = "",
    ): SwitchSessionAgentResult {
        val req = SwitchSessionAgent.newBuilder()
            .setNodeId(s.nodeId)
            .setSessionId(s.id)
            .setAgent(agent)
            .setProfile(profile)
            .setModel(model)
            .setEffort(effort)
            .setBudgetTokens(budgetTokens)
            .setNote(note)
            .build()
        val result = daemon.switchSessionAgent(req)
        refreshSessions()
        return result
    }

    /** Restarts an exited or sleeping session in place (revision 61). */
    suspend fun resumeSession(s: SessionInfo): SessionInfo {
        val resumed = daemon.resumeSession(s.nodeId, s.id)
        refreshSessions()
        return resumed
    }

    /** Moves an existing main-checkout session into a new git worktree in place (revision 64). */
    suspend fun promoteToWorktree(
        s: SessionInfo,
        branch: String = "",
        base: String = "",
        keepMainChanges: Boolean = false,
    ): PromoteToWorktreeResult {
        val req = PromoteToWorktree.newBuilder()
            .setNodeId(s.nodeId)
            .setSessionId(s.id)
            .setBranch(branch.trim())
            .setBase(base.trim())
            .setKeepMainChanges(keepMainChanges)
            .build()
        val result = daemon.promoteToWorktree(req)
        if (result.hasSession() && result.session.id.isNotEmpty()) replaceSession(result.session)
        refreshSessions()
        return result
    }

    /** Lists orphaned or interrupted worktree promotion entries on [node] (revision 80). */
    suspend fun listWorktreeLeftovers(
        node: String,
        repo: String = "",
        sessionId: String = "",
    ): WorktreeLeftovers = daemon.listWorktreeLeftovers(
        ListWorktreeLeftovers.newBuilder()
            .setNodeId(node)
            .setRepo(repo)
            .setSessionId(sessionId)
            .build(),
    )

    /** Resolves a leftover worktree promotion entry by token ("resume_move", "keep", or "retire") (revision 80). */
    suspend fun resolveWorktreeLeftover(
        node: String,
        token: String,
        action: String,
        allowModified: Boolean = false,
        allowUntracked: Boolean = false,
        deleteBranch: Boolean = false,
    ): ResolveWorktreeLeftoverResult {
        val result = daemon.resolveWorktreeLeftover(
            ResolveWorktreeLeftover.newBuilder()
                .setNodeId(node)
                .setToken(token)
                .setAction(action)
                .setAllowModified(allowModified)
                .setAllowUntracked(allowUntracked)
                .setDeleteBranch(deleteBranch)
                .build(),
        )
        if (result.hasSession() && result.session.id.isNotEmpty()) replaceSession(result.session)
        refreshSessions()
        return result
    }

    /** Detects listening TCP ports from a session's process tree and terminal screen (revision 89). */
    suspend fun detectSessionPorts(s: SessionInfo): DetectedSessionPorts =
        daemon.detectSessionPorts(s.nodeId, s.id)

    /** Sends a user message into a session's agent inbox (revision 83). */
    suspend fun sendAgentMessage(node: String, sessionId: String, text: String): AgentMessage =
        daemon.sendAgentMessage(node, sessionId, text)

    /** Streams inter-agent messages for a session (revision 83). */
    fun watchMessages(node: String, sessionId: String, afterId: Long = 0L): Flow<SessionMessages> =
        daemon.watchMessages(node, sessionId, afterId)

    /** Lists live OS processes spawned by a session (revision 84). */
    suspend fun listSessionProcesses(s: SessionInfo): SessionProcesses =
        daemon.listSessionProcesses(s.nodeId, listOf(s.id))

    /** Stops a child process running under a session (revision 84). */
    suspend fun killSessionProcess(s: SessionInfo, pid: Int): KillSessionProcessResult =
        daemon.killSessionProcess(s.nodeId, s.id, pid)

    /** Lists resolved Meta Prompts v2 for a project/session (revision 79). */
    suspend fun listMetaPrompts(node: String, sessionId: String = "", projectDir: String = ""): MetaPrompts =
        daemon.listMetaPrompts(node, sessionId, projectDir)

    /** Executes a Meta Prompt v2 on its node, streaming progress events (revision 79). */
    fun runMetaPrompt(req: RunMetaPrompt): Flow<MetaPromptEvent> = daemon.runMetaPrompt(req)

    /** Lists routines and recent runs on [node] (revision 53). */
    suspend fun listRoutines(node: String, runs: Int = 20): Routines =
        daemon.listRoutines(node, runs)

    /** Acts on a routine on its node (revision 53). */
    suspend fun routineAction(req: RoutineAction): Routines {
        val result = daemon.routineAction(req)
        if (result.hasSession() && result.session.id.isNotEmpty()) refreshSessions()
        return result
    }

    /** Shows, trusts, revokes, or lists trusted repository command files (revision 55). */
    suspend fun repoTrust(req: RepoTrust): RepoTrustInfo = daemon.repoTrust(req)

    /** Stable client ID for this Android device's session host subscriptions and actions. */
    fun clientId(): String {
        val selfId = _self.value?.id.orEmpty()
        return if (selfId.isNotEmpty()) "android:$selfId" else "android:${deviceName().replace(Regex("[^A-Za-z0-9._-]"), "_")}"
    }

    /** Human-readable front-end name shown to other session host clients. */
    fun clientName(): String = "android (${_self.value?.name?.ifEmpty { null } ?: deviceName()})"

    /** Picks option, by its index, of the dialog the session's agent shows in its terminal. */
    suspend fun answerDialog(s: SessionInfo, option: Int) {
        daemon.answer(
            AnswerDialog.newBuilder()
                .setNodeId(s.nodeId)
                .setSessionId(s.id)
                .setDialogId(s.dialog.id)
                .setOption(option)
                .build()
        )
        refreshSessions()
    }

    /** Answers questions the session's agent asks in its terminal's dialog, typed there. */
    suspend fun answerQuestions(s: SessionInfo, questions: List<Question>, answers: List<QuestionAnswer>) {
        daemon.answer(
            AnswerQuestion.newBuilder()
                .setNodeId(s.nodeId)
                .setSessionId(s.id)
                .addAllQuestions(questions)
                .addAllAnswers(answers)
                .build()
        )
        refreshSessions()
    }

    /** Whether node asks for secrets with a card, sealed to its key (revision 62). */
    fun supportsSecrets(node: String): Boolean = revision(node) >= REVISION_SECRET_PROMPT

    /** Whether both this device's connected daemon and [node] support dynamic rewind/fork caps and unified GoalAction pause/resume/drop (revision 77). */
    fun supportsProviderParity(node: String): Boolean =
        nodeSupportsRevision(_self.value, _nodes.value, node, REVISION_PROVIDER_PARITY)

    /** Whether both this device's connected daemon and [node] support verified-anchor BranchSessionFromTurn (revision 78). */
    fun supportsBranchSession(node: String): Boolean =
        nodeSupportsRevision(_self.value, _nodes.value, node, REVISION_BRANCH_SESSION)

    /** Whether [node] supports mid-session agent handoff via SwitchSessionAgent (revision 60). */
    fun supportsSwitchAgent(node: String): Boolean = revision(node) >= REVISION_AGENT_HANDOFF

    /** Whether [node] supports restarting exited/sleeping sessions via ResumeSession (revision 61). */
    fun supportsResumeSession(node: String): Boolean = revision(node) >= REVISION_RESUME_SESSION

    /** Whether [node] supports promoting a main-checkout session into a git worktree (revision 64). */
    fun supportsPromoteWorktree(node: String): Boolean = revision(node) >= REVISION_WORKTREE_LIFECYCLE

    /** Whether [node] supports Meta Prompts v2 (revision 79). */
    fun supportsMetaPrompts(node: String): Boolean = revision(node) >= REVISION_META_PROMPTS

    /** Whether [node] supports WatchMessages & SendAgentMessage (revision 83). */
    fun supportsSessionMessages(node: String): Boolean = revision(node) >= REVISION_SESSION_MESSAGES

    /** Whether [node] supports ListSessionProcesses & KillSessionProcess (revision 84). */
    fun supportsSessionProcesses(node: String): Boolean = revision(node) >= REVISION_SESSION_PROCESSES

    /** Whether [node] supports Queue vs Steer mid-turn submission (revision 88). */
    fun supportsQueueSteer(node: String): Boolean = revision(node) >= REVISION_QUEUE_STEER

    /** Whether [node] supports worktree leftover inspection and recovery (revision 80). */
    fun supportsWorktreeLeftovers(node: String): Boolean = revision(node) >= REVISION_WORKTREE_LEFTOVERS

    /** Whether [node] supports GitStatus registered worktree listing (revision 82). */
    fun supportsGitWorktrees(node: String): Boolean = revision(node) >= REVISION_GIT_WORKTREES

    /** Whether [node] supports DetectSessionPorts (revision 89). */
    fun supportsSessionPorts(node: String): Boolean = revision(node) >= REVISION_FORWARD

    /** Whether both this device's connected daemon and [node] support legacy OMP RPC actions (revision 75). */
    fun supportsOmpRpcControls(node: String): Boolean =
        nodeSupportsRevision(_self.value, _nodes.value, node, REVISION_OMP_RPC_CONTROLS)

    /** Whether node takes send, typing into its sessions without an attach. */
    fun canSend(node: String): Boolean = revision(node) >= REVISION_SEND

    /** Whether node takes files and tunnels: staged uploads, and its loopback ports forwarded. */
    fun canTransfer(node: String): Boolean =
        (_nodes.value.firstOrNull { it.id == node }?.revision ?: REVISION_TRANSFERS) >= REVISION_TRANSFERS

    /** Whether node's daemon copies files itself, and says how its links stand. */
    fun copiesFiles(node: String): Boolean = revision(node) >= REVISION_LINKS

    /** node's protocol revision; this device's own node reports the connected daemon's actual revision. */
    private fun revision(node: String): Long =
        if (node == _self.value?.id) (_self.value?.revision ?: 0L) else _nodes.value.firstOrNull { it.id == node }?.revision ?: 0L

    /** Has this device's node try its link to node again now. */
    suspend fun relink(node: String) {
        daemon.access(Access.newBuilder().setOp("relink").setNodeId(node).build())
        refreshNodes()
    }

    /** Whether node shows this device its blocks, plugins' and agents'. */
    fun showsBlocks(node: String): Boolean = revision(node) >= REVISION_PEER_BLOCKS

    /** Whether node lists its panels, with their titles, for this device (protocol.RevisionPanels). */
    fun listsPanels(node: String): Boolean = revision(node) >= REVISION_PANELS

    /**
     * The computer whose panels the app shows: the one whose workspace it
     * shows, or, while this device's own node holds the workspace, the
     * first that lets it in, by node ID; null for none.
     */
    fun panelsNode(): String? =
        _workspace.value.node ?: workspaceComputers(_nodes.value).firstOrNull { it.trustsUs || it.hops > 0 }?.id

    /** Whether node reads a project's agents. */
    fun readsProjectAgents(node: String): Boolean = revision(node) >= REVISION_PROJECT_AGENTS

    /** Whether node streams a session's conversation live with WatchChat (protocol.RevisionLiveChat). */
    fun watchesChat(node: String): Boolean = revision(node) >= REVISION_LIVE_CHAT

    /** Whether node puts a resting agent to sleep with SleepSession (protocol.RevisionSleep). */
    fun sleepsSession(node: String): Boolean = revision(node) >= REVISION_SLEEP

    /** Whether node numbers session attention and takes SeeSession (protocol.RevisionSeen). */
    fun seesSession(node: String): Boolean = revision(node) >= REVISION_SEE_SESSION

    /** Whether node takes OpenSession model, effort and yolo overrides (protocol.RevisionTemplatesAndDecisions). */
    fun supportsOpenOverrides(node: String): Boolean = revision(node) >= REVISION_OPEN_OVERRIDES

    /** Whether node supports scoped plugin blocks, tools and settings (protocol.RevisionPluginScope). */
    fun supportsPluginScope(node: String): Boolean = revision(node) >= REVISION_PLUGIN_SCOPE

    /** Whether node supports session-independent account usage and conversation rewind (protocol.RevisionAccountUsageAndRewind). */
    fun supportsAccountUsage(node: String): Boolean = revision(node) >= REVISION_ACCOUNT_USAGE_REWIND

    /** Whether node supports non-destructive conversation rewind (protocol.RevisionAccountUsageAndRewind). */
    fun supportsRewind(node: String): Boolean = revision(node) >= REVISION_ACCOUNT_USAGE_REWIND

    /** Whether node supports tracked long-running goals (protocol.RevisionGoalStatus). */
    fun supportsGoal(node: String): Boolean = revision(node) >= REVISION_GOAL_STATUS

    /** Whether node supports session-scoped fast mode (protocol.RevisionCodexFastMode). */
    fun supportsFastMode(node: String): Boolean = revision(node) >= REVISION_FAST_MODE

    /** Whether node supports scheduled and Forge-triggered routines (protocol.RevisionRoutines). */
    fun supportsRoutines(node: String): Boolean = revision(node) >= REVISION_ROUTINES

    /** Whether node supports code checkpoint listing and restore (protocol.RevisionCodeCheckpoints). */
    fun supportsCodeCheckpoints(node: String): Boolean = revision(node) >= REVISION_CODE_CHECKPOINTS

    /** Whether node supports the session host (shared drafts, prompt queue, replayable streams) (protocol.RevisionSessionHost). */
    fun supportsSessionHost(node: String): Boolean = revision(node) >= REVISION_SESSION_HOST

    /** Whether node supports repository command file trust management (protocol.RevisionRepoTrust). */
    fun supportsRepoTrust(node: String): Boolean = revision(node) >= REVISION_REPO_TRUST

    /** Whether node supports side questions (/btw) (protocol.RevisionSideQuestion). */
    fun supportsSideQuestion(node: String): Boolean = revision(node) >= REVISION_SIDE_QUESTION

    /** Types into a session: text pasted as its program asked for pastes, then keys as they are. */
    suspend fun send(s: SessionInfo, text: String = "", keys: String = "") = daemon.send(s.nodeId, s.id, text, keys)

    /** Names a session; an empty name gives it back its title. */
    suspend fun renameSession(s: SessionInfo, name: String) {
        daemon.renameSession(s.nodeId, s.id, name)
        refreshSessions()
    }

    /** Stops a resting agent's program while keeping the session to resume when next attached. */
    suspend fun sleepSession(s: SessionInfo): SessionInfo {
        val updated = daemon.sleepSession(s.nodeId, s.id)
        if (updated.id.isNotEmpty()) replaceSession(updated)
        refreshSessions()
        return updated
    }

    /**
     * Tells the session's node that the user has looked at its attention up to
     * [SessionInfo.getAttentionSeq], clearing unread state and alerts across
     * the mesh. A no-op on older nodes, when already seen, or when the same
     * seq is already in flight or sent.
     */
    suspend fun seeSession(s: SessionInfo) {
        if (!seesSession(s.nodeId)) return
        if (!seenTracker.tryStart(s)) return
        val seq = s.attentionSeq
        // Optimistically advance seenSeq so local unread badges and alerts clear immediately.
        var previousSeenSeq: Long? = null
        synchronized(closed) {
            val cur = _sessions.value
            val idx = cur.indexOfFirst { it.nodeId == s.nodeId && it.id == s.id }
            if (idx >= 0 && cur[idx].seenSeq < seq && cur[idx].startedAt == s.startedAt) {
                previousSeenSeq = cur[idx].seenSeq
                val updated = cur[idx].toBuilder().setSeenSeq(seq).build()
                _sessions.value = cur.toMutableList().apply { this[idx] = updated }
            }
        }
        try {
            val updated = daemon.seeSession(s.nodeId, s.id, seq)
            if (updated.id.isNotEmpty()) {
                synchronized(closed) {
                    val cur = _sessions.value
                    val idx = cur.indexOfFirst { it.nodeId == updated.nodeId && it.id == updated.id }
                    if (idx >= 0) {
                        val merged = mergeSeenSession(cur[idx], updated)
                        if (merged !== cur[idx]) {
                            _sessions.value = cur.toMutableList().apply { this[idx] = merged }
                        }
                    }
                }
            }
        } catch (e: CancellationException) {
            rollbackSeen(s, seq, previousSeenSeq)
            throw e
        } catch (e: Exception) {
            rollbackSeen(s, seq, previousSeenSeq)
            Log.d(TAG, "seeSession ${s.id}: ${e.message}")
            refreshSessions()
        }
    }

    private fun rollbackSeen(s: SessionInfo, seq: Long, previousSeenSeq: Long?) {
        seenTracker.cancel(s)
        if (previousSeenSeq == null) return
        synchronized(closed) {
            val cur = _sessions.value
            val idx = cur.indexOfFirst { it.nodeId == s.nodeId && it.id == s.id }
            if (idx >= 0 && cur[idx].startedAt == s.startedAt && cur[idx].seenSeq == seq) {
                val reverted = cur[idx].toBuilder().setSeenSeq(previousSeenSeq).build()
                _sessions.value = cur.toMutableList().apply { this[idx] = reverted }
            }
        }
    }

    private fun replaceSession(updated: SessionInfo) {
        synchronized(closed) {
            val cur = _sessions.value
            val idx = cur.indexOfFirst { it.nodeId == updated.nodeId && it.id == updated.id }
            if (idx >= 0) {
                _sessions.value = cur.toMutableList().apply { this[idx] = updated }
            }
        }
    }

    /** Closes s, gone from the list at once and kept gone; back if the close fails. */
    suspend fun closeSession(s: SessionInfo) {
        closed.close(s.id, System.currentTimeMillis())
        held.forget(s.id)
        synchronized(closed) { _sessions.value = _sessions.value.filterNot { it.id == s.id } }
        try {
            daemon.closeSession(s.nodeId, s.id)
        } catch (e: Exception) {
            closed.reopen(s.id)
            refreshSessions()
            throw e
        }
        refreshSessions()
    }

    fun session(id: String): SessionInfo? = _sessions.value.firstOrNull { it.id == id }

    fun nodeName(id: String): String =
        if (id == _self.value?.id) _self.value?.name.orEmpty()
        else _nodes.value.firstOrNull { it.id == id }?.name ?: id.take(8)

    private suspend fun quietly(work: suspend () -> Unit) {
        try {
            work()
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            Log.d(TAG, "refresh: ${e.message}")
        }
    }

    companion object {
        private const val TAG = "mako"
        private const val STOPPED = "stopped"

        /** How often the sessions are asked for while the app is on screen. */
        private const val POLL = 30_000L

        /** Whether text is a computer's pairing code, as its QR code holds it. */
        fun isPairing(text: String): Boolean = text.length <= MAX_PAIRING && text.startsWith("mako://pair?")

        /** The most a QR code holds, which a pairing code's link is made for. */
        private const val MAX_PAIRING = 4_296

        /** The first protocol revision whose daemon stages files and tunnels (protocol.RevisionTransfers). */
        const val REVISION_TRANSFERS = 7L

        /** The first protocol revision whose daemon takes send (protocol.RevisionSend). */
        const val REVISION_SEND = 8L

        /** The first protocol revision whose daemon reads a project's agents (protocol.RevisionProjectAgents). */
        const val REVISION_PROJECT_AGENTS = 15L

        /** The first protocol revision whose daemon streams a conversation live with WatchChat (protocol.RevisionLiveChat). */
        const val REVISION_LIVE_CHAT = 17L

        /** The first protocol revision whose daemon copies files and says how its links stand (protocol.RevisionLinks). */
        const val REVISION_LINKS = 18L

        /** The first protocol revision whose daemon asks and answers questions in the app (protocol.RevisionQuestions). */
        const val REVISION_QUESTIONS = 19L

        /** The first protocol revision whose daemon puts a resting agent to sleep with SleepSession (protocol.RevisionSleep). */
        const val REVISION_SLEEP = 21L

        /** The first protocol revision whose daemon holds the workspace as a CRDT (protocol.RevisionWorkspaceCRDT). */
        const val REVISION_WORKSPACE = 23L

        /** The first protocol revision whose daemon takes a workspace edit from a node it lets in (protocol.RevisionPeerWorkspace). */
        const val REVISION_PEER_WORKSPACE = 25L

        /** The first protocol revision whose daemon serves its blocks to a node it lets in (protocol.RevisionPeerBlocks). */
        const val REVISION_PEER_BLOCKS = 30L

        /** The first protocol revision whose daemon lists its panels, titled, to a node it lets in (protocol.RevisionPanels). */
        const val REVISION_PANELS = 35L

        /** The first protocol revision whose daemon numbers session attention and takes SeeSession (protocol.RevisionSeen). */
        const val REVISION_SEE_SESSION = 36L

        /** The first protocol revision whose daemon takes OpenSession model, effort and yolo overrides (protocol.RevisionTemplatesAndDecisions). */
        const val REVISION_OPEN_OVERRIDES = 39L

        /** The first protocol revision whose daemon supports scoped plugin blocks, tools and settings (protocol.RevisionPluginScope). */
        const val REVISION_PLUGIN_SCOPE = 42L

        /** The first protocol revision whose daemon supports rich UI v2 components and plugin locale (protocol.RevisionPluginRichUIv2). */
        const val REVISION_PLUGIN_RICH_UI_V2 = 44L

        /** Cross-node project agent spawning and parent_node_id (protocol.RevisionRemoteAgentSpawn). */
        const val REVISION_REMOTE_AGENT_SPAWN = 48L

        /** Sidebar/tab plugin surfaces, instance/params, slider/diff/alert/stat/radio UI kinds (protocol.RevisionPluginSurfacesAndWasm). */
        const val REVISION_PLUGIN_SURFACES = 49L

        /** Account usage/quotas, conversation rewind/fork, and sign_in_note (protocol.RevisionAccountUsageAndRewind). */
        const val REVISION_ACCOUNT_USAGE_REWIND = 50L

        /** AuthError and unified GoalStatus/GoalAction (protocol.RevisionGoalStatus). */
        const val REVISION_GOAL_STATUS = 51L

        /** Session-scoped Fast Mode toggle (protocol.RevisionCodexFastMode). */
        const val REVISION_FAST_MODE = 52L

        /** Scheduled/Forge routines and turn code checkpoints (protocol.RevisionRoutines / RevisionCodeCheckpoints). */
        const val REVISION_ROUTINES = 53L
        const val REVISION_CODE_CHECKPOINTS = 53L

        /** Session host: SubscribeSession, SessionAction, shared drafts, prompt queue (protocol.RevisionSessionHost). */
        const val REVISION_SESSION_HOST = 54L

        /** Repository command file trust (protocol.RevisionRepoTrust). */
        const val REVISION_REPO_TRUST = 55L

        /** Cross-agent permission policies (protocol.RevisionPolicies). */
        const val REVISION_POLICIES = 56L

        /** Source control panel merge & UI extensions (protocol.RevisionSourceControl). */
        const val REVISION_SOURCE_CONTROL = 57L

        /** Forge review tools & stacked PRs (protocol.RevisionForgeReview). */
        const val REVISION_FORGE_REVIEW = 58L

        /** Side questions (/btw) without interrupting turns (protocol.RevisionSideQuestion). */
        const val REVISION_SIDE_QUESTION = 59L

        /** Mid-session agent handoff via SwitchSessionAgent (protocol.RevisionAgentHandoff). */
        const val REVISION_AGENT_HANDOFF = 60L

        /** In-place restart of exited/sleeping sessions via ResumeSession (protocol.RevisionResumeSession). */
        const val REVISION_RESUME_SESSION = 61L

        /** Secrets an agent asks for, typed into a card and sealed to its daemon (protocol.RevisionSecretPrompt). */
        const val REVISION_SECRET_PROMPT = 62L

        /** Worktree promotion and lifecycle hooks (protocol.RevisionWorktreeLifecycle). */
        const val REVISION_WORKTREE_LIFECYCLE = 64L

        /** Native OMP RPC session actions (protocol.RevisionOMPRPCControls). */
        const val REVISION_OMP_RPC_CONTROLS = 75L

        /** Dynamic rewind/fork caps, explicit tip fork, and unified goal pause/resume/drop (protocol.RevisionProviderParity). */
        const val REVISION_PROVIDER_PARITY = 77L

        /** Verified-anchor non-destructive session branching from any prior user turn (protocol.RevisionBranchSession). */
        const val REVISION_BRANCH_SESSION = 78L

        /** Meta Prompts v2 listing and streaming execution (protocol.RevisionMetaPrompts). */
        const val REVISION_META_PROMPTS = 79L

        /** Worktree promotion leftover ledger listing & recovery (protocol.RevisionWorktreeLeftovers). */
        const val REVISION_WORKTREE_LEFTOVERS = 80L

        /** GitStatus worktree listing & host git/forge operations (protocol.RevisionGitForgeHostOps). */
        const val REVISION_GIT_WORKTREES = 82L

        /** Streaming session messages & SendAgentMessage (protocol.RevisionSessionMessages). */
        const val REVISION_SESSION_MESSAGES = 83L

        /** Session process inspection & kill (protocol.RevisionSessionProcesses). */
        const val REVISION_SESSION_PROCESSES = 84L

        /** Mid-turn Queue vs Steer submission (protocol.RevisionQueueSteer). */
        const val REVISION_QUEUE_STEER = 88L

        /** Session port detection & TCP/Unix forwarding (protocol.RevisionForward). */
        const val REVISION_FORWARD = 89L

        /** How a node's link stands, as Node.link says (protocol.Link*). */
        const val LINK_LINKING = "linking"
        const val LINK_DOWN = "down"

        /** How long the sessions may take to come, before none is taken to mean none. */
        private const val SETTLE = 8_000L

        // What a watch's Changed says changed, as bits.
        private const val NODES = 1
        private const val SESSIONS = 2
        private const val ACCESS = 4
        private const val WORKSPACE = 8

        fun deviceName(): String {
            val model = Build.MODEL.orEmpty()
            val maker = Build.MANUFACTURER.orEmpty().replaceFirstChar { it.uppercase() }
            return if (model.startsWith(maker, ignoreCase = true)) model else "$maker $model".trim()
        }
    }
}

/**
 * Waits for the node to run, as one that was just told to start. One that
 * did not start throws why; one stopped again while it started, a
 * [CancellationException].
 */
internal suspend fun StateFlow<Mesh.State>.awaitRunning() {
    when (val s = dropWhile { it == Mesh.State.Stopped }.first { it != Mesh.State.Starting }) {
        is Mesh.State.Failed -> throw IOException(s.message)
        Mesh.State.Stopped -> throw CancellationException("disconnected")
        else -> {}
    }
}

/**
 * Reports whether both the connected local daemon ([self]) and [node] advertise
 * at least [minRevision]. Mirrors Desktop `nodeSupportsRevision` (`gui/resume.go`).
 */
internal fun nodeSupportsRevision(self: Node?, nodes: List<Node>, node: String, minRevision: Long): Boolean {
    val me = self ?: return false
    if (me.revision < minRevision) return false
    if (node == me.id) return true
    return (nodes.firstOrNull { it.id == node }?.revision ?: 0L) >= minRevision
}

/**
 * Deduplicates in-flight and already-sent SeeSession RPCs per session run so
 * staying on a session screen never spams the daemon. Sequence numbers restart
 * when a session's program restarts, so reservations also track startedAt.
 */
internal class SeenTracker {
    private data class Key(val nodeId: String, val sessionId: String)
    private data class Mark(val startedAtSeconds: Long, val startedAtNanos: Int, val seq: Long)

    private val sent = HashMap<Key, Mark>()

    @Synchronized
    fun tryStart(s: SessionInfo): Boolean {
        val seq = s.attentionSeq
        if (seq <= 0L || seq <= s.seenSeq) return false
        val key = Key(s.nodeId, s.id)
        val sec = s.startedAt.seconds
        val nanos = s.startedAt.nanos
        val prev = sent[key]
        if (prev != null && prev.startedAtSeconds == sec && prev.startedAtNanos == nanos && seq <= prev.seq) {
            return false
        }
        sent[key] = Mark(sec, nanos, seq)
        return true
    }

    @Synchronized
    fun cancel(s: SessionInfo) {
        val key = Key(s.nodeId, s.id)
        val prev = sent[key] ?: return
        if (prev.startedAtSeconds == s.startedAt.seconds &&
            prev.startedAtNanos == s.startedAt.nanos &&
            prev.seq == s.attentionSeq
        ) {
            sent.remove(key)
        }
    }

    @Synchronized
    fun retain(sessions: List<SessionInfo>) {
        if (sent.isEmpty()) return
        val active = sessions.mapTo(HashSet(sessions.size)) { Key(it.nodeId, it.id) }
        sent.keys.retainAll(active)
    }
}

/**
 * Merges only sequence counters from a SeeSession reply onto the enriched
 * SessionInfo already held in memory, preserving fields that handleSeeSession
 * omits (git branch/repo/owner/remote/stamp, lastMessage, tasks, agentScope).
 */
internal fun mergeSeenSession(current: SessionInfo, updated: SessionInfo): SessionInfo {
    if (current.startedAt != updated.startedAt) return current
    val nextSeen = maxOf(current.seenSeq, updated.seenSeq)
    val nextState = maxOf(current.stateSeq, updated.stateSeq)
    val nextAttention = maxOf(current.attentionSeq, updated.attentionSeq)
    if (nextSeen == current.seenSeq && nextState == current.stateSeq && nextAttention == current.attentionSeq) {
        return current
    }
    return current.toBuilder()
        .setSeenSeq(nextSeen)
        .setStateSeq(nextState)
        .setAttentionSeq(nextAttention)
        .build()
}

/**
 * Builds a [BranchSessionFromTurn] request setting proto3 optional
 * `segment_index` only when branching from an explicit archived segment and
 * `segment_user_turn` only when the target segment is contiguous from turn 0.
 */
internal fun buildBranchSessionRequest(
    nodeId: String,
    sourceSessionId: String,
    messageId: String,
    promptSha256: String,
    segmentIndex: Int? = null,
    segmentUserTurn: Int? = null,
    expectedConversationId: String = "",
    targetAgent: String = "",
    targetProfile: String = "",
): BranchSessionFromTurn {
    val builder = BranchSessionFromTurn.newBuilder()
        .setNodeId(nodeId)
        .setSourceSessionId(sourceSessionId)
        .setMessageId(messageId)
        .setPromptSha256(promptSha256)
        .setTargetAgent(targetAgent)
        .setTargetProfile(targetProfile)
    if (expectedConversationId.isNotEmpty()) {
        builder.setExpectedConversationId(expectedConversationId)
    }
    if (segmentIndex != null && segmentIndex >= 0) {
        builder.setSegmentIndex(segmentIndex)
    }
    if (segmentUserTurn != null && segmentUserTurn >= 0) {
        builder.setSegmentUserTurn(segmentUserTurn)
    }
    return builder.build()
}
