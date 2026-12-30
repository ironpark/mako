package dev.ironpark.mako.ui

import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.core.Animatable
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.tween
import androidx.compose.animation.slideInVertically
import androidx.compose.animation.slideOutVertically
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectHorizontalDragGestures
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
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
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Card
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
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
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.ironpark.mako.HeldAnswer
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.Risk
import dev.ironpark.mako.risk
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.ApprovalOption
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Question
import dev.ironpark.mako.v2.QuestionAnswer
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.folderName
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
        Icon(MakoIcons.Warn, null, Modifier.size(15.dp), tint = MakoColors.statusInk(StatusColors.Error))
        Spacer(Modifier.width(6.dp))
        Text(riskText(risk), style = MaterialTheme.typography.bodySmall, color = MakoColors.statusInk(StatusColors.Error))
    }
}

/**
 * AnswerButtons deny and allow a call, the one that lets the work go on
 * widest: allowed at a tap, or, with a [risk], held down for. The ways the
 * agent offers to allow such calls from then on are under one button between
 * them, and are no easier than allowing this one.
 */
@Composable
internal fun AnswerButtons(
    risk: Risk?, modifier: Modifier = Modifier, options: List<ApprovalOption> = emptyList(),
    onDeny: () -> Unit, onOption: (ApprovalOption) -> Unit = {}, onAllow: () -> Unit,
) {
    var choosing by remember { mutableStateOf(false) }
    Row(modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        MakoButton(stringResource(R.string.deny), onDeny, weight = Weight.Tonal)
        if (options.isNotEmpty()) MakoButton(stringResource(R.string.always), { choosing = true }, weight = Weight.Tonal)
        if (risk == null) MakoButton(stringResource(R.string.allow), onAllow, Modifier.weight(1f))
        else HoldButton(stringResource(R.string.hold_to_allow), onAllow, Modifier.weight(1f))
    }
    if (choosing) Sheet({ choosing = false }, stringResource(R.string.always), stringResource(R.string.always_note)) {
        Column(Modifier.padding(horizontal = MakoSpace.Gutter), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            for (o in options) {
                val pick = { choosing = false; onOption(o) }
                if (risk == null) Choice(optionLabel(o), onClick = pick) else HoldButton(optionLabel(o), pick, Modifier.fillMaxWidth())
            }
        }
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
    val amber = MakoColors.statusFill(StatusColors.Needs)
    Box(
        modifier.height(42.dp).clip(CircleShape).background(MaterialTheme.colorScheme.primary)
            .drawBehind { drawRect(amber, size = Size(size.width * fill.value, size.height)) }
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
    ) { Text(text, color = if (fill.value > 0.45f) OnAmber else ink, style = MaterialTheme.typography.titleSmall, maxLines = 1, modifier = Modifier.padding(horizontal = 12.dp)) }
}

/** What is read on the amber a button held down fills with. */
private val OnAmber = Color(0xFF1D1200)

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
            val status = if (at > 0) StatusColors.Working else StatusColors.Error
            val ready = abs(at) >= distance
            val ink = if (ready) MaterialTheme.colorScheme.surface else MakoColors.statusInk(status)
            Row(
                Modifier.matchParentSize().clip(MakoShapes.Card).background(MakoColors.statusFill(status).copy(alpha = if (ready) 1f else 0.16f))
                    .padding(horizontal = 18.dp),
                verticalAlignment = Alignment.CenterVertically, horizontalArrangement = if (at > 0) Arrangement.Start else Arrangement.End,
            ) {
                Icon(if (at > 0) MakoIcons.Check else MakoIcons.Close, null, Modifier.size(18.dp), tint = ink)
                Spacer(Modifier.width(6.dp))
                Text(stringResource(if (at > 0) R.string.allow else R.string.deny), color = ink, style = MaterialTheme.typography.titleSmall)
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
    val ground = MaterialTheme.colorScheme.surfaceContainerHigh
    val allow = { mesh.give(s, true) }
    val deny = { mesh.give(s, false) }
    SwipeAnswer(runs && risk == null, onDeny = deny, onAllow = allow, modifier = modifier.padding(horizontal = 6.dp, vertical = 4.dp)) {
        Column(Modifier.fillMaxWidth().clip(MakoShapes.Card).background(ground).clickable(onClick = onOpen).padding(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                SessionAvatar(s, nodes, ground = ground)
                Spacer(Modifier.width(MakoSpace.RowGap))
                Column(Modifier.weight(1f)) {
                    Text(s.label(), style = MaterialTheme.typography.titleSmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    PlaceText(placeOf(project, s, mesh.nodeName(s.nodeId)), nodes.firstOrNull { it.id == s.nodeId })
                }
                Spacer(Modifier.width(8.dp))
                WaitState(s)
            }
            AskWords(mesh, s, Modifier.padding(top = 9.dp))
            if (risk != null && runs) RiskLine(risk, Modifier.padding(top = 8.dp))
            val quick = s.quickQuestion()
            when {
                runs -> AnswerButtons(
                    risk, Modifier.padding(top = 10.dp), s.approval.optionsList, onDeny = deny, onOption = { mesh.give(s, true, it.id) }, onAllow = allow,
                )
                quick != null -> Column(Modifier.padding(top = 9.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    quick.optionsList.forEachIndexed { i, o -> Choice(o.label, o.description) { mesh.pick(s, i) } }
                }
                else -> MakoButton(
                    stringResource(if (s.plans()) R.string.review else if (s.asks() || s.hasDialog() || s.status == "waiting") R.string.answer else R.string.open),
                    onOpen, Modifier.fillMaxWidth().padding(top = 10.dp),
                )
            }
        }
    }
}

/** What a session waits for you on, in a word of its status's colour, and since when. */
@Composable
internal fun WaitState(s: SessionInfo, modifier: Modifier = Modifier) {
    Row(modifier, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        val style = MaterialTheme.typography.bodySmall.tabular()
        Text(s.waitText(), style = style, fontWeight = FontWeight.SemiBold, color = MakoColors.statusInk(s.statusColor()), maxLines = 1)
        Text(ago(s.waitingSince()), style = style, color = MakoColors.faint, maxLines = 1)
    }
}

/** The steps of a plan, as it numbers them; none where it is written otherwise. */
internal fun planSteps(plan: String): List<String> =
    Regex("(?m)^\\s*\\d+[.)]\\s+(.+)$").findAll(plan).map { it.groupValues[1].replace(Regex("[*`]"), "").trim() }.toList()

/** The plan an approval puts to you, whole. */
internal fun Approval.plan(): String = runCatching { JSONObject(input).optString("plan") }.getOrNull().orEmpty().ifEmpty { detail }

/**
 * CommandBox is what a call would run, set into the card that asks for it:
 * the tool and where it runs over it, and the command as it would run.
 * [content] is what else of it is shown under that, once it is [open]ed.
 */
@Composable
internal fun CommandBox(
    s: SessionInfo, modifier: Modifier = Modifier, lines: Int = 4, open: Boolean = false, onOpen: (() -> Unit)? = null, content: @Composable ColumnScope.() -> Unit = {},
) {
    val a = s.approval
    val label = stringResource(if (open) R.string.less else R.string.details)
    Column(
        modifier.fillMaxWidth().clip(MakoShapes.Inset).background(MaterialTheme.colorScheme.background)
            .then(if (onOpen != null) Modifier.clickable(role = Role.Button, onClickLabel = label, onClick = onOpen) else Modifier).padding(horizontal = 11.dp, vertical = 8.dp),
    ) {
        Row(horizontalArrangement = Arrangement.spacedBy(12.dp), verticalAlignment = Alignment.CenterVertically) {
            Text(a.tool, Modifier.weight(1f), style = MaterialTheme.typography.labelMedium, color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis)
            val folder = folderName(s.project)
            if (folder.isNotEmpty()) Text(
                if (s.branch.isEmpty()) folder else "$folder (${s.branch})", style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily,
                color = MakoColors.faint, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.atMost(0.7f),
            )
            if (onOpen != null) Icon(MakoIcons.Down, null, Modifier.size(14.dp).rotate(if (open) 180f else 0f), tint = MakoColors.faint)
        }
        Text(
            a.detail.ifEmpty { a.tool }, style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily, lineHeight = 18.sp,
            maxLines = lines, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 3.dp),
        )
        content()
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
    val title = when {
        s.hasAuthError() && !s.ended() -> s.authError.summary.ifEmpty { stringResource(R.string.auth_error_title) }
        s.wantsSecret() -> stringResource(R.string.secret_wanted, a.detail)
        s.plans() -> stringResource(R.string.plan_ready)
        s.asks() -> a.getQuestions(0).question
        s.hasApproval() -> a.said().ifEmpty { stringResource(R.string.approval_title, a.tool) }
        s.hasDialog() -> stringResource(R.string.dialog_title)
        s.status == "error" -> stringResource(R.string.stopped_on_error)
        else -> stringResource(R.string.waits_for_reply)
    }
    val body = when {
        s.hasAuthError() && !s.ended() -> s.authError.guidance
        s.asksToRun() || s.asks() || s.wantsSecret() -> ""
        else -> said.text
    }
    val steps = if (s.plans()) remember(a.input) { planSteps(a.plan()) } else emptyList()
    Column(modifier) {
        QuestionText(title)
        if (body.isNotEmpty()) Text(
            body, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = if (steps.isEmpty()) 3 else 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 3.dp),
        )
        if (steps.isNotEmpty()) PlanSteps(steps, Modifier.padding(top = 7.dp))
        if (s.asksToRun() && a.detail.isNotEmpty()) CommandBox(s, Modifier.padding(top = 9.dp))
    }
}

/** What is asked, as the largest words of the card that asks it. */
@Composable
internal fun QuestionText(text: String, modifier: Modifier = Modifier) = Text(
    text, modifier, style = MaterialTheme.typography.titleMedium, fontSize = 16.sp, lineHeight = 22.sp, maxLines = 4, overflow = TextOverflow.Ellipsis,
)

/** The first steps of a plan, and how many follow. */
@Composable
internal fun PlanSteps(steps: List<String>, modifier: Modifier = Modifier, most: Int = 3) {
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    Column(modifier, verticalArrangement = Arrangement.spacedBy(3.dp)) {
        steps.take(most).forEachIndexed { i, step ->
            Row {
                Text("${i + 1}", Modifier.width(18.dp), style = MaterialTheme.typography.bodyMedium.tabular(), color = MakoColors.faint)
                Text(step, style = MaterialTheme.typography.bodyMedium, maxLines = 2, overflow = TextOverflow.Ellipsis)
            }
        }
        if (steps.size > most) Text(
            pluralStringResource(R.plurals.more_steps, steps.size - most, steps.size - most), Modifier.padding(start = 18.dp),
            style = MaterialTheme.typography.bodySmall, color = muted,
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
                Icon(if (a.allow) MakoIcons.Check else MakoIcons.Close, null, Modifier.size(16.dp))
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
