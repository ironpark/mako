package dev.ironpark.mako.ui

// Mathematics in a message is TeX between dollar signs, as GitHub and the
// agents write it and as the desktop reads it: $x$ or \(x\) in a line of
// text, $$x$$ or \[x\] for a formula on lines of its own, as a ```math
// block is.
//
// The Markdown parser knows only the dollars, and those by rules of its
// own, so the formulas are read here first and taken out of its way: one in
// a line becomes a single character the parser passes through as text, and
// one on lines of its own a ```math block, whose lines the parser leaves as
// they are.

/** A formula of a message: its TeX, and the source it was written as. */
internal data class Formula(val tex: String, val display: Boolean, val source: String)

/**
 * A message with its formulas read: [text] for the Markdown parser, in
 * which [mark] stands for each of [formulas] that is in a line of text.
 */
internal class MathText(val text: String, val formulas: List<Formula>) {
    /** The formula c stands for, a code point of [text], or null. */
    fun formula(c: Int): Formula? = formulas.getOrNull(c - MARK)

    companion object {
        /**
         * Formulas are marked from here on, in the last private-use plane:
         * nothing is written in it, the icon fonts keeping to the planes
         * before.
         */
        const val MARK = 0x100000
        private const val LAST = 0x10FFFD

        /** The character that stands for formula i, or null past the plane's end. */
        fun mark(i: Int): String? = if (MARK + i <= LAST) String(Character.toChars(MARK + i)) else null

        /** Whether c is the mark of some formula. */
        fun isMark(c: Int): Boolean = c in MARK..LAST
    }
}

/** What opens a formula, to what closes it. */
private class MathFence(val open: String, val close: String, val display: Boolean)

private val mathFences = listOf(
    MathFence("$$", "$$", true),
    MathFence("\\[", "\\]", true),
    MathFence("\\(", "\\)", false),
    MathFence("$", "$", false),
)

/**
 * Where close ends the formula s opens from from on, or -1: not at a
 * dollar TeX escapes, and not at once, for a formula has something in it.
 */
private fun closingFence(s: String, from: Int, close: String): Int {
    var i = from
    while (i < s.length) {
        when {
            s[i] == '\\' && !s.startsWith(close, i) -> i++
            i > from && s.startsWith(close, i) -> return i
        }
        i++
    }
    return -1
}

/** The quote marks and indent a line starts with, which a block in it shares. */
private fun linePrefix(line: String): String = line.takeWhile { it == ' ' || it == '\t' || it == '>' }

/** The fence of a code block that line opens or closes, ``` or ~~~, or null. */
private fun codeFence(line: String): String? {
    val body = line.substring(linePrefix(line).length)
    return listOf("```", "~~~").firstOrNull { body.startsWith(it) }
}

/**
 * Reads the formulas of src. A message that already writes in the plane
 * the marks are in is left as it is, its formulas unread.
 */
internal fun readMath(src: String): MathText {
    if (src.none { it == '$' || it == '\\' } || src.codePoints().anyMatch(MathText::isMark)) return MathText(src, emptyList())
    val formulas = ArrayList<Formula>()
    val out = StringBuilder(src.length + 16)
    val lines = src.split('\n')
    var code: String? = null // the fence of the code block the line is in
    var i = 0
    while (i < lines.size) {
        val line = lines[i]
        val fence = codeFence(line)
        if (code != null || fence != null) {
            code = when {
                code == null -> fence
                fence == code -> null
                else -> code
            }
            out.append(line)
        } else {
            val end = mathBlock(lines, i, out)
            if (end >= 0) i = end else mathInLine(line, formulas, out)
        }
        if (++i < lines.size) out.append('\n')
    }
    return MathText(out.toString(), formulas)
}

/**
 * Writes the formula that lines has on lines of its own from line i on as
 * a ```math block, and returns its last line, or -1 for none there: one
 * not closed is still being written, and no formula yet.
 */
private fun mathBlock(lines: List<String>, i: Int, out: StringBuilder): Int {
    val prefix = linePrefix(lines[i])
    val first = lines[i].substring(prefix.length)
    val fence = mathFences.firstOrNull { it.display && first.startsWith(it.open) } ?: return -1
    val rest = first.substring(fence.open.length).trim()
    val tex = ArrayList<String>()
    var last = i
    val closed = rest.indexOf(fence.close)
    when {
        // Text follows it: a formula in a line.
        closed >= 0 && closed + fence.close.length < rest.length -> return -1
        closed >= 0 -> tex += rest.substring(0, closed)
        else -> {
            tex += rest
            while (true) {
                if (++last >= lines.size) return -1
                val line = lines[last].trimEnd()
                if (line.endsWith(fence.close)) {
                    tex += line.dropLast(fence.close.length).trimEnd()
                    break
                }
                tex += lines[last]
            }
        }
    }
    // A line of nothing but its quote marks has none of the formula.
    // What follows the opening fence on its line has lost the line's prefix.
    val bare = if (tex.first().isBlank()) null else tex.first()
    tex.removeAll { it.substring(linePrefix(it).length).isBlank() }
    if (tex.isEmpty()) return -1
    out.append(prefix).append("```math\n")
    for (line in tex) {
        // The other lines carry their own prefix.
        if (line === bare) out.append(prefix)
        out.append(line).append('\n')
    }
    out.append(prefix).append("```")
    return last
}

/** Writes line with a mark for each formula in it, which formulas takes. */
private fun mathInLine(line: String, formulas: MutableList<Formula>, out: StringBuilder) {
    var i = 0
    while (i < line.length) {
        val c = line[i]
        when {
            c == '`' -> {
                // A code span is as it is written, to the ticks that close it.
                var n = i
                while (n < line.length && line[n] == '`') n++
                val ticks = line.substring(i, n)
                val close = line.indexOf(ticks, n)
                val end = if (close < 0) n else close + ticks.length
                out.append(line, i, end)
                i = end
            }
            c == '$' || c == '\\' -> {
                val n = formulaAt(line, i, formulas)
                when {
                    n > 0 -> {
                        out.append(MathText.mark(formulas.size - 1))
                        i += n
                    }
                    // A backslash escapes what follows it, a dollar too.
                    c == '\\' && i + 1 < line.length -> {
                        out.append(line, i, i + 2)
                        i += 2
                    }
                    else -> {
                        out.append(c)
                        i++
                    }
                }
            }
            else -> {
                out.append(c)
                i++
            }
        }
    }
}

/**
 * Adds to formulas the formula line has at i, and returns how long its
 * source is; 0 for none there, or for more than there are marks for.
 */
private fun formulaAt(line: String, i: Int, formulas: MutableList<Formula>): Int {
    for (f in mathFences) {
        if (!line.startsWith(f.open, i)) continue
        val from = i + f.open.length
        val end = closingFence(line, from, f.close)
        if (end < 0) return 0
        val tex = line.substring(from, end)
        val after = end + f.close.length
        if (f.open == "$") {
            // As pandoc reads a dollar: "$5 and $10" is money.
            if (tex.first().isWhitespace() || tex.last().isWhitespace() || (after < line.length && line[after].isDigit())) return 0
        }
        if (tex.isBlank() || MathText.mark(formulas.size) == null) return 0
        formulas += Formula(tex.trim(), f.display, line.substring(i, after))
        return after - i
    }
    return 0
}
