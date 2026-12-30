package dev.ironpark.mako.ui

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.os.Build
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.items
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.outlined.Bolt
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import androidx.core.content.edit
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.sessionOffline
import dev.ironpark.mako.workspace.view

/** How many of the sessions at rest are listed before the rest is asked for. */
private const val RESTING = 6

/** The preference that says whether notifications were asked for. */
private const val NOTIFY_ASKED = "notifyAsked"

/**
 * NowTab is what is worth opening the app for, in the order it is: what waits
 * for you, answered here, the first of it open and the rest a line each; what
 * is at work and how far it is; what ended since you last looked; and the
 * rest, quietly.
 */
@Composable
internal fun NowTab(
    mesh: Mesh, o: Overview, list: LazyListState, actions: RootActions, askNotifications: Boolean, onComputers: () -> Unit,
) {
    val act = actor()
    val peers by mesh.peers.collectAsState()
    val down = remember(o, peers) { homeComputers(o.nodes, o.sessions, peers).filter { it.sessionOffline() } }
    // What waits keeps its order while it shows, so that a row does not move under a finger:
    // what comes in goes on top, what is answered leaves.
    var order by remember { mutableStateOf(emptyList<String>()) }
    val needs = remember(o, order) { keptOrder(order, o.now.needs) { it.id } }
    LaunchedEffect(needs.map { it.id }) { order = needs.map { it.id } }
    var opened by rememberSaveable { mutableStateOf("") }
    val open = needs.firstOrNull { it.id == opened } ?: needs.firstOrNull()
    var catching by rememberSaveable { mutableStateOf(false) }
    var allResting by rememberSaveable { mutableStateOf(false) }
    val notify = rememberNotifyAsk(askNotifications && o.nodes.any { it.trustsUs })
    val pins = remember(o.view) { o.view.pinnedSessions.toSet() }
    val resting = o.now.resting

    LazyColumn(Modifier.fillMaxSize(), list, contentPadding = PaddingValues(bottom = MakoSpace.UnderBar)) {
        if (down.isNotEmpty()) item(key = "down") { LinkBanner(down, Modifier.animateItem()) { id -> act { mesh.relink(id) } } }
        if (notify.ask) item(key = "notify") { NotifyCard(notify.done, Modifier.animateItem()) }
        if (needs.isNotEmpty()) {
            item(key = "needs") { ListHeading(stringResource(R.string.needs_you), needs.size, Modifier.animateItem()) }
            items(needs, key = { "n:${it.nodeId}/${it.id}" }) { s ->
                val p = o.projectOf(s)
                if (s.id == open?.id) AskCard(mesh, o.nodes, s, p, onOpen = { actions.session(s.id) }, Modifier.animateItem())
                else SessionRow(mesh, o.nodes, s, p, onClick = { opened = s.id }, Modifier.animateItem())
            }
        } else item(key = "calm") {
            Row(Modifier.animateItem().padding(horizontal = MakoSpace.Gutter, vertical = 6.dp), verticalAlignment = Alignment.CenterVertically) {
                Icon(Icons.Filled.Check, null, Modifier.size(15.dp), tint = MakoColors.faint)
                Spacer(Modifier.width(6.dp))
                Text(stringResource(R.string.nothing_waits), style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
        if (o.now.working.isNotEmpty()) {
            item(key = "working") { ListHeading(stringResource(R.string.filter_working), o.now.working.size, Modifier.animateItem()) }
            items(o.now.working, key = { "w:${it.nodeId}/${it.id}" }) { s ->
                SessionRow(mesh, o.nodes, s, o.projectOf(s), onClick = { actions.session(s.id) }, Modifier.animateItem(), pinned = s.id in pins)
            }
        }
        if (o.now.ended.isNotEmpty()) {
            item(key = "ended") {
                ListHeading(
                    stringResource(R.string.newly_ended), o.now.ended.size, Modifier.animateItem(),
                    action = stringResource(R.string.catch_up), onAction = { catching = true },
                )
            }
            items(o.now.ended, key = { "e:${it.nodeId}/${it.id}" }) { s ->
                SessionRow(mesh, o.nodes, s, o.projectOf(s), onClick = { actions.session(s.id) }, Modifier.animateItem(), lines = 2, pinned = s.id in pins)
            }
        }
        if (resting.isNotEmpty()) {
            item(key = "resting") {
                val rest = resting.size - RESTING
                ListHeading(
                    stringResource(R.string.resting), resting.size, Modifier.animateItem(),
                    action = if (rest > 0) stringResource(if (allResting) R.string.less else R.string.show_all) else null,
                    onAction = { allResting = !allResting },
                )
            }
            items(if (allResting) resting else resting.take(RESTING), key = { "r:${it.nodeId}/${it.id}" }) { s ->
                SessionRow(mesh, o.nodes, s, o.projectOf(s), onClick = { actions.session(s.id) }, Modifier.animateItem(), saying = false, pinned = s.id in pins)
            }
        }
        if (o.sessions.isEmpty()) item(key = "none") {
            EmptyState(
                stringResource(R.string.no_sessions), stringResource(R.string.no_sessions_body), Modifier.fillMaxWidth().padding(32.dp),
                action = stringResource(R.string.new_session), onAction = { actions.new(null, "") }, icon = Icons.Outlined.Bolt,
                secondary = stringResource(R.string.computers), onSecondary = onComputers,
            )
        }
    }
    if (catching) CatchUp(mesh, o, onOpen = { catching = false; actions.session(it) }, onDismiss = { catching = false })
}

/** Whether to ask for notifications, and what says it was answered. */
private class NotifyAsk(val ask: Boolean, val done: () -> Unit)

/** Asks once, on a device that may not notify yet, and never again after it was answered or put off. */
@Composable
private fun rememberNotifyAsk(wanted: Boolean): NotifyAsk {
    val context = LocalContext.current
    val prefs = remember(context) { context.getSharedPreferences("home", android.content.Context.MODE_PRIVATE) }
    var answered by remember { mutableStateOf(prefs.getBoolean(NOTIFY_ASKED, false)) }
    val granted = Build.VERSION.SDK_INT < 33 ||
        ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED
    return NotifyAsk(wanted && !answered && !granted) {
        answered = true
        prefs.edit { putBoolean(NOTIFY_ASKED, true) }
    }
}
