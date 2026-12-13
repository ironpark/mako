package dev.ironpark.mako.ui

import android.content.Context
import androidx.test.platform.app.InstrumentationRegistry
import org.junit.Assert.*
import org.junit.Test

class DraftsTest {
    @Test fun unsyncedChangesSurviveReopeningUntilHostMatches() {
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val name = "drafts-test-${System.nanoTime()}"
        val prefs = context.getSharedPreferences(name, Context.MODE_PRIVATE)
        try {
            val first = Drafts(prefs)
            first.reconcile("n", "s", "seed", fromSelf = false)
            assertEquals("seed", first["n", "s"])
            first["n", "s"] = "next"
            val reopened = Drafts(prefs)
            reopened.reconcile("n", "s", "seed", fromSelf = false)
            reopened.reconcile("n", "s", "older", fromSelf = true)
            assertEquals("next", reopened["n", "s"])
            reopened.reconcile("n", "s", "next", fromSelf = true)
            assertFalse(reopened.pending("n", "s"))
            reopened.reconcile("n", "s", "remote edit", fromSelf = false)
            assertEquals("remote edit", reopened["n", "s"])
            reopened["n", "s"] = ""
            val cleared = Drafts(prefs)
            cleared.reconcile("n", "s", "remote edit", fromSelf = false)
            assertEquals("", cleared["n", "s"])
            cleared.reconcile("n", "s", "", fromSelf = true)
            assertFalse(cleared.pending("n", "s"))

            cleared["n", "s"] = "typed while sending"
            cleared.submitted("n", "s", "sent", null)
            assertEquals("typed while sending", cleared["n", "s"])
            cleared.submitted("n", "s", "typed while sending", "new desktop draft")
            assertEquals("new desktop draft", cleared["n", "s"])
            assertFalse(cleared.pending("n", "s"))
        } finally {
            context.deleteSharedPreferences(name)
        }
    }
}
