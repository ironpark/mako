package dev.ironpark.mako.ui

import androidx.compose.animation.AnimatedVisibility
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyListScope
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.MutableState
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.net.NodeProjectFiles
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.workspace.Folder
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.launch

/**
 * OpenDiffs are the changed files unfolded in a list of them, and what was
 * read of each, kept while the list is shown: one that is scrolled away, or
 * folded and unfolded again, is not read twice.
 */
internal class OpenDiffs(private val open: MutableState<List<String>>) {
    private val read = mutableStateMapOf<String, RemoteLoad<Diff>>()

    /** What the files were listed by as each was read: a list asked for again may be of a file changed further. */
    private val listed = HashMap<String, GitChanges>()

    fun isOpen(key: String) = key in open.value
    fun turn(key: String) { open.value = if (key in open.value) open.value - key else open.value + key }
    operator fun get(key: String): RemoteLoad<Diff> = read[key] ?: RemoteLoad.Loading

    /** Reads what is at [key], unless it was as [of] lists it; what it showed is kept until the new comes. */
    suspend fun read(key: String, of: GitChanges, load: suspend () -> Diff) {
        val shown = read[key]
        if (shown is RemoteLoad.Ready && listed[key] === of) return
        listed[key] = of
        read[key] = try {
            RemoteLoad.Ready(load())
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            shown as? RemoteLoad.Ready ?: RemoteLoad.Failed(e.message ?: e.toString())
        }
    }
}

@Composable
internal fun rememberOpenDiffs(vararg inputs: Any?): OpenDiffs {
    val open = rememberSaveable(*inputs) { mutableStateOf(emptyList<String>()) }
    return remember(open) { OpenDiffs(open) }
}

/** changedFiles are the files changed at a folder, each unfolded in its place into what changed in it. */
internal fun LazyListScope.changedFiles(
    mesh: Mesh, at: Folder, changes: GitChanges, open: OpenDiffs, onOpen: (GitFile) -> Unit,
) {
    itemsIndexed(changes.filesList, key = { _, f -> diffKey(at, f) }) { i, f ->
        val key = diffKey(at, f)
        val shown = open.isOpen(key)
        Column(Modifier.animateItem()) {
            ChangedFile(f, shown, Modifier.lineAbove(i > 0, MakoSpace.Gutter)) { open.turn(key) }
            AnimatedVisibility(shown, enter = MakoMotion.cardEnter, exit = MakoMotion.cardExit) {
                suspend fun read() = open.read(key, changes) { NodeProjectFiles(mesh.daemon, at.node).diff(changes.root.ifEmpty { at.path }, f.path, f.from) }
                LaunchedEffect(key, changes) { read() }
                val act = rememberCoroutineScope()
                FileDiff(f, open[key], onOpen = { onOpen(f) }) { act.launch { read() } }
            }
        }
    }
}

private fun diffKey(at: Folder, f: GitFile) = "${at.node}\u0000${at.path}\u0000${f.path}"

/** How many lines of a file's changes are shown under its name; the rest is on a page of its own. */
private const val DIFF_LINES = 160

@Composable
private fun FileDiff(f: GitFile, result: RemoteLoad<Diff>, onOpen: () -> Unit, onRetry: () -> Unit) {
    Column(Modifier.fillMaxWidth().padding(bottom = 8.dp).background(MaterialTheme.colorScheme.surfaceContainerLow).padding(vertical = 4.dp)) {
        when (result) {
            RemoteLoad.Loading -> Note(stringResource(R.string.diff_reading))
            is RemoteLoad.Failed -> Row(Modifier.fillMaxWidth().padding(end = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                Note(result.message, Modifier.weight(1f))
                LinkButton(stringResource(R.string.retry), onRetry)
            }
            is RemoteLoad.Ready -> {
                val diff = result.value
                val lines = remember(diff) { diff.shown() }
                when {
                    diff.binary -> Note(stringResource(R.string.binary_diff))
                    lines.isEmpty() -> Note(stringResource(R.string.diff_empty))
                    else -> DiffLines(remember(lines) { lines.take(DIFF_LINES) }, remember(f.path) { langOf(f.path) })
                }
                if (lines.isNotEmpty()) LinkButton(
                    stringResource(if (lines.size > DIFF_LINES || diff.truncated) R.string.show_all else R.string.view_file), onOpen, Modifier.padding(start = 8.dp), opens = true,
                )
            }
        }
    }
}

@Composable
private fun Note(text: String, modifier: Modifier = Modifier) = Text(
    text, modifier.padding(horizontal = MakoSpace.Gutter, vertical = 8.dp), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint,
)

/** A diff's lines as the app shows them; the place a part of the file starts at is told by its numbers, so only a gap is left for it. */
internal fun Diff.shown(): List<DiffLine> = buildList {
    for (l in linesList) when (l.op) {
        "@" -> if (isNotEmpty()) add(DiffLine('@', "⋯"))
        "-" -> add(DiffLine('-', l.text, l.old))
        "+" -> add(DiffLine('+', l.text, l.new))
        else -> add(DiffLine(' ', l.text, l.new))
    }
}