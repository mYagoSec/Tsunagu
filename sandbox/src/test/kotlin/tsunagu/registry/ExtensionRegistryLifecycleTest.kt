package tsunagu.registry

import java.io.Closeable
import java.io.File
import java.nio.file.Files
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import tsunagu.loader.ContentType
import tsunagu.loader.LoadedExtension
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNull
import kotlin.test.assertTrue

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
    fun failedLazyLoadReleasesItsLockForAlreadyQueuedCallers() {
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

        val extensionId = "failed.extension"
        pending[extensionId] = File(directory, "missing.jar")

        val workerCount = 8
        val executor = Executors.newFixedThreadPool(workerCount)
        val ready = CountDownLatch(workerCount)
        val start = CountDownLatch(1)
        val workerThreads = ConcurrentHashMap.newKeySet<Thread>()
        val sharedLock = Any()
        loadLocks[extensionId] = sharedLock

        try {
            val calls = (0 until workerCount * 2).map {
                executor.submit<String?> {
                    val thread = Thread.currentThread()
                    if (workerThreads.add(thread)) ready.countDown()
                    check(start.await(10, TimeUnit.SECONDS)) { "test start barrier timed out" }
                    registry.acquire(extensionId)?.use { lease -> lease.extension.packageName }
                }
            }

            assertTrue(ready.await(10, TimeUnit.SECONDS), "workers did not reach the start barrier")

            // Hold the exact per-ID monitor until every worker has acquired its read
            // lease and is queued on the same lazy-load lock.
            synchronized(sharedLock) {
                start.countDown()
                val deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(10)
                while (
                    workerThreads.count { it.state == Thread.State.BLOCKED } < workerCount &&
                    System.nanoTime() < deadline
                ) {
                    Thread.yield()
                }
                assertEquals(
                    workerCount,
                    workerThreads.count { it.state == Thread.State.BLOCKED },
                    "all workers should be waiting on the same lazy-load monitor",
                )
            }

            calls.forEach { call ->
                assertNull(call.get(10, TimeUnit.SECONDS))
            }

            assertFalse(pending.containsKey(extensionId))
            assertFalse(loadLocks.containsKey(extensionId))
            assertFalse(accessGates.containsKey(extensionId))
        } finally {
            start.countDown()
            executor.shutdownNow()
            directory.deleteRecursively()
        }
    }
}
