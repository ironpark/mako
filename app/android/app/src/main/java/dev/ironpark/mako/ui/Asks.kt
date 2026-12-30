package dev.ironpark.mako.ui

import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.core.Animatable
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.tween
import androidx.compose.animation.slideInVertically
import androidx.compose.animation.slideOutVertically
import androidx.compose.foundation.background
import androidx.compose.foundation.gestures.detectHorizontalDragGestures
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.outlined.WarningAmber
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Card
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.minimumInteractiveComponentSize
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.HeldAnswer
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.Risk
import dev.ironpark.mako.risk
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.QuestionAnswer
import dev.ironpark.mako.v2.SessionInfo
import kotlin.math.abs
import kotlin.math.max
import kotlin.math.min
import kotlin.math.roundToInt
import kotlinx.coroutines.launch
import org.json.JSONObject

// What an agent waits for you on, answered where it is seen. An answer is
// held a moment, to be taken back (AnswerQueue); one that cannot be taken
// back once it runs is held down for instead of tapped, and nothing answers
// several at once.

/** Allows or denies what s asks, a moment from now. */
internal fun Mesh.give(s: SessionInfo, allow: Boolean, option: String = "", message: String = "") = answers.give(
    HeldAnswer(s.nodeId, s.id, s.approval.id, allow, option, message, what = s.approval.detail.lineSequence().firstOrNull().orEmpty().ifEmpty { s.approval.tool }),
)

/** Answers the one question s asks with its option at index, a moment from now. */
internal fun Mesh.pick(s: SessionInfo, index: Int) = answers.give(
    HeldAnswer(
        s.nodeId, s.id, s.approval.id, allow = true, picked = listOf(QuestionAnswer.newBuilder().addPicked(index).build()),
        what = s.approval.getQuestions(0).getOptions(index).label,
    ),
)

/** Whether what s waits on is a tool's call, allowed or denied: not a question, a plan or a secret. */
internal fun SessionInfo.asksToRun(): Boolean = hasApproval() && !asks() && !plans() && !wantsSecret()

@Composable
internal fun riskText(risk: Risk): String = stringResource(
    when (risk) {
        Risk.Deletes -> R.string.risk_deletes
        Risk.Discards -> R.string.risk_discards
        Risk.Publishes -> R.string.risk_publishes
        Risk.Elevates -> R.string.risk_elevates
        Risk.RunsDownload -> R.string.risk_runs_download
    },
)

/** RiskLine says what allowing a call does that cannot be taken back, over its buttons. */
@Composable
internal fun RiskLine(risk: Risk, modifier: Modifier = Modifier) {
    Row(modifier, verticalAlignment = Alignment.CenterVertically) {
        Icon(Icons.Outlined.WarningAmber, null, Modifier.size(15.dp), tint = MakoColors.statusInk(StatusColors.Error))
        Spacer(Modifier.width(6.dp))
        Text(riskText(risk), style = MaterialTheme.typography.bodySmall, color = MakoColors.statusInk(StatusColors.Error))
    }
}

/** AnswerButtons deny and allow a call: allowed at a tap, or, with a risk, held down for. */
@Composable
internal fun AnswerButtons(risk: Risk?, modifier: Modifier = Modifier, onDeny: () -> Unit, onAllow: () -> Unit) {
    Row(modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        FilledTonalButton(onClick = onDeny, modifier = Modifier.weight(1f).pressScale()) { Text(stringResource(R.string.deny), maxLines = 1) }
        if (risk == null) Button(onClick = onAllow, modifier = Modifier.weight(1f).pressScale()) { Text(stringResource(R.string.allow), maxLines = 1) }
        else HoldButton(stringResource(R.string.hold_to_allow), onAllow, Modifier.weight(1.4f))
    }
}

/**
 * HoldButton acts once it has been held down for a moment, filling as it is;
 * let go before, it does nothing. To accessibility, which has no holding
 * down, it is a button.
 */
@Composable
internal fun HoldButton(text: String, onHeld: () -> Unit, modifier: Modifier = Modifier) {
    val held by rememberUpdatedState(onHeld)
    val fill = remember { Animatable(0f) }
    val scope = rememberCoroutineScope()
    val haptic = LocalHapticFeedback.current
    val ink = MaterialTheme.colorScheme.onPrimary
    Box(
        modifier.minimumInteractiveComponentSize().height(40.dp).clip(CircleShape).background(MaterialTheme.colorScheme.primary)
            .drawBehind { drawRect(ink.copy(alpha = 0.28f), size = Size(size.width * fill.value, size.height)) }
            .semantics(mergeDescendants = true) {
                role = Role.Button
                onClick { held(); true }
            }
            .pointerInput(Unit) {
                detectTapGestures(onPress = {
                    val filling = scope.launch {
                        fill.animateTo(1f, tween(MakoMotion.HoldMs, easing = LinearEasing))
                        haptic.performHapticFeedback(HapticFeedbackType.Confirm)
                        held()
                    }
                    tryAwaitRelease()
                    if (filling.isActive) filling.cancel()
                    scope.launch { fill.animateTo(0f, MakoMotion.SnappySpring) }
                })
            },
        contentAlignment = Alignment.Center,
    ) { Text(text, color = ink, style = MaterialTheme.typography.labelLarge, maxLines = 1, modifier = Modifier.padding(horizontal = 12.dp)) }
}

