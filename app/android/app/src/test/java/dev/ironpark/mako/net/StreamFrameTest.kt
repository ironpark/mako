package dev.ironpark.mako.net

import dev.ironpark.mako.v2.ChatLive
import dev.ironpark.mako.v2.Error
import dev.ironpark.mako.v2.LiveBlock
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.DataInputStream
import java.io.DataOutputStream

class StreamFrameTest {
    private fun frameBytes(header: Int, payload: ByteArray): DataInputStream {
        val out = ByteArrayOutputStream()
        DataOutputStream(out).apply {
            writeInt(header)
            write(payload)
            flush()
        }
        return DataInputStream(ByteArrayInputStream(out.toByteArray()))
    }

    @Test
    fun readsPlainFrame() {
        val env = envelope {
            chatLive = ChatLive.newBuilder()
                .setLogged(true)
                .addBlocks(LiveBlock.newBuilder().setIndex(0).setText("hello"))
                .build()
        }
        val bytes = env.toByteArray()
        val got = Stream.readFrame(frameBytes(bytes.size, bytes)) {
            throw AssertionError("decompress must not be called for plain frames")
        }
        assertEquals(env, got)
    }

    @Test
    fun readsPackedFrameViaDecompressor() {
        val env = envelope {
            chatLive = ChatLive.newBuilder()
                .setLogged(false)
                .addBlocks(LiveBlock.newBuilder().setIndex(1).setText("compressed payload"))
                .build()
        }
        val plain = env.toByteArray()
        val fakeCompressed = plain.reversedArray()
        var called = false
        val got = Stream.readFrame(frameBytes(fakeCompressed.size or Stream.PACKED_BIT, fakeCompressed)) { raw ->
            called = true
            raw.reversedArray()
        }
        assertTrue(called)
        assertEquals(env, got)
    }

    @Test
    fun packedErrorFrameThrowsMakoExceptionWithCode() {
        val env = envelope {
            error = Error.newBuilder().setCode(MakoException.NOT_TAKEN).setMessage("refused").build()
        }
        val plain = env.toByteArray()
        val fakeCompressed = plain.reversedArray()
        try {
            Stream.readFrame(frameBytes(fakeCompressed.size or Stream.PACKED_BIT, fakeCompressed)) { it.reversedArray() }
            fail("expected MakoException")
        } catch (e: MakoException) {
            assertEquals("refused", e.message)
            assertEquals(MakoException.NOT_TAKEN, e.code)
        }
    }

    @Test
    fun rejectsStreamedBitOnUnpackedStream() {
        try {
            Stream.readFrame(frameBytes(16 or Stream.STREAMED_BIT, ByteArray(16))) { it }
            fail("expected MakoException")
        } catch (e: MakoException) {
            assertTrue(e.message.orEmpty().contains("streamed"))
        }
    }

    @Test
    fun rejectsFrameExceedingMaxFrameSize() {
        val tooLarge = Stream.MAX_FRAME + 1
        try {
            Stream.readFrame(frameBytes(tooLarge, ByteArray(0))) { it }
            fail("expected MakoException")
        } catch (e: MakoException) {
            assertTrue(e.message.orEmpty().contains("frame of"))
        }
    }

    @Test
    fun wrapsDecompressorFailureAsMakoException() {
        try {
            Stream.readFrame(frameBytes(4 or Stream.PACKED_BIT, byteArrayOf(1, 2, 3, 4))) {
                throw IllegalArgumentException("bad zstd")
            }
            fail("expected MakoException")
        } catch (e: MakoException) {
            assertTrue(e.message.orEmpty().contains("bad zstd"))
        }
    }
}
