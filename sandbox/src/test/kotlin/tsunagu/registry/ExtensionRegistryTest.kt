package tsunagu.registry

import java.io.File
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue
import tsunagu.loader.ContentType
import tsunagu.loader.LoadedExtension

class ExtensionRegistryTest {
    private class FakeSource(val marker: String) : AutoCloseable {
        var closed = false
        override fun close() {
            closed = true
        }
    }

    private fun registry(directory: File): ExtensionRegistry =
        ExtensionRegistry(directory).apply {
            extensionLoader = { file ->
                val source = FakeSource(file.readText())
                LoadedExtension(
                    packageName = "eu.example.sharedextension",
                    source = source,
                    classLoader = object : ClassLoader() {},
                    contentType = ContentType.MANGA,
                    sources = listOf(source),
                )
            }
        }

    @Test
    fun sameDeclaredPackageCanBeInstalledAndUnloadedByIndependentRuntimeIds() {
        val root = Files.createTempDirectory("extension-registry-runtime-ids").toFile()
        val extensionDirectory = File(root, "installed")
        val firstArtifact = File(root, "first.jar").apply { writeText("first") }
        val secondArtifact = File(root, "second.jar").apply { writeText("second") }
        val registry = registry(extensionDirectory)

        try {
            val firstID = registry.installAndUse(firstArtifact, "runtime-first") { it.runtimeId }
            val secondID = registry.installAndUse(secondArtifact, "runtime-second") { it.runtimeId }
            assertEquals("runtime-first", firstID)
            assertEquals("runtime-second", secondID)

            var firstSource: FakeSource? = null
            var secondSource: FakeSource? = null
            val firstLease = assertNotNull(registry.acquire("runtime-first"))
            firstLease.use { lease ->
                assertEquals("eu.example.sharedextension", lease.extension.packageName)
                assertEquals("runtime-first", lease.extension.runtimeId)
                firstSource = lease.extension.source as FakeSource
                assertEquals("first", firstSource!!.marker)
            }
            val secondLease = assertNotNull(registry.acquire("runtime-second"))
            secondLease.use { lease ->
                assertEquals("eu.example.sharedextension", lease.extension.packageName)
                assertEquals("runtime-second", lease.extension.runtimeId)
                secondSource = lease.extension.source as FakeSource
                assertEquals("second", secondSource!!.marker)
            }

            registry.uninstall("runtime-first")

            assertTrue(firstSource!!.closed, "uninstall should close only the selected runtime")
            assertFalse(secondSource!!.closed, "the other runtime sharing its package must stay alive")
            assertNull(registry.acquire("runtime-first"))
            val remainingLease = assertNotNull(registry.acquire("runtime-second"))
            remainingLease.use { lease ->
                assertEquals("second", (lease.extension.source as FakeSource).marker)
            }
        } finally {
            root.deleteRecursively()
        }
    }

    @Test
    fun loadAllIndexesArtifactsByRuntimeFilenameAndKeepsDuplicatePackagesSeparate() {
        val root = Files.createTempDirectory("extension-registry-startup-ids").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        File(extensionDirectory, "runtime-first.jar").writeText("first")
        File(extensionDirectory, "runtime-second.jar").writeText("second")
        val registry = registry(extensionDirectory)

        try {
            registry.loadAll()
            val firstLease = assertNotNull(registry.acquire("runtime-first"))
            firstLease.use { lease ->
                assertEquals("eu.example.sharedextension", lease.extension.packageName)
                assertEquals("first", (lease.extension.source as FakeSource).marker)
            }
            val secondLease = assertNotNull(registry.acquire("runtime-second"))
            secondLease.use { lease ->
                assertEquals("eu.example.sharedextension", lease.extension.packageName)
                assertEquals("second", (lease.extension.source as FakeSource).marker)
            }
        } finally {
            root.deleteRecursively()
        }
    }
}
