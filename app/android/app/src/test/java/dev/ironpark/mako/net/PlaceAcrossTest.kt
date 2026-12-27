package dev.ironpark.mako.net

import com.google.protobuf.ByteString
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.Dir
import dev.ironpark.mako.v2.DirEntry
import dev.ironpark.mako.v2.File
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.SearchResult
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.io.IOException
import java.io.RandomAccessFile
import java.nio.file.Files
import java.nio.file.LinkOption
import java.nio.file.Path
import kotlin.io.path.createDirectories
import kotlin.io.path.isDirectory
import kotlin.io.path.isExecutable
import kotlin.io.path.isSymbolicLink
import kotlin.io.path.name
import kotlin.io.path.readBytes
import kotlin.io.path.readText
import kotlin.io.path.writeBytes
import kotlin.io.path.writeText

/** A node's files on this disk, listed and written as its daemon does: a link shows as what it leads to. */
private class DiskFiles(private val piece: Int = 1024) : ProjectFiles {
    /** Reads fail past here, as a file cut short, or a link lost, has it. */
    var endsAt = Long.MAX_VALUE

    override suspend fun list(path: String): Dir = Dir.newBuilder().setPath(path).addAllEntries(
        try {
            Files.list(Path.of(path)).use { all -> all.toList() }.sortedBy { it.name }
        } catch (e: IOException) {
            throw MakoException(e.toString())
        }.map { p ->
            DirEntry.newBuilder().setName(p.name).setDir(p.isDirectory()).setLink(p.isSymbolicLink())
                .setMode(if (p.isExecutable()) 0b111_101_101 else 0b100_100_100).build()
        },
    ).build()

    override suspend fun readPiece(path: String, offset: Long): File {
        val all = Path.of(path).readBytes()
        val end = minOf(all.size.toLong(), offset + piece, endsAt).toInt().coerceAtLeast(offset.toInt())
        return File.newBuilder().setData(ByteString.copyFrom(all, offset.toInt(), end - offset.toInt()))
            .setSize(all.size.toLong()).setTruncated(end < all.size).build()
    }

    override suspend fun writePiece(path: String, data: ByteString, offset: Long, mode: Int): File {
        val file = java.io.File(path)
        if (!file.canWrite()) throw MakoException("permission denied")
        RandomAccessFile(file, "rw").use {
            it.seek(offset)
            it.write(data.toByteArray())
        }
        if (offset == 0L && mode != 0) {
            file.setExecutable(mode and 0b001_000_000 != 0)
            file.setWritable(mode and 0b010_000_000 != 0)
        }
        return File.getDefaultInstance()
    }

    override suspend fun op(op: String, path: String, to: String): File {
        val p = Path.of(path)
        when (op) {
            FileOps.CREATE -> Files.createFile(p)
            FileOps.MKDIR -> Files.createDirectory(p)
            FileOps.DELETE -> if (p.isSymbolicLink()) Files.delete(p) else p.toFile().deleteRecursively()
            else -> error(op)
        }
        return File.getDefaultInstance()
    }

    override suspend fun read(path: String, image: Boolean, maxBytes: Long): File = error("read")
    override suspend fun search(root: String, query: String, names: Boolean): SearchResult = error("search")
    override suspend fun changes(root: String, worktrees: Boolean): GitChanges = error("changes")
    override suspend fun diff(root: String, path: String, from: String): Diff = error("diff")
}

class PlaceAcrossTest {
    @get:Rule val folder = TemporaryFolder()
    private val src by lazy { folder.root.toPath().resolve("src/app").createDirectories() }
    private val dst by lazy { folder.root.toPath().resolve("dst").createDirectories() }

    private fun clip(path: Path, cut: Boolean) = FileClip("n", path.toString(), path.isDirectory(), cut)
    private fun exists(path: Path) = Files.exists(path, LinkOption.NOFOLLOW_LINKS)

    private fun paste(path: Path, cut: Boolean, from: ProjectFiles = DiskFiles()) =
        runBlocking { placeAcross(clip(path, cut), from, DiskFiles(), dst.resolve(path.name).toString()) }

    @Test fun whatIsCutGoesOnceAllOfItIsCopied() {
        val large = ByteArray(5_000) { it.toByte() }
        src.resolve("sub").createDirectories()
        src.resolve("sub/large.bin").writeBytes(large)
        src.resolve("empty").writeText("")
        src.resolve("run.sh").writeText("#!/bin/sh")
        src.resolve("run.sh").toFile().setExecutable(true)
        assertEquals(emptyList<String>(), paste(src, cut = true))
        assertTrue(large.contentEquals(dst.resolve("app/sub/large.bin").readBytes()))
        assertEquals("", dst.resolve("app/empty").readText())
        assertTrue(dst.resolve("app/run.sh").isExecutable())
        assertTrue(!exists(src))
    }

    @Test fun linksAreLeftOutAndWhatHasThemStays() {
        val outside = folder.newFolder("outside").toPath()
        outside.resolve("secret").writeText("secret")
        src.resolve("sub").createDirectories()
        src.resolve("sub/a").writeText("a")
        Files.createSymbolicLink(src.resolve("sub/self"), src)
        Files.createSymbolicLink(src.resolve("out"), outside)
        Files.createSymbolicLink(src.resolve("secret"), outside.resolve("secret"))
        assertEquals(listOf("app/out", "app/secret", "app/sub/self"), paste(src, cut = true))
        val copied = Files.walk(dst).use { all -> all.map { dst.relativize(it).toString() }.toList() }.sorted()
        assertEquals(listOf("", "app", "app/sub", "app/sub/a"), copied)
        assertTrue(exists(src.resolve("sub/self")) && exists(src.resolve("sub/a")))

        // A link that is itself what was cut.
        assertEquals(listOf("out"), paste(src.resolve("out"), cut = true))
        assertTrue(!exists(dst.resolve("out")))
        assertTrue(exists(src.resolve("out")))
    }

    // A file read short was taken for one read to its end, and its source deleted.
    @Test fun aFileThatEndsEarlyIsNotTakenForWhole() {
        val file = src.resolve("large").apply { writeBytes(ByteArray(5_000)) }
        try {
            paste(file, cut = true, from = DiskFiles().apply { endsAt = 2_048 })
            fail("copied a part")
        } catch (e: IOException) {
            assertTrue(e.message, "2048 of 5000" in e.message.orEmpty())
        }
        assertEquals(5_000, file.readBytes().size)
    }
}
