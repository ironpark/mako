package dev.ironpark.mako.ui

import androidx.compose.runtime.Composable
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString

/** What a piece of code is, where it is set apart from the rest by its colour. */
internal enum class Ink { Key, Text, Name, Note, Number }

/** Piece is the run of a line from [start] up to [end] that is set in an ink. */
internal data class Piece(val start: Int, val end: Int, val ink: Ink)

/**
 * Lang is what tells the pieces of a language apart: enough to read it by,
 * not to compile it. What it does not know is left in the text's own ink.
 */
internal class Lang(
    words: String = "", val note: List<String> = emptyList(), val notes: Pair<String, String>? = null,
    /** What a string is between, on one line, or on several for [long]. */
    val quotes: String = "\"'", val long: List<String> = emptyList(),
    /** A name before a colon is one: a key of YAML, or, quoted, of JSON. */
    val keyed: Boolean = false, val anyCase: Boolean = false, val markup: Boolean = false, val calls: Boolean = true,
) {
    val words: Set<String> = words.split(' ').filter { it.isNotEmpty() }.toSet()
}

private const val Shared = "break case catch class const continue default do else enum false finally for if import interface new null return static super switch this throw true try void while"
private val CNotes = "/*" to "*/"
private fun c(words: String, quotes: String = "\"'", long: List<String> = emptyList()) = Lang("$Shared $words", listOf("//"), CNotes, quotes, long)

private val Kotlin = c("abstract as by companion data fun get in init inner internal is it lateinit object open operator out override package private protected public sealed set suspend typealias val var vararg when where constructor annotation inline", long = listOf("\"\"\""))
private val Java = c("abstract assert boolean byte char double extends final float implements instanceof int long native package private protected public record sealed short synchronized throws transient var volatile yield", long = listOf("\"\"\""))
private val Script = c("as async await debugger declare delete export extends from function get in infer instanceof keyof let namespace of private protected public readonly satisfies set type typeof undefined var yield", long = listOf("`"))
private val Go = c("any bool byte chan defer error fallthrough float64 func go goto int int64 map nil package range rune select string struct type uint8 var iota make len append", long = listOf("`"))
private val Rust = c("as async await crate dyn extern fn impl in let loop match mod move mut pub ref self Self struct trait type unsafe use where bool u8 u32 u64 usize i32 i64 str String", quotes = "\"")
private val Clang = c("auto bool char constexpr delete double explicit extern float friend goto inline int long mutable namespace nullptr operator override private protected public register short signed sizeof struct template typedef typename union unsigned using virtual volatile include define ifdef ifndef endif pragma")
private val CSharp = c("abstract as async await base bool byte char decimal delegate double event explicit extern float foreach get in int internal is lock long namespace object out override params private protected public readonly record ref sealed set string struct using var virtual where yield")
private val Swift = c("any as associatedtype async await defer deinit didSet extension fallthrough fileprivate func get guard in init inout internal is let mutating nil open operator override private protocol public repeat rethrows self Self set some struct subscript throws typealias var where", quotes = "\"", long = listOf("\"\"\""))
private val Dart = c("abstract as async await bool covariant double dynamic export extends extension external factory final get implements in int is late library mixin num on operator part required rethrow set String typedef var with yield")
private val Php = Lang("$Shared abstract and array as echo elseif extends final fn foreach function global implements include instanceof isset list match namespace or print private protected public readonly require trait unset use var xor yield", listOf("//", "#"), CNotes)
private val Python = Lang("and as assert async await break class continue def del elif else except False finally for from global if import in is lambda None nonlocal not or pass raise return self True try while with yield match case", listOf("#"), long = listOf("\"\"\"", "'''"))
private val Ruby = Lang("alias and begin break case class def do else elsif end ensure false for if in module next nil not or redo require rescue retry return self super then true undef unless until when while yield attr_reader attr_accessor", listOf("#"))
private val Shell = Lang("if then else elif fi for in do done while until case esac function return exit export local readonly set unset source echo cd true false exec eval trap shift", listOf("#"), calls = false)
private val Sql = Lang("select from where and or not null is in insert into values update set delete create table index view drop alter add column primary key foreign references unique default constraint join left right inner outer on as order by group having limit offset union all distinct case when then else end exists between like begin commit rollback with returning if", listOf("--"), CNotes, quotes = "'\"", anyCase = true)
private val Yaml = Lang("true false null yes no on off", listOf("#"), keyed = true, calls = false)
private val Toml = Lang("true false", listOf("#"), long = listOf("\"\"\"", "'''"), calls = false)
private val Json = Lang("true false null", listOf("//"), CNotes, quotes = "\"", keyed = true, calls = false)
private val Css = Lang("important media import supports keyframes from to and not", notes = CNotes, keyed = true)
private val Markup = Lang(notes = "<!--" to "-->", markup = true)
private val Lua = Lang("and break do else elseif end false for function goto if in local nil not or repeat return then true until while", listOf("--"))
private val Nix = Lang("let in with rec inherit if then else assert true false null import", listOf("#"), CNotes, quotes = "\"", long = listOf("''"))
private val Make = Lang("include ifeq ifneq ifdef ifndef else endif define endef export", listOf("#"), calls = false)

