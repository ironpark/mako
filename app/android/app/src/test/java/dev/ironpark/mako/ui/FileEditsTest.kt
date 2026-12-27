package dev.ironpark.mako.ui

import com.google.protobuf.Timestamp
import dev.ironpark.mako.net.MakoException
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.Dir
import dev.ironpark.mako.v2.File
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.SearchResult
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.async
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.job
import kotlinx.coroutines.joinAll
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import kotlin.random.Random

/** A node's files, of which only writing is asked, refused as the daemon refuses it. */
private class WrittenFiles(override val node: String, var mod: Timestamp) : ProjectFiles {
    val written = mutableListOf<String>()
    var gate: CompletableDeferred<Unit>? = null
    val writing = CompletableDeferred<Unit>()

    override suspend fun writeText(path: String, text: String, modTime: Timestamp): File {
        writing.complete(Unit)
        gate?.await()
        if (modTime != mod) throw MakoException("changed on disk", MakoException.CHANGED)
        written += text
        return File.getDefaultInstance()
    }

    override suspend fun list(path: String): Dir = error("list")
    override suspend fun read(path: String, image: Boolean, maxBytes: Long): File = error("read")
    override suspend fun readPiece(path: String, offset: Long): File = error("readPiece")
    override suspend fun search(root: String, query: String, names: Boolean): SearchResult = error("search")
    override suspend fun changes(root: String, worktrees: Boolean): GitChanges = error("changes")
    override suspend fun diff(root: String, path: String, from: String): Diff = error("diff")
}

class FileEditsTest {
    @get:Rule val folder = TemporaryFolder()

    private fun at(seconds: Long) = Timestamp.newBuilder().setSeconds(seconds).setNanos(123_456_789).build()

    /** A run of the app: its edits, and [end], when all it had to write is written. */
    private inner class Run {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        val edits = FileEdits(folder.root, scope)
        suspend fun end() = scope.coroutineContext.job.children.toList().joinAll()
    }

    @Test fun anEditOutlivesTheAppWithTheTimeItBeganFrom() = runBlocking {
        // Larger than an activity's saved state may be.
        val large = "<p>한글 text</p>\n".repeat(80_000)
        Run().apply {
            edits.restore("n", "/a.html")
            edits.begin("n", "/a.html", "old", at(100))
            edits.type("n", "/a.html", large)
            end()
        }
        val next = Run()
        next.edits.restore("n", "/a.html")
        assertEquals(FileEdit(large, at(100)), next.edits["n", "/a.html"])

        // An agent changed the file while the app was away: its change stands, and the edit too.
        val files = WrittenFiles("n", at(200))
        try {
            next.edits.save(files, "/a.html")
            fail("saved over a later change")
        } catch (e: MakoException) {
            assertEquals(MakoException.CHANGED, e.code)
        }
        assertTrue(files.written.isEmpty())
        assertEquals(large, next.edits["n", "/a.html"]?.text)
    }

    @Test fun anEditIsOneFilesOnOneNode() = runBlocking {
        Run().apply {
            edits.begin("n", "/a", "text", at(100))
            end()
        }
        val next = Run()
        for ((node, path) in listOf("m" to "/a", "n" to "/b", "" to "n/a", "n/" to "a")) {
            next.edits.restore(node, path)
            assertNull("$node $path", next.edits[node, path])
        }
        // A file under another's name, as a copied directory could have it, is not taken for its own.
        val kept = folder.root.listFiles()!!.single()
        Run().apply { edits.begin("m", "/a", "other", at(1)); end() }
        val other = folder.root.listFiles()!!.single { it != kept }
        kept.copyTo(other, overwrite = true)
        val last = Run()
        last.edits.restore("m", "/a")
        assertNull(last.edits["m", "/a"])
    }

    @Test fun anEditSavedOrDiscardedIsGone() = runBlocking {
        val run = Run()
        val files = WrittenFiles("n", at(100))
        run.edits.begin("n", "/saved", "a", at(100))
        run.edits.begin("n", "/dropped", "b", at(100))
        run.end()
        run.edits.save(files, "/saved")
        run.edits.discard("n", "/dropped")
        run.end()
        assertEquals(listOf("a"), files.written)
        assertEquals(0, folder.root.listFiles()!!.size)
        val next = Run()
        next.edits.restore("n", "/saved")
        next.edits.restore("n", "/dropped")
        assertNull(next.edits["n", "/saved"])
        assertNull(next.edits["n", "/dropped"])
    }

    // Turning the phone cancels what its screen asked for.
    @Test fun aSaveGoesOnWithoutItsScreen() = runBlocking {
        val run = Run()
        val files = WrittenFiles("n", at(100)).apply { gate = CompletableDeferred() }
        run.edits.begin("n", "/a", "mine", at(100))
        val screen = launch { run.edits.save(files, "/a") }
        files.writing.await()
        screen.cancelAndJoin()
        assertTrue(run.edits.saving("n", "/a"))
        run.edits.type("n", "/a", "typed too late to be saved")
        assertEquals("mine", run.edits["n", "/a"]?.text)
        files.gate!!.complete(Unit)
        run.end()
        assertEquals(listOf("mine"), files.written)
        assertNull(run.edits["n", "/a"])
        assertFalse(run.edits.saving("n", "/a"))
    }

    // A screen that goes while its edit is read leaves it for the next.
    @Test fun aRestoreCutShortIsNotLost() = runBlocking {
        Run().apply { edits.begin("n", "/a", "text", at(100)); end() }
        val next = Run()
        val screen = async { next.edits.restore("n", "/a") }
        screen.cancelAndJoin()
        next.edits.restore("n", "/a")
        assertEquals("text", next.edits["n", "/a"]?.text)
    }

    // What the disk gives back is the whole edit or none: never a text with another base, or part of one.
    @Test fun damagedEditsAreNoEdits() = runBlocking {
        val whole = FileEdit("line\n".repeat(50), at(100))
        Run().apply { edits.begin("n", "/a", whole.text, whole.base); end() }
        val file = folder.root.listFiles()!!.single()
        val bytes = file.readBytes()
        val random = Random(1)
        for (i in 0 until 300) {
            file.writeBytes(bytes.copyOf(if (i < bytes.size) i else random.nextInt(bytes.size)))
            val run = Run()
            run.edits.restore("n", "/a")
            assertNull("cut to ${file.length()} of ${bytes.size}", run.edits["n", "/a"])
        }
    }
}
