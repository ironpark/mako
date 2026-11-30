package dev.ironpark.mako.ui

import android.app.Activity
import android.content.Context
import android.content.ContextWrapper
import android.view.View
import android.view.Window
import android.view.WindowManager
import android.view.inputmethod.EditorInfo
import android.view.inputmethod.InputConnection
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.ExperimentalComposeUiApi
import androidx.compose.ui.platform.InterceptPlatformTextInput
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.platform.PlatformTextInputMethodRequest
import androidx.compose.ui.text.input.TextFieldValue
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dev.ironpark.mako.net.SecretSeal
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.workspace.Json
import kotlinx.coroutines.launch
import java.util.WeakHashMap
import kotlin.coroutines.cancellation.CancellationException

/**
 * SecretRequest is what a secret's card shows of its approval
 * (docs/protocol.md, Secrets): what the session's daemon itself vouches
 * for, the computer, session, agent, project, whether the agent runs
 * sandboxed and how long the secret is kept, apart from what the agent
 * says, its name, prompt and env hint, which is only quoted.
 */
internal data class SecretRequest(
    val name: String,
    val prompt: String,
    val env: String,
    val nodeName: String,
    val sessionName: String,
    val agent: String,
    val project: String,
    val sandboxed: Boolean,
    val ttlSeconds: Int,
    val singleUse: Boolean,
)

private const val MAX_SECRET_PROMPT_LINES = 12

/**
 * Strips control characters, bidirectional overrides/isolates, zero-width
 * marks, and Unicode line/paragraph separators from untrusted secret card
 * text, capping length and (when multiline) line count.
 */
internal fun cleanSecretField(s: String, multiline: Boolean = false, maxChars: Int = 200): String {
    if (s.isEmpty()) return ""
    val out = StringBuilder(minOf(s.length, maxChars))
    var lines = 0
    var i = 0
    while (i < s.length && out.length < maxChars) {
        val cp = s.codePointAt(i)
        val count = Character.charCount(cp)
        i += count
        when {
            cp == '\n'.code && multiline && lines < MAX_SECRET_PROMPT_LINES -> {
                out.append('\n')
                lines++
            }
            cp == '\n'.code || cp == '\r'.code || cp == '\t'.code || cp == 0x2028 || cp == 0x2029 -> {
                out.append(' ')
            }
            isSpoofingCodePoint(cp) -> {}
            else -> {
                if (out.length + count > maxChars) break
                out.appendCodePoint(cp)
            }
        }
    }
    return out.toString().trim()
}

private fun isSpoofingCodePoint(cp: Int): Boolean =
    Character.isISOControl(cp) ||
        (cp in 0x202A..0x202E) ||
        (cp in 0x2066..0x2069) ||
        cp == 0x200E || cp == 0x200F || cp == 0x061C ||
        cp == 0x200B || cp == 0x200C || cp == 0x200D || cp == 0xFEFF ||
        cp == 0xFFFD

/**
 * The secret approval a asks for, sanitized client-side; when session and
 * authenticated nodeName are provided, node/session/agent/project come from
 * the mesh-authenticated SessionInfo/node list rather than untrusted
 * Approval.input JSON.
 */
internal fun secretRequest(a: Approval, session: SessionInfo? = null, nodeName: String = ""): SecretRequest {
    @Suppress("UNCHECKED_CAST")
    val input = runCatching { Json.parse(a.input) as? Map<String, Any?> }.getOrNull().orEmpty()
    fun str(key: String) = input[key] as? String ?: ""
    val trustedNode = nodeName.ifEmpty { str("node_name") }
    val trustedSession = session?.name?.ifEmpty { null } ?: str("session_name")
    val trustedAgent = session?.agent?.ifEmpty { null } ?: str("agent")
    val trustedProject = session?.project?.ifEmpty { null } ?: str("project")
    return SecretRequest(
        name = cleanSecretField(str("name").ifEmpty { a.detail }, multiline = false, maxChars = 128),
        prompt = cleanSecretField(str("prompt"), multiline = true, maxChars = 512),
        env = cleanSecretField(str("env"), multiline = false, maxChars = 64),
        nodeName = cleanSecretField(trustedNode, multiline = false, maxChars = 128),
        sessionName = cleanSecretField(trustedSession, multiline = false, maxChars = 128),
        agent = cleanSecretField(trustedAgent, multiline = false, maxChars = 64),
        project = cleanSecretField(trustedProject, multiline = false, maxChars = 256),
        sandboxed = input["sandboxed"] as? Boolean ?: false,
        ttlSeconds = (input["ttl_seconds"] as? Double)?.toInt() ?: 0,
        singleUse = input["single_use"] as? Boolean ?: false,
    )
}

