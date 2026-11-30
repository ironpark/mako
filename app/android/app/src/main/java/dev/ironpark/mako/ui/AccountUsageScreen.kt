package dev.ironpark.mako.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.outlined.Analytics
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.Refresh
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.AccountLimit
import dev.ironpark.mako.v2.AccountUsage
import dev.ironpark.mako.v2.AgentAccountUsage
import dev.ironpark.mako.v2.Node
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import java.util.Locale

/**
 * Returns the effective used fraction in `[0f, 1f]` for [limit] at [nowMs],
 * resetting to 0 once its reset timestamp has elapsed.
 */
internal fun effectiveLimitUsedFraction(limit: AccountLimit, nowMs: Long = System.currentTimeMillis()): Float {
    if (limit.disabled) return 0f
    if (limit.resets > 0L && limit.resets * 1000L <= nowMs) return 0f
    return (limit.used / 100.0).toFloat().coerceIn(0f, 1f)
}

/**
 * Returns the peak percentage used (0..100) across active limits of [account],
 * or null if the account is unavailable or has no active limits.
 */
internal fun peakAccountUsagePercent(account: AgentAccountUsage, nowMs: Long = System.currentTimeMillis()): Double? {
    if (account.status != "available") return null
    var peak: Double? = null
    for (limit in account.limitsList) {
        if (limit.disabled) continue
        val used = if (limit.resets > 0L && limit.resets * 1000L <= nowMs) 0.0 else limit.used.coerceIn(0.0, 100.0)
        if (peak == null || used > peak) peak = used
    }
    return peak
}

/**
 * AccountUsageScreen displays session-independent quota and subscription usage
 * snapshots across installed agents (Claude, Codex, Antigravity) on a node
 * running protocol revision 50 or newer.
 */
