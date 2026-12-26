package tsunagu.loader

import eu.kanade.tachiyomi.animesource.AnimeSource
import eu.kanade.tachiyomi.animesource.AnimeSourceFactory
import eu.kanade.tachiyomi.source.Source
import eu.kanade.tachiyomi.source.SourceFactory
import net.dongliu.apk.parser.ApkFile
import org.w3c.dom.Element
import org.w3c.dom.Node
import java.io.File
import java.util.zip.ZipFile
import tsunagu.novel.NovelPluginLoader
import javax.xml.parsers.DocumentBuilderFactory

internal data class LoadedExtension(
    val packageName: String,
    val source: Any,
    val classLoader: ClassLoader,
    val contentType: ContentType,
    // Factory extensions register one source per language. Keep all variants alive
    // under the same classloader so chapter/page requests can select the exact source ID.
    val sources: List<Any> = listOf(source),
    // Local ID used for registry, RPC routing, and isolated storage. The package
    // declared inside the APK remains packageName and may collide across repositories.
    val runtimeId: String = packageName,
) {
    fun forSourceId(sourceId: Long): LoadedExtension? {
        val match = sources.firstOrNull { sourceIdOf(it) == sourceId } ?: return null
        return copy(source = match)
    }

    private fun sourceIdOf(source: Any): Long = when (source) {
        is Source -> source.id
        is AnimeSource -> source.id
        else -> 0L
    }
}

class ExtensionLoadException(message: String) : Exception(message)

internal fun <T> withClassLoaderCleanup(
    classLoader: java.net.URLClassLoader,
    block: () -> T,
): T =
    try {
        block()
    } catch (failure: Throwable) {
        runCatching { classLoader.close() }
        throw failure
    }

// Preserve every language variant while keeping English (or the first source) as the
// backwards-compatible default for callers that still address an extension by package name.
private fun List<Source>.preferredLang(): Source? = find { it.lang.equals("en", ignoreCase = true) } ?: firstOrNull()
private fun List<AnimeSource>.preferredLang(): AnimeSource? = find { it.lang.equals("en", ignoreCase = true) } ?: firstOrNull()

object ExtensionLoader {
    private val SOURCE_CLASS_KEYS = listOf(
        "tachiyomi.extension.class",
        "tachiyomi.animeextension.class",
        "tachiyomi.novelextension.class", // Tsundoku-format novel extensions
    )

    fun peekPackageName(file: File): String {
        if (file.extension == "js") {
            val plugin = NovelPluginLoader.load(file)
            (plugin.source as? AutoCloseable)?.close()
            return plugin.packageName
        }
        if (file.extension == "jar") {
            ZipFile(file).use { zip ->
                val manifestEntry = zip.getEntry("AndroidManifest.xml")
                    ?: throw ExtensionLoadException("no AndroidManifest.xml inside jar ${file.name}")
                val dbFactory = DocumentBuilderFactory.newInstance()
                val dBuilder = dbFactory.newDocumentBuilder()
                val doc = zip.getInputStream(manifestEntry).use { dBuilder.parse(it) }
                return doc.documentElement.getAttribute("package")
            }
        }
        return ApkFile(file).use { apk -> apk.apkMeta.packageName }
    }

