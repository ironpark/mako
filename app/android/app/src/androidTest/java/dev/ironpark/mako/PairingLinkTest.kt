package dev.ironpark.mako

import android.content.Intent
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createEmptyComposeRule
import androidx.core.net.toUri
import androidx.test.core.app.ActivityScenario
import androidx.test.platform.app.InstrumentationRegistry
import org.junit.After
import org.junit.Assert.*
import org.junit.Before
import org.junit.Rule
import org.junit.Test

class PairingLinkTest {
    @get:Rule val compose = createEmptyComposeRule()
    private val context = InstrumentationRegistry.getInstrumentation().targetContext
    private val id = "a".repeat(52) + ".b32.i2p"
    private val link = "mako://pair?id=$id&n=Studio&t=token"
    private lateinit var scenario: ActivityScenario<MainActivity>

    private fun view(link: String) = Intent(Intent.ACTION_VIEW, link.toUri(), context, MainActivity::class.java)
    private fun shows(text: Int) = compose.onAllNodesWithText(context.getString(text)).fetchSemanticsNodes().isNotEmpty()
    private fun awaitAsked() = compose.waitUntil(10_000) { shows(R.string.pair_title) }

    // No node runs, for none to be asked: the device is disconnected.
    @Before fun disconnected() {
        context.mako.mesh.stop()
    }

    @After fun clear() {
        if (::scenario.isInitialized) scenario.close()
        context.stopService(Intent(context, MeshService::class.java))
        context.mako.mesh.stop()
        context.getSharedPreferences("mesh", 0).edit().clear().commit()
    }

    @Test fun aLinkIsAskedOnceAndJoinsNothingByItself() {
        scenario = ActivityScenario.launch(view(link))
        awaitAsked()
        compose.onNodeWithText("Studio").assertIsDisplayed()
        compose.onNodeWithText(id).assertIsDisplayed()
        assertFalse(shows(R.string.connect_new))

        // Turned before it is answered, it still waits.
        scenario.recreate()
        awaitAsked()

        compose.onNodeWithText(context.getString(R.string.cancel)).performClick()
        compose.waitForIdle()
        assertFalse(shows(R.string.pair_title))
        scenario.recreate()
        compose.waitForIdle()
        assertFalse(shows(R.string.pair_title))
        assertFalse(shows(R.string.connect_new))
        assertEquals(Mesh.State.Stopped, context.mako.mesh.state.value)
    }

    @Test fun anAppOpenedFromTheRecentOnesDoesNotTakeItsLinkAgain() {
        scenario = ActivityScenario.launch(view(link).addFlags(Intent.FLAG_ACTIVITY_LAUNCHED_FROM_HISTORY))
        compose.waitUntil(10_000) { shows(R.string.disconnected) }
        assertFalse(shows(R.string.pair_title))
    }

    // The node's own check of a link refuses one that names no computer, before it is asked.
    @Test fun aLinkToNothingIsNotAsked() {
        scenario = ActivityScenario.launch(view("mako://pair?id=bad&t=x"))
        compose.waitUntil(10_000) { shows(R.string.disconnected) }
        assertFalse(shows(R.string.pair_title))
    }

    // Agreed to, a link connects a disconnected device, and is joined once its node runs.
    @Test fun aLinkAgreedToWaitsForTheNode() {
        scenario = ActivityScenario.launch(view(link))
        awaitAsked()
        compose.onNode(hasText(context.getString(R.string.connect)) and hasAnyAncestor(isDialog())).performClick()
        compose.waitUntil(30_000) { context.mako.mesh.state.value == Mesh.State.Running }
        compose.waitUntil(10_000) { shows(R.string.connect_new) }
        scenario.recreate()
        compose.waitUntil(10_000) { shows(R.string.connect_new) }
        assertFalse(shows(R.string.pair_title))
    }
}
