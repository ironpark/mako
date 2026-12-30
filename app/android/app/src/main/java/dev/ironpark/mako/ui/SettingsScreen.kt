package dev.ironpark.mako.ui

import android.Manifest
import android.app.LocaleConfig
import android.app.LocaleManager
import android.app.NotificationManager
import android.content.Intent
import android.content.pm.PackageManager
import android.icu.text.LocaleDisplayNames
import android.icu.util.ULocale
import android.os.Build
import android.os.LocaleList
import android.provider.Settings
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.annotation.RequiresApi
import androidx.compose.foundation.ScrollState
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.State
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshots.SnapshotStateMap
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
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
import dev.ironpark.mako.v2.AccountLimit
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.Routine
import dev.ironpark.mako.v2.RoutineAction
import dev.ironpark.mako.v2.Usage
import java.util.Locale
import kotlin.math.min
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.launch

/** SettingsScreen is the root's last tab: what the agents used and what they do by themselves, what this app tells of them, and how it looks. */
@Composable
internal fun SettingsScreen(
    mesh: Mesh, scroll: ScrollState = rememberScrollState(),
    onUsage: (node: String) -> Unit, onRoutines: (node: String) -> Unit, onNotifications: () -> Unit, onUpdates: () -> Unit,
) {
    val app = LocalContext.current.mako
    val options by app.notificationPreferences.options.collectAsState()
    val uiOptions by app.uiPreferences.options.collectAsState()
    val allowed by rememberNotificationAccess()
    var pickActivity by remember { mutableStateOf(false) }
    val nodes by mesh.nodes.collectAsState()
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    Column(Modifier.fillMaxSize().verticalScroll(scroll).padding(tabPadding())) {
        if (nodes.any { it.hasSessionRoute() && it.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND }) UsageSection(mesh, nodes, onUsage)
        if (nodes.any { it.hasSessionRoute() && it.revision >= Mesh.REVISION_ROUTINES }) RoutinesSection(mesh, nodes, onRoutines)
        ListHeading(stringResource(R.string.notification_settings), action = stringResource(R.string.details), opens = true, onAction = onNotifications)
        if (options.enabled && !allowed) ActionRow(
            MakoIcons.Bell, stringResource(R.string.notifications_blocked), stringResource(R.string.notifications_blocked_body), opens = true, onClick = onNotifications,
        )
        val kinds = listOf(
            Triple(MakoIcons.Shield, R.string.notify_approvals to R.string.notify_approvals_body, options.approvals),
            Triple(MakoIcons.Question, R.string.notify_waiting to R.string.notify_waiting_body, options.waiting),
            Triple(MakoIcons.Check, R.string.notify_done to R.string.notify_done_body, options.done),
        )
        kinds.forEachIndexed { i, (icon, words, on) ->
            SwitchRow(
                stringResource(words.first), stringResource(words.second), on && options.enabled, Modifier.lineAbove(i > 0, ActionInset), icon = icon,
            ) { now ->
                // Turning one on where all were off turns on that one alone.
                val from = if (options.enabled) options else options.copy(enabled = true, approvals = false, waiting = false, done = false)
                app.notificationPreferences.update(
                    when (i) {
                        0 -> from.copy(approvals = now)
                        1 -> from.copy(waiting = now)
                        else -> from.copy(done = now)
                    },
                )
            }
        }
        ListHeading(stringResource(R.string.settings_screen))
        Column(Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 4.dp)) {
            Row(Modifier.heightIn(min = 30.dp), verticalAlignment = Alignment.CenterVertically) {
                Icon(MakoIcons.Moon, null, Modifier.size(20.dp), tint = muted)
                Spacer(Modifier.width(MakoSpace.RowGap))
                Text(stringResource(R.string.settings_theme), style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.Medium)
            }
            Segments(
                ThemeMode.entries.map { stringResource(themeLabelRes(it)) }, uiOptions.theme.ordinal, Modifier.padding(start = 20.dp + MakoSpace.RowGap, top = 4.dp, bottom = 4.dp),
            ) { app.uiPreferences.update(uiOptions.copy(theme = ThemeMode.entries[it])) }
        }
        if (Build.VERSION.SDK_INT >= 33) LanguageRow()
        ActionRow(
            MakoIcons.Layers, stringResource(R.string.settings_tool_activity), stringResource(toolActivityLabelRes(uiOptions.toolActivity)),
            Modifier.lineAbove(start = ActionInset), opens = true,
        ) { pickActivity = true }
        ActionRow(
            MakoIcons.Download, stringResource(R.string.app_updates), stringResource(R.string.current_version, BuildConfig.VERSION_NAME),
            Modifier.lineAbove(start = ActionInset), opens = true, onClick = onUpdates,
        )
    }
    if (pickActivity) Sheet({ pickActivity = false }, stringResource(R.string.settings_tool_activity)) {
        ToolActivityLevel.entries.forEachIndexed { i, level ->
            val on = uiOptions.toolActivity == level
            PickRow(stringResource(toolActivityLabelRes(level)), stringResource(toolActivityDescriptionRes(level)), on, Modifier.lineAbove(i > 0, MakoSpace.Gutter)) {
                app.uiPreferences.update(uiOptions.copy(toolActivity = level))
                pickActivity = false
            }
        }
    }
}

