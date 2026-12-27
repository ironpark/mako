package dev.ironpark.mako.ui

import androidx.activity.ComponentActivity
import androidx.compose.ui.test.junit4.v2.createAndroidComposeRule
import androidx.lifecycle.Lifecycle
import com.google.protobuf.Timestamp
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.v2.Envelope
import dev.ironpark.mako.v2.Exited
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SessionProcesses
import dev.ironpark.mako.v2.Snapshot
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Rule
import org.junit.Test

class SessionScreenTest {
    @get:Rule val compose = createAndroidComposeRule<ComponentActivity>()
    private lateinit var daemon: FakeDaemon

    @After fun hangUp() = daemon.close()

    private fun session(state: String, run: Long = 1) = SessionInfo.newBuilder()
        .setId("s").setNodeId("n").setAgent("claude").setProject("/work").setState(state).setCols(80).setRows(24)
        .setCaps(CAP_CHAT).setStartedAt(Timestamp.newBuilder().setSeconds(run)).build()

    private fun show(terminal: Boolean = false) = compose.setContent {
        MakoTheme { SessionScreen(daemon.mesh, "n", "s", onBack = {}, home = {}, onFiles = {}, terminalFirst = terminal) }
    }

    private fun attaches() = daemon.asked.count { it.hasAttach() }

    private val screen: Envelope = envelope { snapshot = Snapshot.newBuilder().setCols(80).setRows(24).build() }
    private val exited: Envelope = envelope { exited = Exited.newBuilder().setSessionId("s").build() }

    @Test fun aSessionResumedInItsTerminalIsAttachedAgain() {
        daemon = FakeDaemon { e, send ->
            if (e.hasAttach()) {
                send(screen)
                if (attaches() == 1) send(exited)
            }
        }
        daemon.refresh(session("running"))
        show(terminal = true)
        compose.waitUntil(10_000) { attaches() == 1 && daemon.attached.get() == 0 }
        daemon.refresh(session("exited"))
        compose.waitForIdle()
        daemon.refresh(session("running", run = 2))
        compose.waitUntil(10_000) { daemon.attached.get() == 1 }
        assertEquals(2, attaches())
    }

    @Test fun theTerminalIsLetGoWhileTheAppIsNotOnScreen() {
        daemon = FakeDaemon { e, send -> if (e.hasAttach()) send(screen) }
        daemon.refresh(session("running"))
        show(terminal = true)
        compose.waitUntil(10_000) { daemon.attached.get() == 1 }
        compose.activityRule.scenario.moveToState(Lifecycle.State.CREATED)
        compose.waitUntil(10_000) { daemon.attached.get() == 0 }
        compose.activityRule.scenario.moveToState(Lifecycle.State.RESUMED)
        compose.waitUntil(10_000) { daemon.attached.get() == 1 }
        assertEquals(2, attaches())
    }

    @Test fun aSessionsProcessesAreAskedForOnlyOnScreen() {
        daemon = FakeDaemon(revision = 90L) { e, send ->
            if (e.hasListSessionProcesses()) send(envelope { sessionProcesses = SessionProcesses.newBuilder().setSupported(true).build() })
        }
        fun asks() = daemon.asked.count { it.hasListSessionProcesses() }
        fun awaitAsks(n: Int) = compose.waitUntil(10_000) {
            compose.mainClock.advanceTimeBy(1_000)
            asks() >= n
        }
        val session = session("running")
        daemon.refresh(session)
        compose.setContent { MakoTheme { SessionProcessesDialog(daemon.mesh, session, onDismiss = {}) } }
        awaitAsks(2)
        compose.activityRule.scenario.moveToState(Lifecycle.State.CREATED)
        val before = asks()
        repeat(10) { compose.mainClock.advanceTimeBy(3_000) }
        assertEquals(before, asks())
        compose.activityRule.scenario.moveToState(Lifecycle.State.RESUMED)
        awaitAsks(before + 1)
    }
}
