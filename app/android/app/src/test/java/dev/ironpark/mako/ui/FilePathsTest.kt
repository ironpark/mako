package dev.ironpark.mako.ui

import org.junit.Assert.*
import org.junit.Test

class FilePathsTest {
    @Test fun fileSearchPrefersNamesAndHandlesCaseAndSpaces() {
        val paths = listOf("docs/old-main.txt", "src/main.go", "README.md", "Main Test.kt")
        assertEquals(listOf("src/main.go", "Main Test.kt", "docs/old-main.txt"), matchingFiles(paths, " MAIN "))
        assertEquals(listOf("Main Test.kt"), matchingFiles(paths, "main test"))
        assertTrue(imageFile("SCREENSHOT.PNG"))
        assertTrue(markdownFile("README.Markdown"))
        assertFalse(imageFile("icon.svg"))
    }
}
