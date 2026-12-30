package dev.ironpark.mako

import dev.ironpark.mako.v2.Approval
import org.json.JSONObject

/**
 * Risk is why an approval asks for more than a tap: what allowing it does
 * cannot be taken back from here.
 *
 * It is this app's own reading of the call, for the protocol says nothing of
 * it, and it only ever adds friction: a call it does not recognise is not
 * called safe, it is just not recognised. Nothing may be allowed because of
 * it.
 */
enum class Risk {
    /** Deletes files, or what a server holds. */
    Deletes,

    /** Throws away work Git holds, or rewrites what others have of it. */
    Discards,

    /** Sends something where others see it: a push, a release, a deploy. */
    Publishes,

    /** Runs with the rights of the machine's administrator. */
    Elevates,

    /** Runs what it downloads. */
    RunsDownload,
}

/** What allowing this call does that cannot be taken back; null for what this app does not recognise. */
fun Approval.risk(): Risk? {
    if (questionsCount > 0) return null
    val fields = runCatching { JSONObject(input) }.getOrNull()
    val command = fields?.optString("command").orEmpty()
    return when {
        command.isNotEmpty() -> commandRisk(command)
        kind == "shell" -> commandRisk(detail)
        kind.isEmpty() -> toolRisk(tool)
        else -> null
    }
}

/** A tool of no kind this app knows, as an MCP server's, by the words its name is made of. */
internal fun toolRisk(tool: String): Risk? {
    val words = tool.substringAfterLast("__").replace(Regex("([a-z])([A-Z])"), "$1 $2").lowercase().split(Regex("[^a-z]+"))
    return when {
        words.any { it in setOf("delete", "destroy", "drop", "purge", "wipe") } -> Risk.Deletes
        words.any { it in setOf("publish", "deploy", "release", "merge", "send", "pay") } -> Risk.Publishes
        else -> null
    }
}

/** How deep a command is looked for in another's words, as in sh -c "…". */
private const val MAX_DEPTH = 4

private val SHELLS = setOf("sh", "bash", "zsh", "dash", "ksh", "fish")
private val INTERPRETERS = SHELLS + setOf("python", "python3", "node", "ruby", "perl", "php")
private val WRAPPERS = setOf("env", "nohup", "time", "exec", "command", "builtin", "nice", "stdbuf", "xargs", "then", "do", "else", "if", "while", "!", "{")
private val ELEVATORS = setOf("sudo", "doas", "su", "pkexec", "runas")
private val PACKAGERS = setOf("npm", "pnpm", "yarn", "bun")

/** The gravest thing a shell command does, among all it runs one after another. */
internal fun commandRisk(command: String, depth: Int = 0): Risk? {
    if (depth > MAX_DEPTH) return null
    val found = mutableListOf<Risk>()
    for (pipeline in pipelines(command)) {
        var downloads = false
        for (words in pipeline) {
            val at = programAt(words)
            val name = words.getOrNull(at)?.substringAfterLast('/')?.lowercase() ?: continue
            val args = words.drop(at + 1)
            if (downloads && name in INTERPRETERS) found += Risk.RunsDownload
            if (name == "curl" || name == "wget") downloads = true
            programRisk(name, args, depth)?.let { found += it }
        }
    }
    val sql = Regex("\\b(drop\\s+(table|database|schema)|truncate\\s+table|delete\\s+from)\\b", RegexOption.IGNORE_CASE)
    if (depth == 0 && Regex("\\b(psql|mysql|sqlite3|mariadb|clickhouse|duckdb)\\b").containsMatchIn(command) && sql.containsMatchIn(command)) {
        found += Risk.Deletes
    }
    return found.minByOrNull { it.ordinal }
}

/** Where in words the program is, past what is set for it and what only runs it, with that one's own options. */
private fun programAt(words: List<String>): Int {
    var wrapped = false
    words.forEachIndexed { i, w ->
        when {
            w in WRAPPERS -> wrapped = true
            ASSIGNMENT.matches(w) -> {}
            // An option of what runs it, or an option's number or placeholder, as in xargs -n 1 -I {}.
            wrapped && (w.startsWith("-") || w == "{}" || w.all(Char::isDigit)) -> {}
            else -> return i
        }
    }
    return words.size
}

private val ASSIGNMENT = Regex("[A-Za-z_][A-Za-z0-9_]*=.*", RegexOption.DOT_MATCHES_ALL)

/** The options of ssh that take a word each. */
private const val SSH_VALUED = "BbcDEeFIiJLlmOopQRSWw"

