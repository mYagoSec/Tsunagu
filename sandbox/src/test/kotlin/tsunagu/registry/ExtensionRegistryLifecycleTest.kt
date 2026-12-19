package tsunagu.registry

import java.io.Closeable
import tsunagu.loader.ContentType
import tsunagu.loader.LoadedExtension
import kotlin.test.Test
import kotlin.test.assertEquals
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
}
