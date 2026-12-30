package dev.ironpark.mako.ui

import com.google.protobuf.Timestamp
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.v2.AgentPullRequest
import dev.ironpark.mako.v2.AgentWork
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.ElementMeta
import dev.ironpark.mako.v2.Envelope
import dev.ironpark.mako.v2.HLC
import dev.ironpark.mako.v2.JobProgress
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.ProjectEntry
import dev.ironpark.mako.v2.ProjectRootEntry
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.QuestionOption
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.StringReg
import dev.ironpark.mako.v2.Workspace
import dev.ironpark.mako.v2.WorkspaceState
import org.json.JSONObject

/** Sample is a mesh as someone's might be: a relay and what is behind it, a project of two folders, and sessions at every point of a turn. */
internal object Sample {
    private const val REVISION = 200L
    private fun ago(minutes: Long) = Timestamp.newBuilder().setSeconds(System.currentTimeMillis() / 1000 - minutes * 60).build()
    private fun node(id: String, name: String, os: String = "darwin") = Node.newBuilder().setId(id).setName(name).setOs(os).setArch("arm64")
        .setVersion("0.37.0").setRevision(REVISION).setSource("mdns").setTrustsUs(true).setTrusted(true).setHops(1).setLink("up")

    val nodes: List<Node> = listOf(
        node("n", "studio").build(),
        node("hub", "homelab", "linux").build(),
        node("far", "build-box", "linux").setTrustsUs(false).setHops(2).setVia("hub").setLink("").build(),
        node("deep", "gpu-rack", "linux").setTrustsUs(false).setHops(4).setVia("hub").setLink("").build(),
        node("old", "laptop").setHops(0).setLink("down").setLinkError("no route to host").build(),
    )

    fun session(id: String, name: String, project: String, node: String = "n", agent: String = "claude", status: String = "idle", minutes: Long = 5) =
        SessionInfo.newBuilder().setId(id).setNodeId(node).setName(name).setProject(project).setRepo(project).setAgent(agent).setState("running").setStatus(status)
            .setCaps(CAP_CHAT).setStartedAt(ago(minutes + 60)).setStatusAt(ago(minutes)).setCols(80).setRows(24)

    fun asks(s: SessionInfo.Builder, command: String, minutes: Long = 2): SessionInfo.Builder = s.setApproval(
        Approval.newBuilder().setId("ap-${s.id}").setTool("Bash").setKind("shell").setDetail(command).setSince(ago(minutes))
            .setInput(JSONObject().put("command", command).toString()),
    )

    val sessions: List<SessionInfo> = listOf(
        asks(session("build", "Upgrade Gradle", "/w/api", status = "working"), "./gradlew test --rerun-tasks", 1).build(),
        asks(session("push", "Fix login redirect", "/w/web", agent = "codex", status = "working"), "git push origin fix/login", 3).build(),
        session("ask", "Pick a cache", "/notes", "hub", status = "waiting").setApproval(
            Approval.newBuilder().setId("ap-ask").setTool("AskUserQuestion").setSince(ago(4)).addQuestions(
                Question.newBuilder().setQuestion("Which cache should the API use?").addOptions(QuestionOption.newBuilder().setLabel("Redis")).addOptions(QuestionOption.newBuilder().setLabel("In memory")),
            ),
        ).build(),
        session("work", "Port the parser", "/w/api", "far", status = "working")
            .setJobProgress(JobProgress.newBuilder().setDone(6).setTotal(9).setAt(ago(1)).setLeftMs(12 * 60_000)).build(),
        session("done", "Write release notes", "/w/web", status = "done", minutes = 9).setAttentionSeq(2)
            .setAgentWork(AgentWork.newBuilder().addPullRequests(AgentPullRequest.newBuilder().setUrl("https://github.com/acme/web/pull/42").setState("open")).setCanClose(true)).build(),
        session("done2", "Trim the image", "/notes", "hub", agent = "codex", status = "done", minutes = 30).setAttentionSeq(1).build(),
        session("rest", "Notes on routing", "/notes", minutes = 300).build(),
    )

    private val at = HLC.newBuilder().setWallTime(1).setNodeId("n").build()
    private fun reg(v: String) = StringReg.newBuilder().setValue(v).setClock(at).build()
    private fun folder(id: String, label: String, vararg places: String) = ProjectRootEntry.newBuilder().setId(id).setCreatedAt(at).setLabel(reg(label)).setRank(reg(label))
        .apply { places.forEach { putLocations(it, ElementMeta.newBuilder().setAddedAt(at).build()) } }.build()

    /** One project, "Shop", put together of two folders, one of which is on two computers. */
    val workspace: WorkspaceState = WorkspaceState.newBuilder().putProjects(
        "shop", ProjectEntry.newBuilder().setId("shop").setCreatedAt(at).setName(reg("Shop"))
            .putRoots("api", folder("api", "api", "n\u0000/w/api", "far\u0000/w/api")).putRoots("web", folder("web", "web", "n\u0000/w/web")).build(),
    ).build()

    /** The node of it all. It takes answers and edits, and keeps to what it had. */
    fun daemon(): FakeDaemon = FakeDaemon(REVISION) { e, send ->
        when {
            e.hasWorkspace() -> send(envelope { workspace = Workspace.newBuilder().setState(this@Sample.workspace).build() })
            e.hasSeeSession() -> send(envelope { sessionInfo = this@Sample.sessions.first { it.id == e.seeSession.sessionId }.toBuilder().setSeenSeq(e.seeSession.seq).build() })
            e.hasAnswerApproval() -> send(Envelope.getDefaultInstance())
        }
    }.also {
        it.nodes = nodes
        it.refresh(*sessions.toTypedArray())
        it.runs(workspace)
    }
}
