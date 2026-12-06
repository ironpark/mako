package dev.ironpark.mako.net

import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.HostChatPatch
import dev.ironpark.mako.v2.HostEvent
import dev.ironpark.mako.v2.HostState
import dev.ironpark.mako.v2.HostSubscribed

/**
 * Port of `protocol.HostChatPatch.Apply` (`internal/protocol/host.go`).
 * Applies [patch] onto [current] and returns the resulting [Chat], or null
 * when [patch] does not apply to [current] and the caller must resubscribe.
 */
fun applyHostChatPatch(current: Chat?, patch: HostChatPatch): Chat? {
    val out = Chat.newBuilder()
        .setSupported(patch.supported)
        .setConversation(patch.conversation)
        .setTruncated(patch.truncated)
        .setStart(patch.start)
        .addAllAgents(patch.agentsList)
    if (patch.hasUsage()) out.setUsage(patch.usage)
    if (patch.whole) {
        return out.addAllMessages(patch.messagesList).build()
    }
    if (current == null || current.conversation != patch.conversation) return null
    val old = current.messagesList
    val drop = patch.drop
    val keep = patch.keep
    if (drop < 0 || keep < 0 || drop > old.size || keep > old.size - drop) return null
    val merged = ArrayList<ChatMessage>(keep + patch.messagesCount)
    for (i in drop until drop + keep) merged += old[i]
    merged.addAll(patch.messagesList)
    return out.addAllMessages(merged).build()
}

/**
 * Port of `protocol.ApplyHostEvent` (`internal/protocol/host.go`).
 * Applies [event] in sequence order onto [state], returning the next [HostState]
 * or null if [event] does not apply cleanly (non-increasing seq or incompatible
 * chat patch), signaling that the subscriber should start over from seq 0.
 */
fun applyHostEvent(state: HostState, event: HostEvent): HostState? {
    if (event.seq <= state.seq) return null
    val builder = state.toBuilder().setSeq(event.seq)
    when (event.bodyCase) {
        HostEvent.BodyCase.INFO -> builder.setInfo(event.info)
        HostEvent.BodyCase.CHAT -> {
            val nextChat = applyHostChatPatch(if (state.hasChat()) state.chat else null, event.chat) ?: return null
            builder.setChat(nextChat)
        }
        HostEvent.BodyCase.LIVE -> builder.setLive(event.live)
        HostEvent.BodyCase.DRAFT -> builder.setDraft(event.draft)
        HostEvent.BodyCase.QUEUE -> builder.setQueue(event.queue)
        HostEvent.BodyCase.CLIENTS -> builder.setClients(event.clients)
        HostEvent.BodyCase.PROMPT,
        HostEvent.BodyCase.APPROVAL_ANSWERED,
        HostEvent.BodyCase.BODY_NOT_SET,
        null -> Unit
    }
    return builder.build()
}

/**
 * Applies a [HostSubscribed] frame (full snapshot or replay sequence) onto
 * [current], returning the updated [HostState] or null if replay failed and
 * the caller should reset to seq 0.
 */
fun applyHostSubscribed(current: HostState?, frame: HostSubscribed): HostState? {
    if (frame.hasState()) return frame.state
    var st = current ?: return null
    for (ev in frame.replayList) {
        st = applyHostEvent(st, ev) ?: return null
    }
    return st
}

/**
 * Tracks a single in-flight/retrying idempotent SessionAction payload so
 * transient network or timeout failures reuse the exact same `(client_id, client_seq)`
 * on retry, while explicit server refusals ([MakoException.NOT_TAKEN]) or edited
 * text allocate a fresh sequence number.
 */
internal class IdempotentAttempt(private val nextSeq: () -> Long) {
    private var lastText: String? = null
    private var lastSeq: Long = 0L

    fun seqFor(text: String): Long {
        if (lastText == text && lastSeq != 0L) return lastSeq
        val seq = nextSeq()
        lastText = text
        lastSeq = seq
        return seq
    }

    /**
     * Reports whether [text] matches the currently pinned attempt (in-flight,
     * transport-failed, or settled `DELIVERY_UNCERTAIN`) and must not be synced
     * back to the session host as a fresh unsent draft.
     */
    fun isPinned(text: String): Boolean = lastText == text && lastSeq != 0L

    fun onSuccess() {
        lastText = null
        lastSeq = 0L
    }

    fun onError(e: Throwable) {
        // Only an explicit refusal that changed nothing (NOT_TAKEN) releases
        // the pending attempt. DELIVERY_UNCERTAIN and transport errors keep
        // lastSeq pinned so re-tapping the same prompt cannot submit it twice.
        if (e is MakoException && e.code == MakoException.NOT_TAKEN) {
            lastText = null
            lastSeq = 0L
        }
    }
}
