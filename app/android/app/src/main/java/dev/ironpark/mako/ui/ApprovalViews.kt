package dev.ironpark.mako.ui

import androidx.compose.animation.animateContentSize
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.IntrinsicSize
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.isSensitiveData
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.content.edit
import dev.ironpark.mako.R
import dev.ironpark.mako.risk
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.ApprovalOption
import dev.ironpark.mako.v2.AuthError
import dev.ironpark.mako.v2.ScreenDialog
import dev.ironpark.mako.v2.SessionInfo
import kotlin.math.max
import kotlin.math.min
import org.json.JSONObject

/**
 * DiffLine is a line of an edit as shown: ' ' kept, '-' taken out, '+' put
 * in, '@' where another part of the file starts. [number] is its place in the
 * file it is in, the new one for a line kept; 0 where that is not known.
 */
internal data class DiffLine(val mark: Char, val text: String, val number: Long = 0)

/**
 * editLines is an edit of old into new as lines: the lines both start and
 * end with kept, and what lies between them taken out, then put in.
 */
internal fun editLines(old: String, new: String): List<DiffLine> {
    val a = if (old.isEmpty()) emptyList() else old.split('\n')
    val b = if (new.isEmpty()) emptyList() else new.split('\n')
    var head = 0
    while (head < a.size && head < b.size && a[head] == b[head]) head++
    var tail = 0
    while (tail < a.size - head && tail < b.size - head && a[a.size - 1 - tail] == b[b.size - 1 - tail]) tail++
    return a.take(head).map { DiffLine(' ', it) } +
        a.subList(head, a.size - tail).map { DiffLine('-', it) } +
        b.subList(head, b.size - tail).map { DiffLine('+', it) } +
        a.takeLast(tail).map { DiffLine(' ', it) }
}

/**
 * patchLines are what a patch, a unified diff or an agent's own, does to its
 * files. The name of the first is left out, as it stands over them; those of
 * the others, and what is done to a file besides changing its lines, are
 * lines of their own, so that nothing the patch does goes unsaid.
 */
internal fun patchLines(patch: String): List<DiffLine> = buildList {
    val lines = patch.trimEnd('\n').split('\n')
    var files = 0
    var hunks = 0
    var inHunk = false
    // The next line's place in the old file and in the new, once a hunk says them.
    var old = 0L
    var new = 0L
    fun say(text: String) { add(DiffLine(' ', text)) }
    fun file(name: String, content: Boolean) {
        if (files++ > 0) say(name)
        hunks = 0
        inHunk = content
    }
    var i = 0
    while (i < lines.size) {
        val l = lines[i++]
        val next = lines.getOrNull(i).orEmpty()
        when {
            // In a hunk this is as well a line taken out that starts with two dashes, unless another hunk follows.
            l.startsWith("--- ") && next.startsWith("+++ ") && (!inHunk || lines.getOrNull(i + 1).orEmpty().startsWith("@@")) -> {
                i++
                if (next.removePrefix("+++ ").trim() == "/dev/null") {
                    file(l, content = false)
                    say(next)
                } else file(next.removePrefix("+++ ").removePrefix("b/"), content = false)
            }
            !inHunk && (l.startsWith("---") || l.startsWith("+++")) -> say(l)
            l.startsWith("@@") -> {
                if (hunks++ > 0) add(DiffLine('@', "⋯"))
                inHunk = true
                val at = HunkPlaces.find(l)
                old = at?.groupValues?.get(1)?.toLongOrNull() ?: 0
                new = at?.groupValues?.get(2)?.toLongOrNull() ?: 0
            }
            l.startsWith("*** Update File: ") || l.startsWith("*** Add File: ") -> file(l.substringAfter(": "), content = true)
            l.startsWith("*** Begin Patch") || l.startsWith("*** End ") || l.startsWith("index ") || l.startsWith("\\ ") -> {}
            l.startsWith("diff ") -> {
                inHunk = false
                // Named again by what follows, where that is lines.
                val ahead = (i until lines.size).asSequence().map { lines[it] }.takeWhile { !it.startsWith("diff ") }
                if (ahead.none { it.startsWith("--- ") }) say(l)
            }
            l.startsWith("+") -> add(DiffLine('+', l.drop(1), if (new > 0) new++ else 0))
            l.startsWith("-") -> add(DiffLine('-', l.drop(1), if (old > 0) old++ else 0))
            else -> {
                add(DiffLine(' ', if (l.startsWith(" ")) l.drop(1) else l, if (new > 0) new++ else 0))
                if (old > 0) old++
            }
        }
    }
}

