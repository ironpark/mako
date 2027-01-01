package dev.ironpark.mako.ui

import androidx.compose.foundation.layout.size
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.compositionLocalOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import dev.ironpark.mako.HeldAnswer
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.of
import dev.ironpark.mako.sessionOffline
import dev.ironpark.mako.v2.JobProgress
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.WorkspaceView
import dev.ironpark.mako.workspace.view
import kotlinx.coroutines.delay

/**
 * Overview is all the root's tabs show, read once for the four of them: the
 * sessions, the computers they are on, and the projects they are in.
 */
internal class Overview(
    val sessions: List<SessionInfo>, val nodes: List<Node>, val view: WorkspaceView,
    val projects: List<ProjectItem>,
) {
    private val homes: Map<String, ProjectItem> = buildMap { for (p in projects) for (s in p.sessions) putIfAbsent(s.id, p) }

    /** The computers that cannot be reached, with what is on each: what those sessions were last seen at cannot be answered or gone on with. */
    val lost: Map<Node, List<SessionInfo>> = nodes.filter { it.sessionOffline() }
        .associateWith { n -> sessions.filter { it.nodeId == n.id } }.filterValues { it.isNotEmpty() }

    /** Every session within reach, as the first tab groups them. */
    val now: NowGroups = within(null)

    /** The sessions within reach that are among those of [ids], or all; what waits for you is told wherever it is. */
    fun within(ids: Set<String>?): NowGroups {
        val away = lost.keys.map { it.id }.toSet()
        val all = nowGroups(sessions.filter { it.nodeId !in away }, view.pinnedSessions)
        if (ids == null) return all
        fun List<SessionInfo>.kept() = filter { it.id in ids }
        return NowGroups(all.needs, all.working.kept(), all.ended.kept(), all.resting.kept())
    }

    /** Those of the space at an index of the workspace; 0 is every project's. */
    fun within(space: Int): NowGroups =
        if (space == 0) now else within(homeProjects(projects, space, view.pinnedProjects).flatMap { p -> p.sessions.map { it.id } }.toSet())

    /** The project a session is in. */
    fun projectOf(s: SessionInfo): ProjectItem? = homes[s.id]

    /** Whether a session's computer tells it from the others: there is more than one. */
    val manyNodes: Boolean = nodes.count { it.hasSessionRoute() } > 1 || sessions.map { it.nodeId }.distinct().size > 1
}

@Composable
internal fun rememberOverview(mesh: Mesh): Overview {
    val told by mesh.sessions.collectAsState()
    val nodes by mesh.nodes.collectAsState()
    val workspace by mesh.workspace.collectAsState()
    val held by mesh.answers.held.collectAsState()
    val sessions = remember(told, held) { told.answered(held) }
    val view = remember(workspace.state) { workspace.state.view() }
    val projects = remember(view, sessions, nodes) { projectIndex(view, sessions, mesh::nodeName) }
    return remember(sessions, nodes, view, projects) { Overview(sessions, nodes, view, projects) }
}

/**
 * The sessions as they stand with the answers given on this phone, some of
 * which are yet to go: what was answered no longer asks, and works on.
 */
internal fun List<SessionInfo>.answered(held: List<HeldAnswer>): List<SessionInfo> =
    if (held.isEmpty()) this else map { if (held.of(it) == null) it else it.toBuilder().clearApproval().setStatus("working").build() }

/**
 * The sessions as the first tab groups them, each in one group: those that
 * wait for you; those at work; those that ended a turn you have not seen; and the rest that has not exited.
 */
internal data class NowGroups(
    val needs: List<SessionInfo>, val working: List<SessionInfo>, val ended: List<SessionInfo>, val resting: List<SessionInfo>,
)

internal fun nowGroups(sessions: List<SessionInfo>, pinned: List<String>): NowGroups {
    val (needs, rest) = sessions.partition { it.needsYou() }
    val (working, still) = rest.partition { it.working() }
    val (ended, resting) = still.partition { it.isUnread() }
    // An agent another started is its starter's to tell of, where that one is in the same group.
    val family = SessionFamilyIndex(sessions)
    val pins = pinned.withIndex().associate { (i, id) -> id to i }
    return NowGroups(
        needs = needingYou(needs),
        // By when they started, so that none moves under a finger as they work.
        working = family.topLevelTabs(working).sortedWith(compareBy({ it.startedAt.millis() }, { it.id })),
        ended = family.topLevelTabs(ended).sortedByDescending { it.statusAt.millis() },
        resting = family.topLevelTabs(resting.filter { it.state != "exited" })
            .sortedWith(compareBy<SessionInfo> { pins[it.id] ?: Int.MAX_VALUE }.thenByDescending { it.lastActive() }),
    )
}

/**
 * How long a job is still expected to take, in whole minutes; null while no
 * one said, and once it has taken longer than was said, which is not known.
 */
internal fun JobProgress.minutesLeft(): Int? {
    val left = leftMs - workedMs
    return if (leftMs <= 0 || left <= 0 || done >= total) null else ((left + 59_999) / 60_000).toInt()
}

/** How much of its job a session's agent says is done, 0 to 1; null where it says nothing of it. */
internal fun SessionInfo.jobDone(): Float? =
    if (!hasJobProgress() || jobProgress.total == 0 || !working()) null
    else (jobProgress.done.toFloat() / jobProgress.total).coerceIn(0f, 1f)

/** Now, moving on with the clock: what says "ago" reads it, to be said again. */
internal val LocalNow = compositionLocalOf { 0L }

@Composable
internal fun ProvideNow(content: @Composable () -> Unit) {
    var now by remember { mutableLongStateOf(System.currentTimeMillis()) }
    LaunchedEffect(Unit) {
        while (true) {
            delay(30_000)
            now = System.currentTimeMillis()
        }
    }
    CompositionLocalProvider(LocalNow provides now, content = content)
}