/**
 * SecretDraft is what the user has typed into a secret's card, and how the
 * card stands: whether it takes several lines, whether its answer is on
 * its way, and why the last one was refused. It lives in memory alone.
 */
internal class SecretDraft {
    var text by mutableStateOf(TextFieldValue(""))
    var multiline by mutableStateOf(false)
    var sending by mutableStateOf(false)
    var error by mutableStateOf("")

    /** Forgets what was typed. */
    fun clear() {
        text = TextFieldValue("")
        sending = false
        error = ""
    }
}

/**
 * SecretDrafts holds the drafts of the secrets asked for, by approval,
 * across a rotation of the screen: in a ViewModel, never in saved state,
 * which would write a secret to disk with the activity's Bundle. A draft is
 * dropped once its secret is sent, or its approval is gone, answered,
 * withdrawn or expired.
 */
internal class SecretDrafts : ViewModel() {
    private val drafts = HashMap<String, SecretDraft>()

    /**
     * The draft of the secret the approval of s asks for; unless keep, as
     * for a card leaving once its approval is gone, one not kept, if none
     * is held.
     */
    fun of(s: SessionInfo, keep: Boolean = true): SecretDraft {
        val key = key(s.nodeId, s.id, s.approval.id)
        return if (keep) of(key) else synchronized(drafts) { drafts[key] } ?: SecretDraft()
    }

    fun of(key: String): SecretDraft = synchronized(drafts) { drafts.getOrPut(key) { SecretDraft() } }

    /** Drops the draft of key, its secret sent. */
    fun drop(key: String) {
        synchronized(drafts) { drafts.remove(key) }?.clear()
    }

    /**
     * Submits the typed secret in viewModelScope so an in-flight RPC survives
     * configuration changes (such as screen rotation) and cleanly drops the
     * draft on success or populates draft.error on failure.
     */
    fun submit(session: SessionInfo, tooLong: String, send: suspend (ByteArray) -> Unit) {
        val k = key(session.nodeId, session.id, session.approval.id)
        val draft = of(k)
        if (draft.sending || draft.text.text.isEmpty()) return
        viewModelScope.launch {
            val sent = sendSecret(draft, tooLong, send)
            if (sent) drop(k)
        }
    }

    /**
     * Denies the secret request in viewModelScope, immediately clearing any
     * typed plaintext and locking the card against a concurrent send.
     */
    fun deny(session: SessionInfo, action: suspend () -> Unit) {
        val k = key(session.nodeId, session.id, session.approval.id)
        val draft = of(k)
        if (draft.sending) return
        draft.text = TextFieldValue("")
        draft.error = ""
        draft.sending = true
        viewModelScope.launch {
            try {
                action()
                drop(k)
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                draft.error = e.message?.ifEmpty { null } ?: e.javaClass.simpleName
                draft.sending = false
            }
        }
    }

    /** Drops the drafts of every approval not among the secret approvals that sessions wait on. */
    fun retain(sessions: List<SessionInfo>) {
        val live = sessions.filter { it.wantsSecret() }.mapTo(HashSet()) { key(it.nodeId, it.id, it.approval.id) }
        val gone = synchronized(drafts) {
            val gone = drafts.filterKeys { it !in live }
            drafts.keys.removeAll(gone.keys)
            gone.values
        }
        gone.forEach { it.clear() }
    }

