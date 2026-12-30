package dev.ironpark.mako.ui

import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.DiffLine as WireLine
import kotlin.random.Random
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class CodeInkTest {
    /** The pieces of a text's lines, as the ink and the words it is on. */
    private fun ink(lang: String, code: String): List<Pair<Ink, String>> {
        val inker = Inker(langOf(lang)!!)
        return code.split('\n').flatMap { l -> inker.line(l).map { it.ink to l.substring(it.start, it.end) } }
    }

    @Test
    fun readsTheLanguageOfAFileOrAFence() {
        assertNotNull(langOf("src/main/App.kt"))
        assertEquals(langOf("kotlin"), langOf("a/b/build.gradle.kts"))
        assertEquals(langOf("sh"), langOf("deploy/Dockerfile.dev"))
        assertEquals(langOf("make"), langOf("Makefile"))
        assertNull(langOf("notes.txt"))
        assertNull(langOf(""))
        assertNull(langOf("text"))
    }

    @Test
    fun tellsWordsStringsNumbersAndCallsApart() {
        assertEquals(
            listOf(Ink.Key to "val", Ink.Name to "read", Ink.Text to "\"a \\\" // b\"", Ink.Number to "0x1F", Ink.Note to "// why"),
            ink("kt", "val x = read(\"a \\\" // b\", 0x1F) // why"),
        )
        // A name that is a keyword elsewhere is not one after a dot, nor inside a word.
        assertEquals(emptyList<Pair<Ink, String>>(), ink("kt", "x.val = interval"))
        assertEquals(listOf(Ink.Key to "SELECT", Ink.Key to "from", Ink.Text to "'it'"), ink("sql", "SELECT a from b, 'it'"))
    }

    @Test
    fun keepsWhatIsNoCommentOrString() {
        assertEquals(emptyList<Pair<Ink, String>>(), ink("js", "http://a.b/c"))
        assertEquals(listOf(Ink.Note to "# c"), ink("sh", "\$# a#b # c"))
        // An apostrophe that nothing closes starts no string.
        assertEquals(listOf(Ink.Key to "let"), ink("rs", "let a: &'a T"))
    }

    @Test
    fun carriesWhatALineLeavesOpen() {
        assertEquals(listOf(Ink.Note to "/* a", Ink.Note to "b if", Ink.Note to "c */", Ink.Key to "if"), ink("go", "/* a\nb if\nc */ if"))
        assertEquals(listOf(Ink.Text to "\"\"\"a", Ink.Text to "b\"\"\""), ink("py", "\"\"\"a\nb\"\"\""))
    }

    @Test
    fun tellsKeysFromValues() {
        assertEquals(listOf(Ink.Name to "\"a\"", Ink.Text to "\"b\"", Ink.Key to "true"), ink("json", "\"a\" : \"b\", true"))
        assertEquals(listOf(Ink.Name to "run-on", Ink.Text to "\"x\""), ink("yml", "  - run-on: \"x\""))
        assertEquals(listOf(Ink.Key to "a", Ink.Name to "href", Ink.Text to "\"b\"", Ink.Key to "a"), ink("html", "<a href=\"b\">for if</a>"))
    }

    @Test
    fun readsEachSideOfADiffForItself() {
        val lines = listOf(' ' to "a", '-' to "/* open", '+' to "if (b)", '-' to "still if", '@' to "", '-' to "if")
        val got = inkDiff(langOf("c")!!, lines.size, { lines[it].first }, { lines[it].second })
        assertEquals(listOf(Ink.Note), got[1].map { it.ink })
        assertEquals(listOf(Ink.Key), got[2].map { it.ink })
        assertEquals(listOf(Ink.Note), got[3].map { it.ink })
        assertEquals(listOf(Ink.Key), got[5].map { it.ink })
    }

    /** Whatever a file holds, its pieces lie on the line, in order, and apart: what draws them relies on that. */
    @Test
    fun fuzzPiecesLieOnTheLine() {
        val bits = listOf(
            "\"", "'", "`", "\"\"\"", "'''", "''", "\\", "/*", "*/", "//", "#", "--", "<!--", "-->", "<", ">", "</", "/>", "<?", ":", "@", "$", "\${", "(", ")", "{", "}",
            " ", "\t", "if", "select", "val", "x_1", "0x", "1.", ".5", "9e9", "한글", "é", "\uD83D\uDE00", "\uD83D", "\u0000", "=", "-", ".", "\n",
        )
        val names = listOf("kt", "js", "go", "rs", "c", "cs", "swift", "py", "rb", "sh", "sql", "yml", "toml", "json", "css", "html", "lua", "nix", "make", "proto", "php")
        val random = Random(20260731)
        repeat(20_000) {
            val name = names.random(random)
            val inker = Inker(langOf(name)!!)
            val code = buildString { repeat(random.nextInt(30)) { append(bits.random(random)) } }
            for (line in code.split('\n')) {
                var last = 0
                for (p in inker.line(line)) {
                    assertTrue("$name: $code", p.start >= last && p.end > p.start && p.end <= line.length)
                    last = p.end
                }
            }
        }
    }

    @Test
    fun showsADiffsLinesByTheirPlaces() {
        fun line(op: String, text: String, old: Long, new: Long) = WireLine.newBuilder().setOp(op).setText(text).setOld(old).setNew(new).build()
        val diff = Diff.newBuilder().addAllLines(
            listOf(line("@", "@@ -3 +3 @@", 0, 0), line(" ", "a", 3, 3), line("-", "b", 4, 0), line("+", "c", 0, 4), line("@", "@@ -9 +9 @@", 0, 0), line(" ", "d", 9, 9)),
        ).build()
        assertEquals(
            listOf(DiffLine(' ', "a", 3), DiffLine('-', "b", 4), DiffLine('+', "c", 4), DiffLine('@', "⋯"), DiffLine(' ', "d", 9)),
            diff.shown(),
        )
        assertEquals(
            listOf(DiffLine(' ', "a", 3), DiffLine('-', "b", 4), DiffLine('+', "c", 4), DiffLine('+', "d", 5)),
            patchLines("--- a/x\n+++ b/x\n@@ -3,2 +3,3 @@ f()\n a\n-b\n+c\n+d"),
        )
    }
}
