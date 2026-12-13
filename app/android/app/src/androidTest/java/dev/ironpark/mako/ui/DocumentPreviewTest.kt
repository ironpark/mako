package dev.ironpark.mako.ui

import android.graphics.Color
import android.graphics.pdf.PdfDocument
import android.view.View
import android.view.ViewGroup
import android.webkit.WebView
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createComposeRule
import androidx.test.platform.app.InstrumentationRegistry
import com.google.protobuf.ByteString
import dev.ironpark.mako.R
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.v2.File
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import java.io.ByteArrayOutputStream

class DocumentPreviewTest {
    @get:Rule val compose = createComposeRule()
    private val context = InstrumentationRegistry.getInstrumentation().targetContext

    private fun show(files: ProjectFiles, name: String) {
        compose.setContent { MakoTheme { ProjectFileScreen(files, "/work", "/work/$name", 0, "", "", false, {}) } }
    }

    private fun awaitPage(number: Int) {
        val label = context.getString(R.string.pdf_page, number, 2)
        compose.waitUntil(5000) { compose.onAllNodesWithContentDescription(label).fetchSemanticsNodes().isNotEmpty() }
    }

    @Test fun htmlRendersWithoutScriptsAndCanSwitchToSource() {
        val html = "<title>Report</title>\n<script>document.title='changed'</script>\n<h1>Summary</h1>"
        val files = object : ProjectFiles by FakeProjectFiles() {
            override suspend fun read(path: String, image: Boolean, maxBytes: Long) =
                File.newBuilder().setData(ByteString.copyFromUtf8(html)).build()
        }
        lateinit var root: View
        compose.setContent {
            root = LocalView.current.rootView
            MakoTheme { ProjectFileScreen(files, "/work", "/work/report.htm", 0, "", "", false, {}) }
        }
        fun browser(view: View): WebView? {
            if (view is WebView) return view
            if (view is ViewGroup) for (i in 0 until view.childCount) {
                browser(view.getChildAt(i))?.let { return it }
            }
            return null
        }
        fun awaitReport() = compose.waitUntil(8000) {
            compose.runOnUiThread { browser(root)?.let { it.progress == 100 && it.title == "Report" } == true }
        }
        awaitReport()
        compose.onNodeWithContentDescription(context.getString(R.string.view_source)).performClick()
        compose.onNodeWithText("<h1>Summary</h1>").assertIsDisplayed()
        compose.onNodeWithContentDescription(context.getString(R.string.preview_document)).performClick()
        awaitReport()
    }

    @Test fun pdfLoadsInPiecesAndNavigatesWithoutDownloadingAgain() {
        val pdf = PdfDocument()
        val data = try {
            for (i in 1..2) {
                val page = pdf.startPage(PdfDocument.PageInfo.Builder(300, 400, i).create())
                page.canvas.drawColor(if (i == 1) Color.RED else Color.BLUE)
                pdf.finishPage(page)
            }
            ByteArrayOutputStream().also(pdf::writeTo).toByteArray()
        } finally { pdf.close() }
        val offsets = mutableListOf<Long>()
        val files = object : ProjectFiles by FakeProjectFiles() {
            override suspend fun readPiece(path: String, offset: Long): File {
                offsets += offset
                val count = minOf(512, data.size - offset.toInt())
                return File.newBuilder().setSize(data.size.toLong()).setTruncated(offset + count < data.size)
                    .setData(ByteString.copyFrom(data, offset.toInt(), count)).build()
            }
        }
        show(files, "REPORT.PDF")
        awaitPage(1)
        compose.onNodeWithContentDescription(context.getString(R.string.pdf_prev)).assertIsNotEnabled()
        compose.onNodeWithContentDescription(context.getString(R.string.pdf_next)).performClick()
        awaitPage(2)
        compose.onNodeWithContentDescription(context.getString(R.string.pdf_next)).assertIsNotEnabled()
        compose.onNodeWithContentDescription(context.getString(R.string.graph_zoom_in)).performClick()
        awaitPage(2)
        assertTrue(offsets.size > 1 && offsets == (0L until data.size.toLong() step 512).toList())
    }

    @Test fun incompleteDownloadStopsInsteadOfOpeningPartialPdf() {
        val files = object : ProjectFiles by FakeProjectFiles() {
            override suspend fun readPiece(path: String, offset: Long) =
                File.newBuilder().setSize(1200).setTruncated(true).build()
        }
        show(files, "incomplete.pdf")
        val message = context.getString(R.string.document_incomplete)
        compose.waitUntil(5000) { compose.onAllNodesWithText(message).fetchSemanticsNodes().isNotEmpty() }
        compose.onNodeWithText(context.getString(R.string.retry)).assertIsDisplayed()
    }
}
