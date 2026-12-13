package dev.ironpark.mako.ui

import androidx.compose.runtime.*
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createComposeRule
import androidx.test.platform.app.InstrumentationRegistry
import dev.ironpark.mako.R
import dev.ironpark.mako.v2.ChatMessage
import org.junit.Assert.assertEquals
import org.junit.Rule
import org.junit.Test

class ChatNavigationTest {
    @get:Rule val compose = createComposeRule()
    private val context = InstrumentationRegistry.getInstrumentation().targetContext
    private val pictures = ChatPictures(FakeProjectFiles(), "/project") {}
    private fun message(role: String, text: String) = ChatMessage.newBuilder().setRole(role).setText(text).build()

    @Test fun searchOlderMessagesAndRevealFoldedTool() {
        val recent = listOf(message("user", "Review the changes"), message("assistant", "All checks passed."), message("tool", "status"))
        val older = (1..4).map { message("tool", "command $it").toBuilder().setId("call$it")
            .setTool("Shell").setResult(if (it == 3) "Build failed" else "ok").build() }
        compose.setContent {
            MakoTheme {
                var loaded by remember { mutableStateOf(false) }
                var selected by remember { mutableStateOf<ChatHit?>(null) }
                val turns = remember(loaded) { chatTurns(if (loaded) older + recent else recent) }
                if (selected == null) ChatNavigator(turns, !loaded, false, { loaded = true }, { selected = it }, {})
                else ToolRun(turns.single { it.key == selected!!.key }, target = selected!!.index)
            }
        }
        awaitText("Review the changes")
        compose.onNodeWithText("All checks passed.").assertIsDisplayed()
        compose.onNode(hasSetTextAction()).performTextInput("FAILED")
        awaitText(context.getString(R.string.chat_no_matches))
        compose.onNodeWithText(context.getString(R.string.load_earlier)).performClick()
        awaitText("Build failed")
        compose.onNodeWithText("Build failed").performClick()
        awaitText(context.getString(R.string.tool_result))
        compose.onNodeWithText("Build failed").assertIsDisplayed()
        compose.onNodeWithText("ok").assertDoesNotExist()
    }

    @Test fun quoteAndReuseInsertWithoutDiscardingDraft() {
        var draft = "Notes"
        compose.setContent {
            MakoTheme {
                var user by remember { mutableStateOf(true) }
                ChatMessageActions(if (user) "Run tests" else "Passed", user, {
                    draft = appendToDraft(draft, it)
                    user = false
                }, null)
            }
        }
        compose.onNodeWithContentDescription(context.getString(R.string.reuse_prompt)).performClick()
        compose.onNodeWithContentDescription(context.getString(R.string.quote_reply)).performClick()
        compose.runOnIdle { assertEquals("Notes\n\nRun tests\n\n> Passed\n\n", draft) }
    }

    @Test fun promptLinkAndRewindRemainIndependent() {
        val url = "https://example.com/docs"
        var opened = ""
        var rewound = false
        compose.setContent {
            MakoTheme {
                MessageItem(message("user", url), pictures,
                    onLink = { opened = it }, onRewind = { rewound = true })
            }
        }
        compose.onNodeWithText(url).performTouchInput { click(center) }
        compose.runOnIdle {
            assertEquals(url, opened)
            assertEquals(false, rewound)
        }
        compose.onNodeWithContentDescription(context.getString(R.string.rewind_title)).performClick()
        compose.runOnIdle { assertEquals(true, rewound) }
    }

    @Test fun copyingRenderedAnswerKeepsTheOriginalMarkdown() {
        val text = "**검증** 완료\n\n- OK"
        val clipboard = context.getSystemService(android.content.ClipboardManager::class.java)!!
        compose.setContent {
            MakoTheme {
                MessageItem(message("assistant", text), pictures, {})
            }
        }
        compose.onNodeWithContentDescription(context.getString(R.string.copy_message)).performClick()
        compose.waitUntil(5_000) { clipboard.primaryClip?.getItemAt(0)?.text?.toString() == text }
    }

    private fun awaitText(text: String) {
        compose.waitUntil(5_000) { compose.onAllNodesWithText(text).fetchSemanticsNodes().isNotEmpty() }
    }
}
