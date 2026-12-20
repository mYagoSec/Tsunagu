package tsunagu.grpc

import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import java.io.File
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull
import kotlin.test.assertTrue

class MemoStoreTest {
    private fun memo(id: Int) = JsonObject(mapOf("id" to JsonPrimitive(id)))

    private fun freshDir(): File = Files.createTempDirectory("memo").toFile().also { it.deleteOnExit() }

    @Test
    fun survivesRestart() {
        val first = freshDir()
        MemoStore.baseDir = first
        MemoStore.put("ext", "chapter", "/c/1", memo(1))
        MemoStore.put("ext", "chapter", "/c/1", memo(2))
        MemoStore.put("ext", "manga", "/c/1", memo(3))
        MemoStore.put("ext", "chapter", "/c/2", JsonObject(emptyMap())) // empty memos aren't stored

        // A restarted sandbox reads the same file with nothing in memory.
        val restarted = freshDir()
        File(first, "ext.jsonl").copyTo(File(restarted, "ext.jsonl"))
        MemoStore.baseDir = restarted
        assertEquals(memo(2), MemoStore.get("ext", "chapter", "/c/1"))
        assertEquals(memo(3), MemoStore.get("ext", "manga", "/c/1"))
        assertNull(MemoStore.get("ext", "chapter", "/c/2"))
        assertNull(MemoStore.get("other", "chapter", "/c/1"))
    }

    @Test
    fun compactsSupersededLines() {
        val dir = freshDir()
        MemoStore.baseDir = dir
        repeat(300) { MemoStore.put("ext", "chapter", "/c/1", memo(it)) }

        val restarted = freshDir()
        val file = File(restarted, "ext.jsonl")
        File(dir, "ext.jsonl").copyTo(file)
        MemoStore.baseDir = restarted
        assertEquals(memo(299), MemoStore.get("ext", "chapter", "/c/1"))
        assertEquals(1, file.readLines().size)
    }

    @Test
    fun clearExtensionDropsOnlyMemoryCacheAndReloadsPersistentFile() {
        val dir = freshDir()
        MemoStore.baseDir = dir
        MemoStore.put("ext", "chapter", "/c/1", memo(1))
        val file = File(dir, "ext.jsonl")
        assertEquals(memo(1), MemoStore.get("ext", "chapter", "/c/1"))

        MemoStore.clearExtension("ext")

        assertTrue(file.isFile)
        file.writeText("""{"k":"chapter","u":"/c/1","m":{"id":2}}""" + "\n")
        assertEquals(memo(2), MemoStore.get("ext", "chapter", "/c/1"))
        assertTrue(file.isFile)
    }

    @Test
    fun clearExtensionAlsoDropsSourceVariantCachesButNotSimilarNamespaces() {
        val dir = freshDir()
        MemoStore.baseDir = dir
        MemoStore.put("ext", "chapter", "/base", memo(1))
        MemoStore.put("ext@17", "chapter", "/variant", memo(2))
        MemoStore.put("ext-other", "chapter", "/other", memo(3))

        val baseFile = File(dir, "ext.jsonl")
        val variantFile = File(dir, "ext@17.jsonl")
        val otherFile = File(dir, "ext-other.jsonl")
        assertEquals(memo(1), MemoStore.get("ext", "chapter", "/base"))
        assertEquals(memo(2), MemoStore.get("ext@17", "chapter", "/variant"))
        assertEquals(memo(3), MemoStore.get("ext-other", "chapter", "/other"))

        MemoStore.clearExtension("ext")

        assertTrue(baseFile.isFile)
        assertTrue(variantFile.isFile)
        assertTrue(otherFile.isFile)
        variantFile.writeText("""{"k":"chapter","u":"/variant","m":{"id":4}}""" + "\n")
        assertEquals(memo(4), MemoStore.get("ext@17", "chapter", "/variant"))
        assertEquals(memo(3), MemoStore.get("ext-other", "chapter", "/other"))
    }

}
