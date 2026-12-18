package dev.ironpark.mako.net

import com.google.protobuf.ByteString
import dev.ironpark.mako.v2.Access
import dev.ironpark.mako.v2.AccessInfo
import dev.ironpark.mako.v2.AccountUsage
import dev.ironpark.mako.v2.AnswerApproval
import dev.ironpark.mako.v2.AnswerDialog
import dev.ironpark.mako.v2.AskSideQuestion
import dev.ironpark.mako.v2.ConfigureAgent
import dev.ironpark.mako.v2.AnswerQuestion
import dev.ironpark.mako.v2.AgentBlock
import dev.ironpark.mako.v2.AgentMessage
import dev.ironpark.mako.v2.BlockEvent
import dev.ironpark.mako.v2.BlockUpdate
import dev.ironpark.mako.v2.Changed
import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.ChatLive
import dev.ironpark.mako.v2.CloseSession
import dev.ironpark.mako.v2.DetectSessionPorts
import dev.ironpark.mako.v2.DetectedSessionPorts
import dev.ironpark.mako.v2.Envelope
import dev.ironpark.mako.v2.GetWorkspace
import dev.ironpark.mako.v2.GitResult
import dev.ironpark.mako.v2.GitRun
import dev.ironpark.mako.v2.BranchSessionFromTurn
import dev.ironpark.mako.v2.BranchSessionResult
import dev.ironpark.mako.v2.GoalAction
import dev.ironpark.mako.v2.HostEvent
import dev.ironpark.mako.v2.HostSubscribed
import dev.ironpark.mako.v2.KillSessionProcess
import dev.ironpark.mako.v2.KillSessionProcessResult
import dev.ironpark.mako.v2.ListAgentBlocks
import dev.ironpark.mako.v2.ListMetaPrompts
import dev.ironpark.mako.v2.ListNodes
import dev.ironpark.mako.v2.ListRoutines
import dev.ironpark.mako.v2.ListSessionProcesses
import dev.ironpark.mako.v2.ListSessions
import dev.ironpark.mako.v2.ListWorktreeLeftovers
import dev.ironpark.mako.v2.MetaPromptEvent
import dev.ironpark.mako.v2.MetaPrompts
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.OMPAction
import dev.ironpark.mako.v2.OMPActionResult
import dev.ironpark.mako.v2.OpenSession
import dev.ironpark.mako.v2.PluginAction
import dev.ironpark.mako.v2.PluginDone
import dev.ironpark.mako.v2.ProjectAgents
import dev.ironpark.mako.v2.PromoteToWorktree
import dev.ironpark.mako.v2.PromoteToWorktreeResult
import dev.ironpark.mako.v2.ResolveWorktreeLeftover
import dev.ironpark.mako.v2.ResolveWorktreeLeftoverResult
import dev.ironpark.mako.v2.WorktreeLeftovers
import dev.ironpark.mako.v2.ReadAccountUsage
import dev.ironpark.mako.v2.ReadProjectAgents
import dev.ironpark.mako.v2.ReadChat
import dev.ironpark.mako.v2.RenameSession
import dev.ironpark.mako.v2.RepoTrust
import dev.ironpark.mako.v2.RepoTrustInfo
import dev.ironpark.mako.v2.ResumeSession
import dev.ironpark.mako.v2.RewindSession
import dev.ironpark.mako.v2.RoutineAction
import dev.ironpark.mako.v2.Routines
import dev.ironpark.mako.v2.RunMetaPrompt
import dev.ironpark.mako.v2.SeeSession
import dev.ironpark.mako.v2.Send
import dev.ironpark.mako.v2.SendAgentMessage
import dev.ironpark.mako.v2.SessionAction
import dev.ironpark.mako.v2.SessionActionResult
import dev.ironpark.mako.v2.SessionMessages
import dev.ironpark.mako.v2.SessionProcesses
import dev.ironpark.mako.v2.SideQuestionAnswer
import dev.ironpark.mako.v2.SleepSession
import dev.ironpark.mako.v2.StageFile
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SubscribeSession
import dev.ironpark.mako.v2.SwitchSessionAgent
import dev.ironpark.mako.v2.SwitchSessionAgentResult
import dev.ironpark.mako.v2.Watch
import dev.ironpark.mako.v2.WatchBlock
import dev.ironpark.mako.v2.WatchChat
import dev.ironpark.mako.v2.WatchMessages
import dev.ironpark.mako.v2.Workspace
import dev.ironpark.mako.v2.WorkspaceState
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.channels.trySendBlocking
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.callbackFlow
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.withContext
import java.io.Closeable
import java.io.IOException
import java.util.Locale
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference

