package dev.ironpark.mako.ui

import android.content.ClipData
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.text.format.Formatter
import android.widget.Toast
import androidx.compose.foundation.background
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Code
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.produceState
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.platform.ClipEntry
import androidx.compose.ui.platform.LocalClipboard
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.core.content.edit
import com.google.protobuf.Timestamp
import dev.ironpark.mako.R
import dev.ironpark.mako.mako
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.util.relativeRemote
import dev.ironpark.mako.util.remoteParent
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.File as RemoteFile
import java.io.File
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/** How often a file that shows is looked at for a change on disk. */
private const val FILE_CHECK = 2_500L

private data class FilePreview(val file: RemoteFile, val text: String, val bitmap: Bitmap?)
internal data class SourceLine(val text: String, val number: Long, val old: Long = 0, val op: String = "")

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun ProjectFileScreen(
    files: ProjectFiles, root: String, path: String, line: Long,
    diffPath: String, from: String, deleted: Boolean, onBack: () -> Unit,
    onFile: (ChatLink.File) -> Unit = {},
    edits: FileEdits = LocalContext.current.mako.fileEdits,
) {
    var diff by rememberSaveable { mutableStateOf(diffPath.isNotEmpty()) }
    val webMime = webDocumentMime(path)
    val canPreview = webMime != null || markdownFile(path)
    var preview by rememberSaveable(path, line) { mutableStateOf(canPreview && line == 0L) }
    var refresh by remember { mutableIntStateOf(0) }
    // An edit left unsaved is gone on with, here or after the app's end.
    val edit = edits[files.node, path].takeUnless { diff }
    val saving = edits.saving(files.node, path)
    var restored by remember(files, path) { mutableStateOf(false) }
    LaunchedEffect(files, path) {
        edits.restore(files.node, path)
        restored = true
    }
    var editableFile by remember(files, path) { mutableStateOf<FilePreview?>(null) }
    val context = LocalContext.current
    // While it shows, a change on disk, by an agent or an editor, is read
    // again in place.
    var changed by remember { mutableIntStateOf(0) }
    var onDisk by remember(files, path) { mutableStateOf<com.google.protobuf.Timestamp?>(null) }
    val shown by context.mako.foreground.collectAsState()
    LaunchedEffect(path, shown) {
        var seen: com.google.protobuf.Timestamp? = null
        while (shown) {
            try {
                val mod = files.stat(path).modTime
                if (seen != null && mod != seen) changed++
                seen = mod
                onDisk = mod
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
            }
            delay(FILE_CHECK)
        }
    }
    val clipboard = LocalClipboard.current
    val scope = rememberCoroutineScope()
    val uriHandler = LocalUriHandler.current
    Scaffold(topBar = {
        ScreenBar(baseName(path), onBack, note = relativeRemote(root, path)) {
                if (diffPath.isNotEmpty() && !deleted) IconButton(onClick = { diff = !diff }) {
                    Icon(if (diff) MakoIcons.File else MakoIcons.Diff,
                        stringResource(if (diff) R.string.view_file else R.string.view_diff), Modifier.size(20.dp))
                }
                if (!diff && canPreview && edit == null) IconButton(onClick = { preview = !preview }) {
                    Icon(if (preview) Icons.Outlined.Code else MakoIcons.File,
                        stringResource(if (preview) R.string.view_source else if (webMime != null) R.string.preview_document else R.string.preview_markdown), Modifier.size(20.dp))
                }
                if (!diff && !deleted && !imageFile(path) && !path.endsWith(".pdf", ignoreCase = true) && edit == null) {
                    IconButton(enabled = restored && editableFile != null, onClick = {
                        val cur = editableFile ?: return@IconButton
                        editableFile = null // read again after the edit
                        onDisk = null
                        edits.begin(files.node, path, cur.text, cur.file.modTime)
                    }) { Icon(MakoIcons.Edit, stringResource(R.string.edit_file), Modifier.size(20.dp)) }
                }
                if (edit != null) {
                    IconButton(enabled = !saving, onClick = { edits.discard(files.node, path) }) {
                        Icon(MakoIcons.Close, stringResource(R.string.cancel), Modifier.size(20.dp))
                    }
                    IconButton(enabled = !saving, onClick = {
                        scope.launch {
                            try {
                                edits.save(files, path)
                                Toast.makeText(context, R.string.file_saved, Toast.LENGTH_SHORT).show()
                            } catch (e: CancellationException) {
                                throw e
                            } catch (e: Exception) {
                                Toast.makeText(context, e.message.orEmpty().ifBlank { e.javaClass.simpleName }, Toast.LENGTH_LONG).show()
                            }
                        }
                    }) {
                        if (saving) CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                        else Icon(MakoIcons.Check, stringResource(R.string.save))
                    }
                }
                IconButton(onClick = { scope.launch {
                    clipboard.setClipEntry(ClipEntry(ClipData.newPlainText("mako", path)))
                    Toast.makeText(context, R.string.path_copied, Toast.LENGTH_SHORT).show()
                } }) { Icon(MakoIcons.Copy, stringResource(R.string.copy_file_path), Modifier.size(20.dp)) }
                IconButton(onClick = { refresh++ }) { Icon(MakoIcons.Refresh, stringResource(R.string.refresh), Modifier.size(20.dp)) }
            }
    }) { padding ->
        Box(Modifier.fillMaxSize().padding(padding)) {
            if (diff) {
                val result = remoteLoad(files, root, diffPath, from, refresh, quiet = changed) { files.diff(root, diffPath, from) }
                RemoteContent(result, retry = { refresh++ }) { resultDiff ->
                    Column {
                        if (resultDiff.truncated) FileNotice(stringResource(R.string.diff_truncated))
                        when {
                            resultDiff.binary -> Message(stringResource(R.string.binary_diff), stringResource(R.string.binary_diff_body))
                            resultDiff.linesCount == 0 -> Message(stringResource(R.string.diff_empty), stringResource(R.string.diff_empty_body))
                            else -> {
                                val lines = remember(resultDiff) { resultDiff.linesList.map { SourceLine(it.text, it.new, it.old, it.op) } }
                                SourceViewer(lines, langOf(path), diff = true)
                            }
                        }
                    }
                }
            } else if (edit != null) {
                Column(Modifier.fillMaxSize().imePadding()) {
                    if (!saving && onDisk != null && onDisk != edit.base) FileNotice(stringResource(R.string.edit_outdated))
                    OutlinedTextField(
                        value = edit.text,
                        onValueChange = { edits.type(files.node, path, it) },
                        enabled = !saving,
                        textStyle = MaterialTheme.typography.bodySmall.copy(fontFamily = MonoFamily),
                        modifier = Modifier.fillMaxWidth().weight(1f).padding(12.dp),
                    )
                }
            } else if (path.endsWith(".pdf", ignoreCase = true)) {
                PdfPreview(files, path, refresh, changed, retry = { refresh++ })
            } else {
                val image = imageFile(path)
                val result = remoteLoad(files, path, refresh, quiet = changed) {
                    val file = if (webMime != null) files.read(path, maxBytes = 4L shl 20) else files.read(path, image)
                    withContext(Dispatchers.Default) {
                        FilePreview(file, if (image) "" else file.data.toStringUtf8(), if (image && !file.truncated) decodePreview(file.data.toByteArray()) else null)
                    }
                }
                RemoteContent(result, retry = { refresh++ }) { opened ->
                    SideEffect {
                        editableFile = if (!image && !opened.file.binary && !opened.file.truncated && opened.file.hasModTime()) opened else null
                    }
                    Column(Modifier.fillMaxSize()) {
                        Text(dotted(Formatter.formatShortFileSize(context, opened.file.size), if (opened.file.hasModTime()) ago(opened.file.modTime.millis()) else ""),
                            Modifier.padding(horizontal = 12.dp, vertical = 6.dp), style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant)
                        if (opened.file.truncated) FileNotice(stringResource(if (image) R.string.image_too_large else R.string.file_truncated))
                        when {
                            image && opened.bitmap != null -> ZoomableImage(opened.bitmap.asImageBitmap(), baseName(path))
                            image -> Message(stringResource(R.string.image_unavailable), stringResource(R.string.image_unavailable_body))
                            opened.file.binary -> Message(stringResource(R.string.binary_file), stringResource(R.string.binary_file_body))
                            opened.text.isEmpty() -> Message(stringResource(R.string.file_empty), baseName(path))
                            preview && webMime != null && !opened.file.truncated -> WebDocument(opened.text, webMime, path, onFile)
                            preview && webMime == null -> SelectionContainer {
                                val pictures = remember(files, path) {
                                    ChatPictures(files, remoteParent(path)) { imgPath ->
                                        onFile(ChatLink.File(imgPath))
                                    }
                                }
                                LazyColumn(contentPadding = PaddingValues(12.dp)) {
                                    // A link elsewhere in the project is a path from this file's folder.
                                    item { MarkdownMessage(opened.text, images = pictures, onLink = { dest ->
                                        when (val link = chatLink(dest, remoteParent(path))) {
                                            null -> {}
                                            is ChatLink.File -> onFile(link)
                                            is ChatLink.Web -> uriHandler.openUri(link.url)
                                            is ChatLink.Loopback -> uriHandler.openUri(link.url)
                                        }
                                    }) }
                                }
                            }
                            else -> {
                                val lines = remember(opened.text) { opened.text.lines().mapIndexed { index, text -> SourceLine(text, index + 1L) } }
                                if (line > lines.size && opened.file.truncated) FileNotice(stringResource(R.string.file_line_not_loaded))
                                SourceViewer(lines, langOf(path), initialLine = line)
                            }
                        }
                    }
                }
            }
        }
    }
}

