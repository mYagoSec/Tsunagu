package tsunagu.loader

import java.io.IOException
import java.net.URLClassLoader
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertSame
import kotlin.test.assertFailsWith

class ExtensionLoaderLifecycleTest {
    private class TrackingClassLoader(
        private val closeFailure: IOException? = null,
    ) : URLClassLoader(emptyArray()) {
        var closeCount = 0

        override fun close() {
            closeCount++
            if (closeFailure != null) throw closeFailure
            super.close()
        }
    }

    @Test
    fun failedLoadClosesClassLoaderAndPreservesOriginalFailure() {
        val classLoader = TrackingClassLoader()
        val expected = IllegalStateException("extension constructor failed")

        val thrown = assertFailsWith<IllegalStateException> {
            withClassLoaderCleanup(classLoader) {
                throw expected
            }
        }

        assertSame(expected, thrown)
        assertEquals(1, classLoader.closeCount)
    }

    @Test
    fun successfulLoadKeepsClassLoaderOpen() {
        val classLoader = TrackingClassLoader()

        val result = withClassLoaderCleanup(classLoader) { "loaded" }

        assertEquals("loaded", result)
        assertEquals(0, classLoader.closeCount)
        classLoader.close()
    }

    @Test
    fun closeFailureDoesNotReplaceOriginalLoadFailure() {
        val classLoader = TrackingClassLoader(IOException("close failed"))
        val expected = IllegalArgumentException("invalid extension factory")

        val thrown = assertFailsWith<IllegalArgumentException> {
            withClassLoaderCleanup(classLoader) {
                throw expected
            }
        }

        assertSame(expected, thrown)
        assertEquals(1, classLoader.closeCount)
    }
}