/** How far a row is swiped before letting go answers it. */
private val SwipeDistance = 92.dp

/**
 * SwipeAnswer lets a call be allowed by a swipe to the right and denied by one
 * to the left, naming under the finger what letting go there does. The row
 * comes back where it was: it leaves the list by being answered, not by being
 * thrown off it.
 */
@Composable
internal fun SwipeAnswer(enabled: Boolean, onDeny: () -> Unit, onAllow: () -> Unit, modifier: Modifier = Modifier, content: @Composable () -> Unit) {
    val offset = remember { Animatable(0f) }
    val scope = rememberCoroutineScope()
    val haptic = LocalHapticFeedback.current
    val deny by rememberUpdatedState(onDeny)
    val allow by rememberUpdatedState(onAllow)
    val distance = with(LocalDensity.current) { SwipeDistance.toPx() }
    Box(
        if (!enabled) modifier else modifier.pointerInput(Unit) {
            fun settle(answer: Boolean) {
                val at = offset.value
                scope.launch { offset.animateTo(0f, MakoMotion.SnappySpring) }
                if (answer && at >= distance) allow() else if (answer && at <= -distance) deny()
            }
            detectHorizontalDragGestures(onDragEnd = { settle(true) }, onDragCancel = { settle(false) }) { change, amount ->
                change.consume()
                val before = offset.value
                // Past where it answers it resists, for there is no further to go.
                val now = before + if (abs(before) > distance && amount * before > 0) amount * 0.3f else amount
                if (abs(before) < distance && abs(now) >= distance) haptic.performHapticFeedback(HapticFeedbackType.GestureThresholdActivate)
                scope.launch { offset.snapTo(now) }
            }
        },
    ) {
        val at = offset.value
        if (at != 0f) {
            val ready = abs(at) >= distance
            val ink = if (!ready) MaterialTheme.colorScheme.onSurfaceVariant else MakoColors.statusInk(if (at > 0) StatusColors.Working else StatusColors.Error)
            Row(
                Modifier.matchParentSize().padding(horizontal = 24.dp), verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = if (at > 0) Arrangement.Start else Arrangement.End,
            ) {
                Icon(if (at > 0) Icons.Filled.Check else Icons.Filled.Close, null, Modifier.size(18.dp), tint = ink)
                Spacer(Modifier.width(6.dp))
                Text(stringResource(if (at > 0) R.string.allow else R.string.deny), color = ink, style = MaterialTheme.typography.labelLarge)
            }
        }
        Box(Modifier.offset { IntOffset(offset.value.roundToInt(), 0) }) { content() }
    }
}

/**
 * AskCard is what a session waits for you on, in full, where the list has it:
 * who asks, what, and its answers, where they are few enough to be given
 * here; what wants reading or typing first is opened.
 */
