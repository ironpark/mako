package dev.ironpark.mako.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.width
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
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
import androidx.compose.ui.text.input.TextFieldValue
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.net.NodeProjectFiles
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
    var commands by remember(session.nodeId, session.id) { mutableStateOf<List<Command>>(emptyList()) }
    var failed by remember(session.nodeId, session.id) { mutableStateOf(false) }
    var loading by remember(session.nodeId, session.id) { mutableStateOf(false) }
    var attempt by remember(session.nodeId, session.id) { mutableIntStateOf(0) }
    var sending by remember(session.nodeId, session.id) { mutableStateOf(false) }
    // The field's own value is the draft; what changes it here other than
    // typing sets both at once, as reconciling them after the fact lost
    // keys typed in between. External updates (e.g. synced host draft or
    // side-question insertion) sync cleanly when text diverges.
    var editing by remember(session.nodeId, session.id) { mutableStateOf(TextFieldValue(text, TextRange(text.length))) }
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
    fun submit(value: String, action: suspend (String) -> Unit) {
        if (sending || value.isBlank()) return
        sending = true
        act {
            try {
                action(value)
            } finally {
                sending = false
            }
        }
    }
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
    var uploads by remember(session.nodeId, session.id) { mutableStateOf<List<Upload>>(emptyList()) }
    var nextUploadId by remember { mutableLongStateOf(0L) }
    val attached = remember(text, session.project) { attachments(text, session.project) }
    val pick = rememberLauncherForActivityResult(ActivityResultContracts.GetMultipleContents()) { uris ->
        if (uris.isEmpty()) return@rememberLauncherForActivityResult
        val pending = uris.map { uri -> uri to Upload(nextUploadId++, fallbackName(uri), 0) }
        uploads = uploads + pending.map { it.second }
        act {
            try {
                for ((uri, placeholder) in pending) {
                    val up = withContext(Dispatchers.IO) { uploadMetadata(context, uri, placeholder) }
                    fun update(value: Upload) {
                        uploads = uploads.map { if (it.id == up.id) value else it }
                    }
                    update(up)
                    val path = withContext(Dispatchers.IO) {
                        val input = context.contentResolver.openInputStream(uri)
                            ?: error(resources.getString(R.string.attach_unreadable, up.name))
                        input.use {
                            mesh.daemon.stage(session.nodeId, up.name, it) { sent ->
                                withContext(Dispatchers.Main.immediate) { update(up.copy(sent = sent)) }
                            }
                        }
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
    // Asking beside the work: what is sent then goes as a side question, not into the conversation.
    var side by remember(session.nodeId, session.id) { mutableStateOf(false) }
    val sideOn = side && canSideQuestion && onSideQuestion != null

    Surface(color = Color.Transparent) {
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
                    val files = remember(mesh, session.nodeId) { NodeProjectFiles(mesh.daemon, session.nodeId) }
                    for (a in attached) key(a.path) {
                        val remove: () -> Unit = { set(withoutWord(editing.text, a.word)) }
                        if (a.image) Box {
                            RemoteThumbnail(files, a.path, named = false, onOpen = { onOpen(a.path) })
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
            // One pill holds the field, what it attaches and what sends it, as messengers have it.
            Surface(
                color = MaterialTheme.colorScheme.surfaceContainerLow,
                shape = RoundedCornerShape(28.dp),
                border = MakoColors.cardBorderStroke,
                shadowElevation = if (LocalMakoDark.current) 0.dp else 3.dp,
                modifier = Modifier.fillMaxWidth().padding(start = 12.dp, end = 12.dp, top = 6.dp, bottom = 8.dp),
            ) {
                Column {
                    AnimatedVisibility(visible = sideOn, enter = MakoMotion.cardEnter, exit = MakoMotion.cardExit) {
                        Row(
                            Modifier.fillMaxWidth().padding(start = 12.dp, end = 4.dp, top = 6.dp),
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Row(
                                Modifier.clip(CircleShape).background(MaterialTheme.colorScheme.primary).padding(start = 8.dp, end = 10.dp)
                                    .heightIn(min = 26.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Icon(Icons.Outlined.AutoAwesome, null, Modifier.size(13.dp), tint = MaterialTheme.colorScheme.onPrimary)
                                Spacer(Modifier.width(5.dp))
                                Text(
                                    stringResource(R.string.side_question_title), style = MaterialTheme.typography.labelMedium,
                                    fontWeight = FontWeight.SemiBold, color = MaterialTheme.colorScheme.onPrimary, maxLines = 1,
                                )
                            }
                            Spacer(Modifier.width(8.dp))
                            Text(
                                stringResource(R.string.side_question_not_logged), style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1, overflow = TextOverflow.Ellipsis,
                                modifier = Modifier.weight(1f),
                            )
                            IconButton(onClick = { side = false }, modifier = Modifier.size(40.dp)) {
                                Icon(Icons.Filled.Close, stringResource(R.string.side_question_leave), Modifier.size(16.dp))
                            }
                        }
                    }
                    Row(verticalAlignment = Alignment.Bottom) {
                        IconButton(
                            onClick = { pick.launch("*/*") },
                            enabled = session.state == "running" && mesh.canTransfer(session.nodeId),
                            modifier = Modifier.padding(start = 4.dp, bottom = 4.dp),
                        ) { Icon(Icons.Outlined.AttachFile, stringResource(R.string.attach)) }
                        if (canSideQuestion && onSideQuestion != null && (text.isEmpty() || sideOn)) {
                            val sideLabel = stringResource(R.string.side_question_title)
                            IconButton(
                                onClick = { side = !side },
                                enabled = session.state == "running",
                                modifier = Modifier.padding(bottom = 4.dp).semantics { selected = sideOn },
                            ) {
                                Icon(
                                    Icons.Outlined.AutoAwesome, sideLabel,
                                    tint = if (sideOn) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                            }
                        }
                        // A field of the pill's own, without the box and padding a TextField draws.
                        val interaction = remember { MutableInteractionSource() }
                        val style = MaterialTheme.typography.bodyLarge.copy(color = MaterialTheme.colorScheme.onSurface)
                        BasicTextField(
                            value = editing, onValueChange = { editing = it; onText(it.text) },
                            modifier = Modifier.weight(1f).heightIn(min = 56.dp, max = 168.dp),
                            textStyle = style, interactionSource = interaction,
                            cursorBrush = SolidColor(MaterialTheme.colorScheme.primary),
                        ) { field ->
                            TextFieldDefaults.DecorationBox(
                                value = editing.text, innerTextField = field, enabled = true, singleLine = false,
                                visualTransformation = VisualTransformation.None, interactionSource = interaction,
                                placeholder = {
                                    Text(
                                        stringResource(if (sideOn) R.string.side_question_hint else R.string.composer_hint),
                                        style = style, maxLines = 1, overflow = TextOverflow.Ellipsis,
                                    )
                                },
                                contentPadding = PaddingValues(start = 4.dp, end = 4.dp, top = 16.dp, bottom = 16.dp),
                                container = {},
                            )
                        }
                        if (showQueueAction && !sideOn) {
                            IconButton(
                                onClick = { submit(editing.text, onQueue) },
                                modifier = Modifier.padding(bottom = 4.dp),
                            ) {
                                Icon(
                                    Icons.AutoMirrored.Outlined.ScheduleSend,
                                    stringResource(R.string.queue_prompt),
                                    tint = MaterialTheme.colorScheme.primary,
                                )
                            }
                        }
                        // While the agent works and nothing is typed, the button stops it instead.
                        AnimatedContent(
                            targetState = showInterrupt && !sideOn,
                            transitionSpec = { MakoMotion.scaleFadeEnter togetherWith MakoMotion.scaleFadeExit },
                            label = "composerAction",
                            modifier = Modifier.padding(end = 6.dp, bottom = 6.dp),
                        ) { interrupt ->
                            if (interrupt) {
                                val stopInteraction = remember { MutableInteractionSource() }
                                FilledIconButton(
                                    onClick = onInterrupt,
                                    interactionSource = stopInteraction,
                                    modifier = Modifier.size(44.dp).pressScale(stopInteraction, pressedScale = 0.94f),
                                ) { Icon(Icons.Filled.Stop, stringResource(R.string.interrupt), Modifier.size(20.dp)) }
                            } else {
                                val sendEnabled = text.isNotBlank() && !sending && uploads.isEmpty() && session.state == "running"
                                val sendInteraction = remember { MutableInteractionSource() }
                                FilledIconButton(
                                    enabled = sendEnabled,
                                    interactionSource = sendInteraction,
                                    modifier = Modifier.size(44.dp).pressScale(sendInteraction, pressedScale = 0.94f, enabled = sendEnabled),
                                    onClick = {
                                        val submitted = editing.text
                                        if (sending || submitted.isBlank()) return@FilledIconButton
                                        if (sideOn) {
                                            set("")
                                            side = false
                                            onSideQuestion?.invoke(submitted.trim())
                                            return@FilledIconButton
                                        }
                                        val sideCmd = if (canSideQuestion && onSideQuestion != null) {
                                            parseSideQuestionCommand(session.agent, submitted)
                                        } else null
                                        if (sideCmd != null) {
                                            set("")
                                            onSideQuestion?.invoke(sideCmd.question)
                                            return@FilledIconButton
                                        }
                                        submit(submitted, onSend)
                                    },
                                ) {
                                    if (sending) CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
                                    else Icon(Icons.AutoMirrored.Filled.Send, stringResource(R.string.send), Modifier.size(19.dp))
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

private fun fallbackName(uri: Uri) = stagedName(uri.lastPathSegment?.substringAfterLast('/') ?: "attachment")

private fun uploadMetadata(context: android.content.Context, uri: Uri, placeholder: Upload): Upload {
    val resolver = context.contentResolver
    val columns = arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE)
    var name = placeholder.name
    var size = 0L
    // Providers may omit either column or decline the metadata request.
    runCatching {
        resolver.query(uri, columns, null, null, null)?.use { cursor ->
            if (cursor.moveToFirst()) {
                val n = cursor.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                val s = cursor.getColumnIndex(OpenableColumns.SIZE)
                if (n >= 0 && !cursor.isNull(n)) name = stagedName(cursor.getString(n))
                if (s >= 0 && !cursor.isNull(s)) size = cursor.getLong(s)
            }
        }
    }
    if (!name.contains('.')) {
        val type = runCatching { resolver.getType(uri) }.getOrNull()
        MimeTypeMap.getSingleton().getExtensionFromMimeType(type)?.let { name += ".$it" }
    }
    return placeholder.copy(name = name, size = size)
}