/**
 * Daemon is the app's link to its node, which relays to the rest of the
 * mesh on its behalf: each request a stream of its own, as the desktop's
 * clients do. [socket] is where the node listens, null while it is not
 * running.
 */
class Daemon(private val socket: () -> String?) {
    /** Opens a greeted stream to the node. */
    fun open(): Stream = Stream.open(socket() ?: throw MakoException("This device's node is not running"))

    /**
     * Sends [req] on a stream of its own, and returns the reply.
     *
     * Bounds the call with [withinMs] (propagated to `mobiled` via `Envelope.within_ms`
     * and enforced locally via socket timeout) and immediately closes the underlying
     * socket if the calling coroutine is cancelled so IO threads do not hang.
     */
    suspend fun call(req: Envelope, withinMs: Int = DEFAULT_CALL_TIMEOUT_MS): Envelope = withContext(Dispatchers.IO) {
        val wireReq = if (req.withinMs == 0 && withinMs > 0) {
            req.toBuilder().setWithinMs(withinMs).build()
        } else {
            req
        }
        val streamRef = AtomicReference<Stream?>(null)
        val cancelled = AtomicBoolean(false)
        val job = currentCoroutineContext()[Job]
        val handle = job?.invokeOnCompletion { cause ->
            if (cause != null) {
                cancelled.set(true)
                streamRef.getAndSet(null)?.close()
            }
        }
        try {
            currentCoroutineContext().ensureActive()
            val s = open()
            streamRef.set(s)
            if (cancelled.get()) {
                streamRef.getAndSet(null)?.close()
                throw CancellationException("call cancelled")
            }
            if (withinMs > 0) {
                // Leave a small grace window past withinMs so mobiled's own timeout
                // error frame arrives before the local socket times out.
                s.setTimeout(withinMs + CALL_SOCKET_GRACE_MS)
            }
            try {
                s.send(wireReq)
                s.recv()
            } finally {
                streamRef.getAndSet(null)?.close()
                s.close()
            }
        } catch (e: IOException) {
            if (cancelled.get()) throw CancellationException("call cancelled", e)
            throw e
        } finally {
            handle?.dispose()
        }
    }

    suspend fun nodes(): List<Node> =
        call(envelope { listNodes = ListNodes.getDefaultInstance() }).nodes.nodesList

    suspend fun sessions(): List<SessionInfo> =
        call(envelope { listSessions = ListSessions.getDefaultInstance() }).sessions.sessionsList

    suspend fun access(op: Access): AccessInfo = call(envelope { access = op }).accessInfo

    suspend fun startSession(req: OpenSession): SessionInfo = call(envelope { openSession = req }).sessionInfo

    suspend fun closeSession(node: String, id: String) {
        call(envelope { closeSession = CloseSession.newBuilder().setNodeId(node).setSessionId(id).build() })
    }

    suspend fun renameSession(node: String, id: String, name: String): SessionInfo =
        call(envelope {
            renameSession = RenameSession.newBuilder().setNodeId(node).setSessionId(id).setName(name).build()
        }).sessionInfo

    /**
     * Stops the program of a resting agent's session, keeping the session to
     * resume when it is next attached. Nodes from
     * [dev.ironpark.mako.Mesh.REVISION_SLEEP] on take it.
     */
    suspend fun sleepSession(node: String, id: String): SessionInfo =
        call(envelope {
            sleepSession = SleepSession.newBuilder().setNodeId(node).setSessionId(id).build()
        }).sessionInfo

