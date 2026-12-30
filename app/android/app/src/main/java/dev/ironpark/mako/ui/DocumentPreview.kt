package dev.ironpark.mako.ui

import android.content.Context
import android.graphics.Bitmap
import android.graphics.pdf.PdfRenderer
import android.os.ParcelFileDescriptor
import android.view.ViewGroup.LayoutParams
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Toast
import androidx.compose.foundation.Image
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowLeft
import androidx.compose.material.icons.outlined.ZoomIn
import androidx.compose.material.icons.outlined.ZoomOut
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import dev.ironpark.mako.R
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.util.remoteParent
import dev.ironpark.mako.workspace.view
import java.io.File
import kotlin.math.roundToInt
import kotlin.math.sqrt
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.withContext

private const val PREVIEW_ORIGIN = "https://preview.invalid/"

/** Static documents can embed styles and data images. Only a tapped link may leave the preview. */
@Composable
internal fun WebDocument(text: String, mime: String, path: String, onFile: (ChatLink.File) -> Unit) {
    val openFile by rememberUpdatedState(onFile)
    val uri = LocalUriHandler.current
    key(path, text, mime) {
        AndroidView(
            modifier = Modifier.fillMaxSize(),
            factory = { context ->
                WebView(context).apply {
                    layoutParams = LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.MATCH_PARENT)
                    settings.apply {
                        javaScriptEnabled = false
                        allowFileAccess = false
                        allowContentAccess = false
                        blockNetworkLoads = true
                        builtInZoomControls = true
                        displayZoomControls = false
                        useWideViewPort = true
                        loadWithOverviewMode = true
                    }
                    val document = PREVIEW_ORIGIN + "document"
                    webViewClient = object : WebViewClient() {
                        override fun shouldInterceptRequest(view: WebView, request: WebResourceRequest): WebResourceResponse {
                            if (request.isForMainFrame && request.url.toString() == document) {
                                val html = if (mime == "image/svg+xml") {
                                    """<!doctype html><meta name="viewport" content="width=device-width">
                                        <style>body{margin:0}body>svg{display:block;width:100%;height:auto}</style><body>$text"""
                                } else text
                                return WebResourceResponse("text/html", "UTF-8", html.byteInputStream()).apply {
                                    responseHeaders = mapOf(
                                        "Content-Security-Policy" to "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; base-uri 'none'; form-action 'none'",
                                        "Cache-Control" to "no-store",
                                    )
                                }
                            }
                            return WebResourceResponse("text/plain", "UTF-8", null)
                        }

                        override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                            if (request.url.toString().startsWith("$document#")) return false
                            if (!request.isForMainFrame || !request.hasGesture()) return true
                            val url = request.url.toString()
                            when {
                                url.startsWith(PREVIEW_ORIGIN) -> {
                                    val link = chatLink(url.removePrefix(PREVIEW_ORIGIN), remoteParent(path))
                                    if (link is ChatLink.File) openFile(link)
                                }
                                request.url.scheme == "https" || request.url.scheme == "http" -> try {
                                    uri.openUri(url)
                                } catch (_: IllegalArgumentException) {
                                    Toast.makeText(context, R.string.link_open_failed, Toast.LENGTH_SHORT).show()
                                }
                            }
                            return true
                        }
                    }
                    loadUrl(document)
                }
            },
            onRelease = { it.stopLoading(); it.destroy() },
        )
    }
}

private const val PDF_LIMIT = 64L shl 20

/** PdfRenderer takes ownership of a seekable descriptor. Unlink the temporary file once opened. */
private suspend fun readPdf(context: Context, files: ProjectFiles, path: String, progress: (Int) -> Unit): PdfRenderer {
    val temp = File.createTempFile("preview-", ".pdf", context.cacheDir)
    try {
        temp.outputStream().use { out ->
            var offset = 0L
            val first = files.readPiece(path, offset)
            require(first.size > 0) { context.getString(R.string.pdf_invalid) }
            require(first.size <= PDF_LIMIT) { context.getString(R.string.pdf_too_large) }
            var part = first
            while (true) {
                currentCoroutineContext().ensureActive()
                val end = offset + part.data.size()
                require(part.size == first.size && part.modTime == first.modTime && end <= first.size &&
                    end > offset && part.truncated == (end < first.size)) { context.getString(R.string.document_incomplete) }
                part.data.writeTo(out)
                offset = end
                progress((offset * 100 / first.size).toInt())
                if (!part.truncated) break
                part = files.readPiece(path, offset)
            }
        }
        val descriptor = ParcelFileDescriptor.open(temp, ParcelFileDescriptor.MODE_READ_ONLY)
        return try {
            PdfRenderer(descriptor)
        } catch (e: Exception) {
            descriptor.close()
            throw IllegalArgumentException(context.getString(R.string.pdf_invalid), e)
        }
    } finally {
        temp.delete()
    }
}

