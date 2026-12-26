package tsunagu.registry

import java.io.File
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNotSame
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
    fun loadAllKeepsByteIdenticalArtifactsWithTheSamePackageInSeparateRuntimes() {
        val root = Files.createTempDirectory("extension-registry-startup-ids").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        val identicalBytes = "same APK payload".toByteArray()
        File(extensionDirectory, "runtime-first.jar").writeBytes(identicalBytes)
        File(extensionDirectory, "runtime-second.jar").writeBytes(identicalBytes)
        val registry = registry(extensionDirectory)

        try {
            registry.loadAll()
            var firstSource: FakeSource? = null
            var firstClassLoader: ClassLoader? = null
            val firstLease = assertNotNull(registry.acquire("runtime-first"))
            firstLease.use { lease ->
                assertEquals("eu.example.sharedextension", lease.extension.packageName)
                assertEquals("runtime-first", lease.extension.runtimeId)
                firstSource = lease.extension.source as FakeSource
                firstClassLoader = lease.extension.classLoader
                assertEquals("same APK payload", firstSource!!.marker)
            }

            var secondSource: FakeSource? = null
            var secondClassLoader: ClassLoader? = null
            val secondLease = assertNotNull(registry.acquire("runtime-second"))
            secondLease.use { lease ->
                assertEquals("eu.example.sharedextension", lease.extension.packageName)
                assertEquals("runtime-second", lease.extension.runtimeId)
                secondSource = lease.extension.source as FakeSource
                secondClassLoader = lease.extension.classLoader
                assertEquals("same APK payload", secondSource!!.marker)
            }

            assertNotSame(firstSource, secondSource, "identical artifacts must not share source instances")
            assertNotSame(firstClassLoader, secondClassLoader, "identical artifacts must not share classloaders")
            assertTrue(firstSource!!.closed.not())
            assertTrue(secondSource!!.closed.not())
        } finally {
            root.deleteRecursively()
        }
    }

    @Test
    fun updatingOneRuntimeDoesNotCloseOrReplaceAnotherWithTheSamePackage() {
        val root = Files.createTempDirectory("extension-registry-update-isolation").toFile()
        val extensionDirectory = File(root, "installed")
        val firstV1 = File(root, "first-v1.jar").apply { writeText("first-v1") }
        val firstV2 = File(root, "first-v2.jar").apply { writeText("first-v2") }
        val secondArtifact = File(root, "second.jar").apply { writeText("second") }
        val registry = registry(extensionDirectory)

        try {
            registry.installAndUse(firstV1, "runtime-first") { it.runtimeId }
            registry.installAndUse(secondArtifact, "runtime-second") { it.runtimeId }

            var firstSource: FakeSource? = null
            var secondSource: FakeSource? = null
            var secondClassLoader: ClassLoader? = null
            registry.acquire("runtime-first")!!.use { lease ->
                firstSource = lease.extension.source as FakeSource
            }
            registry.acquire("runtime-second")!!.use { lease ->
                secondSource = lease.extension.source as FakeSource
                secondClassLoader = lease.extension.classLoader
            }

            var updatedSource: FakeSource? = null
            var updatedClassLoader: ClassLoader? = null
            val updatedRuntime = registry.installAndUse(firstV2, "runtime-first") { extension ->
                updatedSource = extension.source as FakeSource
                updatedClassLoader = extension.classLoader
                extension.runtimeId
            }

            assertEquals("runtime-first", updatedRuntime)
            assertEquals("first-v2", updatedSource!!.marker)
            assertTrue(firstSource!!.closed, "updating runtime-first should close its old source")
            assertTrue(secondSource!!.closed.not(), "updating runtime-first must not close runtime-second")
            assertNotSame(secondClassLoader, updatedClassLoader)

            assertEquals("first-v2", File(extensionDirectory, "runtime-first.jar").readText())
            assertEquals("second", File(extensionDirectory, "runtime-second.jar").readText())
            registry.acquire("runtime-second")!!.use { lease ->
                assertSameSourceMarker("second", lease.extension.source)
                assertEquals("runtime-second", lease.extension.runtimeId)
            }

            registry.uninstall("runtime-first")
            assertTrue(updatedSource!!.closed, "uninstall should close the updated runtime")
            assertTrue(secondSource!!.closed.not(), "uninstall must leave the other runtime alive")
            assertNull(registry.acquire("runtime-first"))
            registry.acquire("runtime-second")!!.use { lease ->
                assertSameSourceMarker("second", lease.extension.source)
            }
        } finally {
            root.deleteRecursively()
        }
    }


    @Test
    fun legacySideloadMigrationPreservesFilesWhenDeclaredIdCollidesWithRuntimeId() {
        val root = Files.createTempDirectory("extension-registry-legacy-sideload-collision").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        val runtimeFile = File(extensionDirectory, "ext-7.js").apply { writeText("runtime-artifact") }
        val collidingLegacyFile = File(extensionDirectory, "sideload-100.js").apply { writeText("legacy-collision") }
        val migratableLegacyFile = File(extensionDirectory, "sideload-200.js").apply { writeText("legacy-free") }
        val unknownLegacyFile = File(extensionDirectory, "sideload-300.js").apply { writeText("legacy-unknown") }
        val registry = ExtensionRegistry(
            extensionDirectory,
            novelEnabled = true,
            legacyRuntimeIdsByPackage = mapOf("ext-7" to "ext-7", "legacy-plugin" to "ext-9"),
        ).apply {
            extensionPackageName = { file ->
                when (file.name) {
                    "sideload-100.js" -> "ext-7"
                    "sideload-200.js" -> "legacy-plugin"
                    "sideload-300.js" -> "unknown-plugin"
                    else -> error("unexpected legacy fixture: ${file.name}")
                }
            }
            extensionLoader = { file ->
                val source = FakeSource(file.readText())
                LoadedExtension(
                    packageName = "eu.example.sharedextension",
                    source = source,
                    classLoader = object : ClassLoader() {},
                    contentType = ContentType.NOVEL,
                    sources = listOf(source),
                )
            }
        }

        try {
            registry.loadAll()

            assertTrue(runtimeFile.isFile, "the existing runtime artifact must remain")
            assertEquals("runtime-artifact", runtimeFile.readText())
            assertTrue(collidingLegacyFile.isFile, "a colliding legacy file must not be deleted")
            assertEquals("legacy-collision", collidingLegacyFile.readText())
            assertFalse(migratableLegacyFile.exists(), "a uniquely mapped legacy file should migrate")
            assertEquals("legacy-free", File(extensionDirectory, "ext-9.js").readText())
            assertTrue(unknownLegacyFile.isFile, "an artifact without a database mapping must remain under its legacy name")
            assertEquals("legacy-unknown", unknownLegacyFile.readText())

            fun marker(runtimeId: String): String {
                val lease = assertNotNull(registry.acquire(runtimeId), "runtime $runtimeId should remain independently loadable")
                return lease.use { (it.extension.source as FakeSource).marker }
            }

            assertEquals("runtime-artifact", marker("ext-7"))
            assertEquals("legacy-collision", marker("sideload-100"))
            assertEquals("legacy-free", marker("ext-9"))
            assertEquals("legacy-unknown", marker("sideload-300"))
        } finally {
            root.deleteRecursively()
        }
    }


    @Test
    fun duplicatePhysicalLegacyCandidatesArePreservedWithoutGuessing() {
        val root = Files.createTempDirectory("extension-registry-legacy-ambiguous").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        val first = File(extensionDirectory, "sideload-100.js").apply { writeText("legacy-first") }
        val second = File(extensionDirectory, "sideload-200.js").apply { writeText("legacy-second") }
        val registry = ExtensionRegistry(
            extensionDirectory,
            novelEnabled = true,
            legacyRuntimeIdsByPackage = mapOf("shared.legacy" to "ext-42"),
        ).apply {
            extensionPackageName = { "shared.legacy" }
            extensionLoader = { file ->
                val source = FakeSource(file.readText())
                LoadedExtension(
                    packageName = "shared.legacy",
                    source = source,
                    classLoader = object : ClassLoader() {},
                    contentType = ContentType.NOVEL,
                    sources = listOf(source),
                )
            }
        }

        try {
            registry.loadAll()

            assertTrue(first.isFile, "first ambiguous legacy candidate must remain")
            assertTrue(second.isFile, "second ambiguous legacy candidate must remain")
            assertFalse(File(extensionDirectory, "ext-42.js").exists(), "ambiguous candidates must not be assigned")
            assertEquals("legacy-first", registry.acquire("sideload-100")!!.use { (it.extension.source as FakeSource).marker })
            assertEquals("legacy-second", registry.acquire("sideload-200")!!.use { (it.extension.source as FakeSource).marker })
        } finally {
            root.deleteRecursively()
        }
    }

    @Test
    fun packageNamedApkMigratesOnlyAfterMetadataConfirmation() {
        val root = Files.createTempDirectory("extension-registry-legacy-apk").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        val legacyApk = File(extensionDirectory, "legacy.reader.apk").apply { writeText("apk-payload") }
        val registry = ExtensionRegistry(
            extensionDirectory,
            legacyRuntimeIdsByPackage = mapOf("legacy.reader" to "ext-42"),
        ).apply {
            extensionPackageName = { file ->
                if (file.name == "legacy.reader.apk") "legacy.reader" else "unexpected"
            }
            extensionLoader = { file ->
                val source = FakeSource(file.readText())
                LoadedExtension(
                    packageName = "legacy.reader",
                    source = source,
                    classLoader = object : ClassLoader() {},
                    contentType = ContentType.MANGA,
                    sources = listOf(source),
                )
            }
        }

        try {
            registry.loadAll()

            assertFalse(legacyApk.exists(), "confirmed unique APK should be renamed")
            assertEquals("apk-payload", File(extensionDirectory, "ext-42.apk").readText())
            val lease = assertNotNull(registry.acquire("ext-42"))
            assertEquals("apk-payload", lease.use { (it.extension.source as FakeSource).marker })
        } finally {
            root.deleteRecursively()
        }
    }

    @Test
    fun apkAndSideloadWithSameDeclaredPackageRemainUnassigned() {
        val root = Files.createTempDirectory("extension-registry-legacy-mixed-candidates").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        val legacyApk = File(extensionDirectory, "legacy.reader.apk").apply { writeText("apk-payload") }
        val legacySideload = File(extensionDirectory, "sideload-300.js").apply { writeText("js-payload") }
        val registry = ExtensionRegistry(
            extensionDirectory,
            novelEnabled = true,
            legacyRuntimeIdsByPackage = mapOf("legacy.reader" to "ext-42"),
        ).apply {
            extensionPackageName = { file ->
                when (file.name) {
                    "legacy.reader.apk", "sideload-300.js" -> "legacy.reader"
                    else -> error("unexpected candidate ${file.name}")
                }
            }
            extensionLoader = { file ->
                val source = FakeSource(file.readText())
                LoadedExtension(
                    packageName = "legacy.reader",
                    source = source,
                    classLoader = object : ClassLoader() {},
                    contentType = if (file.extension == "js") ContentType.NOVEL else ContentType.MANGA,
                    sources = listOf(source),
                )
            }
        }

        try {
            registry.loadAll()

            assertTrue(legacyApk.isFile, "APK candidate must remain when another physical candidate exists")
            assertTrue(legacySideload.isFile, "JS candidate must remain when another physical candidate exists")
            assertFalse(File(extensionDirectory, "ext-42.apk").exists())
            assertFalse(File(extensionDirectory, "ext-42.js").exists())
            assertEquals("apk-payload", registry.acquire("legacy.reader")!!.use { (it.extension.source as FakeSource).marker })
            assertEquals("js-payload", registry.acquire("sideload-300")!!.use { (it.extension.source as FakeSource).marker })
        } finally {
            root.deleteRecursively()
        }
    }

 
    @Test
    fun artifactWithAnotherFormatAlreadyUsingRuntimeIdIsPreserved() {
        val root = Files.createTempDirectory("extension-registry-legacy-cross-format").toFile()
        val extensionDirectory = File(root, "installed").apply { mkdirs() }
        val occupied = File(extensionDirectory, "ext-42.apk").apply { writeText("runtime-apk") }
        val legacy = File(extensionDirectory, "sideload-100.js").apply { writeText("legacy-js") }
        val registry = ExtensionRegistry(
            extensionDirectory,
            novelEnabled = true,
            legacyRuntimeIdsByPackage = mapOf("reader.cross" to "ext-42"),
        ).apply {
            extensionPackageName = { "reader.cross" }
            extensionLoader = { file ->
                val source = FakeSource(file.readText())
                LoadedExtension(
                    packageName = "reader.cross",
                    source = source,
                    classLoader = object : ClassLoader() {},
                    contentType = ContentType.NOVEL,
                    sources = listOf(source),
                )
            }
        }

        try {
            registry.loadAll()

            assertTrue(occupied.isFile)
            assertTrue(legacy.isFile, "legacy JS must remain when a different artifact format owns the runtime ID")
            assertFalse(File(extensionDirectory, "ext-42.js").exists())
            assertEquals("runtime-apk", registry.acquire("ext-42")!!.use { (it.extension.source as FakeSource).marker })
            assertEquals("legacy-js", registry.acquire("sideload-100")!!.use { (it.extension.source as FakeSource).marker })
        } finally {
            root.deleteRecursively()
        }
    }

    private fun assertSameSourceMarker(expected: String, source: Any) {
        assertEquals(expected, (source as FakeSource).marker)
    }
}
