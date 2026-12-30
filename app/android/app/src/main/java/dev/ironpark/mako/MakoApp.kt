package dev.ironpark.mako

import android.app.Application
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.ProcessLifecycleOwner
import dev.ironpark.mako.ui.FileEdits
import dev.ironpark.mako.ui.joinSaying
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import java.io.File

/** MakoApp holds the mesh, for the window and the service alike. */
class MakoApp : Application() {
    internal val notificationPreferences by lazy { NotificationPreferences(this) }
    internal val uiPreferences by lazy { UiPreferences(this) }
    val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    internal val fileEdits by lazy { FileEdits(File(filesDir, "edits"), scope) }
    lateinit var mesh: Mesh
        private set

    private val _foreground = MutableStateFlow(false)
    /** Whether the app is on screen, when what it would notify of shows. */
    val foreground: StateFlow<Boolean> = _foreground.asStateFlow()

    /**
     * Joins the computer of a pairing code's link, which the user agreed
     * to, and says how it went. It connects this device first if need be,
     * and goes on when the window that asked goes: a link joins once.
     */
    fun pair(link: String) {
        if (mesh.state.value == Mesh.State.Stopped) MeshService.start(this)
        scope.launch(Dispatchers.Main) { joinSaying(this@MakoApp, mesh, link) }
    }

    override fun onCreate() {
        super.onCreate()
        mesh = Mesh(this, scope, foreground)
        ProcessLifecycleOwner.get().lifecycle.addObserver(object : DefaultLifecycleObserver {
            override fun onStart(owner: LifecycleOwner) {
                _foreground.value = true
            }

            override fun onStop(owner: LifecycleOwner) {
                _foreground.value = false
                // Nothing takes them back from outside the app, and the process may not outlive the wait.
                mesh.answers.flush()
            }
        })
    }
}

val android.content.Context.mako: MakoApp get() = applicationContext as MakoApp