    internal fun load(file: File): LoadedExtension {
        if (file.extension == "js") {
            return NovelPluginLoader.load(file)
        }

        val className: String
        val packageName: String
        val jarFile: File

        if (file.extension == "jar") {
            ZipFile(file).use { zip ->
                val manifestEntry = zip.getEntry("AndroidManifest.xml")
                    ?: throw ExtensionLoadException("no AndroidManifest.xml inside jar ${file.name}")
                val dbFactory = DocumentBuilderFactory.newInstance()
                val dBuilder = dbFactory.newDocumentBuilder()
                val doc = zip.getInputStream(manifestEntry).use { dBuilder.parse(it) }

                packageName = doc.documentElement.getAttribute("package")

                className = sourceClassName(doc, packageName)
            }
            jarFile = file
        } else {
            val (apkPackageName, apkClassName) = ApkFile(file).use { apk ->
                val packageName = apk.apkMeta.packageName
                val dbFactory = DocumentBuilderFactory.newInstance()
                val dBuilder = dbFactory.newDocumentBuilder()
                val doc = apk.manifestXml.byteInputStream().use { dBuilder.parse(it) }
                packageName to sourceClassName(doc, packageName)
            }
            packageName = apkPackageName
            className = apkClassName
            jarFile = Dex2JarConverter.convert(file)
        }

        val classLoader = ChildFirstURLClassLoader(arrayOf(jarFile.toURI().toURL()), javaClass.classLoader)

        return withClassLoaderCleanup(classLoader) {
            val clazz = classLoader.loadClass(className)
            val instance = clazz.getDeclaredConstructor().newInstance()

            val sources: List<Any> = when (instance) {
                is Source -> listOf(instance)
                is SourceFactory -> {
                    val created = instance.createSources().distinctBy { it.id }
                    if (created.isEmpty()) throw ExtensionLoadException("$className is a SourceFactory but createSources() returned nothing")
                    created
                }
                is AnimeSource -> listOf(instance)
                is AnimeSourceFactory -> {
                    val created = instance.createSources().distinctBy { it.id }
                    if (created.isEmpty()) throw ExtensionLoadException("$className is an AnimeSourceFactory but createSources() returned nothing")
                    created
                }
                else -> throw ExtensionLoadException(
                    "$className does not implement eu.kanade.tachiyomi.source.Source, SourceFactory, " +
                        "eu.kanade.tachiyomi.animesource.AnimeSource, or AnimeSourceFactory " +
                        "(loaded as ${instance.javaClass.name} — check for a duplicate/stub definition " +
                        "of eu.kanade.tachiyomi.source.Source on the classpath)",
                )
            }

            val preferred = when (instance) {
                is SourceFactory -> (sources.filterIsInstance<Source>().preferredLang())
                is AnimeSourceFactory -> (sources.filterIsInstance<AnimeSource>().preferredLang())
                else -> sources.firstOrNull()
            } ?: throw ExtensionLoadException("$className did not register a supported source")

            // Keep the compatibility default deterministic while retaining every language variant.
            val orderedSources = listOf(preferred) + sources.filterNot { it === preferred }
            val contentType = ContentTypeClassifier.classify(preferred.javaClass)
                ?: throw ExtensionLoadException("could not classify content type for $className")

            LoadedExtension(packageName, preferred, classLoader, contentType, orderedSources)
        }
    }

    private fun sourceClassName(doc: org.w3c.dom.Document, packageName: String): String {
        val meta = SOURCE_CLASS_KEYS.firstNotNullOfOrNull { getManifestMetaData(doc, it) }
            ?: throw ExtensionLoadException("$packageName isn't an extension; it may be an app. Install an extension's own APK, or add its repository.")
        return meta.trim().let { if (it.startsWith(".")) packageName + it else it }
    }

    private fun getManifestMetaData(doc: org.w3c.dom.Document, key: String): String? {
        val appTag = doc.getElementsByTagName("application").item(0) ?: return null

        val children = appTag.childNodes
        for (i in 0 until children.length) {
            val node = children.item(i)
            if (node.nodeType != Node.ELEMENT_NODE) continue
            val element = node as Element
            if (element.tagName != "meta-data") continue

            val name = element.attributes.getNamedItem("android:name")?.nodeValue
            val value = element.attributes.getNamedItem("android:value")?.nodeValue
            if (name == key) return value
        }
        return null
    }

    private fun getManifestMetaData(apk: ApkFile, key: String): String? {
        val dbFactory = DocumentBuilderFactory.newInstance()
        val dBuilder = dbFactory.newDocumentBuilder()
        val doc = apk.manifestXml.byteInputStream().use { dBuilder.parse(it) }
        return getManifestMetaData(doc, key)
    }
}
