package dev.ironpark.mako.ui

import android.text.format.DateUtils
import android.widget.Toast
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.lerp
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.google.protobuf.Timestamp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.AgentInfo
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import java.security.MessageDigest
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.launch

/** CapChat is the bit of SessionInfo.caps saying its conversation can be read. */
const val CAP_CHAT = 1

/** CapAnswerKeys is the bit of SessionInfo.caps saying its questions are answered by AnswerQuestion. */
const val CAP_ANSWER_KEYS = 8

/** CapSideQuestion is the bit of SessionInfo.caps saying side questions (/btw) are answered natively. */
const val CAP_SIDE_QUESTION = 16

/** CapDirectSSH is the bit of SessionInfo.caps marking a direct-SSH session with no remote makod. */
const val CAP_DIRECT_SSH = 1 shl 5

/** CapOMPRPC is the bit of SessionInfo.caps saying the session uses OMP's native RPC protocol. */
const val CAP_OMP_RPC = 1 shl 7

/** Dynamic per-session rewind, tip-fork, and goal capability bits (bits 8..11 rev 77; bit 17 rev 78). */
const val CAP_REWIND = 1 shl 8
const val CAP_REWIND_BY_MESSAGE_ID = 1 shl 9
const val CAP_REWIND_FRESH = 1 shl 10
const val CAP_FORK_TIP = 1 shl 11
const val CAP_GOAL = 1 shl 17

/** Reports whether the session uses OMP's native RPC control plane. */
fun SessionInfo.isOmpRpc(): Boolean =
    (caps and CAP_OMP_RPC) != 0 || agentProtocol == "omp-rpc"

/**
 * Reports whether [msg] at [userTurnIndex] supports conversation rewind on this
 * session, using dynamic SessionInfo.caps on revision >= 77 nodes and a
 * legacy compatibility fallback on older daemons.
 */
fun SessionInfo.canRewindConversation(
    msg: ChatMessage,
    userTurnIndex: Int,
    fullHistory: Boolean,
    supportsProviderParity: Boolean,
): Boolean {
    if (msg.role != "user" || userTurnIndex < 0) return false
    if (supportsProviderParity) {
        if ((caps and CAP_REWIND) != 0) {
            if (conversationId.isEmpty()) return false
            return ((caps and CAP_REWIND_BY_MESSAGE_ID) != 0 && msg.id.isNotEmpty()) || fullHistory
        }
        if ((caps and CAP_REWIND_FRESH) != 0) {
            return fullHistory && userTurnIndex == 0
        }
        return false
    }
    if (conversationId.isEmpty()) return false
    return when (agent) {
        "claude" -> msg.id.isNotEmpty() || fullHistory
        "codex" -> fullHistory
        else -> headless && agentProtocol != "omp-rpc" && fullHistory && userTurnIndex == 0
    }
}

/** Reports whether the session supports cloning its current conversation tip (revision 77). */
fun SessionInfo.canForkConversationTip(supportsProviderParity: Boolean): Boolean =
    supportsProviderParity && state == "running" && conversationId.isNotEmpty() && (caps and CAP_FORK_TIP) != 0

/**
 * Reports whether this session supports verified-anchor BranchSessionFromTurn
 * (revision 78). Strictly requires [supportsBranchSession] (>= 78) and
 * [CAP_CHAT], rejecting direct-SSH ([CAP_DIRECT_SSH]) and plain shell sessions
 * while allowing rev-78 SSH-tunneled makod nodes.
 */
fun SessionInfo.supportsBranching(supportsBranchSession: Boolean): Boolean {
    if (!supportsBranchSession) return false
    if (agent.isEmpty() || agent == "shell") return false
    if ((caps and CAP_DIRECT_SSH) != 0) return false
    return (caps and CAP_CHAT) != 0
}

/**
 * Reports whether [msg] at [userTurnIndex] supports verified-anchor
 * BranchSessionFromTurn (revision 78).
 */
fun SessionInfo.canBranchFromTurn(
    msg: ChatMessage,
    userTurnIndex: Int,
    supportsBranchSession: Boolean,
): Boolean =
    supportsBranching(supportsBranchSession) && msg.role == "user" && userTurnIndex >= 0

