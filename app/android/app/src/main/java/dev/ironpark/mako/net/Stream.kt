package dev.ironpark.mako.net

import android.net.LocalSocket
import android.net.LocalSocketAddress
import dev.ironpark.mako.BuildConfig
import dev.ironpark.mako.core.mobile.Mobile
import dev.ironpark.mako.v2.Envelope
import dev.ironpark.mako.v2.Hello
import java.io.BufferedInputStream
import java.io.BufferedOutputStream
import java.io.Closeable
import java.io.DataInputStream
import java.io.DataOutputStream
import java.io.IOException

/**
 * MakoException is a request the node refused, or a stream that broke;
 * code is the refusal's Error.code, for the app to act on, "" for none.
 */
class MakoException(message: String, val code: String = "") : IOException(message) {
    companion object {
        /**
         * The code of a watch of a plugin's block whose plugin the computer
         * does not have (protocol.CodeNoPlugin), which waiting does not mend.
         */
        const val NO_PLUGIN = "no_plugin"

        /**
         * The code of a WriteFile, or a RepoTrust that trusts a file,
         * refused because the file changed since it was read (protocol.CodeChanged).
         */
        const val CHANGED = "changed"

        /**
         * The code of a SessionAction refused by the session host without
         * changing anything (protocol.CodeNotTaken).
         */
        const val NOT_TAKEN = "not_taken"

        /**
         * The code of a SessionAction whose request left on the wire before
         * acknowledgment was lost or timed out (protocol.CodeDeliveryUncertain).
         * Callers must treat it as settled without resetting idempotency state.
         */
        const val DELIVERY_UNCERTAIN = "delivery_uncertain"
    }
}

/**
 * Stream is one connection to the node's socket, greeted: it carries
 * frames, each an [Envelope] after its length as a big-endian uint32, as
 * docs/protocol.md says. Closing it ends the request it carries, or the
 * attach or watch it turned into.
 */
class Stream private constructor(private val socket: LocalSocket) : Closeable {
    private val input = DataInputStream(BufferedInputStream(socket.inputStream))
    private val output = DataOutputStream(BufferedOutputStream(socket.outputStream))

    /** Sets the socket's read/write timeout in milliseconds (0 disables it). */
    fun setTimeout(timeoutMs: Int) {
        runCatching { socket.soTimeout = timeoutMs.coerceAtLeast(0) }
    }

    fun send(env: Envelope) {
        val bytes = env.toByteArray()
        synchronized(output) {
            output.writeInt(bytes.size)
            output.write(bytes)
            output.flush()
        }
    }

    /** Receives a frame (plain or zstd-packed); an error frame is thrown, as the node's refusal. */
    fun recv(): Envelope = readFrame(input)

    /**
     * The stream's bytes as they are, for a stream a tunnel turned into a
     * connection: what is read already, past the last frame, comes first.
     */
    val rawInput: java.io.InputStream get() = input
    val rawOutput: java.io.OutputStream get() = output

    /** Says no more is sent, while what comes back is still read. */
    fun shutdownOutput() {
        runCatching { output.flush() }
        runCatching { socket.shutdownOutput() }
    }

    override fun close() {
        // Shutting the input down wakes a read blocked on it, which closing
        // alone does not.
        runCatching { socket.shutdownInput() }
        runCatching { socket.close() }
    }

    companion object {
        /** A frame is at most this long (protocol.MaxFrameSize). */
        const val MAX_FRAME = 8 shl 20

        /** Header flag marking a single zstd-compressed envelope (protocol.packedBit). */
        internal const val PACKED_BIT = 1 shl 31

        /** Header flag marking a streamed zstd envelope (protocol.streamedBit). */
        internal const val STREAMED_BIT = 1 shl 30

        /** Handshake timeout for local daemon Hello/Welcome exchange. */
        const val HANDSHAKE_TIMEOUT_MS = 10_000

        /**
         * Reads one protocol frame from [input], transparently decompressing
         * zstd-packed frames ([PACKED_BIT]) via [decompress].
         */
        internal fun readFrame(
            input: DataInputStream,
            decompress: (ByteArray) -> ByteArray = Mobile::decompressFrame,
        ): Envelope {
            val header = input.readInt()
            if ((header and STREAMED_BIT) != 0) {
                throw MakoException("frame: streamed on a stream that did not ask for it")
            }
            val packed = (header and PACKED_BIT) != 0
            val n = header and (PACKED_BIT or STREAMED_BIT).inv()
            if (n < 0 || n > MAX_FRAME) throw MakoException("a frame of $n bytes")
            val raw = ByteArray(n)
            input.readFully(raw)
            val payload = if (packed) {
                try {
                    decompress(raw)
                } catch (e: Exception) {
                    throw MakoException("frame: ${e.message ?: "decompress failed"}")
                }
            } else {
                raw
            }
            val env = Envelope.parseFrom(payload)
            if (env.hasError()) throw MakoException(env.error.message, env.error.code)
            return env
        }

        /** Opens a stream to the node listening on the socket at path. */
        fun open(path: String, handshakeTimeoutMs: Int = HANDSHAKE_TIMEOUT_MS): Stream {
            val socket = LocalSocket()
            try {
                socket.connect(LocalSocketAddress(path, LocalSocketAddress.Namespace.FILESYSTEM))
                if (handshakeTimeoutMs > 0) {
                    socket.soTimeout = handshakeTimeoutMs
                }
            } catch (e: IOException) {
                runCatching { socket.close() }
                throw e
            }
            val s = Stream(socket)
            try {
                s.send(envelope {
                    hello = Hello.newBuilder().setName("mako-android").setVersion(BuildConfig.VERSION_NAME).build()
                })
                s.recv() // its welcome
                s.setTimeout(0)
            } catch (e: Throwable) {
                s.close()
                throw e
            }
            return s
        }
    }
}

/**
 * Builds an [Envelope]; set one body on it, as `hello = …`. Kotlin reaches
 * the builder's setters as properties.
 */
inline fun envelope(build: Envelope.Builder.() -> Unit): Envelope = Envelope.newBuilder().apply(build).build()
