package dev.ironpark.mako.ui

import org.intellij.markdown.ast.ASTNode
import org.intellij.markdown.flavours.gfm.GFMFlavourDescriptor
import org.intellij.markdown.parser.CancellationToken
import org.intellij.markdown.parser.MarkdownParser
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotSame
import org.junit.Assert.assertSame
import org.junit.Test
import kotlin.random.Random

class MarkdownDocTest {
    private fun blocks(doc: MarkdownDoc) = checkNotNull(doc.blocks)

    /** A tree as its nodes' types and texts, a line for each. */
    private fun outline(nodes: List<ASTNode>, text: String, math: MathText): String = buildString {
        fun put(n: ASTNode, depth: Int) {
            append("  ".repeat(depth)).append(n.type.name).append(' ')
            append(math.restore(text.substring(n.startOffset, n.endOffset)).replace("\n", "\\n")).append('\n')
            n.children.forEach { put(it, depth + 1) }
        }
        nodes.forEach { put(it, 0) }
    }

    /** The blocks of source together say what the parser makes of it whole. */
    private fun assertReadsAsWhole(source: String) {
        val math = readMath(escapeSingleTildes(source))
        val whole = MarkdownParser(GFMFlavourDescriptor(), false, CancellationToken.NonCancellable).buildMarkdownTreeFromString(math.text as CharSequence)
        val apart = blocks(readMarkdown(source)).joinToString("") { outline(it.read.node.children, it.math.text, it.math) }
        assertEquals("of ${source.replace("\n", "\\n")}", outline(whole.children, math.text, math), apart)
    }

    @Test
    fun aMessageIsReadInTheBlocksAtItsTop() {
        val doc = readMarkdown("# Title\n\nOne \$x\$ and \$y\$.\n\n- a\n\n  b\n- c\n\n```kt\n\nval a = 1\n```\nLast \$z\$")
        assertEquals(
            listOf("# Title\n\n", "One \$x\$ and \$y\$.\n\n", "- a\n\n  b\n- c\n\n", "```kt\n\nval a = 1\n```\n", "Last \$z\$"),
            blocks(doc).map { it.math.restore(it.math.text) },
        )
        // Each block's formulas are its own, so a block is the same wherever it is.
        assertEquals(listOf("x", "y"), blocks(doc)[1].math.formulas.map { it.tex })
        assertEquals(MathText.mark(0), blocks(doc)[4].math.text.removePrefix("Last "))
    }

    @Test
    fun aMessageThatGrowsKeepsTheBlocksItIsPast() {
        val first = readMarkdown("One [a].\n\nTwo \$x\$.\n\nThr")
        val second = readMarkdown("One [a].\n\nTwo \$x\$.\n\nThree \$y\$ now", first)
        assertSame(blocks(first)[0], blocks(second)[0])
        assertSame(blocks(first)[1], blocks(second)[1])
        assertNotSame(blocks(first)[2], blocks(second)[2])
        assertSame(first.links, second.links)

        // A definition reaches the links written before it, and the first of a label counts.
        val third = readMarkdown(second.source + "\n\n[A]: https://example.com/1\n\n[a]: https://example.com/2", second)
        assertSame(blocks(first)[0], blocks(third)[0])
        assertEquals("https://example.com/1", third.links.find("[a]"))
        assertEquals("", second.links.find("[a]"))
    }

    @Test
    fun blocksReadApartAreThoseOfTheWholeMessage() {
        val pieces = listOf(
            "text", "more *text*", "**bold", "`code`", "\$x^2\$", "\$\$", "\\[", "\\]", "a | b", "--- | ---", "1 | 2",
            "- item", "  - nested", "1. one", "10) ten", "  continued", "    indented", "\ttab", "> quote", "> - in quote", ">",
            "```", "```kt", "````", "~~~", "# Title", "### Deep #", "Title\n===", "---", "***", "* * *",
            "[a]: https://example.com", "[a]", "[a](b.md)", "[b]:", "<div>", "</div>", "<!-- note", "-->", "<br>", "~one~", "~~two~~",
            "- [ ] task", "- [x] done", "![i](i.png)", "\\", "가나다", "🙂", "", "", "", " ", "   ",
        )
        val random = Random(7)
        repeat(20_000) {
            assertReadsAsWhole((0..random.nextInt(9)).joinToString(if (random.nextInt(20) == 0) "\r\n" else "\n") { pieces.random(random) })
        }
    }

    @Test
    fun aMessageReadAsItGrowsIsAsReadAtOnce() {
        val random = Random(11)
        val pieces = listOf("text ", "\n", "\n", "\n\n", "- ", "  ", "```", "\$\$", "\$x\$", "| a | b |", "\n|---|---|\n", "# ", "> ", "[a]: b", "[a]", "<div>", "    ")
        repeat(2_000) {
            var doc = readMarkdown("")
            repeat(12) {
                doc = readMarkdown(doc.source + pieces.random(random), doc)
                val fresh = readMarkdown(doc.source)
                assertEquals(blocks(fresh).map { it.math.text to it.math.formulas }, blocks(doc).map { it.math.text to it.math.formulas })
                assertEquals(fresh.links, doc.links)
            }
        }
    }
}