    /**
     * Records that the user has looked at a session's attention up to [seq],
     * so every front-end on the mesh clears its unread state and alerts.
     * Nodes from [dev.ironpark.mako.Mesh.REVISION_SEE_SESSION] on take it.
     */
    suspend fun seeSession(node: String, id: String, seq: Long): SessionInfo =
        call(envelope {
            seeSession = SeeSession.newBuilder().setNodeId(node).setSessionId(id).setSeq(seq).build()
        }).sessionInfo

    suspend fun answer(req: AnswerApproval, withinMs: Int = DEFAULT_CALL_TIMEOUT_MS) {
        call(envelope { answerApproval = req }, withinMs = withinMs)
    }

    /**
     * Answers the questions a session's agent asks in its terminal's
     * dialog, typed there by its node. Nodes from
     * [dev.ironpark.mako.Mesh.REVISION_QUESTIONS] on take it.
     */
    suspend fun answer(req: AnswerQuestion) {
        call(envelope { answerQuestion = req })
    }

    /** Sets a session's agent's permission mode, model, effort, or fast mode. */
    suspend fun configure(req: ConfigureAgent): SessionInfo =
        call(envelope { configureAgent = req }).sessionInfo

    /** Sets, edits, or clears a session's tracked long-running goal (revision 51). */
    suspend fun goalAction(req: GoalAction): SessionInfo =
        call(envelope { goalAction = req }).sessionInfo

    /** Applies an OMP RPC session control action (revision 75). */
    suspend fun ompAction(req: OMPAction): OMPActionResult =
        call(envelope { ompAction = req }).ompActionResult

    /** Reads session-independent account usage/quotas on [node] (revision 50). */
    suspend fun accountUsage(node: String, refresh: Boolean = false): AccountUsage =
        call(envelope {
            readAccountUsage = ReadAccountUsage.newBuilder()
                .setNodeId(node)
                .setRefresh(refresh)
                .build()
        }).accountUsage

    /** Non-destructively forks a session's conversation before a chosen user turn (revision 50). */
    suspend fun rewindSession(req: RewindSession): SessionInfo =
        call(envelope { rewindSession = req }).sessionInfo

    /** Non-destructively branches a new session from strictly before a verified user turn (revision 78). */
    suspend fun branchSessionFromTurn(req: BranchSessionFromTurn): BranchSessionResult =
        call(envelope { branchSessionFromTurn = req }).branchSessionResult

    /** Hands off a running session's conversation to another agent/profile/model (revision 60). */
    suspend fun switchSessionAgent(req: SwitchSessionAgent): SwitchSessionAgentResult =
        call(envelope { switchSessionAgent = req }, withinMs = 60_000).switchSessionAgentResult

    /** Restarts an exited or sleeping session in place (revision 61). */
    suspend fun resumeSession(node: String, id: String): SessionInfo =
        call(envelope {
            resumeSession = ResumeSession.newBuilder().setNodeId(node).setSessionId(id).build()
        }).sessionInfo

    /** Moves an existing main-checkout session into a freshly created git worktree in place (revision 64). */
    suspend fun promoteToWorktree(req: PromoteToWorktree): PromoteToWorktreeResult =
        call(envelope { promoteToWorktree = req }, withinMs = 60_000).promoteToWorktreeResult

    /** Lists non-destructively retained worktree promotion leftovers on a node (revision 80). */
    suspend fun listWorktreeLeftovers(req: ListWorktreeLeftovers): WorktreeLeftovers =
        call(envelope { listWorktreeLeftovers = req }).worktreeLeftovers

    /** Resolves an orphaned or interrupted worktree leftover entry by token (revision 80). */
    suspend fun resolveWorktreeLeftover(req: ResolveWorktreeLeftover): ResolveWorktreeLeftoverResult =
        call(envelope { resolveWorktreeLeftover = req }, withinMs = 60_000).resolveWorktreeLeftoverResult

    /** Detects listening TCP ports from a session's process tree and terminal screen (revision 89). */
    suspend fun detectSessionPorts(node: String, sessionId: String): DetectedSessionPorts =
        call(envelope {
            detectSessionPorts = DetectSessionPorts.newBuilder()
                .setNodeId(node)
                .setSessionId(sessionId)
                .build()
        }).detectedSessionPorts

