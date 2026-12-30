package dev.ironpark.mako.ui

import com.google.protobuf.Timestamp
import dev.ironpark.mako.HeldAnswer
import dev.ironpark.mako.v2.Approval
import dev.ironpark.mako.v2.JobProgress
import dev.ironpark.mako.v2.SessionInfo
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test
import kotlin.random.Random

class OverviewTest {
    private fun ts(s: Long) = Timestamp.newBuilder().setSeconds(s).build()

    private fun session(id: String, status: String = "idle", state: String = "running", unread: Boolean = false, asks: Boolean = false, at: Long = 1) =
        SessionInfo.newBuilder().setId(id).setNodeId("n").setStatus(status).setState(state).setAttentionSeq(if (unread) 2 else 0).setStartedAt(ts(at)).setStatusAt(ts(at))
            .apply { if (asks) setApproval(Approval.newBuilder().setId("a-$id").setSince(ts(at))) }.build()

    private fun held(s: SessionInfo) = HeldAnswer(s.nodeId, s.id, s.approval.id, allow = true)

    @Test fun whatWasAnsweredNoLongerWaitsAndWaitsAgainWhenTakenBack() {
        val s = session("s", status = "working", asks = true)
        assertEquals(listOf("s"), nowGroups(listOf(s), emptyList()).needs.map { it.id })
        val answered = nowGroups(listOf(s).answered(listOf(held(s))), emptyList())
        assertEquals(emptyList<String>(), answered.needs.map { it.id })
        assertEquals(listOf("s"), answered.working.map { it.id })
        // Another question of the same session is not the one that was answered.
        val next = s.toBuilder().setApproval(Approval.newBuilder().setId("other")).build()
        assertEquals(listOf("s"), nowGroups(listOf(next).answered(listOf(held(s))), emptyList()).needs.map { it.id })
    }

    @Test fun pinnedSessionsLeadThoseAtRest() {
        val rest = listOf(session("old", at = 1), session("new", at = 9), session("mid", at = 5))
        assertEquals(listOf("old", "new", "mid"), nowGroups(rest, listOf("old")).resting.map { it.id })
    }

    @Test fun everySessionIsInOneGroupAtMostAndOnlyTheExitedAndReadAreInNone() {
        val r = Random(3)
        repeat(2_000) {
            val all = List(r.nextInt(0, 12)) { i ->
                session("s$i", listOf("idle", "working", "waiting", "done", "error", "").random(r), listOf("running", "stopped", "exited").random(r), r.nextBoolean(), r.nextInt(4) == 0, r.nextLong(1, 50))
            }
            val g = nowGroups(all.answered(all.filter { it.hasApproval() && r.nextBoolean() }.map(::held)), all.map { it.id }.shuffled(r).take(2))
            val listed = (g.needs + g.working + g.ended + g.resting).map { it.id }
            assertEquals(listed.size, listed.toSet().size)
            val left = all.filter { it.id !in listed }
            assertEquals(emptyList<String>(), left.filter { it.state != "exited" || it.isUnread() }.map { it.id })
        }
    }

    @Test fun timeLeftIsSaidOnlyWhileItIsKnown() {
        fun job(left: Long, worked: Long = 0, done: Int = 1) = JobProgress.newBuilder().setTotal(4).setDone(done).setLeftMs(left).setWorkedMs(worked).build()
        assertEquals(5, job(300_000).minutesLeft())
        assertEquals(1, job(300_000, worked = 299_000).minutesLeft())
        assertNull(job(300_000, worked = 301_000).minutesLeft())
        assertNull(job(0).minutesLeft())
        assertNull(job(300_000, done = 4).minutesLeft())
    }
}
