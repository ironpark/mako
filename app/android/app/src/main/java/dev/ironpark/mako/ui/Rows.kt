package dev.ironpark.mako.ui

import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.slideInVertically
import androidx.compose.animation.slideOutVertically
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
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
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.ReadChat
import dev.ironpark.mako.v2.SessionInfo
import java.util.concurrent.ConcurrentHashMap
import kotlin.math.min
import kotlinx.coroutines.CancellationException
import org.json.JSONObject

// The rows of the app's lists. A row leads with who, says what in one line
// of ink, and how it stands under it, quieter; its height is its words'.

/**
 * Whether this session has unread attention from its daemon.
 * Older nodes leave [SessionInfo.getAttentionSeq] at 0, so this safely returns false for them.
 */
internal fun SessionInfo.isUnread(): Boolean = attentionSeq > 0L && attentionSeq > seenSeq

/**
 * A session's agent: with its status on its corner, unless it is at rest,
 * which is what no dot says; or, while it works, in a ring of how much of
 * its job it says is done, which goes round where it does not say.
 */
@Composable
internal fun SessionAvatar(
    s: SessionInfo, nodes: List<Node>, modifier: Modifier = Modifier, size: Dp = MakoSpace.Lead, ground: Color = MaterialTheme.colorScheme.surface,
) {
    val color = agentColor(nodes, s.nodeId, s.agent)
    if (s.needsYou() || !s.working()) {
        AgentAvatar(s.agent, color, s.statusColor().takeIf { it != StatusColors.Idle }, modifier, size, ground)
        return
    }
    val done = s.jobDone()
    val ink = MakoColors.statusFill(s.statusColor())
    val track = MaterialTheme.colorScheme.surfaceContainerHighest
    val turn = if (done != null) null else rememberInfiniteTransition(label = "working").animateFloat(
        0f, 360f, infiniteRepeatable(tween(1600, easing = LinearEasing)), label = "turn",
    )
    val filled by animateFloatAsState(done?.coerceAtLeast(0.04f) ?: 0.28f, MakoMotion.GentleSpring, label = "done")
    Box(
        modifier.size(size).drawBehind {
            val width = 2.5.dp.toPx()
            val inset = Offset(width / 2, width / 2)
            val ring = Size(this.size.width - width, this.size.height - width)
            drawArc(track, 0f, 360f, false, inset, ring, style = Stroke(width))
            drawArc(ink, -90f + (turn?.value ?: 0f), 360f * filled, false, inset, ring, style = Stroke(width, cap = StrokeCap.Round))
        },
    ) { AgentAvatar(s.agent, color, null, size = size, disc = false) }
}

/** What stands at the end of a row's first line: what the session waits for, how far it is, or when it last did anything. */
@Composable
private fun RowState(s: SessionInfo) {
    val style = MaterialTheme.typography.bodySmall.tabular()
    val tone = MakoColors.statusInk(s.statusColor())
    when {
        s.needsYou() -> Text(s.waitText(), style = style, fontWeight = FontWeight.SemiBold, maxLines = 1, color = tone)
        s.working() -> Text(jobText(s).ifEmpty { s.statusText() }, style = style, fontWeight = FontWeight.Medium, maxLines = 1, color = tone)
        // At rest its time says enough; why it cannot be written to is said too.
        else -> Text(dotted(s.statusText().takeIf { s.ended() }, ago(s.lastActive())), style = style, color = MakoColors.faint, maxLines = 1)
    }
}

/** Where a session is, at the end of a row's second line, marked where its computer is reached through another. */
@Composable
internal fun PlaceText(place: String, node: Node?, modifier: Modifier = Modifier) {
    Row(modifier, verticalAlignment = Alignment.CenterVertically) {
        if (node?.relayed() == true) Icon(MakoIcons.Via, stringResource(R.string.relayed), Modifier.padding(end = 3.dp).size(13.dp), tint = MakoColors.faint)
        Text(place, style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis)
    }
}

/** The call an agent makes now: its tool, and what it calls it with, the new one rolling up into the old one's place. */
@Composable
private fun Ticker(call: Preview, modifier: Modifier = Modifier) {
    AnimatedContent(
        call, modifier.clipToBounds(), label = "ticker",
        transitionSpec = { slideInVertically(MakoMotion.standardTween()) { it } + fadeIn() togetherWith slideOutVertically(MakoMotion.standardTween()) { -it } + fadeOut() },
    ) { now ->
        Text(
            buildAnnotatedString {
                withStyle(SpanStyle(fontWeight = FontWeight.Medium, color = MaterialTheme.colorScheme.onSurfaceVariant)) { append(now.tool) }
                append("  ${now.text}")
            },
            style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
        )
    }
}