/** What ssh runs on the host it goes to; nothing where it opens a shell there. */
private fun remoteCommand(args: List<String>): List<String> {
    var i = 0
    while (i < args.size && args[i].startsWith("-")) i += if (args[i].length == 2 && args[i][1] in SSH_VALUED) 2 else 1
    return args.drop(i + 1)
}

private fun flag(args: List<String>, short: Char, vararg long: String): Boolean = args.any { a ->
    a in long || (a.length > 1 && a[0] == '-' && a[1] != '-' && short in a.drop(1))
}

private fun programRisk(name: String, args: List<String>, depth: Int): Risk? {
    val plain = args.filterNot { it.startsWith("-") }
    val verb = plain.firstOrNull()?.lowercase().orEmpty()
    fun nested(words: List<String>) = commandRisk(words.joinToString(" ") { if (it.any(Char::isWhitespace)) "'" + it.replace("'", "'\\''") + "'" else it }, depth + 1)
    return when (name) {
        in ELEVATORS -> {
            // What it is asked to do may be graver than that it asks.
            val inner = args.dropWhile { it.startsWith("-") }
            listOfNotNull(nested(inner), Risk.Elevates).minByOrNull { it.ordinal }
        }
        in SHELLS -> args.indexOfFirst { it.startsWith("-") && !it.startsWith("--") && it.endsWith("c") }
            .takeIf { it >= 0 }?.let { args.getOrNull(it + 1) }?.let { commandRisk(it, depth + 1) }
        "eval" -> commandRisk(args.joinToString(" "), depth + 1)
        // Its words are put together again for the shell there, as they are.
        "ssh" -> commandRisk(remoteCommand(args).joinToString(" "), depth + 1)
        "rm" -> Risk.Deletes.takeIf { flag(args, 'r', "--recursive") || flag(args, 'R') || flag(args, 'f', "--force") }
        "shred", "wipefs", "rimraf" -> Risk.Deletes
        "dd" -> Risk.Deletes.takeIf { args.any { it.startsWith("of=") } }
        "find" -> {
            val exec = args.indexOfFirst { it == "-exec" || it == "-execdir" || it == "-ok" }
            if ("-delete" in args) Risk.Deletes else if (exec >= 0) nested(args.drop(exec + 1)) else null
        }
        "rsync" -> Risk.Deletes.takeIf { args.any { it.startsWith("--delete") } }
        "git" -> gitRisk(args)
        "gh" -> when {
            args.any { it == "delete" } -> Risk.Deletes
            verb == "release" || (verb == "pr" && plain.getOrNull(1) in setOf("merge", "create")) -> Risk.Publishes
            else -> null
        }
        in PACKAGERS -> when {
            verb == "publish" || verb == "unpublish" -> Risk.Publishes
            else -> scriptRisk(if (verb == "run") plain.drop(1) else plain)
        }
        "make", "just", "task", "rake" -> scriptRisk(plain)
        "cargo", "poetry", "uv", "hatch", "flit", "mix", "dart", "flutter" -> Risk.Publishes.takeIf { verb == "publish" }
        "twine" -> Risk.Publishes.takeIf { verb == "upload" }
        "gem" -> Risk.Publishes.takeIf { verb == "push" }
        "docker", "podman" -> when (verb) {
            "push" -> Risk.Publishes
            "system", "volume" -> Risk.Deletes.takeIf { "prune" in args || "rm" in args }
            else -> null
        }
        "kubectl", "oc" -> when (verb) {
            "delete", "drain" -> Risk.Deletes
            "apply", "create", "replace", "patch", "scale", "rollout", "set" -> Risk.Publishes
            else -> null
        }
        "terraform", "tofu", "pulumi" -> when (verb) {
            "destroy" -> Risk.Deletes
            "apply", "up" -> Risk.Publishes
            else -> null
        }
        "helm" -> when (verb) {
            "uninstall", "delete" -> Risk.Deletes
            "install", "upgrade", "rollback" -> Risk.Publishes
            else -> null
        }
        "vercel", "netlify", "fly", "flyctl", "wrangler", "firebase", "heroku", "railway", "gcloud", "aws", "az", "fastlane", "eas" -> when {
            args.any { it.startsWith("delete") || it == "destroy" || it == "rm" || it == "terminate-instances" } -> Risk.Deletes
            args.any { it == "deploy" || it == "publish" || it == "release" || it == "submit" || it == "--prod" || it == "up" } -> Risk.Publishes
            else -> null
        }
        else -> if (name.startsWith("mkfs")) Risk.Deletes else null
    }
}