/** Where a hunk's lines start, in the old file and the new, as its header says. */
private val HunkPlaces = Regex("^@@ -(\\d+)(?:,\\d+)? \\+(\\d+)")

/** maxDiffLines caps the lines an approval's diff shows. */
private const val MAX_DIFF_LINES = 200

/**
 * ApprovalBody is what an approval's call would do as its kind reads: an
 * edit as a diff, a command as it would run; its arguments as they came
 * for a call of no kind, or arguments cut short.
 */
@Composable
private fun ApprovalBody(a: Approval) {
    val colors = MaterialTheme.colorScheme
    val mono = MaterialTheme.typography.bodySmall.copy(fontFamily = MonoFamily)
    val input = remember(a.input) { runCatching { JSONObject(a.input) }.getOrNull() }
    val edit = remember(a.kind, a.input) { toolEdit(a.kind, a.input) }
    Column(Modifier.heightIn(max = 260.dp).verticalScroll(rememberScrollState())) {
        when {
            edit != null -> {
                if (edit.path.isNotEmpty()) Text(edit.path, style = mono, color = colors.onSurfaceVariant, modifier = Modifier.padding(bottom = 4.dp))
                DiffLines(edit.lines.take(MAX_DIFF_LINES), langOf(edit.path))
                if (edit.lines.size > MAX_DIFF_LINES) Text("⋯", style = mono, color = colors.onSurfaceVariant)
            }
            input != null && a.kind == "shell" -> Text(input.optString("command"), style = mono)
            else -> Text(a.input, style = mono)
        }
    }
}

/** optionLabel says what allowing with option o does besides. */
@Composable
internal fun optionLabel(o: ApprovalOption): String = when {
    o.rulesCount > 0 -> stringResource(R.string.always_allow, o.rulesList.joinToString(", "))
    o.mode == "acceptEdits" -> stringResource(R.string.allow_accept_edits)
    o.mode == "auto" -> stringResource(R.string.allow_auto)
    else -> stringResource(R.string.allow_mode, o.mode)
}

/** planOptionLabel says how work goes on once a plan is approved into mode. */
@Composable
internal fun planOptionLabel(mode: String): String = when (mode) {
    "auto" -> stringResource(R.string.plan_auto)
    "acceptEdits" -> stringResource(R.string.plan_accept_edits)
    "default" -> stringResource(R.string.plan_default)
    else -> stringResource(R.string.allow_mode, mode)
}

/**
 * ApprovalCard is the tool call an agent waits for you to allow: allowed,
 * once or as one of the ways the agent offers to allow such calls from then
 * on, denied, or left to the agent's own question in its terminal, from the
 * corner. Unfolded, it shows what the call would do, an edit as a diff, and
 * takes what to tell the agent with a denial. What cannot be taken back once
 * it runs says so, and is held down for.
 */
