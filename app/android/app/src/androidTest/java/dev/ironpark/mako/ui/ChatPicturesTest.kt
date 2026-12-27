package dev.ironpark.mako.ui

import android.graphics.Bitmap
import android.graphics.Color
import androidx.compose.foundation.layout.Column
import androidx.compose.material3.Surface
import androidx.compose.runtime.mutableStateListOf
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createComposeRule
import com.google.protobuf.ByteString
import com.google.protobuf.Timestamp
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
    /** The picture on the node: how wide and high, and when it was written. */
    private var picture = Triple(360, 180, 1L)
    private val files = object : ProjectFiles by FakeProjectFiles() {
        override val node = "test-" + System.nanoTime()
        override suspend fun read(path: String, image: Boolean, maxBytes: Long): File {
            check(image)
            reads += path
            val bytes = ByteArrayOutputStream()
            Bitmap.createBitmap(picture.first, picture.second, Bitmap.Config.ARGB_8888).apply {
                eraseColor(Color.BLUE)
                compress(Bitmap.CompressFormat.PNG, 100, bytes)
                recycle()
            }
            return File.newBuilder().setData(ByteString.copyFrom(bytes.toByteArray())).build()
        }
        override suspend fun stat(path: String): File =
            File.newBuilder().setPath(path).setModTime(Timestamp.newBuilder().setSeconds(picture.third)).build()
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

    @Test fun aPictureWrittenAnewShowsInTheNextMessageThatHasIt() {
        fun message(n: Int) = ChatMessage.newBuilder().setRole("assistant").setText("Take $n").addImages("/project/shot.png").build()
        val shown = mutableStateListOf(message(1))
        compose.setContent { MakoTheme { Surface { Column { shown.forEach { MessageItem(it, pictures, {}) } } } } }
        fun shapes() = compose.onAllNodesWithContentDescription("shot.png").fetchSemanticsNodes().map { it.boundsInRoot.width > it.boundsInRoot.height }
        compose.waitUntil(5_000) { shapes() == listOf(true) }
        compose.runOnIdle {
            picture = Triple(180, 360, 2L)
            shown += message(2)
        }
        compose.waitUntil(5_000) { shapes() == listOf(true, false) }
        compose.runOnIdle { shown += message(3) }
        compose.waitUntil(5_000) { shapes() == listOf(true, false, false) }
        compose.runOnIdle { assertEquals(2, reads.size) } // the third is of what the second read
    }
}
