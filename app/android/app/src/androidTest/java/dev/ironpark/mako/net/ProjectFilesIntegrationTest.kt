package dev.ironpark.mako.net

import androidx.test.platform.app.InstrumentationRegistry
import dev.ironpark.mako.core.mobile.Mobile
import kotlinx.coroutines.runBlocking
import org.junit.Assert.*
import org.junit.Test
import java.io.File

class ProjectFilesIntegrationTest {
    @Test fun mobileDaemonRejectsProjectFileRequestsWithoutARemoteNode() = runBlocking {
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val directory = File(context.cacheDir, "native-${System.nanoTime().toString(36)}").apply { mkdirs() }
        val project = File(directory, "project").apply { mkdirs() }
        val file = File(project, "hello.txt").apply { writeText("찾을 단어") }
        suspend fun rejected(operation: suspend () -> Unit) {
            try {
                operation()
                fail("Mobile daemon unexpectedly served a local project file request")
            } catch (e: MakoException) {
                assertEquals("unsupported", e.code)
            }
        }
        try {
            Mobile.start(File(directory, "node").path, directory.path, "File integration test")
            val api = NodeProjectFiles(Daemon { Mobile.socket() }, "")
            rejected { api.list(project.path) }
            rejected { api.read(file.path) }
            rejected { api.search(project.path, "", true) }
            rejected { api.search(project.path, "찾을 단어", false) }
        } finally {
            Mobile.stop()
            directory.deleteRecursively()
        }
    }
}