@Composable
internal fun ApprovalCard(
    s: SessionInfo, expanded: Boolean, onExpand: () -> Unit,
    onAnswer: (decision: String, option: String, message: String) -> Unit,
) {
    val a = s.approval
    val risk = remember(a) { a.risk() }
    var why by rememberSaveable(a.id) { mutableStateOf("") }
    val more = a.input.isNotEmpty() || a.detail.lines().size > 4 || a.detail.length > 160
    WaitCard(s, a.said().ifEmpty { stringResource(R.string.approval_title, a.tool) }, onTerminal = { onAnswer("terminal", "", "") }) {
        CommandBox(
            s, Modifier.padding(top = 8.dp).animateContentSize(animationSpec = MakoMotion.GentleIntSizeSpring), lines = if (expanded) Int.MAX_VALUE else 4,
            open = expanded, onOpen = onExpand.takeIf { more },
        ) {
            // A command's arguments are what is read above; an edit's are what it changes.
            if (expanded && a.input.isNotEmpty() && a.kind != "shell") {
                Spacer(Modifier.height(8.dp))
                ApprovalBody(a)
            }
        }
        if (expanded) MakoField(
            why, { why = it }, stringResource(R.string.deny_reason_hint), Modifier.padding(top = 8.dp), ground = MaterialTheme.colorScheme.surfaceContainerHighest,
        )
        if (risk != null) RiskLine(risk, Modifier.padding(top = 8.dp))
        AnswerButtons(
            risk, Modifier.padding(top = 10.dp), a.optionsList,
            onDeny = { onAnswer("deny", "", why.trim()) }, onOption = { onAnswer("allow", it.id, "") }, onAllow = { onAnswer("allow", "", "") },
        )
    }
}

/** A message an agent wrote to one of another project: to whom, and what. */
internal data class HeldMessage(val to: String, val node: String, val text: String)

/** The messages an approval holds for another project, in order. */
internal fun Approval.heldMessages(): List<HeldMessage> = runCatching {
    val all = JSONObject(input).getJSONArray("messages")
    List(all.length()) { i -> all.getJSONObject(i).let { HeldMessage(it.optString("name").ifEmpty { it.optString("to") }, it.optString("node"), it.optString("text")) } }
}.getOrDefault(emptyList())

/**
 * ProjectMessageCard is what an agent wrote to those of another project,
 * which Mako holds until you allow it: for that agent, or for every agent of
 * the two projects from then on.
 */