@Composable
internal fun AskCard(mesh: Mesh, nodes: List<Node>, s: SessionInfo, project: ProjectItem?, onOpen: () -> Unit, modifier: Modifier = Modifier) {
    LocalNow.current
    val risk = remember(s.approval) { s.approval.risk() }
    val runs = s.asksToRun()
    val colors = MaterialTheme.colorScheme
    SwipeAnswer(runs && risk == null, onDeny = { mesh.give(s, false) }, onAllow = { mesh.give(s, true) }, modifier = modifier.padding(horizontal = 12.dp, vertical = 4.dp)) {
        Surface(onClick = onOpen, shape = MakoShapes.Card, color = colors.surfaceContainerLow, modifier = Modifier.fillMaxWidth()) {
            Column(Modifier.padding(start = 14.dp, end = 14.dp, top = 12.dp, bottom = 10.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    SessionAvatar(s, nodes, size = 28.dp)
                    Spacer(Modifier.width(9.dp))
                    Column(Modifier.weight(1f)) {
                        Text(s.label(), style = MaterialTheme.typography.labelLarge, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Text(
                            placeOf(project, s, mesh.nodeName(s.nodeId)), style = MaterialTheme.typography.labelSmall,
                            fontWeight = FontWeight.Normal, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        )
                    }
                    Spacer(Modifier.width(8.dp))
                    Text(ago(s.waitingSince()), style = MaterialTheme.typography.labelSmall.tabular(), color = MakoColors.faint)
                }
                AskWords(mesh, s, Modifier.padding(top = 9.dp))
                if (risk != null && runs) RiskLine(risk, Modifier.padding(top = 8.dp))
                val quick = s.quickQuestion()
                when {
                    runs -> AnswerButtons(risk, Modifier.padding(top = 8.dp), onDeny = { mesh.give(s, false) }, onAllow = { mesh.give(s, true) })
                    quick != null -> Column(Modifier.padding(top = 6.dp)) {
                        quick.optionsList.forEachIndexed { i, o ->
                            FilledTonalButton(
                                onClick = { mesh.pick(s, i) },
                                modifier = Modifier.fillMaxWidth().pressScale(),
                            ) { Text(o.label, maxLines = 1, overflow = TextOverflow.Ellipsis) }
                        }
                    }
                    else -> Button(onClick = onOpen, modifier = Modifier.fillMaxWidth().padding(top = 8.dp).pressScale()) {
                        Text(stringResource(if (s.plans()) R.string.review else if (s.asks() || s.hasDialog() || s.status == "waiting") R.string.answer else R.string.open))
                    }
                }
            }
        }
    }
}

/** The question s asks, where one tap answers it: one, of one choice among a few. */
internal fun SessionInfo.quickQuestion(): Question? =
    if (!asks() || approval.questionsCount != 1) null
    else approval.getQuestions(0).takeIf { !it.multiSelect && it.optionsCount in 1..4 }

/** What s waits on, as a question, and the command it would run, as it would run. */
@Composable
private fun AskWords(mesh: Mesh, s: SessionInfo, modifier: Modifier = Modifier) {
    val said = rememberPreview(mesh, s)
    val a = s.approval
    val input = remember(a.input) { runCatching { JSONObject(a.input) }.getOrNull() }
    val title = when {
        s.hasAuthError() && !s.ended() -> s.authError.summary.ifEmpty { stringResource(R.string.auth_error_title) }
        s.wantsSecret() -> stringResource(R.string.secret_wanted, a.detail)
        s.plans() -> stringResource(R.string.plan_ready)
        s.asks() -> a.getQuestions(0).question
        s.hasApproval() -> input?.optString("description").orEmpty().ifEmpty { stringResource(R.string.approval_title, a.tool) }
        s.hasDialog() -> stringResource(R.string.dialog_title)
        s.status == "error" -> stringResource(R.string.stopped_on_error)
        else -> stringResource(R.string.waits_for_reply)
    }
    val body = when {
        s.hasAuthError() && !s.ended() -> s.authError.guidance
        s.asksToRun() || s.asks() || s.wantsSecret() -> ""
        else -> said.text
    }
    Column(modifier) {
        Text(title, style = MaterialTheme.typography.titleMedium, maxLines = 3, overflow = TextOverflow.Ellipsis)
        if (body.isNotEmpty()) Text(
            body, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = 3, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 2.dp),
        )
        if (s.asksToRun() && a.detail.isNotEmpty()) Text(
            a.detail, style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace, maxLines = 4, overflow = TextOverflow.Ellipsis,
            modifier = Modifier.padding(top = 7.dp).fillMaxWidth().background(MaterialTheme.colorScheme.surfaceContainerHighest, MakoShapes.Inset)
                .padding(horizontal = 11.dp, vertical = 8.dp),
        )
    }
}

/**
 * UndoBar says what was just answered while it can still be taken back, and
 * takes it back: the latest of those held, or of session's alone.
 */
@Composable
internal fun UndoBar(mesh: Mesh, modifier: Modifier = Modifier, session: SessionInfo? = null) {
    val held by mesh.answers.held.collectAsState()
    val now = held.lastOrNull { !it.sending && (session == null || (it.node == session.nodeId && it.session == session.id)) }
    // What it said stays on it while it leaves.
    var shown by remember { mutableStateOf<HeldAnswer?>(null) }
    if (now != null) shown = now
    AnimatedVisibility(
        now != null, modifier,
        enter = slideInVertically(MakoMotion.snappySpring()) { it } + MakoMotion.fadeEnter, exit = slideOutVertically { it } + MakoMotion.fadeExit,
    ) {
        val a = shown ?: return@AnimatedVisibility
        Surface(
            shape = CircleShape, color = MaterialTheme.colorScheme.inverseSurface, contentColor = MaterialTheme.colorScheme.inverseOnSurface,
            modifier = Modifier.padding(horizontal = 16.dp, vertical = 6.dp).widthIn(max = 520.dp).fillMaxWidth().semantics { liveRegion = LiveRegionMode.Polite },
        ) {
            Row(Modifier.padding(start = 16.dp, end = 4.dp).heightIn(min = 46.dp), verticalAlignment = Alignment.CenterVertically) {
                Icon(if (a.allow) Icons.Filled.Check else Icons.Filled.Close, null, Modifier.size(16.dp))
                Spacer(Modifier.width(8.dp))
                Text(
                    dotted(stringResource(if (a.picked.isNotEmpty()) R.string.answered else if (a.allow) R.string.allowed else R.string.denied), a.what), style = MaterialTheme.typography.bodyMedium,
                    maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f),
                )
                TextButton(onClick = { mesh.answers.undo(a) }, colors = ButtonDefaults.textButtonColors(contentColor = MaterialTheme.colorScheme.inverseOnSurface)) {
                    Text(stringResource(R.string.undo), fontWeight = FontWeight.Bold)
                }
            }
        }
    }
}
