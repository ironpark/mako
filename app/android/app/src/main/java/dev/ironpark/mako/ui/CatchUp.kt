package dev.ironpark.mako.ui

import androidx.compose.foundation.background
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
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.pager.HorizontalPager
import androidx.compose.foundation.pager.rememberPagerState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Icon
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
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.ReadChat
import dev.ironpark.mako.v2.SessionInfo
import kotlin.math.min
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
    Dialog(onDismiss, DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false)) {
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.surface) {
            Column(Modifier.fillMaxSize().safeDrawingPadding()) {
                val step = stringResource(R.string.n_of_m, at + 1, sessions.size)
                Row(Modifier.fillMaxWidth().height(48.dp).padding(start = 4.dp, end = MakoSpace.Gutter), verticalAlignment = Alignment.CenterVertically) {
                    CircleIconButton(MakoIcons.Close, stringResource(R.string.close), onDismiss)
                    Row(Modifier.weight(1f).clearAndSetSemantics { contentDescription = step }, horizontalArrangement = Arrangement.spacedBy(5.dp)) {
                        for (i in sessions.indices) Box(
                            Modifier.weight(1f).height(4.dp).background(if (i <= at) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.surfaceContainerHighest, CircleShape),
                        )
                    }
                }
                HorizontalPager(pager, Modifier.weight(1f), key = { sessions.getOrNull(it)?.id ?: it }) { page ->
                    sessions.getOrNull(page)?.let { CatchUpPage(mesh, o, it) }
                }
                val s = sessions[at]
                Column(Modifier.fillMaxWidth().padding(horizontal = MakoSpace.Gutter, vertical = 8.dp), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                    MakoButton(stringResource(R.string.open_session), { onOpen(s.id) }, Modifier.fillMaxWidth())
                    MakoButton(
                        stringResource(if (at < sessions.lastIndex) R.string.seen_next else R.string.seen_done),
                        {
                            act { mesh.seeSession(s) }
                            if (at < sessions.lastIndex) scope.launch { pager.animateScrollToPage(at + 1) } else onDismiss()
                        },
                        Modifier.fillMaxWidth(), weight = Weight.Plain,
                    )
                }
            }
        }
    }
}

@Composable
private fun CatchUpPage(mesh: Mesh, o: Overview, s: SessionInfo) {
    val browser = LocalUriHandler.current
    // null while it is asked for; what could not be had is said by the session's last line.
    var said by remember(s.id) { mutableStateOf<String?>(null) }
    LaunchedEffect(s.id, s.lastMessage) { said = lastReply(mesh, s).ifEmpty { s.notice.body.ifEmpty { s.title } } }
    val (headline, rest) = remember(said) { headline(said.orEmpty()) }
    Column(Modifier.fillMaxSize().verticalScroll(rememberScrollState())) {
        Row(Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            SessionAvatar(s, o.nodes)
            Spacer(Modifier.width(MakoSpace.RowGap))
            Column(Modifier.weight(1f)) {
                Text(s.label(), style = MaterialTheme.typography.titleSmall, maxLines = 2, overflow = TextOverflow.Ellipsis)
                PlaceText(placeOf(o.projectOf(s), s, mesh.nodeName(s.nodeId)), o.nodes.firstOrNull { it.id == s.nodeId })
            }
            Text(ago(s.statusAt.millis()), style = MaterialTheme.typography.bodySmall.tabular(), color = MakoColors.faint)
        }
        if (said == null) PlaceholderRows(2)
        if (headline.isNotEmpty()) Text(
            headline, style = MaterialTheme.typography.headlineSmall, fontSize = 22.sp, lineHeight = 29.sp, fontWeight = FontWeight.Bold,
            modifier = Modifier.padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 8.dp, bottom = 6.dp),
        )
        if (rest.isNotEmpty()) MarkdownMessage(rest, Modifier.padding(horizontal = MakoSpace.Gutter, vertical = 4.dp))
        val told = s.agentWork.pullRequestsList
        Spacer(Modifier.height(8.dp))
        for (pr in told) ActionRow(
            MakoIcons.Merge, pullRequestName(pr.url), pullRequestState(pr.state), Modifier.lineAbove(start = MakoSpace.Gutter), opens = true,
        ) { browser.openUri(pr.url) }
        // Told by the agent itself, and said as that.
        if (s.agentWork.canClose) Row(
            Modifier.fillMaxWidth().lineAbove(start = MakoSpace.Gutter).heightIn(min = 42.dp).padding(horizontal = MakoSpace.Gutter), verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(MakoIcons.Check, null, Modifier.size(20.dp), tint = MakoColors.statusInk(StatusColors.Good))
            Spacer(Modifier.width(MakoSpace.RowGap))
            Text(stringResource(R.string.agent_says_done), style = MaterialTheme.typography.bodyMedium)
        }
    }
}

/** The longest a reply's first sentence may be to stand over the rest of it. */
private const val HEADLINE = 80

/** How a line starts that is a list's, a quote, a table, a rule or a fence. */
private val MarkdownBlockStart = Regex("^(?:[-*+]\\s|\\d+[.)]\\s|>|\\||```|~~~|---|\\*\\*\\*)")

/**
 * headline is a reply's first sentence, to stand over what follows it, and
 * that; "" and the reply whole where it starts with no sentence, or one too
 * long, or with what only Markdown can show.
 */
internal fun headline(reply: String): Pair<String, String> {
    val text = reply.trim()
    val line = text.lineSequence().first()
    val heading = line.trimStart('#').takeIf { it.length < line.length && it.startsWith(' ') }
    val plain = heading ?: line
    if (heading == null && MarkdownBlockStart.containsMatchIn(line)) return "" to text
    // A stop ends a sentence only before a space: not in a version or a file's name.
    val end = if (heading != null) plain.length else Regex("[.!?。！？…](?=\\s|$)").find(plain)?.range?.last?.plus(1) ?: plain.length
    val first = plain.substring(0, end).trim()
    val said = first.replace(Regex("\\*\\*|__|`"), "").trimEnd('.', '。')
    // A sentence that ends within what is bold, or code, would leave the rest of it unclosed.
    val cut = first.split("**").size % 2 == 0 || first.count { it == '`' } % 2 == 1
    if (said.isEmpty() || said.length > HEADLINE || '[' in said || cut) return "" to text
    return said to (plain.substring(end) + text.substring(line.length)).trim()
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