/** The language the app is in, each told in itself: one of its own, or the phone's. The system keeps it, as its settings show it too. */
@RequiresApi(33)
@Composable
private fun LanguageRow() {
    val context = LocalContext.current
    val locales = remember(context) { context.getSystemService(LocaleManager::class.java) }
    val offered = remember(context) {
        val list = LocaleConfig(context).supportedLocales ?: LocaleList.getEmptyLocaleList()
        List(list.size()) { list[it] }
    }
    if (offered.isEmpty()) return
    val chosen = locales.applicationLocales.takeIf { !it.isEmpty }?.let { set -> offered.firstOrNull { LocaleList.matchesLanguageAndScript(it, set[0]) } }
    var picking by remember { mutableStateOf(false) }
    // Chinese is told by its script, which is what sets one of it apart from another.
    fun named(l: Locale): String {
        val of = if (l.language == "zh") ULocale("zh", ULocale.addLikelySubtags(ULocale.forLocale(l)).script) else ULocale(l.language)
        return LocaleDisplayNames.getInstance(of, LocaleDisplayNames.DialectHandling.DIALECT_NAMES).localeDisplayName(of).replaceFirstChar { it.titlecase(l) }
    }
    ActionRow(
        MakoIcons.Globe, stringResource(R.string.settings_language), chosen?.let(::named) ?: stringResource(R.string.language_phone), Modifier.lineAbove(start = ActionInset), opens = true,
    ) { picking = true }
    if (picking) Sheet({ picking = false }, stringResource(R.string.settings_language)) {
        fun pick(l: Locale?) {
            picking = false
            locales.applicationLocales = if (l == null) LocaleList.getEmptyLocaleList() else LocaleList(l)
        }
        PickRow(stringResource(R.string.language_phone), "", chosen == null) { pick(null) }
        for (l in offered) PickRow(named(l), "", l == chosen, Modifier.lineAbove(start = MakoSpace.Gutter)) { pick(l) }
    }
}

/** What each of the computers in reach says, by its ID, asked for once each; one that does not say is left out. */
@Composable
private fun <T> rememberAnswers(nodes: List<Node>, ask: suspend (String) -> T): SnapshotStateMap<String, T> {
    val answers = remember { mutableStateMapOf<String, T>() }
    LaunchedEffect(nodes.map { it.id }) {
        for (n in nodes) if (n.id !in answers) launch {
            try {
                answers[n.id] = ask(n.id)
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
                // Its own screen says what is wrong.
            }
        }
    }
    return answers
}

/** How much of each account's limits is used, on each computer that has it. */
@Composable
private fun UsageSection(mesh: Mesh, nodes: List<Node>, onOpen: (String) -> Unit) {
    val asked = nodes.filter { it.hasSessionRoute() && it.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND }
    val answers = rememberAnswers(asked) { mesh.accountUsage(it) }
    val accounts = asked.flatMap { n -> answers[n.id]?.accountsList.orEmpty().filter { it.limitsCount > 0 }.map { n to it } }
    ListHeading(stringResource(R.string.usage), action = stringResource(R.string.details), opens = true) { onOpen("") }
    if (accounts.isEmpty()) ActionRow(MakoIcons.Usage, stringResource(R.string.account_usage), stringResource(R.string.account_usage_note), opens = true) { onOpen("") }
    accounts.forEachIndexed { i, (n, a) ->
        Column(
            Modifier.fillMaxWidth().lineAbove(i > 0, MakoSpace.Gutter).clickable(role = Role.Button) { onOpen(n.id) }.padding(horizontal = MakoSpace.Gutter, vertical = 8.dp),
            verticalArrangement = Arrangement.spacedBy(6.dp),
        ) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                AgentAvatar(a.agent, agentColor(nodes, n.id, a.agent), null, size = 28.dp)
                Spacer(Modifier.width(8.dp))
                Text(a.agent.replaceFirstChar { it.uppercase() }, style = MaterialTheme.typography.titleSmall)
                if (a.plan.isNotEmpty()) Text(
                    a.plan, style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(start = 8.dp).background(MaterialTheme.colorScheme.surfaceContainerHighest, MakoShapes.Tag).padding(horizontal = 6.dp, vertical = 2.dp),
                )
                Spacer(Modifier.weight(1f))
                Text(n.name, style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, maxLines = 1)
            }
            for (l in a.limitsList) if (!l.disabled) Gauge(l)
        }
    }
}

