package dev.ironpark.mako.ui

import dev.ironpark.mako.util.remoteJoin
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.workspace.Json
import java.net.URI
import java.net.URLDecoder

/**
 * What a link in a session's conversation opens. A path, absolute or
 * relative to the session's project, is a file on the session's node,
 * which the app reads from there; a web address on that node's loopback is
 * reached through a tunnel; any other address opens as it is.
 */
sealed interface ChatLink {
    /** An address elsewhere, opened as it is. */
    data class Web(val url: String) : ChatLink

    /** An address on the session node's loopback, at port there. */
    data class Loopback(val url: String, val port: Int) : ChatLink {
        val image: Boolean get() = imageFile(runCatching { URI(url).path }.getOrNull().orEmpty())

        /** The address as port here, which reaches the node's, serves it. */
        fun at(local: Int): String {
            val u = URI(url)
            val host = if (u.host == "localhost" || u.host == "127.0.0.1") u.host else "localhost"
            return URI(u.scheme, u.userInfo, host, local, u.path, u.query, u.fragment).toString()
        }
    }

    /** A file or folder on the session's node; line, when not 0, to open it at. */
    data class File(val path: String, val line: Long = 0, val folder: Boolean = false) : ChatLink
}

private val scheme = Regex("^[A-Za-z][A-Za-z0-9+.-]*:")
private val bareLoopback = Regex("""^(localhost|127(?:\.\d{1,3}){3}|0\.0\.0\.0|\[::1?])(:\d+)?([/?#].*)?$""", RegexOption.IGNORE_CASE)
private val lineSuffix = Regex(""":(\d+)(?::\d+)?$""")
private val lineFragment = Regex("""^L?(\d+)(?:[-:].*)?$""", RegexOption.IGNORE_CASE)
private val windowsDrive = Regex("""^[A-Za-z]:[\\/]""")

/** dest, a link's destination in a message of a session in project. */
internal fun chatLink(dest: String, project: String): ChatLink? {
    // A destination in angle brackets, as CommonMark allows one with spaces.
    val d = dest.trim().removeSurrounding("<", ">").trim()
    if (d.isEmpty() || d.startsWith("#")) return null
    if (bareLoopback.matches(d)) return loopbackLink("http://$d")
    if (!windowsDrive.containsMatchIn(d) && scheme.containsMatchIn(d)) {
        if (d.startsWith("file:", ignoreCase = true)) {
            val uri = runCatching { URI(d) }.getOrNull() ?: return ChatLink.Web(d)
            return fileLink(uri.path ?: return ChatLink.Web(d), uri.fragment, project)
        }
        return loopbackLink(d) ?: pathWithLine(d, project) ?: ChatLink.Web(d)
    }
    val hash = d.indexOf('#')
    val fragment = if (hash >= 0) d.substring(hash + 1) else null
    var path = if (hash >= 0) d.substring(0, hash) else d
    path = path.substringBefore('?')
    path = runCatching { URLDecoder.decode(path.replace("+", "%2B"), "UTF-8") }.getOrDefault(path)
    return fileLink(path, fragment, project)
}

/** A path with a line, as `src/main.go:12`, which looks like a scheme. */
private fun pathWithLine(d: String, project: String): ChatLink? {
    if (!lineSuffix.containsMatchIn(d) || d.contains("://")) return null
    val head = d.substringBefore(':')
    if (head.contains('.') || head.contains('/')) return fileLink(d, null, project)
    return null
}

private fun loopbackLink(d: String): ChatLink.Loopback? {
    val u = runCatching { URI(d) }.getOrNull() ?: return null
    val scheme = u.scheme?.lowercase() ?: return null
    if (scheme !in setOf("http", "https", "ws", "wss")) return null
    val host = u.host ?: return null
    if (!loopbackHost(host)) return null
    val port = if (u.port > 0) u.port else if (scheme == "https" || scheme == "wss") 443 else 80
    return ChatLink.Loopback(d, port)
}

/** Whether host names the machine it is on, as a server there prints it. */
internal fun loopbackHost(host: String): Boolean {
    val h = host.lowercase().trimEnd('.').removePrefix("[").removeSuffix("]")
    if (h == "localhost" || h.endsWith(".localhost")) return true
    if (h == "::1" || h == "::" || h == "0.0.0.0") return true
    val parts = h.split('.')
    return parts.size == 4 && parts[0] == "127" && parts.all { p -> p.toIntOrNull()?.let { it in 0..255 } == true }
}

private fun fileLink(raw: String, fragment: String?, project: String): ChatLink.File? {
    var path = raw
    var line = fragment?.let { lineFragment.matchEntire(it)?.groupValues?.get(1)?.toLongOrNull() } ?: 0L
    lineSuffix.find(path)?.let { m ->
        if (line == 0L) line = m.groupValues[1].toLongOrNull() ?: 0L
        path = path.substring(0, m.range.first)
    }
    if (path.isEmpty()) return null
    val folder = path.endsWith('/') || path.endsWith('\\')
    return ChatLink.File(resolveRemote(project, path), line, folder)
}

/**
 * rel from dir on a node, cleaned, or rel itself when it is absolute
 * there; `~` stays for the node to expand.
 */
