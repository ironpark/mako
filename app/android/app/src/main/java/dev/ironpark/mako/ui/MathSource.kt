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

    /** Replaces every formula mark in [s] with its original source text. */
    fun restore(s: String): String {
        if (formulas.isEmpty() || s.none { it.isHighSurrogate() }) return s
        val out = StringBuilder(s.length)
        var i = 0
        while (i < s.length) {
            val c = s.codePointAt(i)
            val n = Character.charCount(c)
            val f = formula(c)
            if (f != null) out.append(f.source) else out.append(s, i, i + n)
            i += n
        }
        return out.toString()
    }

    /** The text from [from] up to [to] as a message of its own, its formulas numbered from its first. */
    fun part(from: Int, to: Int): MathText {
        val own = ArrayList<Formula>()
        val out = StringBuilder(to - from)
        var i = from
        while (i < to) {
            val c = text.codePointAt(i)
            val n = Character.charCount(c)
            val f = formula(c)
            if (f != null) {
                out.append(mark(own.size))
                own += f
            } else out.append(text, i, i + n)
            i += n
        }
        return MathText(out.toString(), own)
    }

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

/** Number of leading blockquote '>' markers in [prefix]. */
private fun quoteDepth(prefix: String): Int = prefix.count { it == '>' }

/** Strips leading whitespace and at most [maxQuotes] blockquote '>' markers from [line]. */
private fun stripQuotesUpTo(line: String, maxQuotes: Int): String {
    var i = 0
    var quotes = 0
    while (i < line.length) {
        when (line[i]) {
            ' ', '\t' -> i++
            '>' -> if (quotes < maxQuotes) {
                quotes++
                i++
            } else {
                break
            }
            else -> break
        }
    }
    return line.substring(i)
}

/** A fenced code block delimiter: its character (` or ~) and run length (>= 3). */
private data class CodeFence(val ch: Char, val length: Int)

/**
 * The opening code fence that [line] starts at [bodyStart] (after quote/indent or list marker), or null.
 * Per CommonMark, a backtick fence's info string cannot contain backticks
 * (so a line starting with an inline code span like ```foo``` is not a fence).
 */
private fun openingCodeFence(line: String, bodyStart: Int = linePrefix(line).length): CodeFence? {
    var start = bodyStart
    while (start < line.length && (line[start] == ' ' || line[start] == '\t')) start++
    val body = line.substring(start)
    val ch = body.firstOrNull() ?: return null
    if (ch != '`' && ch != '~') return null
    var n = 0
    while (n < body.length && body[n] == ch) n++
    if (n < 3) return null
    if (ch == '`' && body.indexOf('`', n) >= 0) return null
    return CodeFence(ch, n)
}

/** Whether [line] closes [open]: at least [open.length] matching chars followed only by spaces/tabs. */
private fun isClosingCodeFence(line: String, open: CodeFence): Boolean {
    val body = line.substring(linePrefix(line).length)
    var n = 0
    while (n < body.length && body[n] == open.ch) n++
    if (n < open.length) return false
    for (k in n until body.length) {
        if (body[k] != ' ' && body[k] != '\t' && body[k] != '\r') return false
    }
    return true
}

/**
 * Measures the indentation column count after any leading blockquote markers (`>`)
 * and returns (indentCols, restIndex).
 */
private fun indentAfterQuotes(line: String): Pair<Int, Int> {
    var i = 0
    var col = 0
    while (i < line.length) {
        when (line[i]) {
            ' ' -> {
                col++
                i++
            }
            '\t' -> {
                col += 4 - (col % 4)
                i++
            }
            '>' -> {
                // Per CommonMark, a blockquote marker may be preceded by at most 3 spaces;
                // 4+ leading spaces start an indented code block instead.
                if (col >= 4) break
                i++
                // Optional single space after '>' belongs to the quote marker.
                if (i < line.length && line[i] == ' ') i++
                col = 0
            }
            else -> break
        }
    }
    return col to i
}

