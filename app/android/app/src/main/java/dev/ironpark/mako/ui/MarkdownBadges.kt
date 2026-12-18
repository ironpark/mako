package dev.ironpark.mako.ui

import android.graphics.Bitmap
import android.graphics.Canvas
import android.graphics.Paint
import android.graphics.RectF
import android.graphics.Typeface
import java.net.URI
import java.net.URLDecoder

/** Parsed flat pill badge (e.g. Shields.io or GitHub Actions SVG badge). */
internal data class BadgeSpec(
    val label: String,
    val value: String,
    val colorArgb: Int,
    val labelColorArgb: Int = 0xFF555555.toInt(),
)

private val NAMED_BADGE_COLORS = mapOf(
    "brightgreen" to 0xFF44CC11.toInt(),
    "green" to 0xFF97CA00.toInt(),
    "yellowgreen" to 0xFFA4A61D.toInt(),
    "yellow" to 0xFFDFB317.toInt(),
    "orange" to 0xFFFE7D37.toInt(),
    "red" to 0xFFE05D44.toInt(),
    "blue" to 0xFF007EC6.toInt(),
    "lightgrey" to 0xFF9F9F9F.toInt(),
    "lightgray" to 0xFF9F9F9F.toInt(),
    "grey" to 0xFF555555.toInt(),
    "gray" to 0xFF555555.toInt(),
    "blueviolet" to 0xFF8A2BE2.toInt(),
    "success" to 0xFF44CC11.toInt(),
    "important" to 0xFFFE7D37.toInt(),
    "critical" to 0xFFE05D44.toInt(),
    "informational" to 0xFF007EC6.toInt(),
    "inactive" to 0xFF9F9F9F.toInt(),
)

internal fun parseBadgeColor(raw: String, fallback: Int = 0xFF007EC6.toInt()): Int {
    val clean = raw.trim().removePrefix("#").lowercase()
    if (clean.isEmpty()) return fallback
    NAMED_BADGE_COLORS[clean]?.let { return it }
    val hex = when (clean.length) {
        3 -> buildString { clean.forEach { append(it); append(it) } }
        6 -> clean
        else -> return fallback
    }
    val rgb = hex.toIntOrNull(16) ?: return fallback
    return (0xFF shl 24) or rgb
}

private fun decodeShieldsSegment(segment: String): String {
    val urlDecoded = runCatching { URLDecoder.decode(segment, "UTF-8") }.getOrDefault(segment)
    val sb = StringBuilder(urlDecoded.length)
    var i = 0
    while (i < urlDecoded.length) {
        val c = urlDecoded[i]
        val next = urlDecoded.getOrNull(i + 1)
        when {
            c == '-' && next == '-' -> { sb.append('-'); i += 2 }
            c == '_' && next == '_' -> { sb.append('_'); i += 2 }
            c == '_' -> { sb.append(' '); i++ }
            else -> { sb.append(c); i++ }
        }
    }
    return sb.toString().trim()
}

private fun splitShieldsPath(body: String): List<String> {
    val parts = mutableListOf<String>()
    val cur = StringBuilder()
    var i = 0
    while (i < body.length) {
        val c = body[i]
        val next = body.getOrNull(i + 1)
        if (c == '-' && next == '-') {
            cur.append("--")
            i += 2
        } else if (c == '-') {
            parts += cur.toString()
            cur.clear()
            i++
        } else {
            cur.append(c)
            i++
        }
    }
    parts += cur.toString()
    return parts
}

private fun parseQueryParams(rawQuery: String?): Map<String, String> {
    if (rawQuery.isNullOrBlank()) return emptyMap()
    val out = HashMap<String, String>()
    for (pair in rawQuery.split('&')) {
        val eq = pair.indexOf('=')
        if (eq > 0) {
            val k = runCatching { URLDecoder.decode(pair.substring(0, eq), "UTF-8") }.getOrDefault(pair.substring(0, eq))
            val v = runCatching { URLDecoder.decode(pair.substring(eq + 1), "UTF-8") }.getOrDefault(pair.substring(eq + 1))
            out[k.lowercase()] = v
        }
    }
    return out
}

/**
 * Parses static `img.shields.io/badge/...` URLs into a [BadgeSpec] without
 * requiring a network roundtrip.
 */
internal fun parseShieldsBadgeUrl(url: String): BadgeSpec? {
    val uri = runCatching { URI(url.trim()) }.getOrNull() ?: return null
    val host = uri.host?.lowercase() ?: return null
    if (host != "img.shields.io" && !host.endsWith(".shields.io")) return null
    val path = uri.rawPath.orEmpty()
    if (!path.startsWith("/badge/")) return null
    val body = path.removePrefix("/badge/").removeSuffix(".svg")
    if (body.isEmpty()) return null
    val query = parseQueryParams(uri.rawQuery)
    val parts = splitShieldsPath(body)
    val (label, value, colorStr) = when {
        parts.size >= 3 -> Triple(
            decodeShieldsSegment(parts[0]),
            decodeShieldsSegment(parts.subList(1, parts.size - 1).joinToString("-")),
            parts.last(),
        )
        parts.size == 2 -> Triple("", decodeShieldsSegment(parts[0]), parts[1])
        else -> return null
    }
    val finalLabel = query["label"] ?: label
    val finalColor = parseBadgeColor(query["color"] ?: colorStr)
    val labelColor = parseBadgeColor(query["labelcolor"].orEmpty(), fallback = 0xFF555555.toInt())
    if (finalLabel.isBlank() && value.isBlank()) return null
    return BadgeSpec(finalLabel, value, finalColor, labelColor)
}

