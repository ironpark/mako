package dev.ironpark.mako.ui

import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.util.LruCache
import android.widget.Toast
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Image
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.gestures.detectTransformGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.OpenInNew
import androidx.compose.material.icons.outlined.Image
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.draw.scale
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.graphics.painter.BitmapPainter
import androidx.compose.ui.graphics.vector.rememberVectorPainter
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntSize
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import com.mikepenz.markdown.model.ImageData
import com.mikepenz.markdown.model.ImageTransformer
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Attach
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.File
import dev.ironpark.mako.v2.SessionInfo
import java.io.ByteArrayOutputStream
import java.net.HttpURLConnection
import java.net.URI
import kotlin.math.max
import kotlin.math.min
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext

/** A thumbnail and the version of the file it is of, "" for one of the web. */
private class Kept(val image: ImageBitmap, val version: String = "")

/** Images read from sessions' nodes, small enough for a thumbnail, by node and path. */
private val thumbnails = object : LruCache<String, Kept>(16 shl 20) {
    override fun sizeOf(key: String, value: Kept) = value.image.width * value.image.height * 4
}
// Markdown may request one image for measurement and again for display.
// Serialize equal keys while bounding the number of large reads in flight.
private val thumbnailLoads = Array(3) { Mutex() }

/** How long a thumbnail's longer side is decoded at, in pixels. */
private const val THUMB_PIXELS = 480

private sealed interface Thumb {
    data object Loading : Thumb
    data class Ready(val image: ImageBitmap) : Thumb
    data object Missing : Thumb
}

/** Which contents of its file a thumbnail is of: its thumbnail is read again once the file has others. */
private val File.version get() = "${modTime.seconds}.${modTime.nanos} $size"

/**
 * The thumbnail of a file on a node. A path can be written again with
 * another picture, so where one is kept it shows at once, and its file is
 * looked at, once for each place that shows it, for whether it changed.
 */
@Composable
private fun rememberThumbnail(files: ProjectFiles, path: String): Thumb {
    val key = files.node + "\u0000" + path
    var thumb by remember(key) { mutableStateOf(thumbnails.get(key)?.let { Thumb.Ready(it.image) } ?: Thumb.Loading) }
    var seen by rememberSaveable(key) { mutableStateOf("") }
    LaunchedEffect(key) {
        if (thumb is Thumb.Ready && seen == thumbnails.get(key)?.version) return@LaunchedEffect
        thumb = try {
            thumbnailLoads[key.hashCode().mod(thumbnailLoads.size)].withLock {
                // Before the picture is read: one written meanwhile is found out the next time.
                val version = files.stat(path).version
                val image = thumbnails.get(key)?.takeIf { it.version == version }?.image ?: run {
                    val file = files.read(path, image = true)
                    if (file.truncated) null else withContext(Dispatchers.Default) {
                        decodeSampled(file.data.toByteArray(), THUMB_PIXELS)?.asImageBitmap()
                    }
                }?.also { thumbnails.put(key, Kept(it, version)) }
                seen = version
                image?.let { Thumb.Ready(it) } ?: Thumb.Missing
            }
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            thumb as? Thumb.Ready ?: Thumb.Missing
        }
    }
    return thumb
}

@Composable
private fun rememberWebThumbnail(url: String): Pair<Thumb, Boolean> {
    val density = LocalDensity.current.density
    val staticBadge = remember(url) { parseShieldsBadgeUrl(url) }
    val key = "web\u0000$url"
    var result by remember(key) {
        val cached = thumbnails.get(key)?.image
        val isBadge = staticBadge != null || url.contains("shields.io", ignoreCase = true) || url.endsWith(".svg", ignoreCase = true)
        mutableStateOf(
            when {
                cached != null -> Thumb.Ready(cached) to isBadge
                staticBadge != null -> {
                    val bmp = renderBadgeBitmap(staticBadge, density).asImageBitmap()
                    thumbnails.put(key, Kept(bmp))
                    Thumb.Ready(bmp) to true
                }
                else -> Thumb.Loading to isBadge
            },
        )
    }
    LaunchedEffect(key) {
        if (result.first !is Thumb.Loading) return@LaunchedEffect
        result = try {
            thumbnailLoads[key.hashCode().mod(thumbnailLoads.size)].withLock {
                thumbnails.get(key)?.let { return@withLock Thumb.Ready(it.image) to result.second }
                val bytes = withContext(Dispatchers.IO) { fetchBounded(url, 4 shl 20) }
                val asText = bytes.take(64 * 1024).toByteArray().toString(Charsets.UTF_8)
                val badge = parseSvgBadge(asText)
                if (badge != null) {
                    val img = withContext(Dispatchers.Default) { renderBadgeBitmap(badge, density).asImageBitmap() }
                    thumbnails.put(key, Kept(img))
                    Thumb.Ready(img) to true
                } else {
                    val img = withContext(Dispatchers.Default) { decodeSampled(bytes, THUMB_PIXELS)?.asImageBitmap() }
                    if (img != null) {
                        thumbnails.put(key, Kept(img))
                        Thumb.Ready(img) to false
                    } else {
                        Thumb.Missing to result.second
                    }
                }
            }
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            Thumb.Missing to result.second
        }
    }
    return result
}

