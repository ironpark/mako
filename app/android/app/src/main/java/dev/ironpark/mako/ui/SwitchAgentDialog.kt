package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SwitchSessionAgentResult
import kotlin.math.max

internal val HANDOFF_BUDGET_OPTIONS = listOf(8_000, 16_000, 32_000, 64_000)

internal fun handoffBudgetLabel(tokens: Int): String = "${tokens / 1000}k"

/** Builds selectable (agent, profile) handoff targets on [node], excluding shell. */
internal fun switchAgentTargets(node: Node?, currentAgent: String, currentProfile: String): List<Pair<String, String>> {
    val list = mutableListOf<Pair<String, String>>()
    node?.agentsList?.forEach { ag ->
        if (ag.name.isNotEmpty() && ag.name != "shell") {
            val base = ag.name to ""
            if (base !in list) list += base
            ag.profilesList.forEach { p ->
                val pair = ag.name to p
                if (pair !in list) list += pair
            }
        }
    }
    val cur = currentAgent to currentProfile
    if (cur.first.isNotEmpty() && cur.first != "shell" && cur !in list) {
        list.add(0, cur)
    }
    return list
}

/**
 * Dialog for mid-session agent handoff (`SwitchSessionAgent`, revision 60),
 * matching desktop's `/switch` dialog with target agent/profile, token budget,
 * and optional handoff focus note.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
internal fun SwitchAgentDialog(
    mesh: Mesh,
    session: SessionInfo,
    node: Node?,
    onDismiss: () -> Unit,
    onSwitched: (SwitchSessionAgentResult) -> Unit,
) {
    val act = actor()
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf("") }

    val targets = remember(node, session.agent, session.profile) {
        switchAgentTargets(node, session.agent, session.profile)
    }
    val currentPair = session.agent to session.profile
    var selected by remember(targets, currentPair) {
        mutableStateOf(targets.firstOrNull { it != currentPair } ?: currentPair)
    }
    var budget by remember { mutableIntStateOf(16_000) }
    var note by remember { mutableStateOf("") }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        icon = { Icon(MakoIcons.Swap, null) },
        title = { Text(stringResource(R.string.switch_agent_title)) },
        text = {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 420.dp)
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                Text(
                    stringResource(R.string.switch_agent_body),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (targets.isEmpty()) {
                    Text(
                        stringResource(R.string.switch_agent_none),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                } else {
                    Text(
                        stringResource(R.string.switch_agent_target),
                        style = MaterialTheme.typography.labelLarge,
                        fontWeight = FontWeight.SemiBold,
                    )
                    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                        targets.forEach { pair ->
                            val chosen = pair == selected
                            val isCurrent = pair == currentPair
                            val label = if (pair.second.isEmpty()) pair.first else "${pair.first} · ${pair.second}"
                            Surface(
                                color = if (chosen) MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.45f)
                                else MaterialTheme.colorScheme.surfaceContainerLow,
                                shape = RoundedCornerShape(10.dp),
                                border = BorderStroke(
                                    MakoColors.hairlineWidth,
                                    if (chosen) MaterialTheme.colorScheme.primary else MakoColors.hairline,
                                ),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable(enabled = !busy) { selected = pair },
                            ) {
                                Row(
                                    Modifier.padding(horizontal = 8.dp, vertical = 6.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                ) {
                                    RadioButton(selected = chosen, onClick = null, enabled = !busy)
                                    Spacer(Modifier.width(6.dp))
                                    Text(label, style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f))
                                    if (isCurrent) {
                                        Text(
                                            stringResource(R.string.switch_agent_current),
                                            style = MaterialTheme.typography.labelSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                }
                            }
                        }
                    }
                }
                Text(
                    stringResource(R.string.switch_agent_budget),
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                )
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    for (tokens in HANDOFF_BUDGET_OPTIONS) {
                        FilterChip(
                            selected = budget == tokens,
                            onClick = { if (!busy) budget = tokens },
                            label = { Text(handoffBudgetLabel(tokens)) },
                        )
                    }
                }
                OutlinedTextField(
                    value = note,
                    onValueChange = { note = it },
                    enabled = !busy,
                    label = { Text(stringResource(R.string.switch_agent_note)) },
                    placeholder = { Text(stringResource(R.string.switch_agent_note_hint)) },
                    minLines = 2,
                    maxLines = 4,
                    modifier = Modifier.fillMaxWidth(),
                )
                if (error.isNotEmpty()) {
                    Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }
            }
        },
        dismissButton = {
            TextButton(enabled = !busy, onClick = onDismiss) {
                Text(stringResource(R.string.cancel))
            }
        },
        confirmButton = {
            Button(
                enabled = !busy && selected.first.isNotEmpty(),
                onClick = {
                    busy = true
                    error = ""
                    act {
                        try {
                            val res = mesh.switchSessionAgent(
                                s = session,
                                agent = selected.first,
                                profile = selected.second,
                                budgetTokens = budget,
                                note = note.trim(),
                            )
                            onSwitched(res)
                        } catch (e: Throwable) {
                            error = e.message.orEmpty().ifBlank { e.javaClass.simpleName }
                        } finally {
                            busy = false
                        }
                    }
                },
            ) {
                if (busy) {
                    CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                    Spacer(Modifier.width(8.dp))
                }
                Text(stringResource(R.string.switch_agent_confirm))
            }
        },
    )
}
