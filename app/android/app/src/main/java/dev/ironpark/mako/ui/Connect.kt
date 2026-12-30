package dev.ironpark.mako.ui

import android.Manifest
import android.os.Build
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.CloudOff
import androidx.compose.material.icons.outlined.LaptopMac
import androidx.compose.material.icons.outlined.NotificationsNone
import androidx.compose.material.icons.outlined.QrCodeScanner
import androidx.compose.material.icons.outlined.Smartphone
import androidx.compose.material.icons.outlined.Wifi
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Card
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.MeshService
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.SessionInfo
import kotlin.math.min
import kotlinx.coroutines.launch

/** Disconnected says the user stopped this device's node, and connects it again; onBack leaves a screen that needs it. */
@Composable
internal fun Disconnected(onBack: (() -> Unit)? = null) {
    val context = LocalContext.current
    Message(
        stringResource(R.string.disconnected), stringResource(R.string.disconnected_body),
        stringResource(R.string.connect), { MeshService.start(context) }, icon = Icons.Outlined.CloudOff,
        secondary = if (onBack != null) stringResource(R.string.back) else null, onSecondary = { onBack?.invoke() },
    )
}

/**
 * ConnectFirst is home before any computer lets this device in: where on
 * the computer its pairing code is, and the two ways to it, the code first.
 */
@Composable
internal fun ConnectFirst(onScan: () -> Unit, onFind: () -> Unit) {
    BoxWithConstraints(Modifier.fillMaxSize()) {
        Column(
            Modifier.verticalScroll(rememberScrollState()).heightIn(min = maxHeight).fillMaxWidth()
                .padding(start = 24.dp, end = 24.dp, top = 8.dp, bottom = 24.dp),
            verticalArrangement = Arrangement.SpaceBetween,
        ) {
            Spacer(Modifier.height(1.dp))
            Column(horizontalAlignment = Alignment.CenterHorizontally, modifier = Modifier.fillMaxWidth()) {
                Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                    Box(
                        Modifier.size(72.dp).background(MaterialTheme.colorScheme.primary, MakoShapes.Card),
                        contentAlignment = Alignment.Center,
                    ) { Icon(Icons.Outlined.LaptopMac, null, Modifier.size(36.dp), tint = MaterialTheme.colorScheme.onPrimary) }
                    repeat(3) { Dot(MaterialTheme.colorScheme.outline, size = 4.dp) }
                    Surface(shape = MakoShapes.Card, color = MaterialTheme.colorScheme.surfaceContainerLow) {
                        Box(Modifier.size(64.dp), contentAlignment = Alignment.Center) {
                            Icon(Icons.Outlined.Smartphone, null, Modifier.size(32.dp))
                        }
                    }
                }
                Spacer(Modifier.height(24.dp))
                Text(
                    stringResource(R.string.connect_title), style = MaterialTheme.typography.headlineMedium,
                    modifier = Modifier.semantics { heading() },
                )
                Spacer(Modifier.height(24.dp))
                Surface(shape = MakoShapes.Card, color = MaterialTheme.colorScheme.surfaceContainerLow) {
                    Column(Modifier.padding(18.dp), verticalArrangement = Arrangement.spacedBy(16.dp)) {
                        ConnectionStep(1, R.string.connect_computer, R.string.connect_open)
                        HorizontalDivider(Modifier.padding(start = 40.dp), color = MakoColors.hairline)
                        ConnectionStep(2, R.string.connect_phone, R.string.connect_scan)
                    }
                }
            }
            Column(Modifier.padding(top = 32.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = onScan, shape = CircleShape, modifier = Modifier.fillMaxWidth().heightIn(min = 50.dp)) {
                    Icon(Icons.Outlined.QrCodeScanner, null, Modifier.size(20.dp))
                    Spacer(Modifier.width(10.dp))
                    Text(stringResource(R.string.scan_qr), style = MaterialTheme.typography.titleMedium)
                }
                OutlinedButton(
                    onClick = onFind, shape = CircleShape,
                    colors = androidx.compose.material3.ButtonDefaults.outlinedButtonColors(
                        containerColor = MaterialTheme.colorScheme.surfaceContainerLow,
                        contentColor = MaterialTheme.colorScheme.onSurface,
                    ),
                    modifier = Modifier.fillMaxWidth().heightIn(min = 50.dp),
                ) {
                    Icon(Icons.Outlined.Wifi, null, Modifier.size(20.dp))
                    Spacer(Modifier.width(10.dp))
                    Text(stringResource(R.string.connect_find), style = MaterialTheme.typography.titleMedium)
                }
            }
        }
    }
}