/** Trims only ASCII prompt boundary whitespace (' ', '\t', '\n', '\r'), matching Go protocol.TrimPromptSpace. */
internal fun trimPromptSpace(text: String): String =
    text.trim { it == ' ' || it == '\t' || it == '\n' || it == '\r' }

/** Canonical lowercase hex SHA-256 of a normalized user prompt, matching Go protocol.PromptSHA256. */
fun promptSha256(text: String): String {
    val norm = trimPromptSpace(text.replace("\r\n", "\n").replace('\r', '\n'))
    val digest = java.security.MessageDigest.getInstance("SHA-256").digest(norm.toByteArray(Charsets.UTF_8))
    return digest.joinToString("") { "%02x".format(it) }
}

/** Whether the session can answer side questions natively or through a read-only chat fallback. */
fun SessionInfo.supportsSideQuestion(): Boolean =
    (caps and CAP_SIDE_QUESTION) != 0 || (caps and CAP_CHAT) != 0

/** Whether the session's approval is questions its agent asks, answered rather than allowed. */
fun SessionInfo.asks(): Boolean = hasApproval() && approval.questionsCount > 0

/** Whether the session's approval is a plan its agent puts to you, approved into a mode to carry it out in. */
fun SessionInfo.plans(): Boolean = hasApproval() && approval.kind == KIND_EXIT_PLAN

/** The kind of call that puts a plan to the user, as Approval.kind names it. */
const val KIND_EXIT_PLAN = "exit_plan"

/**
 * The kind of approval that asks the user for a secret (protocol.ToolSecret,
 * revision 62): answered only by typing it into its card, sealed, never
 * allowed blind from a notification or a list, nor left to the terminal.
 */
const val KIND_SECRET = "secret"

/** The kind of an approval that lets an agent write to those of another project. */
const val KIND_PROJECT_MESSAGE = "project_message"

/** The kind of an approval that lets an agent start one in another project. */
const val KIND_PROJECT_START = "project_start"

/** Whether the session's approval asks for a secret, typed into its card. */
fun SessionInfo.wantsSecret(): Boolean = hasApproval() && approval.kind == KIND_SECRET

/** Whether s has messages for another project that wait for you to allow them. */
fun SessionInfo.writesElsewhere(): Boolean = hasApproval() && approval.kind == KIND_PROJECT_MESSAGE

/** Whether s would start an agent in another project, which waits for you to allow it. */
fun SessionInfo.startsElsewhere(): Boolean = hasApproval() && approval.kind == KIND_PROJECT_START

/** What a session is called: its name, else its auto title, else its title, else its agent. */
fun SessionInfo.label(): String = name.ifEmpty { autoTitle.ifEmpty { title.ifEmpty { agent } } }.trimStart('✳', '◐', '◑', '◒', '◓', ' ')

/** Whether the session's agent waits for the user, one way or another. */
fun SessionInfo.needsYou(): Boolean =
    (hasAuthError() && !ended()) ||
        hasApproval() ||
        status == "waiting" ||
        (status == "error" && !ended() && (attentionSeq == 0L || attentionSeq > seenSeq))

/** Whether the session's program has ended, or not begun again. */
fun SessionInfo.ended(): Boolean = state == "exited" || state == "stopped"

/** Whether the session's agent is at work (on a turn or compacting). */
fun SessionInfo.working(): Boolean = (status == "working" || status == "compacting") && state == "running"

/** The colour of a session's status, one of [StatusColors]; as a dot, through [MakoColors.statusFill]. */
fun SessionInfo.statusColor(): Color = when {
    hasAuthError() && !ended() -> StatusColors.Error
    hasApproval() -> StatusColors.Needs
    ended() -> StatusColors.Idle
    status == "error" -> StatusColors.Error
    status == "compacting" -> StatusColors.Compacting
    status == "working" -> StatusColors.Working
    status == "waiting" -> StatusColors.Needs
    // What ended says so until it is looked at; then it is at rest as any other.
    status == "done" && isUnread() -> StatusColors.Unread
    else -> StatusColors.Idle
}

