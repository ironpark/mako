package dev.ironpark.mako.ui

import androidx.compose.animation.AnimatedVisibility
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material.icons.outlined.Smartphone
import androidx.compose.material3.Button
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.semantics.Role
import android.content.ClipData
import android.content.Intent
import android.widget.Toast
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.outlined.Add
import androidx.compose.material.icons.outlined.Close
import androidx.compose.material.icons.outlined.ContentCopy
import androidx.compose.material.icons.outlined.Edit
import androidx.compose.material.icons.outlined.QrCodeScanner
import androidx.compose.material.icons.outlined.Share
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.ListItem
import androidx.compose.material3.ListItemDefaults
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.ClipEntry
import androidx.compose.ui.platform.LocalClipboard
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import kotlinx.coroutines.delay
import dev.ironpark.mako.v2.Node
import kotlinx.coroutines.launch

/**
 * MeshScreen is this device's place on the mesh: its name and key, the
 * computers it knows and whether each lets it in, asking those that do not,
 * and the addresses of computers mDNS does not find.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun MeshScreen(mesh: Mesh, onBack: () -> Unit, onScan: () -> Unit) {
    val self by mesh.self.collectAsState()
    val nodes by mesh.nodes.collectAsState()
    val access by mesh.access.collectAsState()
    val peers by mesh.peers.collectAsState()
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    val resources = LocalResources.current
    val clipboard = LocalClipboard.current
    var adding by remember { mutableStateOf(false) }
    var naming by remember { mutableStateOf(false) }
    var asked by remember { mutableStateOf(setOf<String>()) }

    val act = actor()

    Scaffold(
        topBar = {
            TopAppBar(
                title = { Text(stringResource(R.string.computers)) },
                navigationIcon = {
                    IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.back)) }
                },
            )
        },
    ) { pad ->
        // Those that let this device in, or did and cannot be reached; and those found that have yet to.
        val (mine, found) = nodes.partition { it.trustsUs || (it.linkDown() && it.hops == 0) }
        var advanced by rememberSaveable { mutableStateOf(false) }
        Column(Modifier.fillMaxSize().padding(pad).verticalScroll(rememberScrollState()).padding(bottom = 24.dp)) {
            if (mine.isNotEmpty()) Section(stringResource(R.string.my_computers)) {
                Column {
                    mine.forEachIndexed { i, n ->
                        if (i > 0) HorizontalDivider(Modifier.padding(start = 72.dp), color = MakoColors.subtleDivider)
                        NodeItem(n, asked = false, onAsk = {}, onRelink = { act { mesh.relink(n.id) } })
                    }
                }
            }

            Section(stringResource(R.string.connect_new)) {
                Column {
                    Row(
                        Modifier.fillMaxWidth().clickable(role = Role.Button, onClick = onScan).heightIn(min = 76.dp)
                            .padding(start = 14.dp, end = 12.dp, top = 12.dp, bottom = 12.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Box(
                            Modifier.size(44.dp).background(MakoColors.hero, RoundedCornerShape(14.dp)),
                            contentAlignment = Alignment.Center,
                        ) { Icon(Icons.Outlined.QrCodeScanner, null, Modifier.size(22.dp), tint = MakoColors.onHero) }
                        Spacer(Modifier.width(14.dp))
                        Column(Modifier.weight(1f)) {
                            Text(stringResource(R.string.scan_qr), style = MaterialTheme.typography.titleMedium)
                            Text(
                                stringResource(R.string.scan_qr_where), style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 2.dp),
                            )
                        }
                        Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = MaterialTheme.colorScheme.outline)
                    }
                    HorizontalDivider(Modifier.padding(start = 72.dp), color = MakoColors.subtleDivider)
                    if (found.isEmpty()) {
                        Text(
                            stringResource(if (mine.isEmpty()) R.string.no_computers else R.string.no_more_computers),
                            style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(start = 16.dp, end = 16.dp, top = 16.dp),
                        )
                        if (!advanced) AddAddressButton { adding = true }
                    }
                    found.forEachIndexed { i, n ->
                        if (i > 0) HorizontalDivider(Modifier.padding(start = 72.dp), color = MakoColors.subtleDivider)
                        NodeItem(n, asked = n.id in asked, via = n.via.takeIf { it.isNotEmpty() }?.let(mesh::nodeName), onAsk = {
                            act {
                                mesh.askToJoin(n.id, resources.getString(R.string.ask_note, Mesh.deviceName()))
                                asked = asked + n.id
                            }
                        }, onRelink = { act { mesh.relink(n.id) } })
                    }
                }
            }

            Section(stringResource(R.string.this_device)) {
                Row(
                    Modifier.fillMaxWidth().heightIn(min = 68.dp).padding(start = 14.dp, end = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Box(
                        Modifier.size(44.dp).background(MaterialTheme.colorScheme.surfaceContainerHigh, RoundedCornerShape(14.dp)),
                        contentAlignment = Alignment.Center,
                    ) { Icon(Icons.Outlined.Smartphone, null, Modifier.size(22.dp)) }
                    Spacer(Modifier.width(14.dp))
                    Column(Modifier.weight(1f)) {
                        Text(self?.name.orEmpty(), style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Text(
                            stringResource(R.string.device_name_note), style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    IconButton(onClick = { naming = true }) { Icon(Icons.Outlined.Edit, stringResource(R.string.rename), Modifier.size(20.dp)) }
                }
            }

            // What pairing by code never needs: the key to copy to a computer by hand, and addresses mDNS does not find.
            FoldHeading(stringResource(R.string.advanced_mesh), 0, advanced, Modifier.padding(top = 4.dp)) { advanced = !advanced }
            AnimatedVisibility(advanced, enter = MakoMotion.cardEnter, exit = MakoMotion.cardExit) {
                Section("") {
                    Column {
                        val key = access?.key
                        if (key != null && key.line.isNotEmpty()) {
                            Row(Modifier.fillMaxWidth().padding(start = 16.dp, end = 6.dp, top = 12.dp, bottom = 10.dp), verticalAlignment = Alignment.CenterVertically) {
                                Column(Modifier.weight(1f)) {
                                    Text(stringResource(R.string.device_key), style = MaterialTheme.typography.titleSmall)
                                    Text(
                                        key.fingerprint, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.padding(top = 2.dp),
                                    )
                                }
                                IconButton(onClick = {
                                    scope.launch {
                                        clipboard.setClipEntry(ClipEntry(ClipData.newPlainText("mako", key.line)))
                                        Toast.makeText(context, R.string.key_copied, Toast.LENGTH_SHORT).show()
                                    }
                                }) { Icon(Icons.Outlined.ContentCopy, stringResource(R.string.copy), Modifier.size(20.dp)) }
                                IconButton(onClick = {
                                    val send = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, key.line)
                                    context.startActivity(Intent.createChooser(send, null))
                                }) { Icon(Icons.Outlined.Share, stringResource(R.string.share), Modifier.size(20.dp)) }
                            }
                            HorizontalDivider(Modifier.padding(start = 16.dp), color = MakoColors.subtleDivider)
                        }
                        Text(stringResource(R.string.addresses), style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(start = 16.dp, end = 16.dp, top = 12.dp))
                        Text(
                            stringResource(R.string.addresses_note), style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(start = 16.dp, end = 16.dp, top = 2.dp, bottom = 4.dp),
                        )
                        for (p in peers) Row(Modifier.fillMaxWidth().padding(start = 16.dp, end = 6.dp), verticalAlignment = Alignment.CenterVertically) {
                            Text(p, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall, modifier = Modifier.weight(1f))
                            IconButton(onClick = { act { mesh.removePeer(p) } }) {
                                Icon(Icons.Outlined.Close, stringResource(R.string.remove), Modifier.size(18.dp))
                            }
                        }
                        AddAddressButton { adding = true }
                    }
                }
            }
        }
    }

    if (adding) {
        TextDialog(
            title = stringResource(R.string.add_address),
            initial = "",
            hint = stringResource(R.string.address_hint),
            action = stringResource(R.string.add),
            onDismiss = { adding = false },
            onDone = {
                adding = false
                act { mesh.addPeer(it) }
            },
        )
    }
    if (naming) {
        TextDialog(
            title = stringResource(R.string.rename),
            initial = self?.name.orEmpty(),
            onDismiss = { naming = false },
            onDone = {
                naming = false
                act { mesh.rename(it) }
            },
        )
    }
}

@Composable
private fun AddAddressButton(onClick: () -> Unit) {
    TextButton(onClick = onClick, modifier = Modifier.padding(horizontal = 6.dp, vertical = 4.dp)) {
        Icon(Icons.Outlined.Add, null, Modifier.size(18.dp))
        Spacer(Modifier.width(6.dp))
        Text(stringResource(R.string.add_address))
    }
}

/** Whether this device's link to n is down or being made again; an older daemon does not say. */
internal fun Node.linkDown(): Boolean = link == Mesh.LINK_DOWN || link == Mesh.LINK_LINKING

