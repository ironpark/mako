package dev.ironpark.mako.ui

import dev.ironpark.mako.Mesh
import dev.ironpark.mako.nodeSupportsRevision
import dev.ironpark.mako.v2.AccountLimit
import dev.ironpark.mako.v2.AgentAccountUsage
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.GoalStatus
import dev.ironpark.mako.v2.LiveBlock
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.SessionInfo
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class SessionFeaturesTest {
    @Test
    fun ghostSuffixMatchesCaseInsensitiveUnicodePrefixes() {
        assertEquals("run tests", ghostSuffix("", "  run tests  "))
        assertEquals(" tests", ghostSuffix("RUN", "run tests"))
        assertEquals("", ghostSuffix("run tests", "run tests"))
        assertEquals("", ghostSuffix("run tests extra", "run tests"))
        assertEquals("", ghostSuffix("build", "run tests"))
        assertEquals(" 테스트 실행", ghostSuffix("유닛", "유닛 테스트 실행"))
        assertEquals("", ghostSuffix("abc", "   "))
    }

    @Test
    fun extractPromptSuggestionAndRestsAtPrompt() {
        val blocks = listOf(
            LiveBlock.newBuilder().setKind("thinking").setText("hmm").build(),
            LiveBlock.newBuilder().setKind(LIVE_KIND_SUGGESTION).setText("  Add unit tests  ").build(),
        )
        assertEquals("Add unit tests", extractPromptSuggestion(blocks))
        assertEquals("", extractPromptSuggestion(emptyList()))

        val idle = SessionInfo.newBuilder().setState("running").setStatus("idle").build()
        assertTrue(restsAtPrompt(idle))

        val compacting = idle.toBuilder().setStatus("compacting").build()
        assertTrue(compacting.working())
        assertFalse(restsAtPrompt(compacting))

        val withApproval = idle.toBuilder()
            .setApproval(Approval.newBuilder().setId("a1").build())
            .build()
        assertFalse(restsAtPrompt(withApproval))

        val exited = idle.toBuilder().setState("exited").build()
        assertFalse(restsAtPrompt(exited))
    }

    @Test
    fun parseSideQuestionCommandHandlesBtwAndCodexSide() {
        assertEquals(SideQuestionCommand(""), parseSideQuestionCommand("claude", "/btw"))
        assertEquals(SideQuestionCommand("what port is used?"), parseSideQuestionCommand("claude", "  /BTW   what port is used? "))
        assertEquals(SideQuestionCommand("check this"), parseSideQuestionCommand("codex", "/side check this"))
        assertNull(parseSideQuestionCommand("claude", "/side check this"))
        assertNull(parseSideQuestionCommand("claude", "/compact"))
        assertNull(parseSideQuestionCommand("claude", "btw hello"))
        assertNull(parseSideQuestionCommand("claude", ""))
    }

    @Test
    fun checkpointPromptKeyAndMatchingHandlesDuplicates() {
        val k1 = checkpointPromptKey("fix bug\r\n")
        val k2 = checkpointPromptKey("  fix bug  ")
        assertEquals(16, k1.length)
        assertEquals(k1, k2)
        assertEquals("", checkpointPromptKey("   "))

        // list_checkpoints returns newest-first with prompt = 16-hex SHA-256 prompt key.
        val parsed = parseCheckpointsJson(
            """
            [
              {"key":"turn-$k1-2","kind":"turn","commit":"bbb222","session_id":"s1","prompt":"$k1","created_at":2000},
              {"key":"turn-$k1-1","kind":"turn","commit":"aaa111","session_id":"s1","prompt":"$k1","created_at":1000},
              {"key":"","commit":"ignored"}
            ]
            """.trimIndent(),
        )
        assertEquals(2, parsed.size)
        assertEquals("turn-$k1-2", parsed[0].key)
        assertEquals("aaa111", parsed[1].commit)
        assertEquals("snap999", parseSafetySnapshotCommit("""{"commit":"snap999"}"""))
        assertEquals("", parseSafetySnapshotCommit("not json"))

        val messages = listOf(
            ChatMessage.newBuilder().setRole("user").setText("fix bug").build(),
            ChatMessage.newBuilder().setRole("assistant").setText("done 1").build(),
            ChatMessage.newBuilder().setRole("user").setText("fix bug").build(),
            ChatMessage.newBuilder().setRole("assistant").setText("done 2").build(),
        )
        assertEquals("turn-$k1-1", findTurnCheckpointKey(messages, 0, parsed))
        assertEquals("turn-$k1-2", findTurnCheckpointKey(messages, 1, parsed))
        assertEquals("", findTurnCheckpointKey(messages, 5, parsed))
    }

    @Test
    fun printableRepoContentEscapesControlAndBidiChars() {
        val raw = "echo ok\r\n\t\u001b[31m\u202ehidden"
        val clean = printableRepoContent(raw)
        assertEquals("echo ok\\r\n\t\\u001b[31m\\u202ehidden", clean)
    }

    @Test
    fun accountUsageCalculationsRespectResetAndDisabledLimits() {
        val nowMs = 1_700_000_000_000L
        val active = AccountLimit.newBuilder().setUsed(72.5).setResets((nowMs / 1000L) + 3600L).build()
        val expired = AccountLimit.newBuilder().setUsed(99.0).setResets((nowMs / 1000L) - 10L).build()
        val disabled = AccountLimit.newBuilder().setUsed(100.0).setDisabled(true).build()

        assertEquals(0.725f, effectiveLimitUsedFraction(active, nowMs), 0.001f)
        assertEquals(0f, effectiveLimitUsedFraction(expired, nowMs), 0.001f)
        assertEquals(0f, effectiveLimitUsedFraction(disabled, nowMs), 0.001f)

        val account = AgentAccountUsage.newBuilder()
            .setAgent("claude")
            .setStatus("available")
            .addLimits(active)
            .addLimits(expired)
            .addLimits(disabled)
            .build()
        val peak = peakAccountUsagePercent(account, nowMs)
        assertNotNull(peak)
        assertEquals(72.5, peak!!, 0.001)

        val unavailable = account.toBuilder().setStatus("unavailable").build()
        assertNull(peakAccountUsagePercent(unavailable, nowMs))
    }

    @Test
    fun routineTriggerSummaryAndGoalStatus() {
        val cron = Routine.newBuilder().setTrigger("cron").setSchedule("0 9 * * *").build()
        assertEquals("0 9 * * *", routineTriggerSummary(cron, "Cron", "PR opened", "CI failed"))

        val cronBlank = Routine.newBuilder().setTrigger("cron").build()
        assertEquals("Cron", routineTriggerSummary(cronBlank, "Cron", "PR opened", "CI failed"))

        val pr = Routine.newBuilder().setTrigger("forge_pr_opened").build()
        assertEquals("PR opened", routineTriggerSummary(pr, "Cron", "PR opened", "CI failed"))

        val ci = Routine.newBuilder().setTrigger("forge_ci_failed").build()
        assertEquals("CI failed", routineTriggerSummary(ci, "Cron", "PR opened", "CI failed"))

        val activeGoal = GoalStatus.newBuilder().setStatus(GOAL_STATUS_ACTIVE).setText("Ship v1").build()
        assertTrue(activeGoal.isActiveGoal())
        assertFalse(GoalStatus.newBuilder().setStatus("cleared").setText("Ship v1").build().isActiveGoal())
        assertFalse(GoalStatus.newBuilder().setStatus(GOAL_STATUS_ACTIVE).setText("   ").build().isActiveGoal())
        assertFalse((null as GoalStatus?).isActiveGoal())
    }

    @Test
    fun rewindCapabilitiesAndForkTipParity() {
        val msgWithId = ChatMessage.newBuilder().setRole("user").setId("u-1").setText("hello").build()
        val msgNoId = ChatMessage.newBuilder().setRole("user").setText("hello").build()

        // Rev 77 agy (CAP_CHAT only) -> no conversation rewind (code-only dialog remains available).
        val agy = SessionInfo.newBuilder()
            .setId("s-agy")
            .setAgent("agy")
            .setState("running")
            .setConversationId("conv-agy")
            .setCaps(CAP_CHAT)
            .build()
        assertFalse(agy.canRewindConversation(msgWithId, 0, fullHistory = true, supportsProviderParity = true))
        assertFalse(agy.canForkConversationTip(supportsProviderParity = true))

        // Rev 77 ACP session with CAP_REWIND_FRESH | CAP_FORK_TIP -> turn 0 fresh only + session-level fork tip.
        val acp = SessionInfo.newBuilder()
            .setId("s-acp")
            .setAgent("omp")
            .setHeadless(true)
            .setState("running")
            .setConversationId("conv-acp")
            .setCaps(CAP_CHAT or CAP_REWIND_FRESH or CAP_FORK_TIP)
            .build()
        assertTrue(acp.canRewindConversation(msgNoId, 0, fullHistory = true, supportsProviderParity = true))
        assertFalse(acp.canRewindConversation(msgNoId, 1, fullHistory = true, supportsProviderParity = true))
        assertFalse(acp.canRewindConversation(msgNoId, 0, fullHistory = false, supportsProviderParity = true))
        assertTrue(acp.canForkConversationTip(supportsProviderParity = true))
        assertFalse(acp.canForkConversationTip(supportsProviderParity = false))

        // Rev 77 Claude with CAP_REWIND | CAP_REWIND_BY_MESSAGE_ID | CAP_REWIND_FRESH.
        val claude = SessionInfo.newBuilder()
            .setId("s-c")
            .setAgent("claude")
            .setState("running")
            .setConversationId("conv-c")
            .setCaps(CAP_CHAT or CAP_REWIND or CAP_REWIND_BY_MESSAGE_ID or CAP_REWIND_FRESH)
            .build()
        assertTrue(claude.canRewindConversation(msgWithId, 3, fullHistory = false, supportsProviderParity = true))
        assertFalse(claude.canRewindConversation(msgNoId, 3, fullHistory = false, supportsProviderParity = true))
        assertTrue(claude.canRewindConversation(msgNoId, 3, fullHistory = true, supportsProviderParity = true))
    }

    @Test
    fun computeUserTurnIndicesIgnoresArchivedPreHandoffMessages() {
        val archivedUser = ChatMessage.newBuilder().setRole("user").setText("old turn").build()
        val archivedAsst = ChatMessage.newBuilder().setRole("assistant").setText("old reply").build()
        val divider = ChatMessage.newBuilder().setRole("handoff").setText("switched agent").build()
        val postUser0 = ChatMessage.newBuilder().setRole("user").setText("new turn 0").build()
        val postUser1 = ChatMessage.newBuilder().setRole("user").setText("new turn 1").build()
        val msgs = listOf(archivedUser, archivedAsst, divider, postUser0, postUser1)

        val indices = computeUserTurnIndices(msgs)
        assertEquals(-1, indices[archivedUser])
        assertEquals(-1, indices[archivedAsst])
        assertEquals(-1, indices[divider])
        assertEquals(0, indices[postUser0])
        assertEquals(1, indices[postUser1])
    }

    @Test
    fun nodeSupportsRevisionChecksLocalDaemonAndPeerRevisions() {
        val selfOld = Node.newBuilder().setId("self").setRevision(76).build()
        val selfNew = Node.newBuilder().setId("self").setRevision(77).build()
        val peerOld = Node.newBuilder().setId("peer-old").setRevision(76).build()
        val peerNew = Node.newBuilder().setId("peer-new").setRevision(77).build()
        val peers = listOf(peerOld, peerNew)

        assertFalse(nodeSupportsRevision(null, peers, "peer-new", Mesh.REVISION_PROVIDER_PARITY))
        assertFalse(nodeSupportsRevision(selfOld, peers, "self", Mesh.REVISION_PROVIDER_PARITY))
        assertFalse(nodeSupportsRevision(selfOld, peers, "peer-new", Mesh.REVISION_PROVIDER_PARITY))
        assertTrue(nodeSupportsRevision(selfNew, peers, "self", Mesh.REVISION_PROVIDER_PARITY))
        assertFalse(nodeSupportsRevision(selfNew, peers, "peer-old", Mesh.REVISION_PROVIDER_PARITY))
        assertTrue(nodeSupportsRevision(selfNew, peers, "peer-new", Mesh.REVISION_PROVIDER_PARITY))
    }

    @Test
    fun goalBudgetLimitedDisablesPause() {
        assertTrue(GoalStatus.newBuilder().setProviderStatus("budgetLimited").build().isBudgetLimited())
        assertTrue(GoalStatus.newBuilder().setProviderStatus("budget-limited").build().isBudgetLimited())
        assertFalse(GoalStatus.newBuilder().setProviderStatus("active").build().isBudgetLimited())
        assertFalse(GoalStatus.newBuilder().setProviderStatus("paused").build().isBudgetLimited())
    }

    @Test
    fun partialHistoryRewindTurnIndexRespectsProviderParityRevision() {
        val msgWithId = ChatMessage.newBuilder().setRole("user").setId("u-42").setText("retry me").build()
        val msgNoId = ChatMessage.newBuilder().setRole("user").setText("retry me").build()

        val partialWithId = RewindTarget(msgWithId, userTurnIndex = 3, fullHistory = false)
        assertEquals(-1, rewindConversationTurnIndex(partialWithId, supportsProviderParity = true))
        assertEquals(3, rewindConversationTurnIndex(partialWithId, supportsProviderParity = false))

        val fullWithId = RewindTarget(msgWithId, userTurnIndex = 3, fullHistory = true)
        assertEquals(3, rewindConversationTurnIndex(fullWithId, supportsProviderParity = true))
        assertEquals(3, rewindConversationTurnIndex(fullWithId, supportsProviderParity = false))

        val partialNoId = RewindTarget(msgNoId, userTurnIndex = 3, fullHistory = false)
        assertEquals(3, rewindConversationTurnIndex(partialNoId, supportsProviderParity = true))
        assertEquals(3, rewindConversationTurnIndex(partialNoId, supportsProviderParity = false))
    }

    @Test
    fun goalActionsGateOnCanEditCanClearAndCapGoal() {
        // Active goal with canEdit=false, canClear=false (e.g. OMP RPC or read-only agy goal).
        val readOnlyGoal = GoalStatus.newBuilder()
            .setStatus(GOAL_STATUS_ACTIVE)
            .setText("Finish migration")
            .setCanEdit(false)
            .setCanClear(false)
            .build()
        val withReadOnlyGoal = SessionInfo.newBuilder()
            .setState("running")
            .setCaps(CAP_CHAT or CAP_GOAL)
            .setGoal(readOnlyGoal)
            .build()
        assertFalse(withReadOnlyGoal.canEditGoal(supportsGoal = true))
        assertFalse(withReadOnlyGoal.canClearGoal(supportsGoal = true))
        assertFalse(withReadOnlyGoal.canSetGoal(supportsGoal = true, supportsCapGoal = true))

        // Active goal with canEdit=true, canClear=false.
        val editOnly = withReadOnlyGoal.toBuilder()
            .setGoal(readOnlyGoal.toBuilder().setCanEdit(true).setCanClear(false))
            .build()
        assertTrue(editOnly.canEditGoal(supportsGoal = true))
        assertFalse(editOnly.canClearGoal(supportsGoal = true))

        // Active goal with canEdit=false, canClear=true.
        val clearOnly = withReadOnlyGoal.toBuilder()
            .setGoal(readOnlyGoal.toBuilder().setCanEdit(false).setCanClear(true))
            .build()
        assertFalse(clearOnly.canEditGoal(supportsGoal = true))
        assertTrue(clearOnly.canClearGoal(supportsGoal = true))

        // Active goal with both true requires running state and supportsGoal.
        val editable = withReadOnlyGoal.toBuilder()
            .setGoal(readOnlyGoal.toBuilder().setCanEdit(true).setCanClear(true))
            .build()
        assertTrue(editable.canEditGoal(supportsGoal = true))
        assertTrue(editable.canClearGoal(supportsGoal = true))
        assertFalse(editable.canEditGoal(supportsGoal = false))
        assertFalse(editable.toBuilder().setState("exited").build().canEditGoal(supportsGoal = true))

        // No active goal: >= 78 (supportsCapGoal=true) gates "Set goal" strictly on CAP_GOAL.
        val noGoalWithCap = SessionInfo.newBuilder()
            .setState("running")
            .setCaps(CAP_CHAT or CAP_GOAL)
            .build()
        val noGoalWithoutCap = SessionInfo.newBuilder()
            .setState("running")
            .setCaps(CAP_CHAT)
            .build()
        assertTrue(noGoalWithCap.canSetGoal(supportsGoal = true, supportsCapGoal = true))
        assertFalse(noGoalWithoutCap.canSetGoal(supportsGoal = true, supportsCapGoal = true))
        assertFalse(noGoalWithCap.toBuilder().setState("exited").build().canSetGoal(supportsGoal = true, supportsCapGoal = true))

        // Legacy (< 78) daemon retains fallback when supportsGoal=true.
        assertTrue(noGoalWithoutCap.canSetGoal(supportsGoal = true, supportsCapGoal = false))
        assertFalse(noGoalWithoutCap.canSetGoal(supportsGoal = false, supportsCapGoal = false))
    }
}