/**
 * SessionRow is a session in a list, in two lines: its name and how it
 * stands; what it last said, or does now, and where it is. A long press is
 * its actions.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
internal fun SessionRow(
    mesh: Mesh, nodes: List<Node>, s: SessionInfo, project: ProjectItem?, onClick: () -> Unit,
    modifier: Modifier = Modifier,
    named: Boolean = true, pinned: Boolean = false, chosen: Boolean = false, kids: List<SessionInfo> = emptyList(),
) {
    LocalNow.current
    var menu by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    val colors = MaterialTheme.colorScheme
    val live = s.needsYou() || s.working() || s.isUnread()
    val draft = rememberDrafts()[s.nodeId, s.id].trim().replace(Regex("\\s+"), " ")
    val preview = rememberPreview(mesh, s)
    val actions = stringResource(R.string.session_actions)
    val node = nodes.firstOrNull { it.id == s.nodeId }
    Box(modifier) {
        Row(
            Modifier.fillMaxWidth()
                .background(if (chosen) colors.surfaceContainerHigh else Color.Transparent)
                .semantics { if (chosen) selected = true }
                .combinedClickable(onClick = onClick, onLongClickLabel = actions, onLongClick = {
                    haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                    menu = true
                })
                .padding(horizontal = MakoSpace.Gutter, vertical = 7.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            SessionAvatar(s, nodes, ground = if (chosen) colors.surfaceContainerHigh else colors.surface)
            Spacer(Modifier.width(MakoSpace.RowGap))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Row(Modifier.weight(1f), verticalAlignment = Alignment.CenterVertically) {
                        Text(
                            s.label(), style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis,
                            fontWeight = if (live) FontWeight.SemiBold else FontWeight.Medium, color = if (live) colors.onSurface else colors.onSurfaceVariant,
                            modifier = Modifier.weight(1f, fill = false),
                        )
                        if (pinned) Icon(MakoIcons.Pin, stringResource(R.string.pinned), Modifier.padding(start = 5.dp).size(13.dp), tint = MakoColors.faint)
                        if (kids.isNotEmpty()) FamilyDotsPill(kids, Modifier.padding(start = 6.dp))
                    }
                    Spacer(Modifier.width(8.dp))
                    RowState(s)
                }
                Row(Modifier.heightIn(min = 19.dp), verticalAlignment = Alignment.CenterVertically) {
                    val style = MaterialTheme.typography.bodyMedium
                    when {
                        draft.isNotEmpty() && !s.needsYou() -> Text(
                            buildAnnotatedString {
                                withStyle(SpanStyle(color = MakoColors.statusInk(StatusColors.Error), fontWeight = FontWeight.Medium)) { append(stringResource(R.string.draft)) }
                                append(" $draft")
                            },
                            Modifier.weight(1f), style = style, color = colors.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        )
                        preview.tool.isNotEmpty() -> Ticker(preview, Modifier.weight(1f))
                        else -> Text(
                            preview.text, Modifier.weight(1f), color = if (live) colors.onSurfaceVariant else MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
                            style = if (preview.code) MaterialTheme.typography.bodySmall.copy(fontFamily = MonoFamily) else style,
                        )
                    }
                    Spacer(Modifier.width(10.dp))
                    PlaceText(placeOf(project, s, mesh.nodeName(s.nodeId), named), node, Modifier.atMost(0.45f))
                }
            }
        }
        Box(Modifier.align(Alignment.TopEnd)) { SessionRowMenu(mesh, s, pinned, menu) { menu = false } }
    }
}

/** How far a session's job is, and how long it is still expected to take; "" where it says nothing of it. */
@Composable
internal fun jobText(s: SessionInfo): String {
    if (s.jobDone() == null) return ""
    val p = s.jobProgress
    val done = if (p.total == 100) "${p.done}%" else "${p.done}/${p.total}"
    val left = p.minutesLeft() ?: return done
    return dotted(done, pluralStringResource(R.plurals.minutes_left, left, left))
}

