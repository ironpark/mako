package dev.ironpark.mako.ui

import android.content.Context
import android.content.SharedPreferences
import androidx.compose.runtime.Composable
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.remember
import androidx.compose.ui.platform.LocalContext
import androidx.core.content.edit

/**
 * Drafts keeps what was typed to each session and not sent, past leaving
 * its screen and the app's end, until it is sent or cleared; the list
 * reads them as they change.
 */
internal class Drafts(private val prefs: SharedPreferences) {
    private val texts = mutableStateMapOf<String, String>().apply {
        for ((k, v) in prefs.all) if (v is String) put(k, v)
    }

    operator fun get(node: String, id: String): String = texts[key(node, id)].orEmpty()

    operator fun set(node: String, id: String, text: String) {
        if (this[node, id] != text) store(key(node, id), text, pending = true)
    }

    // Persist the edit marker with the text. Leaving the screen during the
    // debounce must preserve even an intentional deletion across reconnects.
    fun pending(node: String, id: String) = prefs.getBoolean("pending:" + key(node, id), false)

    fun reconcile(node: String, id: String, remote: String, fromSelf: Boolean) {
        val local = this[node, id]
        val dirty = pending(node, id)
        if (local == remote) {
            if (dirty) store(key(node, id), local, pending = false)
        } else if (!dirty && !fromSelf) {
            store(key(node, id), remote, pending = false)
        }
    }

    // SendPrompt clears the matching host draft itself. Sending an extra
    // blank SetDraft could erase a different prompt written by another device.
    fun submitted(node: String, id: String, sent: String, otherDraft: String?) {
        if (this[node, id] != sent) return
        store(key(node, id), otherDraft?.takeUnless { it == sent }.orEmpty(), pending = false)
    }

    private fun store(k: String, text: String, pending: Boolean) {
        if (text.isEmpty()) texts.remove(k) else texts[k] = text
        prefs.edit {
            if (text.isEmpty()) remove(k) else putString(k, text)
            if (pending) putBoolean("pending:$k", true) else remove("pending:$k")
        }
    }

    private fun key(node: String, id: String) = "$node/$id"

    companion object {
        @Volatile private var shared: Drafts? = null

        fun of(context: Context): Drafts = shared ?: synchronized(this) {
            shared ?: Drafts(context.applicationContext.getSharedPreferences("drafts", Context.MODE_PRIVATE)).also { shared = it }
        }
    }
}

@Composable
internal fun rememberDrafts(): Drafts {
    val context = LocalContext.current
    return remember { Drafts.of(context) }
}
