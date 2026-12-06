package dev.ironpark.mako.ui

import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.SessionInfo
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class BranchSessionTest {

    @Test
    fun canBranchFromTurnGatesOnRevisionAndCapChatAndRejectsDirectSsh() {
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

        val directSsh = SessionInfo.newBuilder()
            .setNodeId("ssh:prod")
            .setAgent("claude")
            .setCaps(CAP_CHAT or CAP_DIRECT_SSH)
            .build()
        assertFalse(directSsh.canBranchFromTurn(userMsg, 0, supportsBranchSession = true))

        val shell = SessionInfo.newBuilder()
            .setNodeId("node-1")
            .setAgent("shell")
            .setCaps(CAP_CHAT)
            .build()
        assertFalse(shell.canBranchFromTurn(userMsg, 0, supportsBranchSession = true))
    }

    @Test
    fun promptSha256MatchesGoNormalization() {
        val expected = promptSha256("hello\nworld")
        assertEquals(expected, promptSha256("  hello\r\nworld  \r\n"))
        assertEquals(64, expected.length)
    }
}