/** Shared horizontal scrolling keeps line numbers and diff columns aligned. */
@Composable
internal fun SourceViewer(lines: List<SourceLine>, lang: Lang? = null, diff: Boolean = false, initialLine: Long = 0) {
    val list = rememberLazyListState()
    val style = MaterialTheme.typography.bodySmall.copy(fontFamily = MonoFamily)
    val measurer = rememberTextMeasurer()
    val density = LocalDensity.current
    val columns = remember(lines) { lines.maxOfOrNull { it.text.length }?.coerceAtMost(240) ?: 0 }
    val letter = measurer.measure("M", style).size.width
    val put = MakoColors.statusFill(StatusColors.Good)
    val out = MakoColors.statusFill(StatusColors.Error)
    val ink = codeColors
    // Read off the screen's thread; the text stands without its colours until then.
    val pieces by produceState<List<List<Piece>>>(emptyList(), lines, lang) {
        value = if (lang == null) emptyList() else withContext(Dispatchers.Default) {
            inkDiff(lang, lines.size, { lines[it].op.firstOrNull() ?: ' ' }, { lines[it].text })
        }
    }
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    LaunchedEffect(lines, initialLine) {
        if (initialLine > 0 && lines.isNotEmpty()) list.scrollToItem((initialLine - 1).coerceIn(0, lines.lastIndex.toLong()).toInt())
    }
    BoxWithConstraints(Modifier.fillMaxSize()) {
        val width = maxOf(maxWidth, with(density) { (columns * letter).toDp() } + if (diff) 128.dp else 64.dp)
        SelectionContainer {
            Box(Modifier.fillMaxSize().horizontalScroll(rememberScrollState())) {
                LazyColumn(state = list, modifier = Modifier.width(width).fillMaxHeight(), contentPadding = PaddingValues(top = 8.dp, bottom = 24.dp)) {
                    itemsIndexed(lines) { i, row ->
                        val background = when {
                            row.op == "+" -> put.copy(alpha = 0.13f)
                            row.op == "-" -> out.copy(alpha = 0.11f)
                            row.op == "@" -> MaterialTheme.colorScheme.surfaceContainerHigh
                            initialLine > 0 && row.number == initialLine -> MaterialTheme.colorScheme.secondaryContainer
                            else -> Color.Transparent
                        }
                        Row(Modifier.fillMaxWidth().background(background).padding(vertical = 2.dp)) {
                            if (diff) Text(row.old.takeIf { it > 0 }?.toString().orEmpty(), Modifier.width(44.dp).padding(end = 6.dp), style = style, color = muted, textAlign = TextAlign.End)
                            Text(row.number.takeIf { it > 0 }?.toString().orEmpty(), Modifier.width(44.dp).padding(end = 6.dp), style = style, color = muted, textAlign = TextAlign.End)
                            if (diff && row.op != "@") Text(
                                row.op, Modifier.width(16.dp), style = style,
                                color = MakoColors.statusInk(if (row.op == "-") StatusColors.Error else StatusColors.Good),
                            )
                            Text(
                                remember(row, pieces, ink) { ink.line(row.text, pieces.getOrNull(i).orEmpty()) }, Modifier.weight(1f).padding(end = 8.dp), style = style, softWrap = false,
                                color = if (row.op == "@") MakoColors.faint else MaterialTheme.colorScheme.onSurface,
                            )
                        }
                    }
                }
            }
        }
    }
}

private fun decodePreview(data: ByteArray): Bitmap? {
    if (data.isEmpty()) return null
    val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
    BitmapFactory.decodeByteArray(data, 0, data.size, bounds)
    var sample = 1
    while (maxOf(bounds.outWidth, bounds.outHeight) / sample > 2048) sample *= 2
    return BitmapFactory.decodeByteArray(data, 0, data.size, BitmapFactory.Options().apply { inSampleSize = sample })
}
