package dev.ironpark.mako.ui

import androidx.compose.runtime.Stable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.HostDraft
import dev.ironpark.mako.v2.HostQueued
import dev.ironpark.mako.v2.HostState
import dev.ironpark.mako.v2.LiveBlock

/** A session's conversation as its host has it: the latest messages, and what streams of the reply after them. */
internal data class HostedChat(val chat: Chat, val live: List<LiveBlock>)

/**
 * HostedSession is what a session's host tells of it, each part observed
 * for itself: a reply streaming in changes [conversation] and nothing that
 * reads the draft or the queue.
 */
@Stable
internal class HostedSession {
    /** The host's state as last told, which the changes after it apply to. */
    var state: HostState? = null
        private set

    /** Whether the host's state is known: it is while a broken subscription is made again. */
    var known by mutableStateOf(false)
        private set
    var draft by mutableStateOf<HostDraft?>(null)
        private set
    var queue by mutableStateOf<List<HostQueued>>(emptyList())
        private set

    /** The conversation while the host is followed, null while it is not, or could not read it. */
    var conversation by mutableStateOf<HostedChat?>(null)
        private set

    /** Takes the host's next state, or with null forgets the one it had. */
    fun take(next: HostState?) {
        state = next
        known = next != null
        draft = next?.takeIf { it.hasDraft() }?.draft
        queue = next?.queue?.itemsList.orEmpty()
        conversation = next?.takeIf { it.hasChat() }?.let { HostedChat(it.chat, it.live.blocksList) }
    }

    /** Says that the subscription ended: what the host has next is not told until it is made again. */
    fun unfollowed() {
        conversation = null
    }
}