    /** Sends an agent inbox message to a session (revision 83). */
    suspend fun sendAgentMessage(node: String, sessionId: String, text: String): AgentMessage =
        call(envelope {
            sendAgentMessage = SendAgentMessage.newBuilder()
                .setNodeId(node)
                .setSessionId(sessionId)
                .setText(text)
                .build()
        }).agentMessage

    /** Streams inter-agent messages for a session (revision 83). */
    fun watchMessages(node: String, sessionId: String, afterId: Long = 0L): Flow<SessionMessages> = readFlow(
        open = {
            open().also {
                it.send(envelope {
                    watchMessages = WatchMessages.newBuilder()
                        .setNodeId(node)
                        .setSessionId(sessionId)
                        .setAfterId(afterId)
                        .build()
                })
            }
        },
        read = { it.recv().sessionMessages },
    )

    /** Lists live OS processes spawned by one or more sessions on [node] (revision 84). */
    suspend fun listSessionProcesses(node: String, sessionIds: List<String>): SessionProcesses =
        call(envelope {
            listSessionProcesses = ListSessionProcesses.newBuilder()
                .setNodeId(node)
                .addAllSessionIds(sessionIds)
                .build()
        }).sessionProcesses

    /** Terminates a child process running under [sessionId] (revision 84). */
    suspend fun killSessionProcess(node: String, sessionId: String, pid: Int): KillSessionProcessResult =
        call(envelope {
            killSessionProcess = KillSessionProcess.newBuilder()
                .setNodeId(node)
                .setSessionId(sessionId)
                .setPid(pid)
                .build()
        }).killSessionProcessResult

    /** Lists resolved Meta Prompts v2 for a project/session on [node] (revision 79). */
    suspend fun listMetaPrompts(node: String, sessionId: String = "", projectDir: String = ""): MetaPrompts =
        call(envelope {
            listMetaPrompts = ListMetaPrompts.newBuilder()
                .setNodeId(node)
                .setSessionId(sessionId)
                .setProjectDir(projectDir)
                .build()
        }).metaPrompts

    /** Executes a Meta Prompt v2 on [req.nodeId], streaming progress until `done` (revision 79). */
    fun runMetaPrompt(req: RunMetaPrompt): Flow<MetaPromptEvent> = readFlow(
        open = {
            open().also {
                it.send(envelope { runMetaPrompt = req })
            }
        },
        read = { it.recv().metaPromptEvent },
        last = { it.done },
    )

    /** Asks a quick side question (/btw) without interrupting an active turn (revision 59). */
    suspend fun askSideQuestion(node: String, sessionId: String, question: String): SideQuestionAnswer =
        call(envelope {
            askSideQuestion = AskSideQuestion.newBuilder()
                .setNodeId(node)
                .setSessionId(sessionId)
                .setQuestion(question)
                .build()
        }).sideQuestionAnswer

    /** Runs a git operation on a node (including code checkpoint listing/restoring, revision 53). */
    suspend fun gitRun(req: GitRun): GitResult =
        call(envelope { gitRun = req }).gitResult

    /** Lists scheduled and Forge-triggered routines on [node] (revision 53). */
    suspend fun listRoutines(node: String, runs: Int = 20): Routines =
        call(envelope {
            listRoutines = ListRoutines.newBuilder()
                .setNodeId(node)
                .setRuns(runs)
                .build()
        }).routines

    /** Acts on a routine (enable, disable, run, remove, add, update) on its node (revision 53). */
    suspend fun routineAction(req: RoutineAction): Routines =
        call(envelope { routineAction = req }).routines

    /** Shows, trusts, revokes, or lists trusted repository command files (revision 55). */
    suspend fun repoTrust(req: RepoTrust): RepoTrustInfo =
        call(envelope { repoTrust = req }).repoTrustInfo

    /** Sends an idempotent session host action (shared draft, prompt/queue, cancel queued, approval) (revision 54). */
    suspend fun sessionAction(req: SessionAction): SessionActionResult =
        call(envelope { sessionAction = req }).sessionActionResult