private val SVG_TITLE_RE = Regex("""<title[^>]*>([^<]+)</title>""", RegexOption.IGNORE_CASE)
private val SVG_TEXT_RE = Regex("""<text\b[^>]*>([^<]+)</text>""", RegexOption.IGNORE_CASE)
private val SVG_FILL_RE = Regex("""fill=["'](#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6}))["']""")

private fun unescapeXml(s: String): String = s
    .replace("&amp;", "&")
    .replace("&lt;", "<")
    .replace("&gt;", ">")
    .replace("&quot;", "\"")
    .replace("&#39;", "'")
    .replace("&apos;", "'")
    .trim()

/**
 * Extracts a [BadgeSpec] from a fetched badge SVG document (e.g., dynamic
 * Shields.io, GitHub Actions workflow status, Go Reference, Codecov).
 */
internal fun parseSvgBadge(svgText: String): BadgeSpec? {
    val trimmed = svgText.trimStart()
    if (!trimmed.startsWith("<svg", ignoreCase = true) && !trimmed.startsWith("<?xml", ignoreCase = true)) {
        return null
    }
    if (!trimmed.contains("<svg", ignoreCase = true)) return null

    // Prefer non-neutral accent fills for the value side.
    val fills = SVG_FILL_RE.findAll(trimmed)
        .map { it.groupValues[1].lowercase() }
        .filter { it !in setOf("#fff", "#ffffff", "#000", "#000000", "#010101", "#555", "#555555") }
        .toList()
    val accent = fills.firstOrNull()?.let { parseBadgeColor(it) } ?: 0xFF007EC6.toInt()

    // Try <title> first ("label: value").
    SVG_TITLE_RE.find(trimmed)?.groupValues?.getOrNull(1)?.let(::unescapeXml)?.let { title ->
        val sep = title.indexOf(':')
        if (sep in 1 until title.length - 1) {
            val l = title.substring(0, sep).trim()
            val v = title.substring(sep + 1).trim()
            if (l.isNotEmpty() && v.isNotEmpty()) {
                return BadgeSpec(l, v, accent)
            }
        }
    }

    // Fallback to distinct <text> runs (Shields duplicates each text once for drop shadow).
    val texts = SVG_TEXT_RE.findAll(trimmed)
        .map { unescapeXml(it.groupValues[1]) }
        .filter { it.isNotEmpty() }
        .distinct()
        .toList()
    return when {
        texts.size >= 2 -> BadgeSpec(texts[0], texts[1], accent)
        texts.size == 1 -> BadgeSpec("", texts[0], accent)
        else -> null
    }
}

/**
 * Renders a crisp pill-style [BadgeSpec] to an Android [Bitmap] so Markdown
 * badges display reliably inline without requiring an SVG engine or network CDN.
 */
internal fun renderBadgeBitmap(spec: BadgeSpec, density: Float = 2.5f): Bitmap {
    val scale = density.coerceIn(1.5f, 4f)
    val heightPx = (22f * scale).toInt()
    val padH = 7f * scale
    val radius = 4f * scale

    val textPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = 0xFFFFFFFF.toInt()
        textSize = 11f * scale
        typeface = Typeface.create(Typeface.SANS_SERIF, Typeface.BOLD)
    }
    val labelPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = 0xFFFFFFFF.toInt()
        textSize = 11f * scale
        typeface = Typeface.create(Typeface.SANS_SERIF, Typeface.NORMAL)
    }

    val hasLabel = spec.label.isNotBlank()
    val hasValue = spec.value.isNotBlank()
    val labelW = if (hasLabel) labelPaint.measureText(spec.label) + padH * 2f else 0f
    val valueW = if (hasValue) textPaint.measureText(spec.value) + padH * 2f else 0f
    val totalW = (labelW + valueW).toInt().coerceAtLeast((36f * scale).toInt())

    val bmp = Bitmap.createBitmap(totalW, heightPx, Bitmap.Config.ARGB_8888)
    val canvas = Canvas(bmp)
    val bgPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    val fullRect = RectF(0f, 0f, totalW.toFloat(), heightPx.toFloat())

    if (hasLabel && hasValue) {
        // Draw full pill in value color, then clip left half in label color.
        bgPaint.color = spec.colorArgb
        canvas.drawRoundRect(fullRect, radius, radius, bgPaint)
        canvas.save()
        canvas.clipRect(0f, 0f, labelW, heightPx.toFloat())
        bgPaint.color = spec.labelColorArgb
        canvas.drawRoundRect(fullRect, radius, radius, bgPaint)
        canvas.restore()
    } else {
        bgPaint.color = if (hasValue) spec.colorArgb else spec.labelColorArgb
        canvas.drawRoundRect(fullRect, radius, radius, bgPaint)
    }

    val fm = textPaint.fontMetrics
    val baseline = (heightPx - fm.ascent - fm.descent) / 2f
    if (hasLabel) {
        canvas.drawText(spec.label, padH, baseline, labelPaint)
    }
    if (hasValue) {
        canvas.drawText(spec.value, labelW + padH, baseline, textPaint)
    }
    return bmp
}
