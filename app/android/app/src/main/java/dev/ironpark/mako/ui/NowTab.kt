package dev.ironpark.mako.ui

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.os.Build
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.material3.Button
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import androidx.core.content.edit
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.view

/** How many of the sessions at rest are listed before the rest is asked for. */
private const val RESTING = 6

/** The preference that says whether notifications were asked for. */
private const val NOTIFY_ASKED = "notifyAsked"

/**
 * NowTab is what is worth opening the app for, in the order it is: what waits
 * for you, answered here, the first of it open and the rest a line each; what
 * is at work and how far it is; what ended since you last looked; the rest,
 * quietly; and the computers that cannot be reached, with what they hold.
 */
@Composable
internal fun NowTab(
    mesh: Mesh, o: Overview, state: RootState, actions: RootActions, askNotifications: Boolean, onComputers: () -> Unit,
) {
    val act = actor()
    // What waits is told from whichever space; the rest is of the one shown.
    val at = if (o.view.held) o.view.spaceIndex(state.space.value) else 0
    val groups = remember(o, at) {
        o.within(if (at == 0) null else homeProjects(o.projects, at, o.view.pinnedProjects).flatMap { p -> p.sessions.map { it.id } }.toSet())
    }
    // What waits keeps its order while it shows, so that a row does not move under a finger:
    // what comes in goes on top, what is answered leaves.
    var order by remember { mutableStateOf(emptyList<String>()) }
    val needs = remember(groups, order) { keptOrder(order, groups.needs) { it.id } }
    LaunchedEffect(needs.map { it.id }) { order = needs.map { it.id } }
    var opened by rememberSaveable { mutableStateOf("") }
    val open = needs.firstOrNull { it.id == opened } ?: needs.firstOrNull()
    var catching by rememberSaveable { mutableStateOf(false) }
    var allResting by rememberSaveable { mutableStateOf(false) }
    val notify = rememberNotifyAsk(askNotifications && o.nodes.any { it.trustsUs })
    val pins = remember(o.view) { o.view.pinnedSessions.toSet() }

    LazyColumn(Modifier.fillMaxSize(), state.now, contentPadding = PaddingValues(bottom = MakoSpace.UnderBar)) {
        if (o.sessions.isNotEmpty()) item(key = "title") {
            val working = groups.working.size
            TabTitle(
                when {
                    needs.isNotEmpty() -> pluralStringResource(R.plurals.waiting_title, needs.size, needs.size)
                    working > 0 -> stringResource(R.string.now_smooth)
                    else -> stringResource(R.string.now_quiet)
                },
                listOfNotNull(
                    pluralStringResource(R.plurals.agents_working, working, working).takeIf { working > 0 },
                    pluralStringResource(R.plurals.new_results, groups.ended.size, groups.ended.size).takeIf { groups.ended.isNotEmpty() },
                ).joinToString(", ").ifEmpty { stringResource(R.string.nothing_waits) },
            )
        }
        if (notify.ask) item(key = "notify") { NotifyCard(notify.done, Modifier.animateItem()) }
        if (needs.isNotEmpty()) {
            item(key = "needs") { ListHeading(stringResource(R.string.needs_you), Modifier.animateItem()) }
            itemsIndexed(needs, key = { _, s -> "n:${s.nodeId}/${s.id}" }) { i, s ->
                val p = o.projectOf(s)
                if (s.id == open?.id) AskCard(mesh, o.nodes, s, p, onOpen = { actions.session(s.id) }, Modifier.animateItem())
                else SessionRow(mesh, o.nodes, s, p, onClick = { opened = s.id }, Modifier.animateItem().lineAbove(i > 0 && needs[i - 1].id != open?.id))
            }
        }
        fun group(name: String, list: List<SessionInfo>, heading: @Composable (Modifier) -> Unit) {
            if (list.isEmpty()) return
            item(key = name) { heading(Modifier.animateItem()) }
            itemsIndexed(list, key = { _, s -> "$name:${s.nodeId}/${s.id}" }) { i, s ->
                SessionRow(mesh, o.nodes, s, o.projectOf(s), onClick = { actions.session(s.id) }, Modifier.animateItem().lineAbove(i > 0), pinned = s.id in pins)
            }
        }
        group("working", groups.working) { ListHeading(stringResource(R.string.filter_working), it) }
        group("ended", groups.ended) {
            ListHeading(stringResource(R.string.newly_ended), it, action = stringResource(R.string.catch_up), opens = true) { catching = true }
        }
        val more = groups.resting.size > RESTING
        group("resting", if (allResting) groups.resting else groups.resting.take(RESTING)) {
            ListHeading(
                stringResource(R.string.resting), it, action = if (more) stringResource(if (allResting) R.string.less else R.string.show_all) else null,
            ) { allResting = !allResting }
        }
        if (o.lost.isNotEmpty()) {
            item(key = "lost") { ListHeading(stringResource(R.string.lost_computers), Modifier.animateItem()) }
            itemsIndexed(o.lost.entries.toList(), key = { _, e -> "lost:${e.key.id}" }) { i, (n, held) ->
                LostRow(n, held, onClick = onComputers, Modifier.animateItem().lineAbove(i > 0)) { act { mesh.relink(n.id) } }
            }
        }
        if (o.sessions.isEmpty()) item(key = "none") {
            EmptyState(
                stringResource(R.string.no_sessions), stringResource(R.string.no_sessions_body), Modifier.fillMaxWidth().padding(32.dp),
                action = stringResource(R.string.new_session), onAction = { actions.new(null, "") }, icon = MakoIcons.Now,
                secondary = stringResource(R.string.computers), onSecondary = onComputers,
            )
        }
    }
    if (catching) CatchUp(mesh, o, onOpen = { catching = false; actions.session(it) }, onDismiss = { catching = false })
}

/** A computer out of reach, in one row: what it holds is counted, not listed as if it could be gone on with. */
@Composable
private fun LostRow(n: Node, held: List<SessionInfo>, onClick: () -> Unit, modifier: Modifier = Modifier, onRetry: () -> Unit) {
    val waited = held.count { it.needsYou() }
    Row(
        modifier.fillMaxWidth().clickable(role = Role.Button, onClick = onClick).padding(horizontal = MakoSpace.Gutter, vertical = 7.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        NodeIcon(n, dim = true)
        Spacer(Modifier.width(MakoSpace.RowGap))
        Column(Modifier.weight(1f)) {
            Text(n.name, style = MaterialTheme.typography.titleSmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis)
            Text(
                dotted(
                    pluralStringResource(R.plurals.sessions_count, held.size, held.size),
                    if (waited > 0) pluralStringResource(R.plurals.waited_for_you, waited, waited) else null,
                ),
                style = MaterialTheme.typography.bodyMedium, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
            )
        }
        Spacer(Modifier.width(10.dp))
        MakoButton(stringResource(R.string.reconnect), onRetry, weight = Weight.Tonal, small = true)
    }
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
