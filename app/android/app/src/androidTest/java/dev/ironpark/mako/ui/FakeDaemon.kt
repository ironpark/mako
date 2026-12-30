package dev.ironpark.mako.ui

import android.net.LocalServerSocket
import android.net.LocalSocket
import android.net.LocalSocketAddress
import androidx.test.platform.app.InstrumentationRegistry
import dev.ironpark.mako.Mesh
import dev.ironpark.mako.net.Daemon
import dev.ironpark.mako.net.Stream
import dev.ironpark.mako.net.envelope
import dev.ironpark.mako.v2.Chat
import dev.ironpark.mako.v2.Commands
import dev.ironpark.mako.v2.Envelope
import dev.ironpark.mako.v2.Node
import dev.ironpark.mako.v2.Nodes
import dev.ironpark.mako.v2.SessionInfo
import dev.ironpark.mako.v2.Sessions
import dev.ironpark.mako.v2.WorkspaceState
import dev.ironpark.mako.workspace.ShownWorkspace
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.runBlocking
import java.io.Closeable
import java.io.DataInputStream
import java.io.DataOutputStream
import java.io.File
import java.io.IOException
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicInteger

/**
 * FakeDaemon is a node on a socket of the test's, with [nodes], by default
 * one computer, "n", of [revision], and their [sessions], whose conversations [chat]
 * tells. It records what it is asked, and
 * [answer] says what it answers of what it does not know itself.
 */
internal class FakeDaemon(
    private val revision: Long = 40L,
    private val chat: (session: String) -> Chat = { Chat.newBuilder().setSupported(true).build() },
    private val answer: (Envelope, send: (Envelope) -> Unit) -> Unit = { _, _ -> },
) : Closeable {
    val asked = CopyOnWriteArrayList<Envelope>()
    /** How many attaches are open now. */
    val attached = AtomicInteger()
    @Volatile var sessions = emptyList<SessionInfo>()
    @Volatile var nodes: List<Node> = listOf(Node.newBuilder().setId("n").setName("n").setSource("peer").setRevision(revision).build())

    private val context = InstrumentationRegistry.getInstrumentation().targetContext
    private val path = File.createTempFile("fake", ".sock", context.cacheDir).apply { delete() }.path
    private val bound = LocalSocket().apply { bind(LocalSocketAddress(path, LocalSocketAddress.Namespace.FILESYSTEM)) }
    private val server = LocalServerSocket(bound.fileDescriptor)

    /** A mesh whose node this is, which knows what [refresh] last told it. */
    val mesh = Mesh(context, CoroutineScope(SupervisorJob() + Dispatchers.Main), MutableStateFlow(true)).also {
        Mesh::class.java.getDeclaredField("daemon").apply { isAccessible = true }.set(it, Daemon { path })
    }

    init {
        Thread {
            while (true) {
                val client = try { server.accept() } catch (_: IOException) { break }
                Thread { serve(client) }.start()
            }
        }.start()
    }

    private fun serve(client: LocalSocket) {
        val input = DataInputStream(client.inputStream)
        val output = DataOutputStream(client.outputStream)
        val send = { e: Envelope ->
            val bytes = e.toByteArray()
            synchronized(output) {
                output.writeInt(bytes.size)
                output.write(bytes)
                output.flush()
            }
        }
        var attach = false
        try {
            while (true) {
                val e = Stream.readFrame(input)
                if (!e.hasHello()) asked += e
                when {
                    e.hasHello() -> send(Envelope.getDefaultInstance())
                    e.hasListNodes() -> send(envelope {
                        nodes = Nodes.newBuilder().addAllNodes(this@FakeDaemon.nodes).build()
                    })
                    e.hasListSessions() -> send(envelope { sessions = Sessions.newBuilder().addAllSessions(this@FakeDaemon.sessions).build() })
                    e.hasReadChat() -> send(envelope { chat = this@FakeDaemon.chat(e.readChat.sessionId) })
                    e.hasListCommands() -> send(envelope { commands = Commands.getDefaultInstance() })
                    else -> {
                        if (e.hasAttach()) {
                            attach = true
                            attached.incrementAndGet()
                        }
                        answer(e, send)
                    }
                }
            }
        } catch (_: IOException) {
            // The app hung up.
        } finally {
            if (attach) attached.decrementAndGet()
            client.close()
        }
    }

    /** Has the mesh say what a watch of the node would have told it: that it runs, has loaded, and shows workspace. */
    fun runs(workspace: WorkspaceState = WorkspaceState.getDefaultInstance()) {
        fun <T> set(field: String, value: T) {
            @Suppress("UNCHECKED_CAST")
            (Mesh::class.java.getDeclaredField(field).apply { isAccessible = true }.get(mesh) as MutableStateFlow<T>).value = value
        }
        set("_state", Mesh.State.Running)
        set("_loaded", true)
        set("_workspace", ShownWorkspace(workspace, "n", editable = true))
    }

    fun refresh(vararg now: SessionInfo) {
        sessions = now.toList()
        runBlocking {
            mesh.refreshNodes()
            mesh.refreshSessions()
        }
    }

    override fun close() {
        server.close()
        bound.close()
        File(path).delete()
    }
}
