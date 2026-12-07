package dev.ironpark.mako.ui

import dev.ironpark.mako.buildBranchSessionRequest
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.SessionInfo
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class BranchSessionTest {

    @Test
    fun canBranchFromTurnGatesOnRevisionAndCapChatAndAllowsSshDaemonTunnel() {
        val userMsg = ChatMessage.newBuilder().setRole("user").setText("hello").build()
        val asstMsg = ChatMessage.newBuilder().setRole("assistant").setText("hi").build()

        val agy = SessionInfo.newBuilder()
            .setNodeId("node-1")
            .setAgent("agy")
            .setCaps(CAP_CHAT)
            .build()
        assertTrue(agy.canBranchFromTurn(userMsg, 0, supportsBranchSession = true))
        assertFalse(agy.canBranchFromTurn(userMsg, 0, supportsBranchSession = false))
        assertFalse(agy.canBranchFromTurn(asstMsg, 0, supportsBranchSession = true))

        val noChat = SessionInfo.newBuilder()
            .setNodeId("node-1")
            .setAgent("agy")
            .setCaps(0)
            .build()
        assertFalse(noChat.canBranchFromTurn(userMsg, 0, supportsBranchSession = true))

        // Rev-78 SSH-tunneled makod node (CAP_CHAT without CAP_DIRECT_SSH) MUST be allowed.
        val sshTunnel = SessionInfo.newBuilder()
            .setNodeId("ssh:prod")
            .setAgent("claude")
            .setCaps(CAP_CHAT)
            .build()
        assertTrue(sshTunnel.canBranchFromTurn(userMsg, 0, supportsBranchSession = true))
        assertTrue(sshTunnel.supportsBranching(supportsBranchSession = true))

        // Direct-SSH session (CAP_DIRECT_SSH) MUST be rejected.
        val directSsh = SessionInfo.newBuilder()
            .setNodeId("ssh:prod")
            .setAgent("claude")
            .setCaps(CAP_CHAT or CAP_DIRECT_SSH)
            .build()
        assertFalse(directSsh.canBranchFromTurn(userMsg, 0, supportsBranchSession = true))
        assertFalse(directSsh.supportsBranching(supportsBranchSession = true))

        val shell = SessionInfo.newBuilder()
            .setNodeId("node-1")
            .setAgent("shell")
            .setCaps(CAP_CHAT)
            .build()
        assertFalse(shell.canBranchFromTurn(userMsg, 0, supportsBranchSession = true))
    }

    @Test
    fun promptSha256MatchesGoGoldenVectors() {
        val golden = listOf(
            " \t\r\nhello\r\nworld\r\t \n" to "26c60a61d01db5836ca70fefd44a6a016620413c8ef5f259a6c5612d4f79d3b8",
            "\u0085hello\u0085" to "3496c7c6f42b15b8a519c82c3a5e62189a5d838dc13dd6931bb42ba8800ce888",
            "\u001chello\u001c" to "a79b7c2f4be753e5df9c4743ee679df6d7b709ea9c6584d9c729178bb4e91557",
            "\u00a0hello\u00a0" to "24d2a5d25cdec8a9212623c770a47999e7f36c85e91dd71ddb73682dc170882d",
        )
        for ((input, want) in golden) {
            assertEquals("digest mismatch for $input", want, promptSha256(input))
        }
    }

    @Test
    fun computeTurnSegmentMetaTracksArchivedAndCurrentSegments() {
        val s0u0 = ChatMessage.newBuilder().setRole("user").setId("s0-u0").setText("old 0").build()
        val s0u1 = ChatMessage.newBuilder().setRole("user").setId("s0-u1").setText("old 1").build()
        val h0 = ChatMessage.newBuilder().setRole("handoff")
            .setResult("""{"segment":0,"conversation_id":"conv-0","truncated":false,"turns":2,"tokens":500}""")
            .build()
        val s1u0 = ChatMessage.newBuilder().setRole("user").setId("s1-u0").setText("mid 0").build()
        val h1 = ChatMessage.newBuilder().setRole("handoff")
            .setResult("""{"segment":1,"conversation_id":"conv-1","truncated":true,"turns":1,"tokens":200}""")
            .build()
        val cur0 = ChatMessage.newBuilder().setRole("user").setId("cur-u0").setText("cur 0").build()
        val cur1 = ChatMessage.newBuilder().setRole("user").setId("cur-u1").setText("cur 1").build()

        val msgs = listOf(s0u0, s0u1, h0, s1u0, h1, cur0, cur1)
        val meta = computeTurnSegmentMeta(msgs, fullHistory = true, outerTruncated = false, currentConvId = "conv-cur")

        assertEquals(TurnSegmentMeta(0, "conv-0", 0, true), meta[s0u0])
        assertEquals(TurnSegmentMeta(0, "conv-0", 1, true), meta[s0u1])
        // Segment 1 divider has truncated=true -> non-contiguous.
        assertEquals(TurnSegmentMeta(1, "conv-1", 0, false), meta[s1u0])
        // Current segment has segmentIndex=null.
        assertEquals(TurnSegmentMeta(null, "conv-cur", 0, true), meta[cur0])
        assertEquals(TurnSegmentMeta(null, "conv-cur", 1, true), meta[cur1])

        // When outerTruncated=true, the earliest visible segment is marked non-contiguous.
        val h1Clean = ChatMessage.newBuilder().setRole("handoff")
            .setResult("""{"segment":1,"conversation_id":"conv-1","truncated":false,"turns":1,"tokens":200}""")
            .build()
        val truncMeta = computeTurnSegmentMeta(
            listOf(s0u0, h0, s1u0, h1Clean, cur0),
            fullHistory = true,
            outerTruncated = true,
            currentConvId = "conv-cur",
        )
        assertFalse(truncMeta[s0u0]!!.segmentContiguous)
        assertTrue(truncMeta[s1u0]!!.segmentContiguous)

        // Pagination gap / partial history marks current segment non-contiguous.
        val partialMeta = computeTurnSegmentMeta(
            listOf(cur0, cur1),
            fullHistory = false,
            outerTruncated = false,
            currentConvId = "conv-cur",
        )
        assertFalse(partialMeta[cur0]!!.segmentContiguous)
        assertFalse(partialMeta[cur1]!!.segmentContiguous)

        // Legacy divider without "segment" omits archived turns from branch metadata.
        val legacyDiv = ChatMessage.newBuilder().setRole("handoff").setResult("""{"turns":1,"tokens":100}""").build()
        val legacyMeta = computeTurnSegmentMeta(
            listOf(s0u0, legacyDiv, cur0),
            fullHistory = true,
            outerTruncated = false,
            currentConvId = "conv-cur",
        )
        assertNull(legacyMeta[s0u0])
        assertNotNull(legacyMeta[cur0])
    }

    @Test
    fun buildBranchSessionRequestUsesProto3OptionalPresence() {
        val archivedContig = buildBranchSessionRequest(
            nodeId = "ssh:prod",
            sourceSessionId = "s1",
            messageId = "m0",
            promptSha256 = "abc",
            segmentIndex = 0,
            segmentUserTurn = 2,
            expectedConversationId = "conv-0",
            targetAgent = "codex",
            targetProfile = "fast",
        )
        assertTrue(archivedContig.hasSegmentIndex())
        assertEquals(0, archivedContig.segmentIndex)
        assertTrue(archivedContig.hasSegmentUserTurn())
        assertEquals(2, archivedContig.segmentUserTurn)
        assertEquals("conv-0", archivedContig.expectedConversationId)

        val archivedNonContig = buildBranchSessionRequest(
            nodeId = "node-1",
            sourceSessionId = "s1",
            messageId = "m1",
            promptSha256 = "def",
            segmentIndex = 1,
            segmentUserTurn = null,
            expectedConversationId = "conv-1",
        )
        assertTrue(archivedNonContig.hasSegmentIndex())
        assertEquals(1, archivedNonContig.segmentIndex)
        assertFalse(archivedNonContig.hasSegmentUserTurn())

        val currentContig = buildBranchSessionRequest(
            nodeId = "node-1",
            sourceSessionId = "s1",
            messageId = "m2",
            promptSha256 = "ghi",
            segmentIndex = null,
            segmentUserTurn = 0,
            expectedConversationId = "conv-cur",
        )
        assertFalse(currentContig.hasSegmentIndex())
        assertTrue(currentContig.hasSegmentUserTurn())
        assertEquals(0, currentContig.segmentUserTurn)

        val currentPartial = buildBranchSessionRequest(
            nodeId = "node-1",
            sourceSessionId = "s1",
            messageId = "m3",
            promptSha256 = "jkl",
            segmentIndex = null,
            segmentUserTurn = null,
            expectedConversationId = "conv-cur",
        )
        assertFalse(currentPartial.hasSegmentIndex())
        assertFalse(currentPartial.hasSegmentUserTurn())
    }

    @Test
    fun shouldSyncLocalDraftToHostWaitsForInitialHostSnapshot() {
        // Before receiving the initial host snapshot, NEVER push an empty local draft
        // (would wipe daemon-seeded branch prompt after debounce).
        assertFalse(
            shouldSyncLocalDraftToHost(
                canSessionHost = true,
                sessionRunning = true,
                sendingPrompt = false,
                hasHostSnapshot = false,
                draft = "",
                hostDraftText = "",
                lastAdoptedHostDraft = null,
                pinnedInFlight = false,
                localDraftDirty = false,
            ),
        )
        assertFalse(
            shouldSyncLocalDraftToHost(
                canSessionHost = true,
                sessionRunning = true,
                sendingPrompt = false,
                hasHostSnapshot = false,
                draft = "local edit",
                hostDraftText = "",
                lastAdoptedHostDraft = null,
                pinnedInFlight = false,
                localDraftDirty = true,
            ),
        )

        // Once snapshot arrives and matches adopted seeded draft, do not echo back.
        assertFalse(
            shouldSyncLocalDraftToHost(
                canSessionHost = true,
                sessionRunning = true,
                sendingPrompt = false,
                hasHostSnapshot = true,
                draft = "seeded prompt",
                hostDraftText = "seeded prompt",
                lastAdoptedHostDraft = "seeded prompt",
                pinnedInFlight = false,
                localDraftDirty = false,
            ),
        )

        // User edits the adopted draft -> sync to host.
        assertTrue(
            shouldSyncLocalDraftToHost(
                canSessionHost = true,
                sessionRunning = true,
                sendingPrompt = false,
                hasHostSnapshot = true,
                draft = "seeded prompt edited",
                hostDraftText = "seeded prompt",
                lastAdoptedHostDraft = null,
                pinnedInFlight = false,
                localDraftDirty = true,
            ),
        )

        // User explicitly clears the draft -> sync empty string to host.
        assertTrue(
            shouldSyncLocalDraftToHost(
                canSessionHost = true,
                sessionRunning = true,
                sendingPrompt = false,
                hasHostSnapshot = true,
                draft = "",
                hostDraftText = "seeded prompt",
                lastAdoptedHostDraft = null,
                pinnedInFlight = false,
                localDraftDirty = true,
            ),
        )
    }
}
