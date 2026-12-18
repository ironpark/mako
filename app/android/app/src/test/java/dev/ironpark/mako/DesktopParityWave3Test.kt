package dev.ironpark.mako

import dev.ironpark.mako.ui.QuickActionItem
import dev.ironpark.mako.ui.QuickRoutineHit
import dev.ironpark.mako.ui.dedupeSessionPorts
import dev.ironpark.mako.ui.filterQuickActions
import dev.ironpark.mako.ui.isValidGitBranchName
import dev.ironpark.mako.ui.isVisibleProgramStatus
import dev.ironpark.mako.ui.isVisibleWorktreeSetup
import dev.ironpark.mako.ui.parseBadgeColor
import dev.ironpark.mako.ui.parseShieldsBadgeUrl
import dev.ironpark.mako.ui.parseSvgBadge
import dev.ironpark.mako.ui.searchRoutines
import dev.ironpark.mako.ui.sessionPortUrl
import dev.ironpark.mako.ui.sortGitWorktrees
import dev.ironpark.mako.v2.GitWorktreeListEntry
import dev.ironpark.mako.v2.ProgramStatus
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.SessionListeningPort
import dev.ironpark.mako.v2.WorktreeSetupStatus
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class DesktopParityWave3Test {

    @Test
    fun sessionPortUrlAndDeduplication() {
        val wildcard = SessionListeningPort.newBuilder().setPort(5173).setHost("0.0.0.0").setProcess("vite").build()
        assertEquals("http://127.0.0.1:5173", sessionPortUrl(wildcard))

        val ipv6Wildcard = SessionListeningPort.newBuilder().setPort(3000).setHost("::").build()
        assertEquals("http://127.0.0.1:3000", sessionPortUrl(ipv6Wildcard))

        val explicitUrl = SessionListeningPort.newBuilder()
            .setPort(8080)
            .setUrl("http://localhost:8080/admin")
            .build()
        assertEquals("http://localhost:8080/admin", sessionPortUrl(explicitUrl))

        val unsafeUrl = SessionListeningPort.newBuilder()
            .setPort(8080)
            .setUrl("javascript:alert(1)")
            .build()
        assertEquals("http://127.0.0.1:8080", sessionPortUrl(unsafeUrl))

        val deduped = dedupeSessionPorts(
            listOf(
                SessionListeningPort.newBuilder().setPort(0).build(),
                SessionListeningPort.newBuilder().setPort(5173).setSource("process").build(),
                SessionListeningPort.newBuilder().setPort(3000).setProcess("node").build(),
                SessionListeningPort.newBuilder().setPort(5173).setUrl("http://localhost:5173/").setSource("screen").build(),
            ),
        )
        assertEquals(listOf(3000, 5173), deduped.map { it.port })
        assertEquals("http://localhost:5173/", deduped[1].url)
    }

    @Test
    fun programStatusAndWorktreeSetupVisibility() {
        val running = ProgramStatus.newBuilder().setState("working").setApp("codex").setProgress(-1).build()
        assertFalse(running.isVisibleProgramStatus("codex"))
        assertTrue(running.toBuilder().setMessage("Building").build().isVisibleProgramStatus("codex"))
        assertTrue(running.toBuilder().setState("blocked").build().isVisibleProgramStatus("codex"))
        assertFalse((null as ProgramStatus?).isVisibleProgramStatus())
        assertFalse(ProgramStatus.newBuilder().setState("idle").setTitle("Resting").build().isVisibleProgramStatus())
        assertTrue(ProgramStatus.newBuilder().setState("working").setApp("cargo").setProgress(45).build().isVisibleProgramStatus())
        assertTrue(ProgramStatus.newBuilder().setState("blocked").setTitle("Waiting for approval").build().isVisibleProgramStatus())
        assertTrue(ProgramStatus.newBuilder().setState("error").setMessage("Tests failed").build().isVisibleProgramStatus())

        assertFalse((null as WorktreeSetupStatus?).isVisibleWorktreeSetup())
        assertFalse(WorktreeSetupStatus.newBuilder().setState("done").build().isVisibleWorktreeSetup())
        assertFalse(WorktreeSetupStatus.newBuilder().setState("skipped").build().isVisibleWorktreeSetup())
        assertTrue(WorktreeSetupStatus.newBuilder().setState("queued").build().isVisibleWorktreeSetup())
        assertTrue(WorktreeSetupStatus.newBuilder().setState("running").build().isVisibleWorktreeSetup())
        assertTrue(WorktreeSetupStatus.newBuilder().setState("failed").setError("npm ci failed").build().isVisibleWorktreeSetup())
        assertTrue(WorktreeSetupStatus.newBuilder().setState("interrupted").build().isVisibleWorktreeSetup())
    }

    @Test
    fun gitBranchValidationAndWorktreeOrdering() {
        assertTrue(isValidGitBranchName("feat/android-wave3"))
        assertTrue(isValidGitBranchName("fix_123"))
        assertFalse(isValidGitBranchName(""))
        assertFalse(isValidGitBranchName("-bad"))
        assertFalse(isValidGitBranchName("a..b"))
        assertFalse(isValidGitBranchName("has space"))
        assertFalse(isValidGitBranchName("bad.lock"))
        assertFalse(isValidGitBranchName("bad~1"))

        val ordered = sortGitWorktrees(
            listOf(
                GitWorktreeListEntry.newBuilder().setPath("/repo/wt-z").setBranch("z-branch").build(),
                GitWorktreeListEntry.newBuilder().setPath("/repo").setBranch("main").setMain(true).build(),
                GitWorktreeListEntry.newBuilder().setPath("/repo/wt-a").setBranch("a-branch").build(),
            ),
        )
        assertEquals(listOf("main", "a-branch", "z-branch"), ordered.map { it.branch })
    }

    @Test
    fun quickSearchRoutinesAndActionsFiltering() {
        val routines = listOf(
            QuickRoutineHit(
                nodeId = "n1",
                nodeName = "MacBook",
                routine = Routine.newBuilder().setId("r1").setName("Nightly CI").setSchedule("@daily").setAgent("claude").setProject("/repos/mako").build(),
            ),
            QuickRoutineHit(
                nodeId = "n2",
                nodeName = "Linux",
                routine = Routine.newBuilder().setId("r2").setName("PR Triage").setTrigger("forge_pr_opened").setAgent("codex").setProject("/repos/homun").build(),
            ),
        )
        assertEquals(2, searchRoutines(routines, "").size)
        assertEquals(listOf("r1"), searchRoutines(routines, "nightly mako").map { it.routine.id })
        assertEquals(listOf("r2"), searchRoutines(routines, "codex linux").map { it.routine.id })
        assertEquals(emptyList<QuickRoutineHit>(), searchRoutines(routines, "nonexistent"))

        val actions = listOf(
            QuickActionItem("new", "New session start agent 새 세션"),
            QuickActionItem("settings", "Settings theme preferences 설정 테마"),
        )
        assertEquals(listOf("settings"), filterQuickActions(actions, "테마").map { it.id })
        assertEquals(listOf("new"), filterQuickActions(actions, "start session").map { it.id })
    }

    @Test
    fun shieldsUrlAndSvgBadgeParsing() {
        val go = parseShieldsBadgeUrl("https://img.shields.io/badge/Go-1.24--rc1-00ADD8?style=flat")
        assertNotNull(go)
        assertEquals("Go", go!!.label)
        assertEquals("1.24-rc1", go.value)
        assertEquals(0xFF00ADD8.toInt(), go.colorArgb)

        val customLabel = parseShieldsBadgeUrl("https://img.shields.io/badge/build-passing-brightgreen?label=CI&color=blue")
        assertNotNull(customLabel)
        assertEquals("CI", customLabel!!.label)
        assertEquals("passing", customLabel.value)
        assertEquals(parseBadgeColor("blue"), customLabel.colorArgb)

        assertNull(parseShieldsBadgeUrl("https://example.com/photo.png"))

        val svg = """
            <svg xmlns="http://www.w3.org/2000/svg" width="90" height="20">
              <title>CI: passing</title>
              <rect width="30" height="20" fill="#555"/>
              <rect x="30" width="60" height="20" fill="#4c1"/>
              <text x="15" y="14">CI</text>
              <text x="60" y="14">passing</text>
            </svg>
        """.trimIndent()
        val parsed = parseSvgBadge(svg)
        assertNotNull(parsed)
        assertEquals("CI", parsed!!.label)
        assertEquals("passing", parsed.value)
        assertEquals(0xFF44CC11.toInt(), parsed.colorArgb)

        assertNull(parseSvgBadge("<html><body>not svg</body></html>"))
    }
}
