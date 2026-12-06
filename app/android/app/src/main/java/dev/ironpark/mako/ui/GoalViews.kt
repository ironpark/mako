package dev.ironpark.mako.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Close
import androidx.compose.material.icons.outlined.Edit
import androidx.compose.material.icons.outlined.Pause
import androidx.compose.material.icons.outlined.PlayArrow
import androidx.compose.material.icons.outlined.TrackChanges
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.GoalStatus
import dev.ironpark.mako.v2.SessionInfo

/** Normalized goal lifecycle and action constants matching protocol/agent.go. */
internal const val GOAL_STATUS_ACTIVE = "active"
internal const val GOAL_ACTION_SET = "set"
internal const val GOAL_ACTION_EDIT = "edit"
internal const val GOAL_ACTION_CLEAR = "clear"
internal const val GOAL_ACTION_PAUSE = "pause"
internal const val GOAL_ACTION_RESUME = "resume"
internal const val GOAL_ACTION_DROP = "drop"

/** Whether [GoalStatus] represents an active goal with a non-blank objective. */
internal fun GoalStatus?.isActiveGoal(): Boolean =
    this != null && status == GOAL_STATUS_ACTIVE && text.isNotBlank()

/** Whether [GoalStatus] is currently budget-limited (pause is unavailable). */
internal fun GoalStatus?.isBudgetLimited(): Boolean =
    this != null && (providerStatus == "budgetLimited" || providerStatus == "budget-limited")

/**
 * Whether this session can set a new tracked goal (when no active goal exists).
 * On revision >= 78 nodes ([supportsCapGoal]), setting a goal requires [CAP_GOAL].
 * Older daemons (< 78) retain the legacy revision-based fallback.
 */
internal fun SessionInfo?.canSetGoal(supportsGoal: Boolean, supportsCapGoal: Boolean): Boolean {
    if (this == null || !supportsGoal || state != "running") return false
    if (goal.isActiveGoal()) return false
    if (supportsCapGoal) return (caps and CAP_GOAL) != 0
    return true
}

/** Whether this session's active goal can be edited (requires `goal.canEdit == true`). */
internal fun SessionInfo?.canEditGoal(supportsGoal: Boolean): Boolean =
    this != null && supportsGoal && state == "running" && goal.isActiveGoal() && goal.canEdit

/** Whether this session's active goal can be cleared (requires `goal.canClear == true`). */
internal fun SessionInfo?.canClearGoal(supportsGoal: Boolean): Boolean =
    this != null && supportsGoal && state == "running" && goal.isActiveGoal() && goal.canClear

@Composable
internal fun goalStatusLabel(providerStatus: String): String {
    val base = stringResource(R.string.goal_label)
    val detail = when (providerStatus) {
        "paused" -> stringResource(R.string.goal_paused)
        "blocked" -> stringResource(R.string.goal_blocked)
        "usageLimited" -> stringResource(R.string.goal_usage_limited)
        "budgetLimited", "budget-limited" -> stringResource(R.string.goal_budget_limited)
        else -> ""
    }
    return if (detail.isEmpty()) base else "$base · $detail"
}

/**
 * Compact banner displaying a running session's active tracked goal (Claude Code
 * or Codex) with inline edit and clear actions when advertised by the daemon.
 */
@Composable
internal fun GoalBanner(
    goal: GoalStatus,
    modifier: Modifier = Modifier,
    onEdit: (() -> Unit)? = null,
    onClear: (() -> Unit)? = null,
    onPauseResume: (() -> Unit)? = null,
    onDrop: (() -> Unit)? = null,
) {
    var expanded by remember(goal.sourceRevision, goal.text) { mutableStateOf(false) }
    val toneColor = when (goal.providerStatus) {
        "paused", "usageLimited", "budgetLimited", "budget-limited" -> StatusColors.Waiting
        "blocked" -> StatusColors.Approval
        else -> MaterialTheme.colorScheme.primary
    }
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = RoundedCornerShape(12.dp),
        border = BorderStroke(MakoColors.hairlineWidth, toneColor.copy(alpha = 0.35f)),
        modifier = modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp)
            .clickable { expanded = !expanded },
    ) {
        Row(
            Modifier.padding(start = 12.dp, end = 4.dp, top = 8.dp, bottom = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(
                Icons.Outlined.TrackChanges,
                contentDescription = null,
                modifier = Modifier.size(16.dp),
                tint = toneColor,
            )
            Spacer(Modifier.width(8.dp))
            Column(Modifier.weight(1f)) {
                Text(
                    goalStatusLabel(goal.providerStatus),
                    style = MaterialTheme.typography.labelSmall,
                    fontWeight = FontWeight.SemiBold,
                    color = toneColor,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                Text(
                    goal.text.trim(),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurface,
                    maxLines = if (expanded) 8 else 2,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            if (onPauseResume != null && !goal.isBudgetLimited()) {
                val paused = goal.providerStatus == "paused"
                IconButton(onClick = onPauseResume, modifier = Modifier.size(34.dp)) {
                    Icon(
                        if (paused) Icons.Outlined.PlayArrow else Icons.Outlined.Pause,
                        contentDescription = stringResource(if (paused) R.string.goal_resume else R.string.goal_pause),
                        modifier = Modifier.size(16.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
            if (onDrop != null) {
                IconButton(onClick = onDrop, modifier = Modifier.size(34.dp)) {
                    Icon(
                        Icons.Outlined.Close,
                        contentDescription = stringResource(R.string.goal_drop),
                        modifier = Modifier.size(16.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
            if (onEdit != null && goal.canEdit) {
                IconButton(onClick = onEdit, modifier = Modifier.size(34.dp)) {
                    Icon(
                        Icons.Outlined.Edit,
                        contentDescription = stringResource(R.string.goal_edit),
                        modifier = Modifier.size(16.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
            if (onClear != null && goal.canClear) {
                IconButton(onClick = onClear, modifier = Modifier.size(34.dp)) {
                    Icon(
                        Icons.Outlined.Close,
                        contentDescription = stringResource(R.string.goal_clear),
                        modifier = Modifier.size(16.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

/** Dialog for setting or editing a session's tracked long-running goal. */
@Composable
internal fun GoalEditorDialog(
    initial: String,
    isActive: Boolean,
    onDismiss: () -> Unit,
    onSave: (String) -> Unit,
) {
    var text by remember(initial) { mutableStateOf(initial) }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(stringResource(if (isActive) R.string.goal_edit else R.string.goal_set)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(
                    value = text,
                    onValueChange = { text = it },
                    placeholder = { Text(stringResource(R.string.goal_hint)) },
                    minLines = 2,
                    maxLines = 5,
                    modifier = Modifier.fillMaxWidth(),
                )
            }
        },
        confirmButton = {
            TextButton(
                enabled = text.isNotBlank(),
                onClick = { onSave(text.trim()) },
            ) {
                Text(stringResource(R.string.goal_save))
            }
        },
        dismissButton = {
            TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) }
        },
    )
}
