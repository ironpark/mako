package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.LinkAnnotation
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.TextLinkStyles
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextDecoration
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withLink
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.AgentModel
import dev.ironpark.mako.v2.ListAgentModels
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.OpenSession
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.Worktree
import dev.ironpark.mako.workspace.Folder
import dev.ironpark.mako.workspace.view
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import kotlinx.coroutines.CancellationException

/**
 * Returns the computers this device can start a session on: any node with an
 * active direct or relayed route that advertises at least one agent.
 */
internal fun launchableNodes(nodes: List<Node>): List<Node> =
    nodes.filter { it.hasSessionRoute() && it.agentsCount > 0 }

/**
 * Picks the initial target node for [NewSessionScreen]: [initialNode] when
 * launchable (or while the node list has not populated yet), else the first
 * launchable computer holding a folder of [project], else the first launchable
 * computer.
 */
internal fun initialLaunchNodeId(
    usable: List<Node>,
    initialNode: String,
    project: ProjectItem? = null,
): String {
    if (initialNode.isNotEmpty() && (usable.isEmpty() || usable.any { it.id == initialNode })) {
        return initialNode
    }
    return project?.folders?.map { it.node }?.firstOrNull { n -> usable.any { it.id == n } }
        ?: usable.firstOrNull()?.id.orEmpty()
}

/**
 * NewSessionScreen starts an agent on one of the computers this device can
 * reach (directly or relayed through another): which computer, which agent and
 * profile, in which folder, with optional model/effort overrides, first prompt,
 * session name, YOLO mode, and a fresh Git worktree.
 */
