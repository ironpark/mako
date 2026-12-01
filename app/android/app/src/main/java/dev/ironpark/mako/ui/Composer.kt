package dev.ironpark.mako.ui

import android.net.Uri
import android.provider.OpenableColumns
import android.webkit.MimeTypeMap
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.automirrored.outlined.ScheduleSend
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Stop
import androidx.compose.material.icons.outlined.AttachFile
import androidx.compose.material.icons.outlined.AutoAwesome
import androidx.compose.material.icons.outlined.Queue
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.TextRange
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.TextFieldValue
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.R
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.v2.Command
import dev.ironpark.mako.v2.HostQueued
import dev.ironpark.mako.v2.SessionInfo
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

/** A file on its way to the session's node, and how much of it has gone. */
private data class Upload(val id: Long, val name: String, val size: Long, val sent: Long = 0)

/**
 * Suggestions only insert text. Sending is explicit and a failed send
 * retains the draft. Files attached are sent to the session's node first,
 * then go into the draft by the paths its node keeps them at, as files
 * dropped on the desktop's composer do; images among them show over it.
 */
@Composable
internal fun Composer(
    mesh: Mesh, session: SessionInfo, text: String, onText: (String) -> Unit,
    onSend: suspend (String) -> Unit, onInterrupt: () -> Unit,
    onOpen: (String) -> Unit = {},
    suggestion: String = "",
    onDismissSuggestion: () -> Unit = {},
    queuedPrompts: List<HostQueued> = emptyList(),
    onCancelQueued: ((String) -> Unit)? = null,
    canQueue: Boolean = false,
    onQueue: (suspend (String) -> Unit)? = null,
    canSideQuestion: Boolean = false,
    onSideQuestion: ((String) -> Unit)? = null,
) {
    var commands by remember(session.id) { mutableStateOf<List<Command>>(emptyList()) }
    var failed by remember(session.id) { mutableStateOf(false) }
    var loading by remember(session.id) { mutableStateOf(false) }
    var attempt by remember(session.id) { mutableIntStateOf(0) }
    var sending by remember(session.id) { mutableStateOf(false) }
    // The field's own value is the draft; what changes it here other than
    // typing sets both at once, as reconciling them after the fact lost
    // keys typed in between. External updates (e.g. synced host draft or
    // side-question insertion) sync cleanly when text diverges.
    var editing by remember(session.id) { mutableStateOf(TextFieldValue(text, TextRange(text.length))) }
    LaunchedEffect(text) {
        if (text != editing.text) {
            editing = TextFieldValue(text, TextRange(text.length))
        }
    }
    fun set(t: String) {
        editing = TextFieldValue(t, TextRange(t.length))
        onText(t)
    }
    val act = actor()
    LaunchedEffect(session.nodeId, session.id, session.project, attempt) {
        loading = true
        try {
            commands = mesh.daemon.commands(session.nodeId, session.id)
            failed = false
        } catch (e: CancellationException) { throw e }
        catch (_: Exception) { failed = true }
        finally { loading = false }
    }
    val matches = remember(text, commands) { matchingCommands(text, commands) }
    val context = LocalContext.current
    val resources = LocalResources.current
    var uploads by remember(session.id) { mutableStateOf<List<Upload>>(emptyList()) }
    val attached = remember(text, session.project) { attachments(text, session.project) }
    val pick = rememberLauncherForActivityResult(ActivityResultContracts.GetMultipleContents()) { uris ->
        if (uris.isEmpty()) return@rememberLauncherForActivityResult
        val pending = uris.mapIndexed { i, uri -> uri to Upload(System.nanoTime() + i, displayName(context, uri), fileSize(context, uri)) }
        uploads = uploads + pending.map { it.second }
        act {
            try {
                // One at a time, each into the draft as it arrives.
                for ((uri, up) in pending) {
                    val path = withContext(Dispatchers.IO) {
                        val input = context.contentResolver.openInputStream(uri) ?: error(resources.getString(R.string.attach_unreadable, up.name))
                        input.use { mesh.daemon.stage(session.nodeId, up.name, it) { sent -> uploads = uploads.map { u -> if (u.id == up.id) u.copy(sent = sent) else u } } }
                    }
                    uploads = uploads.filterNot { it.id == up.id }
                    set(withPath(editing.text, path))
                }
            } finally {
                val ids = pending.map { it.second.id }.toSet()
                uploads = uploads.filterNot { it.id in ids }
            }
        }
    }
    val showAttachments = attached.isNotEmpty() || uploads.isNotEmpty()
    val showCommands = text.startsWith('/') && !text.any { it.isWhitespace() }
    val showInterrupt = session.working() && text.isBlank() && uploads.isEmpty()
    val ghost = remember(text, suggestion, showCommands, session.state, session.status, session.approval.id, session.dialog.id, session.authError.kind) {
        if (showCommands || suggestion.isEmpty() || !restsAtPrompt(session)) ""
        else ghostSuffix(text, suggestion)
    }
    val showQueueAction = canQueue && onQueue != null && session.working() && text.isNotBlank() && !sending && uploads.isEmpty()

    Surface(color = MaterialTheme.colorScheme.surface) {
        Column(Modifier.navigationBarsPadding()) {
            AnimatedVisibility(
                visible = queuedPrompts.isNotEmpty(),
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                Surface(
                    color = MaterialTheme.colorScheme.surfaceContainerLow,
                    shape = RoundedCornerShape(12.dp),
                    border = MakoColors.cardBorderStroke,
                    modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 4.dp),
                ) {
                    Column(Modifier.padding(horizontal = 10.dp, vertical = 6.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                        Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                            Icon(Icons.Outlined.Queue, null, Modifier.size(14.dp), tint = MaterialTheme.colorScheme.primary)
                            Text(
                                stringResource(R.string.queued_prompts_header, queuedPrompts.size),
                                style = MaterialTheme.typography.labelSmall,
                                fontWeight = FontWeight.SemiBold,
                                color = MaterialTheme.colorScheme.primary,
                            )
                        }
                        for (item in queuedPrompts) key(item.id) {
                            Row(
                                Modifier.fillMaxWidth(),
                                verticalAlignment = Alignment.CenterVertically,
                                horizontalArrangement = Arrangement.spacedBy(6.dp),
                            ) {
                                Text(
                                    item.text.replace(Regex("\\s+"), " ").trim(),
                                    style = MaterialTheme.typography.bodySmall,
                                    color = MaterialTheme.colorScheme.onSurface,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis,
                                    modifier = Modifier.weight(1f),
                                )
                                if (onCancelQueued != null) {
                                    IconButton(onClick = { onCancelQueued(item.id) }, modifier = Modifier.size(24.dp)) {
                                        Icon(
                                            Icons.Filled.Close,
                                            stringResource(R.string.queued_prompt_cancel),
                                            Modifier.size(14.dp),
                                            tint = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                }
                            }
                        }
                    }
                }
            }
            AnimatedVisibility(
                visible = ghost.isNotEmpty(),
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                if (ghost.isNotEmpty()) {
                    PromptSuggestionStrip(
                        draft = text,
                        suggestion = suggestion,
                        suffix = ghost,
                        onAccept = { set(text + ghost) },
                        onDismiss = onDismissSuggestion,
                    )
                }
            }
            AnimatedVisibility(
                visible = showAttachments,
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                Row(
                    Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(start = 12.dp, end = 12.dp, top = 8.dp),
                    horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.Bottom,
                ) {
                    for (a in attached) key(a.path) {
                        val remove: () -> Unit = { set(withoutWord(editing.text, a.word)) }
                        if (a.image) Box {
                            RemoteThumbnail(mesh.daemon, session.nodeId, a.path, named = false, onOpen = { onOpen(a.path) })
                            Surface(Modifier.align(Alignment.TopEnd).padding(3.dp).size(24.dp).clickable(onClick = remove),
                                shape = RoundedCornerShape(12.dp), color = MaterialTheme.colorScheme.surfaceContainerHighest.copy(alpha = 0.9f)) {
                                Icon(Icons.Filled.Close, stringResource(R.string.attach_remove), Modifier.padding(4.dp))
                            }
                        } else FileChip(baseName(a.path), onClick = { onOpen(a.path) }) {
                            IconButton(onClick = remove, modifier = Modifier.size(28.dp)) {
                                Icon(Icons.Filled.Close, stringResource(R.string.attach_remove), Modifier.size(16.dp))
                            }
                        }
                    }
                    for (u in uploads) key(u.id) {
                        FileChip(u.name) {
                            val progress = if (u.size > 0) (u.sent.toFloat() / u.size).coerceIn(0f, 1f) else null
                            Box(Modifier.size(28.dp), contentAlignment = Alignment.Center) {
                                if (progress != null) CircularProgressIndicator(progress = { progress }, Modifier.size(16.dp), strokeWidth = 2.dp)
                                else CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                            }
                        }
                    }
                }
            }
            AnimatedVisibility(
                visible = showCommands,
                enter = MakoMotion.cardEnter,
                exit = MakoMotion.cardExit,
            ) {
                Column(Modifier.fillMaxWidth()) {
                    HorizontalDivider(color = MakoColors.subtleDivider)
                    if (loading) LinearProgressIndicator(Modifier.fillMaxWidth())
                    if (failed) TextButton(onClick = { attempt++ }, enabled = !loading) { Text(stringResource(R.string.commands_retry)) }
                    if (!loading && !failed && matches.isEmpty()) Text(
                        stringResource(R.string.commands_empty),
                        Modifier.padding(12.dp),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                    LazyColumn(Modifier.fillMaxWidth().heightIn(max = 200.dp)) {
                        items(matches, key = { it.name }) { command ->
                            ListItem(
                                modifier = Modifier.clickable { set("/${command.name} ") },
                                headlineContent = { Text("/${command.name}" + command.args.takeIf { it.isNotBlank() }?.let { " $it" }.orEmpty()) },
                                supportingContent = { Text(dotted(command.description, command.source), maxLines = 2, overflow = TextOverflow.Ellipsis) },
                            )
                        }
                    }
                }
            }
            Row(Modifier.fillMaxWidth().padding(start = 10.dp, end = 10.dp, top = 6.dp, bottom = 8.dp),
                verticalAlignment = Alignment.Bottom, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                // One pill holds the field and what it attaches, as messengers have it.
                Surface(
                    color = MaterialTheme.colorScheme.surfaceContainerHigh,
                    shape = RoundedCornerShape(26.dp),
                    border = MakoColors.cardBorderStroke,
                    modifier = Modifier.weight(1f),
                ) {
                    Row(verticalAlignment = Alignment.Bottom) {
                        IconButton(
                            onClick = { pick.launch("*/*") },
                            enabled = session.state == "running" && mesh.canTransfer(session.nodeId),
                            modifier = Modifier.padding(start = 2.dp, bottom = 2.dp),
                        ) { Icon(Icons.Outlined.AttachFile, stringResource(R.string.attach)) }
                        if (canSideQuestion && onSideQuestion != null && text.isEmpty()) {
                            IconButton(
                                onClick = { onSideQuestion("") },
                                enabled = session.state == "running",
                                modifier = Modifier.padding(bottom = 2.dp),
                            ) {
                                Icon(
                                    Icons.Outlined.AutoAwesome,
                                    stringResource(R.string.side_question_title),
                                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                            }
                        }
                        // A field of the pill's own, without the box and padding a TextField draws.
                        val interaction = remember { MutableInteractionSource() }
                        val style = MaterialTheme.typography.bodyLarge.copy(color = MaterialTheme.colorScheme.onSurface)
                        BasicTextField(
                            value = editing, onValueChange = { editing = it; onText(it.text) },
                            modifier = Modifier.weight(1f).heightIn(min = 52.dp, max = 168.dp),
                            textStyle = style, interactionSource = interaction,
                            cursorBrush = SolidColor(MaterialTheme.colorScheme.primary),
                        ) { field ->
                            TextFieldDefaults.DecorationBox(
                                value = editing.text, innerTextField = field, enabled = true, singleLine = false,
                                visualTransformation = VisualTransformation.None, interactionSource = interaction,
                                placeholder = { Text(stringResource(R.string.composer_hint), style = style) },
                                contentPadding = PaddingValues(start = 4.dp, end = if (showQueueAction) 4.dp else 16.dp, top = 14.dp, bottom = 14.dp),
                                container = {},
                            )
                        }
                        if (showQueueAction) {
                            IconButton(
                                onClick = {
                                    val submitted = text
                                    sending = true
                                    act {
                                        try {
                                            onQueue(submitted)
                                            if (editing.text == submitted) set("")
                                        } finally { sending = false }
                                    }
                                },
                                modifier = Modifier.padding(end = 2.dp, bottom = 2.dp),
                            ) {
                                Icon(
                                    Icons.AutoMirrored.Outlined.ScheduleSend,
                                    stringResource(R.string.queue_prompt),
                                    tint = MaterialTheme.colorScheme.primary,
                                )
                            }
                        }
                    }
                }
                // While the agent works and nothing is typed, the button stops it instead.
                AnimatedContent(
                    targetState = showInterrupt,
                    transitionSpec = { MakoMotion.scaleFadeEnter togetherWith MakoMotion.scaleFadeExit },
                    label = "composerAction",
                ) { interrupt ->
                    if (interrupt) {
                        val stopInteraction = remember { MutableInteractionSource() }
                        FilledTonalIconButton(
                            onClick = onInterrupt,
                            interactionSource = stopInteraction,
                            colors = IconButtonDefaults.filledTonalIconButtonColors(
                                containerColor = MaterialTheme.colorScheme.errorContainer,
                                contentColor = MaterialTheme.colorScheme.onErrorContainer,
                            ),
                            modifier = Modifier.size(52.dp).pressScale(stopInteraction, pressedScale = 0.94f),
                        ) { Icon(Icons.Filled.Stop, stringResource(R.string.interrupt)) }
                    } else {
                        val sendEnabled = text.isNotBlank() && !sending && uploads.isEmpty() && session.state == "running"
                        val sendInteraction = remember { MutableInteractionSource() }
                        FilledIconButton(
                            enabled = sendEnabled,
                            interactionSource = sendInteraction,
                            modifier = Modifier.size(52.dp).pressScale(sendInteraction, pressedScale = 0.94f, enabled = sendEnabled),
                            onClick = {
                                val submitted = text
                                val sideCmd = if (canSideQuestion && onSideQuestion != null) {
                                    parseSideQuestionCommand(session.agent, submitted)
                                } else null
                                if (sideCmd != null) {
                                    set("")
                                    onSideQuestion?.invoke(sideCmd.question)
                                    return@FilledIconButton
                                }
                                sending = true
                                act {
                                    try {
                                        onSend(submitted)
                                        if (editing.text == submitted) set("")
                                    } finally { sending = false }
                                }
                            },
                        ) {
                            if (sending) CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
                            else Icon(Icons.AutoMirrored.Filled.Send, stringResource(R.string.send))
                        }
                    }
                }
            }
        }
    }
}

/** The name uri's file goes by, as a staged file keeps it: with an extension for its type. */
private fun displayName(context: android.content.Context, uri: Uri): String {
    val name = runCatching {
        context.contentResolver.query(uri, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)?.use { c ->
            if (c.moveToFirst()) c.getString(0) else null
        }
    }.getOrNull() ?: uri.lastPathSegment?.substringAfterLast('/') ?: "attachment"
    val clean = stagedName(name)
    if (clean.contains('.')) return clean
    val ext = context.contentResolver.getType(uri)?.let { MimeTypeMap.getSingleton().getExtensionFromMimeType(it) }
    return if (ext != null) "$clean.$ext" else clean
}

/** How long uri's file is, or 0 when its provider does not say. */
private fun fileSize(context: android.content.Context, uri: Uri): Long = runCatching {
    context.contentResolver.query(uri, arrayOf(OpenableColumns.SIZE), null, null, null)?.use { c ->
        if (c.moveToFirst() && !c.isNull(0)) c.getLong(0) else 0L
    }
}.getOrNull() ?: 0L
