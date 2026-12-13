package dev.ironpark.mako.ui

import android.graphics.Bitmap
import android.graphics.Color
import androidx.compose.foundation.layout.Column
import androidx.compose.material3.Surface
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createComposeRule
import com.google.protobuf.ByteString
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.File
import org.junit.Assert.*
import org.junit.Rule
import org.junit.Test
import java.io.ByteArrayOutputStream

class ChatPicturesTest {
    @get:Rule val compose = createComposeRule()
    private val reads = mutableListOf<String>()
    private val files = object : ProjectFiles by FakeProjectFiles() {
        override val node = "test-" + System.nanoTime()
        override suspend fun read(path: String, image: Boolean, maxBytes: Long): File {
            check(image)
            reads += path
            val bytes = ByteArrayOutputStream()
            Bitmap.createBitmap(360, 180, Bitmap.Config.ARGB_8888).apply {
                eraseColor(Color.BLUE)
                compress(Bitmap.CompressFormat.PNG, 100, bytes)
                recycle()
            }
            return File.newBuilder().setData(ByteString.copyFrom(bytes.toByteArray())).build()
        }
    }
    private var opened = ""
    private val pictures = ChatPictures(files, "/project") { opened = it }

    @Test fun markdownImageLoadsFromTheSessionAndOpensItsDecodedPath() {
        val answer = ChatMessage.newBuilder().setRole("assistant")
            .setText("Preview\n\n![Preview](docs/shot%201.png)\n\nDone").build()
        compose.setContent { MakoTheme { Surface { MessageItem(answer, pictures, {}) } } }
        compose.waitUntil(5_000) {
            compose.onAllNodesWithContentDescription("Preview").fetchSemanticsNodes()
                .any { it.boundsInRoot.width > 150 }
        }
        compose.onNodeWithContentDescription("Preview").assertIsDisplayed().performClick()
        compose.runOnIdle {
            assertEquals(listOf("/project/docs/shot 1.png"), reads)
            assertEquals(reads.single(), opened)
        }
    }

    @Test fun attachedAndNamedPicturesDeduplicateAndReadToolShowsWithoutExpandingDetails() {
        val answer = ChatMessage.newBuilder().setRole("assistant").setText("See ./output.png")
            .addImages("/project/output.png").build()
        val tool = ChatMessage.newBuilder().setRole("tool").setKind("read").setTool("view_image")
            .setText("""{"path":"screens/wide.png"}""").build()
        compose.setContent {
            MakoTheme {
                Surface {
                    Column {
                        MessageItem(answer, pictures, {})
                        ToolRun(chatTurns(listOf(tool)).single(), pictures = pictures)
                    }
                }
            }
        }
        for (name in listOf("output.png", "wide.png")) {
            compose.waitUntil(5_000) { compose.onAllNodesWithContentDescription(name).fetchSemanticsNodes().isNotEmpty() }
            compose.onNodeWithContentDescription(name).assertIsDisplayed().performClick()
        }
        compose.runOnIdle {
            assertEquals("/project/screens/wide.png", opened)
            assertEquals(listOf("/project/output.png", opened), reads.sorted())
        }
    }
}
