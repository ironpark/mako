package dev.ironpark.mako.ui

import dev.ironpark.mako.v2.Approval
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class ApprovalViewsTest {
    @Test
    fun editKeepsTheLinesBothShare() {
        val got = editLines("a\nb\nc\nd", "a\nB\nc\nd")
        assertEquals(
            listOf(DiffLine(' ', "a"), DiffLine('-', "b"), DiffLine('+', "B"), DiffLine(' ', "c"), DiffLine(' ', "d")),
            got,
        )
    }

    @Test
    fun aNewFileIsAllPutIn() {
        assertEquals(listOf(DiffLine('+', "x"), DiffLine('+', "y")), editLines("", "x\ny"))
    }

    @Test
    fun anEditOfRepeatedLinesTakesNoLineTwice() {
        // The kept head and tail must not overlap where old is new's prefix.
        assertEquals(listOf(DiffLine(' ', "a"), DiffLine('+', "a")), editLines("a", "a\na"))
    }

    private fun read(patch: String) = patchLines(patch).map { "${it.mark}${it.text}" }

    @Test
    fun aPatchIsItsLinesWithoutItsHeaders() {
        assertEquals(listOf(" kept", "-old", "+new"), read("--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n kept\n-old\n+new\n"))
        assertEquals(listOf("-a", "+b", "@⋯", "-c"), read("*** Begin Patch\n*** Update File: x\n@@\n-a\n+b\n@@\n-c\n*** End Patch"))
        // A line taken out that starts with two dashes is no header.
        assertEquals(listOf("--- a comment", "+++i"), read("--- a/x.sql\n+++ b/x.sql\n@@ -1 +1 @@\n--- a comment\n+++i\n"))
    }

    @Test
    fun whatAPatchDoesToOtherFilesIsSaid() {
        assertEquals(
            listOf("-a", "+b", " y", "+c", " --- a/z", " +++ /dev/null", "-d"),
            read("diff --git a/x b/x\nindex 1..2\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\ndiff --git a/y b/y\n--- a/y\n+++ b/y\n@@ -0,0 +1 @@\n+c\ndiff --git a/z b/z\n--- a/z\n+++ /dev/null\n@@ -1 +0,0 @@\n-d\n"),
        )
        assertEquals(listOf("+a", " *** Delete File: y"), read("*** Begin Patch\n*** Add File: x\n+a\n*** Delete File: y\n*** End Patch"))
        assertEquals(listOf(" diff --git a/x b/y", " rename from x", " rename to y"), read("diff --git a/x b/y\nrename from x\nrename to y"))
    }

    private fun start(input: String) = Approval.newBuilder().setInput(input).build().heldStart()

    @Test
    fun aStartSaysWhatWouldRun() {
        val got = start("""{"folder":"/src/api","node":"server","agent":"claude","model":"opus","effort":null,"name":null,"sandbox":"off","task":"Review"}""")
        assertEquals(HeldStart("/src/api", "server", "claude · opus", "", false, "", "", false, "", "Review"), got)
    }

    @Test
    fun aStartTellsTheBranchOfItsWorktreeFromItsBase() {
        val got = start("""{"folder":"/src/api","agent":"claude","worktree":true,"base":"main","task":"Review"}""")
        assertEquals(HeldStart("/src/api", "", "claude", "", true, "", "main", false, "", "Review"), got)
    }

    @Test
    fun aStartThatDoesNotSayWhatWouldRunIsNotRead() {
        for (input in listOf(
            "", "{", """{"agent":"claude","task":"Review"}""", """{"folder":"","agent":"claude","task":"Review"}""",
            """{"folder":"/src","task":"Review"}""", """{"folder":"/src","agent":null,"task":"Review"}""", """{"folder":"/src","agent":"claude","task":null}""",
        )) assertNull(input, start(input))
    }
}
