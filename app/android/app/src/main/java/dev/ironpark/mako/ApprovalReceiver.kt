package dev.ironpark.mako

import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.widget.Toast
import androidx.core.app.NotificationManagerCompat
import dev.ironpark.mako.ui.KIND_PROJECT_MESSAGE
import dev.ironpark.mako.ui.KIND_PROJECT_START
import dev.ironpark.mako.ui.KIND_SECRET
import dev.ironpark.mako.v2.SessionInfo
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/**
 * ApprovalReceiver answers an approval from its notification. A secret is
 * never allowed from here, only denied: allowing one takes the secret,
 * typed into its card.
 */
class ApprovalReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val node = intent.getStringExtra(NODE) ?: return
        val id = intent.getStringExtra(SESSION) ?: return
        val decision = intent.getStringExtra(DECISION) ?: return
        val approval = intent.getStringExtra(APPROVAL) ?: return
        val app = context.mako
        // The kind as the notice was made, and as the session now holds
        // the approval, should the notice be older than the app's state.
        val held = app.mesh.session(id)?.approval?.takeIf { it.id == approval }?.kind.orEmpty()
        if (!answersFromNotice(decision, intent.getStringExtra(KIND).orEmpty(), held)) return
        val pending = goAsync()
        app.scope.launch {
            try {
                // Keep strictly below Android's ~10s BroadcastReceiver goAsync() ANR window.
                app.mesh.answer(node, id, approval, decision, withinMs = 8_000)
                NotificationManagerCompat.from(context).cancel(id, MeshService.AGENT_NOTICE_ID)
            } catch (e: Exception) {
                withContext(Dispatchers.Main) {
                    Toast.makeText(context, e.message, Toast.LENGTH_LONG).show()
                }
            } finally {
                pending.finish()
            }
        }
    }

    companion object {
        private const val NODE = "node"
        private const val SESSION = "session"
        private const val APPROVAL = "approval"
        private const val DECISION = "decision"
        private const val KIND = "kind"

        /**
         * Whether a notice's decision is answered: anything but allowing a
         * secret, as the notice's kind or the approval's held kind says.
         */
        internal fun answersFromNotice(decision: String, kind: String, heldKind: String): Boolean =
            decision != "allow" || (kind !in READ_FIRST && heldKind !in READ_FIRST)

        /** The kinds allowed in the app alone, where what is allowed can be read or typed. */
        private val READ_FIRST = setOf(KIND_SECRET, KIND_PROJECT_MESSAGE, KIND_PROJECT_START)

        fun intent(context: Context, s: SessionInfo, decision: String): PendingIntent =
            PendingIntent.getBroadcast(
                context, (s.id + decision).hashCode(),
                Intent(context, ApprovalReceiver::class.java)
                    .putExtra(NODE, s.nodeId)
                    .putExtra(SESSION, s.id)
                    .putExtra(APPROVAL, s.approval.id)
                    .putExtra(KIND, s.approval.kind)
                    .putExtra(DECISION, decision),
                PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
            )
    }
}