/** What a session offers from a list: its name, its pin, and its end, which asks first. */
@Composable
private fun SessionRowMenu(mesh: Mesh, s: SessionInfo, pinned: Boolean, open: Boolean, onClose: () -> Unit) {
    val workspace by mesh.workspace.collectAsState()
    var renaming by remember { mutableStateOf(false) }
    var stopping by remember { mutableStateOf(false) }
    val act = actor()
    DropdownMenu(expanded = open, onDismissRequest = onClose) {
        if (s.isUnread() && mesh.seesSession(s.nodeId)) DropdownMenuItem(
            text = { Text(stringResource(R.string.mark_seen)) }, leadingIcon = { Icon(MakoIcons.Checks, null) },
            onClick = { onClose(); act { mesh.seeSession(s) } },
        )
        DropdownMenuItem(
            text = { Text(stringResource(R.string.rename)) }, leadingIcon = { Icon(MakoIcons.Edit, null) },
            onClick = { onClose(); renaming = true },
        )
        if (workspace.editable) DropdownMenuItem(
            text = { Text(stringResource(if (pinned) R.string.unpin else R.string.pin_to_top)) }, leadingIcon = { Icon(MakoIcons.Pin, null) },
            onClick = { onClose(); act { mesh.pinSession(s, !pinned) } },
        )
        if (s.state == "exited") DropdownMenuItem(
            text = { Text(stringResource(R.string.remove_from_list)) }, leadingIcon = { Icon(MakoIcons.Trash, null) },
            onClick = { onClose(); act { mesh.closeSession(s) } },
        ) else DropdownMenuItem(
            text = { Text(stringResource(R.string.stop_session_menu), color = MaterialTheme.colorScheme.error) },
            leadingIcon = { Icon(MakoIcons.Stop, null, tint = MaterialTheme.colorScheme.error) },
            onClick = { onClose(); stopping = true },
        )
    }
    if (renaming) RenameDialog(mesh, s, onDismiss = { renaming = false })
    if (stopping) StopDialog(s, onDismiss = { stopping = false }) { act { mesh.closeSession(s) } }
}

/** What a project's sessions want of you, a word each in its status's colour; that it is at rest where none does. */
@Composable
private fun ProjectStates(sum: ProjectSummary, unread: Int, modifier: Modifier = Modifier) {
    val style = MaterialTheme.typography.bodySmall.tabular()
    @Composable fun word(text: String, status: Color) =
        Text(text, style = style, fontWeight = FontWeight.Medium, color = MakoColors.statusInk(status), maxLines = 1)
    Row(modifier, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        if (sum.needsYou > 0) word(pluralStringResource(R.plurals.n_need_you, sum.needsYou, sum.needsYou), StatusColors.Needs)
        if (sum.working > 0) word(pluralStringResource(R.plurals.n_working, sum.working, sum.working), StatusColors.Working)
        if (unread > 0) word(pluralStringResource(R.plurals.n_done, unread, unread), StatusColors.Unread)
        if (sum.needsYou + sum.working + unread == 0) word(stringResource(if (sum.total == 0) R.string.no_sessions_short else R.string.resting), StatusColors.Idle)
    }
}

/** What is under a project's name: the folders it was put together of, or where it is. */
@Composable
private fun ProjectItem.makeup(mesh: Mesh): String =
    if (roots.size > 1) roots.joinToString(" + ") { it.label() } else nodes.joinToString(", ", transform = mesh::nodeName)

/** The session a project would send you to first. */
private fun ProjectItem.lead(): SessionInfo? = nowGroups(sessions, emptyList()).run { needs + working + ended + resting }.firstOrNull()

/** What a long press on a project offers: a session in it, and its place at the top. */
@Composable
private fun ProjectMenu(p: ProjectItem, open: Boolean, onClose: () -> Unit, onPin: (() -> Unit)?, onNew: (() -> Unit)?) {
    DropdownMenu(expanded = open, onDismissRequest = onClose) {
        if (onNew != null) DropdownMenuItem(
            text = { Text(stringResource(R.string.new_session_here)) }, leadingIcon = { Icon(MakoIcons.Plus, null, Modifier.size(20.dp)) },
            onClick = { onClose(); onNew() },
        )
        if (onPin != null) DropdownMenuItem(
            text = { Text(stringResource(if (p.pinned) R.string.unpin else R.string.pin_to_top)) }, leadingIcon = { Icon(MakoIcons.Pin, null, Modifier.size(20.dp)) },
            onClick = { onClose(); onPin() },
        )
    }
}

