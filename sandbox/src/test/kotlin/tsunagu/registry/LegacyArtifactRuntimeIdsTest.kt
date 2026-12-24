package tsunagu.registry

import java.io.File
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class LegacyArtifactRuntimeIdsTest {
    @Test
    fun acceptsOnlyUniquePackageToLocalRuntimeMappings() {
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
                    "reader.runtime-one\\text-10",\n                    "reader.runtime-two\\text-10",\n                    "malformed-record",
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
    fun missingMapDoesNotProduceAliases() {
        assertTrue(readLegacyArtifactRuntimeIds(null).isEmpty())
        assertTrue(readLegacyArtifactRuntimeIds(File("missing-legacy-map")).isEmpty())
    }
}
