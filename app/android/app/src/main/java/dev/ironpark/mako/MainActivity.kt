package dev.ironpark.mako

import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import dev.ironpark.mako.ui.MakoNav
import dev.ironpark.mako.ui.MakoTheme
import dev.ironpark.mako.v2.SessionInfo
import kotlinx.coroutines.flow.MutableStateFlow

class MainActivity : ComponentActivity() {
    /** The session a notification asked to open, for the navigation to take. */
    private val target = MutableStateFlow<SessionRef?>(null)

    /** The pairing code's link another app opened this with, until the user says whether to join it. */
    private val pairing = MutableStateFlow<String?>(null)

    override fun onCreate(savedInstanceState: Bundle?) {
        enableEdgeToEdge()
        super.onCreate(savedInstanceState)
        // Notifications are asked for on home, once a computer is linked, with what they are for.
        // Disconnected, it stays so until the user connects it again, from home.
        if (mako.mesh.state.value != Mesh.State.Stopped) MeshService.start(this)
        // What opened this is taken once: not again as the phone is turned.
        if (savedInstanceState == null) take(intent)
        else pairing.value = savedInstanceState.getString(PAIRING)
        setContent {
            val uiOptions by mako.uiPreferences.options.collectAsState()
            val dark = when (uiOptions.theme) {
                ThemeMode.System -> isSystemInDarkTheme()
                ThemeMode.Light -> false
                ThemeMode.Dark -> true
            }
            MakoTheme(dark = dark) { MakoNav(mako.mesh, target, pairing, onPair = mako::pair) }
        }
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putString(PAIRING, pairing.value)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        take(intent)
    }

    private fun take(intent: Intent) {
        // Opened from the recent apps, the task comes with what first opened it, taken then.
        if (intent.flags and Intent.FLAG_ACTIVITY_LAUNCHED_FROM_HISTORY != 0) return
        val link = intent.dataString
        if (intent.action == Intent.ACTION_VIEW && link != null && Mesh.isPairing(link)) {
            pairing.value = link
            return
        }
        val id = intent.getStringExtra(SESSION) ?: return
        target.value = SessionRef(intent.getStringExtra(NODE).orEmpty(), id)
    }

    companion object {
        private const val SESSION = "session"
        private const val NODE = "node"
        private const val PAIRING = "pairing"

        fun open(context: Context): PendingIntent = PendingIntent.getActivity(
            context, 0, Intent(context, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE,
        )

        fun openSession(context: Context, s: SessionInfo): PendingIntent = PendingIntent.getActivity(
            context, s.id.hashCode(),
            Intent(context, MainActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP)
                .putExtra(SESSION, s.id)
                .putExtra(NODE, s.nodeId),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
    }
}

/** SessionRef names a session, on its node. */
data class SessionRef(val node: String, val id: String)
