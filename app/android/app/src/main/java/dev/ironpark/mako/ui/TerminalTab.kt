package dev.ironpark.mako.ui

import android.content.Context
import android.view.KeyEvent
import androidx.compose.foundation.background
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.defaultMinSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.ContentPaste
import androidx.compose.material.icons.outlined.Keyboard
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.platform.LocalClipboard
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.content.edit
import dev.ironpark.mako.R
import dev.ironpark.mako.term.KeyboardView
import dev.ironpark.mako.term.TermSession
import dev.ironpark.mako.term.TerminalPane
import dev.ironpark.mako.term.cell
import dev.ironpark.mako.term.terminalTypeface
import dev.ironpark.mako.workspace.view
import kotlinx.coroutines.launch

/** The ground a terminal stands on, and what stands around it: its header, its keys. */
val TerminalGround = Color(0xFF000000)

/**
 * TerminalText is the size a terminal's text is read at on this device:
 * sp, or 0 to fit the session's columns to the width; kept across
 * sessions. shown is the size drawn now.
 */
class TerminalText(initial: Int, private val keep: (Int) -> Unit) {
    var sp by mutableIntStateOf(initial)
        private set
    var shown by mutableIntStateOf(if (initial > 0) initial else 0)

    /** A size by sizes larger, or smaller, than the one drawn. */
    fun step(by: Int) {
        val from = if (sp > 0) sp else shown.coerceAtLeast(MIN)
        sp = (from + by).coerceIn(MIN, MAX)
        keep(sp)
    }

    /** Back to fitting the columns to the width. */
    fun fit() {
        if (sp == 0) return
        sp = 0
        keep(0)
    }

    val smallest: Boolean get() = (if (sp > 0) sp else shown) <= MIN
    val largest: Boolean get() = (if (sp > 0) sp else shown) >= MAX

    companion object {
        const val MIN = 6
        const val MAX = 22
    }
}

/** The size of terminals' text on this device, as it was left. */
@Composable
fun rememberTerminalText(): TerminalText {
    val context = LocalContext.current
    return remember(context) {
        val prefs = context.getSharedPreferences("terminal", android.content.Context.MODE_PRIVATE)
        TerminalText(prefs.getInt("textSp", 0)) { v -> prefs.edit().putInt("textSp", v).apply() }
    }
}

/**
 * TerminalTab is the session's terminal, with the keys a phone lacks
 * beneath it, and the keyboard typing into it as it types; dark, as a
 * terminal is, whatever the theme. Its text is the size of [text]. Each
 * time [fits] goes up, the session is resized to the pane, at that size,
 * or one that reads on a phone.
 */
@Composable
fun TerminalTab(term: TermSession, fits: Int, modifier: Modifier = Modifier, text: TerminalText = rememberTerminalText()) {
    MakoTheme(dark = true) { TerminalTabContent(term, fits, modifier, text) }
}

@Composable
private fun TerminalTabContent(term: TermSession, fits: Int, modifier: Modifier, text: TerminalText) {
    val status by term.status.collectAsState()
    var keyboard by remember { mutableStateOf<KeyboardView?>(null) }
    val density = LocalDensity.current
    val context = LocalContext.current
    val font = remember(context) { terminalTypeface(context) }

    Column(modifier) {
        BoxWithConstraints(Modifier.weight(1f).fillMaxWidth().background(TerminalGround)) {
            val w = constraints.maxWidth
            val h = constraints.maxHeight
            LaunchedEffect(fits) {
                if (fits == 0) return@LaunchedEffect
                val c = cell(with(density) { (if (text.sp > 0) text.sp else 12).sp.toPx() }, font)
                term.resize((w / c.width).toInt().coerceAtLeast(20), (h / c.height).coerceAtLeast(5))
            }
            TerminalPane(
                term, Modifier.matchParentSize(), textSp = text.sp,
                onShown = { text.shown = it }, onReset = { text.fit() }, onTap = { keyboard?.showKeyboard() },
            )
            when (val s = status) {
                TermSession.Status.Connecting -> CircularProgressIndicator(Modifier.align(Alignment.Center).size(32.dp))
                is TermSession.Status.Failed -> Banner(stringResource(R.string.attach_failed, s.message))
                is TermSession.Status.Exited -> Banner(stringResource(R.string.exited_code, s.code))
                TermSession.Status.Live -> {}
            }
        }
        Surface(color = TerminalGround, contentColor = Color(0xFFE4E4E7)) {
            Column {
                HorizontalDivider(color = Color.White.copy(alpha = 0.08f))
                Row(Modifier.fillMaxWidth().navigationBarsPadding().padding(start = 10.dp), verticalAlignment = Alignment.CenterVertically) {
                    Surface(
                        onClick = { keyboard?.showKeyboard() }, shape = RoundedCornerShape(12.dp),
                        color = MaterialTheme.colorScheme.surfaceContainerHigh,
                        modifier = Modifier.size(48.dp, 44.dp),
                    ) {
                        Box(contentAlignment = Alignment.Center) { Icon(Icons.Outlined.Keyboard, stringResource(R.string.keyboard), Modifier.size(20.dp)) }
                    }
                    KeyBar(term, Modifier.weight(1f))
                }
            }
        }
        KeyboardSink(term) { keyboard = it }
    }
}

