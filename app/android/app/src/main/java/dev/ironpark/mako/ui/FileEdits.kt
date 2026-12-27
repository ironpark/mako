package dev.ironpark.mako.ui

import androidx.compose.runtime.mutableStateMapOf
import com.google.protobuf.ByteString
import com.google.protobuf.InvalidProtocolBufferException
import com.google.protobuf.Timestamp
import dev.ironpark.mako.net.ProjectFiles
import dev.ironpark.mako.v2.WriteFile
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Deferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import java.io.File
import java.io.IOException
import java.nio.file.Files
import java.nio.file.StandardCopyOption
import java.security.MessageDigest

/**
 * A file's text as it is being edited, and when the file had last changed
 * as the edit began: saving it over a later change is refused. The one
 * says nothing without the other, so they are kept as one.
 */
internal data class FileEdit(val text: String, val base: Timestamp)

/**
 * FileEdits keeps the edits of the computers' files past leaving their
 * screen and the app's end, each by its file's node and path, until it is
 * saved or discarded. An edit is kept in [dir] as the write it is to
 * become, which names its file and its base: one that does not read back
 * whole, or is another file's, is no edit. A file's text may be too large
 * for an activity's saved state, which has none of it.
 *
 * Its functions are the screen's, called on its thread; [scope] outlives it.
 */
internal class FileEdits(private val dir: File, private val scope: CoroutineScope) {
    private data class Key(val node: String, val path: String)

    private val edits = mutableStateMapOf<Key, FileEdit>()
    private val saving = mutableStateMapOf<Key, Boolean>()

    /** The files whose edit was looked for in [dir], once each: from then on [edits] knows better. */
    private val restored = HashMap<Key, Deferred<Unit>>()

    /** What [dir] holds, and the lock its files are written under. */
    private val kept = HashMap<Key, FileEdit>()
    private val writing = Mutex()

    operator fun get(node: String, path: String): FileEdit? = edits[Key(node, path)]

    fun saving(node: String, path: String): Boolean = Key(node, path) in saving

    /** Brings back the edit an earlier run of the app left; one is begun only after. */
    suspend fun restore(node: String, path: String) {
        val key = Key(node, path)
        restored.getOrPut(key) {
            scope.async(Dispatchers.IO) {
                writing.withLock {
                    val edit = read(key) ?: return@withLock
                    kept[key] = edit
                    edits[key] = edit
                }
            }
        }.await()
    }

    fun begin(node: String, path: String, text: String, base: Timestamp) = put(Key(node, path), FileEdit(text, base))

    fun type(node: String, path: String, text: String) {
        val key = Key(node, path)
        val edit = edits[key] ?: return
        if (key !in saving) put(key, edit.copy(text = text))
    }

    fun discard(node: String, path: String) = put(Key(node, path), null)

    /**
     * Writes the edit to its file, which ends it. A failure throws, as one
     * to a file changed since does, and the edit stays. The write goes on
     * when the screen that asked goes: cut short it could have reached the
     * file and left the edit, to be refused over its own change.
     */
    suspend fun save(files: ProjectFiles, path: String) {
        val key = Key(files.node, path)
        val edit = edits[key] ?: return
        if (saving.put(key, true) != null) return
        scope.async {
            try {
                files.writeText(path, edit.text, edit.base)
                put(key, null)
            } finally {
                saving.remove(key)
            }
        }.await()
    }

    private fun put(key: Key, edit: FileEdit?) {
        if (edit == null) edits.remove(key) else edits[key] = edit
        // Each writes the latest, so those that wait behind one find it written.
        scope.launch(Dispatchers.IO) { writing.withLock { keep(key) } }
    }

    private fun keep(key: Key) {
        val edit = edits[key]
        if (edit === kept[key]) return
        try {
            if (edit == null) {
                Files.deleteIfExists(fileOf(key).toPath())
                kept.remove(key)
            } else {
                write(key, edit)
                kept[key] = edit
            }
        } catch (_: IOException) {
            // Without room for it, the edit lasts as long as the app does.
        }
    }

    private fun write(key: Key, edit: FileEdit) {
        dir.mkdirs()
        val file = fileOf(key)
        val whole = File(dir, file.name + ".new")
        whole.writeBytes(
            WriteFile.newBuilder().setNodeId(key.node).setPath(key.path)
                .setData(ByteString.copyFromUtf8(edit.text)).setModTime(edit.base).build().toByteArray(),
        )
        Files.move(whole.toPath(), file.toPath(), StandardCopyOption.ATOMIC_MOVE, StandardCopyOption.REPLACE_EXISTING)
    }

    private fun read(key: Key): FileEdit? {
        val write = try {
            WriteFile.parseFrom(fileOf(key).readBytes())
        } catch (_: InvalidProtocolBufferException) {
            return null
        } catch (_: IOException) {
            return null
        }
        if (write.nodeId != key.node || write.path != key.path || !write.hasModTime()) return null
        return FileEdit(write.data.toStringUtf8(), write.modTime)
    }

    private fun fileOf(key: Key): File {
        val sum = MessageDigest.getInstance("SHA-256").digest("${key.node}\u0000${key.path}".toByteArray())
        return File(dir, sum.joinToString("") { "%02x".format(it) })
    }
}