/** If [line] starts a Markdown list item at [rest], returns (contentIndentCol, contentStartIndex); else null. */
private fun listItemContent(line: String, indentCols: Int, rest: Int): Pair<Int, Int>? {
    if (rest >= line.length) return null
    val c = line[rest]
    if (c == '-' || c == '*' || c == '+') {
        if (rest + 1 < line.length && (line[rest + 1] == ' ' || line[rest + 1] == '\t')) {
            return (indentCols + 2) to (rest + 2)
        }
        return null
    }
    if (c.isDigit()) {
        var k = rest
        while (k < line.length && k - rest < 9 && line[k].isDigit()) k++
        if (k > rest && k + 1 < line.length && (line[k] == '.' || line[k] == ')') &&
            (line[k + 1] == ' ' || line[k + 1] == '\t')
        ) {
            return (indentCols + (k - rest) + 2) to (k + 2)
        }
    }
    return null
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
    var code: CodeFence? = null // the fence of the code block the line is in
    var prevWasBlank = true
    var inIndentedCode = false
    var listContentIndent: Int? = null
    var i = 0
    while (i < lines.size) {
        val line = lines[i]
        val (indentCols, rest) = indentAfterQuotes(line)
        val blank = rest >= line.length
        if (code != null) {
            if (isClosingCodeFence(line, code)) code = null
            out.append(line)
            prevWasBlank = false
            inIndentedCode = false
        } else if (blank) {
            out.append(line)
            prevWasBlank = true
        } else {
            val codeIndentThreshold = (listContentIndent ?: 0) + 4
            if ((inIndentedCode || prevWasBlank) && indentCols >= codeIndentThreshold) {
                inIndentedCode = true
                prevWasBlank = false
                out.append(line)
            } else {
                inIndentedCode = false
                val listItem = listItemContent(line, indentCols, rest)
                val fenceStart = if (listItem != null) {
                    listContentIndent = listItem.first
                    listItem.second
                } else {
                    if (listContentIndent != null && indentCols < listContentIndent) {
                        listContentIndent = null
                    }
                    rest
                }
                val fence = openingCodeFence(line, fenceStart)
                if (fence != null) {
                    code = fence
                    prevWasBlank = false
                    out.append(line)
                } else {
                    val end = mathBlock(lines, i, out)
                    if (end >= 0) i = end else mathInLine(line, formulas, out)
                    prevWasBlank = false
                }
            }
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
    val prefixQuotes = quoteDepth(prefix)
    val first = lines[i].substring(prefix.length)
    val fence = mathFences.firstOrNull { it.display && first.startsWith(it.open) } ?: return -1
    val rest = first.substring(fence.open.length).trim()
    val tex = ArrayList<String>()
    var last = i
    val closed = closingFence(rest, 0, fence.close)
    when {
        // Text follows it: a formula in a line.
        closed >= 0 && closed + fence.close.length < rest.length -> return -1
        closed >= 0 -> tex += rest.substring(0, closed)
        else -> {
            tex += rest
            while (true) {
                if (++last >= lines.size) return -1
                val rawLine = lines[last]
                // Stop at blank lines or code fences (matching desktop mathBlockParser).
                if (stripQuotesUpTo(rawLine, prefixQuotes).isBlank() || openingCodeFence(rawLine) != null) return -1
                val line = rawLine.trimEnd()
                if (line.endsWith(fence.close)) {
                    tex += line.dropLast(fence.close.length).trimEnd()
                    break
                }
                tex += rawLine
            }
        }
    }
    // A line of nothing but its quote marks has none of the formula.
    // What follows the opening fence on its line has lost the line's prefix.
    val bare = if (tex.first().isBlank()) null else tex.first()
    tex.removeAll { stripQuotesUpTo(it, prefixQuotes).isBlank() }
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

/** Finds the closing backtick run of exact length [tickLen] starting at or after [from], or -1. */
private fun findClosingBackticks(line: String, from: Int, tickLen: Int): Int {
    var j = from
    while (j < line.length) {
        if (line[j] == '`') {
            var k = j
            while (k < line.length && line[k] == '`') k++
            if (k - j == tickLen) return j
            j = k
        } else {
            j++
        }
    }
    return -1
}

/** If [line] at [i] starts a CommonMark autolink (`<scheme:...>` or `<user@host>`), returns end index (exclusive); else -1. */
private fun autolinkEnd(line: String, i: Int): Int {
    if (line[i] != '<') return -1
    val close = line.indexOf('>', i + 1)
    if (close < 0) return -1
    val inner = line.substring(i + 1, close)
    if (inner.isEmpty() || inner.any { it.isWhitespace() || it == '<' || it == '>' }) return -1
    val colon = inner.indexOf(':')
    val isUri = colon in 2..32 && inner[0].isLetter() &&
        inner.substring(0, colon).all { it.isLetterOrDigit() || it == '+' || it == '.' || it == '-' }
    val isEmail = !isUri && inner.indexOf('@') in 1 until inner.length - 1
    return if (isUri || isEmail) close + 1 else -1
}

/**
 * If [line] at [i] is the `](` boundary of an inline link/image, returns the exclusive end index
 * of the `(...)` destination (leaving the destination verbatim so URLs containing `$` are untouched),
 * or -1 if unclosed.
 */
private fun linkDestinationEnd(line: String, i: Int): Int {
    if (line[i] != ']' || i + 1 >= line.length || line[i + 1] != '(') return -1
    var k = i + 2
    var depth = 1
    var inAngle = false
    while (k < line.length) {
        val ch = line[k]
        when {
            ch == '\\' && k + 1 < line.length -> k += 2
            inAngle -> {
                if (ch == '>') inAngle = false
                k++
            }
            ch == '<' -> {
                inAngle = true
                k++
            }
            ch == '(' -> {
                depth++
                k++
            }
            ch == ')' -> {
                depth--
                k++
                if (depth == 0) return k
            }
            else -> k++
        }
    }
    return -1
}

/** Writes line with a mark for each formula in it, which formulas takes. */
private fun mathInLine(line: String, formulas: MutableList<Formula>, out: StringBuilder) {
    var i = 0
    while (i < line.length) {
        val c = line[i]
        when {
            c == '`' -> {
                // A code span is as it is written, to the ticks of exact matching length that close it.
                var n = i
                while (n < line.length && line[n] == '`') n++
                val tickLen = n - i
                val close = findClosingBackticks(line, n, tickLen)
                val end = if (close < 0) n else close + tickLen
                out.append(line, i, end)
                i = end
            }
            c == '<' -> {
                val end = autolinkEnd(line, i)
                if (end > 0) {
                    out.append(line, i, end)
                    i = end
                } else {
                    out.append(c)
                    i++
                }
            }
            c == ']' -> {
                val end = linkDestinationEnd(line, i)
                if (end > 0) {
                    out.append(line, i, end)
                    i = end
                } else {
                    out.append(c)
                    i++
                }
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