    /** How many drafts are held. */
    val size: Int get() = synchronized(drafts) { drafts.size }

    override fun onCleared() {
        synchronized(drafts) {
            drafts.values.forEach { it.clear() }
            drafts.clear()
        }
    }

    companion object {
        fun key(node: String, session: String, approval: String) = "$node/$session/$approval"
    }
}

/**
 * SecureWindow keeps the activity's window secure while it is composed:
 * FLAG_SECURE, which keeps it out of screenshots, the recent apps' preview
 * and screen sharing, and the window's views out of autofill. Several at
 * once share it, until the last is gone.
 */
@Composable
internal fun SecureWindow() {
    val context = LocalContext.current
    val view = LocalView.current
    DisposableEffect(context, view) {
        val window = context.findActivity()?.window
        if (window != null) SecureWindows.hold(window, view)
        onDispose { if (window != null) SecureWindows.release(window, view) }
    }
}

/** What [SecureWindow] holds, by window: how many hold it, and the autofill importance its view had before. */
private object SecureWindows {
    private class Hold(var count: Int, val autofill: Int, val secureBefore: Boolean)

    private val holds = WeakHashMap<Window, Hold>()

    fun hold(window: Window, view: View) {
        val h = holds[window]
        if (h != null) {
            h.count++
            return
        }
        val secure = window.attributes.flags and WindowManager.LayoutParams.FLAG_SECURE != 0
        holds[window] = Hold(1, view.importantForAutofill, secure)
        window.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        view.importantForAutofill = View.IMPORTANT_FOR_AUTOFILL_NO_EXCLUDE_DESCENDANTS
    }

    fun release(window: Window, view: View) {
        val h = holds[window] ?: return
        if (--h.count > 0) return
        holds.remove(window)
        if (!h.secureBefore) window.clearFlags(WindowManager.LayoutParams.FLAG_SECURE)
        view.importantForAutofill = h.autofill
    }
}

private tailrec fun Context.findActivity(): Activity? = when (this) {
    is Activity -> this
    is ContextWrapper -> baseContext.findActivity()
    else -> null
}

/**
 * NoPersonalizedLearning asks the keyboard of the text fields in content
 * not to learn from what is typed (EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING),
 * as an incognito field does.
 */
@OptIn(ExperimentalComposeUiApi::class)
@Composable
internal fun NoPersonalizedLearning(content: @Composable () -> Unit) {
    InterceptPlatformTextInput(
        interceptor = { request, next ->
            next.startInputMethod(object : PlatformTextInputMethodRequest {
                override fun createInputConnection(outAttributes: EditorInfo): InputConnection {
                    val ic = request.createInputConnection(outAttributes)
                    outAttributes.imeOptions = noPersonalizedLearning(outAttributes.imeOptions)
                    return ic
                }
            })
        },
        content = content,
    )
}

/** imeOptions, with personalized learning turned off. */
internal fun noPersonalizedLearning(imeOptions: Int): Int = imeOptions or EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING

/**
 * sendSecret sends what draft holds with send, which seals and answers
 * with it, unless it is already on its way: the draft marked sending till
 * the node replies, its error set to why the node refused, or to tooLong
 * for a secret longer than a daemon takes, what was typed kept for another
 * try. The bytes handed to send are cleared after. Returns whether the
 * node took it, when the caller drops the draft.
 */
internal suspend fun sendSecret(draft: SecretDraft, tooLong: String, send: suspend (ByteArray) -> Unit): Boolean {
    if (draft.sending || draft.text.text.isEmpty()) return false
    val bytes = draft.text.text.toByteArray(Charsets.UTF_8)
    try {
        if (bytes.size > SecretSeal.MAX_SECRET) {
            draft.error = tooLong
            return false
        }
        draft.sending = true
        draft.error = ""
        send(bytes)
        return true
    } catch (e: CancellationException) {
        throw e
    } catch (e: Exception) {
        draft.error = e.message?.ifEmpty { null } ?: e.javaClass.simpleName
        return false
    } finally {
        bytes.fill(0)
        draft.sending = false
    }
}
