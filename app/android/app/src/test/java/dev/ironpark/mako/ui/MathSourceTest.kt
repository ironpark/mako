package dev.ironpark.mako.ui

import androidx.compose.ui.text.buildAnnotatedString
import org.intellij.markdown.MarkdownTokenTypes
import org.intellij.markdown.ast.ASTNode
import org.intellij.markdown.ast.getTextInNode
import org.intellij.markdown.flavours.gfm.GFMFlavourDescriptor
import org.intellij.markdown.parser.CancellationToken
import org.intellij.markdown.parser.MarkdownParser
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class MathSourceTest {
    /** The formulas read in src: each as "inline: x" or "display: x". */
    private fun formulas(src: String): List<String> =
        readMath(src).formulas.map { "${if (it.display) "display" else "inline"}: ${it.tex}" }

    /** The text of src for the parser, each mark as {n}. */
    private fun text(src: String): String {
        val math = readMath(src)
        return buildString {
            math.text.codePoints().forEach { c ->
                if (math.formula(c) != null) append("{${c - MathText.MARK}}") else appendCodePoint(c)
            }
        }
    }

    @Test fun mathIsReadWhereItIsWritten() {
        assertEquals(listOf("inline: x^2", "inline: y_1"), formulas("""the root ${'$'}x^2${'$'} and \(y_1\)"""))
        assertEquals(listOf("display: x", "display: y"), formulas("""in a line ${'$'}${'$'}x${'$'}${'$'} and \[y\] too"""))
        assertEquals(listOf("""inline: a\${'$'}b"""), formulas("""a price \${'$'}5 beside ${'$'}a\${'$'}b${'$'}"""))
        assertEquals(listOf("inline: x"), formulas("(\\(x\\)), 값은"))
        assertEquals("the root {0} and {1}", text("""the root ${'$'}x^2${'$'} and \(y_1\)"""))
    }

    @Test fun moneyEscapesAndCodeAreLeftAsTheyAre() {
        for (src in listOf(
            "it costs \$5 and \$10",
            "a \$ b \$ c",
            "escaped \\\$x\\\$ and code `\$x\$`",
            "``a ` \$x\$ ``",
            "an open \$x and \\(y",
            "```\n\$x\$\n\$\$\ny\n\$\$\n```",
            "~~~tex\n\\[\ny\n\\]\n~~~",
            "\\\\(x\\\\)",
        )) {
            assertEquals(src, emptyList<String>(), formulas(src))
            assertEquals(src, readMath(src).text)
        }
    }

    @Test fun aFormulaOnLinesOfItsOwnBecomesAMathBlock() {
        assertEquals("text\n```math\nx = 1\n```\nmore", text("text\n\$\$x = 1\$\$\nmore"))
        assertEquals("```math\nx\n+ y\n- z\n```", text("\$\$\nx\n+ y\n- z\n\$\$"))
        assertEquals("```math\n\\nabla f\n= 0\n```\nafter", text("\\[\n\\nabla f\n= 0\n\\]\nafter"))
        assertEquals("```math\na\nb\n```", text("\$\$ a\nb \$\$"))
        // In a quote and a list, the block keeps their marks and indent.
        assertEquals("> ```math\n> x\n> ```", text("> \$\$\n> x\n> \$\$"))
        assertEquals("- item\n\n  ```math\n  x\n  ```", text("- item\n\n  \$\$\n  x\n  \$\$"))
        // One still being written is no formula yet, and one with text after it is in its line.
        assertEquals("\$\$\nx\n+ y", text("\$\$\nx\n+ y"))
        assertEquals("{0} is it", text("\$\$x\$\$ is it"))
        assertEquals(listOf("display: x"), formulas("\$\$x\$\$ is it"))
    }

    @Test fun aMessageWithNoMathIsItself() {
        for (src in listOf("", "plain text", "a\nb\n", "trailing \\", "\$", "\$\$", "\\[", "\$\$\$\$")) {
            assertEquals(src, readMath(src).text)
        }
        // What already writes where the marks are is left unread.
        val taken = "a ${String(Character.toChars(MathText.MARK + 3))} \$x\$"
        assertEquals(taken, readMath(taken).text)
        assertTrue(readMath(taken).formulas.isEmpty())
    }

    /** The parser's leaves of type under node. */
    private fun ASTNode.leaves(): List<ASTNode> = if (children.isEmpty()) listOf(this) else children.flatMap { it.leaves() }

    // The parser passes a formula's mark through as text, whatever is around
    // it, and the line is written with the formula as it was written where
    // nothing has laid it out.
    @Test fun marksPassThroughTheParserAsText() {
        val src = "The **area \$\\pi r^2\$** of [a \$c\$ircle](https://example.com), (\\(x\\)) and 값\$y\$은:\n\n| a | b |\n| - | - |\n| \$t\$ | u |\n"
        val math = readMath(src)
        assertEquals(5, math.formulas.size)
        val parser = MarkdownParser(GFMFlavourDescriptor(), cancellationToken = CancellationToken.NonCancellable)
        val tree = parser.buildMarkdownTreeFromString(math.text as CharSequence)
        val seen = HashSet<Int>()
        for (leaf in tree.leaves()) {
            val written = leaf.getTextInNode(math.text).toString()
            val marks = written.codePoints().toArray().filter { math.formula(it) != null }
            if (marks.isEmpty()) continue
            assertEquals("a mark is in a ${leaf.type}: $written", MarkdownTokenTypes.TEXT, leaf.type)
            seen += marks
            val line = buildAnnotatedString { appendWithMath(written, math, 0) }.text
            assertTrue(line, marks.all { math.formula(it)!!.source in line })
        }
        assertEquals(5, seen.size)
    }

    @Test fun nestedFencesIndentedCodeAndInlineTripleTicksStayUntouched() {
        val nested = "````md\n```bash\necho \"\$HOME/\$USER\"\n```\n````\nThen \$x^2\$."
        assertEquals(listOf("inline: x^2"), formulas(nested))
        assertTrue(readMath(nested).text.contains("echo \"\$HOME/\$USER\""))

        val indented = "Run:\n\n    price = \$x\$\n    other = \$y\$\n\nAfter \$z\$."
        assertEquals(listOf("inline: z"), formulas(indented))
        assertTrue(readMath(indented).text.contains("    price = \$x\$"))

        val leadingIndented = "    price = \$x\$"
        assertEquals(emptyList<String>(), formulas(leadingIndented))
        assertEquals(leadingIndented, readMath(leadingIndented).text)

        val inlineTriple = "```foo``` and \$x^2\$"
        assertEquals(listOf("inline: x^2"), formulas(inlineTriple))
        assertEquals("```foo``` and {0}", text(inlineTriple))
    }

    @Test fun linkDestinationsAndAutolinksAreNeverRewritten() {
        val link = "[a \$c\$ircle](https://example.org/\$tag\$/file) and <https://example.org/\$a\$/\$b\$>"
        val math = readMath(link)
        assertEquals(listOf("inline: c"), formulas(link))
        assertTrue(math.text.contains("(https://example.org/\$tag\$/file)"))
        assertTrue(math.text.contains("<https://example.org/\$a\$/\$b\$>"))

        // Heading slug restores formula source so #the-x-value matches.
        val headingMath = readMath("# The \$x\$ value")
        assertEquals("the-x-value", headingSlug(headingMath.restore(headingMath.text.removePrefix("# "))))
    }

    @Test fun unclosedDisplayMathStopsAtBlankLineOrCodeFenceAndPreservesGreaterThan() {
        val unclosed = "\$\$\na = b\n\nSome prose here.\n\n\$\$\nc\n\$\$"
        assertEquals("\$\$\na = b\n\nSome prose here.\n\n```math\nc\n```", text(unclosed))

        val beforeCode = "\$\$ holds PID\n```bash\necho \$\$\n```"
        assertEquals(beforeCode, readMath(beforeCode).text)

        val escapedDollar = "\$\$\\text{price: }\\\$\$\$"
        assertEquals("```math\n\\text{price: }\\\$\n```", text(escapedDollar))

        val gtOperator = "\$\$\na + b\n>\nc + d\n\$\$"
        assertEquals("```math\na + b\n>\nc + d\n```", text(gtOperator))
    }

    @Test fun propertyNoMarkEverLeaksIntoCodeOrLinkDestinations() {
        val atoms = listOf(
            "\$x\$", "\$\$", "\\(", "\\)", "`", "```", "````", "~~~",
            "    ", "> ", "- ", "\n", "\n\n", "[lbl](https://e.co/\$a\$/b)", "<https://e.co/\$a\$>",
            "\\\$", "text ", "a + b",
        )
        val rng = java.util.Random(42)
        val parser = MarkdownParser(GFMFlavourDescriptor(), cancellationToken = CancellationToken.NonCancellable)
        repeat(200) {
            val src = buildString {
                repeat(1 + rng.nextInt(18)) { append(atoms[rng.nextInt(atoms.size)]) }
            }
            val math = readMath(src)
            val tree = parser.buildMarkdownTreeFromString(math.text as CharSequence)
            for (leaf in tree.leaves()) {
                val written = leaf.getTextInNode(math.text).toString()
                val hasMark = written.codePoints().anyMatch { math.formula(it) != null }
                if (hasMark) {
                    assertEquals(
                        "mark leaked into ${leaf.type} for src=${src.replace("\n", "\\n")}",
                        MarkdownTokenTypes.TEXT,
                        leaf.type,
                    )
                }
            }
        }
    }
}