@Composable
private fun ConnectionStep(number: Int, title: Int, detail: Int) {
    Row(Modifier.fillMaxWidth().semantics(mergeDescendants = true) {}, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        Box(Modifier.size(28.dp).background(MaterialTheme.colorScheme.surfaceContainerHigh, CircleShape), contentAlignment = Alignment.Center) {
            Text(number.toString(), style = MaterialTheme.typography.labelLarge)
        }
        Column {
            Text(stringResource(title), style = MaterialTheme.typography.titleMedium)
            Text(stringResource(detail), Modifier.padding(top = 4.dp), style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

/**
 * NotifyCard asks, once a computer is linked, whether this device may say
 * when an agent waits for you: what the notifications are for, before
 * Android asks.
 */
@Composable
internal fun NotifyCard(onDone: () -> Unit, modifier: Modifier = Modifier) {
    val ask = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { onDone() }
    Surface(
        shape = MakoShapes.Card,
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        modifier = modifier.padding(horizontal = 12.dp, vertical = 6.dp).fillMaxWidth(),
    ) {
        Column(Modifier.padding(start = 16.dp, end = 12.dp, top = 14.dp, bottom = 8.dp)) {
            Row {
                Icon(Icons.Outlined.NotificationsNone, null, Modifier.padding(top = 1.dp).size(20.dp))
                Spacer(Modifier.width(12.dp))
                Column(Modifier.weight(1f)) {
                    Text(stringResource(R.string.notify_ask_title), style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
                    Text(
                        stringResource(R.string.notify_ask_body), style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 2.dp),
                    )
                }
            }
            Row(Modifier.fillMaxWidth().padding(top = 6.dp), horizontalArrangement = Arrangement.spacedBy(4.dp, Alignment.End)) {
                TextButton(onClick = onDone) { Text(stringResource(R.string.later)) }
                Button(
                    onClick = { if (Build.VERSION.SDK_INT >= 33) ask.launch(Manifest.permission.POST_NOTIFICATIONS) else onDone() },
                    shape = CircleShape, contentPadding = SmallButton,
                ) { Text(stringResource(R.string.enable_notifications)) }
            }
        }
    }
}

// A failed dial to a computer merely discovered on the network belongs on
// the Computers screen. Home reports saved peers and hosts of held sessions.
internal fun homeComputers(nodes: List<Node>, sessions: List<SessionInfo>, peers: List<String>): List<Node> {
    val saved = peers.mapTo(hashSetOf()) { it.substringBefore('@') }
    val hosts = sessions.mapTo(hashSetOf()) { it.nodeId }
    return nodes.filter {
        it.os != "android" && (it.trustsUs || it.peerId in saved || it.id in hosts)
    }
}

internal val SmallButton = PaddingValues(horizontal = 18.dp, vertical = 6.dp)

/** LinkBanner says which computers cannot be reached now, what the list shows of them being what they last said. */
@Composable
internal fun LinkBanner(down: List<Node>, modifier: Modifier = Modifier, onRetry: (String) -> Unit) {
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerLow,
        shape = MakoShapes.Card,
        modifier = modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 6.dp),
    ) {
        Row(Modifier.padding(start = 16.dp, end = 8.dp, top = 10.dp, bottom = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            Icon(Icons.Outlined.CloudOff, null, tint = MakoColors.statusFill(StatusColors.Needs), modifier = Modifier.size(20.dp))
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Text(stringResource(R.string.unreachable, down.joinToString(", ") { it.name }), style = MaterialTheme.typography.bodyMedium,
                    fontWeight = FontWeight.Medium)
                Text(stringResource(R.string.unreachable_body), style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            TextButton(onClick = { down.forEach { onRetry(it.id) } }) {
                Text(stringResource(R.string.reconnect))
            }
        }
    }
}