private fun gitRisk(args: List<String>): Risk? {
    // What Git is told before the command: -C and -c take a word each.
    var i = 0
    while (i < args.size && args[i].startsWith("-")) i += if (args[i] == "-C" || args[i] == "-c") 2 else 1
    val rest = args.drop(i + 1)
    return when (args.getOrNull(i)) {
        "push" -> if (flag(rest, 'f', "--force", "--force-with-lease", "--mirror", "--delete") || flag(rest, 'd') || rest.any { it.startsWith("+") || it.startsWith("--force") }) Risk.Discards
        else Risk.Publishes
        "reset" -> Risk.Discards.takeIf { "--hard" in rest }
        "clean" -> Risk.Deletes.takeIf { flag(rest, 'f', "--force") }
        "restore" -> Risk.Discards.takeIf { "--staged" !in rest || "--worktree" in rest }
        "checkout" -> Risk.Discards.takeIf { "--" in rest || "." in rest || flag(rest, 'f', "--force") }
        "branch" -> Risk.Discards.takeIf { flag(rest, 'D') }
        "stash" -> Risk.Discards.takeIf { rest.firstOrNull() == "drop" || rest.firstOrNull() == "clear" }
        "filter-branch", "filter-repo" -> Risk.Discards
        "reflog" -> Risk.Discards.takeIf { "expire" in rest }
        else -> null
    }
}

/** A project's own script, by what it is called. */
private fun scriptRisk(names: List<String>): Risk? =
    Risk.Publishes.takeIf { names.any { Regex("(deploy|publish|release)([:_-].*)?").matches(it.lowercase()) } }

/**
 * A command line as what it runs: the pipelines one after another, each the
 * commands of it, each its words with their quotes taken off. What a shell
 * would make of it further, its expansions, is left as written; a command in
 * $(…) or backquotes, outside single quotes, is one of its own.
 */
internal fun pipelines(line: String): List<List<List<String>>> {
    val out = mutableListOf<List<List<String>>>()
    var pipeline = mutableListOf<List<String>>()
    var words = mutableListOf<String>()
    val word = StringBuilder()
    var inWord = false
    fun endWord() {
        if (inWord) words += word.toString()
        word.clear()
        inWord = false
    }
    fun endCommand() {
        endWord()
        if (words.isNotEmpty()) pipeline += words
        words = mutableListOf()
    }
    fun endPipeline() {
        endCommand()
        if (pipeline.isNotEmpty()) out += pipeline
        pipeline = mutableListOf()
    }
    var i = 0
    var quote = '\u0000'
    // Commands inside others' words, read on their own once the line is.
    val inner = mutableListOf<String>()
    while (i < line.length) {
        val c = line[i]
        val next = line.getOrElse(i + 1) { '\u0000' }
        when {
            quote == '\'' -> if (c == '\'') quote = '\u0000' else word.append(c)
            c == '\\' -> {
                if (next != '\n' && i + 1 < line.length) {
                    word.append(next)
                    inWord = true
                }
                i++
            }
            (c == '$' && next == '(') || c == '`' -> {
                val from = if (c == '`') i + 1 else i + 2
                val to = if (c == '`') line.indexOf('`', from).let { if (it < 0) line.length else it } else closing(line, from)
                inner += line.substring(from.coerceAtMost(to), to)
                inWord = true
                i = to
            }
            quote == '"' -> if (c == '"') quote = '\u0000' else word.append(c)
            c == '\'' || c == '"' -> {
                quote = c
                inWord = true
            }
            c == '#' && !inWord -> {
                while (i + 1 < line.length && line[i + 1] != '\n') i++
            }
            c == '\n' || c == ';' || c == '(' || c == ')' -> endPipeline()
            c == '&' && (next == '>' || line.getOrElse(i - 1) { ' ' } == '>') -> word.append(c)
            c == '&' -> endPipeline()
            c == '|' && next == '|' -> {
                endPipeline()
                i++
            }
            c == '|' -> endCommand()
            c.isWhitespace() -> endWord()
            else -> {
                word.append(c)
                inWord = true
            }
        }
        i++
    }
    endPipeline()
    // Each is shorter than the line it was in, so this ends.
    for (s in inner) out += pipelines(s)
    return out
}

/** Where the parenthesis open before from closes; the line's end where it does not. */
private fun closing(line: String, from: Int): Int {
    var depth = 1
    for (i in from until line.length) {
        if (line[i] == '(') depth++
        if (line[i] == ')' && --depth == 0) return i
    }
    return line.length
}
