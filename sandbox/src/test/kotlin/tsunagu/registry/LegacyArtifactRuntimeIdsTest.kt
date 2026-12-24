package tsunagu.registry

import java.io.File
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class LegacyArtifactRuntimeIdsTest {
    @Test
    fun acceptsOnlyUniquePackageAndRuntimeMappings() {
        val directory = Files.createTempDirectory("legacy-artifact-map").toFile()
        val mapFile = File(directory, "legacy.map").apply {
            writeText(
                listOf(
                    "reader.one\text-1",
                    "reader.two\text-2",
                    "invalid/id\text-3",
                    "reader.bad\truntime-3",
                    "reader.duplicate\text-4",
                    "reader.duplicate\text-5",
                    "reader.duplicate\text-6",
                    "reader.runtime-one\text-10",
                    "reader.runtime-two\text-10",
                    "malformed-record",
                ).joinToString("\n"),
            )
        }

        try {
            assertEquals(
                mapOf("reader.one" to "ext-1", "reader.two" to "ext-2"),
                readLegacyArtifactRuntimeIds(mapFile),
            )
        } finally {
            directory.deleteRecursively()
        }
    }

    @Test
    fun acceptsCanonicalPersistedUuidV4AliasesAndRejectsMalformedUuids() {
        val directory = Files.createTempDirectory("legacy-artifact-uuid-map").toFile()
        val mapFile = File(directory, "legacy.map").apply {
            writeText(
                listOf(
                    "reader.uuid\\t8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa",
                    "reader.bad-version\\t8b24a6af-3d2e-1a43-8d2d-28f9b9b2edaa",
                    "reader.bad-variant\\t8b24a6af-3d2e-4a43-0d2d-28f9b9b2edaa",
                    "reader.bad-format\\t8b24a6af3d2e4a438d2d28f9b9b2edaa",
                    "reader.duplicate-a\\t8b24a6af-3d2e-4a43-8d2d-28f9b9b2edab",
                    "reader.duplicate-b\\t8b24a6af-3d2e-4a43-8d2d-28f9b9b2edab",
                ).joinToString("\\n"),
            )
        }

        try {
            assertEquals(
                mapOf("reader.uuid" to "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"),
                readLegacyArtifactRuntimeIds(mapFile),
            )
        } finally {
            directory.deleteRecursively()
        }
    }

    @Test
    fun missingMapDoesNotProduceAliases() {
        assertTrue(readLegacyArtifactRuntimeIds(null).isEmpty())
        assertTrue(readLegacyArtifactRuntimeIds(File("missing-legacy-map")).isEmpty())
    }
}