    /** Subscribes to a session host stream for replayable state, shared drafts, and prompt queue (revision 54). */
    fun subscribeSession(req: SubscribeSession): Flow<HostFrame> =
        subscribeSessionFlow(open = ::open, send = Stream::send, recv = Stream::recv, req = req)

    /** Picks an option of the dialog a session's agent shows in its terminal, as the user would there. */
    suspend fun answer(req: AnswerDialog) {
        call(envelope { answerDialog = req })
    }

    /**
     * Types into a session without attaching: text pasted as its program
     * asked for pastes, then keys as they are. Nodes from
     * [dev.ironpark.mako.Mesh.REVISION_SEND] on take it.
     */
    suspend fun send(node: String, id: String, text: String, keys: String) {
        call(envelope {
            send = Send.newBuilder().setNodeId(node).setSessionId(id).setText(text)
                .setKeys(ByteString.copyFromUtf8(keys)).build()
        })
    }

    suspend fun commands(node: String, id: String): List<dev.ironpark.mako.v2.Command> =
        call(envelope {
            listCommands = dev.ironpark.mako.v2.ListCommands.newBuilder().setNodeId(node).setSessionId(id).build()
        }).commands.commandsList

    /**
     * The workspace the node holds: its spaces, projects, names, looks and
     * pins, as a CRDT the node merges with the computers it and they let
     * each other in (docs/protocol.md, Workspaces). A node from before
     * revision 23 answers with no state, which reads as none.
     */
    suspend fun workspace(): Workspace = call(envelope { getWorkspace = GetWorkspace.getDefaultInstance() }).workspace

    /** The workspace node holds, which a node that lets this device in shows it, whether it shares it or not. */
    suspend fun workspaceOf(node: String): Workspace =
        call(envelope { getWorkspace = GetWorkspace.newBuilder().setNodeId(node).build() }).workspace

    /**
     * Gives an edit of the workspace to node, "" for this device's own,
     * delta holding only what changed; the node stamps the delta's clocks
     * itself, whatever they hold, and answers with the workspace it holds
     * after. Another node takes it from revision 25 on, if it lets this
     * device in.
     */
    suspend fun updateWorkspace(delta: WorkspaceState, node: String = ""): Workspace =
        call(envelope { workspace = Workspace.newBuilder().setState(delta).setToNode(node).build() }).workspace

    suspend fun chat(req: ReadChat): Chat = call(envelope { readChat = req }).chat

    /**
     * Follows a session's conversation as its log grows and its agent's
     * reply streams, until the flow is cancelled; a stream that breaks ends
     * it with the error. Nodes from [dev.ironpark.mako.Mesh.REVISION_LIVE_CHAT]
     * on serve it.
     */
    fun watchChat(node: String, sessionId: String, agent: String = ""): Flow<ChatLive> =
        watchChatFlow(open = ::open, send = Stream::send, recv = Stream::recv, node = node, sessionId = sessionId, agent = agent)

    /** The agents of the project path is in on node, and their latest messages to each other. */
    suspend fun projectAgents(node: String, path: String): ProjectAgents =
        call(envelope { readProjectAgents = ReadProjectAgents.newBuilder().setNodeId(node).setPath(path).build() }).projectAgents

    /**
     * Sends what input holds to node, a piece at a time, as a file named
     * name its node keeps for a session to be handed; returns where it is
     * kept there. sent hears how many bytes have gone.
     */
    suspend fun stage(node: String, name: String, input: java.io.InputStream, sent: suspend (Long) -> Unit = {}): String =
        withContext(Dispatchers.IO) {
            val buf = ByteArray(STAGE_CHUNK)
            var path = ""
            var offset = 0L
            while (true) {
                var n = 0
                while (n < buf.size) {
                    val r = input.read(buf, n, buf.size - n)
                    if (r < 0) break
                    n += r
                }
                if (n == 0 && offset > 0) break
                path = call(envelope {
                    stageFile = StageFile.newBuilder().setNodeId(node).setName(name).setPath(path)
                        .setOffset(offset).setData(ByteString.copyFrom(buf, 0, n)).build()
                }).staged.path
                offset += n
                sent(offset)
                if (n < buf.size) break
            }
            path
        }

