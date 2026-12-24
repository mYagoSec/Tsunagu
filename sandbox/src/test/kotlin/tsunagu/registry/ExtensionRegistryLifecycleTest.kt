package tsunagu.registry

import java.io.Closeable
import java.io.File
import java.nio.file.Files
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicReference
import tsunagu.loader.ContentType
import tsunagu.loader.LoadedExtension
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNull
import kotlin.test.assertSame
import kotlin.test.assertTrue

class ExtensionRegistryLifecycleTest {
    private class TrackingSource : AutoCloseable {
        @Volatile var closeCount = 0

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
    fun failedLazyLoadKeepsPendingArtifactAndRetriesForQueuedCallers() {
        val directory = Files.createTempDirectory("failed-extension-load-retry").toFile()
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
        pending[extensionId] = File(directory, "retry.jar")
        val loadAttempts = AtomicInteger()
        registry.extensionLoader = {
            if (loadAttempts.incrementAndGet() == 1) {
                throw IllegalStateException("temporary fixture load failure")
            }
            val source = TrackingSource()
            LoadedExtension(
                packageName = extensionId,
                source = source,
                classLoader = TrackingClassLoader(),
                contentType = ContentType.NOVEL,
                sources = listOf(source),
            )
        }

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

            val results = calls.map { call -> call.get(10, TimeUnit.SECONDS) }
            assertEquals(1, results.count { it == null }, "one request should observe the first failed load")
            assertEquals(workerCount * 2 - 1, results.count { it == extensionId })
            assertEquals(2, loadAttempts.get(), "the next queued request should retry and succeed")
            assertFalse(pending.containsKey(extensionId), "a successful retry removes the pending artifact")
            assertTrue(loadLocks.containsKey(extensionId), "the successful runtime keeps its shared load lock")
            assertFalse(accessGates.containsKey(extensionId), "all read leases should be released")
        } finally {
            start.countDown()
            executor.shutdownNow()
            directory.deleteRecursively()
        }
    }
    @Test
    fun failedExplicitInstallKeepsCopiedArtifactPendingForFirstUseRetry() {
        val root = Files.createTempDirectory("explicit-install-retry").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        val sourceFile = File(root, "incoming.jar").apply { writeText("extension-fixture") }
        val extensionId = "explicit.retry.extension"
        val registry = ExtensionRegistry(extensionDirectory)
        val loadAttempts = AtomicInteger()
        registry.extensionLoader = {
            if (loadAttempts.incrementAndGet() == 1) {
                throw IllegalStateException("temporary classloader failure")
            }
            val source = TrackingSource()
            LoadedExtension(
                packageName = extensionId,
                source = source,
                classLoader = TrackingClassLoader(),
                contentType = ContentType.NOVEL,
                sources = listOf(source),
            )
        }

        try {
            val firstFailure = runCatching {
                registry.installAndUse(sourceFile, extensionId) { it.packageName }
            }.exceptionOrNull()
            assertEquals("temporary classloader failure", firstFailure?.message)

            val installedArtifact = File(extensionDirectory, "$extensionId.jar")
            assertTrue(installedArtifact.isFile, "explicit install should keep the copied runtime artifact")

            val lease = registry.acquire(extensionId)
            assertTrue(lease != null, "the next first-use call should retry the retained artifact")
            lease!!.use { assertEquals(extensionId, it.extension.packageName) }
            assertEquals(2, loadAttempts.get(), "the first-use retry should perform exactly one second load")
        } finally {
            root.deleteRecursively()
        }
    }