@OptIn(ExperimentalMaterial3Api::class, ExperimentalLayoutApi::class)
@Composable
internal fun NewSessionScreen(
    mesh: Mesh,
    project: ProjectItem? = null,
    initialNode: String = "",
    initialFolder: String = "",
    initialPrompt: String = "",
    initialWorktree: Boolean = false,
    initialBranch: String = "",
    initialBase: String = "",
    initialStart: String = "",
    onBack: () -> Unit,
    onStarted: (SessionInfo) -> Unit,
) {
    val nodes by mesh.nodes.collectAsState()
    val sessions by mesh.sessions.collectAsState()
    val usable = launchableNodes(nodes)
    // In a project, on the computer of its first folder that can run one.
    val home = initialLaunchNodeId(usable, initialNode, project)
    var nodeId by rememberSaveable(initialNode) { mutableStateOf(home) }
    val node = usable.firstOrNull { it.id == nodeId } ?: usable.firstOrNull()
    // The agent last started on the computer, else its first.
    val usual = sessions.filter { it.nodeId == node?.id && it.agent != SHELL_AGENT }
        .maxByOrNull { it.startedAt.seconds }?.agent
        ?.takeIf { a -> node?.agentsList?.any { it.name == a } == true }
    var agent by rememberSaveable(node?.id) { mutableStateOf(usual ?: node?.agentsList?.firstOrNull()?.name.orEmpty()) }
    var profile by rememberSaveable(node?.id, agent) { mutableStateOf("") }
    // A project's folders on the computer, its first chosen.
    val own = project?.folders.orEmpty().filter { it.node == node?.id }.map { it.path }
    var folder by rememberSaveable(node?.id) {
        mutableStateOf(
            if (initialFolder.isNotEmpty() && (initialNode.isEmpty() || initialNode == node?.id)) initialFolder
            else own.firstOrNull().orEmpty(),
        )
    }

    val isShell = agent == SHELL_AGENT
    val supportsOverrides = (node?.revision ?: 0L) >= REVISION_OPEN_OVERRIDES
    val agentInfo = node?.agentsList?.firstOrNull { it.name == agent }
    val profileInfo = agentInfo?.profileDetailsList?.firstOrNull { it.name == profile }
    val defaultYolo = profileInfo?.yolo ?: agentInfo?.yolo ?: false

    // Model & effort overrides (reset when computer or agent changes).
    var selectedModel by rememberSaveable(node?.id, agent) { mutableStateOf("") }
    var selectedEffort by rememberSaveable(node?.id, agent) { mutableStateOf("") }
    var showOverflowModels by rememberSaveable(node?.id, agent) { mutableStateOf(false) }

    // The first prompt, and the word of the sentence under it that is being changed.
    var prompt by rememberSaveable { mutableStateOf(initialPrompt) }
    var picking by rememberSaveable { mutableStateOf<LaunchWord?>(null) }
    var sessionName by rememberSaveable { mutableStateOf("") }
    var yolo by rememberSaveable(node?.id, agent, profile) { mutableStateOf(defaultYolo) }
    var useWorktree by rememberSaveable { mutableStateOf(initialWorktree) }
    var branch by rememberSaveable { mutableStateOf(initialBranch) }

    // Dynamic model catalog fetched per (nodeId, agent) for daemons >= Revision 39.
    val catalogCache = remember { mutableStateMapOf<Pair<String, String>, List<AgentModel>>() }
    var catalogRefreshNonce by remember(node?.id, agent) { mutableIntStateOf(0) }
    var catalogLoading by remember { mutableStateOf(false) }
    val catalogKey = if (node != null && agent.isNotEmpty()) node.id to agent else null

    LaunchedEffect(node?.id, agent, supportsOverrides, catalogRefreshNonce) {
        if (node == null || agent.isEmpty() || isShell || !supportsOverrides) {
            catalogLoading = false
            return@LaunchedEffect
        }
        val key = node.id to agent
        val forceRefresh = catalogRefreshNonce > 0
        if (!forceRefresh && catalogCache.containsKey(key)) {
            catalogLoading = false
            return@LaunchedEffect
        }
        catalogLoading = true
        try {
            val models = mesh.daemon.call(
                envelope {
                    listAgentModels = ListAgentModels.newBuilder()
                        .setNodeId(node.id)
                        .setAgent(agent)
                        .setRefresh(forceRefresh)
                        .build()
                }
            ).agentModels.modelsList
            catalogCache[key] = models
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            // Older daemon or agent without a catalog: keep launch flow uninterrupted.
            catalogCache.putIfAbsent(key, emptyList())
        } finally {
            catalogLoading = false
        }
    }

    val models = catalogKey?.let { catalogCache[it] }.orEmpty()
    val effectiveModel = selectedModel.ifEmpty { profileInfo?.model.orEmpty() }
    val efforts = remember(effectiveModel, models) {
        effortsForModel(effectiveModel, models)
    }

    // Drop any effort that the newly chosen model or profile does not support (including fixed-effort models).
    LaunchedEffect(efforts, effectiveModel) {
        if (selectedEffort.isNotEmpty() && selectedEffort !in efforts) {
            selectedEffort = ""
        }
    }

    var starting by remember { mutableStateOf(false) }
    val act = actor()
    val willSendPrompt = !isShell && prompt.isNotBlank()

    fun start(node: Node) {
        starting = true
        act {
            try {
                val req = OpenSession.newBuilder()
                    .setNodeId(node.id)
                    .setAgent(agent)
                    .setProfile(profile)
                    .setProject(folder.trim())
                    .setCols(COLS)
                    .setRows(ROWS)
                if (sessionName.isNotBlank()) {
                    req.setName(sessionName.trim())
                }
                if (willSendPrompt) {
                    req.setPrompt(prompt.trim())
                }
                if (useWorktree) {
                    // Newer daemons name an empty worktree branch after the repository + random ID.
                    val wtBranch = if (branch.isBlank() && (node.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND)) {
                        ""
                    } else {
                        resolveWorktreeBranch(
                            branchInput = branch,
                            agent = agent,
                            sessionName = sessionName,
                        )
                    }
                    val wt = Worktree.newBuilder()
                        .setRepo(folder.trim())
                        .setBranch(wtBranch)
                    if (initialBase.isNotEmpty()) wt.setBase(initialBase)
                    if (initialStart.isNotEmpty()) wt.setStart(initialStart)
                    req.setWorktree(wt.build())
                }
                if (supportsOverrides && !isShell) {
                    if (selectedModel.isNotEmpty()) {
                        req.setModel(selectedModel)
                    }
                    if (selectedEffort.isNotEmpty() && selectedEffort in efforts) {
                        req.setEffort(selectedEffort)
                    }
                    if (yolo != defaultYolo) {
                        req.setYolo(yolo)
                    }
                }
                val s = mesh.daemon.startSession(req.build())
                mesh.refreshSessions()
                onStarted(s)
            } finally {
                starting = false
            }
        }
    }

    Column(Modifier.fillMaxSize().background(MaterialTheme.colorScheme.background).statusBarsPadding().navigationBarsPadding().imePadding()) {
        Row(Modifier.fillMaxWidth().height(52.dp).padding(horizontal = MakoSpace.Gutter), verticalAlignment = Alignment.CenterVertically) {
            Text(
                if (project != null) stringResource(R.string.new_session_in, project.label) else stringResource(R.string.new_session),
                Modifier.weight(1f).semantics { heading() }, style = MaterialTheme.typography.titleLarge, maxLines = 1, overflow = TextOverflow.Ellipsis,
            )
            CloseButton(onBack)
        }
        if (node == null) {
            Message(stringResource(R.string.no_computers_to_run), stringResource(R.string.no_computers_to_run_body), icon = MakoIcons.Computer)
            return@Column
        }
        Column(Modifier.weight(1f).verticalScroll(rememberScrollState()).padding(horizontal = MakoSpace.Gutter)) {
            if (!isShell) MakoField(
                prompt, { prompt = it }, stringResource(R.string.launch_prompt_hint), Modifier.padding(bottom = 12.dp).lifted(Lift.Rest, MakoShapes.Inset), singleLine = false, minLines = 5, maxLines = 12,
                ground = MaterialTheme.colorScheme.surfaceContainerLow,
            )
            val modelWord = if (selectedModel.isEmpty() && selectedEffort.isEmpty()) stringResource(R.string.launch_default_model) else listOf(
                if (selectedModel.isEmpty()) stringResource(R.string.launch_default_model) else findCatalogModel(models, selectedModel)?.let(::modelDisplayName) ?: shortModel(selectedModel),
                if (selectedEffort.isEmpty()) "" else effortDisplayName(selectedEffort),
            ).filter { it.isNotEmpty() }.joinToString(" ")
            val computer = node.name to LaunchWord.Computer
            val place = folder.trim().let { baseName(it).ifEmpty { it } }.ifEmpty { "~" } to LaunchWord.Folder
            val who = listOf(agent, profile).filter { it.isNotEmpty() }.joinToString(" ") to LaunchWord.Agent
            val copy = stringResource(if (useWorktree) R.string.launch_new_worktree else R.string.launch_same_branch) to LaunchWord.Worktree
            val pick = { word: LaunchWord -> picking = word }
            when {
                isShell -> Sentence(stringResource(R.string.launch_sentence_shell), listOf(computer, place, who, copy), pick)
                !supportsOverrides -> Sentence(stringResource(R.string.launch_sentence_plain), listOf(computer, place, who, copy), pick)
                else -> Sentence(
                    stringResource(R.string.launch_sentence),
                    listOf(
                        computer, place, who, modelWord to LaunchWord.Model,
                        stringResource(if (yolo) R.string.launch_asks_not else R.string.launch_asks) to LaunchWord.Permission, copy,
                    ), pick,
                )
            }
            MakoField(sessionName, { sessionName = it }, stringResource(R.string.launch_session_name_hint), Modifier.padding(top = 12.dp, bottom = 12.dp))
        }
        MakoButton(
            when {
                starting -> stringResource(R.string.launch_starting)
                isShell -> stringResource(R.string.start_agent, agent)
                willSendPrompt -> stringResource(R.string.launch_start_and_send)
                else -> stringResource(R.string.launch_empty)
            },
            { start(node) }, Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 10.dp), enabled = agent.isNotEmpty() && !starting,
        )
    }

    if (node == null) return
    val done = { picking = null }
    when (picking) {
        null -> {}
        LaunchWord.Computer -> Sheet(done, stringResource(R.string.computer)) {
            usable.forEachIndexed { i, n ->
                val detail = if (n.relayed()) {
                    if (n.hops > 2) pluralStringResource(R.plurals.via_and_more, n.hops - 2, mesh.nodeName(n.via), n.hops - 2)
                    else stringResource(R.string.via_node, mesh.nodeName(n.via))
                } else ""
                PickRow(n.name, detail, n.id == node.id, Modifier.lineAbove(i > 0, MakoSpace.Gutter)) { nodeId = n.id; done() }
            }
        }
        LaunchWord.Folder -> {
            val workspace by mesh.workspace.collectAsState()
            val view = remember(workspace.state) { workspace.state.view() }
            val paths = remember(node.id, own, sessions, view.projects) { launchFolders(node.id, sessions, view, own) }
            LaunchFolderSheet(node.name, paths, folder, done) { folder = it; done() }
        }
        LaunchWord.Agent -> Sheet(done, stringResource(R.string.agent)) {
            node.agentsList.forEachIndexed { i, a ->
                PickRow(a.name, a.signInNote.trim(), a.name == agent, Modifier.lineAbove(i > 0, MakoSpace.Gutter)) { agent = a.name }
            }
            val profiles = agentInfo?.profilesList.orEmpty().ifEmpty { agentInfo?.profileDetailsList.orEmpty().map { it.name } }
            if (profiles.isNotEmpty()) {
                ListHeading(stringResource(R.string.profile))
                PickRow(stringResource(R.string.profile_default), "", profile.isEmpty()) { profile = "" }
                for (p in profiles) PickRow(
                    p, agentInfo?.profileDetailsList?.firstOrNull { it.name == p }?.description.orEmpty(), p == profile, Modifier.lineAbove(start = MakoSpace.Gutter),
                ) { profile = p }
            }
        }
        LaunchWord.Model -> Sheet(done, stringResource(R.string.launch_model_effort)) {
            val usualModel = profileInfo?.model?.takeIf { it.isNotBlank() }?.let { findCatalogModel(models, it)?.let(::modelDisplayName) ?: shortModel(it) }
            PickRow(usualModel?.let { stringResource(R.string.launch_default_named, it) } ?: stringResource(R.string.launch_default), "", selectedModel.isEmpty()) { selectedModel = "" }
            val first = models.filterNot { it.overflow }.ifEmpty { models }
            val more = if (first.size == models.size) emptyList() else models.filter { it.overflow }
            for (m in first + more.filter { showOverflowModels || it.id == selectedModel }) PickRow(
                modelDisplayName(m), "", selectedModel == m.id, Modifier.lineAbove(start = MakoSpace.Gutter),
            ) { selectedModel = m.id }
            Row(Modifier.padding(horizontal = 6.dp)) {
                if (more.isNotEmpty()) LinkButton(
                    if (showOverflowModels) stringResource(R.string.launch_fewer_models) else stringResource(R.string.launch_more_models, more.size),
                    { showOverflowModels = !showOverflowModels },
                )
                Spacer(Modifier.weight(1f))
                LinkButton(stringResource(if (catalogLoading) R.string.launch_loading_models else R.string.launch_refresh_models), { if (!catalogLoading) catalogRefreshNonce++ })
            }
            if (efforts.isNotEmpty()) {
                ListHeading(stringResource(R.string.launch_effort))
                val usualEffort = profileInfo?.effort?.takeIf { it.isNotBlank() }?.let(::effortDisplayName)
                FlowRow(
                    Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 4.dp), horizontalArrangement = Arrangement.spacedBy(6.dp), verticalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    ChoiceChip(usualEffort?.let { stringResource(R.string.launch_default_named, it) } ?: stringResource(R.string.launch_default), selectedEffort.isEmpty()) { selectedEffort = "" }
                    for (e in efforts) ChoiceChip(effortDisplayName(e), selectedEffort == e) { selectedEffort = e }
                }
            }
        }
        LaunchWord.Permission -> Sheet(done, stringResource(R.string.launch_permission)) {
            PickRow(stringResource(R.string.launch_asks_title), stringResource(R.string.launch_asks_body), !yolo) { yolo = false; done() }
            PickRow(stringResource(R.string.launch_asks_not_title), stringResource(R.string.launch_yolo_body), yolo, Modifier.lineAbove(start = MakoSpace.Gutter)) { yolo = true; done() }
        }
        LaunchWord.Worktree -> Sheet(done, stringResource(R.string.launch_where)) {
            PickRow(stringResource(R.string.launch_same_branch), stringResource(R.string.launch_same_branch_body), !useWorktree) { useWorktree = false; done() }
            PickRow(stringResource(R.string.launch_new_worktree), stringResource(R.string.launch_worktree_body), useWorktree, Modifier.lineAbove(start = MakoSpace.Gutter)) { useWorktree = true }
            if (useWorktree) MakoField(branch, { branch = it }, stringResource(R.string.launch_branch_hint), Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 8.dp))
        }
    }
}