private val Langs: Map<String, Lang> = buildMap {
    fun put(lang: Lang, names: String) = names.split(' ').forEach { put(it, lang) }
    put(Kotlin, "kotlin kt kts gradle groovy scala")
    put(Java, "java")
    put(Script, "javascript typescript js jsx ts tsx mjs cjs mts cts svelte vue")
    put(Go, "go golang mod")
    put(Rust, "rust rs")
    put(Clang, "c h cc cpp cxx hpp hh m mm objc c++ glsl metal wgsl zig")
    put(CSharp, "cs csharp c#")
    put(Swift, "swift")
    put(Dart, "dart")
    put(Php, "php")
    put(Python, "python py pyi starlark bzl")
    put(Ruby, "ruby rb")
    put(Shell, "sh bash zsh shell console fish dockerfile")
    put(Sql, "sql postgres postgresql sqlite mysql")
    put(Yaml, "yaml yml")
    put(Toml, "toml ini conf properties cfg env")
    put(Json, "json jsonc json5 proto-json")
    put(Css, "css scss less")
    put(Markup, "xml html htm svg plist xhtml")
    put(Lua, "lua")
    put(Nix, "nix")
    put(Make, "make makefile mk")
    put(c("message service rpc returns repeated optional oneof package option syntax reserved string bytes int32 int64 uint32 uint64 bool double float map stream"), "proto protobuf")
}

/** The language of a fence's name or a file's; null for one that is not known, whose text stays as it is. */
internal fun langOf(name: String): Lang? {
    val file = name.trim().lowercase().substringAfterLast('/').substringAfterLast('\\')
    return Langs[file] ?: Langs[file.substringAfterLast('.', "")] ?: Langs[file.substringBefore('.')].takeIf { file.startsWith("dockerfile") || file.startsWith("makefile") }
}

/** A line longer than this is a program's, not a person's, and is left as it is. */
private const val LongestLine = 2000

/**
 * Inker finds the pieces of a text's lines, given in their order: what a
 * comment or a string left open goes on into the next.
 */
internal class Inker(private val lang: Lang) {
    /** What ends the comment or string the last line left open, and its ink. */
    private var until: String? = null
    private var open = Ink.Note
    private var inTag = false

    /** Goes on from where [other] is. */
    fun follow(other: Inker) {
        until = other.until
        open = other.open
        inTag = other.inTag
    }

