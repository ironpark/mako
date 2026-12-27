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

    /** The pairing code's link another app opened this with, for the navigation to join. */
    private val pairing = MutableStateFlow<String?>(null)

    override fun onCreate(savedInstanceState: Bundle?) {
        enableEdgeToEdge()
        super.onCreate(savedInstanceState)
        // Notifications are asked for on home, once a computer is linked, with what they are for.
        // Disconnected, it stays so until the user connects it again, from home.
        if (mako.mesh.state.value != Mesh.State.Stopped) MeshService.start(this)
        take(intent)
        setContent {
            val uiOptions by mako.uiPreferences.options.collectAsState()
            val dark = when (uiOptions.theme) {
                ThemeMode.System -> isSystemInDarkTheme()
                ThemeMode.Light -> false
                ThemeMode.Dark -> true
            }
            MakoTheme(dark = dark) { MakoNav(mako.mesh, target, pairing) }
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        take(intent)
    }

    private fun take(intent: Intent?) {
        val link = intent?.dataString
        if (intent?.action == Intent.ACTION_VIEW && link != null && Mesh.isPairing(link)) {
            pairing.value = link
            return
        }
        val id = intent?.getStringExtra(SESSION) ?: return
        target.value = SessionRef(intent.getStringExtra(NODE).orEmpty(), id)
    }

    companion object {
        private const val SESSION = "session"
        private const val NODE = "node"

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