@Composable
internal fun PdfPreview(files: ProjectFiles, path: String, refresh: Int, changed: Int, retry: () -> Unit) {
    val context = LocalContext.current
    val invalid = stringResource(R.string.pdf_invalid)
    var result by remember(files, path, refresh, changed) { mutableStateOf<RemoteLoad<PdfRenderer>>(RemoteLoad.Loading) }
    var progress by remember(files, path, refresh, changed) { mutableIntStateOf(0) }
    LaunchedEffect(files, path, refresh, changed) {
        var owned: PdfRenderer? = null
        try {
            val renderer = withContext(Dispatchers.IO) {
                readPdf(context, files, path) { progress = it }.also { owned = it }
            }
            require(renderer.pageCount > 0) { invalid }
            result = RemoteLoad.Ready(renderer)
            awaitCancellation()
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            result = RemoteLoad.Failed(e.message ?: invalid)
        } finally {
            // A native render can still be finishing after its coroutine was cancelled.
            withContext(NonCancellable + Dispatchers.IO) { owned?.let { synchronized(it) { it.close() } } }
        }
    }
    var index by rememberSaveable(path) { mutableIntStateOf(0) }
    var zoom by rememberSaveable(path) { mutableIntStateOf(1) }
    if (result is RemoteLoad.Loading) {
        Column(Modifier.fillMaxSize(), horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.Center) {
            CircularProgressIndicator()
            Text(stringResource(R.string.pdf_loading, progress), Modifier.padding(12.dp))
        }
        return
    }
    RemoteContent(result, retry) { renderer ->
        val count = renderer.pageCount
        val page = index.coerceIn(0, count - 1)
        val label = stringResource(R.string.pdf_page, page + 1, count)
        Column(Modifier.fillMaxSize()) {
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                IconButton(enabled = page > 0, onClick = { index = page - 1 }) {
                    Icon(Icons.AutoMirrored.Filled.KeyboardArrowLeft, stringResource(R.string.pdf_prev))
                }
                Text(label, Modifier.weight(1f), style = MaterialTheme.typography.labelLarge, textAlign = TextAlign.Center)
                IconButton(enabled = page + 1 < count, onClick = { index = page + 1 }) {
                    Icon(MakoIcons.Chevron, stringResource(R.string.pdf_next))
                }
                IconButton(enabled = zoom > 1, onClick = { zoom-- }) {
                    Icon(Icons.Outlined.ZoomOut, stringResource(R.string.graph_zoom_out))
                }
                IconButton(enabled = zoom < 3, onClick = { zoom++ }) {
                    Icon(Icons.Outlined.ZoomIn, stringResource(R.string.graph_zoom_in))
                }
            }
            BoxWithConstraints(Modifier.fillMaxSize()) {
                val width = constraints.maxWidth
                val displayWidth = maxWidth * zoom
                val bitmap = remoteLoad(renderer, page, width, zoom) {
                    withContext(Dispatchers.Default) {
                        synchronized(renderer) {
                            ensureActive()
                            renderer.renderPage(page, width * zoom)
                        }
                    }
                }
                if (bitmap is RemoteLoad.Failed) {
                    Message(stringResource(R.string.pdf_page_failed), bitmap.message, stringResource(R.string.retry), retry)
                    return@BoxWithConstraints
                }
                RemoteContent(bitmap, retry) { image ->
                    key(page) {
                        Box(Modifier.fillMaxSize().verticalScroll(rememberScrollState()).horizontalScroll(rememberScrollState())) {
                            Image(image.asImageBitmap(), label, Modifier.width(displayWidth).aspectRatio(image.width.toFloat() / image.height))
                        }
                    }
                }
            }
        }
    }
}

/** Limit page bitmaps to 5 megapixels even on high density displays. */
private fun PdfRenderer.renderPage(index: Int, targetWidth: Int): Bitmap = openPage(index).use { page ->
    val ratio = page.height.toDouble() / page.width
    val width = minOf(targetWidth, 4096, sqrt(5_000_000 / ratio).toInt(), (8192 / ratio).toInt()).coerceAtLeast(1)
    val height = (width * ratio).roundToInt().coerceIn(1, 8192)
    Bitmap.createBitmap(width, height, Bitmap.Config.ARGB_8888).also {
        it.eraseColor(android.graphics.Color.WHITE)
        page.render(it, null, null, PdfRenderer.Page.RENDER_MODE_FOR_DISPLAY)
    }
}