@Composable
internal fun ProjectMessageCard(s: SessionInfo, onAnswer: (decision: String, option: String, message: String) -> Unit) {
    val a = s.approval
    val held = remember(a.input) { a.heldMessages() }
    // Not by the approval's ID, which is another with each message that joins it.
    var why by rememberSaveable(s.id, a.detail) { mutableStateOf("") }
    WaitCard(s, stringResource(R.string.project_message_title, a.detail), onTerminal = null) {
        Column(Modifier.padding(top = 8.dp).heightIn(max = 220.dp).verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            for (m in held) Column(Modifier.fillMaxWidth()) {
                Text(if (m.node.isEmpty()) stringResource(R.string.project_message_to, m.to) else stringResource(R.string.project_message_to_on, m.to, m.node), style = MaterialTheme.typography.labelMedium, color = MakoColors.faint)
                Text(m.text, style = MaterialTheme.typography.bodyMedium)
            }
        }
        Text(
            stringResource(R.string.project_message_note), Modifier.padding(top = 8.dp), style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        MakoField(
            why, { why = it }, stringResource(R.string.deny_reason_hint), Modifier.padding(top = 8.dp), ground = MaterialTheme.colorScheme.surfaceContainerHighest,
        )
        Row(Modifier.fillMaxWidth().padding(top = 10.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            MakoButton(stringResource(R.string.deny), { onAnswer("deny", "", why.trim()) }, weight = Weight.Tonal)
            for (o in a.optionsList) MakoButton(stringResource(R.string.always), { onAnswer("allow", o.id, "") }, weight = Weight.Tonal)
            MakoButton(stringResource(R.string.allow_session), { onAnswer("allow", "", "") }, Modifier.weight(1f))
        }
    }
}

/** What an agent would start in another project: where, on what, and with which task. */
internal data class HeldStart(val folder: String, val node: String, val agent: String, val name: String, val worktree: Boolean, val branch: String, val base: String, val yolo: Boolean, val sandbox: String, val task: String)

/** The string at key, empty when there is none: optString says "null" for a null. */
private fun JSONObject.text(key: String): String = opt(key) as? String ?: ""

/** The start an approval holds, null when it does not say what would run, where and for what. */
internal fun Approval.heldStart(): HeldStart? = runCatching {
    val o = JSONObject(input)
    for (key in listOf("folder", "agent", "task")) if (o.text(key).isEmpty()) return null
    HeldStart(
        o.getString("folder"), o.text("node"), listOf("agent", "profile", "model", "effort").map { o.text(it) }.filter { it.isNotEmpty() }.joinToString(" · "),
        o.text("name"), o.optBoolean("worktree"), o.text("branch"), o.text("base"),
        o.optBoolean("yolo"), o.text("sandbox").takeIf { it != "off" }.orEmpty(), o.getString("task"),
    )
}.getOrNull()

/**
 * ProjectStartCard is an agent that one would start in another project, which
 * Mako holds until you allow it: this once, for the session that asks, or for
 * every agent of its project. One that cannot be read can only be denied.
 */
@Composable
internal fun ProjectStartCard(s: SessionInfo, onAnswer: (decision: String, option: String, message: String) -> Unit) {
    val a = s.approval
    val start = remember(a.input) { a.heldStart() }
    var why by rememberSaveable(a.id) { mutableStateOf("") }
    WaitCard(s, stringResource(R.string.project_start_title, a.detail), onTerminal = null) {
        if (start != null) Column(Modifier.padding(top = 8.dp).heightIn(max = 220.dp).verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            if (start.name.isNotEmpty()) Text(start.name, style = MaterialTheme.typography.titleSmall)
            Text(start.agent, style = MaterialTheme.typography.labelMedium)
            if (start.node.isNotEmpty()) Text(stringResource(R.string.project_start_node, start.node), style = MaterialTheme.typography.labelMedium)
            Text(start.folder, style = MaterialTheme.typography.labelMedium, color = MakoColors.faint)
            val from = if (start.base.isEmpty()) "" else stringResource(R.string.project_start_base, start.base)
            if (start.worktree) Text(listOf(stringResource(R.string.project_start_worktree), start.branch, from).filter { it.isNotEmpty() }.joinToString(" · "), style = MaterialTheme.typography.labelMedium, color = MakoColors.faint)
            if (start.yolo) Text(stringResource(R.string.project_start_yolo), style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.error)
            if (start.sandbox.isNotEmpty()) Text(stringResource(R.string.project_start_sandboxed) + ": " + start.sandbox, style = MaterialTheme.typography.labelMedium, color = MakoColors.faint)
            Text(start.task, Modifier.padding(top = 4.dp), style = MaterialTheme.typography.bodyMedium)
        }
        Text(
            stringResource(if (start != null) R.string.project_start_note else R.string.project_start_unreadable), Modifier.padding(top = 8.dp), style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        MakoField(
            why, { why = it }, stringResource(R.string.deny_reason_hint), Modifier.padding(top = 8.dp), ground = MaterialTheme.colorScheme.surfaceContainerHighest,
        )
        if (start != null) Row(Modifier.fillMaxWidth().padding(top = 10.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            // Not by the approval's options, which are left out: an app that does not know this card would offer them.
            MakoButton(stringResource(R.string.allow_session), { onAnswer("allow", "session", "") }, Modifier.weight(1f), weight = Weight.Tonal)
            MakoButton(stringResource(R.string.always), { onAnswer("allow", "always", "") }, Modifier.weight(1f), weight = Weight.Tonal)
        }
        Row(Modifier.fillMaxWidth().padding(top = 6.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            MakoButton(stringResource(R.string.deny), { onAnswer("deny", "", why.trim()) }, weight = Weight.Tonal)
            if (start != null) MakoButton(stringResource(R.string.allow_once), { onAnswer("allow", "once", "") }, Modifier.weight(1f))
        }
    }
}

/**
 * PlanCard is a plan an agent puts to you, in brief: its first steps, to
 * approve into the first of the ways the agent offers to carry it out, or to
 * read whole.
 */
@Composable
internal fun PlanCard(s: SessionInfo, onReview: () -> Unit, onApprove: (option: String) -> Unit, onTerminal: () -> Unit) {
    val a = s.approval
    val steps = remember(a.input, a.detail) { planSteps(a.plan()) }
    WaitCard(s, stringResource(R.string.plan_ready), onTerminal = onTerminal) {
        if (steps.isNotEmpty()) PlanSteps(steps, Modifier.padding(top = 8.dp))
        else if (a.detail.isNotEmpty()) Text(a.detail, style = MaterialTheme.typography.bodyMedium, maxLines = 3, overflow = TextOverflow.Ellipsis)
        Row(Modifier.fillMaxWidth().padding(top = 10.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            val first = a.optionsList.firstOrNull()
            MakoButton(stringResource(R.string.review), onReview, if (first == null) Modifier.weight(1f) else Modifier, weight = if (first == null) Weight.Primary else Weight.Tonal)
            if (first != null) MakoButton(planOptionLabel(first.mode), { onApprove(first.id) }, Modifier.weight(1f))
        }
    }
}

/**
 * PlanReview is a plan put to you in full: approved into one of the modes
 * the agent offers to carry it out in, or sent back with what to change.
 */
@Composable
internal fun PlanReview(a: Approval, onApprove: (option: String) -> Unit, onKeepPlanning: (message: String) -> Unit, modifier: Modifier = Modifier) {
    var why by rememberSaveable(a.id) { mutableStateOf("") }
    Column(modifier, verticalArrangement = Arrangement.spacedBy(6.dp)) {
        MarkdownMessage(remember(a.input, a.detail) { a.plan() }, Modifier.weight(1f, fill = false).fillMaxWidth().verticalScroll(rememberScrollState()).padding(bottom = 8.dp))
        a.optionsList.forEachIndexed { i, o ->
            MakoButton(planOptionLabel(o.mode), { onApprove(o.id) }, Modifier.fillMaxWidth(), weight = if (i == 0) Weight.Primary else Weight.Tonal)
        }
        MakoField(why, { why = it }, stringResource(R.string.plan_change_hint), Modifier.padding(top = 6.dp), singleLine = false, maxLines = 4)
        MakoButton(stringResource(R.string.keep_planning), { onKeepPlanning(why.trim()) }, Modifier.fillMaxWidth(), weight = Weight.Tonal)
    }
}

/**
 * DialogCard is a dialog of options the agent shows in its terminal, where
 * no hook holds it, as a folder's trust: what it asks, and its options,
 * one picked there as you would; or the terminal, from the corner. The
 * option the dialog's cursor is on is marked, as the terminal marks it.
 */
@Composable
internal fun DialogCard(s: SessionInfo, d: ScreenDialog, onTerminal: () -> Unit, onPick: (Int) -> Unit) {
    WaitCard(s, stringResource(R.string.dialog_title), onTerminal = onTerminal) {
        if (d.text.isNotEmpty()) Text(
            d.text, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = 6, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 4.dp),
        )
        Column(Modifier.padding(top = 8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            d.optionsList.forEachIndexed { i, o -> Choice(if (i == d.selected) "❯ $o" else o) { onPick(i) } }
        }
    }
}

/**
 * WaitCard frames what an agent waits on you for, over the composer: how
 * long it has, what it asks in the largest words of it, its content, and the
 * agent's own terminal, from the corner, unless onTerminal is null, as for a
 * secret, which the terminal never answers.
 */
@Composable
internal fun WaitCard(s: SessionInfo, title: String, onTerminal: (() -> Unit)?, content: @Composable ColumnScope.() -> Unit) {
    Raised(Modifier.padding(start = MakoSpace.Float, end = MakoSpace.Float, top = 10.dp, bottom = 6.dp)) { Column(Modifier.fillMaxWidth().padding(MakoSpace.Inset)) {
        Row(verticalAlignment = Alignment.Top) {
            Column(Modifier.weight(1f)) {
                WaitState(s)
                QuestionText(title, Modifier.padding(top = 1.dp))
            }
            if (onTerminal != null) Box(
                Modifier.size(32.dp).clip(CircleShape).clickable(role = Role.Button, onClick = onTerminal), contentAlignment = Alignment.Center,
            ) { Icon(MakoIcons.Terminal, stringResource(R.string.in_terminal), Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant) }
        }
        content()
    } }
}

/**
 * AuthErrorCard surfaces a provider OAuth / authentication failure on the host
 * with actionable re-login guidance and a copy button for the login command.
 */
@Composable
internal fun AuthErrorCard(s: SessionInfo, err: AuthError, onTerminal: () -> Unit, onCopyCommand: (String) -> Unit) {
    WaitCard(s, err.summary.ifEmpty { stringResource(R.string.auth_error_title) }, onTerminal = onTerminal) {
        if (err.guidance.isNotEmpty()) Text(
            err.guidance, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 4.dp),
        )
        if (err.command.isNotEmpty()) {
            Text(
                err.command, style = MaterialTheme.typography.bodySmall, fontFamily = MonoFamily,
                modifier = Modifier.fillMaxWidth().padding(top = 8.dp).clip(MakoShapes.Inset).background(MaterialTheme.colorScheme.background)
                    .padding(horizontal = 12.dp, vertical = 8.dp),
            )
            MakoButton(stringResource(R.string.copy_command), { onCopyCommand(err.command) }, Modifier.fillMaxWidth().padding(top = 10.dp), weight = Weight.Tonal)
        }
    }
}

/**
 * SecretPromptCard is a secret an agent asks for (docs/protocol.md,
 * Secrets). What mako itself vouches for heads it, the computer, session,
 * agent and project, and how long the secret is kept; what the agent says
 * of it, its name and why, is set apart below as a quote, plain text, for
 * the agent may say anything. The secret is typed masked, kept from the
 * keyboard's learning and from autofill, the window kept from screenshots
 * while the card shows, and sealed to the session's daemon when sent: the
 * card stays, what was typed kept, until the daemon takes it, or shows
 * why not. It is denied from here, never left to the terminal.
 */
@Composable
internal fun SecretPromptCard(
    s: SessionInfo,
    draft: SecretDraft,
    canSeal: Boolean,
    nodeName: String = "",
    onSend: () -> Unit,
    onDeny: () -> Unit,
) {
    SecureWindow()
    val colors = MaterialTheme.colorScheme
    val req = remember(s.approval.input, s.approval.detail, s.name, s.agent, s.project, nodeName) {
        secretRequest(s.approval, s, nodeName)
    }
    val maxCardHeight = (LocalConfiguration.current.screenHeightDp * 0.72f).dp
    Box(Modifier.fillMaxWidth().imePadding().heightIn(max = maxCardHeight).verticalScroll(rememberScrollState())) {
    WaitCard(s, stringResource(R.string.secret_title), onTerminal = null) {
        Surface(
            color = colors.background,
            shape = MakoShapes.Inset,
            modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
        ) {
            Column(Modifier.padding(10.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Icon(MakoIcons.ShieldCheck, null, Modifier.size(16.dp), tint = MakoColors.statusInk(StatusColors.Good))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.secret_verified), style = MaterialTheme.typography.labelMedium, fontWeight = FontWeight.SemiBold)
                }
                SecretFact(R.string.secret_node, req.nodeName)
                SecretFact(R.string.secret_session, req.sessionName)
                SecretFact(R.string.secret_agent, req.agent)
                SecretFact(R.string.secret_project, req.project)
                val ttl = when {
                    req.ttlSeconds <= 0 -> ""
                    req.ttlSeconds % 60 == 0 -> stringResource(R.string.secret_ttl_minutes, req.ttlSeconds / 60)
                    else -> stringResource(R.string.secret_ttl_seconds, req.ttlSeconds)
                }
                SecretFact(
                    R.string.secret_valid,
                    listOfNotNull(
                        ttl.ifEmpty { null },
                        if (req.singleUse) stringResource(R.string.secret_single_use) else null,
                        if (req.sandboxed) stringResource(R.string.secret_sandboxed) else null,
                    ).joinToString(" · "),
                )
            }
        }
        Text(
            stringResource(R.string.secret_request_reason), style = MaterialTheme.typography.labelMedium,
            color = colors.onSurfaceVariant, modifier = Modifier.padding(top = 10.dp, bottom = 4.dp),
        )
        Row(Modifier.fillMaxWidth().height(IntrinsicSize.Min)) {
            Box(Modifier.width(3.dp).fillMaxHeight().background(colors.outlineVariant, RoundedCornerShape(2.dp)))
            Column(Modifier.padding(start = 10.dp)) {
                Text(
                    req.name, style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.SemiBold,
                    maxLines = 2, overflow = TextOverflow.Ellipsis,
                )
                if (req.prompt.isNotEmpty()) Text(
                    req.prompt, style = MaterialTheme.typography.bodySmall, color = colors.onSurfaceVariant,
                    maxLines = 12, overflow = TextOverflow.Ellipsis,
                )
                if (req.env.isNotEmpty()) Text(
                    stringResource(R.string.secret_env, req.env), style = MaterialTheme.typography.bodySmall,
                    fontFamily = MonoFamily, color = colors.onSurfaceVariant,
                    maxLines = 1, overflow = TextOverflow.Ellipsis,
                )
            }
        }
        val ready = canSeal && !draft.sending && draft.text.isNotEmpty()
        val note = when {
            !canSeal -> stringResource(R.string.secret_old_node)
            draft.error.isNotEmpty() -> stringResource(R.string.secret_not_sent, draft.error)
            else -> ""
        }
        NoPersonalizedLearning {
            MakoField(
                draft.text, { draft.text = it; draft.error = "" }, stringResource(R.string.secret_hint),
                Modifier.padding(top = 10.dp).semantics { isSensitiveData = true },
                singleLine = !draft.multiline, minLines = if (draft.multiline) 3 else 1, maxLines = if (draft.multiline) 8 else 1,
                enabled = canSeal && !draft.sending, ground = colors.surfaceContainerHighest, visual = PasswordVisualTransformation(),
                keyboard = KeyboardOptions(
                    capitalization = KeyboardCapitalization.None,
                    autoCorrectEnabled = false,
                    keyboardType = KeyboardType.Password,
                    imeAction = if (draft.multiline) ImeAction.Default else ImeAction.Send,
                ),
                actions = KeyboardActions(onSend = { if (ready) onSend() }),
            )
            if (note.isNotEmpty()) Text(
                note, style = MaterialTheme.typography.bodySmall, color = MakoColors.statusInk(StatusColors.Error), modifier = Modifier.padding(top = 4.dp),
            )
        }
        Row(
            Modifier.fillMaxWidth().clickable(role = Role.Switch, enabled = !draft.sending) { draft.multiline = !draft.multiline }.heightIn(min = 42.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text(stringResource(R.string.secret_multiline), style = MaterialTheme.typography.bodySmall, modifier = Modifier.weight(1f))
            MakoSwitch(draft.multiline, null, enabled = !draft.sending)
        }
        Row(Modifier.fillMaxWidth().padding(top = 8.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            MakoButton(stringResource(R.string.deny), onDeny, weight = Weight.Tonal, enabled = !draft.sending)
            MakoButton(stringResource(if (draft.sending) R.string.secret_sending else R.string.secret_send), onSend, Modifier.weight(1f), enabled = ready)
        }
    }
    }
}

/** SecretFact is a line of what mako vouches for of a secret asked for: what it is, and its value, if any. */
@Composable
private fun SecretFact(label: Int, value: String) {
    if (value.isEmpty()) return
    Row(Modifier.padding(top = 4.dp)) {
        Text(stringResource(label), style = MaterialTheme.typography.bodySmall, modifier = Modifier.width(84.dp))
        Text(value, style = MaterialTheme.typography.bodySmall, fontWeight = FontWeight.Medium, maxLines = 2, overflow = TextOverflow.Ellipsis)
    }
}
