package dev.ironpark.mako.ui

import android.Manifest
import android.app.NotificationManager
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.provider.Settings
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.ScrollState
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.outlined.Analytics
import androidx.compose.material.icons.outlined.DarkMode
import androidx.compose.material.icons.outlined.Notifications
import androidx.compose.material.icons.outlined.Schedule
import androidx.compose.material.icons.outlined.SystemUpdate
import androidx.compose.material.icons.outlined.Tune
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.State
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.unit.dp
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.lifecycle.compose.LocalLifecycleOwner
import dev.ironpark.mako.BuildConfig
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.NotificationPreferences
import dev.ironpark.mako.R
import dev.ironpark.mako.ThemeMode
import dev.ironpark.mako.ToolActivityLevel
import dev.ironpark.mako.hasSessionRoute
import dev.ironpark.mako.mako
import kotlinx.coroutines.launch

/** SettingsScreen is the root's last tab: what the agents used and what they do by themselves, then how this app looks and tells of them. */
@Composable
internal fun SettingsScreen(
    mesh: Mesh, scroll: ScrollState = rememberScrollState(),
    onUsage: (node: String) -> Unit, onRoutines: (node: String) -> Unit, onNotifications: () -> Unit, onUpdates: () -> Unit,
) {
    val app = LocalContext.current.mako
    val options by app.notificationPreferences.options.collectAsState()
    val uiOptions by app.uiPreferences.options.collectAsState()
    val allowed by rememberNotificationAccess()
    var pickTheme by remember { mutableStateOf(false) }
    var pickActivity by remember { mutableStateOf(false) }
    val summary = when {
        !options.enabled || !(options.approvals || options.waiting || options.done) -> R.string.notifications_off
        !allowed -> R.string.notifications_blocked
        else -> R.string.notification_settings_summary
    }
    val nodes by mesh.nodes.collectAsState()
    Column(Modifier.fillMaxSize().verticalScroll(scroll).padding(bottom = MakoSpace.UnderBar)) {
        if (nodes.any { it.hasSessionRoute() }) {
            ListHeading(stringResource(R.string.settings_agents))
            ActionRow(Icons.Outlined.Analytics, stringResource(R.string.account_usage), stringResource(R.string.account_usage_note), opens = true) { onUsage("") }
            ActionRow(Icons.Outlined.Schedule, stringResource(R.string.routines), stringResource(R.string.routines_note), opens = true) { onRoutines("") }
        }
        ListHeading(stringResource(R.string.settings_app))
        ActionRow(Icons.Outlined.Notifications, stringResource(R.string.notification_settings), stringResource(summary), opens = true, onClick = onNotifications)
        ActionRow(Icons.Outlined.DarkMode, stringResource(R.string.settings_theme), stringResource(themeLabelRes(uiOptions.theme))) { pickTheme = true }
        ActionRow(Icons.Outlined.Tune, stringResource(R.string.settings_tool_activity), stringResource(toolActivityLabelRes(uiOptions.toolActivity))) { pickActivity = true }
        ActionRow(Icons.Outlined.SystemUpdate, stringResource(R.string.app_updates), stringResource(R.string.current_version, BuildConfig.VERSION_NAME), opens = true, onClick = onUpdates)
    }
    if (pickTheme) {
        AlertDialog(
            onDismissRequest = { pickTheme = false },
            title = { Text(stringResource(R.string.settings_theme)) },
            text = {
                Column {
                    for (mode in ThemeMode.entries) {
                        Row(
                            Modifier.fillMaxWidth().clickable {
                                app.uiPreferences.update(uiOptions.copy(theme = mode))
                                pickTheme = false
                            }.padding(vertical = 10.dp),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(12.dp),
                        ) {
                            RadioButton(selected = uiOptions.theme == mode, onClick = null)
                            Text(stringResource(themeLabelRes(mode)), style = MaterialTheme.typography.bodyLarge)
                        }
                    }
                }
            },
            confirmButton = { TextButton(onClick = { pickTheme = false }) { Text(stringResource(R.string.close)) } },
        )
    }
    if (pickActivity) {
        AlertDialog(
            onDismissRequest = { pickActivity = false },
            title = { Text(stringResource(R.string.settings_tool_activity)) },
            text = {
                Column {
                    for (level in ToolActivityLevel.entries) {
                        Row(
                            Modifier.fillMaxWidth().clickable {
                                app.uiPreferences.update(uiOptions.copy(toolActivity = level))
                                pickActivity = false
                            }.padding(vertical = 8.dp),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(12.dp),
                        ) {
                            RadioButton(selected = uiOptions.toolActivity == level, onClick = null)
                            Column(Modifier.weight(1f)) {
                                Text(stringResource(toolActivityLabelRes(level)), style = MaterialTheme.typography.bodyLarge)
                                Text(
                                    stringResource(toolActivityDescriptionRes(level)),
                                    style = MaterialTheme.typography.bodySmall,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                            }
                        }
                    }
                }
            },
            confirmButton = { TextButton(onClick = { pickActivity = false }) { Text(stringResource(R.string.close)) } },
        )
    }
}

private fun themeLabelRes(mode: ThemeMode): Int = when (mode) {
    ThemeMode.System -> R.string.theme_system
    ThemeMode.Light -> R.string.theme_light
    ThemeMode.Dark -> R.string.theme_dark
}

@Composable
private fun rememberNotificationAccess(): State<Boolean> {
    val context = LocalContext.current
    val lifecycle = LocalLifecycleOwner.current
    fun systemEnabled(): Boolean = NotificationManagerCompat.from(context).areNotificationsEnabled() &&
        context.getSystemService(NotificationManager::class.java).getNotificationChannel("agents")?.importance != NotificationManager.IMPORTANCE_NONE
    val allowed = remember { mutableStateOf(systemEnabled()) }
    DisposableEffect(lifecycle) {
        val observer = LifecycleEventObserver { _, event -> if (event == Lifecycle.Event.ON_RESUME) allowed.value = systemEnabled() }
        lifecycle.lifecycle.addObserver(observer)
        onDispose { lifecycle.lifecycle.removeObserver(observer) }
    }
    return allowed
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun NotificationSettingsScreen(preferences: NotificationPreferences, onBack: () -> Unit) {
    val options by preferences.options.collectAsState()
    val context = LocalContext.current
    val allowed by rememberNotificationAccess()
    var denied by remember { mutableStateOf(false) }
    val permission = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { denied = !it }
    fun openSystem() {
        context.startActivity(Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS).putExtra(Settings.EXTRA_APP_PACKAGE, context.packageName))
    }

    Scaffold(topBar = {
        TopAppBar(title = { Text(stringResource(R.string.notification_settings)) }, navigationIcon = {
            IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.back)) }
        })
    }) { padding ->
        Column(Modifier.fillMaxSize().padding(padding).verticalScroll(rememberScrollState())) {
            if (!allowed && options.enabled) Section("") {
                Column(Modifier.fillMaxWidth().padding(16.dp)) {
                    Text(stringResource(R.string.notifications_blocked), style = MaterialTheme.typography.titleMedium)
                    Text(stringResource(R.string.notifications_blocked_body), Modifier.padding(vertical = 8.dp), style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    val request = !denied && Build.VERSION.SDK_INT >= 33 &&
                        ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
                    Button(modifier = Modifier.fillMaxWidth(), onClick = {
                        if (request)
                            permission.launch(Manifest.permission.POST_NOTIFICATIONS)
                        else openSystem()
                    }) { Text(stringResource(if (request) R.string.enable_notifications else R.string.android_notification_settings)) }
                }
            }
            Section("") {
                NotificationOption(stringResource(R.string.notifications_enabled), stringResource(R.string.notifications_enabled_body), options.enabled) {
                    preferences.update(options.copy(enabled = it))
                }
            }
            Section(stringResource(R.string.notification_types)) {
                NotificationOption(stringResource(R.string.notify_approvals), stringResource(R.string.notify_approvals_body), options.approvals, options.enabled) {
                    preferences.update(options.copy(approvals = it))
                }
                NotificationOption(stringResource(R.string.notify_waiting), stringResource(R.string.notify_waiting_body), options.waiting, options.enabled) {
                    preferences.update(options.copy(waiting = it))
                }
                NotificationOption(stringResource(R.string.notify_done), stringResource(R.string.notify_done_body), options.done, options.enabled) {
                    preferences.update(options.copy(done = it))
                }
                HorizontalDivider(Modifier.padding(horizontal = 16.dp), color = MakoColors.hairline)
                NotificationOption(stringResource(R.string.notify_foreground), stringResource(R.string.notify_foreground_body), options.foreground, options.enabled) {
                    preferences.update(options.copy(foreground = it))
                }
            }
            if (allowed || !options.enabled) TextButton(onClick = { openSystem() }, modifier = Modifier.padding(horizontal = 8.dp)) {
                Text(stringResource(R.string.android_notification_settings))
            }
            Text(stringResource(R.string.connection_notification_note), Modifier.padding(16.dp),
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

@Composable
private fun NotificationOption(title: String, description: String, checked: Boolean, enabled: Boolean = true, onChange: (Boolean) -> Unit) {
    Row(Modifier.fillMaxWidth().toggleable(checked, enabled = enabled, role = Role.Switch, onValueChange = onChange).padding(horizontal = 16.dp, vertical = 12.dp),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(16.dp)) {
        Column(Modifier.weight(1f)) {
            Text(title, style = MaterialTheme.typography.bodyLarge, color = MaterialTheme.colorScheme.onSurface.copy(alpha = if (enabled) 1f else 0.5f))
            Text(description, Modifier.padding(top = 3.dp), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = if (enabled) 1f else 0.6f))
        }
        Switch(checked, onCheckedChange = null, enabled = enabled)
    }
}