/** LaunchWord is a word of the sentence that says how a session starts, which is pressed to say another. */
private enum class LaunchWord { Computer, Folder, Agent, Model, Permission, Worktree }

private val Placeholder = Regex("""%(\d)\${'$'}s""")

/**
 * Sentence says in [format], whose places are taken by [words] in their
 * order, how a session starts: what can be changed is underlined in it.
 */
@Composable
private fun Sentence(format: String, words: List<Pair<String, LaunchWord>>, onPick: (LaunchWord) -> Unit) {
    val colors = MaterialTheme.colorScheme
    val style = TextLinkStyles(SpanStyle(color = colors.onSurface, fontWeight = FontWeight.SemiBold, textDecoration = TextDecoration.Underline))
    val pick by rememberUpdatedState(onPick)
    val said = remember(format, words, style) {
        buildAnnotatedString {
            var at = 0
            for (place in Placeholder.findAll(format)) {
                append(format.substring(at, place.range.first))
                val (word, what) = words[place.groupValues[1].toInt() - 1]
                withLink(LinkAnnotation.Clickable(what.name, style) { pick(what) }) { append(word) }
                at = place.range.last + 1
            }
            append(format.substring(at))
        }
    }
    HorizontalDivider(color = MakoColors.hairline)
    Text(said, Modifier.fillMaxWidth().padding(top = 8.dp), style = MaterialTheme.typography.bodyLarge.copy(fontSize = 16.sp, lineHeight = 38.sp), color = MakoColors.faint)
}

