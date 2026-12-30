package dev.ironpark.mako.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.pager.HorizontalPager
import androidx.compose.foundation.pager.rememberPagerState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.outlined.CallMerge
import androidx.compose.material3.Button
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.ReadChat
import dev.ironpark.mako.v2.SessionInfo
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.launch

/**
 * CatchUp goes through what ended since you last looked, one at a time: what
 * the agent said last, in full, and the pull requests it told of, each seen
 * and passed on from, or opened. Those there as it opened are gone through;
 * what comes in meanwhile waits for the next time.
 */
@Composable
internal fun CatchUp(mesh: Mesh, o: Overview, onOpen: (String) -> Unit, onDismiss: () -> Unit) {
    val ids = remember { o.now.ended.map { it.id } }
    val sessions = ids.mapNotNull { id -> o.sessions.firstOrNull { it.id == id } }
    if (sessions.isEmpty()) {
        LaunchedEffect(Unit) { onDismiss() }
        return
    }
    val pager = rememberPagerState { sessions.size }
    val scope = rememberCoroutineScope()
    val act = actor()
    val at = pager.currentPage.coerceIn(sessions.indices)
    Sheet(onDismiss, stringResource(R.string.newly_ended), stringResource(R.string.n_of_m, at + 1, sessions.size)) {
        HorizontalPager(pager, Modifier.fillMaxWidth().height(LocalConfiguration.current.screenHeightDp.dp * 0.52f), key = { sessions.getOrNull(it)?.id ?: it }) { page ->
            sessions.getOrNull(page)?.let { CatchUpPage(mesh, o, it) }
        }
        val s = sessions[at]
        Row(Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 8.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            FilledTonalButton(onClick = { onOpen(s.id) }, modifier = Modifier.weight(1f)) { Text(stringResource(R.string.open_session), maxLines = 1) }
            Button(
                onClick = {
                    act { mesh.seeSession(s) }
                    if (at < sessions.lastIndex) scope.launch { pager.animateScrollToPage(at + 1) } else onDismiss()
                },
                modifier = Modifier.weight(1f),
            ) { Text(stringResource(if (at < sessions.lastIndex) R.string.seen_next else R.string.seen_done), maxLines = 1) }
        }
    }
}

@Composable
private fun CatchUpPage(mesh: Mesh, o: Overview, s: SessionInfo) {
    val browser = LocalUriHandler.current
    val p = o.projectOf(s)
    // null while it is asked for; what could not be had is said by the session's last line.
    var said by remember(s.id) { mutableStateOf<String?>(null) }
    LaunchedEffect(s.id, s.lastMessage) { said = lastReply(mesh, s).ifEmpty { s.notice.body.ifEmpty { s.title } } }
    Column(Modifier.fillMaxSize().verticalScroll(rememberScrollState())) {
        Row(Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 6.dp), verticalAlignment = Alignment.CenterVertically) {
            SessionAvatar(s, o.nodes)
            Spacer(Modifier.width(MakoSpace.RowGap))
            Column(Modifier.weight(1f)) {
                Text(s.label(), style = MaterialTheme.typography.titleMedium, maxLines = 2, overflow = TextOverflow.Ellipsis)
                Text(
                    dotted(placeOf(p, s, mesh.nodeName(s.nodeId)), ago(s.statusAt.millis())),
                    style = MaterialTheme.typography.labelSmall, fontWeight = FontWeight.Normal, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
                )
            }
        }
        for (pr in s.agentWork.pullRequestsList) ActionRow(
            Icons.AutoMirrored.Outlined.CallMerge, pullRequestName(pr.url), pullRequestState(pr.state), opens = true,
        ) { browser.openUri(pr.url) }
        val text = said
        if (text == null) PlaceholderRows(2) else MarkdownMessage(text, Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 6.dp))
        // Told by the agent itself, and said as that.
        if (s.agentWork.canClose) Text(
            stringResource(R.string.agent_says_done), style = MaterialTheme.typography.bodySmall, color = MakoColors.statusInk(StatusColors.Good),
            modifier = Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 6.dp),
        )
    }
}

/** A pull request as its forge names it, repository and number, from its address; the address where it is no such one. */
internal fun pullRequestName(url: String): String {
    val parts = url.substringAfter("://").trimEnd('/').split('/')
    val at = parts.indexOfFirst { it == "pull" || it == "merge_requests" || it == "pulls" }
    val number = parts.getOrNull(at + 1)?.takeIf { at > 1 && it.isNotEmpty() && it.all(Char::isDigit) } ?: return url
    val repo = parts.subList(1, at).lastOrNull { it != "-" } ?: return url
    return "$repo #$number"
}

@Composable
private fun pullRequestState(state: String): String = when (state) {
    "open" -> stringResource(R.string.pr_open)
    "merged" -> stringResource(R.string.pr_merged)
    "closed" -> stringResource(R.string.pr_closed)
    else -> ""
}

/** The last an agent wrote, whole; "" where its conversation is not read, or cannot be. */
private suspend fun lastReply(mesh: Mesh, s: SessionInfo): String {
    if (s.caps and CAP_CHAT == 0) return ""
    return try {
        mesh.daemon.chat(ReadChat.newBuilder().setNodeId(s.nodeId).setSessionId(s.id).build())
            .messagesList.lastOrNull { it.role == "assistant" && it.tool.isEmpty() && it.text.isNotBlank() }?.text.orEmpty()
    } catch (e: CancellationException) {
        throw e
    } catch (_: Exception) {
        ""
    }
}
