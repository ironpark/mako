package dev.ironpark.mako

import dev.ironpark.mako.v2.QuestionAnswer
import dev.ironpark.mako.v2.SessionInfo
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharedFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asSharedFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

/** An approval's answer as given on this phone: allowed, with the option picked if one was, or denied with why. */
data class HeldAnswer(
    val node: String, val session: String, val approval: String,
    val allow: Boolean, val option: String = "", val message: String = "",
    /** The answers to its questions, one each, where it asks any. */
    val picked: List<QuestionAnswer> = emptyList(),
    /** What was answered, for the word that says it was. */
    val what: String = "",
    /** Whether it has gone out, from when it cannot be taken back. */
    val sending: Boolean = false,
) {
    internal fun answers(node: String, session: String, approval: String): Boolean =
        this.node == node && this.session == session && this.approval == approval
}

/**
 * AnswerQueue holds an answer for a moment before it goes to the computer, so
 * that a tap on the wrong row can be taken back. Until it is told to the
 * computer nothing has run, which is what makes taking it back true. It is
 * the app's rather than a screen's: leaving the screen does not drop it, and
 * leaving the app sends what is held at once ([flush]).
 */
class AnswerQueue internal constructor(
    private val scope: CoroutineScope,
    private val hold: suspend () -> Unit = { delay(HOLD_MS) },
    private val send: suspend (HeldAnswer) -> Unit,
) {
    private val _held = MutableStateFlow<List<HeldAnswer>>(emptyList())

    /** The answers given and not yet taken by their computers, the latest last. */
    val held: StateFlow<List<HeldAnswer>> = _held.asStateFlow()

    private val _failed = MutableSharedFlow<Pair<HeldAnswer, Exception>>(extraBufferCapacity = 16)

    /** The answers a computer did not take, and why: what they answered asks again. */
    val failed: SharedFlow<Pair<HeldAnswer, Exception>> = _failed.asSharedFlow()

    private val waits = HashMap<HeldAnswer, Job>()

    /** Holds a, then sends it; an approval answered already keeps its first answer. */
    fun give(a: HeldAnswer) {
        val answer = a.copy(sending = false)
        synchronized(waits) {
            if (_held.value.any { it.answers(a.node, a.session, a.approval) }) return
            _held.value += answer
            waits[answer] = scope.launch {
                hold()
                if (synchronized(waits) { take(answer) != null }) deliver(answer)
            }
        }
    }

    /** Takes back an answer still held, and says whether it was: one on its way is not. */
    fun undo(a: HeldAnswer): Boolean = synchronized(waits) {
        val wait = waits.remove(a.copy(sending = false)) ?: return false
        wait.cancel()
        _held.value = _held.value.filterNot { it.answers(a.node, a.session, a.approval) }
        true
    }

    /** Sends what is held without waiting on. */
    fun flush() {
        val now = synchronized(waits) { waits.keys.toList().onEach { take(it)?.cancel() } }
        for (a in now) scope.launch { deliver(a) }
    }

    /** Takes a off the waiting to be sent, with waits held: whoever does sends it, once. Its wait, or null if it was taken already. */
    private fun take(a: HeldAnswer): Job? {
        val wait = waits.remove(a) ?: return null
        _held.value = _held.value.map { if (it == a) it.copy(sending = true) else it }
        return wait
    }

    private suspend fun deliver(a: HeldAnswer) {
        try {
            send(a)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            _failed.tryEmit(a to e)
        } finally {
            synchronized(waits) { _held.value = _held.value.filterNot { it.answers(a.node, a.session, a.approval) } }
        }
    }

    companion object {
        /** How long an answer is held for. */
        const val HOLD_MS = 4_000L
    }
}

/** The answer given to what s asks now, if one is held. */
internal fun List<HeldAnswer>.of(s: SessionInfo): HeldAnswer? =
    if (!s.hasApproval()) null else firstOrNull { it.answers(s.nodeId, s.id, s.approval.id) }