/**
 * How a link down stands: being made, or when it is tried again, counting
 * down, with why the last try failed.
 */
@Composable
private fun linkText(n: Node): String {
    var now by remember { mutableLongStateOf(System.currentTimeMillis()) }
    LaunchedEffect(n.relinkAt) {
        // Counts down to the next try, and stops there.
        while (n.link == Mesh.LINK_DOWN && n.relinkAt.millis() > now) {
            delay(1_000)
            now = System.currentTimeMillis()
        }
    }
    val wait = if (n.hasRelinkAt()) (n.relinkAt.millis() - now + 999) / 1000 else 0
    val text = when {
        n.link == Mesh.LINK_LINKING -> stringResource(R.string.connecting)
        wait > 0 -> stringResource(R.string.offline_retry_in, wait)
        else -> stringResource(R.string.offline_retrying)
    }
    return dotted(text, n.linkError)
}

/**
 * NodeItem is a computer: what it runs, its name and where it is, and how
 * this device stands with it: let in, to be linked again, asked, or to ask.
 */
@Composable
private fun NodeItem(n: Node, asked: Boolean, via: String? = null, onAsk: () -> Unit, onRelink: () -> Unit) {
    val linked = n.trustsUs && !n.linkDown()
    Row(
        Modifier.fillMaxWidth().heightIn(min = 76.dp).padding(start = 14.dp, end = 12.dp, top = 12.dp, bottom = 12.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Box(
            Modifier.size(44.dp).background(
                if (linked) StatusColors.Done.copy(alpha = 0.14f) else MaterialTheme.colorScheme.surfaceContainerHigh, RoundedCornerShape(14.dp),
            ),
            contentAlignment = Alignment.Center,
        ) {
            Icon(
                osIcon(n.os), null, Modifier.size(22.dp),
                tint = if (linked) MakoColors.statusInk(StatusColors.Done) else MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Spacer(Modifier.width(14.dp))
        Column(Modifier.weight(1f)) {
            Text(n.name, style = MaterialTheme.typography.titleMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
            Text(
                dotted(osName(n.os), n.addr.ifEmpty { n.source }),
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.padding(top = 2.dp),
            )
            if (via != null) Text(
                stringResource(R.string.sessions_via, via), style = MaterialTheme.typography.bodySmall,
                color = MakoColors.statusInk(StatusColors.Done), maxLines = 1, overflow = TextOverflow.Ellipsis,
            )
            else if (n.linkDown()) Text(
                linkText(n), style = MaterialTheme.typography.bodySmall, maxLines = 2, overflow = TextOverflow.Ellipsis,
                color = MakoColors.statusInk(if (n.link == Mesh.LINK_LINKING) StatusColors.Waiting else StatusColors.Approval),
            )
            if (asked) Text(
                stringResource(R.string.asked, n.name), style = MaterialTheme.typography.bodySmall,
                color = MakoColors.statusInk(StatusColors.Waiting), maxLines = 2, overflow = TextOverflow.Ellipsis,
            )
        }
        Spacer(Modifier.width(10.dp))
        when {
            // Not let in reads the same as not linked: only a link made says which.
            n.linkDown() -> OutlinedButton(
                onClick = onRelink, enabled = n.link != Mesh.LINK_LINKING, shape = CircleShape, contentPadding = SmallButton,
            ) { Text(stringResource(R.string.reconnect)) }
            n.trustsUs -> StatusChip(stringResource(R.string.lets_in), StatusColors.Done)
            asked -> {}
            else -> Button(onClick = onAsk, shape = CircleShape, contentPadding = SmallButton) { Text(stringResource(R.string.ask_to_join)) }
        }
    }
}
