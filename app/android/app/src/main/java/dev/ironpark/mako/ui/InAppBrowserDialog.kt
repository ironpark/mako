package dev.ironpark.mako.ui

import android.annotation.SuppressLint
import android.graphics.Bitmap
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Toast
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowForward
import androidx.compose.material.icons.automirrored.filled.OpenInNew
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.compositionLocalOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.workspace.view
import java.net.URI
import kotlin.math.min
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.launch

/** Returns true only for safe http(s) URLs with a non-empty host. */
internal fun isAllowedBrowserUrl(raw: String): Boolean {
    val trimmed = raw.trim()
    if (trimmed.isEmpty()) return false
    val uri = runCatching { URI(trimmed) }.getOrNull() ?: return false
    val scheme = uri.scheme?.lowercase() ?: return false
    return (scheme == "http" || scheme == "https") && !uri.host.isNullOrBlank()
}

internal data class BrowserSessionTarget(
    val loadUrl: String,
    val displayUrl: String,
    val tunneled: Boolean = false,
)

/** CompositionLocal allowing `browser` UiNodes to open URLs via the enclosing screen's tunnel-aware browser host. */
internal val LocalBlockBrowserOpener = compositionLocalOf<((String) -> Unit)?> { null }

/**
 * Remembers a tunnel-aware in-app browser launcher for [node]. Loopback URLs
 * (`http://localhost:*` / `http://127.0.0.1:*`) are forwarded through Mako's
 * daemon tunnel before loading in [InAppBrowserDialog].
 */
@Composable
internal fun rememberNodeBrowserOpener(mesh: Mesh, node: String): (String) -> Unit {
    val context = LocalContext.current
    val resources = LocalResources.current
    val uri = LocalUriHandler.current
    val scope = rememberCoroutineScope()
    var active by remember(node) { mutableStateOf<BrowserSessionTarget?>(null) }

    active?.let { target ->
        InAppBrowserDialog(
            target = target,
            onOpenExternal = {
                val url = target.loadUrl
                active = null
                runCatching { uri.openUri(url) }.onFailure {
                    Toast.makeText(context, R.string.link_open_failed, Toast.LENGTH_SHORT).show()
                }
            },
            onDismiss = { active = null },
        )
    }

    return remember(mesh, node, context, resources) {
        { rawUrl ->
            if (!isAllowedBrowserUrl(rawUrl)) {
                Toast.makeText(context, R.string.link_open_failed, Toast.LENGTH_SHORT).show()
            } else {
                when (val link = chatLink(rawUrl, "")) {
                    is ChatLink.Loopback -> {
                        if (!mesh.canTransfer(node)) {
                            active = BrowserSessionTarget(rawUrl, rawUrl, tunneled = false)
                        } else {
                            scope.launch {
                                val local = try {
                                    mesh.tunnels.forward(node, link.port)
                                } catch (e: CancellationException) {
                                    throw e
                                } catch (e: Exception) {
                                    Toast.makeText(
                                        context,
                                        resources.getString(R.string.tunnel_failed, link.port, mesh.nodeName(node)) +
                                            e.message?.let { "\n$it" }.orEmpty(),
                                        Toast.LENGTH_LONG,
                                    ).show()
                                    return@launch
                                }
                                active = BrowserSessionTarget(
                                    loadUrl = link.at(local),
                                    displayUrl = rawUrl,
                                    tunneled = true,
                                )
                            }
                        }
                    }
                    else -> active = BrowserSessionTarget(rawUrl, rawUrl, tunneled = false)
                }
            }
        }
    }
}

/**
 * Full-screen interactive in-app WebView browser dialog for live localhost
 * dev-server previews and `browser` UI blocks, restricting navigation strictly
 * to http(s) URLs with file/content access disabled.
 */
