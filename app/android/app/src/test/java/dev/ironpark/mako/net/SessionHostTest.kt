package dev.ironpark.mako.net

import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.ChatLive
import dev.ironpark.mako.v2.ChatMessage
import dev.ironpark.mako.v2.HostChatPatch
import dev.ironpark.mako.v2.HostClient
import dev.ironpark.mako.v2.HostClients
import dev.ironpark.mako.v2.HostDraft
import dev.ironpark.mako.v2.HostEvent
import dev.ironpark.mako.v2.HostQueue
import dev.ironpark.mako.v2.HostQueued
import dev.ironpark.mako.v2.HostState
import dev.ironpark.mako.v2.HostSubscribed
import dev.ironpark.mako.v2.LiveBlock
import dev.ironpark.mako.v2.SessionInfo
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class SessionHostTest {
    private fun msg(role: String, text: String) =
        ChatMessage.newBuilder().setRole(role).setText(text).build()

    @Test
    fun applyHostChatPatchHandlesWholeAndIncrementalPatches() {
        val whole = HostChatPatch.newBuilder()
            .setSupported(true)
            .setConversation("conv-1")
            .setWhole(true)
            .addMessages(msg("user", "hi"))
            .addMessages(msg("assistant", "hello"))
            .build()
        val c1 = applyHostChatPatch(null, whole)
        assertNotNull(c1)
        assertEquals(listOf("hi", "hello"), c1!!.messagesList.map { it.text })

        // Incremental: keep first 2, append 1.
        val inc = HostChatPatch.newBuilder()
            .setSupported(true)
            .setConversation("conv-1")
            .setDrop(0)
            .setKeep(2)
            .addMessages(msg("user", "next"))
            .build()
        val c2 = applyHostChatPatch(c1, inc)
        assertNotNull(c2)
        assertEquals(listOf("hi", "hello", "next"), c2!!.messagesList.map { it.text })

        // Drop oldest 1, keep 1, append 1.
        val trimmed = HostChatPatch.newBuilder()
            .setSupported(true)
            .setConversation("conv-1")
            .setDrop(1)
            .setKeep(1)
            .addMessages(msg("assistant", "reply"))
            .build()
        val c3 = applyHostChatPatch(c2, trimmed)
        assertNotNull(c3)
        assertEquals(listOf("hello", "reply"), c3!!.messagesList.map { it.text })

        // Mismatched conversation or out-of-bounds patch returns null.
        assertNull(applyHostChatPatch(c3, inc.toBuilder().setConversation("other").build()))
        assertNull(applyHostChatPatch(c3, inc.toBuilder().setDrop(1).setKeep(5).build()))
        assertNull(applyHostChatPatch(null, inc))
    }

    @Test
    fun applyHostEventEnforcesMonotonicSeqAndAppliesBodies() {
        val base = HostState.newBuilder()
            .setSeq(5)
            .setInfo(SessionInfo.newBuilder().setId("s1").setStatus("idle").build())
            .setChat(Chat.newBuilder().setConversation("c1").addMessages(msg("user", "a")).build())
            .build()

        // Non-increasing seq fails.
        assertNull(applyHostEvent(base, HostEvent.newBuilder().setSeq(5).build()))
        assertNull(applyHostEvent(base, HostEvent.newBuilder().setSeq(4).build()))

        // Draft update.
        val s6 = applyHostEvent(
            base,
            HostEvent.newBuilder()
                .setSeq(6)
                .setDraft(HostDraft.newBuilder().setText("work in progress").setClientId("desktop").build())
                .build(),
        )
        assertNotNull(s6)
        assertEquals(6L, s6!!.seq)
        assertEquals("work in progress", s6.draft.text)

        // Queue update.
        val s7 = applyHostEvent(
            s6,
            HostEvent.newBuilder()
                .setSeq(7)
                .setQueue(
                    HostQueue.newBuilder()
                        .addItems(HostQueued.newBuilder().setId("q1").setText("follow up").build())
                        .build(),
                )
                .build(),
        )
        assertNotNull(s7)
        assertEquals(1, s7!!.queue.itemsCount)
        assertEquals("follow up", s7.queue.getItems(0).text)

        // Live & Clients update.
        val s8 = applyHostEvent(
            s7,
            HostEvent.newBuilder()
                .setSeq(8)
                .setLive(ChatLive.newBuilder().addBlocks(LiveBlock.newBuilder().setKind("suggestion").setText("run tests").build()).build())
                .build(),
        )
        val s9 = applyHostEvent(
            s8!!,
            HostEvent.newBuilder()
                .setSeq(9)
                .setClients(
                    HostClients.newBuilder()
                        .addClients(HostClient.newBuilder().setId("c1").setName("Phone").build())
                        .addClients(HostClient.newBuilder().setId("c2").setName("Desktop").build())
                        .build(),
                )
                .build(),
        )
        assertEquals(1, s9!!.live.blocksCount)
        assertEquals(2, s9.clients.clientsCount)

        // Incompatible chat patch returns null.
        val badChat = HostEvent.newBuilder()
            .setSeq(10)
            .setChat(HostChatPatch.newBuilder().setConversation("wrong").setKeep(1).build())
            .build()
        assertNull(applyHostEvent(s9, badChat))
    }

    @Test
    fun applyHostSubscribedHandlesSnapshotAndReplay() {
        val snap = HostState.newBuilder()
            .setSeq(10)
            .setDraft(HostDraft.newBuilder().setText("initial").build())
            .build()
        val fromSnap = applyHostSubscribed(
            current = null,
            frame = HostSubscribed.newBuilder().setState(snap).build(),
        )
        assertEquals(snap, fromSnap)

        val replayed = applyHostSubscribed(
            current = fromSnap,
            frame = HostSubscribed.newBuilder()
                .addReplay(
                    HostEvent.newBuilder()
                        .setSeq(11)
                        .setDraft(HostDraft.newBuilder().setText("updated").build())
                        .build(),
                )
                .build(),
        )
        assertNotNull(replayed)
        assertEquals(11L, replayed!!.seq)
        assertEquals("updated", replayed.draft.text)

        // Replay without prior state returns null.
        assertNull(
            applyHostSubscribed(
                current = null,
                frame = HostSubscribed.newBuilder().build(),
            ),
        )
    }

    @Test
    fun idempotentAttemptReusesSeqAcrossTransientErrorsAndResetsOnSuccessOrNotTaken() {
        var counter = 100L
        val attempt = IdempotentAttempt { ++counter }

        val first = attempt.seqFor("deploy now")
        assertEquals(101L, first)
        assertTrue(attempt.isPinned("deploy now"))
        assertFalse(attempt.isPinned("other text"))

        // Transient IO/timeout failure keeps the same client_seq for retry and
        // stays pinned so draft sync cannot overwrite a cleared host draft.
        attempt.onError(java.io.IOException("connection reset"))
        assertTrue(attempt.isPinned("deploy now"))
        assertEquals(101L, attempt.seqFor("deploy now"))

        // Editing the prompt allocates a fresh client_seq.
        assertFalse(attempt.isPinned("deploy now --dry-run"))
        val edited = attempt.seqFor("deploy now --dry-run")
        assertEquals(102L, edited)
        assertTrue(attempt.isPinned("deploy now --dry-run"))

        // Explicit server refusal (CodeNotTaken) releases the pending attempt.
        attempt.onError(MakoException("session busy", MakoException.NOT_TAKEN))
        assertFalse(attempt.isPinned("deploy now --dry-run"))
        assertEquals(103L, attempt.seqFor("deploy now --dry-run"))

        // DeliveryUncertain MUST NOT release the pending attempt so re-tapping
        // the same text keeps the same client_seq and cannot submit twice,
        // and stays pinned to suppress stale SetDraft syncs.
        attempt.onError(MakoException("ack lost", MakoException.DELIVERY_UNCERTAIN))
        assertTrue(attempt.isPinned("deploy now --dry-run"))
        assertEquals(103L, attempt.seqFor("deploy now --dry-run"))

        // After success, sending identical text later allocates a fresh client_seq.
        attempt.onSuccess()
        assertFalse(attempt.isPinned("deploy now --dry-run"))
        assertEquals(104L, attempt.seqFor("deploy now --dry-run"))
    }
}
