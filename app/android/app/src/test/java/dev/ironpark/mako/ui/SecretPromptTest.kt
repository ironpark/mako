package dev.ironpark.mako.ui

import androidx.compose.ui.text.input.TextFieldValue
import dev.ironpark.mako.ApprovalReceiver
import dev.ironpark.mako.MeshService
import dev.ironpark.mako.net.MakoException
import dev.ironpark.mako.net.SecretSeal
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.SessionInfo
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotSame
import org.junit.Assert.assertSame
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test

class SecretPromptTest {
    private fun session(id: String, approval: Approval?) = SessionInfo.newBuilder().setNodeId("n1").setId(id).setState("running")
        .apply { if (approval != null) setApproval(approval) }.build()

    private fun secret(id: String, input: String = "") =
        Approval.newBuilder().setId(id).setKind(KIND_SECRET).setTool("request_secret").setDetail("GitHub token").setInput(input).build()

    /** Approval.input as internal/daemon/agent_secrets.go writes it: indented, every field present. */
    private val input = """
        {
          "name": "GitHub token",
          "prompt": "To push the branch\nwith gh",
          "env": "GH_TOKEN",
          "node_name": "Ultra",
          "session_name": "fix the build",
          "agent": "claude",
          "project": "/Users/me/src/mako",
          "sandboxed": true,
          "ttl_seconds": 300,
          "single_use": false
        }
    """.trimIndent()

    @Test fun readsTheRequestTheDaemonVouchesFor() {
        assertEquals(
            SecretRequest(
                name = "GitHub token", prompt = "To push the branch\nwith gh", env = "GH_TOKEN",
                nodeName = "Ultra", sessionName = "fix the build", agent = "claude", project = "/Users/me/src/mako",
                sandboxed = true, ttlSeconds = 300, singleUse = false,
            ),
            secretRequest(secret("a1", input)),
        )
    }

    @Test fun anInputThatDoesNotReadKeepsTheDetailAsItsName() {
        for (bad in listOf("", "not json", "[1]", "{\"name\": 3}")) {
            val r = secretRequest(secret("a1", bad))
            assertEquals("GitHub token", r.name)
            assertEquals("", r.nodeName)
            assertEquals(0, r.ttlSeconds)
            assertFalse(r.sandboxed)
        }
    }

    @Test fun draftsAreKeptByApprovalTillItIsGone() {
        val drafts = SecretDrafts()
        val s1 = session("s1", secret("a1"))
        val d = drafts.of(s1)
        d.text = TextFieldValue("hunter2")
        assertSame(d, drafts.of(s1))
        // Another approval of the same session is another draft.
        assertNotSame(d, drafts.of(session("s1", secret("a2"))))
        assertEquals(2, drafts.size)

        // Still asked for: kept. Answered or withdrawn: dropped, and cleared.
        drafts.retain(listOf(s1))
        assertEquals(1, drafts.size)
        assertEquals("hunter2", drafts.of(s1).text.text)
        drafts.retain(listOf(session("s1", null), session("s2", Approval.newBuilder().setId("a1").setKind("shell").build())))
        assertEquals(0, drafts.size)
        assertEquals("", d.text.text)
    }

    @Test fun aCardLeavingKeepsNoDraft() {
        val drafts = SecretDrafts()
        drafts.of(session("s1", secret("a1")), keep = false).text = TextFieldValue("x")
        assertEquals(0, drafts.size)
        val kept = drafts.of(session("s1", secret("a1")))
        assertSame(kept, drafts.of(session("s1", secret("a1")), keep = false))
    }

    @Test fun aDraftSentIsDroppedAndCleared() {
        val drafts = SecretDrafts()
        val d = drafts.of(SecretDrafts.key("n1", "s1", "a1"))
        d.text = TextFieldValue("hunter2")
        drafts.drop(SecretDrafts.key("n1", "s1", "a1"))
        assertEquals(0, drafts.size)
        assertEquals("", d.text.text)
    }

