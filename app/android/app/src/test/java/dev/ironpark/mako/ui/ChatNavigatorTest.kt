package dev.ironpark.mako.ui

import dev.ironpark.mako.v2.ChatMessage
import org.junit.Assert.*
import org.junit.Test

class ChatNavigatorTest {
    private fun message(role: String, text: String) = ChatMessage.newBuilder().setRole(role).setText(text).build()

    @Test fun promptIndexKeepsRepeatedQuestionsAndTheirLastRepliesSeparate() {
        val question = message("user", "다시 실행")
        val turns = chatTurns(listOf(
            question, message("assistant", "진행 중"), message("tool", "test"),
            message("assistant", "완료"), question, message("tool", "test"),
        ))
        val hits = chatHits(turns, " ")
        assertEquals(listOf("", "완료"), hits.map { it.reply })
        assertEquals(listOf(turns[4].key, turns[0].key), hits.map { it.key })
        assertEquals(2, hits.map { it.key }.distinct().size)
    }

    @Test fun searchFindsOutputInsideFoldedRunWithOriginalSpelling() {
        val output = "x".repeat(600) + "\nBuild FAILED\n로그"
        val calls = (1..4).map { message("tool", "run $it").toBuilder().setId("id$it")
            .setResult(if (it == 3) output else "ok").build() }
        val turns = chatTurns(calls + message("assistant", "확인") + message("tool", "retry"))
        assertTrue(turns.first().folded)
        val hit = chatHits(turns, " failed ").single()
        assertEquals(2, hit.index)
        assertEquals(turns.first().key, hit.key)
        assertEquals("FAILED", hit.preview.substring(hit.match))
        assertTrue(hit.preview.length < 100)
        assertEquals(turns[1].key, chatHits(turns, "확인").single().key)
    }

    @Test fun quotingDoesNotOverwriteDraftOrTurnQuotedSlashIntoACommand() {
        val quote = quoteReply("/reset\r\n\r\n다시 시도")
        assertEquals("> /reset\n> \n> 다시 시도\n\n", quote)
        assertEquals("기존 초안  \n\n$quote", appendToDraft("기존 초안  ", quote))
        assertEquals("다시 실행", appendToDraft("", "다시 실행"))
        assertEquals("a\n\nb", appendToDraft("a\n", "b"))
    }

    @Test fun promptUrlsPreserveBalancedParenthesesAndExcludePunctuation() {
        val text = "참고 (https://example.com/a(b)). file:///tmp/report.pdf, http://localhost:8080/x?q=1!"
        assertEquals(listOf("https://example.com/a(b)", "file:///tmp/report.pdf", "http://localhost:8080/x?q=1"),
            promptLinks(text).map { text.substring(it) })
    }
}
