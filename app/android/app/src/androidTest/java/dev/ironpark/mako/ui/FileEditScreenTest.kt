package dev.ironpark.mako.ui

import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.LocalSaveableStateRegistry
import androidx.compose.runtime.saveable.SaveableStateRegistry
import androidx.compose.runtime.setValue
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.StateRestorationTester
import androidx.compose.ui.test.junit4.v2.createComposeRule
import androidx.test.platform.app.InstrumentationRegistry
import com.google.protobuf.ByteString
import com.google.protobuf.Timestamp
import dev.ironpark.mako.R
import dev.ironpark.mako.net.MakoException
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.v2.File
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import org.junit.After
import org.junit.Assert.*
import org.junit.Rule
import org.junit.Test
import java.util.concurrent.CopyOnWriteArrayList

class FileEditScreenTest {
    @get:Rule val compose = createComposeRule()
    private val context = InstrumentationRegistry.getInstrumentation().targetContext
    private val dir = java.io.File(context.cacheDir, "edits-${System.nanoTime()}")
    private fun label(id: Int) = context.getString(id)

    private fun edits() = FileEdits(dir, CoroutineScope(SupervisorJob() + Dispatchers.Default))

    @After fun clear() { dir.deleteRecursively() }

    /** A file on a computer, which an agent changes too. */
    private class SharedFile(override val node: String = "n") : ProjectFiles by FakeProjectFiles() {
        @Volatile var text = "as it was\n"
        @Volatile var mod = 100L
        val saves = CopyOnWriteArrayList<Timestamp?>()
        private fun time() = Timestamp.newBuilder().setSeconds(mod).build()
        override suspend fun stat(path: String): File = File.newBuilder().setPath(path).setModTime(time()).build()
        override suspend fun read(path: String, image: Boolean, maxBytes: Long): File =
            File.newBuilder().setPath(path).setData(ByteString.copyFromUtf8(text)).setModTime(time()).build()
        override suspend fun writeText(path: String, text: String, modTime: Timestamp): File {
            saves += modTime
            if (modTime != time()) throw MakoException("changed on disk", MakoException.CHANGED)
            this.text = text
            mod++
            return File.getDefaultInstance()
        }
    }

    private fun edit(text: String) {
        val button = hasContentDescription(label(R.string.edit_file)) and isEnabled()
        compose.waitUntil(5_000) { compose.onAllNodes(button).fetchSemanticsNodes().isNotEmpty() }
        compose.onNode(button).performClick()
        compose.onNode(hasSetTextAction()).performTextReplacement(text)
    }

    private fun save() = compose.onNodeWithContentDescription(label(R.string.save)).performClick()

    @Test fun anEditRestoredDoesNotReplaceAnAgentsChange() {
        val files = SharedFile()
        val kept = edits()
        val tester = StateRestorationTester(compose)
        tester.setContent { MakoTheme { ProjectFileScreen(files, "/w", "/w/a.txt", 0, "", "", false, {}, edits = kept) } }
        edit("mine")
        files.text = "an agent's change\n"
        files.mod = 200
        tester.emulateSavedInstanceStateRestore()
        compose.onNodeWithText("mine").assertExists()
        save()
        compose.waitUntil(5_000) { files.saves.isNotEmpty() }
        compose.waitForIdle()
        assertEquals("an agent's change\n", files.text)
        assertEquals(100L, files.saves.single()?.seconds)
        compose.onNodeWithText("mine").assertExists()
    }

    @Test fun anEditIsSavedAfterTheAppsEnd() {
        val files = SharedFile()
        var app by mutableStateOf(edits())
        var shown by mutableStateOf(true)
        compose.setContent { if (shown) MakoTheme { ProjectFileScreen(files, "/w", "/w/a.txt", 0, "", "", false, {}, edits = app) } }
        edit("mine")
        compose.waitUntil(5_000) { dir.listFiles().orEmpty().any { !it.name.endsWith(".new") && "mine" in it.readText() } }
        compose.runOnIdle { shown = false }
        compose.waitForIdle()
        app = edits()
        shown = true
        compose.waitUntil(5_000) { compose.onAllNodesWithText("mine").fetchSemanticsNodes().isNotEmpty() }
        save()
        compose.waitUntil(5_000) { files.text == "mine" }
        assertEquals(100L, files.saves.single()?.seconds)
    }

    @Test fun anEditIsNotShownInAnotherFileOrNode() {
        val kept = edits()
        var node by mutableStateOf("n")
        var path by mutableStateOf("/w/a.txt")
        val files = mapOf("n" to SharedFile("n"), "m" to SharedFile("m"))
        compose.setContent { MakoTheme { ProjectFileScreen(files.getValue(node), "/w", path, 0, "", "", false, {}, edits = kept) } }
        edit("mine")
        for ((n, p) in listOf("m" to "/w/a.txt", "n" to "/w/b.txt")) {
            compose.runOnIdle { node = n; path = p }
            compose.waitUntil(5_000) { compose.onAllNodesWithText("as it was").fetchSemanticsNodes().isNotEmpty() }
            compose.onNodeWithText("mine").assertDoesNotExist()
        }
    }

    // A saved state holding a large file's text is more than Android takes: the app ends as it is left.
    @Test fun theSavedStateHoldsNoneOfTheText() {
        val files = SharedFile()
        val kept = edits()
        val registry = SaveableStateRegistry(emptyMap()) { true }
        compose.setContent {
            CompositionLocalProvider(LocalSaveableStateRegistry provides registry) {
                MakoTheme { ProjectFileScreen(files, "/w", "/w/a.html", 0, "", "", false, {}, edits = kept) }
            }
        }
        val text = "large ".repeat(500)
        edit(text)
        compose.runOnIdle {
            // Unwraps what rememberSaveable keeps its values in.
            fun flat(v: Any?): String = when (v) {
                is Map<*, *> -> v.values.joinToString { flat(it) }
                is Iterable<*> -> v.joinToString { flat(it) }
                is androidx.compose.runtime.State<*> -> flat(v.value)
                else -> v.toString()
            }
            val saved = flat(registry.performSave())
            assertFalse(saved.take(200), "large large" in saved)
        }
    }
}
