package dev.ironpark.mako.util

/** The last element of a path, of either kind of separator. */
fun baseName(path: String): String =
    path.trimEnd('/', '\\').substringAfterLast('/').substringAfterLast('\\')

/** Joins a relative [name] onto a remote [root], preserving the root's separator style. */
fun remoteJoin(root: String, name: String): String {
    val separator = if ('\\' in root && '/' !in root) '\\' else '/'
    return root.trimEnd('/', '\\') + separator + name.trimStart('/', '\\').replace('/', separator)
}

/** Returns the parent directory of a remote [path], keeping root prefixes intact. */
fun remoteParent(path: String): String {
    val clean = path.trimEnd('/', '\\')
    val slash = clean.indexOfLast { it == '/' || it == '\\' }
    return when {
        slash == 0 -> clean.take(1)
        slash == 2 && clean.getOrNull(1) == ':' -> clean.take(3)
        slash > 0 -> clean.take(slash)
        else -> path
    }
}

/** Returns [path] relative to [root] using `/` separators, or [path] normalized if outside [root]. */
fun relativeRemote(root: String, path: String): String {
    val base = root.replace('\\', '/').trimEnd('/')
    val full = path.replace('\\', '/')
    return when {
        full.trimEnd('/') == base -> ""
        full.startsWith("$base/") -> full.removePrefix("$base/")
        else -> full
    }
}
