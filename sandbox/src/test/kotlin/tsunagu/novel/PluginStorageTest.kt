package tsunagu.novel

import java.io.File
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class PluginStorageTest {
    @Test
    fun clearingNamespaceLockPreservesPersistedValuesAndAllowsFutureWrites() {
        val previousBaseDir = PluginStorage.baseDir
        val directory = Files.createTempDirectory("plugin-storage-cleanup").toFile()
        val namespace = "storage-cleanup-test"

        try {
            PluginStorage.baseDir = directory
            PluginStorage.set(namespace, "token", "before-unload")
            val persistedFile = File(directory, "$namespace.json")
            assertTrue(persistedFile.isFile)

            PluginStorage.clearNamespace(namespace)

            assertEquals("before-unload", PluginStorage.get(namespace, "token"))
            assertTrue(persistedFile.isFile)

            PluginStorage.set(namespace, "token", "after-reload")
            assertEquals("after-reload", PluginStorage.get(namespace, "token"))
            assertTrue(persistedFile.isFile)
        } finally {
            PluginStorage.clearNamespace(namespace)
            PluginStorage.baseDir = previousBaseDir
            directory.deleteRecursively()
        }
    }
}