/** Resolve pictures relative to the session, never the phone's filesystem. */
internal class ChatPictures(
    val files: ProjectFiles, val project: String, val open: (String) -> Unit,
) : ImageTransformer {
    @Composable
    override fun transform(link: String): ImageData? {
        val dest = remember(link, project) { chatLink(link, project) } ?: return null
        val uri = LocalUriHandler.current
        val path = (dest as? ChatLink.File)?.path
        val webUrl = (dest as? ChatLink.Web)?.url?.takeIf { it.startsWith("https://", ignoreCase = true) }
        val (thumb, isBadge) = when {
            path != null && imageFile(path) -> rememberThumbnail(files, path) to false
            webUrl != null -> rememberWebThumbnail(webUrl)
            else -> null to false
        }
        val name = baseName(path ?: link)
        val tap = Modifier.clickable { if (path != null) open(path) else uri.openUri(link) }
        return if (thumb is Thumb.Ready) {
            val ratio = (thumb.image.width.toFloat() / thumb.image.height.coerceAtLeast(1)).coerceIn(0.2f, 20f)
            if (isBadge) {
                ImageData(
                    painter = BitmapPainter(thumb.image), contentDescription = name,
                    modifier = tap.heightIn(max = 22.dp).widthIn(max = 240.dp).aspectRatio(ratio),
                    contentScale = ContentScale.Fit,
                )
            } else {
                val shape = RoundedCornerShape(10.dp)
                ImageData(
                    painter = BitmapPainter(thumb.image), contentDescription = name,
                    modifier = tap.widthIn(max = 320.dp).heightIn(max = 320.dp)
                        .border(1.dp, MaterialTheme.colorScheme.outlineVariant, shape).clip(shape)
                        .aspectRatio(ratio),
                    contentScale = ContentScale.Fit,
                )
            }
        } else {
            ImageData(painter = rememberVectorPainter(Icons.Outlined.Image), contentDescription = name,
                modifier = tap.size(if (isBadge) 22.dp else 40.dp), colorFilter = androidx.compose.ui.graphics.ColorFilter.tint(MaterialTheme.colorScheme.primary))
        }
    }
}

@Composable
internal fun MessagePictures(m: ChatMessage, pictures: ChatPictures, modifier: Modifier = Modifier) {
    val (held, named) = remember(m, pictures.project) {
        val project = pictures.project
        val held = m.imagesList.map { resolveRemote(project, it) }.toMutableSet()
        if (m.isTool()) toolImage(m, project)?.let { held.add(it) }
        val named = if (m.isTool()) emptyList() else imageRefs(m.text, project, markdown = m.role != "user").filterNot { it in held }
        held to named
    }
    if (held.isEmpty() && named.isEmpty()) return
    FlowRow(
        modifier.widthIn(max = 320.dp),
        horizontalArrangement = Arrangement.spacedBy(6.dp, if (m.role == "user") Alignment.End else Alignment.Start),
        verticalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        for (path in held + named) {
            RemoteThumbnail(pictures.files, path, named = path !in held, onOpen = { pictures.open(path) })
        }
    }
}