@Composable
fun SessionInfo.statusText(): String = when {
    hasAuthError() && !ended() -> stringResource(R.string.status_auth_error)
    hasApproval() -> stringResource(R.string.status_approval)
    state == "exited" -> stringResource(R.string.status_exited)
    state == "stopped" -> stringResource(R.string.status_stopped)
    state == "starting" -> stringResource(R.string.status_starting)
    status == "error" -> stringResource(R.string.status_error)
    status == "compacting" -> stringResource(R.string.status_compacting)
    status == "working" -> stringResource(R.string.status_working)
    status == "waiting" -> stringResource(R.string.status_waiting)
    status == "done" -> stringResource(R.string.status_done)
    else -> stringResource(R.string.status_idle)
}

/** When the session last did anything: printed, or changed its status. */
fun SessionInfo.lastActive(): Long = maxOf(lastOutput.millis(), statusAt.millis(), startedAt.millis())

fun Timestamp.millis(): Long = seconds * 1000 + nanos / 1_000_000

/**
 * How long ago millis was, as "5 min. ago" in the phone's language; under
 * a minute, or ahead of this phone's clock, "just now".
 */
@Composable
fun ago(millis: Long): String {
    if (millis <= 0) return ""
    val now = System.currentTimeMillis()
    if (now - millis < DateUtils.MINUTE_IN_MILLIS) return stringResource(R.string.just_now)
    return DateUtils.getRelativeTimeSpanString(millis, now, DateUtils.MINUTE_IN_MILLIS, DateUtils.FORMAT_ABBREV_RELATIVE).toString()
}

/** An agent's colour, from 0xRRGGBBAA; null for none. */
fun AgentInfo.tint(): Color? {
    if (color == 0) return null
    val c = color.toLong() and 0xFFFFFFFFL
    return Color(
        red = ((c shr 24) and 0xFF).toInt(),
        green = ((c shr 16) and 0xFF).toInt(),
        blue = ((c shr 8) and 0xFF).toInt(),
        alpha = (c and 0xFF).toInt(),
    )
}

/** The colour of agent on its node, or one of its own from its name. */
fun agentColor(nodes: List<Node>, node: String, agent: String): Color =
    nodes.firstOrNull { it.id == node }?.agentsList?.firstOrNull { it.name == agent }?.tint()
        ?: Palette[(agent.hashCode() and 0x7fffffff) % Palette.size]

private val Palette = listOf(
    Color(0xFFD97757), Color(0xFF7C66E8), Color(0xFF3B82F6), Color(0xFF14B8A6),
    Color(0xFFF59E0B), Color(0xFFEC4899), Color(0xFF22C55E),
)

/** The icon of a computer, by its system. */
fun osIcon(os: String): ImageVector = when (os) {
    "darwin" -> MakoIcons.Laptop
    "android" -> MakoIcons.Phone
    "linux" -> MakoIcons.Server
    else -> MakoIcons.Computer
}

/** A computer's system, by its name. */
fun osName(os: String): String = when (os) {
    "darwin" -> "macOS"
    "windows" -> "Windows"
    "linux" -> "Linux"
    "android" -> "Android"
    else -> os
}

/** The parts that are there, with dots between. */
fun dotted(vararg parts: String?): String = parts.filterNot { it.isNullOrEmpty() }.joinToString(" · ")

@Composable
fun Dot(color: Color, modifier: Modifier = Modifier, size: Dp = 10.dp) {
    Box(modifier.size(size).background(color, CircleShape))
}

/** The width a status's dot is drawn at, and of the ground kept clear round it. */
private val StatusDot = 10.dp
private val StatusDotRing = 2.5.dp

/**
 * AgentAvatar is an agent's desktop glyph in its colour on a disc of no
 * colour, so that the one that stands out is the status, a dot on its
 * corner. [ground] is what the avatar stands on, which the dot is cut out of.
 */
