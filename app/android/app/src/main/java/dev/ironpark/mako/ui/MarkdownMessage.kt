package dev.ironpark.mako.ui

import android.content.ClipData
import android.widget.Toast
import androidx.compose.foundation.background
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.relocation.BringIntoViewRequester
import androidx.compose.foundation.relocation.bringIntoViewRequester
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.toArgb
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.ClipEntry
import androidx.compose.ui.platform.LocalClipboard
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.platform.UriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.TextLinkStyles
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.style.TextDecoration
import androidx.compose.ui.unit.dp
import com.mikepenz.markdown.compose.components.MarkdownComponentModel
import com.mikepenz.markdown.compose.components.markdownComponents
import com.mikepenz.markdown.compose.elements.MarkdownCodeBlock
import com.mikepenz.markdown.compose.elements.MarkdownCodeFence
import com.mikepenz.markdown.compose.elements.MarkdownHeader
import com.mikepenz.markdown.compose.elements.MarkdownTable
import com.mikepenz.markdown.compose.elements.MarkdownTableHeader
import com.mikepenz.markdown.compose.elements.MarkdownTableRow
import com.mikepenz.markdown.m3.Markdown
import com.mikepenz.markdown.m3.elements.MarkdownCheckBox
import com.mikepenz.markdown.m3.markdownColor
import com.mikepenz.markdown.m3.markdownTypography
import com.mikepenz.markdown.model.ImageTransformer
import com.mikepenz.markdown.model.NoOpImageTransformerImpl
import com.mikepenz.markdown.model.markdownAnimations
import com.mikepenz.markdown.model.markdownAnnotator
import com.mikepenz.markdown.model.markdownDimens
import com.mikepenz.markdown.model.markdownInlineContent
import com.mikepenz.markdown.model.markdownPadding
import com.mikepenz.markdown.utils.EntityConverter
import com.mikepenz.markdown.utils.getUnescapedTextInNode
import dev.ironpark.mako.R
import java.net.URLDecoder
import kotlinx.coroutines.launch
import org.intellij.markdown.IElementType
import org.intellij.markdown.MarkdownTokenTypes
import org.intellij.markdown.ast.ASTNode
import org.intellij.markdown.ast.getTextInNode

/**
 * GFM rendered as selectable native text, with scrollable tables and
 * clickable links: onLink, when given, follows each, else the system does.
 * A link to a heading of the message itself, as `#usage`, scrolls to it,
 * after onAnchor, which can keep whatever scrolls it from scrolling back.
 * Mathematics written in TeX is typeset (Math.kt). The message is read off
 * the main thread (MarkdownDoc.kt), and as it grows only its blocks that
 * change are drawn anew.
 */
@Composable
internal fun MarkdownMessage(
    text: String, modifier: Modifier = Modifier, onLink: ((String) -> Unit)? = null, onAnchor: () -> Unit = {},
    images: ImageTransformer = remember { NoOpImageTransformerImpl() },
) {
    // A list keeps this for a message out of view: one no longer kept as
    // read takes up what it did until it is read again.
    var height by rememberSaveable { mutableIntStateOf(0) }
    val doc = rememberMarkdown(text)
    if (doc == null) {
        Spacer(modifier.fillMaxWidth().height(maxOf(24.dp, with(LocalDensity.current) { height.toDp() })))
        return
    }
    val blocks = doc.blocks
    if (blocks == null) {
        Text(text, modifier = modifier, style = MaterialTheme.typography.bodyLarge)
        return
    }
    val context = LocalContext.current
    val uriHandler = LocalUriHandler.current
    val follow = rememberUpdatedState(onLink)
    val anchored = rememberUpdatedState(onAnchor)
    val scope = rememberCoroutineScope()
    // The message's headings by where they are in it, to go to by their slugs.
    val headings = remember { mutableStateMapOf<HeadingPlace, Pair<String, BringIntoViewRequester>>() }
    val open = remember(uriHandler, context) {
        fun(target: String) {
            if (target.startsWith("#")) {
                val ordered = headings.entries.sortedBy { it.key }.map { it.value }
                val i = anchorIndex(ordered.map { it.first }, target.drop(1))
                if (i >= 0) {
                    anchored.value()
                    scope.launch { ordered[i].second.bringIntoView() }
                    return
                }
            }
            runCatching { follow.value?.invoke(target) ?: uriHandler.openUri(target) }.onFailure {
                Toast.makeText(context, R.string.link_open_failed, Toast.LENGTH_SHORT).show()
            }
        }
    }
    Column(modifier.fillMaxWidth().onSizeChanged { height = it.height }) {
        blocks.forEachIndexed { i, block -> MessageBlock(block, doc.links, i, headings, open, images) }
    }
}

/**
 * The message of text as read, or null until it first is; while a longer
 * one is read, what it was before. Text that changes faster than it is read
 * is read as it is when the last reading ends.
 */