@SuppressLint("SetJavaScriptEnabled")
@Composable
internal fun InAppBrowserDialog(
    target: BrowserSessionTarget,
    onOpenExternal: () -> Unit,
    onDismiss: () -> Unit,
) {
    var webView by remember { mutableStateOf<WebView?>(null) }
    var currentUrl by remember(target) { mutableStateOf(target.displayUrl) }
    var title by remember(target) { mutableStateOf("") }
    var progress by remember(target) { mutableIntStateOf(0) }
    var loading by remember(target) { mutableStateOf(true) }
    var canGoBack by remember(target) { mutableStateOf(false) }
    var canGoForward by remember(target) { mutableStateOf(false) }

    DisposableEffect(Unit) {
        onDispose {
            webView?.stopLoading()
            webView?.destroy()
            webView = null
        }
    }

    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false),
    ) {
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.surface) {
            Column(Modifier.fillMaxSize().safeDrawingPadding()) {
                Row(
                    Modifier.fillMaxWidth().heightIn(min = 52.dp).padding(horizontal = 4.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    IconButton(onClick = onDismiss) {
                        Icon(MakoIcons.Close, stringResource(R.string.close))
                    }
                    Column(Modifier.weight(1f)) {
                        Text(
                            title.ifBlank { stringResource(R.string.block_browser_title) },
                            style = MaterialTheme.typography.titleSmall,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                        Text(
                            currentUrl,
                            style = MaterialTheme.typography.labelSmall,
                            fontFamily = MonoFamily,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                    IconButton(enabled = canGoBack, onClick = { webView?.goBack() }) {
                        Icon(MakoIcons.Back, stringResource(R.string.browser_back))
                    }
                    IconButton(enabled = canGoForward, onClick = { webView?.goForward() }) {
                        Icon(Icons.AutoMirrored.Filled.ArrowForward, stringResource(R.string.browser_forward))
                    }
                    IconButton(onClick = { webView?.reload() }) {
                        Icon(MakoIcons.Refresh, stringResource(R.string.browser_reload))
                    }
                    IconButton(onClick = onOpenExternal) {
                        Icon(Icons.AutoMirrored.Filled.OpenInNew, stringResource(R.string.open_in_browser))
                    }
                }
                AnimatedVisibility(visible = loading && progress in 1..99) {
                    LinearProgressIndicator(
                        progress = { (progress / 100f).coerceIn(0f, 1f) },
                        modifier = Modifier.fillMaxWidth(),
                    )
                }
                HorizontalDivider(color = MakoColors.hairline)
                AndroidView(
                    modifier = Modifier.weight(1f).fillMaxWidth(),
                    factory = { ctx ->
                        WebView(ctx).apply {
                            settings.javaScriptEnabled = true
                            settings.domStorageEnabled = true
                            settings.allowFileAccess = false
                            settings.allowContentAccess = false
                            settings.setSupportZoom(true)
                            settings.builtInZoomControls = true
                            settings.displayZoomControls = false
                            settings.useWideViewPort = true
                            settings.loadWithOverviewMode = true
                            webViewClient = object : WebViewClient() {
                                override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                                    val next = request.url?.toString().orEmpty()
                                    return !isAllowedBrowserUrl(next)
                                }

                                override fun onPageStarted(view: WebView, url: String?, favicon: Bitmap?) {
                                    loading = true
                                    if (!url.isNullOrBlank()) {
                                        currentUrl = if (target.tunneled && url == target.loadUrl) target.displayUrl else url
                                    }
                                    canGoBack = view.canGoBack()
                                    canGoForward = view.canGoForward()
                                }

                                override fun onPageFinished(view: WebView, url: String?) {
                                    loading = false
                                    progress = 100
                                    if (!url.isNullOrBlank()) {
                                        currentUrl = if (target.tunneled && url == target.loadUrl) target.displayUrl else url
                                    }
                                    title = view.title.orEmpty()
                                    canGoBack = view.canGoBack()
                                    canGoForward = view.canGoForward()
                                }
                            }
                            webChromeClient = object : WebChromeClient() {
                                override fun onProgressChanged(view: WebView?, newProgress: Int) {
                                    progress = newProgress
                                    loading = newProgress < 100
                                }

                                override fun onReceivedTitle(view: WebView?, newTitle: String?) {
                                    if (!newTitle.isNullOrBlank()) title = newTitle
                                }
                            }
                            loadUrl(target.loadUrl)
                            webView = this
                        }
                    },
                )
            }
        }
    }
}
