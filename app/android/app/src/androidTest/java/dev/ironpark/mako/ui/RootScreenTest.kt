package dev.ironpark.mako.ui

import android.view.KeyEvent
import androidx.activity.ComponentActivity
import androidx.compose.ui.semantics.SemanticsActions
import androidx.compose.ui.semantics.getOrNull
import androidx.compose.ui.test.SemanticsMatcher
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.hasClickAction
import androidx.compose.ui.test.hasScrollToNodeAction
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.isSelectable
import androidx.compose.ui.test.junit4.v2.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollToNode
import androidx.compose.ui.test.performSemanticsAction
import androidx.compose.ui.test.performTouchInput
import androidx.test.platform.app.InstrumentationRegistry
import dev.ironpark.mako.R
import kotlinx.coroutines.flow.MutableStateFlow
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Rule
import org.junit.Test

/** The root's tabs and what is answered from them, over a node of the test's. */
class RootScreenTest {
    @get:Rule val compose = createAndroidComposeRule<ComponentActivity>()
    private lateinit var daemon: FakeDaemon

    @Before fun show() {
        daemon = Sample.daemon()
        compose.setContent { MakoTheme { MakoNav(daemon.mesh, MutableStateFlow(null), MutableStateFlow(null), onPair = {}) } }
    }

    @After fun hangUp() = daemon.close()

    private fun label(id: Int) = compose.activity.getString(id)
    private fun tab(id: Int) = compose.onNode(hasText(label(id)) and isSelectable()).performClick()
    private fun answers() = daemon.asked.filter { it.hasAnswerApproval() }.map { it.answerApproval.sessionId to it.answerApproval.decision }
    private fun shown(text: String) = compose.onAllNodesWithText(text, substring = true).fetchSemanticsNodes().isNotEmpty()

    @Test fun anAnswerTakenBackIsNotSentAndOneLeftIs() {
        compose.onNodeWithText(label(R.string.allow)).performClick()
        compose.waitUntil(3_000) { shown(label(R.string.undo)) }
        compose.onNodeWithText(label(R.string.undo)).performClick()
        Thread.sleep(4_500)
        assertEquals(emptyList<Any>(), answers())
        compose.onNodeWithText(label(R.string.deny)).performClick()
        compose.waitUntil(8_000) { answers().isNotEmpty() }
        assertEquals(listOf("build" to "deny"), answers())
    }

    @Test fun aQuestionOfOneChoiceIsAnsweredWhereItIsListed() {
        compose.onNodeWithText("Pick a cache").performClick()
        compose.onNodeWithText("In memory").performClick()
        compose.waitUntil(3_000) { shown(label(R.string.undo)) }
        assertEquals(emptyList<Any>(), answers())
        compose.waitUntil(8_000) { answers().isNotEmpty() }
        assertEquals(listOf(1), daemon.asked.first { it.hasAnswerApproval() }.answerApproval.getAnswers(0).pickedList)
    }

    @Test fun whatCannotBeTakenBackIsNotAllowedByATap() {
        compose.onNodeWithText("Fix login redirect").performClick()
        compose.onNodeWithText(label(R.string.risk_publishes)).assertIsDisplayed()
        val hold = compose.onNodeWithText(label(R.string.hold_to_allow))
        hold.performTouchInput { down(center); advanceEventTime(100); up() }
        compose.waitForIdle()
        assertTrue(daemon.mesh.answers.held.value.isEmpty())
        hold.performTouchInput { down(center) }
        compose.waitUntil(3_000) { daemon.mesh.answers.held.value.isNotEmpty() }
        assertEquals("push", daemon.mesh.answers.held.value.single().session)
        // TalkBack, which has no holding down, has a button.
        daemon.mesh.answers.undo(daemon.mesh.answers.held.value.single())
        compose.waitUntil(3_000) { shown(label(R.string.hold_to_allow)) }
        compose.onNodeWithText(label(R.string.hold_to_allow)).performSemanticsAction(SemanticsActions.OnClick)
        compose.waitUntil(3_000) { daemon.mesh.answers.held.value.isNotEmpty() }
    }

    @Test fun aFolderIsTakenOutOfAProjectAndPutBack() {
        tab(R.string.projects)
        compose.onNodeWithText("Shop").performClick()
        compose.onNodeWithText("#api").assertIsDisplayed()
        compose.onNodeWithText(compose.activity.resources.getQuantityString(R.plurals.folders_count, 2, 2)).performClick()
        compose.onAllNodesWithText(label(R.string.take_out))[0].performClick()
        fun edits() = daemon.asked.filter { it.hasWorkspace() }.map { it.workspace.state.projectsMap.getValue("shop").rootsMap }
        compose.waitUntil(5_000) { edits().size == 1 }
        assertTrue(edits()[0].getValue("api").hasDeletedAt())
        compose.onNodeWithText(label(R.string.undo)).assertIsDisplayed()
    }

    @Test fun aSessionsNameOpensTheOthersAndBackLeavesOneThingAtATime() {
        fun back() {
            compose.runOnUiThread { compose.activity.onBackPressedDispatcher.onBackPressed() }
            compose.waitForIdle()
        }
        val opensOthers = SemanticsMatcher("opens the other sessions") { it.config.getOrNull(SemanticsActions.OnClick)?.label == label(R.string.switch_session) }
        tab(R.string.projects)
        compose.onNodeWithText("Shop").performClick()
        compose.onNodeWithText("Upgrade Gradle").performClick()
        compose.waitUntil(5_000) { compose.onAllNodes(opensOthers).fetchSemanticsNodes().isNotEmpty() }
        compose.onNode(opensOthers).performClick()
        compose.waitUntil(5_000) { shown(label(R.string.needs_you_elsewhere)) }
        // The sheet is a window of its own, whose back a key gives it.
        InstrumentationRegistry.getInstrumentation().sendKeyDownUpSync(KeyEvent.KEYCODE_BACK)
        compose.waitUntil(5_000) { !shown(label(R.string.needs_you_elsewhere)) }
        back()
        compose.waitUntil(5_000) { compose.onAllNodes(opensOthers).fetchSemanticsNodes().isEmpty() }
        compose.onNodeWithText("#api").assertIsDisplayed()
        back()
        compose.waitUntil(5_000) { compose.onAllNodes(isSelectable() and hasText(label(R.string.computers))).fetchSemanticsNodes().isNotEmpty() }
    }

    @Test fun aComputerSaysTheWayToIt() {
        tab(R.string.computers)
        compose.onNode(hasText("gpu-rack") and hasClickAction()).performClick()
        val between = compose.activity.resources.getQuantityString(R.plurals.unnamed_stops, 2, 2)
        compose.waitUntil(3_000) { shown(between) }
        compose.onNodeWithText(between).assertIsDisplayed()
    }

    @Test fun whatEndedIsGoneThroughOneAtATime() {
        compose.onNode(hasScrollToNodeAction()).performScrollToNode(hasText(label(R.string.catch_up)))
        compose.onNodeWithText(label(R.string.catch_up)).performClick()
        compose.waitUntil(3_000) { shown("web #42") }
        compose.onNodeWithText(label(R.string.seen_next)).performClick()
        compose.waitUntil(3_000) { shown(label(R.string.seen_done)) }
        compose.onNodeWithText(label(R.string.seen_done)).performClick()
        compose.waitUntil(3_000) { !shown(label(R.string.seen_done)) }
        compose.waitUntil(3_000) { daemon.mesh.sessions.value.none { it.isUnread() } }
    }
}
