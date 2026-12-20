package tsunagu.grpc

import eu.kanade.tachiyomi.animesource.model.SAnime
import eu.kanade.tachiyomi.animesource.model.SEpisode
import eu.kanade.tachiyomi.source.model.SChapter
import eu.kanade.tachiyomi.source.model.SManga
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import java.nio.file.Files
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertSame
import kotlin.test.assertNull

class EntryModelCacheTest {
    private fun chapter(series: String) = SChapter.create().apply {
        url = "chapter-92"
        name = "Chapter 92"
        memo = JsonObject(mapOf("mangaPath" to JsonPrimitive(series)))
    }

    // LHTranslation-style: the same bare chapter url in two series, told apart only by memo.
    @Test
    fun sameChapterUrlInTwoSeriesStaysApart() {
        MemoStore.baseDir = Files.createTempDirectory("memo").toFile().also { it.deleteOnExit() }
        val a = chapter("/manga/a/")
        val b = chapter("/manga/b/")
        EntryModelCache.putChapter("lh", "/manga/a/", a)
        EntryModelCache.putChapter("lh", "/manga/b/", b)

        assertSame(a, EntryModelCache.getChapter("lh", "/manga/a/", "chapter-92"))
        assertSame(b, EntryModelCache.getChapter("lh", "/manga/b/", "chapter-92"))
        assertEquals(a.memo, EntryModelCache.chapterMemo("lh", "/manga/a/", "chapter-92"))
        assertEquals(b.memo, EntryModelCache.chapterMemo("lh", "/manga/b/", "chapter-92"))
    }
    @Test
    fun clearExtensionDropsTransientModelsAndAllSourceVariantsButKeepsOtherExtensions() {
        MemoStore.baseDir = Files.createTempDirectory("memo-clear").toFile().also { it.deleteOnExit() }
        val extensionId = "cache-cleanup"
        val manga = SManga.create().apply { url = "/manga"; title = "Manga" }
        val anime = SAnime.create().apply { url = "/anime"; title = "Anime" }
        val chapter = chapter("/manga/")
        val episode = SEpisode.create().apply { url = "episode-7"; name = "Episode 7" }
        val variantManga = SManga.create().apply { url = "/variant"; title = "Variant" }
        val otherManga = SManga.create().apply { url = "/other"; title = "Other" }

        EntryModelCache.putManga(extensionId, manga)
        EntryModelCache.putAnime(extensionId, anime)
        EntryModelCache.putChapter(extensionId, "/manga/", chapter)
        EntryModelCache.putEpisode(extensionId, "/anime/", episode)
        EntryModelCache.putManga("$extensionId@17", variantManga)
        EntryModelCache.putManga("$extensionId-other", otherManga)

        EntryModelCache.clearExtension(extensionId)

        assertNull(EntryModelCache.getManga(extensionId, "/manga"))
        assertNull(EntryModelCache.getAnime(extensionId, "/anime"))
        assertNull(EntryModelCache.getChapter(extensionId, "/manga/", "chapter-92"))
        assertNull(EntryModelCache.getEpisode(extensionId, "/anime/", "episode-7"))
        assertNull(EntryModelCache.getManga("$extensionId@17", "/variant"))
        assertSame(otherManga, EntryModelCache.getManga("$extensionId-other", "/other"))
        assertEquals(chapter.memo, EntryModelCache.chapterMemo(extensionId, "/manga/", "chapter-92"))
    }

}
