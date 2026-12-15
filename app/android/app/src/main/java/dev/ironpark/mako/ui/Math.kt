package dev.ironpark.mako.ui

import android.content.Context
import android.graphics.Paint
import android.graphics.Typeface
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.InlineTextContent
import androidx.compose.foundation.text.appendInlineContent
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.drawscope.DrawScope
import androidx.compose.ui.graphics.drawscope.drawIntoCanvas
import androidx.compose.ui.graphics.drawscope.translate
import androidx.compose.ui.graphics.nativeCanvas
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.Placeholder
import androidx.compose.ui.text.PlaceholderVerticalAlign
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.em
import io.ratex.DisplayList
import io.ratex.RaTeXEngine
import io.ratex.RaTeXException
import io.ratex.RaTeXFontLoader
import io.ratex.RaTeXRenderer
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlin.math.max

// Mathematics is typeset by RaTeX, as on the desktop: its library lays a
// formula out off the main thread, in KaTeX's fonts, and the formula is
// drawn on the canvas at the size of the text it is in.

/**
 * A formula's em, of the text's around it: Computer Modern runs smaller
 * than the interface's font at the same size.
 */
private const val MATH_SCALE = 1.12f

/** A formula to lay out: its TeX, how, and the colour of what the TeX gives none. */
internal data class MathKey(val tex: String, val display: Boolean, val ink: Int)

/** A formula as it came out: laid out, or why it is not TeX. */
internal sealed interface Typeset {
    class Laid(val list: DisplayList) : Typeset
    class Refused(val why: String) : Typeset
}

/**
 * The formulas laid out, kept for the app: a message drawn again finds its
 * formulas as they were. Read in composition, which follows what comes.
 */
internal object MathCache {
    private const val KEPT = 512

    private val typeset = mutableStateMapOf<MathKey, Typeset>()
    private val order = ArrayDeque<MathKey>() // as they came, the oldest first
    private val pinned = HashMap<MathKey, Int>() // active composition reference counts
    private val asked = HashSet<MathKey>()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)

    /** The formula of key, or null while it is not laid out. */
    operator fun get(key: MathKey): Typeset? = typeset[key]

    /** Pins [keys] while composed so a page with > [KEPT] formulas never thrashes. Main thread only. */
    fun retain(keys: Collection<MathKey>) {
        for (k in keys) pinned[k] = (pinned[k] ?: 0) + 1
    }

    /** Releases [keys] when disposed and reclaims any unpinned overflow entries. Main thread only. */
    fun release(keys: Collection<MathKey>) {
        for (k in keys) {
            val n = (pinned[k] ?: 0) - 1
            if (n <= 0) pinned.remove(k) else pinned[k] = n
        }
        evict()
    }

    private fun evict() {
        var scanned = 0
        while (order.size > KEPT && scanned < order.size) {
            val oldest = order.removeFirst()
            if ((pinned[oldest] ?: 0) > 0) {
                order.addLast(oldest)
                scanned++
            } else {
                typeset.remove(oldest)
            }
        }
    }

    /** Lays the formula of key out, once. Called on the main thread. */
    fun ask(context: Context, key: MathKey) {
        if (key in typeset || !asked.add(key)) return
        val app = context.applicationContext
        scope.launch {
            val result = try {
                RaTeXFontLoader.ensureLoaded(app)
                Typeset.Laid(RaTeXEngine.parseBlocking(key.tex, key.display, key.ink))
            } catch (e: RaTeXException) {
                Typeset.Refused(e.message ?: "not TeX")
            } catch (e: LinkageError) {
                // No library for this device: its formulas show as written.
                Typeset.Refused(e.message ?: "RaTeX is not available")
            }
            withContext(Dispatchers.Main) {
                asked.remove(key)
                if (key !in typeset) order.addLast(key)
                typeset[key] = result
                evict()
            }
        }
    }
}

/** Has the formulas of math that are not laid out yet laid out, in ink. */
@Composable
internal fun TypesetFormulas(math: MathText, ink: Int) {
    val context = LocalContext.current
    val keys = remember(math, ink) { math.formulas.map { MathKey(it.tex, it.display, ink) }.distinct() }
    DisposableEffect(keys) {
        MathCache.retain(keys)
        onDispose { MathCache.release(keys) }
    }
    val missing = keys.filter { MathCache[it] == null }
    LaunchedEffect(missing) { missing.forEach { MathCache.ask(context, it) } }
}

/** The name the formula of key goes by among a text's inline content. */
private fun inlineId(key: MathKey): String = "math:${if (key.display) 'd' else 'i'}:${key.ink}:${key.tex}"

/**
 * How far above its baseline the middle of a line of text is, in ems: where
 * a line sets what is centred on its text.
 */
