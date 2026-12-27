package dev.ironpark.mako.ui

import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.test.junit4.v2.createComposeRule
import androidx.compose.ui.unit.dp
import dev.ironpark.mako.net.Daemon
import dev.ironpark.mako.term.TermSession
import dev.ironpark.mako.term.TerminalPane
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test

class TerminalPaneTest {
    @get:Rule val compose = createComposeRule()

    @Test fun textIsSizedForTheSessionsColumnsAsTheyChange() {
        val term = TermSession(Daemon { null }, "s", "n", CoroutineScope(Dispatchers.Main))
        term.follow(160, 50)
        var shown = 0
        var fresh = 0
        var again by mutableStateOf(false)
        compose.setContent {
            Column {
                TerminalPane(term, Modifier.height(300.dp).fillMaxWidth(), onShown = { shown = it })
                if (again) TerminalPane(term, Modifier.height(300.dp).fillMaxWidth(), onShown = { fresh = it })
            }
        }
        compose.waitForIdle()
        val wide = shown
        compose.runOnIdle { term.follow(40, 24) }
        compose.runOnIdle { assertTrue("$shown sp of 40 columns, $wide sp of 160", shown > wide) }
        compose.runOnIdle { again = true }
        compose.runOnIdle { assertEquals(fresh, shown) }
    }
}