    @Test
    fun uninstallWaitsForActiveLeaseBeforeClosingExtensionResources() {
        val directory = Files.createTempDirectory("leased-extension-uninstall").toFile()
        val registry = ExtensionRegistry(directory)
        val extensionId = "fixture.extension"
        val installedFile = File(directory, "$extensionId.jar").apply {
            writeText("installed extension fixture")
        }
        val source = TrackingSource()
        val classLoader = TrackingClassLoader()
        val extensionsField = ExtensionRegistry::class.java.getDeclaredField("extensions").apply { isAccessible = true }
        val gatesField = ExtensionRegistry::class.java.getDeclaredField("accessGates").apply { isAccessible = true }
        @Suppress("UNCHECKED_CAST")
        val extensions = extensionsField.get(registry) as ConcurrentHashMap<String, LoadedExtension>
        @Suppress("UNCHECKED_CAST")
        val accessGates = gatesField.get(registry) as ConcurrentHashMap<String, ExtensionAccessGate>
        extensions[extensionId] = LoadedExtension(
            packageName = extensionId,
            source = source,
            classLoader = classLoader,
            contentType = ContentType.NOVEL,
            sources = listOf(source),
        )

        val lease = registry.acquire(extensionId) ?: error("installed extension should be acquirable")
        val executor = Executors.newSingleThreadExecutor()
        val uninstallThread = AtomicReference<Thread?>()
        val uninstallStarted = CountDownLatch(1)
        val beforeUninstall = CountDownLatch(1)

        try {
            val uninstall = executor.submit {
                uninstallThread.set(Thread.currentThread())
                uninstallStarted.countDown()
                registry.uninstall(extensionId) {
                    beforeUninstall.countDown()
                }
            }

            assertTrue(uninstallStarted.await(5, TimeUnit.SECONDS))
            val worker = uninstallThread.get() ?: error("uninstall worker was not captured")
            val deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(5)
            while (worker.state != Thread.State.WAITING && System.nanoTime() < deadline) {
                Thread.yield()
            }
            assertEquals(
                Thread.State.WAITING,
                worker.state,
                "uninstall should be waiting for the active read lease",
            )
            assertFalse(
                beforeUninstall.await(100, TimeUnit.MILLISECONDS),
                "uninstall callback must not run while the extension is leased",
            )
            assertEquals(0, source.closeCount)
            assertEquals(0, classLoader.closeCount)
            assertTrue(installedFile.exists(), "installed file must remain until the lease is released")

            lease.close()
            uninstall.get(5, TimeUnit.SECONDS)

            assertEquals(1, source.closeCount)
            assertEquals(1, classLoader.closeCount)
            assertFalse(installedFile.exists(), "uninstall should delete the installed artifact")
            assertFalse(accessGates.containsKey(extensionId), "idle access gate should be evicted")
        } finally {
            lease.close()
            executor.shutdownNow()
            directory.deleteRecursively()
        }
    }

    @Test
    fun identicalArtifactKeepsLoadedExtensionWithoutEviction() {
        val directory = Files.createTempDirectory("identical-extension-install").toFile()
        val sourceDirectory = Files.createTempDirectory("identical-extension-source").toFile()
        val registry = ExtensionRegistry(directory)
        val extensionId = "fixture.extension"
        val payload = "identical extension artifact".toByteArray()
        File(directory, "$extensionId.jar").writeBytes(payload)
        val incomingFile = File(sourceDirectory, "$extensionId.jar").apply { writeBytes(payload) }
        val source = TrackingSource()
        val classLoader = TrackingClassLoader()
        val extensionsField = ExtensionRegistry::class.java.getDeclaredField("extensions").apply { isAccessible = true }
        val gatesField = ExtensionRegistry::class.java.getDeclaredField("accessGates").apply { isAccessible = true }
        @Suppress("UNCHECKED_CAST")
        val extensions = extensionsField.get(registry) as ConcurrentHashMap<String, LoadedExtension>
        @Suppress("UNCHECKED_CAST")
        val accessGates = gatesField.get(registry) as ConcurrentHashMap<String, ExtensionAccessGate>
        val loaded = LoadedExtension(
            packageName = extensionId,
            source = source,
            classLoader = classLoader,
            contentType = ContentType.NOVEL,
            sources = listOf(source),
        )
        extensions[extensionId] = loaded

        try {
            val result = registry.installAndUse(
                incomingFile,
                extensionId,
                beforeReplace = { error("identical artifact must not invalidate the loaded extension") },
            ) { it }

            assertSame(loaded, result)
            assertEquals(0, source.closeCount)
            assertEquals(0, classLoader.closeCount)
            assertTrue(File(directory, "$extensionId.jar").readBytes().contentEquals(payload))
            assertFalse(accessGates.containsKey(extensionId), "temporary exclusive gate should be evicted")
        } finally {
            registry.uninstall(extensionId)
            sourceDirectory.deleteRecursively()
            directory.deleteRecursively()
        }
    }

}