internal fun resolveRemote(dir: String, rel: String): String {
    val windows = windowsDrive.containsMatchIn(rel) || (windowsDrive.containsMatchIn(dir) && '/' !in dir)
    val absolute = rel.startsWith("/") || rel.startsWith("~") || windowsDrive.containsMatchIn(rel) || rel.startsWith("\\\\")
    val joined = if (absolute || dir.isEmpty()) rel else remoteJoin(dir, rel)
    return cleanRemote(joined, if (windows) '\\' else '/')
}

/** path with its `.` and `..` resolved, and no trailing separator. */
private fun cleanRemote(path: String, separator: Char): String {
    val lead = when {
        path.startsWith("\\\\") -> "\\\\"
        path.startsWith("/") -> "/"
        else -> ""
    }
    val out = ArrayList<String>()
    for (part in path.removePrefix(lead).split('/', '\\')) {
        when {
            part.isEmpty() || part == "." -> {}
            part == ".." && out.isNotEmpty() && out.last() != ".." && !(out.size == 1 && out[0].endsWith(':')) -> out.removeAt(out.lastIndex)
            part == ".." && lead.isNotEmpty() -> {}
            else -> out += part
        }
    }
    val body = out.joinToString(separator.toString())
    return (lead + body).ifEmpty { lead.ifEmpty { "." } }
}

/**
 * The paths of the images text names, as words of their own, each once:
 * those relative to project resolved against it.
 */
private val imageWord = Regex("""!?\[[^\]\n]*\]\((<[^>\n]+>|[^)\n]+)\)|`([^`\n]+)`|\S+""")

internal fun imageRefs(text: String, project: String, markdown: Boolean = true): List<String> =
    imageWord.findAll(text).mapNotNull { match ->
        // The Markdown renderer places embedded pictures in the paragraph itself.
        if (markdown && match.value.startsWith("![")) return@mapNotNull null
        val raw = match.groups[1]?.value ?: match.groups[2]?.value
            ?: match.value.trimEnd('.', '!', '。').trim('"', '\'', '`', '(', ')', '[', ']', '<', '>', ',', ';')
        if (raw.contains("](") || !imageFile(raw.trimEnd('>').substringBefore('?').substringBefore('#'))) return@mapNotNull null
        (chatLink(raw, project) as? ChatLink.File)?.path
    }.distinct().take(8).toList()

/** Read and view_image carry a literal path in the normalized tool arguments. */
internal fun toolImage(m: ChatMessage, project: String): String? {
    if (m.error || m.pending || m.output) return null
    if (m.kind != "read" && !m.tool.equals("view_image", true) && !m.tool.equals("read", true)) return null
    val args = runCatching { Json.raw(m.text).members() }.getOrNull()
    val path = args?.get("path")?.string() ?: args?.get("file_path")?.string() ?: m.detail
    if (!imageFile(path) || "://" in path) return null
    return resolveRemote(project, path)
}

/** text with word, the first time it is a word of its own, taken out. */
internal fun withoutWord(text: String, word: String): String {
    val words = text.split(Regex("\\s+")).filter { it.isNotEmpty() }.toMutableList()
    val i = words.indexOfFirst { it == word }
    if (i < 0) return text
    words.removeAt(i)
    return if (words.isEmpty()) "" else words.joinToString(" ") + " "
}

/** text with path added as a word of its own, and room to write on after it. */
internal fun withPath(text: String, path: String): String =
    (if (text.isEmpty() || text.last().isWhitespace()) text else "$text ") + path + " "

/** A file's name as a staged file keeps it: a word of its own, without separators. */
internal fun stagedName(name: String): String =
    name.trim().replace(Regex("[\\s/\\\\]+"), "_").trim('_').ifEmpty { "attachment" }

/** A word of a draft that hands the agent a file: one staged on its node, or an image it names. */
internal data class Attachment(val word: String, val path: String, val image: Boolean)

/** The words of a draft that hand the agent files, each once, in order. */
internal fun attachments(text: String, project: String): List<Attachment> = text.split(Regex("\\s+"))
    .filter { it.isNotEmpty() && !it.contains("://") }
    .mapNotNull { word ->
        val bare = word.trim('"', '\'', '`', '(', ')', '[', ']', '<', '>', ',', ';')
        val staged = bare.contains("/mako-drops/") || bare.contains("\\mako-drops\\")
        if (!staged && !imageFile(bare)) null else Attachment(word, resolveRemote(project, bare), imageFile(bare))
    }
    .distinctBy { it.path }

/** Bare document paths need a tap target. Markdown links already have one. */
internal fun documentRefs(text: String, project: String): List<String> =
    documentWords.findAll(text).mapNotNull { match ->
        val path = match.value.trimEnd('.').trim('"', '\'', '`', '(', ')', '[', ']', '<', '>', ',', ';')
        if (path.contains("://") || path.contains("](")) return@mapNotNull null
        if (!path.endsWith(".pdf", true) && webDocumentMime(path) == null) return@mapNotNull null
        (chatLink(path, project) as? ChatLink.File)?.path
    }.distinct().take(8).toList()

private val documentWords = Regex("""\S+""")
