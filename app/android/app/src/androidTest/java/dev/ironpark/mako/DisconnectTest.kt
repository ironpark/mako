package dev.ironpark.mako

import android.app.NotificationManager
import androidx.compose.ui.test.*
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.isSelectable
import androidx.compose.ui.test.junit4.v2.createAndroidComposeRule
import androidx.core.app.NotificationCompat
import androidx.test.platform.app.InstrumentationRegistry
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Rule
import org.junit.Test

class DisconnectTest {
    @get:Rule val compose = createAndroidComposeRule<MainActivity>()
    private val context = InstrumentationRegistry.getInstrumentation().targetContext
    private val mesh get() = context.mako.mesh

    private fun await(state: Mesh.State) = compose.waitUntil(30_000) { mesh.state.value == state }
    private fun connectShows() = compose.onAllNodesWithText(context.getString(R.string.connect)).fetchSemanticsNodes().isNotEmpty()

    /** As the connection's notice does. */
    private fun disconnect() {
        compose.runOnUiThread { compose.activity.startService(MeshService.stopIntent(context)) }
    }

    @Before fun connected() {
        // An earlier run may have left the device disconnected.
        compose.runOnUiThread { MeshService.start(context) }
        await(Mesh.State.Running)
    }

    // The other tests find no node running, and none kept from running.
    @After fun stopped() {
        disconnect()
        await(Mesh.State.Stopped)
        compose.waitUntil(30_000) { mesh.self.value == null && mesh.daemon.runCatching { open().close() }.isFailure }
        context.getSharedPreferences("mesh", 0).edit().clear().commit()
    }

    @Test fun aDisconnectedDeviceStaysSoUntilItIsConnected() {
        compose.waitUntil(30_000) { mesh.self.value != null }
        val notices = context.getSystemService(NotificationManager::class.java)
        notices.notify(
            "a-session", MeshService.AGENT_NOTICE_ID,
            NotificationCompat.Builder(context, "agents").setSmallIcon(R.drawable.ic_notification).setContentTitle("asks").build(),
        )
        compose.waitUntil(5_000) { notices.activeNotifications.any { it.tag == "a-session" } }

        disconnect()
        await(Mesh.State.Stopped)
        compose.waitUntil(5_000) { connectShows() }
        compose.waitUntil(30_000) { mesh.self.value == null }
        compose.waitUntil(5_000) { notices.activeNotifications.none { it.tag == "a-session" } }

        // Turned, or opened again, the app does not connect by itself.
        compose.activityRule.scenario.recreate()
        compose.waitForIdle()
        assertTrue(connectShows())
        assertEquals(Mesh.State.Stopped, mesh.state.value)
        // Nor would its next run.
        assertEquals(Mesh.State.Stopped, Mesh(context, context.mako.scope, context.mako.foreground).state.value)

        compose.onNodeWithText(context.getString(R.string.connect)).performClick()
        await(Mesh.State.Running)
        compose.waitUntil(30_000) { mesh.self.value != null }
        assertTrue(!connectShows())
        assertTrue(Mesh(context, context.mako.scope, context.mako.foreground).state.value != Mesh.State.Stopped)
    }

    // What the computers have is not to be had: a screen of it says why, and leads back.
    @Test fun aScreenOfTheComputersSaysTheDeviceIsDisconnected() {
        compose.onNode(hasText(context.getString(R.string.computers)) and isSelectable()).performClick()
        compose.waitUntil(5_000) { compose.onAllNodesWithText(context.getString(R.string.connect_new)).fetchSemanticsNodes().isNotEmpty() }
        disconnect()
        await(Mesh.State.Stopped)
        compose.waitUntil(5_000) { connectShows() }
        compose.onNodeWithText(context.getString(R.string.connect_new)).assertDoesNotExist()
        compose.onNodeWithText(context.getString(R.string.connect)).performClick()
        compose.waitUntil(30_000) { compose.onAllNodesWithText(context.getString(R.string.connect_new)).fetchSemanticsNodes().isNotEmpty() }
    }
}
