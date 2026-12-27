package dev.ironpark.mako.term

import android.util.Log
import com.termux.terminal.KeyHandler
import com.termux.terminal.TerminalEmulator
import com.termux.terminal.TerminalOutput
import com.termux.terminal.TerminalSession
import com.termux.terminal.TerminalSessionClient
import com.google.protobuf.ByteString
import dev.ironpark.mako.net.Daemon
import dev.ironpark.mako.net.Stream
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.v2.Attach
import dev.ironpark.mako.v2.Input
import dev.ironpark.mako.v2.Resize
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import java.io.ByteArrayOutputStream
import java.io.IOException

/**
 * TermSession is a session attached: a stream to it through the node, and
 * the terminal its output draws, which the screen shows. What the terminal
 * sends back, and what is typed, goes to the session as input. A stream
 * that breaks is attached again, with the screen replayed.
 *
 * The emulator is not safe across threads: everything that touches it
 * holds [lock], the drawing too.
 */
class TermSession(
    private val daemon: Daemon,
    val sessionId: String,
    val nodeId: String,
    private val scope: CoroutineScope,
    /** Puts on the phone's clipboard what the session's program copied, with OSC 52 or its node's clipboard tools. */
    private val onCopy: (String) -> Unit = {},
    /** Sleeps up to delayMs between reconnect attempts, waking early if the peer reconnects. */
    private val awaitReconnect: suspend (Long) -> Unit = { delay(it) },
) : TerminalOutput() {
    sealed interface Status {
        data object Connecting : Status
        data object Live : Status
        data class Exited(val code: Long) : Status
        data class Failed(val message: String) : Status
    }

    val lock = Any()

    private val _frame = MutableStateFlow(0L)
    /** Changes whenever the screen does, for the view to draw again. */
    val frame: StateFlow<Long> = _frame.asStateFlow()

    private val _status = MutableStateFlow<Status>(Status.Connecting)
    val status: StateFlow<Status> = _status.asStateFlow()

    private val _size = MutableStateFlow(TermSize(80, 24))
    /** The terminal's size, which the session's screen and another window's resize set. */
    val size: StateFlow<TermSize> = _size.asStateFlow()

    /** The terminal, made after the flows its callbacks touch, and again at the session's size by each snapshot. */
    var emulator: TerminalEmulator = TerminalEmulator(this, _size.value.cols, _size.value.rows, 0, 0, TRANSCRIPT, Client)
        private set

    private val outbox = Channel<ByteArray>(Channel.UNLIMITED)
    private val streamLock = Any()
    @Volatile private var stream: Stream? = null
    @Volatile private var stopped = false
    private var job: Job? = null

    fun start() {
        synchronized(streamLock) {
            if (job != null) return
            stopped = false
        }
        _status.value = Status.Connecting
        job = scope.launch(Dispatchers.IO) {
            launch { pump() }
            var backoffMs = 500L
            while (isActive && !stopped) {
                try {
                    attach(onConnected = { backoffMs = 500L })
                    return@launch // exited
                } catch (e: IOException) {
                    if (!isActive || stopped) return@launch
                    Log.d("mako", "attach $sessionId: ${e.message}")
                    _status.value = Status.Failed(e.message ?: e.toString())
                }
                awaitReconnect(backoffMs)
                backoffMs = (backoffMs * 2L).coerceAtMost(10_000L)
                if (isActive && !stopped) {
                    _status.value = Status.Connecting
                }
            }
        }
    }

    fun stop() {
        val toClose: Stream?
        synchronized(streamLock) {
            stopped = true
            job?.cancel()
            job = null
            toClose = stream
            stream = null
        }
        toClose?.close()
    }

    /** Attaches, and reads the session's output until it ends. */
    private fun attach(onConnected: () -> Unit = {}) {
        val s = daemon.open()
        synchronized(streamLock) {
            if (stopped) {
                s.close()
                return
            }
            stream = s
        }
        try {
            s.send(envelope {
                attach = Attach.newBuilder().setSessionId(sessionId).setNodeId(nodeId).setReplay(true).build()
            })
            while (!stopped) {
                val env = s.recv()
                when {
                    env.hasSnapshot() -> {
                        onConnected()
                        val snap = env.snapshot
                        val size = TermSize(snap.cols.coerceAtLeast(1), snap.rows.coerceAtLeast(1))
                        synchronized(lock) {
                            emulator = TerminalEmulator(this, size.cols, size.rows, 0, 0, TRANSCRIPT, Client)
                            _size.value = size
                        }
                        _status.value = Status.Live
                        changed()
                    }
                    env.hasOutput() -> {
                        onConnected()
                        val data = env.output.data.toByteArray()
                        synchronized(lock) { emulator.append(data, data.size) }
                        _status.value = Status.Live
                        changed()
                    }
                    env.hasExited() -> {
                        _status.value = Status.Exited(env.exited.exitCode)
                        return
                    }
                }
            }
        } finally {
            s.close()
            synchronized(streamLock) {
                if (stream === s) stream = null
            }
        }
    }

    /** Sends what is queued for the session, a batch to a frame. */
    private suspend fun pump() {
        val batch = ByteArrayOutputStream()
        for (first in outbox) {
            batch.reset()
            batch.write(first)
            while (true) batch.write(outbox.tryReceive().getOrNull() ?: break)
            val s = stream ?: continue // not attached: what was typed is lost, as on a terminal
            try {
                s.send(envelope {
                    input = Input.newBuilder().setSessionId(sessionId).setData(ByteString.copyFrom(batch.toByteArray())).build()
                })
            } catch (e: IOException) {
                s.close() // the reader attaches again
            }
        }
    }

    private fun changed() {
        _frame.value = _frame.value + 1
    }

    private val _ctrl = MutableStateFlow(false)
    /** Whether Ctrl is held for the next key typed, as the key bar's Ctrl holds it. */
    val ctrl: StateFlow<Boolean> = _ctrl.asStateFlow()

    fun toggleCtrl() {
        _ctrl.value = !_ctrl.value
    }

    /**
     * Sends what the keyboard typed: with Ctrl held, its first character
     * as its control character, which lets Ctrl go.
     */
    fun type(text: String) {
        if (text.isEmpty()) return
        if (_ctrl.value) {
            _ctrl.value = false
            val control = controlChar(text[0])
            if (control != null) {
                send(control + text.substring(1))
                return
            }
        }
        send(text)
    }

    /**
     * Sends what key means to the terminal, with mods of KeyHandler's
     * KEYMOD bits, in the modes the program set; false for a key that
     * types nothing a terminal knows.
     */
    fun key(keyCode: Int, mods: Int = 0): Boolean {
        val code = synchronized(lock) {
            KeyHandler.getCode(keyCode, mods, emulator.isCursorKeysApplicationMode, emulator.isKeypadApplicationMode)
        } ?: return false
        send(code)
        return true
    }

    /** Sends bytes to the session, as typed. */
    fun send(bytes: ByteArray) {
        outbox.trySend(bytes)
    }

    fun send(text: String) = send(text.toByteArray())

    /**
     * Pastes text, as the session's program asked for pastes, and presses Enter.
     * Throws when not currently attached so callers preserve the user's draft
     * instead of silently dropping it during a reconnect.
     */
    fun submit(text: String) {
        if (stream == null) throw dev.ironpark.mako.net.MakoException("Terminal is reconnecting")
        paste(text)
        send("\r")
    }

    /** Pastes text as the program asked for pastes. */
    fun paste(text: String) {
        synchronized(lock) { emulator.paste(text) }
    }

    /**
     * Follows the session's size, as another window changes it: the
     * screen's output is laid out for it.
     */
    fun follow(cols: Int, rows: Int) {
        if (cols <= 0 || rows <= 0) return
        synchronized(lock) {
            if (emulator.mColumns == cols && emulator.mRows == rows) return
            emulator.resize(cols, rows, 0, 0)
            _size.value = TermSize(cols, rows)
        }
        changed()
    }

    /** Resizes the session itself, for every window showing it. */
    fun resize(cols: Int, rows: Int) {
        val s = stream ?: return
        scope.launch(Dispatchers.IO) {
            try {
                s.send(envelope {
                    resize = Resize.newBuilder().setSessionId(sessionId).setCols(cols).setRows(rows).build()
                })
            } catch (_: IOException) {
                s.close() // trigger reconnect on broken pipe
            }
        }
        follow(cols, rows)
    }

    // What the emulator sends back goes to the session, as a terminal's does.
    override fun write(data: ByteArray, offset: Int, count: Int) = send(data.copyOfRange(offset, offset + count))

    override fun titleChanged(oldTitle: String?, newTitle: String?) {}
    override fun onCopyTextToClipboard(text: String?) {
        if (text.isNullOrEmpty()) return
        scope.launch(Dispatchers.Main) { onCopy(text) }
    }
    override fun onPasteTextFromClipboard() {}
    override fun onBell() {}
    override fun onColorsChanged() = changed()

    /** The emulator's client, for its logs and cursor alone. */
    private object Client : TerminalSessionClient {
        override fun onTextChanged(changedSession: TerminalSession) {}
        override fun onTitleChanged(changedSession: TerminalSession) {}
        override fun onSessionFinished(finishedSession: TerminalSession) {}
        override fun onCopyTextToClipboard(session: TerminalSession, text: String?) {}
        override fun onPasteTextFromClipboard(session: TerminalSession?) {}
        override fun onBell(session: TerminalSession) {}
        override fun onColorsChanged(session: TerminalSession) {}
        override fun onTerminalCursorStateChange(state: Boolean) {}
        override fun getTerminalCursorStyle(): Int = TerminalEmulator.TERMINAL_CURSOR_STYLE_BLOCK
        override fun logError(tag: String?, message: String?) {}
        override fun logWarn(tag: String?, message: String?) {}
        override fun logInfo(tag: String?, message: String?) {}
        override fun logDebug(tag: String?, message: String?) {}
        override fun logVerbose(tag: String?, message: String?) {}
        override fun logStackTraceWithMessage(tag: String?, message: String?, e: Exception?) {}
        override fun logStackTrace(tag: String?, e: Exception?) {}
    }

    companion object {
        /** Lines of scrollback kept. */
        const val TRANSCRIPT = 2000
    }
}

/** The control character Ctrl makes of c, as a terminal's keyboard does; null for none. */
fun controlChar(c: Char): Char? = when (val l = c.lowercaseChar()) {
    in 'a'..'z' -> Char(l - 'a' + 1)
    ' ', '@', '2' -> '\u0000'
    '[', '3' -> '\u001b'
    '\\', '4' -> '\u001c'
    ']', '5' -> '\u001d'
    '^', '6' -> '\u001e'
    '_', '-', '7' -> '\u001f'
    '?', '8' -> '\u007f'
    else -> null
}

/** A terminal's size, in cells. */
data class TermSize(val cols: Int, val rows: Int)