private val textCentre: Float by lazy {
    val paint = Paint().apply { typeface = Typeface.DEFAULT; textSize = 100f }
    val fm = paint.fontMetrics
    (-fm.ascent - fm.descent) / 2 / paint.textSize
}

/**
 * The formulas of math that are laid out, as the content a line of text
 * sets in it: each on the line's baseline, the line grown above and below
 * to hold it.
 */
internal fun mathInlineContent(math: MathText, ink: Int): Map<String, InlineTextContent> {
    val content = HashMap<String, InlineTextContent>()
    for (f in math.formulas) {
        val key = MathKey(f.tex, f.display, ink)
        val list = (MathCache[key] as? Typeset.Laid)?.list ?: continue
        // A line sets a box by its top, its bottom or its middle, and by a
        // baseline only one that hangs nothing under it. So the box is the
        // formula's with as much added above or below as centres it on the
        // line's text, which leaves the formula on the baseline.
        val half = max(list.height.toFloat() * MATH_SCALE - textCentre, list.depth.toFloat() * MATH_SCALE + textCentre)
        val width = list.width.toFloat() * MATH_SCALE
        if (width <= 0f || half <= 0f) continue
        content[inlineId(key)] = InlineTextContent(
            Placeholder(width.em, (2 * half).em, PlaceholderVerticalAlign.TextCenter),
        ) {
            val holder = remember(list) { InlineRendererHolder(list) }
            Canvas(Modifier.fillMaxSize().semantics { contentDescription = f.tex }) {
                val em = size.height / (2 * half)
                drawFormula(holder, em * MATH_SCALE, baseline = (half + textCentre) * em)
            }
        }
    }
    return content
}

/**
 * Writes text, a stretch of a message's text as the parser read it, with
 * each mark in it as its formula: set in the line where it is laid out, and
 * as it was written until then and where it is not TeX. What is copied of
 * the line has the formula as it was written.
 */
internal fun AnnotatedString.Builder.appendWithMath(text: String, math: MathText, ink: Int) {
    var from = 0
    var i = 0
    while (i < text.length) {
        val c = text.codePointAt(i)
        val n = Character.charCount(c)
        val f = math.formula(c)
        if (f != null) {
            append(text, from, i)
            val key = MathKey(f.tex, f.display, ink)
            if (MathCache[key] is Typeset.Laid) appendInlineContent(inlineId(key), f.source) else append(f.source)
            from = i + n
        }
        i += n
    }
    append(text, from, text.length)
}

/** Caches the RaTeXRenderer for an inline DisplayList across draw frames at the same fontPx. */
private class InlineRendererHolder(private val list: DisplayList) {
    private var lastFontPx = Float.NaN
    private var cached: RaTeXRenderer? = null

    fun renderer(fontPx: Float): RaTeXRenderer {
        val r = cached
        if (r != null && lastFontPx == fontPx) return r
        return RaTeXRenderer(list, fontPx) { RaTeXFontLoader.getTypeface(it) }.also {
            lastFontPx = fontPx
            cached = it
        }
    }
}

/** Draws list at fontPx an em, its baseline that far under the top. */
private fun DrawScope.drawFormula(holder: InlineRendererHolder, fontPx: Float, baseline: Float) {
    val renderer = holder.renderer(fontPx)
    translate(top = baseline - renderer.heightPx) {
        drawIntoCanvas { renderer.draw(it.nativeCanvas) }
    }
}

/**
 * A formula on lines of its own: centred, scrolling sideways where it is
 * wider than the message. written, its source, shows while it is laid out,
 * and with what is wrong with it where it is not TeX.
 */
@Composable
internal fun MathBlock(tex: String, style: TextStyle, ink: Int, written: @Composable () -> Unit) {
    val context = LocalContext.current
    val key = MathKey(tex.trim(), true, ink)
    DisposableEffect(key) {
        MathCache.retain(listOf(key))
        onDispose { MathCache.release(listOf(key)) }
    }
    val typeset = MathCache[key]
    LaunchedEffect(key, typeset == null) { if (typeset == null) MathCache.ask(context, key) }
    when (typeset) {
        null -> written()
        is Typeset.Refused -> Column {
            written()
            Text(typeset.why, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
        }
        is Typeset.Laid -> {
            val density = LocalDensity.current
            val fontPx = with(density) { style.fontSize.toPx() } * MATH_SCALE
            val renderer = remember(typeset, fontPx) { RaTeXRenderer(typeset.list, fontPx) { RaTeXFontLoader.getTypeface(it) } }
            Box(
                Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(vertical = 6.dp),
                contentAlignment = Alignment.Center,
            ) {
                Canvas(
                    Modifier
                        .size(with(density) { renderer.widthPx.toDp() }, with(density) { renderer.totalHeightPx.toDp() })
                        .semantics { contentDescription = key.tex },
                ) {
                    drawIntoCanvas { renderer.draw(it.nativeCanvas) }
                }
            }
        }
    }
}
