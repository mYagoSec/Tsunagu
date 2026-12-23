package tsunagu.loader

import java.nio.file.Files
import java.nio.file.Path
import javax.tools.ToolProvider
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotSame

class ChildFirstURLClassLoaderTest {
    @Test
    fun `separate loaders isolate the same extension class name`() {
        val root = Files.createTempDirectory("tsunagu-classloader-isolation")
        val firstClasses = compileFixture(root.resolve("first"), "first")
        val secondClasses = compileFixture(root.resolve("second"), "second")
        val firstLoader = ChildFirstURLClassLoader(arrayOf(firstClasses.toUri().toURL()), javaClass.classLoader)
        val secondLoader = ChildFirstURLClassLoader(arrayOf(secondClasses.toUri().toURL()), javaClass.classLoader)

        try {
            val className = "fixture.duplicate.ExtensionMarker"
            val firstClass = firstLoader.loadClass(className)
            val secondClass = secondLoader.loadClass(className)

            assertNotSame(firstClass, secondClass, "each extension must get its own class definition")
            assertEquals("first", firstClass.getDeclaredConstructor().newInstance().let {
                firstClass.getMethod("version").invoke(it)
            })
            assertEquals("second", secondClass.getDeclaredConstructor().newInstance().let {
                secondClass.getMethod("version").invoke(it)
            })
        } finally {
            firstLoader.close()
            secondLoader.close()
            root.toFile().deleteRecursively()
        }
    }

    private fun compileFixture(root: Path, version: String): Path {
        val sourceDir = root.resolve("src/fixture/duplicate")
        val classesDir = root.resolve("classes")
        Files.createDirectories(sourceDir)
        Files.createDirectories(classesDir)
        val source = sourceDir.resolve("ExtensionMarker.java")
        Files.writeString(
            source,
            """
            package fixture.duplicate;
            public final class ExtensionMarker {
                public String version() { return "$version"; }
            }
            """.trimIndent(),
        )

        val compiler = ToolProvider.getSystemJavaCompiler()
            ?: error("A JDK compiler is required for this classloader isolation test")
        val exitCode = compiler.run(
            null,
            null,
            null,
            "-proc:none",
            "-d",
            classesDir.toString(),
            source.toString(),
        )
        check(exitCode == 0) { "Could not compile fixture class $source" }
        return classesDir
    }
}
