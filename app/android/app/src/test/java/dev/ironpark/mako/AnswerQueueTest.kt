package dev.ironpark.mako

import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.async
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.concurrent.ConcurrentLinkedQueue
import kotlin.concurrent.thread
import kotlin.random.Random

class AnswerQueueTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Unconfined)
    private var gate = CompletableDeferred<Unit>()
    private val sent = ConcurrentLinkedQueue<HeldAnswer>()

    @After fun end() = scope.cancel()

    private fun answer(id: String, allow: Boolean = true) = HeldAnswer("n", "s$id", "a$id", allow)
    private fun queue(send: suspend (HeldAnswer) -> Unit = { sent += it }) = AnswerQueue(scope, { gate.await() }, send)

    @Test fun nothingIsSentWhileAnAnswerIsHeld() {
        val q = queue()
        q.give(answer("1"))
        assertEquals(listOf("a1"), q.held.value.map { it.approval })
        assertTrue(sent.isEmpty())
        gate.complete(Unit)
        assertEquals(listOf("a1"), sent.map { it.approval })
        assertTrue(q.held.value.isEmpty())
    }

    @Test fun anAnswerTakenBackIsNeverSent() {
        val q = queue()
        q.give(answer("1"))
        q.give(answer("2"))
        assertTrue(q.undo(answer("1")))
        gate.complete(Unit)
        assertEquals(listOf("a2"), sent.map { it.approval })
    }

    @Test fun theFirstAnswerToAnApprovalStands() {
        val q = queue()
        q.give(answer("1", allow = false))
        q.give(answer("1", allow = true))
        gate.complete(Unit)
        assertEquals(listOf(false), sent.map { it.allow })
    }

    @Test fun anAnswerOnItsWayIsNotTakenBack() {
        val network = CompletableDeferred<Unit>()
        val q = queue { network.await(); sent += it }
        q.give(answer("1"))
        q.flush()
        assertTrue(q.held.value.single().sending)
        assertFalse(q.undo(q.held.value.single()))
        network.complete(Unit)
        assertEquals(1, sent.size)
    }

    @Test fun anAnswerTheComputerRefusesIsToldAndAsksAgain() = runBlocking {
        val q = queue { throw IllegalStateException("gone") }
        val failure = async(Dispatchers.Unconfined) { q.failed.first() }
        q.give(answer("1"))
        q.flush()
        assertEquals("gone", failure.await().second.message)
        assertTrue(q.held.value.isEmpty())
        // What it answered can be answered again.
        q.give(answer("1"))
        assertEquals(1, q.held.value.size)
    }

    /** Whatever the order in which answers are taken back, sent early and fall due, each goes once or was taken back. */
    @Test fun eachAnswerIsSentOnceOrTakenBack() {
        repeat(200) { seed ->
            val random = Random(seed)
            val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
            val due = List(8) { CompletableDeferred<Unit>() }
            val out = ConcurrentLinkedQueue<String>()
            var next = 0
            val q = AnswerQueue(scope, { due[synchronized(due) { next++ } % due.size].await() }) { out += it.approval }
            val given = List(8) { answer("$it") }
            given.forEach(q::give)
            val back = ConcurrentLinkedQueue<String>()
            val undoing = given.shuffled(random).take(4)
            val early = random.nextBoolean()
            val threads = listOf(
                thread { undoing.forEach { if (q.undo(it)) back += it.approval } },
                thread { due.shuffled(random).forEach { it.complete(Unit) } },
                thread { if (early) q.flush() },
            )
            threads.forEach { it.join() }
            runBlocking { q.held.first { it.isEmpty() } }
            assertEquals("seed $seed", given.map { it.approval }.sorted(), (out + back).sorted())
            scope.cancel()
        }
    }
}
