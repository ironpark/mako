package dev.ironpark.mako.ui

import android.Manifest
import android.app.NotificationManager
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.provider.Settings
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.clickable
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.outlined.DarkMode
import androidx.compose.material.icons.outlined.Devices
import androidx.compose.material.icons.outlined.Notifications
import androidx.compose.material.icons.outlined.SystemUpdate
import androidx.compose.material.icons.outlined.Tune
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.unit.dp
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.lifecycle.compose.LocalLifecycleOwner
import dev.ironpark.mako.BuildConfig
import dev.ironpark.mako.NotificationPreferences
import dev.ironpark.mako.R
import dev.ironpark.mako.ThemeMode
import dev.ironpark.mako.ToolActivityLevel
import dev.ironpark.mako.mako

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun SettingsScreen(onBack: () -> Unit, onComputers: () -> Unit, onNotifications: () -> Unit, onUpdates: () -> Unit) {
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
    Scaffold(topBar = {
        TopAppBar(title = { Text(stringResource(R.string.settings)) }, navigationIcon = {
            IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.back)) }
        })
    }) { padding ->
        Column(Modifier.fillMaxSize().padding(padding).verticalScroll(rememberScrollState())) {
            Section("") {
                Column {
                    SettingRow(stringResource(R.string.computers), stringResource(R.string.computers_summary),
                        Icons.Outlined.Devices, onClick = onComputers)
                    HorizontalDivider(Modifier.padding(start = 72.dp), color = MakoColors.subtleDivider)
                    SettingRow(stringResource(R.string.notification_settings), stringResource(summary),
                        Icons.Outlined.Notifications, onClick = onNotifications)
                    HorizontalDivider(Modifier.padding(start = 72.dp), color = MakoColors.subtleDivider)
                    SettingRow(stringResource(R.string.app_updates), stringResource(R.string.current_version, BuildConfig.VERSION_NAME),
                        Icons.Outlined.SystemUpdate, onClick = onUpdates)
                }
            }
            Section(stringResource(R.string.settings_appearance_chat)) {
                Column {
                    SettingRow(
                        stringResource(R.string.settings_theme),
                        stringResource(themeLabelRes(uiOptions.theme)),
                        Icons.Outlined.DarkMode,
                        onClick = { pickTheme = true },
                    )
                    HorizontalDivider(Modifier.padding(start = 72.dp), color = MakoColors.subtleDivider)
                    SettingRow(
                        stringResource(R.string.settings_tool_activity),
                        stringResource(toolActivityLabelRes(uiOptions.toolActivity)),
                        Icons.Outlined.Tune,
                        onClick = { pickActivity = true },
                    )
                }
            }
        }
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

/** SettingRow is a setting that opens a page of its own, its icon in a tonal circle. */
@Composable
private fun SettingRow(title: String, detail: String, icon: androidx.compose.ui.graphics.vector.ImageVector, onClick: () -> Unit) {
    ListItem(
        headlineContent = { Text(title) },
        supportingContent = { Text(detail) },
        leadingContent = {
            Surface(shape = androidx.compose.foundation.shape.CircleShape, color = MaterialTheme.colorScheme.secondaryContainer, modifier = Modifier.size(40.dp)) {
                Box(contentAlignment = Alignment.Center) { Icon(icon, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.onSecondaryContainer) }
            }
        },
        trailingContent = { Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = MaterialTheme.colorScheme.onSurfaceVariant) },
        colors = ListItemDefaults.colors(containerColor = androidx.compose.ui.graphics.Color.Transparent),
        modifier = Modifier.clickable(onClick = onClick),
    )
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
                HorizontalDivider(Modifier.padding(horizontal = 16.dp), color = MakoColors.subtleDivider)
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
