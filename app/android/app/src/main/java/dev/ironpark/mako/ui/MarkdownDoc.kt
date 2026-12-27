package dev.ironpark.mako.ui

import androidx.collection.LruCache
import com.mikepenz.markdown.model.ReferenceLinkHandler
import com.mikepenz.markdown.model.State
import com.mikepenz.markdown.model.parseMarkdown
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import org.intellij.markdown.MarkdownElementTypes
import org.intellij.markdown.MarkdownTokenTypes
import org.intellij.markdown.flavours.gfm.GFMFlavourDescriptor
import org.intellij.markdown.parser.CancellationToken
import org.intellij.markdown.parser.MarkdownParser
import java.util.Locale

// A message is read off the main thread, before it is drawn, into the blocks
// at its top: its paragraphs, lists, tables and code. Each is read on its own
// text, so that while a reply streams the blocks it is past stay the same
// ones, and only the one being written is read, composed and laid out again.

/**
 * A block at the top of a message, with the line ends after it: [read] is
 * what the parser made of the text of [math], in which the formulas are
 * numbered from the block's first; [defines] is where the reference links
 * it defines go, by their labels.
 */
internal class MarkdownBlock(val math: MathText, val read: State.Success, val defines: Map<String, String>)

/** Where the reference links of a message go, by their labels in lower case. */
internal class MessageLinks : ReferenceLinkHandler {
    val found = HashMap<String, String>()

    // The first definition of a label is the one that counts.
    override fun store(label: String, destination: String?) {
        found.putIfAbsent(label.lowercase(Locale.ROOT), destination.orEmpty())
    }

    override fun find(label: String): String = found[label.lowercase(Locale.ROOT)].orEmpty()

    override fun equals(other: Any?) = other is MessageLinks && other.found == found
    override fun hashCode() = found.hashCode()
}

/** A message as read: null [blocks] where the parser failed on it, to show as it is written. */
internal class MarkdownDoc(val source: String, val blocks: List<MarkdownBlock>?, val links: MessageLinks)

private val flavour = GFMFlavourDescriptor()

/** A parser that makes what it can of what it has no tree for, rather than throw. */
private fun parser() = MarkdownParser(flavour, false, CancellationToken.NonCancellable)

/** Reads source, with what [before], an earlier state of the same message, has of it already. */
internal fun readMarkdown(source: String, before: MarkdownDoc? = null): MarkdownDoc {
    val blocks = try {
        val whole = readMath(escapeSingleTildes(source))
        val cuts = blockStarts(whole.text) + whole.text.length
        cuts.zipWithNext().mapIndexed { i, (from, to) ->
            val math = whole.part(from, to)
            before?.blocks?.getOrNull(i)?.takeIf { it.math.text == math.text && it.math.formulas == math.formulas }
                ?: readBlock(math)
        }
    } catch (_: RuntimeException) {
        return MarkdownDoc(source, null, MessageLinks())
    }
    val links = MessageLinks()
    for (b in blocks) for ((label, to) in b.defines) links.store(label, to)
    // The same links are the same object, for the blocks drawn with them to be left as they are.
    return MarkdownDoc(source, blocks, before?.links?.takeIf { it == links } ?: links)
}

/** Where each block at the top of text starts, the first at 0. */
private fun blockStarts(text: String): List<Int> {
    val starts = mutableListOf(0)
    var begun = false
    for (child in parser().parse(MarkdownElementTypes.MARKDOWN_FILE, text as CharSequence, false).children) {
        if (child.type == MarkdownTokenTypes.EOL || child.type == MarkdownTokenTypes.WHITE_SPACE) continue
        // A block's indentation is its own, and says what it is.
        val start = text.lastIndexOf('\n', child.startOffset - 1) + 1
        if (begun && start > starts.last()) starts += start
        begun = true
    }
    return starts
}

private fun readBlock(math: MathText): MarkdownBlock {
    val links = MessageLinks()
    val read = parseMarkdown(math.text, lookupLinks = true, flavour = flavour, parser = parser(), referenceLinkHandler = links)
    return MarkdownBlock(math, read as State.Success, links.found)
}

/**
 * The messages read, kept for the app, so that one scrolled back to is drawn
 * at its height at once: a list places what is around a message by it.
 */
internal object MarkdownCache {
    /** How much is kept, in characters of the messages. */
    const val KEPT = 1 shl 20

    private val docs = object : LruCache<String, MarkdownDoc>(KEPT) {
        override fun sizeOf(key: String, value: MarkdownDoc) = key.length + 1
    }

    /** The message of source, or null while it is not read. */
    operator fun get(source: String): MarkdownDoc? = docs[source]

    /** The message of source, read if it is not kept; it takes the place of [before], which it grew from. */
    suspend fun read(source: String, before: MarkdownDoc? = null): MarkdownDoc {
        docs[source]?.let { return it }
        val doc = withContext(Dispatchers.Default) { readMarkdown(source, before) }
        docs.put(source, doc)
        if (before != null && source.startsWith(before.source)) docs.remove(before.source)
        return doc
    }

    /** Reads sources, messages of a conversation about to show: of more than are kept, the last ones. */
    suspend fun load(sources: List<String>) {
        var room = KEPT
        val wanted = sources.takeLastWhile { source ->
            room -= source.length + 1
            room >= 0
        }
        for (source in wanted) read(source)
    }
}
