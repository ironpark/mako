package dev.ironpark.mako.util

import org.junit.Assert.assertEquals
import org.junit.Test

class RemotePathsTest {
    @Test fun baseNameExtractsFinalSegmentAcrossSeparators() {
        assertEquals("main.go", baseName("/work/app/src/main.go"))
        assertEquals("app", baseName("/work/app/"))
        assertEquals("main.go", baseName("C:\\work\\src\\main.go"))
        assertEquals("work", baseName("C:\\work\\"))
        assertEquals("README.md", baseName("README.md"))
        assertEquals("", baseName("/"))
        assertEquals("", baseName(""))
    }

    @Test fun pathsUseTheRemoteComputersSeparators() {
        assertEquals("/work/app/src/main.go", remoteJoin("/work/app/", "src/main.go"))
        assertEquals("/file", remoteJoin("/", "file"))
        assertEquals("C:\\work\\src\\main.go", remoteJoin("C:\\work", "src/main.go"))
        assertEquals("C:\\", remoteParent("C:\\work"))
        assertEquals("/", remoteParent("/work"))
        assertEquals("/", remoteParent("/"))
        assertEquals("C:\\", remoteParent("C:\\"))
        assertEquals("/work", remoteParent("/work/app/"))
        assertEquals("relative", remoteParent("relative"))
    }

    @Test fun projectPrefixesMustEndAtAPathBoundary() {
        assertEquals("src/a.go", relativeRemote("/work/app/", "/work/app/src/a.go"))
        assertEquals("", relativeRemote("/work/app", "/work/app"))
        assertEquals("/work/apple/a.go", relativeRemote("/work/app", "/work/apple/a.go"))
        assertEquals("src/a.go", relativeRemote("C:\\work", "C:\\work\\src\\a.go"))
        assertEquals("file", relativeRemote("/", "/file"))
    }
}
