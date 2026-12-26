package tsunagu.registry

import java.io.File
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class ExtensionRegistryContentTest {
    @Test
    fun sameSizedDifferentFilesAreNotConsideredCurrent() {
        val directory = Files.createTempDirectory("extension-content-files").toFile()
        try {
            val installed = File(directory, "installed.apk").apply {
                writeBytes("old payload".toByteArray())
            }
            val replacement = File(directory, "replacement.apk").apply {
                writeBytes("new payload".toByteArray())
            }
            val identicalCopy = File(directory, "identical.apk").apply {
                writeBytes("old payload".toByteArray())
            }

            assertEquals(installed.length(), replacement.length())
            assertTrue(hasSameExtensionContents(installed, installed))
            assertTrue(hasSameExtensionContents(installed, identicalCopy))
            assertFalse(hasSameExtensionContents(installed, replacement))
        } finally {
            directory.deleteRecursively()
        }
    }

    @Test
    fun downloadedBytesAreComparedByContentAndNotOnlyLength() {
        val directory = Files.createTempDirectory("extension-content-bytes").toFile()
        try {
            val installed = File(directory, "installed.apk").apply {
                writeBytes("old payload".toByteArray())
            }

            assertEquals(installed.length(), "new payload".toByteArray().size.toLong())
            assertTrue(hasSameExtensionContents(installed, "old payload".toByteArray()))
            assertFalse(hasSameExtensionContents(installed, "new payload".toByteArray()))
            assertFalse(hasSameExtensionContents(installed, "different length".toByteArray()))
        } finally {
            directory.deleteRecursively()
        }
    }
}
