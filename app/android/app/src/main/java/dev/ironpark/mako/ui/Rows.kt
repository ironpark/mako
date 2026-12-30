package dev.ironpark.mako.ui

import androidx.compose.animation.core.animateFloatAsState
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
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.outlined.DeleteOutline
import androidx.compose.material.icons.outlined.DoneAll
import androidx.compose.material.icons.outlined.Edit
import androidx.compose.material.icons.outlined.FolderCopy
import androidx.compose.material.icons.outlined.PushPin
import androidx.compose.material.icons.outlined.StopCircle
import androidx.compose.material3.Button
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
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
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.ReadChat
import dev.ironpark.mako.v2.SessionInfo
import java.util.concurrent.ConcurrentHashMap
import kotlin.math.min
import kotlinx.coroutines.CancellationException

// The rows of the app's lists. A row leads with who, says what in one line
// of ink, and how it stands under it, quieter; its height is its words'.

/**
 * Whether this session has unread attention from its daemon.
 * Older nodes leave [SessionInfo.getAttentionSeq] at 0, so this safely returns false for them.
 */
internal fun SessionInfo.isUnread(): Boolean = attentionSeq > 0L && attentionSeq > seenSeq

/** A session's agent, in a ring of how much of its job it says is done, if it says. */
@Composable
internal fun SessionAvatar(s: SessionInfo, nodes: List<Node>, modifier: Modifier = Modifier, size: Dp = MakoSpace.Lead) {
    val color = agentColor(nodes, s.nodeId, s.agent)
    val done = s.jobDone()
    if (done == null) {
        AgentAvatar(s.agent, color, s.statusColor().takeIf { !s.ended() }, modifier, size)
        return
    }
    val ink = MakoColors.statusFill(s.statusColor())
    val track = MaterialTheme.colorScheme.surfaceContainerHighest
    Box(
        modifier.size(size).drawBehind {
            val width = 2.5.dp.toPx()
            val inset = Offset(width / 2, width / 2)
            val ring = Size(this.size.width - width, this.size.height - width)
            drawArc(track, 0f, 360f, false, inset, ring, style = Stroke(width))
            drawArc(ink, -90f, 360f * done, false, inset, ring, style = Stroke(width, cap = StrokeCap.Round))
        },
        contentAlignment = Alignment.Center,
    ) { AgentAvatar(s.agent, color, null, size = size - 9.dp) }
}

