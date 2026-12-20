package tsunagu.registry

import java.io.Closeable
import java.io.File
import java.nio.file.Files
import java.util.concurrent.ConcurrentHashMap
import tsunagu.loader.ContentType
import tsunagu.loader.LoadedExtension
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNull

class ExtensionRegistryLifecycleTest {
    private class TrackingSource : AutoCloseable {
        var closeCount = 0

        override fun close() {
            closeCount++
        }
    }

    private class TrackingClassLoader : ClassLoader(), Closeable {
        var closeCount = 0

        override fun close() {
            closeCount++
        }
    }

    @Test
    fun evictionClosesEveryDisposableSourceVariantAndItsClassLoader() {
        val preferred = TrackingSource()
        val otherLanguage = TrackingSource()
        val classLoader = TrackingClassLoader()
        val extension = LoadedExtension(
            packageName = "fixture.extension",
            source = preferred,
            classLoader = classLoader,
            contentType = ContentType.NOVEL,
            sources = listOf(preferred, otherLanguage),
        )

        closeLoadedExtension(extension)

        assertEquals(1, preferred.closeCount)
        assertEquals(1, otherLanguage.closeCount)
        assertEquals(1, classLoader.closeCount)
    }
    @Test
    fun failedLazyLoadReleasesItsLoadLockAndAccessGate() {
        val directory = Files.createTempDirectory("failed-extension-load").toFile()
        val registry = ExtensionRegistry(directory)
        val pendingField = ExtensionRegistry::class.java.getDeclaredField("pendingFiles").apply { isAccessible = true }
        val locksField = ExtensionRegistry::class.java.getDeclaredField("loadLocks").apply { isAccessible = true }
        val gatesField = ExtensionRegistry::class.java.getDeclaredField("accessGates").apply { isAccessible = true }
        @Suppress("UNCHECKED_CAST")
        val pending = pendingField.get(registry) as ConcurrentHashMap<String, File>
        @Suppress("UNCHECKED_CAST")
        val loadLocks = locksField.get(registry) as ConcurrentHashMap<String, Any>
        @Suppress("UNCHECKED_CAST")
        val accessGates = gatesField.get(registry) as ConcurrentHashMap<String, ExtensionAccessGate>

        pending["failed.extension"] = File(directory, "missing.jar")

        assertNull(registry.acquire("failed.extension"))
        assertFalse(pending.containsKey("failed.extension"))
        assertFalse(loadLocks.containsKey("failed.extension"))
        assertFalse(accessGates.containsKey("failed.extension"))

        directory.deleteRecursively()
    }

}
