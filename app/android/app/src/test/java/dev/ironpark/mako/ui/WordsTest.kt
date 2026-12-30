package dev.ironpark.mako.ui

import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.SessionInfo
import kotlin.random.Random
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

/** What the app reads out of what agents send, to say it in fewer words. */
class WordsTest {
    private fun said(role: String, text: String, tool: String = "", detail: String = "") =
        ChatMessage.newBuilder().setRole(role).setText(text).setTool(tool).setDetail(detail).build()

    @Test
    fun anEditIsReadByEitherNamesOfItsArguments() {
        val daemon = toolEdit("edit", JSONObject().put("path", "a.go").put("old", "x\ny").put("new", "x\nz").toString())!!
        val agent = toolEdit("edit", JSONObject().put("file_path", "a.go").put("old_string", "x\ny").put("new_string", "x\nz").toString())!!
        assertEquals(daemon, agent)
        assertEquals("a.go", daemon.path)
        assertEquals(1L to 1L, daemon.added to daemon.removed)
        assertEquals(2L to 0L, toolEdit("write", """{"file_path":"n.txt","content":"one\ntwo"}""")!!.let { it.added to it.removed })
    }

    @Test
    fun aPatchIsReadAsItIsWritten() {
        val unified = toolEdit("edit", "--- a/ui/A.kt\n+++ b/ui/A.kt\n@@ -1,2 +1,1 @@\n-one\n-two\n+three")!!
        assertEquals("ui/A.kt", unified.path)
        assertEquals(1L to 2L, unified.added to unified.removed)
        assertEquals("b.go", toolEdit("patch", "*** Begin Patch\n*** Update File: b.go\n@@\n-a\n+b\n*** End Patch")!!.path)
    }

    @Test
    fun aPatchThatDeletesIsNamedByWhatItDeletes() {
        assertEquals("old.go", toolEdit("edit", "--- a/old.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-x")!!.path)
    }

    @Test
    fun whatIsNoEditIsNone() {
        assertNull(toolEdit("shell", """{"path":"a","new":"b"}"""))
        assertNull(toolEdit("edit", ""))
        assertNull(toolEdit("edit", "{}"))
        assertNull(toolEdit("edit", "null"))
    }

    @Test
    fun argumentsCutShortAreNoError() {
        val whole = listOf(
            JSONObject().put("file_path", "a/b.kt").put("old_string", "fun a() {\n}").put("new_string", "").toString(),
            """{"path":"a","edits":[{"old":"1","new":"2"},{"old":"3","new":"4"}]}""",
            "*** Begin Patch\n*** Add File: x\n+hi\n*** End Patch", "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b",
        )
        for (args in whole) for (n in 0..args.length) toolEdit("edit", args.take(n))
        val random = Random(11)
        repeat(20_000) {
            val args = StringBuilder(whole.random(random))
            repeat(random.nextInt(1, 5)) { args[random.nextInt(args.length)] = "{}[]\",:\n+-* a1".random(random) }
            toolEdit("edit", args.toString())
        }
    }

    @Test
    fun aReplysFirstSentenceHeadsIt() {
        assertEquals("Shipped v1.2.3" to "Two changes break.", headline("Shipped v1.2.3. Two changes break."))
        assertEquals("Done" to "- one\n- two", headline("## Done\n\n- one\n- two"))
        assertEquals("Fixed the parser" to "", headline("**Fixed** the `parser`."))
        assertEquals("v0.38 is out" to "", headline("v0.38 is out"))
        assertEquals("" to "**Done. Now** what?", headline("**Done. Now** what?"))
        for (reply in listOf("- one\n- two", "```\ncode\n```", "1. first", "| a | b |", "[link](https://example.com) is up.", "x".repeat(400)))
            assertEquals("" to reply, headline(reply))
        assertEquals("" to "", headline("  \n "))
    }

    @Test
    fun aHeadlineLosesNoWord() {
        val random = Random(3)
        val pieces = listOf("Done", ".", " ", "\n", "#", "# ", "v1.2", "!", "가나다", "。", "*", "[", "\n\n", "1")
        repeat(50_000) {
            val reply = List(random.nextInt(12)) { pieces.random(random) }.joinToString("")
            val (head, rest) = headline(reply)
            fun String.words() = filter { it.isLetterOrDigit() }
            assertEquals(reply, reply.words(), (head + rest).words())
        }
    }

    @Test
    fun aPlansStepsAreThoseItNumbers() {
        assertEquals(listOf("Cache by hash", "Mark dirty"), planSteps("# Plan\n\n1. **Cache** by `hash`\n   - why\n2) Mark dirty\n"))
        assertEquals(emptyList<String>(), planSteps("Do it all at once."))
    }

    @Test
    fun aRowSaysTheCallWhileItWorksAndTheReplyAfter() {
        val chat = listOf(said("assistant", "See [the **docs**](https://example.com).\n\nNext"), said("tool", "go test", "Bash", "go test"), said("thinking", "hm"))
        assertEquals("Bash", lastWords(chat, working = true).tool)
        assertEquals(Preview("See the docs. Next"), lastWords(chat, working = false))
        assertEquals(Preview(""), lastWords(emptyList(), working = true))
    }

    @Test
    fun aPlaceOutsideAnyProjectIsItsComputer() {
        assertEquals("forge", placeOf(null, SessionInfo.getDefaultInstance(), "forge"))
    }
}