/**
 * SessionRow is a session in a list: its agent, its name, when it last did
 * anything or what it waits for, the last it said ([saying]), and where it
 * is. A long press is its actions.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
internal fun SessionRow(
    mesh: Mesh, nodes: List<Node>, s: SessionInfo, project: ProjectItem?, onClick: () -> Unit,
    modifier: Modifier = Modifier,
    saying: Boolean = true, lines: Int = 1, named: Boolean = true, pinned: Boolean = false, chosen: Boolean = false,
    kids: List<SessionInfo> = emptyList(),
) {
    LocalNow.current
    var menu by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    val colors = MaterialTheme.colorScheme
    val unread = s.isUnread()
    val draft = rememberDrafts()[s.nodeId, s.id].trim().replace(Regex("\\s+"), " ")
    val showDraft = draft.isNotEmpty() && !s.needsYou()
    val preview = if (saying) rememberPreview(mesh, s) else Preview("")
    val actions = stringResource(R.string.session_actions)
    Box(modifier) {
        Row(
            Modifier.fillMaxWidth()
                .background(if (chosen) colors.surfaceContainerHigh else Color.Transparent)
                .semantics { if (chosen) selected = true }
                .combinedClickable(onClick = onClick, onLongClickLabel = actions, onLongClick = {
                    haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                    menu = true
                })
                .padding(horizontal = MakoSpace.Gutter, vertical = 9.dp)
                .alpha(if (s.state == "exited") 0.6f else 1f),
        ) {
            SessionAvatar(s, nodes, Modifier.padding(top = 1.dp))
            Spacer(Modifier.width(MakoSpace.RowGap))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        s.label(), style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        fontWeight = if (unread) FontWeight.Bold else FontWeight.SemiBold, modifier = Modifier.weight(1f, fill = false),
                    )
                    if (pinned) Icon(
                        Icons.Outlined.PushPin, stringResource(R.string.pinned), Modifier.padding(start = 5.dp).size(13.dp), tint = MakoColors.faint,
                    )
                    if (kids.isNotEmpty()) {
                        Spacer(Modifier.width(6.dp))
                        FamilyDotsPill(kids)
                    }
                    Spacer(Modifier.width(8.dp))
                    Spacer(Modifier.weight(0.01f))
                    if (s.needsYou() || s.working()) Text(
                        s.waitText(), style = MaterialTheme.typography.labelSmall, fontWeight = FontWeight.SemiBold, maxLines = 1,
                        color = MakoColors.statusInk(s.statusColor()),
                    ) else Text(ago(s.lastActive()), style = MaterialTheme.typography.labelSmall.tabular(), color = MakoColors.faint, maxLines = 1)
                }
                val said = if (showDraft) buildAnnotatedString {
                    withStyle(SpanStyle(color = MakoColors.statusInk(StatusColors.Error), fontWeight = FontWeight.Medium)) { append(stringResource(R.string.draft)) }
                    append(" $draft")
                } else AnnotatedString(preview.text)
                if (saying && said.isNotEmpty()) Text(
                    said, style = MaterialTheme.typography.bodySmall, color = colors.onSurfaceVariant,
                    fontFamily = if (preview.code && !showDraft) FontFamily.Monospace else null,
                    maxLines = lines, overflow = TextOverflow.Ellipsis,
                )
                Row(Modifier.padding(top = 1.dp), verticalAlignment = Alignment.CenterVertically) {
                    if (named && project != null) {
                        LookGlyph(project.look, size = 11.dp)
                        Spacer(Modifier.width(4.dp))
                    }
                    Text(
                        dotted(placeOf(project, s, mesh.nodeName(s.nodeId), named), s.branch.takeIf { !named }, jobText(s)),
                        style = MaterialTheme.typography.labelSmall.tabular(), color = MakoColors.faint, fontWeight = FontWeight.Normal,
                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                    )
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
            text = { Text(stringResource(R.string.mark_seen)) }, leadingIcon = { Icon(Icons.Outlined.DoneAll, null) },
            onClick = { onClose(); act { mesh.seeSession(s) } },
        )
        DropdownMenuItem(
            text = { Text(stringResource(R.string.rename)) }, leadingIcon = { Icon(Icons.Outlined.Edit, null) },
            onClick = { onClose(); renaming = true },
        )
        if (workspace.editable) DropdownMenuItem(
            text = { Text(stringResource(if (pinned) R.string.unpin else R.string.pin_to_top)) }, leadingIcon = { Icon(Icons.Outlined.PushPin, null) },
            onClick = { onClose(); act { mesh.pinSession(s, !pinned) } },
        )
        if (s.state == "exited") DropdownMenuItem(
            text = { Text(stringResource(R.string.remove_from_list)) }, leadingIcon = { Icon(Icons.Outlined.DeleteOutline, null) },
            onClick = { onClose(); act { mesh.closeSession(s) } },
        ) else DropdownMenuItem(
            text = { Text(stringResource(R.string.stop_session_menu), color = MaterialTheme.colorScheme.error) },
            leadingIcon = { Icon(Icons.Outlined.StopCircle, null, tint = MaterialTheme.colorScheme.error) },
            onClick = { onClose(); stopping = true },
        )
    }
    if (renaming) RenameDialog(mesh, s, onDismiss = { renaming = false })
    if (stopping) StopDialog(s, onDismiss = { stopping = false }) { act { mesh.closeSession(s) } }
}

/**
 * ProjectRow is a project in a list: its mark, its name, how its sessions
 * stand, and, where folders were put together as one, how many. A long press
 * pins it, or starts a session in it.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
internal fun ProjectRow(
    mesh: Mesh, p: ProjectItem, manyNodes: Boolean, onClick: () -> Unit, modifier: Modifier = Modifier,
    onPin: (() -> Unit)? = null, onNew: (() -> Unit)? = null,
) {
    LocalNow.current
    val sum = remember(p) { p.summary() }
    val unread = remember(p.sessions) { p.sessions.count { it.isUnread() } }
    var menu by remember { mutableStateOf(false) }
    val haptic = LocalHapticFeedback.current
    Box(modifier) {
        Row(
            Modifier.fillMaxWidth()
                .combinedClickable(onClick = onClick, onLongClick = if (onPin != null || onNew != null) ({
                    haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                    menu = true
                }) else null)
                .padding(horizontal = MakoSpace.Gutter, vertical = 9.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            ProjectTile(p.look, Modifier.shared("tile:${p.key}"), size = MakoSpace.Lead)
            Spacer(Modifier.width(MakoSpace.RowGap))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        p.label, style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f, fill = false),
                    )
                    if (p.pinned) Icon(
                        Icons.Outlined.PushPin, stringResource(R.string.pinned), Modifier.padding(start = 5.dp).size(13.dp), tint = MakoColors.faint,
                    )
                }
                StatusLine(sum, if (manyNodes) p.nodes.map(mesh::nodeName).filterNot { p.label.endsWith(" · $it") } else emptyList(), dot = false)
                if (p.roots.size > 1) Row(Modifier.padding(top = 1.dp), verticalAlignment = Alignment.CenterVertically) {
                    Icon(Icons.Outlined.FolderCopy, null, Modifier.size(11.dp), tint = MakoColors.faint)
                    Spacer(Modifier.width(4.dp))
                    Text(
                        dotted(pluralStringResource(R.plurals.folders_count, p.roots.size, p.roots.size), p.roots.joinToString(", ") { it.label() }),
                        style = MaterialTheme.typography.labelSmall, fontWeight = FontWeight.Normal, color = MakoColors.faint,
                        maxLines = 1, overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            Spacer(Modifier.width(10.dp))
            Column(horizontalAlignment = Alignment.End, verticalArrangement = Arrangement.spacedBy(4.dp)) {
                if (sum.latest > 0) Text(ago(sum.latest), style = MaterialTheme.typography.labelSmall.tabular(), color = MakoColors.faint)
                val unreadLabel = pluralStringResource(R.plurals.n_unread, unread, unread)
                when {
                    sum.needsYou > 0 -> CountBadge(sum.needsYou, MakoColors.statusFill(StatusColors.Needs), Modifier.clearAndSetSemantics {})
                    unread > 0 -> CountBadge(unread, MakoColors.statusFill(StatusColors.Unread), Modifier.clearAndSetSemantics { contentDescription = unreadLabel })
                }
            }
        }
        DropdownMenu(expanded = menu, onDismissRequest = { menu = false }) {
            if (onNew != null) DropdownMenuItem(text = { Text(stringResource(R.string.new_session_here)) },
                leadingIcon = { Icon(Icons.Filled.Add, null) }, onClick = { menu = false; onNew() })
            if (onPin != null) DropdownMenuItem(text = { Text(stringResource(if (p.pinned) R.string.unpin else R.string.pin_to_top)) },
                leadingIcon = { Icon(Icons.Outlined.PushPin, null) }, onClick = { menu = false; onPin() })
        }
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
        modifier.fillMaxWidth().clickable(enabled = enabled, role = Role.Button, onClick = onClick).heightIn(min = 48.dp)
            .padding(horizontal = MakoSpace.Gutter, vertical = 8.dp).alpha(if (enabled) 1f else 0.5f),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Box(Modifier.size(MakoSpace.Lead, 24.dp), contentAlignment = Alignment.Center) { Icon(icon, null, Modifier.size(20.dp), tint = ink) }
        Spacer(Modifier.width(MakoSpace.RowGap))
        Column(Modifier.weight(1f)) {
            Text(title, style = MaterialTheme.typography.titleSmall, color = ink, maxLines = 1, overflow = TextOverflow.Ellipsis)
            if (note.isNotEmpty()) Text(
                note, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 2, overflow = TextOverflow.Ellipsis,
            )
        }
        if (opens) Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, Modifier.size(18.dp), tint = MakoColors.faint)
    }
}

/** ListHeading heads a group of a list: its name, how many it has, and what can be done with them all. */
@Composable
internal fun ListHeading(text: String, count: Int = 0, modifier: Modifier = Modifier, action: String? = null, onAction: () -> Unit = {}) {
    Row(
        modifier.fillMaxWidth().padding(start = MakoSpace.Gutter, end = 6.dp, top = 12.dp).heightIn(min = 30.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        SectionLabel(text)
        if (count > 0) Text(
            "$count", style = MaterialTheme.typography.labelLarge.tabular(), color = MakoColors.faint, modifier = Modifier.padding(start = 6.dp),
        )
        Spacer(Modifier.weight(1f))
        if (action != null) TextButton(onClick = onAction) { Text(action) }
    }
}

/** A heading that folds what is under it away when tapped, and says whether it has. */
@Composable
internal fun FoldHeading(
    text: String,
    count: Int,
    open: Boolean,
    modifier: Modifier = Modifier,
    onToggle: () -> Unit,
) {
    val state = stringResource(if (open) R.string.expanded else R.string.collapsed)
    val turn by animateFloatAsState(
        targetValue = if (open) 0f else -90f,
        animationSpec = MakoMotion.SnappySpring,
        label = "fold",
    )
    Row(
        modifier.fillMaxWidth().semantics { stateDescription = state }.clickable(role = Role.Button, onClick = onToggle)
            .padding(start = MakoSpace.Gutter, end = MakoSpace.Gutter, top = 14.dp, bottom = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        SectionLabel(text)
        // A heading that counts in its own words is given none.
        if (count > 0) {
            Spacer(Modifier.width(6.dp))
            Text(
                "$count",
                style = MaterialTheme.typography.labelLarge.tabular(),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Spacer(Modifier.weight(1f))
        Icon(Icons.Filled.KeyboardArrowDown, null, Modifier.size(20.dp).rotate(turn), tint = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

/**
 * StatusLine says how a project's sessions stand, what needs you first, in
 * the colours of their statuses, then how many there are and where.
 */
@Composable
internal fun StatusLine(
    sum: ProjectSummary, nodes: List<String>, modifier: Modifier = Modifier,
    dot: Boolean = true, headline: String? = null,
) {
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    val needs = if (sum.needsYou > 0) pluralStringResource(R.plurals.n_need_you, sum.needsYou, sum.needsYou) else null
    val working = if (sum.working > 0) pluralStringResource(R.plurals.n_working, sum.working, sum.working) else null
    val total = if (sum.total == 0) stringResource(R.string.no_sessions_short)
    else pluralStringResource(R.plurals.sessions_count, sum.total, sum.total)
    val liveColor = when {
        sum.needsYou > 0 -> StatusColors.Needs
        sum.working > 0 -> StatusColors.Working
        else -> null
    }
    val needsInk = MakoColors.statusInk(StatusColors.Needs)
    val workingInk = MakoColors.statusInk(StatusColors.Working)
    Row(modifier, verticalAlignment = Alignment.CenterVertically) {
        if (dot && liveColor != null) {
            PulsingStatusDot(liveColor, active = true, size = 6.dp)
            Spacer(Modifier.width(6.dp))
        }
        Text(
            buildAnnotatedString {
                fun sep() { if (length > 0) append(" · ") }
                if (needs != null) withStyle(SpanStyle(color = needsInk, fontWeight = FontWeight.SemiBold)) { append(needs) }
                if (working != null) { sep(); withStyle(SpanStyle(color = workingInk, fontWeight = FontWeight.SemiBold)) { append(working) } }
                sep(); append(total)
                if (!headline.isNullOrEmpty() && sum.total > 0) { sep(); append(headline) }
                if (nodes.isNotEmpty()) { sep(); append(nodes.joinToString(", ")) }
            },
            style = MaterialTheme.typography.bodySmall.tabular(),
            color = muted,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
        )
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


/** What a row shows of its session: words, and whether they are a command's. */
internal data class Preview(val text: String, val code: Boolean = false)

/** The last thing each session said, by its ID, with when, so that a list asks again only after it says more. */
private val said = java.util.concurrent.ConcurrentHashMap<String, Pair<Long, String>>()

/**
 * What a row shows: what it waits for you on, an approval's command
 * or a question, else the dialog in its terminal, else the last its agent
 * wrote, read once from its conversation and again only after it writes.
 */
@Composable
internal fun rememberPreview(mesh: Mesh, s: SessionInfo): Preview {
    val asks = when {
        s.asks() -> Preview(s.approval.getQuestions(0).question)
        s.plans() -> Preview(s.approval.detail.lineSequence().firstOrNull { it.isNotBlank() }.orEmpty().trimStart('#', ' '))
        s.hasApproval() -> Preview(s.approval.detail.ifEmpty { s.approval.tool }, code = true)
        s.hasDialog() -> Preview(s.dialog.text)
        else -> null
    }
    if (asks != null) return asks
    val stamp = maxOf(s.lastMessage.millis(), s.statusAt.millis())
    var text by remember(s.id) { mutableStateOf(said[s.id]?.second.orEmpty()) }
    LaunchedEffect(s.id, stamp) {
        if (s.caps and CAP_CHAT == 0) return@LaunchedEffect
        val known = said[s.id]
        if (known != null && known.first >= stamp) return@LaunchedEffect
        try {
            val chat = mesh.daemon.chat(ReadChat.newBuilder().setNodeId(s.nodeId).setSessionId(s.id).build())
            val last = chat.messagesList.lastOrNull { it.role != "tool" && it.tool.isEmpty() && it.text.isNotBlank() }
            // A link reads as its words, without where it leads.
            val words = last?.text.orEmpty().replace(Regex("\\[([^\\]]*)]\\([^)]*\\)"), "$1")
                .replace(Regex("[*_`#>]"), "").replace(Regex("\\s+"), " ").trim().take(240)
            said[s.id] = stamp to words
            text = words
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
        }
    }
    return Preview(text.ifEmpty { s.notice.body.ifEmpty { s.title } })
}