/** A limit: what it is of, how much of it is used, and when it starts over. */
@Composable
private fun Gauge(l: AccountLimit) {
    val used = effectiveLimitUsedFraction(l)
    val ink = if (used >= 0.8f) MakoColors.statusInk(StatusColors.Needs) else MaterialTheme.colorScheme.onSurface
    val style = MaterialTheme.typography.bodySmall.tabular()
    val name = l.label.ifEmpty { limitLabel(l.minutes, stringResource(R.string.usage_quota), stringResource(R.string.usage_5h), stringResource(R.string.usage_week)) }
    Row(verticalAlignment = Alignment.CenterVertically) {
        Text(name, Modifier.width(48.dp), style = style, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis)
        val track = MaterialTheme.colorScheme.surfaceContainerHighest
        Box(Modifier.weight(1f).height(5.dp).clip(CircleShape).background(track).drawBehind {
            drawRoundRect(ink, size = Size(size.width * used, size.height), cornerRadius = CornerRadius(size.height / 2))
        })
        Text("${(used * 100 + 0.5f).toInt()}%", Modifier.width(42.dp), style = style, fontWeight = FontWeight.SemiBold, color = ink, textAlign = TextAlign.End)
        Text(resetText(l.resets), Modifier.width(108.dp), style = style, color = MakoColors.faint, textAlign = TextAlign.End, maxLines = 1)
    }
}

/** What runs by itself on each computer, to be turned on and off. */
@Composable
private fun RoutinesSection(mesh: Mesh, nodes: List<Node>, onOpen: (String) -> Unit) {
    val asked = nodes.filter { it.hasSessionRoute() && it.revision >= Mesh.REVISION_ROUTINES }
    val answers = rememberAnswers(asked) { mesh.listRoutines(it, runs = 1) }
    val act = actor()
    val routines = asked.flatMap { n -> answers[n.id]?.routinesList.orEmpty().map { n to it } }
    ListHeading(stringResource(R.string.routines), action = stringResource(R.string.details), opens = true) { onOpen("") }
    if (routines.isEmpty()) ActionRow(MakoIcons.Routine, stringResource(R.string.routines), stringResource(R.string.routines_note), opens = true) { onOpen("") }
    routines.forEachIndexed { i, (n, r) ->
        val trigger = routineTrigger(r)
        SwitchRow(r.name, dotted(trigger, n.name), r.enabled, Modifier.lineAbove(i > 0, ActionInset), icon = MakoIcons.Routine) { on ->
            act {
                answers[n.id] = mesh.routineAction(
                    RoutineAction.newBuilder().setNodeId(n.id).setOp(if (on) "enable" else "disable").setRoutine(r.id).setRuns(1).build(),
                )
            }
        }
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
        ScreenBar(stringResource(R.string.notification_settings), onBack)
    }) { padding ->
        Column(Modifier.fillMaxSize().padding(padding).verticalScroll(rememberScrollState())) {
            if (!allowed && options.enabled) Section("") {
                Column(Modifier.fillMaxWidth().padding(16.dp)) {
                    Text(stringResource(R.string.notifications_blocked), style = MaterialTheme.typography.titleMedium)
                    Text(stringResource(R.string.notifications_blocked_body), Modifier.padding(vertical = 8.dp), style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    val request = !denied && Build.VERSION.SDK_INT >= 33 &&
                        ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
                    MakoButton(
                        stringResource(if (request) R.string.enable_notifications else R.string.android_notification_settings),
                        { if (request) permission.launch(Manifest.permission.POST_NOTIFICATIONS) else openSystem() }, Modifier.fillMaxWidth(),
                    )
                }
            }
            Section("") {
                SwitchRow(stringResource(R.string.notifications_enabled), stringResource(R.string.notifications_enabled_body), options.enabled) {
                    preferences.update(options.copy(enabled = it))
                }
            }
            Section(stringResource(R.string.notification_types)) {
                SwitchRow(stringResource(R.string.notify_approvals), stringResource(R.string.notify_approvals_body), options.approvals, enabled = options.enabled) {
                    preferences.update(options.copy(approvals = it))
                }
                SwitchRow(stringResource(R.string.notify_waiting), stringResource(R.string.notify_waiting_body), options.waiting, enabled = options.enabled) {
                    preferences.update(options.copy(waiting = it))
                }
                SwitchRow(stringResource(R.string.notify_done), stringResource(R.string.notify_done_body), options.done, enabled = options.enabled) {
                    preferences.update(options.copy(done = it))
                }
                SwitchRow(stringResource(R.string.notify_foreground), stringResource(R.string.notify_foreground_body), options.foreground, enabled = options.enabled) {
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
