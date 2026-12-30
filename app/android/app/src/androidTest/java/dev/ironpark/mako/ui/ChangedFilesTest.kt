package dev.ironpark.mako.ui

import androidx.activity.ComponentActivity
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.material3.Text
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.test.junit4.v2.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performTouchInput
import androidx.compose.ui.test.swipe
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.R
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.DiffLine as WireLine
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.GitFile
import dev.ironpark.mako.workspace.Folder
import org.junit.Assert.assertEquals
import org.junit.Rule
import org.junit.Test

/** The changed files unfolded in their list, and rows swiped, over a node of the test's. */
class ChangedFilesTest {
    @get:Rule val compose = createAndroidComposeRule<ComponentActivity>()

    private fun shown(text: String) = compose.onAllNodesWithText(text, substring = true).fetchSemanticsNodes().isNotEmpty()

    @Test fun aFileUnfoldsIntoWhatChangedInItAndIsReadOnce() {
        val lines = (1..400).map { WireLine.newBuilder().setOp("+").setText("val x$it = $it").setNew(it.toLong()).build() }
        val daemon = FakeDaemon { e, send ->
            if (e.hasGitDiff()) send(envelope { diff = Diff.newBuilder().setPath(e.gitDiff.path).addAllLines(lines).build() })
        }
        val file = GitFile.newBuilder().setPath("src/New.kt").setFrom("src/Old.kt").setStatus("renamed").setAdded(400).build()
        val changes = GitChanges.newBuilder().setRoot("/repo").addFiles(file).build()
        val opened = mutableListOf<GitFile>()
        compose.setContent {
            MakoTheme {
                val open = rememberOpenDiffs()
                LazyColumn(Modifier.fillMaxSize()) { changedFiles(daemon.mesh, Folder("n", "/repo/src"), changes, open) { opened += it } }
            }
        }
        compose.onNodeWithText("New.kt").performClick()
        compose.waitUntil(5_000) { shown("val x1 = 1") }
        // A long one is cut, and the rest is a tap away.
        assertEquals(false, shown("val x400"))
        compose.onNodeWithText("New.kt").performClick()
        compose.waitUntil(3_000) { !shown("val x1 = 1") }
        compose.onNodeWithText("New.kt").performClick()
        compose.waitUntil(3_000) { shown("val x1 = 1") }
        val asked = daemon.asked.filter { it.hasGitDiff() }.map { it.gitDiff }
        assertEquals(listOf(Triple("/repo", "src/New.kt", "src/Old.kt")), asked.map { Triple(it.root, it.path, it.from) })
        daemon.close()
    }

    @Test fun aRowSwipedFarEnoughDoesWhatThatSideSays() {
        val did = mutableListOf<String>()
        compose.setContent {
            MakoTheme {
                SwipeRow(SwipeAct("Pin", MakoIcons.Pin, StatusColors.Working) { did += "pin" }, left = null) {
                    Text("row", Modifier.fillMaxWidth().height(60.dp))
                }
            }
        }
        fun swipe(by: Float) {
            compose.onNodeWithText("row").performTouchInput { swipe(center, center + Offset(by.dp.toPx(), 0f), 300) }
            compose.waitForIdle()
        }
        swipe(60f)
        assertEquals(emptyList<String>(), did)
        swipe(-160f)
        assertEquals(emptyList<String>(), did)
        swipe(160f)
        assertEquals(listOf("pin"), did)
    }
}