    /**
     * What changes on the mesh, until the flow is cancelled; a stream that
     * breaks ends it with the error. While it is collected, this device
     * answers approvals: an agent asking for one waits for its answer. It
     * also takes secrets (revision 62): it shows a secret's card and seals
     * the answer to the approval's key, which lets agents ask for one.
     */
    fun watch(): Flow<Changed> = readFlow(
        open = { open().also { it.send(envelope { watch = Watch.newBuilder().setApprovals(true).setSecrets(true).build() }) } },
        read = { it.recv().changed },
    )

    /**
     * The updates of node's block, a plugin's, plugin:<id>/<block>, or an
     * agent's, agent:<session>/<id>: the tree whole, then the ops that
     * change it (docs/protocol.md, Plugin blocks), until the flow is
     * cancelled; a stream that breaks ends it with the error. Nodes from
     * [dev.ironpark.mako.Mesh.REVISION_PEER_BLOCKS] on serve a node they
     * let in; [scope] selects a scoped block instance on nodes from
     * [dev.ironpark.mako.Mesh.REVISION_PLUGIN_SCOPE] on; [locale] carries
     * the device's BCP-47 language tag on nodes from
     * [dev.ironpark.mako.Mesh.REVISION_PLUGIN_RICH_UI_V2] on.
     */
    fun watchBlock(
        node: String,
        block: String,
        scope: String = "",
        locale: String = currentLocaleTag(),
        standalone: Boolean = false,
        instance: String = "",
        params: String = "",
    ): Flow<BlockUpdate> =
        watchBlockFlow(
            open = ::open,
            send = Stream::send,
            recv = Stream::recv,
            node = node,
            block = block,
            scope = scope,
            locale = locale,
            standalone = standalone,
            instance = instance,
            params = params,
        )

    /**
     * Tells a block of the user acting on its node, on the node ev names:
     * the block's source looks up what to send. The answer's open_url is
     * a link the plugin asked, in answer, to open.
     */
    suspend fun blockEvent(ev: BlockEvent): PluginDone {
        val withLocale = if (ev.locale.isNotEmpty()) ev else {
            val tag = currentLocaleTag()
            if (tag.isNotEmpty()) ev.toBuilder().setLocale(tag).build() else ev
        }
        return call(envelope { blockEvent = withLocale }).pluginDone
    }

    /** Acts on a plugin, carrying the device's BCP-47 locale tag when unset. */
    suspend fun pluginAction(req: PluginAction): PluginDone {
        val withLocale = if (req.locale.isNotEmpty()) req else {
            val tag = currentLocaleTag()
            if (tag.isNotEmpty()) req.toBuilder().setLocale(tag).build() else req
        }
        return call(envelope { pluginAction = withLocale }).pluginDone
    }

    /** The blocks node's agents show, in the order shown. */
    suspend fun agentBlocks(node: String): List<AgentBlock> =
        call(envelope { listAgentBlocks = ListAgentBlocks.newBuilder().setNodeId(node).build() }).agentBlocks.blocksList

    /**
     * node's panels, as it lists them for a node it lets in (revision 35):
     * the blocks its window's layouts place and its agents show, each by
     * name, with its title and kind.
     */
    suspend fun panels(node: String): List<dev.ironpark.mako.v2.Panel> =
        call(envelope { listPanels = dev.ironpark.mako.v2.ListPanels.newBuilder().setNodeId(node).build() }).panels.panelsList

    companion object {
        /** How much of a file one staged piece carries, well inside a frame. */
        const val STAGE_CHUNK = 4 shl 20

        /** Default RPC deadline propagated to mobiled (`within_ms`). */
        const val DEFAULT_CALL_TIMEOUT_MS = 30_000

        /** Extra socket timeout margin above `within_ms` so remote error frames surface cleanly. */
        private const val CALL_SOCKET_GRACE_MS = 5_000
    }
}

/** Current default BCP-47 language tag (e.g. "en-US", "ko-KR"), or "" if undetermined. */
internal fun currentLocaleTag(): String =
    Locale.getDefault().toLanguageTag().takeUnless { it.isBlank() || it == "und" }.orEmpty()