    @Test fun sendsTheSecretAndClearsItsBytes() = runBlocking {
        val d = SecretDraft().apply { text = TextFieldValue("hunter2 비밀") }
        var sent: ByteArray? = null
        var copy = ""
        var sendingWhileSent = false
        assertTrue(sendSecret(d, "too long") { b -> sent = b; copy = String(b, Charsets.UTF_8); sendingWhileSent = d.sending })
        assertEquals("hunter2 비밀", copy)
        assertTrue(sendingWhileSent)
        assertTrue(sent!!.all { it == 0.toByte() })
        assertFalse(d.sending)
        assertEquals("", d.error)
    }

    @Test fun aRefusalKeepsWhatWasTypedAndSaysWhy() = runBlocking {
        val d = SecretDraft().apply { text = TextFieldValue("hunter2") }
        assertFalse(sendSecret(d, "too long") { throw MakoException("the secret does not open") })
        assertEquals("hunter2", d.text.text)
        assertEquals("the secret does not open", d.error)
        assertFalse(d.sending)
        // Typing again, or another try that is taken, clears it.
        assertTrue(sendSecret(d, "too long") { })
        assertEquals("", d.error)
    }

    @Test fun aSecretTooLongIsNotSent() = runBlocking {
        val d = SecretDraft().apply { text = TextFieldValue("x".repeat(SecretSeal.MAX_SECRET + 1)) }
        assertFalse(sendSecret(d, "too long") { error("sent") })
        assertEquals("too long", d.error)
        val fits = SecretDraft().apply { text = TextFieldValue("é".repeat(SecretSeal.MAX_SECRET / 2)) }
        assertTrue(sendSecret(fits, "too long") { })
    }

    @Test fun nothingOrAnAnswerOnItsWayIsNotSentAgain() = runBlocking {
        assertFalse(sendSecret(SecretDraft(), "too long") { error("sent") })
        val d = SecretDraft().apply { text = TextFieldValue("hunter2"); sending = true }
        assertFalse(sendSecret(d, "too long") { error("sent") })
        assertTrue(d.sending)
    }

    @Test fun aCancelledSendIsNotAnError() {
        val d = SecretDraft().apply { text = TextFieldValue("hunter2") }
        assertThrows(CancellationException::class.java) {
            runBlocking { sendSecret(d, "too long") { throw CancellationException("gone") } }
        }
        assertEquals("", d.error)
        assertFalse(d.sending)
    }

    @Test fun personalizedLearningIsTurnedOff() {
        val flag = android.view.inputmethod.EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING
        assertEquals(flag or 6, noPersonalizedLearning(6))
    }

    @Test fun aSecretsNoticeOffersOnlyDeny() {
        assertEquals(listOf("deny"), MeshService.noticeDecisions(session("s1", secret("a1"))))
        assertEquals(listOf("allow", "deny"), MeshService.noticeDecisions(session("s1", Approval.newBuilder().setId("a1").setKind("shell").build())))
        assertEquals(emptyList<String>(), MeshService.noticeDecisions(session("s1", Approval.newBuilder().setId("a1").setKind(KIND_EXIT_PLAN).build())))
        assertEquals(
            emptyList<String>(),
            MeshService.noticeDecisions(session("s1", Approval.newBuilder().setId("a1").addQuestions(Question.newBuilder().setQuestion("?")).build())),
        )
        assertEquals(emptyList<String>(), MeshService.noticeDecisions(session("s1", null)))
    }

    @Test fun aNoticeNeverAllowsASecret() {
        assertFalse(ApprovalReceiver.answersFromNotice("allow", KIND_SECRET, ""))
        assertFalse(ApprovalReceiver.answersFromNotice("allow", "", KIND_SECRET))
        assertFalse(ApprovalReceiver.answersFromNotice("allow", "shell", KIND_SECRET))
        assertTrue(ApprovalReceiver.answersFromNotice("deny", KIND_SECRET, KIND_SECRET))
        assertTrue(ApprovalReceiver.answersFromNotice("allow", "shell", "shell"))
        assertTrue(ApprovalReceiver.answersFromNotice("allow", "", ""))
    }

    @Test fun onlyASecretApprovalWantsASecret() {
        assertTrue(session("s1", secret("a1")).wantsSecret())
        assertFalse(session("s1", Approval.newBuilder().setId("a1").setKind("shell").build()).wantsSecret())
        assertFalse(session("s1", null).wantsSecret())
    }
}