@Composable
private fun Banner(text: String) {
    Box(Modifier.fillMaxWidth().background(MaterialTheme.colorScheme.errorContainer).padding(8.dp)) {
        Text(text, color = MaterialTheme.colorScheme.onErrorContainer, style = MaterialTheme.typography.bodySmall)
    }
}

/** KeyboardSink is the unseen view the keyboard types into. */
@Composable
private fun KeyboardSink(term: TermSession, view: (KeyboardView) -> Unit) {
    AndroidView(
        factory = { KeyboardView(it).also(view) },
        update = { it.term = term },
        modifier = Modifier.size(1.dp),
    )
}

/**
 * KeyBar is the keys a phone's keyboard lacks, for the terminal: Ctrl,
 * held for the next key typed, Esc, Tab, the arrows and the keys that
 * move by pages, the characters shells want that keyboards bury, and
 * pasting the clipboard.
 */
@Composable
private fun KeyBar(term: TermSession, modifier: Modifier = Modifier) {
    val ctrl by term.ctrl.collectAsState()
    val clipboard = LocalClipboard.current
    val scope = rememberCoroutineScope()
    val haptic = LocalHapticFeedback.current
    val keys = listOf(
        "↵" to KeyEvent.KEYCODE_ENTER, "↑" to KeyEvent.KEYCODE_DPAD_UP,
        "↓" to KeyEvent.KEYCODE_DPAD_DOWN, stringResource(R.string.space_key) to KeyEvent.KEYCODE_SPACE,
        "Esc" to KeyEvent.KEYCODE_ESCAPE, "Tab" to KeyEvent.KEYCODE_TAB,
        "←" to KeyEvent.KEYCODE_DPAD_LEFT, "→" to KeyEvent.KEYCODE_DPAD_RIGHT,
        "Home" to KeyEvent.KEYCODE_MOVE_HOME, "End" to KeyEvent.KEYCODE_MOVE_END,
        "PgUp" to KeyEvent.KEYCODE_PAGE_UP, "PgDn" to KeyEvent.KEYCODE_PAGE_DOWN,
    )
    Row(
        modifier.horizontalScroll(rememberScrollState()).padding(start = 6.dp, end = 10.dp, top = 9.dp, bottom = 8.dp),
        horizontalArrangement = Arrangement.spacedBy(6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Key("Ctrl", selected = ctrl) { term.toggleCtrl() }
        for ((label, code) in keys) {
            Key(label) {
                haptic.performHapticFeedback(HapticFeedbackType.TextHandleMove)
                if (code == KeyEvent.KEYCODE_SPACE) term.type(" ") else term.key(code)
            }
        }
        Key("^C") { term.send("\u0003") }
        for (c in listOf("|", "~", "/", "-")) Key(c) { term.type(c) }
        IconButton(onClick = {
            scope.launch {
                val text = clipboard.getClipEntry()?.clipData?.takeIf { it.itemCount > 0 }?.getItemAt(0)?.text
                if (!text.isNullOrEmpty()) term.paste(text.toString())
            }
        }) { Icon(Icons.Outlined.ContentPaste, stringResource(R.string.paste)) }
    }
}

@Composable
private fun Key(label: String, selected: Boolean = false, onClick: () -> Unit) {
    Surface(
        onClick = onClick,
        shape = RoundedCornerShape(12.dp),
        color = if (selected) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.surfaceContainerHigh,
        contentColor = if (selected) MaterialTheme.colorScheme.onPrimary else MaterialTheme.colorScheme.onSurface,
            ) {
        Box(Modifier.defaultMinSize(minWidth = 48.dp, minHeight = 44.dp).padding(horizontal = 10.dp), contentAlignment = Alignment.Center) {
            Text(label, fontFamily = MonoFamily, style = MaterialTheme.typography.labelLarge, textAlign = TextAlign.Center)
        }
    }
}
