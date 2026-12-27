package dev.ironpark.mako.net

import com.google.protobuf.ByteString
import com.google.protobuf.Timestamp
import dev.ironpark.mako.v2.Dir
import dev.ironpark.mako.v2.Diff
import dev.ironpark.mako.v2.DirEntry
import dev.ironpark.mako.v2.File
import dev.ironpark.mako.v2.FileOp
import dev.ironpark.mako.v2.GitChanges
import dev.ironpark.mako.v2.GitCommitInfo
import dev.ironpark.mako.v2.GitDiff
import dev.ironpark.mako.v2.GitHistory
import dev.ironpark.mako.v2.GitLog
import dev.ironpark.mako.v2.GitResult
import dev.ironpark.mako.v2.GitRun
import dev.ironpark.mako.v2.GitShow
import dev.ironpark.mako.v2.GitStatus
import dev.ironpark.mako.v2.ListDir
import dev.ironpark.mako.v2.ReadFile
import dev.ironpark.mako.v2.Search
import dev.ironpark.mako.v2.SearchResult
import dev.ironpark.mako.v2.WriteFile
import dev.ironpark.mako.util.baseName
import dev.ironpark.mako.util.remoteJoin
import dev.ironpark.mako.util.remoteParent
import kotlinx.coroutines.flow.MutableStateFlow
import java.io.IOException

/** Files belong to the session's computer; no phone filesystem paths are used. */
internal interface ProjectFiles {
    /** The node the files are on, "" where that is not known. */
    val node: String get() = ""
    suspend fun list(path: String): Dir
    suspend fun read(path: String, image: Boolean = false, maxBytes: Long = 256 * 1024L): File
    suspend fun readPiece(path: String, offset: Long): File
    suspend fun search(root: String, query: String, names: Boolean): SearchResult
    suspend fun changes(root: String, worktrees: Boolean = false): GitChanges
    suspend fun diff(root: String, path: String, from: String): Diff
    suspend fun diffCommit(root: String, path: String, from: String = "", commit: String = ""): Diff = diff(root, path, from)
    suspend fun gitLog(root: String, max: Long = 40L): GitHistory = throw UnsupportedOperationException()
    suspend fun gitShow(root: String, hash: String): GitCommitInfo = throw UnsupportedOperationException()
    suspend fun gitRun(req: GitRun): GitResult = throw UnsupportedOperationException()

    /** Replaces the file's text, unless it changed since [modTime], when it was read: MakoException.CHANGED. */
    suspend fun writeText(path: String, text: String, modTime: Timestamp): File = throw UnsupportedOperationException()

    /** Writes data at [offset] of the file at path, which is its length but for the first, which replaces it and sets its [mode]. */
    suspend fun writePiece(path: String, data: ByteString, offset: Long, mode: Int): File = throw UnsupportedOperationException()

    /** The file's size and when it last changed, its contents left out but a byte. */
    suspend fun stat(path: String): File = read(path)

    /** Makes ([FileOps.CREATE], [FileOps.MKDIR]), renames or deletes a file or folder. */
    suspend fun op(op: String, path: String, to: String = ""): File = throw UnsupportedOperationException()

    /**
     * Copies what [clip] holds into the folder dir under a name not taken
     * there, or with cut moves it; returns the links it left out, as
     * [placeAcross] does.
     */
    suspend fun paste(clip: FileClip, dir: String): List<String> = throw UnsupportedOperationException()
}

/** A file or folder copied or cut on a node, for Paste in any node's files. */
internal data class FileClip(val node: String, val path: String, val dir: Boolean, val cut: Boolean)

internal object FileOps {
    const val CREATE = "create"
    const val MKDIR = "mkdir"
    const val RENAME = "rename"
    const val DELETE = "delete"
    const val COPY = "copy"

    /** What was copied or cut last, for as long as the app runs. */
    val clip = MutableStateFlow<FileClip?>(null)

    /** name, or with a number before its extension, whichever taken does not hold. */
    fun freeName(name: String, taken: (String) -> Boolean): String {
        if (!taken(name)) return name
        val dot = name.lastIndexOf('.')
        val (stem, ext) = if (dot > 0) name.substring(0, dot) to name.substring(dot) else name to ""
        var i = 2
        while (true) {
            val next = "$stem $i$ext"
            if (!taken(next)) return next
            i++
        }
    }
}

/**
 * Copies what [clip] holds, of the node [from], to the new path [dst] on
 * another, [to]; with cut it then takes it away from where it was. Returns
 * the links it left out: while there are any, not all of it was copied, and
 * it stays.
 */
internal suspend fun placeAcross(clip: FileClip, from: ProjectFiles, to: ProjectFiles, dst: String): List<String> {
    // Its folder's list says whether it is a link; where that cannot be read, the clip says what it is.
    val name = baseName(clip.path)
    val listed = try {
        from.list(remoteParent(clip.path)).entriesList.firstOrNull { it.name == name }
    } catch (_: MakoException) {
        null
    }
    val left = copyAcross(from, clip.path, listed ?: DirEntry.newBuilder().setName(name).setDir(clip.dir).build(), to, dst)
    if (clip.cut && left.isEmpty()) from.op(FileOps.DELETE, clip.path)
    return left
}

/**
 * Copies [entry], at path of [from], and all a folder holds, to the new
 * path [dst] of [to], a piece at a time, keeping files' modes. A link is not
 * followed: what it leads to may be outside what is copied, or be a folder
 * it is itself in. Nor can it be made again, as no daemon says where one
 * leads; it is left out, and returned.
 */
