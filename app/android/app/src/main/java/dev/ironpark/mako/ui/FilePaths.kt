package dev.ironpark.mako.ui

import dev.ironpark.mako.util.baseName

internal fun matchingFiles(paths: List<String>, query: String): List<String> = paths
    .filter { it.contains(query.trim(), ignoreCase = true) }
    .sortedWith(compareBy<String> { !baseName(it).startsWith(query.trim(), ignoreCase = true) }.thenBy { it.length }.thenBy { it })

internal fun imageFile(path: String): Boolean = path.substringAfterLast('.').lowercase() in
    setOf("png", "jpg", "jpeg", "webp", "gif", "bmp", "avif")

internal fun markdownFile(path: String): Boolean = path.substringAfterLast('.').lowercase() in setOf("md", "markdown", "mdown")

internal fun webDocumentMime(path: String): String? = when (path.substringAfterLast('.', "").lowercase()) {
    "html", "htm" -> "text/html"
    "svg" -> "image/svg+xml"
    else -> null
}
