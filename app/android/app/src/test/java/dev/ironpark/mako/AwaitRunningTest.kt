package dev.ironpark.mako

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.async
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.yield
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class AwaitRunningTest {
    private fun outcome(vararg states: Mesh.State): Result<Unit>? = runBlocking {
        val state = MutableStateFlow(states.first())
        val waiting = async(start = CoroutineStart.UNDISPATCHED) { runCatching { state.awaitRunning() } }
        for (s in states.drop(1)) {
            assertFalse("over before $s", waiting.isCompleted)
            state.value = s
            repeat(5) { yield() }
        }
        if (waiting.isCompleted) waiting.await() else null.also { waiting.cancel() }
    }

    @Test fun waitsForANodeStarting() {
        assertEquals(null, outcome(Mesh.State.Starting))
        assertEquals(Result.success(Unit), outcome(Mesh.State.Starting, Mesh.State.Running))
        assertEquals(Result.success(Unit), outcome(Mesh.State.Running))
    }

    @Test fun waitsForADisconnectedNodeToldToStart() {
        assertEquals(null, outcome(Mesh.State.Stopped))
        assertEquals(Result.success(Unit), outcome(Mesh.State.Stopped, Mesh.State.Starting, Mesh.State.Running))
    }

    @Test fun saysWhyThereIsNoNode() {
        assertEquals("no room", outcome(Mesh.State.Starting, Mesh.State.Failed("no room"))?.exceptionOrNull()?.message)
        // Disconnected as it starts, what waited is given up, not done once it is connected again.
        assertTrue(outcome(Mesh.State.Starting, Mesh.State.Stopped)?.exceptionOrNull() is CancellationException)
    }
}