@Composable
fun AgentAvatar(
    agent: String, color: Color, status: Color?, modifier: Modifier = Modifier, size: Dp = 40.dp,
    ground: Color = MaterialTheme.colorScheme.surface, disc: Boolean = true,
) {
    val ink = if (LocalMakoDark.current) color else lerp(color, Color.Black, 0.22f)
    Box(modifier.size(size)) {
        Box(
            Modifier.size(size).clip(CircleShape).background(if (disc) MaterialTheme.colorScheme.surfaceContainerHighest else Color.Transparent),
            contentAlignment = Alignment.Center,
        ) {
            val glyph = agentDrawable(agent)
            if (glyph != null) Icon(painterResource(glyph), agent, Modifier.size(size * 0.5f), tint = ink)
            else Text(agent.take(1).uppercase(), color = ink, fontWeight = FontWeight.Bold, fontSize = (size.value * 0.42f).sp)
        }
        if (status != null) Box(
            Modifier.align(Alignment.BottomEnd).offset(StatusDotRing, StatusDotRing).size(StatusDot + StatusDotRing * 2)
                .background(ground, CircleShape).padding(StatusDotRing).background(MakoColors.statusFill(status), CircleShape),
        )
    }
}

/** Pill is a small label in a colour of its own: a status, a count. */
@Composable
fun Pill(text: String, color: Color, modifier: Modifier = Modifier) {
    Surface(color = color.copy(alpha = 0.14f), shape = RoundedCornerShape(50), modifier = modifier) {
        Row(
            Modifier.padding(horizontal = 10.dp, vertical = 4.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.Center,
        ) {
            Dot(MakoColors.statusFill(color), size = 7.dp)
            Spacer(Modifier.width(6.dp))
            Text(text, color = MakoColors.statusInk(color), style = MaterialTheme.typography.labelMedium, fontWeight = FontWeight.SemiBold)
        }
    }
}

/** actor runs work, showing its failure as a toast. */
@Composable
fun actor(): (suspend () -> Unit) -> Unit {
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    return { work ->
        scope.launch {
            try {
                work()
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                Toast.makeText(context, e.message, Toast.LENGTH_LONG).show()
            }
        }
    }
}

@Composable
fun TextDialog(
    title: String,
    initial: String,
    onDismiss: () -> Unit,
    hint: String = "",
    action: String = title,
    allowEmpty: Boolean = false,
    onDone: (String) -> Unit,
) {
    var text by remember { mutableStateOf(initial) }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(title) },
        text = {
            OutlinedTextField(
                value = text, onValueChange = { text = it }, singleLine = true,
                placeholder = { if (hint.isNotEmpty()) Text(hint) }, modifier = Modifier.fillMaxWidth(),
            )
        },
        confirmButton = {
            TextButton(enabled = allowEmpty || text.isNotBlank(), onClick = { onDone(text.trim()) }) { Text(action) }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } },
    )
}

/** RenameDialog names a session; left empty, it goes back to its title. */
@Composable
fun RenameDialog(mesh: Mesh, s: SessionInfo, onDismiss: () -> Unit) {
    val act = actor()
    TextDialog(
        title = stringResource(R.string.rename), initial = s.name, hint = s.label(), allowEmpty = true,
        onDismiss = onDismiss,
        onDone = { name ->
            onDismiss()
            act { mesh.renameSession(s, name) }
        },
    )
}

internal fun agentDrawable(agent: String): Int? = when (agent.lowercase()) {
    "claude" -> R.drawable.ic_agent_claude
    "codex" -> R.drawable.ic_agent_codex
    "agy", "antigravity" -> R.drawable.ic_agent_agy
    "opencode" -> R.drawable.ic_agent_opencode
    "omo" -> R.drawable.ic_agent_omo
    "omp" -> R.drawable.ic_agent_omp
    "pi" -> R.drawable.ic_agent_pi
    else -> null
}

/**
 * StopDialog asks before a session is stopped: its agent ends, and what it
 * was doing with it, which is not undone from here.
 */
@Composable
fun StopDialog(s: SessionInfo, onDismiss: () -> Unit, onStop: () -> Unit) {
    AlertDialog(
        onDismissRequest = onDismiss,
        icon = { Icon(MakoIcons.Stop, null) },
        title = { Text(stringResource(R.string.stop_session_title, s.label())) },
        text = { Text(stringResource(R.string.stop_session_body)) },
        confirmButton = {
            TextButton(
                onClick = { onDismiss(); onStop() },
                colors = androidx.compose.material3.ButtonDefaults.textButtonColors(contentColor = MaterialTheme.colorScheme.error),
            ) { Text(stringResource(R.string.stop)) }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } },
    )
}