/** An unreadable attachment keeps its name. A speculative plain path stays as text. */
@Composable
internal fun RemoteThumbnail(files: ProjectFiles, path: String, named: Boolean, onOpen: () -> Unit, modifier: Modifier = Modifier) {
    val thumb = rememberThumbnail(files, path)
    val shape = RoundedCornerShape(8.dp)
    val border = BorderStroke(1.dp, MaterialTheme.colorScheme.outlineVariant)
    when (val t = thumb) {
        Thumb.Loading -> Surface(modifier.size(64.dp), shape = shape, border = border, color = MaterialTheme.colorScheme.surfaceContainerLow) {
            Box(contentAlignment = Alignment.Center) { CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp) }
        }
        Thumb.Missing -> if (!named) FileChip(baseName(path), onClick = onOpen, modifier = modifier)
        is Thumb.Ready -> Surface(modifier.clickable(onClick = onOpen), shape = shape, border = border, color = MaterialTheme.colorScheme.surfaceContainerLow) {
            Image(
                t.image, baseName(path),
                Modifier.heightIn(max = 140.dp).widthIn(max = 200.dp).aspectRatio(t.image.width.toFloat() / t.image.height.coerceAtLeast(1)),
                contentScale = ContentScale.Fit,
            )
        }
    }
}