/** ProjectCard is a project kept at hand: its mark and name, what it is put together of, how it stands, and where it would send you first. */
@OptIn(ExperimentalFoundationApi::class)
@Composable
internal fun ProjectCard(mesh: Mesh, p: ProjectItem, onClick: () -> Unit, modifier: Modifier = Modifier, onPin: (() -> Unit)? = null, onNew: (() -> Unit)? = null) {
    val sum = remember(p) { p.summary() }
    val unread = remember(p) { p.sessions.count { it.isUnread() && !it.needsYou() && !it.working() } }
    val lead = remember(p) { p.lead() }
    var menu by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    val ground = MaterialTheme.colorScheme.surfaceContainerLow
    Box(modifier) {
        Column(
            Modifier.fillMaxWidth().pressScale().clip(MakoShapes.Card).background(ground).combinedClickable(onClick = onClick, onLongClick = {
                haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                menu = true
            }).padding(10.dp),
            verticalArrangement = Arrangement.spacedBy(6.dp),
        ) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                MaterialTheme(MaterialTheme.colorScheme.copy(surface = ground)) {
                    ProjectTile(p.look, Modifier.shared("tile:${p.key}"), merged = p.roots.size > 1)
                }
                Spacer(Modifier.width(9.dp))
                Column {
                    Text(p.label, style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    Text(p.makeup(mesh), style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis)
                }
            }
            ProjectStates(sum, unread)
            Text(
                lead?.label().orEmpty(), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1, overflow = TextOverflow.Ellipsis,
            )
        }
        ProjectMenu(p, menu, { menu = false }, onPin, onNew)
    }
}

/**
 * ProjectRow is a project in a list: its mark and name; how its sessions
 * stand, with the one it would send you to first; and how many there are. A
 * long press pins it, or starts a session in it.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
internal fun ProjectRow(mesh: Mesh, p: ProjectItem, onClick: () -> Unit, modifier: Modifier = Modifier, onPin: (() -> Unit)? = null, onNew: (() -> Unit)? = null) {
    val sum = remember(p) { p.summary() }
    val unread = remember(p) { p.sessions.count { it.isUnread() && !it.needsYou() && !it.working() } }
    val lead = remember(p) { p.lead() }
    var menu by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    Box(modifier) {
        Row(
            Modifier.fillMaxWidth()
                .combinedClickable(onClick = onClick, onLongClick = if (onPin != null || onNew != null) ({
                    haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                    menu = true
                }) else null)
                .padding(horizontal = MakoSpace.Gutter, vertical = 7.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            ProjectTile(p.look, Modifier.shared("tile:${p.key}"), merged = p.roots.size > 1)
            Spacer(Modifier.width(MakoSpace.RowGap))
            Column(Modifier.weight(1f)) {
                Text(p.label, style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                Row(Modifier.heightIn(min = 19.dp), verticalAlignment = Alignment.CenterVertically) {
                    ProjectStates(sum, unread)
                    Spacer(Modifier.width(8.dp))
                    Text(
                        lead?.label() ?: p.makeup(mesh), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            Spacer(Modifier.width(10.dp))
            if (sum.total > 0) Text(
                pluralStringResource(R.plurals.sessions_count, sum.total, sum.total), style = MaterialTheme.typography.bodySmall.tabular(), color = MakoColors.faint, maxLines = 1,
            )
        }
        ProjectMenu(p, menu, { menu = false }, onPin, onNew)
    }
}

/** ActionRow is a place or a thing to do in a list: its icon, its name, and what it says of itself. */
@Composable
internal fun ActionRow(
    icon: ImageVector, title: String, note: String = "", modifier: Modifier = Modifier, enabled: Boolean = true, danger: Boolean = false,
    opens: Boolean = false, onClick: () -> Unit,
) {
    val ink = if (danger) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurface
    Row(
        modifier.fillMaxWidth().clickable(enabled = enabled, role = Role.Button, onClick = onClick).heightIn(min = 44.dp)
            .padding(horizontal = MakoSpace.Gutter, vertical = 5.dp).alpha(if (enabled) 1f else 0.5f),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(icon, null, Modifier.size(20.dp), tint = if (danger) ink else MaterialTheme.colorScheme.onSurfaceVariant)
        Spacer(Modifier.width(MakoSpace.RowGap))
        Column(Modifier.weight(1f)) {
            Text(title, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.Medium, color = ink, maxLines = 1, overflow = TextOverflow.Ellipsis)
            if (note.isNotEmpty()) Text(
                note, style = MaterialTheme.typography.bodySmall, color = MakoColors.faint, maxLines = 2, overflow = TextOverflow.Ellipsis,
            )
        }
        if (opens) Icon(MakoIcons.Chevron, null, Modifier.size(14.dp), tint = MakoColors.faint)
    }
}

/** Where the line between two [ActionRow]s starts: under their words. */
internal val ActionInset = MakoSpace.Gutter + 20.dp + MakoSpace.RowGap

