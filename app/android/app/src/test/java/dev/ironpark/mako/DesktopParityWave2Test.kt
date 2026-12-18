package dev.ironpark.mako

import dev.ironpark.mako.ui.buildPromoteToWorktreeRequest
import dev.ironpark.mako.ui.buildRoutineSpec
import dev.ironpark.mako.ui.canPromoteSessionToWorktree
import dev.ironpark.mako.ui.isAllowedBrowserUrl
import dev.ironpark.mako.ui.routineAgentOptions
import dev.ironpark.mako.ui.shortCommitHash
import dev.ironpark.mako.v2.AgentInfo
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.Worktree
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class DesktopParityWave2Test {

    @Test
    fun browserUrlPolicyAllowsOnlyHttpAndHttpsWithHost() {
        assertTrue(isAllowedBrowserUrl("http://127.0.0.1:4173/dashboard"))
        assertTrue(isAllowedBrowserUrl("http://localhost:3000"))
        assertTrue(isAllowedBrowserUrl("https://example.com/docs?q=1#top"))
        assertTrue(isAllowedBrowserUrl("  https://sub.domain.dev/path  "))

        assertFalse(isAllowedBrowserUrl(""))
        assertFalse(isAllowedBrowserUrl("   "))
        assertFalse(isAllowedBrowserUrl("http://"))
        assertFalse(isAllowedBrowserUrl("https://"))
        assertFalse(isAllowedBrowserUrl("file:///etc/passwd"))
        assertFalse(isAllowedBrowserUrl("javascript:alert(1)"))
        assertFalse(isAllowedBrowserUrl("content://com.example.provider/secret"))
        assertFalse(isAllowedBrowserUrl("intent://scan/#Intent;scheme=zxing;end"))
        assertFalse(isAllowedBrowserUrl("data:text/html,<script>alert(1)</script>"))
        assertFalse(isAllowedBrowserUrl("ftp://example.com/file"))
        assertFalse(isAllowedBrowserUrl("not a url at all"))
    }

    @Test
    fun shortCommitHashFormatsFullAndShortHashes() {
        assertEquals("27a7aae", shortCommitHash("27a7aae81234567890abcdef"))
        assertEquals("27a7aae", shortCommitHash("  27a7aae8  "))
        assertEquals("abc", shortCommitHash("abc"))
        assertEquals("", shortCommitHash("   "))
    }

    @Test
    fun promoteToWorktreeEligibilityMatchesRevisionAndSessionState() {
        val mainSession = SessionInfo.newBuilder()
            .setId("s1")
            .setNodeId("n1")
            .setRepo("/repos/mako")
            .setProject("/repos/mako")
            .setBranch("main")
            .build()
        val nonGitSession = SessionInfo.newBuilder()
            .setId("s2")
            .setNodeId("n1")
            .setProject("/tmp/scratch")
            .build()
        val alreadyWorktree = mainSession.toBuilder()
            .setWorktree(Worktree.newBuilder().setRepo("/repos/mako").setPath("/repos/.worktrees/wt1").setBranch("feat/a"))
            .build()

        assertTrue(canPromoteSessionToWorktree(mainSession, supportsPromote = true))
        assertFalse(canPromoteSessionToWorktree(mainSession, supportsPromote = false))
        assertFalse(canPromoteSessionToWorktree(null, supportsPromote = true))
        assertFalse(canPromoteSessionToWorktree(nonGitSession, supportsPromote = true))
        assertFalse(canPromoteSessionToWorktree(alreadyWorktree, supportsPromote = true))

        val req = buildPromoteToWorktreeRequest(
            session = mainSession,
            branch = "  feat/android-wt  ",
            base = "  main ",
            keepMainChanges = true,
        )
        assertEquals("n1", req.nodeId)
        assertEquals("s1", req.sessionId)
        assertEquals("feat/android-wt", req.branch)
        assertEquals("main", req.base)
        assertTrue(req.keepMainChanges)
    }

    @Test
    fun routineSpecValidationAndAgentOptions() {
        val validCron = buildRoutineSpec(
            name = " Nightly triage ",
            trigger = "cron",
            schedule = " @daily ",
            project = " /repos/mako ",
            agent = "claude:fast",
            prompt = "Check open issues",
            worktree = true,
        )
        assertNotNull(validCron)
        assertEquals("Nightly triage", validCron!!.name)
        assertEquals("cron", validCron.trigger)
        assertEquals("@daily", validCron.schedule)
        assertEquals("/repos/mako", validCron.project)
        assertEquals("claude:fast", validCron.agent)
        assertEquals("Check open issues", validCron.prompt)
        assertTrue(validCron.worktree)
        assertTrue(validCron.enabled)

        // Forge triggers do not require a cron schedule and clear schedule if supplied.
        val validForge = buildRoutineSpec(
            name = "CI Fixer",
            trigger = "forge_ci_failed",
            schedule = "@hourly",
            project = "/repos/mako",
            agent = "codex",
            prompt = "Inspect failing CI run",
            worktree = true,
        )
        assertNotNull(validForge)
        assertEquals("forge_ci_failed", validForge!!.trigger)
        assertEquals("", validForge.schedule)

        // Invalid specs return null.
        assertNull(buildRoutineSpec("", "cron", "@daily", "/repos/mako", "claude", "Run", false))
        assertNull(buildRoutineSpec("Name", "cron", "   ", "/repos/mako", "claude", "Run", false))
        assertNull(buildRoutineSpec("Name", "cron", "@daily", "", "claude", "Run", false))
        assertNull(buildRoutineSpec("Name", "cron", "@daily", "/repos/mako", "claude", "   ", false))

        val node = Node.newBuilder()
            .setId("n1")
            .addAgents(AgentInfo.newBuilder().setName("shell"))
            .addAgents(AgentInfo.newBuilder().setName("claude").addProfiles("fast").addProfiles("deep"))
            .addAgents(AgentInfo.newBuilder().setName("codex"))
            .build()
        assertEquals(
            listOf("claude", "claude:fast", "claude:deep", "codex"),
            routineAgentOptions(node),
        )
        assertEquals(emptyList<String>(), routineAgentOptions(null))
    }
}
