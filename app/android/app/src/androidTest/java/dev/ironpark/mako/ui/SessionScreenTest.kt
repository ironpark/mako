package dev.ironpark.mako.ui

import androidx.activity.ComponentActivity
import androidx.compose.ui.test.SemanticsNodeInteraction
import androidx.compose.ui.test.assertIsNotDisplayed
import androidx.compose.ui.test.hasSetTextAction
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.isDisplayed
import androidx.compose.ui.test.junit4.StateRestorationTester
import androidx.compose.ui.test.junit4.v2.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithContentDescription
import androidx.compose.ui.test.onRoot
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performTextReplacement
import androidx.compose.ui.test.performTouchInput
import androidx.compose.ui.test.swipeLeft
import androidx.lifecycle.Lifecycle
import com.google.protobuf.Timestamp
import dev.ironpark.mako.R
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.ChatLive
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.Envelope
import dev.ironpark.mako.v2.Exited
import dev.ironpark.mako.v2.HostChatPatch
import dev.ironpark.mako.v2.HostEvent
import dev.ironpark.mako.v2.HostState
import dev.ironpark.mako.v2.HostSubscribed
import dev.ironpark.mako.v2.LiveBlock
import dev.ironpark.mako.v2.SessionActionResult
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.SessionProcesses
import dev.ironpark.mako.v2.Snapshot
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Rule
import org.junit.Test

class SessionScreenTest {
    @get:Rule val compose = createAndroidComposeRule<ComponentActivity>()
    private val restoration = StateRestorationTester(compose)
    private lateinit var daemon: FakeDaemon

    @After fun hangUp() = daemon.close()

    private fun session(state: String, run: Long = 1) = SessionInfo.newBuilder()
        .setId("s").setNodeId("n").setAgent("claude").setProject("/work").setState(state).setCols(80).setRows(24)
        .setCaps(CAP_CHAT).setStartedAt(Timestamp.newBuilder().setSeconds(run)).build()