/** ListHeading heads a group of a list: its name, and what can be done with it. How many it has is seen under it. */
@Composable
internal fun ListHeading(text: String, modifier: Modifier = Modifier, action: String? = null, opens: Boolean = false, onAction: () -> Unit = {}) {
    Row(
        modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 10.dp, top = 14.dp).heightIn(min = 28.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        SectionLabel(text, Modifier.weight(1f))
        if (action != null) LinkButton(action, onAction, opens = opens)
    }
}

/** A heading that folds what is under it away when tapped, and says whether it has. */
@Composable
internal fun FoldHeading(text: String, open: Boolean, modifier: Modifier = Modifier, onToggle: () -> Unit) {
    val state = stringResource(if (open) R.string.expanded else R.string.collapsed)
    val turn by animateFloatAsState(if (open) 90f else 0f, MakoMotion.SnappySpring, label = "fold")
    Row(
        modifier.fillMaxWidth().padding(top = 6.dp).semantics { stateDescription = state }.clickable(role = Role.Button, onClick = onToggle)
            .heightIn(min = 40.dp).padding(horizontal = MakoSpace.Gutter),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Icon(MakoIcons.Chevron, null, Modifier.size(14.dp).rotate(turn), tint = MaterialTheme.colorScheme.onSurfaceVariant)
        Text(text, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

/** What a session waiting for you waits on, in a word or two. */
@Composable
internal fun SessionInfo.waitText(): String = when {
    wantsSecret() -> stringResource(R.string.status_secret)
    asks() -> stringResource(R.string.status_asks)
    plans() -> stringResource(R.string.status_plan)
    else -> statusText()
}


/** What a row shows of its session: words, and whether they are a command's; or the call of a [tool] that runs. */
internal data class Preview(val text: String, val code: Boolean = false, val tool: String = "")

/** The last thing each session said or did, by its ID, with when, so that a list asks again only after there is more. */
private val said = java.util.concurrent.ConcurrentHashMap<String, Pair<Long, Preview>>()

/** What a conversation comes to in a line: while its agent works, the call it makes, else the last that was said, a link as its words. */
internal fun lastWords(messages: List<ChatMessage>, working: Boolean): Preview {
    val last = messages.lastOrNull { it.isTool() || (it.text.isNotBlank() && it.role != "thinking") } ?: return Preview("")
    if (working && last.isTool()) return Preview(toolLabel(last.detail, last.text), tool = last.tool.ifEmpty { last.kind })
    val words = messages.lastOrNull { !it.isTool() && it.role != "thinking" && it.text.isNotBlank() }?.text.orEmpty()
    return Preview(
        words.replace(Regex("\\[([^\\]]*)]\\([^)]*\\)"), "$1").replace(Regex("[*_`#>]"), "").replace(Regex("\\s+"), " ").trim().take(240),
    )
}

/**
 * What a row shows: what it waits for you on, an approval's command
 * or a question, else the dialog in its terminal, else what its agent
 * last wrote, or does, read once from its conversation and again only
 * after there is more of it.
 */
@Composable
internal fun rememberPreview(mesh: Mesh, s: SessionInfo): Preview {
    val asks = when {
        s.asks() -> Preview(s.approval.getQuestions(0).question)
        s.plans() -> Preview(s.approval.detail.lineSequence().firstOrNull { it.isNotBlank() }.orEmpty().trimStart('#', ' '))
        s.hasApproval() -> Preview(s.approval.said().ifEmpty { s.approval.detail.ifEmpty { s.approval.tool } }, code = s.approval.said().isEmpty())
        s.hasDialog() -> Preview(s.dialog.text)
        else -> null
    }
    if (asks != null) return asks
    val stamp = maxOf(s.lastMessage.millis(), s.statusAt.millis())
    var shown by remember(s.id) { mutableStateOf(said[s.id]?.second ?: Preview("")) }
    LaunchedEffect(s.id, stamp) {
        if (s.caps and CAP_CHAT == 0) return@LaunchedEffect
        val known = said[s.id]
        if (known != null && known.first >= stamp) return@LaunchedEffect
        try {
            val chat = mesh.daemon.chat(ReadChat.newBuilder().setNodeId(s.nodeId).setSessionId(s.id).build())
            shown = lastWords(chat.messagesList, s.working()).also { said[s.id] = stamp to it }
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
        }
    }
    return if (shown.text.isEmpty() && shown.tool.isEmpty()) Preview(s.notice.body.ifEmpty { s.title }) else shown
}

/** What an agent says its call is for, in its own words; "" where it does not. */
internal fun Approval.said(): String = runCatching { JSONObject(input).optString("description") }.getOrDefault("")