/** One frame received on a [SubscribeSession] stream (revision 54). */
sealed interface HostFrame {
    data class Subscribed(val value: HostSubscribed) : HostFrame
    data class Event(val value: HostEvent) : HostFrame
}

internal fun <S : Closeable> subscribeSessionFlow(
    open: () -> S,
    send: (S, Envelope) -> Unit,
    recv: (S) -> Envelope,
    req: SubscribeSession,
): Flow<HostFrame> = readFlow(
    open = {
        open().also { send(it, envelope { subscribeSession = req }) }
    },
    read = { s ->
        val env = recv(s)
        when {
            env.hasHostSubscribed() -> HostFrame.Subscribed(env.hostSubscribed)
            env.hasHostEvent() -> HostFrame.Event(env.hostEvent)
            else -> throw MakoException("unexpected session host frame: ${env.bodyCase}")
        }
    },
)

internal fun <S : Closeable> watchBlockFlow(
    open: () -> S,
    send: (S, Envelope) -> Unit,
    recv: (S) -> Envelope,
    node: String,
    block: String,
    scope: String = "",
    locale: String = "",
    standalone: Boolean = false,
    instance: String = "",
    params: String = "",
): Flow<BlockUpdate> = readFlow(
    open = {
        open().also {
            val req = WatchBlock.newBuilder().setNodeId(node).setBlock(block)
            if (scope.isNotEmpty()) req.setScope(scope)
            if (locale.isNotEmpty()) req.setLocale(locale)
            if (standalone) req.setStandalone(true)
            if (instance.isNotEmpty()) req.setInstance(instance)
            if (params.isNotEmpty()) req.setParams(params)
            send(it, envelope { watchBlock = req.build() })
        }
    },
    read = { recv(it).blockUpdate },
    last = { it.gone },
)

internal fun <S : Closeable> watchChatFlow(
    open: () -> S,
    send: (S, Envelope) -> Unit,
    recv: (S) -> Envelope,
    node: String,
    sessionId: String,
    agent: String = "",
): Flow<ChatLive> = readFlow(
    open = {
        open().also {
            send(
                it,
                envelope {
                    watchChat = WatchChat.newBuilder()
                        .setNodeId(node)
                        .setSessionId(sessionId)
                        .setAgent(agent)
                        .build()
                },
            )
        }
    },
    read = { recv(it).chatLive },
)

/**
 * What read reads, one value at a time, from the stream open opens, as a
 * flow: on a thread of its own, the reads block, until a value is the
 * last, the stream breaks, which ends the flow with the error, or the flow
 * is cancelled, which closes the stream. A value waits for the collector
 * to take the one before rather than be dropped: a stream's values build
 * on each other, and a lost patch would leave a block's tree wrong, a
 * lost gone the block followed for ever.
 */
internal fun <S : Closeable, T> readFlow(open: () -> S, read: (S) -> T, last: (T) -> Boolean = { false }): Flow<T> = callbackFlow {
    val streamRef = AtomicReference<S?>(null)
    val cancelled = AtomicBoolean(false)
    val cancelHandle = coroutineContext[Job]?.invokeOnCompletion { cause ->
        if (cause != null) {
            cancelled.set(true)
            streamRef.getAndSet(null)?.close()
        }
    }
    val s = try {
        val opened = open()
        streamRef.set(opened)
        if (cancelled.get()) {
            streamRef.getAndSet(null)?.close()
            opened.close()
            throw CancellationException("stream cancelled during open")
        }
        opened
    } catch (e: Throwable) {
        cancelHandle?.dispose()
        throw e
    }
    val reader = Thread {
        try {
            while (!cancelled.get()) {
                val v = read(s)
                // Fails only once the flow is cancelled, and nothing waits for more.
                if (trySendBlocking(v).isFailure || last(v)) break
            }
            close()
        } catch (e: Throwable) {
            close(e)
        } finally {
            streamRef.getAndSet(null)?.close()
            runCatching { s.close() }
        }
    }
    reader.isDaemon = true
    reader.start()
    awaitClose {
        cancelled.set(true)
        cancelHandle?.dispose()
        streamRef.getAndSet(null)?.close()
        runCatching { s.close() }
    }
}.flowOn(Dispatchers.IO)