@OptIn(ExperimentalMaterial3Api::class, ExperimentalLayoutApi::class)
@Composable
internal fun AccountUsageScreen(
    mesh: Mesh,
    initialNode: String = "",
    onBack: () -> Unit,
) {
    val nodes by mesh.nodes.collectAsState()
    val capable = remember(nodes) {
        nodes.filter { it.trustsUs && it.revision >= Mesh.REVISION_ACCOUNT_USAGE_REWIND }
    }
    var selectedNodeId by rememberSaveable {
        mutableStateOf(
            initialNode.takeIf { id -> id.isNotEmpty() && capable.any { it.id == id } }
                ?: capable.firstOrNull()?.id.orEmpty(),
        )
    }
    val node = capable.firstOrNull { it.id == selectedNodeId } ?: capable.firstOrNull()
    if (node != null && node.id != selectedNodeId) selectedNodeId = node.id

    var data by remember(node?.id) { mutableStateOf<AccountUsage?>(null) }
    var loading by remember(node?.id) { mutableStateOf(false) }
    var error by remember(node?.id) { mutableStateOf("") }
    var refreshNonce by remember(node?.id) { mutableIntStateOf(0) }
    var nowMs by remember { mutableLongStateOf(System.currentTimeMillis()) }

    LaunchedEffect(Unit) {
        while (true) {
            delay(60_000L)
            nowMs = System.currentTimeMillis()
        }
    }

    LaunchedEffect(node?.id, refreshNonce) {
        val target = node ?: return@LaunchedEffect
        loading = true
        error = ""
        try {
            data = mesh.accountUsage(target.id, refresh = refreshNonce > 0)
            nowMs = System.currentTimeMillis()
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            error = e.message ?: e.toString()
        } finally {
            loading = false
        }
    }

    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Column {
                        Text(stringResource(R.string.account_usage), maxLines = 1, overflow = TextOverflow.Ellipsis)
                        if (node != null) {
                            Text(
                                node.name,
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis,
                            )
                        }
                    }
                },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.back))
                    }
                },
                actions = {
                    if (node != null) {
                        IconButton(enabled = !loading, onClick = { refreshNonce++ }) {
                            Icon(Icons.Outlined.Refresh, stringResource(R.string.refresh))
                        }
                    }
                },
            )
        },
    ) { pad ->
        Box(Modifier.fillMaxSize().padding(pad)) {
            when {
                node == null -> Message(
                    stringResource(R.string.account_usage),
                    stringResource(R.string.account_usage_unsupported),
                    icon = Icons.Outlined.Analytics,
                )
                data == null && loading -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                    CircularProgressIndicator()
                }
                data == null && error.isNotEmpty() -> Message(
                    stringResource(R.string.account_usage),
                    error,
                    action = stringResource(R.string.retry),
                    onAction = { refreshNonce++ },
                    icon = Icons.Outlined.CloudOff,
                )
                else -> PullToRefreshBox(
                    isRefreshing = loading,
                    onRefresh = { refreshNonce++ },
                    modifier = Modifier.fillMaxSize(),
                ) {
                    val accounts = data?.accountsList.orEmpty()
                    LazyColumn(
                        Modifier.fillMaxSize(),
                        contentPadding = PaddingValues(horizontal = 16.dp, vertical = 12.dp),
                        verticalArrangement = Arrangement.spacedBy(12.dp),
                    ) {
                        if (capable.size > 1) {
                            item(key = "nodes") {
                                FlowRow(
                                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                                    verticalArrangement = Arrangement.spacedBy(4.dp),
                                ) {
                                    for (n in capable) {
                                        FilterChip(
                                            selected = n.id == node.id,
                                            onClick = { selectedNodeId = n.id },
                                            label = { Text(n.name) },
                                        )
                                    }
                                }
                            }
                        }
                        if (error.isNotEmpty()) {
                            item(key = "err") {
                                Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                            }
                        }
                        if (accounts.isEmpty()) {
                            item(key = "empty") {
                                EmptyState(
                                    stringResource(R.string.account_usage_empty),
                                    stringResource(R.string.account_usage_empty_body),
                                    icon = Icons.Outlined.Analytics,
                                    modifier = Modifier.fillMaxWidth().padding(vertical = 32.dp),
                                )
                            }
                        } else {
                            items(accounts, key = { it.agent }) { acc ->
                                AgentUsageCard(acc, node, nodes, nowMs)
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun AgentUsageCard(
    acc: AgentAccountUsage,
    node: Node,
    nodes: List<Node>,
    nowMs: Long,
) {
    val statusColor = when (acc.status) {
        "available" -> StatusColors.Done
        "error" -> StatusColors.Approval
        else -> StatusColors.Idle
    }
    Surface(
        shape = RoundedCornerShape(16.dp),
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        border = MakoColors.cardBorderStroke,
        modifier = Modifier.fillMaxWidth(),
    ) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                AgentAvatar(acc.agent, agentColor(nodes, node.id, acc.agent), statusColor, size = 34.dp)
                Column(Modifier.weight(1f)) {
                    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        Text(
                            acc.agent.replaceFirstChar { it.uppercase() },
                            style = MaterialTheme.typography.titleMedium,
                            fontWeight = FontWeight.SemiBold,
                        )
                        if (acc.plan.isNotEmpty()) {
                            Surface(
                                shape = RoundedCornerShape(6.dp),
                                color = MaterialTheme.colorScheme.secondaryContainer,
                            ) {
                                Text(
                                    acc.plan,
                                    style = MaterialTheme.typography.labelSmall,
                                    color = MaterialTheme.colorScheme.onSecondaryContainer,
                                    modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                                )
                            }
                        }
                    }
                    if (acc.fetchedAt > 0L) {
                        Text(
                            ago(acc.fetchedAt * 1000L),
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                }
                if (acc.hasCredits()) {
                    Surface(
                        shape = RoundedCornerShape(8.dp),
                        color = MaterialTheme.colorScheme.surfaceContainerHigh,
                        border = MakoColors.cardBorderStroke,
                    ) {
                        Text(
                            String.format(Locale.US, "$%.2f", acc.credits),
                            style = MaterialTheme.typography.labelMedium.tabular(),
                            fontWeight = FontWeight.Medium,
                            modifier = Modifier.padding(horizontal = 8.dp, vertical = 4.dp),
                        )
                    }
                }
            }

            if (acc.detail.isNotEmpty()) {
                Text(
                    acc.detail,
                    style = MaterialTheme.typography.bodySmall,
                    color = if (acc.status == "error") MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }

            if (acc.limitsCount > 0) {
                HorizontalDivider(color = MakoColors.subtleDivider)
                Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                    for (limit in acc.limitsList) {
                        LimitProgressRow(limit, nowMs)
                    }
                }
            }
        }
    }
}

@Composable
private fun LimitProgressRow(limit: AccountLimit, nowMs: Long) {
    val frac = effectiveLimitUsedFraction(limit, nowMs)
    val pct = (frac * 100f + 0.5f).toInt().coerceIn(0, 100)
    val barColor = when {
        limit.disabled -> StatusColors.Idle
        frac >= 0.9f -> StatusColors.Approval
        frac >= 0.7f -> StatusColors.Waiting
        else -> MaterialTheme.colorScheme.primary
    }
    val quotaLabel = stringResource(R.string.usage_quota)
    val fiveHoursLabel = stringResource(R.string.usage_5h)
    val weekLabel = stringResource(R.string.usage_week)
    val name = limit.label.ifEmpty { limitLabel(limit.minutes, quotaLabel, fiveHoursLabel, weekLabel) }
    val resetText = formatReset(limit.resets, nowMs)

    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
            Text(
                dotted(name, limit.group.takeIf { it.isNotEmpty() }),
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            Spacer(Modifier.width(8.dp))
            Text(
                if (limit.disabled) stringResource(R.string.disabled)
                else dotted("$pct%", resetText.takeIf { it.isNotEmpty() }),
                style = MaterialTheme.typography.labelSmall.tabular(),
                color = if (limit.disabled) MaterialTheme.colorScheme.onSurfaceVariant else barColor,
                fontWeight = FontWeight.Medium,
            )
        }
        LinearProgressIndicator(
            progress = { frac },
            modifier = Modifier.fillMaxWidth().height(6.dp),
            color = barColor,
            strokeCap = StrokeCap.Round,
            gapSize = 0.dp,
            drawStopIndicator = {},
        )
    }
}