/** A session started here opens at a desktop window's size, where it is likely seen next. */
private const val COLS = 120
private const val ROWS = 36

/** Agent name for a plain terminal shell, which does not accept AI prompts or model overrides. */
private const val SHELL_AGENT = "shell"

/** First protocol revision supporting OpenSession.model/effort/yolo overrides (protocol.RevisionTemplatesAndDecisions). */
private const val REVISION_OPEN_OVERRIDES = 39L

private val NON_BRANCH_SLUG = Regex("[^a-z0-9]+")

/**
 * Returns the trimmed user-supplied branch name when non-blank, or generates a
 * valid Git branch name (`mako/<slug>-<MMdd-HHmmss>`) because the daemon's
 * `gitstat.AddWorktree` requires a non-empty valid branch name.
 */
internal fun resolveWorktreeBranch(
    branchInput: String,
    agent: String,
    sessionName: String = "",
    nowMillis: Long = System.currentTimeMillis(),
): String {
    val trimmed = branchInput.trim()
    if (trimmed.isNotEmpty()) return trimmed
    val rawSeed = sessionName.trim().ifEmpty { agent.trim() }.lowercase(Locale.ROOT)
    val slug = rawSeed.replace(NON_BRANCH_SLUG, "-").trim('-').take(24).trimEnd('-').ifEmpty { "session" }
    val stamp = SimpleDateFormat("MMdd-HHmmss", Locale.US).format(Date(nowMillis))
    return "mako/$slug-$stamp"
}