@Composable
private fun rememberMarkdown(text: String): MarkdownDoc? {
    val wanted by rememberUpdatedState(text)
    var last by remember { mutableStateOf<MarkdownDoc?>(null) }
    LaunchedEffect(Unit) {
        snapshotFlow { wanted }.collect { last = MarkdownCache.read(it, last) }
    }
    return remember(text) { MarkdownCache[text] } ?: last
}

/** Where a heading is in its message: in which block, and where in it. */
private data class HeadingPlace(val block: Int, val start: Int) : Comparable<HeadingPlace> {
    override fun compareTo(other: HeadingPlace) = compareValuesBy(this, other, { it.block }, { it.start })
}

/** MessageBlock is the block of a message at index, which is skipped while neither it nor where the message's links go changes. */
@Composable
private fun MessageBlock(
    block: MarkdownBlock, references: MessageLinks, index: Int,
    headings: MutableMap<HeadingPlace, Pair<String, BringIntoViewRequester>>,
    open: (String) -> Unit, images: ImageTransformer,
) {
    val math = block.math
    val type = MaterialTheme.typography
    // What a formula's TeX gives no colour is in the text's.
    val ink = MaterialTheme.colorScheme.onBackground.toArgb()
    TypesetFormulas(math, ink)
    val links = remember(math, open) {
        object : UriHandler {
            override fun openUri(uri: String) = open(math.restore(uri))
        }
    }
    @Composable
    fun heading(it: MarkdownComponentModel, style: TextStyle, content: IElementType = MarkdownTokenTypes.ATX_CONTENT) =
        Heading(it, style, content, HeadingPlace(index, it.node.startOffset), headings, math)
    CompositionLocalProvider(LocalUriHandler provides links) {
        Markdown(
            state = remember(block, references) { block.read.copy(referenceLinkHandler = references) },
            imageTransformer = images,
            modifier = Modifier.fillMaxWidth(),
            colors = markdownColor(tableBackground = Color.Transparent, dividerColor = MakoColors.hairline),
            typography = markdownTypography(
                h1 = type.titleLarge, h2 = type.titleMedium, h3 = type.titleSmall,
                h4 = type.titleSmall, h5 = type.titleSmall, h6 = type.titleSmall,
                text = type.bodyLarge, paragraph = type.bodyLarge,
                ordered = type.bodyLarge, bullet = type.bodyLarge, list = type.bodyLarge,
                code = type.bodySmall.copy(fontFamily = MonoFamily),
                inlineCode = type.bodyLarge.copy(
                    fontFamily = MonoFamily,
                    background = MaterialTheme.colorScheme.surfaceContainerHighest,
                ),
                table = type.bodyMedium,
                textLink = TextLinkStyles(SpanStyle(color = MaterialTheme.colorScheme.primary, textDecoration = TextDecoration.Underline)),
            ),
            padding = markdownPadding(
                block = 4.dp, list = 2.dp, listItemTop = 2.dp, listItemBottom = 2.dp,
                listIndent = 12.dp, codeBlock = PaddingValues(10.dp),
                blockQuote = PaddingValues(horizontal = 8.dp),
            ),
            dimens = markdownDimens(tableCellWidth = 144.dp, tableCellPadding = 8.dp),
            animations = markdownAnimations(animateTextSize = { this }),
            annotator = markdownAnnotator { content, child ->
                // A formula in a line is a mark in the line's text.
                val written = child.getTextInNode(content)
                if (child.type != MarkdownTokenTypes.TEXT || written.none { it.isHighSurrogate() }) return@markdownAnnotator false
                appendWithMath(EntityConverter.replaceEntities(written, processEntities = false, processEscapes = true), math, ink)
                true
            },
            inlineContent = markdownInlineContent(mathInlineContent(math, ink)),
            components = markdownComponents(
                heading1 = { heading(it, it.typography.h1) },
                heading2 = { heading(it, it.typography.h2) },
                heading3 = { heading(it, it.typography.h3) },
                heading4 = { heading(it, it.typography.h4) },
                heading5 = { heading(it, it.typography.h5) },
                heading6 = { heading(it, it.typography.h6) },
                setextHeading1 = { heading(it, it.typography.h1, MarkdownTokenTypes.SETEXT_CONTENT) },
                setextHeading2 = { heading(it, it.typography.h2, MarkdownTokenTypes.SETEXT_CONTENT) },
                codeFence = {
                    val closed = it.node.children.any { c -> c.type == MarkdownTokenTypes.CODE_FENCE_END }
                    MarkdownCodeFence(it.content, it.node, it.typography.code, block = { code, language, style ->
                        if (language == "math" && closed) MathBlock(code, type.bodyLarge, ink) { CodeBlock(code, language, style) }
                        else CodeBlock(code, language, style)
                    })
                },
                codeBlock = { MarkdownCodeBlock(it.content, it.node, it.typography.code, block = { code, language, style -> CodeBlock(code, language, style) }) },
                checkbox = { MarkdownCheckBox(it.content, it.node, it.typography.text) },
                table = { model ->
                    Box(Modifier.fillMaxWidth().padding(vertical = 4.dp)) {
                        Box(Modifier.horizontalScroll(rememberScrollState())) {
                            MarkdownTable(
                                model.content, model.node, model.typography.table,
                                headerBlock = { content, node, width, style ->
                                    MarkdownTableHeader(content, node, width, type.bodySmall.copy(color = MakoColors.faint), maxLines = Int.MAX_VALUE)
                                },
                                rowBlock = { content, node, width, style ->
                                    HorizontalDivider(Modifier.width(width), color = MakoColors.hairline)
                                    MarkdownTableRow(content, node, width, style, maxLines = Int.MAX_VALUE)
                                },
                            )
                        }
                    }
                },
            ),
        )
    }
}