    private fun show(terminal: Boolean = false) = restoration.setContent {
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

    /** A node whose session "s" wakes when it is attached to, as the daemon's does. */
    private fun sleepy(revision: Long = 40L) = FakeDaemon(revision) { e, send ->
        when {
            e.hasAttach() -> {
                daemon.sessions = listOf(session("running", run = 2))
                send(screen)
            }
            e.hasSend() -> send(Envelope.getDefaultInstance())
            e.hasSessionAction() -> send(envelope { sessionActionResult = SessionActionResult.getDefaultInstance() })
        }
    }

    private fun woken() = daemon.refresh(*daemon.sessions.toTypedArray())

    /** The button that wakes the session on the page on screen; the pager keeps the other page beside it. */
    private fun wake(): SemanticsNodeInteraction? {
        val all = compose.onAllNodesWithText(compose.activity.getString(R.string.session_wake))
        return all.fetchSemanticsNodes().indices.map { all[it] }.firstOrNull { it.isDisplayed() }
    }

    /** Shows the session's conversation, and puts it to sleep. */
    private fun sleep() {
        daemon.refresh(session("running"))
        show()
        compose.waitForIdle()
        daemon.refresh(session("stopped"))
        compose.waitForIdle()
        assertNotNull(wake())
    }

    @Test fun aSessionOpenedAsleepIsWoken() {
        daemon = sleepy()
        daemon.refresh(session("stopped"))
        show()
        compose.waitUntil(10_000) { attaches() == 1 }
    }

    @Test fun aSessionPutToSleepOnScreenSleepsUntilItIsWoken() {
        daemon = sleepy()
        sleep()
        // Neither its terminal, nor the screen made anew, nor coming back to the app wakes it.
        compose.onRoot().performTouchInput { swipeLeft() }
        compose.onNode(hasSetTextAction()).assertIsNotDisplayed()
        restoration.emulateSavedInstanceStateRestore()
        compose.activityRule.scenario.moveToState(Lifecycle.State.CREATED)
        compose.activityRule.scenario.moveToState(Lifecycle.State.RESUMED)
        compose.waitForIdle()
        assertEquals(0, attaches())
        wake()!!.performClick()
        compose.waitUntil(10_000) { attaches() == 1 }
        woken()
        compose.waitForIdle()
        assertNull(wake())
    }

    private fun type(text: String) {
        compose.onNode(hasSetTextAction()).performTextReplacement(text)
        compose.onNodeWithContentDescription(compose.activity.getString(R.string.send)).performClick()
    }

    private fun awaitDraftSent() = compose.waitUntil(10_000) {
        compose.onAllNodes(hasSetTextAction() and hasText("hello")).fetchSemanticsNodes().isEmpty()
    }

    @Test fun aMessageWakesTheSessionBeforeItIsSent() {
        daemon = sleepy()
        sleep()
        type("hello")
        compose.waitUntil(10_000) { attaches() == 1 }
        assertFalse(daemon.asked.any { it.hasSend() })
        woken()
        compose.waitUntil(10_000) { daemon.asked.any { it.hasSend() } }
        assertEquals("hello", daemon.asked.first { it.hasSend() }.send.text)
        awaitDraftSent()
    }

    @Test fun aMessageToASessionAsleepIsQueuedByItsHost() {
        daemon = sleepy(revision = 90L)
        sleep()
        type("hello")
        compose.waitUntil(10_000) { attaches() == 1 }
        woken()
        fun prompts() = daemon.asked.filter { it.hasSessionAction() && it.sessionAction.hasSendPrompt() }.map { it.sessionAction.sendPrompt }
        compose.waitUntil(10_000) { prompts().isNotEmpty() }
        assertEquals(listOf("hello" to true), prompts().map { it.text to it.queue })
        awaitDraftSent()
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

    private fun awaitText(text: String) = compose.waitUntil(10_000) {
        compose.onAllNodesWithText(text, substring = true).fetchSemanticsNodes().isNotEmpty()
    }

    private fun answer(text: String) = ChatMessage.newBuilder().setRole("assistant").setText(text).build()

    private fun streaming(text: String) = ChatLive.newBuilder().addBlocks(LiveBlock.newBuilder().setKind("text").setText(text)).build()

    private fun asksForTheConversation() = daemon.asked.count { it.hasReadChat() || it.hasWatchChat() }

    @Test fun theConversationIsTheHostsWhereASessionHasOne() {
        lateinit var tell: (Envelope) -> Unit
        daemon = FakeDaemon(revision = 90L) { e, send ->
            if (e.hasSubscribeSession()) {
                tell = send
                val chat = Chat.newBuilder().setSupported(true).setConversation("c").addMessages(answer("First answer"))
                send(envelope {
                    hostSubscribed = HostSubscribed.newBuilder()
                        .setState(HostState.newBuilder().setSeq(1).setChat(chat).setLive(streaming("Second"))).build()
                })
            }
        }
        daemon.refresh(session("running"))
        show()
        awaitText("First answer")
        awaitText("Second")
        tell(envelope { hostEvent = HostEvent.newBuilder().setSeq(2).setLive(streaming("Second answer")).build() })
        awaitText("Second answer")
        tell(envelope {
            hostEvent = HostEvent.newBuilder().setSeq(3)
                .setChat(HostChatPatch.newBuilder().setSupported(true).setConversation("c").setKeep(1).addMessages(answer("Second answer, whole"))).build()
        })
        tell(envelope { hostEvent = HostEvent.newBuilder().setSeq(4).setLive(ChatLive.getDefaultInstance()).build() })
        awaitText("Second answer, whole")
        compose.mainClock.advanceTimeBy(30_000)
        compose.waitForIdle()
        assertEquals(0, asksForTheConversation())
    }

    @Test fun theConversationIsReadWhereItsHostDoesNotAnswer() {
        daemon = FakeDaemon(revision = 90L)
        daemon.refresh(session("running"))
        show()
        compose.waitUntil(10_000) { daemon.asked.any { it.hasSubscribeSession() } }
        assertEquals(0, asksForTheConversation())
        compose.mainClock.advanceTimeBy(2_500)
        compose.waitUntil(10_000) { daemon.asked.any { it.hasReadChat() } && daemon.asked.any { it.hasWatchChat() } }
    }
}