/** FileChip is a file by its name, as an attachment that is not an image shows. */
@Composable
internal fun FileChip(name: String, modifier: Modifier = Modifier, onClick: (() -> Unit)? = null, trailing: @Composable () -> Unit = {}) {
    Surface(
        modifier.let { if (onClick != null) it.clickable(onClick = onClick) else it },
        shape = RoundedCornerShape(8.dp),
        border = BorderStroke(1.dp, MaterialTheme.colorScheme.outlineVariant),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
    ) {
        Row(Modifier.padding(start = 10.dp, end = 4.dp).heightIn(min = 36.dp), verticalAlignment = Alignment.CenterVertically) {
            Icon(if (imageFile(name)) Icons.Outlined.Image else MakoIcons.Attach, null,
                Modifier.size(16.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant)
            Spacer(Modifier.width(6.dp))
            Text(name, Modifier.widthIn(max = 180.dp), style = MaterialTheme.typography.labelMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
            Spacer(Modifier.width(6.dp))
            trailing()
        }
    }
}

/**
 * rememberLinkOpener follows a link in the conversation of session: a
 * path, absolute or relative to its project, in onFile; an address on its
 * node's loopback through a tunnel, an image there previewed here; any
 * other address in the system's handler.
 */
@Composable
internal fun rememberLinkOpener(mesh: Mesh, session: SessionInfo, onFile: (ChatLink.File) -> Unit): (String) -> Unit {
    val context = LocalContext.current
    val resources = LocalResources.current
    val uri = LocalUriHandler.current
    val scope = rememberCoroutineScope()
    val current by rememberUpdatedState(session)
    val file by rememberUpdatedState(onFile)
    var preview by remember { mutableStateOf<String?>(null) }
    var browserTarget by remember { mutableStateOf<BrowserSessionTarget?>(null) }
    preview?.let { url -> ImageUrlDialog(url, onBrowser = { preview = null; uri.openUri(url) }, onDismiss = { preview = null }) }
    browserTarget?.let { target ->
        InAppBrowserDialog(
            target = target,
            onOpenExternal = {
                val url = target.loadUrl
                browserTarget = null
                runCatching { uri.openUri(url) }.onFailure {
                    Toast.makeText(context, R.string.link_open_failed, Toast.LENGTH_SHORT).show()
                }
            },
            onDismiss = { browserTarget = null },
        )
    }
    return remember(context, resources, uri) {
        { dest ->
            val s = current
            when (val link = chatLink(dest, s.project)) {
                null -> {}
                is ChatLink.Web -> {
                    val webImage = link.url.startsWith("https://", ignoreCase = true) &&
                        imageFile(runCatching { URI(link.url).path }.getOrNull().orEmpty())
                    if (webImage) preview = link.url else uri.openUri(link.url)
                }
                is ChatLink.File -> file(link)
                is ChatLink.Loopback -> if (!mesh.canTransfer(s.nodeId)) uri.openUri(link.url) else scope.launch {
                    val local = try {
                        mesh.tunnels.forward(s.nodeId, link.port)
                    } catch (e: CancellationException) {
                        throw e
                    } catch (e: Exception) {
                        Toast.makeText(context, resources.getString(R.string.tunnel_failed, link.port, mesh.nodeName(s.nodeId)) +
                            e.message?.let { "\n$it" }.orEmpty(), Toast.LENGTH_LONG).show()
                        return@launch
                    }
                    if (local != link.port) Toast.makeText(context, resources.getString(R.string.tunnel_other_port, link.port, local), Toast.LENGTH_SHORT).show()
                    val url = link.at(local)
                    if (link.image) preview = url
                    else browserTarget = BrowserSessionTarget(loadUrl = url, displayUrl = link.url, tunneled = true)
                }
            }
        }
    }
}

/** ImageUrlDialog previews the image a tunnel here serves at url. */
@Composable
private fun ImageUrlDialog(url: String, onBrowser: () -> Unit, onDismiss: () -> Unit) {
    val result = remoteLoad(url) {
        withContext(Dispatchers.IO) { decodeSampled(fetch(url), 2048) ?: error("not an image") }.asImageBitmap()
    }
    Dialog(onDismissRequest = onDismiss, properties = DialogProperties(usePlatformDefaultWidth = false)) {
        Surface(Modifier.fillMaxSize()) {
            Column(Modifier.safeDrawingPadding()) {
                Row(Modifier.fillMaxWidth().padding(8.dp), verticalAlignment = Alignment.CenterVertically) {
                    IconButton(onClick = onDismiss) { Icon(MakoIcons.Back, stringResource(R.string.back)) }
                    Text(baseName(runCatching { URI(url).path }.getOrNull().orEmpty()).ifEmpty { url }, Modifier.weight(1f),
                        style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    IconButton(onClick = onBrowser) { Icon(Icons.AutoMirrored.Filled.OpenInNew, stringResource(R.string.open_in_browser)) }
                }
                RemoteContent(result, retry = onBrowser) { image ->
                    ZoomableImage(image, baseName(url))
                }
            }
        }
    }
}

/** Pinch to inspect a screenshot, double-tap to zoom in or reset. */
@Composable
internal fun ZoomableImage(image: ImageBitmap, name: String) {
    var scale by remember(image) { mutableStateOf(1f) }
    var offset by remember(image) { mutableStateOf(Offset.Zero) }
    fun transform(size: IntSize, centroid: Offset, pan: Offset, next: Float) {
        val focus = centroid - Offset(size.width / 2f, size.height / 2f)
        val moved = focus + (offset - focus) * (next / scale) + pan
        // Clamp to the fitted image, excluding the letterboxing around it.
        val fit = minOf(size.width.toFloat() / image.width, size.height.toFloat() / image.height)
        val dx = (image.width * fit * next - size.width).coerceAtLeast(0f) / 2
        val dy = (image.height * fit * next - size.height).coerceAtLeast(0f) / 2
        offset = Offset(moved.x.coerceIn(-dx, dx), moved.y.coerceIn(-dy, dy))
        scale = next
    }
    Box(Modifier.fillMaxSize().clipToBounds()
        .pointerInput(image) {
            detectTapGestures(onDoubleTap = { at ->
                transform(size, at, Offset.Zero, if (scale > 1f) 1f else 2f)
            })
        }
        .pointerInput(image) {
            detectTransformGestures { centroid, pan, zoom, _ ->
                transform(size, centroid, pan, (scale * zoom).coerceIn(1f, 6f))
            }
        }) {
        Image(image, name, Modifier.fillMaxSize().graphicsLayer {
            scaleX = scale
            scaleY = scale
            translationX = offset.x
            translationY = offset.y
        }, contentScale = ContentScale.Fit)
    }
}

/** The body of an explicitly opened image URL, at most 32 MB. */
private fun fetch(url: String): ByteArray = fetchBounded(url, 32 shl 20)

private fun fetchBounded(url: String, maxBytes: Int): ByteArray {
    val conn = URI(url).toURL().openConnection() as HttpURLConnection
    conn.connectTimeout = 10_000
    conn.readTimeout = 20_000
    conn.instanceFollowRedirects = true
    try {
        if (conn.responseCode !in 200..299) error("HTTP ${conn.responseCode}")
        return conn.inputStream.use { input ->
            val out = java.io.ByteArrayOutputStream()
            val buf = ByteArray(64 * 1024)
            while (true) {
                val n = input.read(buf)
                if (n < 0) break
                out.write(buf, 0, n)
                if (out.size() > maxBytes) error("too large")
            }
            out.toByteArray()
        }
    } finally {
        conn.disconnect()
    }
}

/** data decoded as an image whose longer side is about at most pixels long. */
internal fun decodeSampled(data: ByteArray, pixels: Int): Bitmap? {
    if (data.isEmpty()) return null
    val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
    BitmapFactory.decodeByteArray(data, 0, data.size, bounds)
    if (bounds.outWidth <= 0 || bounds.outHeight <= 0) return null
    var sample = 1
    while (maxOf(bounds.outWidth, bounds.outHeight) / (sample * 2) >= pixels) sample *= 2
    return BitmapFactory.decodeByteArray(data, 0, data.size, BitmapFactory.Options().apply { inSampleSize = sample })
}