    fun line(s: String): List<Piece> {
        if (s.length > LongestLine) return emptyList()
        val out = ArrayList<Piece>()
        fun add(from: Int, to: Int, ink: Ink) { if (to > from) out += Piece(from, to, ink) }
        /** Takes what goes on to [end], over the line's own if it is not on it; [from] is where it is looked for. */
        fun through(start: Int, from: Int, end: String, ink: Ink): Int {
            val at = s.indexOf(end, from)
            until = if (at < 0) end else null
            open = ink
            val to = if (at < 0) s.length else at + end.length
            add(start, to, ink)
            return to
        }
        var i = until?.let { through(0, 0, it, open) } ?: 0
        while (i < s.length) {
            val ch = s[i]
            val long = lang.long.firstOrNull { s.startsWith(it, i) }
            when {
                lang.notes != null && s.startsWith(lang.notes.first, i) -> i = through(i, i + lang.notes.first.length, lang.notes.second, Ink.Note)
                // A # inside a word, or an address, starts no comment.
                lang.note.any { s.startsWith(it, i) && (it != "#" || i == 0 || s[i - 1].isWhitespace()) && !(it == "//" && i > 0 && s[i - 1] == ':') } -> {
                    add(i, s.length, Ink.Note)
                    i = s.length
                }
                lang.markup && !inTag -> {
                    val at = s.indexOf('<', i)
                    if (at < 0) return out
                    if (at > i) { i = at; continue }
                    var end = i + 1
                    while (end < s.length && (s[end] == '/' || s[end] == '?' || s[end] == '!')) end++
                    val name = end
                    while (end < s.length && (s[end].isLetterOrDigit() || s[end] in ":-_.")) end++
                    if (end > name) {
                        add(name, end, Ink.Key)
                        inTag = true
                    }
                    i = end
                }
                lang.markup && ch == '>' -> { inTag = false; i++ }
                long != null -> i = through(i, i + long.length, long, Ink.Text)
                ch in lang.quotes -> {
                    var end = i + 1
                    while (end < s.length && s[end] != ch) end += if (s[end] == '\\') 2 else 1
                    val closed = end < s.length
                    end = minOf(end + 1, s.length)
                    // One that is never closed is no string, but an apostrophe.
                    if (closed) add(i, end, if (lang.keyed && lang.quotes == "\"" && s.after(end) == ':') Ink.Name else Ink.Text) else end = i + 1
                    i = end
                }
                ch in '0'..'9' -> {
                    var end = i + 1
                    while (end < s.length && (s[end].isLetterOrDigit() || s[end] == '_' || s[end] == '.' && end + 1 < s.length && s[end + 1] in '0'..'9')) end++
                    add(i, end, Ink.Number)
                    i = end
                }
                ch.isLetter() || ch == '_' || ch == '$' || ch == '@' -> {
                    var end = i + 1
                    while (end < s.length && (s[end].isLetterOrDigit() || s[end] == '_' || s[end] == '$' || (lang.keyed || lang.markup) && s[end] in "-.")) end++
                    val word = s.substring(i, end)
                    when {
                        lang.markup -> add(i, end, Ink.Name)
                        lang.keyed && s.getOrNull(end) == ':' && s.substring(0, i).all { it == ' ' || it == '-' || it == '\t' } -> add(i, end, Ink.Name)
                        ch == '@' && end > i + 1 -> add(i, end, Ink.Name)
                        (if (lang.anyCase) word.lowercase() else word) in lang.words && s.getOrNull(i - 1) != '.' -> add(i, end, Ink.Key)
                        lang.calls && s.getOrNull(end) == '(' -> add(i, end, Ink.Name)
                    }
                    i = end
                }
                else -> i++
            }
        }
        return out
    }

    private fun String.after(at: Int): Char? = (at until length).firstOrNull { !this[it].isWhitespace() }?.let { this[it] }
}

/** The colours code is set in, those of the prototype. */
internal class CodeColors(private val of: Map<Ink, Color>) {
    operator fun get(ink: Ink): Color = of.getValue(ink)

    fun line(text: String, pieces: List<Piece>): AnnotatedString =
        if (pieces.isEmpty()) AnnotatedString(text) else buildAnnotatedString { add(text, pieces) }

    fun AnnotatedString.Builder.add(text: String, pieces: List<Piece>) {
        val from = length
        append(text)
        for (p in pieces) addStyle(SpanStyle(color = get(p.ink)), from + p.start, from + p.end)
    }
}

private val LightCode = CodeColors(mapOf(Ink.Key to Color(0xFF5B48C2), Ink.Text to Color(0xFF18794E), Ink.Name to Color(0xFF0B68CB), Ink.Note to Color(0xFF65656D), Ink.Number to Color(0xFFA35200)))
private val DarkCode = CodeColors(mapOf(Ink.Key to Color(0xFFA698FF), Ink.Text to Color(0xFF8BD9B1), Ink.Name to Color(0xFF7FBDFF), Ink.Note to Color(0xFF8D8D96), Ink.Number to Color(0xFFFFC65C)))

internal val codeColors: CodeColors @Composable @ReadOnlyComposable get() = if (LocalMakoDark.current) DarkCode else LightCode

/** A code block over this long is shown without colours, which it would wait for. */
private const val LongestCode = 40_000

/** [code] in the colours of [lang], the text as it is where that is not known. */
internal fun CodeColors.code(code: String, lang: Lang?): AnnotatedString {
    if (lang == null || code.length > LongestCode) return AnnotatedString(code)
    val inker = Inker(lang)
    return buildAnnotatedString {
        code.split('\n').forEachIndexed { i, line ->
            if (i > 0) append('\n')
            add(line, inker.line(line))
        }
    }
}

/**
 * The pieces of a diff's lines, what is taken out read as going on from the
 * old text and what is put in from the new; [mark] gives each line's: '+',
 * '-', '@' where another part of the file starts, or neither.
 */
internal fun inkDiff(lang: Lang, count: Int, mark: (Int) -> Char, text: (Int) -> String): List<List<Piece>> {
    var old = Inker(lang)
    var new = Inker(lang)
    return List(count) { i ->
        when (mark(i)) {
            '-' -> old.line(text(i))
            '+' -> new.line(text(i))
            '@' -> {
                old = Inker(lang)
                new = Inker(lang)
                emptyList()
            }
            else -> new.line(text(i)).also { old.follow(new) }
        }
    }
}