private suspend fun copyAcross(from: ProjectFiles, path: String, entry: DirEntry, to: ProjectFiles, dst: String): List<String> {
    if (entry.link) return listOf(entry.name)
    if (entry.dir) {
        val entries = from.list(path).entriesList
        to.op(FileOps.MKDIR, dst)
        return entries.flatMap { e ->
            copyAcross(from, remoteJoin(path, e.name), e, to, remoteJoin(dst, e.name)).map { "${entry.name}/$it" }
        }
    }
    to.op(FileOps.CREATE, dst)
    // Writable, for the pieces after the first.
    val mode = if (entry.mode == 0) 0 else entry.mode or OWNER_WRITES
    var offset = 0L
    while (true) {
        val piece = from.readPiece(path, offset)
        if (piece.data.isEmpty) {
            if (piece.truncated) throw IOException("$path ended at $offset of ${piece.size} bytes")
            return emptyList()
        }
        to.writePiece(dst, piece.data, offset, mode)
        offset += piece.data.size()
        if (!piece.truncated) return emptyList()
    }
}

/** The Unix permission bit that lets a file's owner write it. */
private const val OWNER_WRITES = 128

/**
 * The files of node through the daemon; [copies] says whether a node's
 * daemon copies files itself, which one too old for it has come through.
 */
internal class NodeProjectFiles(
    private val daemon: Daemon,
    override val node: String,
    private val copies: () -> Boolean = { false },
) : ProjectFiles {
    override suspend fun list(path: String): Dir = daemon.call(envelope {
        listDir = ListDir.newBuilder().setNodeId(node).setPath(path).build()
    }).dir

    override suspend fun read(path: String, image: Boolean, maxBytes: Long): File = daemon.call(envelope {
        readFile = ReadFile.newBuilder().setNodeId(node).setPath(path).setMax(maxBytes).setImage(image).build()
    }).file

    override suspend fun readPiece(path: String, offset: Long): File = daemon.call(envelope {
        readFile = ReadFile.newBuilder().setNodeId(node).setPath(path).setOffset(offset).setRaw(true)
            .setMax(Daemon.STAGE_CHUNK.toLong()).build()
    }).file

    override suspend fun stat(path: String): File = daemon.call(envelope {
        readFile = ReadFile.newBuilder().setNodeId(node).setPath(path).setMax(1).build()
    }).file

    override suspend fun search(root: String, query: String, names: Boolean): SearchResult = daemon.call(envelope {
        search = Search.newBuilder().setNodeId(node).setRoot(root).setQuery(query).setFiles(names).build()
    }).searchResult

    override suspend fun changes(root: String, worktrees: Boolean): GitChanges = daemon.call(envelope {
        gitStatus = GitStatus.newBuilder().setNodeId(node).setPath(root).setWorktrees(worktrees).build()
    }).gitChanges

    override suspend fun diff(root: String, path: String, from: String): Diff = daemon.call(envelope {
        gitDiff = GitDiff.newBuilder().setNodeId(node).setRoot(root).setPath(path).setFrom(from).build()
    }).diff

    override suspend fun diffCommit(root: String, path: String, from: String, commit: String): Diff = daemon.call(envelope {
        gitDiff = GitDiff.newBuilder().setNodeId(node).setRoot(root).setPath(path).setFrom(from).setCommit(commit).build()
    }).diff

    override suspend fun gitLog(root: String, max: Long): GitHistory = daemon.call(envelope {
        gitLog = GitLog.newBuilder().setNodeId(node).setRoot(root).setMax(max).build()
    }).gitHistory

    override suspend fun gitShow(root: String, hash: String): GitCommitInfo = daemon.call(envelope {
        gitShow = GitShow.newBuilder().setNodeId(node).setRoot(root).setHash(hash).build()
    }).gitCommitInfo

    override suspend fun gitRun(req: GitRun): GitResult = daemon.call(envelope {
        gitRun = if (req.nodeId.isEmpty()) req.toBuilder().setNodeId(node).build() else req
    }, withinMs = 60_000).gitResult

    override suspend fun writeText(path: String, text: String, modTime: Timestamp): File {
        val raw = text.toByteArray(Charsets.UTF_8)
        var offset = 0
        var last: File = File.getDefaultInstance()
        do {
            val end = minOf(offset + Daemon.STAGE_CHUNK, raw.size)
            val b = WriteFile.newBuilder()
                .setNodeId(node)
                .setPath(path)
                .setData(ByteString.copyFrom(raw, offset, end - offset))
                .setOffset(offset.toLong())
            if (offset == 0) b.setModTime(modTime)
            last = daemon.call(envelope { writeFile = b.build() }).file
            offset = end
        } while (offset < raw.size)
        return last
    }

    override suspend fun writePiece(path: String, data: ByteString, offset: Long, mode: Int): File = daemon.call(envelope {
        writeFile = WriteFile.newBuilder().setNodeId(node).setPath(path).setData(data).setOffset(offset).setMode(mode).build()
    }).file

    override suspend fun op(op: String, path: String, to: String): File = daemon.call(envelope {
        fileOp = FileOp.newBuilder().setNodeId(node).setOp(op).setPath(path).setTo(to).build()
    }).file

    override suspend fun paste(clip: FileClip, dir: String): List<String> {
        val taken = list(dir).entriesList.mapTo(HashSet()) { it.name }
        val to = remoteJoin(dir, FileOps.freeName(baseName(clip.path)) { it in taken })
        when {
            clip.node == node && clip.cut -> op(FileOps.RENAME, clip.path, to)
            clip.node == node && copies() -> op(FileOps.COPY, clip.path, to)
            else -> return placeAcross(clip, NodeProjectFiles(daemon, clip.node), this, to)
        }
        return emptyList()
    }
}
