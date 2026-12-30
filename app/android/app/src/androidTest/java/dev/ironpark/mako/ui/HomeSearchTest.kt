package dev.ironpark.mako.ui

import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createComposeRule
import androidx.test.platform.app.InstrumentationRegistry
import dev.ironpark.mako.R
import dev.ironpark.mako.mako
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.WorkspaceState
import dev.ironpark.mako.workspace.view
import org.junit.Assert.*
import org.junit.Rule
import org.junit.Test

class HomeSearchTest {
    @get:Rule val compose = createComposeRule()
    private val context = InstrumentationRegistry.getInstrumentation().targetContext

    @Test fun searchClearsAndOpensMatchingSession() {
        val session = SessionInfo.newBuilder().setId("one").setNodeId("node").setName("로그인 개선")
            .setProject("/work/shop").setAgent("codex").setState("running").build()
        val projects = projectIndex(WorkspaceState.getDefaultInstance().view(), listOf(session)) { it }
        var opened: Pair<String, String?>? = null
        compose.setContent {
            MakoTheme {
                HomeSearch(context.mako.mesh, emptyList(), projects, onClose = {}, onProject = { project, id -> opened = project.key to id })
            }
        }
        // The session itself, before the project that names it too.
        fun found() = compose.onAllNodesWithText(session.name)[0]
        val field = compose.onNode(hasSetTextAction())
        field.performTextInput("missing")
        compose.onNodeWithText(context.getString(R.string.search_home_empty)).assertIsDisplayed()
        compose.onNodeWithContentDescription(context.getString(R.string.clear_search)).performClick()
        found().assertIsDisplayed()
        field.performTextInput("SHOP  로그인 codex")
        found().performClick()
        compose.runOnIdle { assertEquals(projects.single().key to "one", opened) }
    }
}