/** Heading is a heading of a message, known to it by its text, to scroll to. */
@Composable
private fun Heading(
    model: MarkdownComponentModel, style: TextStyle, content: IElementType, place: HeadingPlace,
    headings: MutableMap<HeadingPlace, Pair<String, BringIntoViewRequester>>,
    math: MathText,
) {
    val requester = remember { BringIntoViewRequester() }
    val rawTitle = model.node.childOfType(content)?.getUnescapedTextInNode(model.content)
        ?: model.node.getUnescapedTextInNode(model.content)
    val title = math.restore(rawTitle)
    DisposableEffect(place, title) {
        headings[place] = title to requester
        onDispose { if (headings[place]?.second === requester) headings.remove(place) }
    }
    Box(Modifier.bringIntoViewRequester(requester)) { MarkdownHeader(model.content, model.node, style, content) }
}

/** The first node under this, at any depth, of type. */
private fun ASTNode.childOfType(type: IElementType): ASTNode? =
    children.firstOrNull { it.type == type } ?: children.firstNotNullOfOrNull { it.childOfType(type) }

private val inlineLink = Regex("""!?\[([^\]]*)]\([^)]*\)""")
private val notSlug = Regex("""[^\p{L}\p{N}\s_-]""")

/** The slug GitHub gives a heading: lower case, without punctuation, spaces as hyphens. */
internal fun headingSlug(title: String): String =
    title.trim().replace(inlineLink, "$1").lowercase().replace(notSlug, "").replace(Regex("\\s"), "-")

/**
 * Which of titles, the headings of a message in order, anchor goes to: by
 * GitHub's slugs, a repeated one numbered from its second; -1 for none.
 */
internal fun anchorIndex(titles: List<String>, anchor: String): Int {
    val want = runCatching { java.net.URLDecoder.decode(anchor.replace("+", "%2B"), "UTF-8") }.getOrDefault(anchor).lowercase()
    val seen = HashMap<String, Int>()
    titles.forEachIndexed { i, t ->
        val base = headingSlug(t)
        val n = seen[base] ?: 0
        seen[base] = n + 1
        if ((if (n == 0) base else "$base-$n") == want) return i
    }
    return -1
}

/**
 * CodeBlock is a block of code as it is written, its lines unwrapped and
 * scrolled sideways, under its language and a button that copies it.
 */
@Composable
private fun CodeBlock(code: String, language: String?, style: TextStyle) {
    val colors = MaterialTheme.colorScheme
    val clipboard = LocalClipboard.current
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    Surface(
        color = colors.surfaceContainerLow, shape = MakoShapes.Inset,
        modifier = Modifier.fillMaxWidth().padding(vertical = 4.dp),
    ) {
        Column {
            val langLabel = when (language?.trim()?.lowercase()) {
                "mermaid" -> "Mermaid"
                null, "" -> ""
                else -> language.trim()
            }
            Row(Modifier.fillMaxWidth().padding(start = 12.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(langLabel, Modifier.weight(1f), style = MaterialTheme.typography.labelMedium, color = colors.onSurfaceVariant)
                IconButton(onClick = {
                    scope.launch { clipboard.setClipEntry(ClipEntry(ClipData.newPlainText("code", code))) }
                    Toast.makeText(context, R.string.code_copied, Toast.LENGTH_SHORT).show()
                }, modifier = Modifier.size(36.dp)) {
                    Icon(MakoIcons.Copy, stringResource(R.string.copy_code), Modifier.size(16.dp), tint = colors.onSurfaceVariant)
                }
            }
            val ink = codeColors
            Text(
                remember(code, language, ink) { ink.code(code.trimEnd('\n'), language?.let(::langOf)) }, style = style, softWrap = false,
                modifier = Modifier.horizontalScroll(rememberScrollState()).padding(start = 12.dp, end = 12.dp, bottom = 12.dp),
            )
        }
    }
}
