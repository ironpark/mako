package dev.ironpark.mako.ui

import android.content.Intent
import android.net.Uri
import android.provider.Settings
import android.text.format.Formatter
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.unit.dp
import androidx.core.content.FileProvider
import dev.ironpark.mako.BuildConfig
import dev.ironpark.mako.R
import dev.ironpark.mako.net.AppUpdates
import dev.ironpark.mako.net.LATEST_RELEASE_PAGE
import java.io.File
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.launch

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun UpdatesScreen(updates: AppUpdates, onBack: () -> Unit) {
    val context = LocalContext.current
    val uri = LocalUriHandler.current
    val scope = rememberCoroutineScope()
    val installFailed = stringResource(R.string.update_install_failed)
    val downloadFailed = stringResource(R.string.update_download_failed)
    var refresh by remember { mutableIntStateOf(0) }
    var downloading by remember { mutableStateOf(false) }
    var progress by remember { mutableFloatStateOf(0f) }
    var apkPath by rememberSaveable { mutableStateOf("") }
    var apkVersion by rememberSaveable { mutableStateOf("") }
    var error by remember { mutableStateOf("") }
    val release = remoteLoad(updates, refresh) { updates.latest() }

    fun install() {
        val file = File(apkPath)
        if (!file.isFile) { apkPath = ""; return }
        runCatching {
            val content = FileProvider.getUriForFile(context, "${context.packageName}.updates", file)
            context.startActivity(Intent(Intent.ACTION_VIEW).setDataAndType(content, "application/vnd.android.package-archive")
                .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION))
        }.onFailure { error = it.message ?: installFailed }
    }
    val allowInstall = rememberLauncherForActivityResult(ActivityResultContracts.StartActivityForResult()) {
        if (context.packageManager.canRequestPackageInstalls()) install()
    }

    Scaffold(topBar = {
        TopAppBar(title = { Text(stringResource(R.string.app_updates)) }, navigationIcon = {
            IconButton(onClick = onBack) { Icon(MakoIcons.Back, stringResource(R.string.back)) }
        }, actions = {
            IconButton(enabled = !downloading && release !is RemoteLoad.Loading, onClick = { apkPath = ""; error = ""; refresh++ }) {
                Icon(MakoIcons.Refresh, stringResource(R.string.check_updates))
            }
        })
    }) { padding ->
        Box(Modifier.fillMaxSize().padding(padding)) {
            // A check that fails leaves the browser as the way to a newer build:
            // an installed build whose check is broken cannot fix itself.
            RemoteContent(
                release, retry = { refresh++ },
                secondary = stringResource(R.string.github_release), onSecondary = { uri.openUri(LATEST_RELEASE_PAGE) },
            ) { latest ->
                Column(Modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(bottom = 16.dp)) {
                    UpdateSummary {
                        val newer = latest?.newerThan(BuildConfig.VERSION_NAME) == true
                        val title = if (latest == null) stringResource(R.string.no_android_release)
                            else stringResource(if (newer) R.string.update_available else R.string.app_up_to_date, latest.version)
                        Text(title, style = MaterialTheme.typography.titleMedium)
                        Text(stringResource(R.string.current_version, BuildConfig.VERSION_NAME),
                            style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                        if (latest != null && newer) {
                            if (downloading) {
                                LinearProgressIndicator(progress = { progress }, modifier = Modifier.fillMaxWidth())
                                Text(stringResource(R.string.update_downloading, (progress * 100).toInt()), style = MaterialTheme.typography.bodySmall)
                            }
                            if (error.isNotEmpty()) Text(error, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
                            if (apkPath.isNotEmpty() && apkVersion == latest.version && File(apkPath).isFile) Button(modifier = Modifier.fillMaxWidth(), onClick = {
                                error = ""
                                if (context.packageManager.canRequestPackageInstalls()) install()
                                else allowInstall.launch(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:${context.packageName}")))
                            }) { Text(stringResource(R.string.install_update)) }
                            else Button(modifier = Modifier.fillMaxWidth(), enabled = !downloading, onClick = {
                                downloading = true
                                error = ""
                                progress = 0f
                                scope.launch {
                                    try { apkPath = updates.download(latest) { progress = it }.path; apkVersion = latest.version }
                                    catch (e: CancellationException) { throw e }
                                    catch (e: Exception) { error = e.message ?: downloadFailed }
                                    finally { downloading = false }
                                }
                            }) {
                                Text(stringResource(R.string.download_update))
                                Spacer(Modifier.width(10.dp))
                                Text(Formatter.formatShortFileSize(context, latest.size), style = MaterialTheme.typography.labelMedium)
                            }
                        }
                    }
                    if (latest != null) {
                        if (latest.notes.isNotBlank()) {
                            Section(stringResource(R.string.release_notes)) {
                                Column(Modifier.fillMaxWidth().padding(16.dp)) {
                                    MarkdownMessage(latest.notes.take(12_000))
                                }
                            }
                        }
                        TextButton(onClick = { uri.openUri(latest.page) }, modifier = Modifier.padding(horizontal = 12.dp)) {
                            Text(stringResource(R.string.github_release))
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun UpdateSummary(content: @Composable ColumnScope.() -> Unit) {
    Section("") {
        Column(
            Modifier.fillMaxWidth().padding(18.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp),
            content = content,
        )
    }
}
