package tsunagu.registry

import okhttp3.OkHttpClient
import okhttp3.Request
import tsunagu.loader.ExtensionLoader
import tsunagu.loader.LoadedExtension
import java.io.Closeable
import java.io.File
import java.nio.file.FileSystemException
import java.nio.file.Files
import java.nio.file.StandardCopyOption
import java.util.concurrent.ConcurrentHashMap

class ExtensionDownloadException(message: String) : Exception(message)
class InvalidExtensionIdException(message: String) : Exception(message)

internal fun hasSameExtensionContents(file: File, otherFile: File): Boolean {
    if (!file.isFile || !otherFile.isFile) return false
    if (file.canonicalFile == otherFile.canonicalFile) return true
    if (file.length() != otherFile.length()) return false
    return Files.mismatch(file.toPath(), otherFile.toPath()) == -1L
}

internal fun hasSameExtensionContents(file: File, expected: ByteArray): Boolean {
    if (!file.isFile || file.length() != expected.size.toLong()) return false

    return file.inputStream().buffered().use { input ->
        val buffer = ByteArray(8192)
        var offset = 0
        while (offset < expected.size) {
            val chunkSize = minOf(buffer.size, expected.size - offset)
            var read = 0
            while (read < chunkSize) {
                val count = input.read(buffer, read, chunkSize - read)
                if (count < 0) return@use false
                read += count
            }
            for (index in 0 until chunkSize) {
                if (buffer[index] != expected[offset + index]) return@use false
            }
            offset += chunkSize
        }
        input.read() == -1
    }
}

internal fun closeLoadedExtension(extension: LoadedExtension) {
    extension.sources.forEach { source ->
        (source as? AutoCloseable)?.let { closeable -> runCatching { closeable.close() } }
    }
    (extension.classLoader as? Closeable)?.let { closeable -> runCatching { closeable.close() } }
}

class ExtensionRegistry(
    private val extensionsDir: File,
    private val novelEnabled: Boolean = false,
) {
    private val extensions = ConcurrentHashMap<String, LoadedExtension>()
    private val pendingFiles = ConcurrentHashMap<String, File>()
    private val loadLocks = ConcurrentHashMap<String, Any>()
    private val accessGates = ConcurrentHashMap<String, ExtensionAccessGate>()
    private val client = OkHttpClient.Builder().addInterceptor(tsunagu.net.NativeHttp.interceptor).build()

    init {
        extensionsDir.mkdirs()
    }

    private fun accessGate(extensionId: String): ExtensionAccessGate =
        accessGates.computeIfAbsent(extensionId) { ExtensionAccessGate() }

    private fun <T> withExclusiveAccess(extensionId: String, block: () -> T): T =
        accessGate(extensionId).withExclusive(block)

    /**
     * Keeps an extension alive for the full duration of an RPC call.
     * An install or uninstall takes the matching write lock and therefore
     * cannot close a source/classloader while a request is using it.
     */
    internal fun acquire(extensionId: String): ExtensionLease? {
        val separator = extensionId.lastIndexOf('@')
        val requestedSourceId = if (separator > 0) extensionId.substring(separator + 1).toLongOrNull() else null
        val packageName = if (requestedSourceId != null) extensionId.substring(0, separator) else extensionId
        if (!Regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$").matches(packageName)) return null

        // Don't allocate a permanent gate for arbitrary unknown IDs. Reuse an
        // existing gate during an install/uninstall, even while its map entry is absent.
        val gate = accessGates[packageName] ?: run {
            if (!extensions.containsKey(packageName) && !pendingFiles.containsKey(packageName)) return null
            accessGate(packageName)
        }
        val access = gate.acquire()
        return try {
            val loaded = get(extensionId)
            if (loaded == null) {
                access.close()
                null
            } else {
                ExtensionLease(loaded, access)
            }
        } catch (e: Throwable) {
            access.close()
            throw e
        }
    }

    /**
     * Takes a stable, leased snapshot for RPCs that enumerate loaded extensions.
     * Acquire in a deterministic order and release partial acquisition on failure.
     */
    internal fun acquireAll(): List<ExtensionLease> {
        val leases = mutableListOf<ExtensionLease>()
        try {
            extensions.keys.toList().sorted().forEach { extensionId ->
                acquire(extensionId)?.let(leases::add)
            }
            return leases
        } catch (failure: Throwable) {
            leases.asReversed().forEach { lease -> runCatching { lease.close() } }
            throw failure
        }
    }

    private fun requireSafeExtensionId(extensionId: String) {
        val safe = Regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
        if (!safe.matches(extensionId)) {
            throw InvalidExtensionIdException("unsafe extension id: $extensionId")
        }
    }

    private fun targetFile(extensionId: String, ext: String): File {
        requireSafeExtensionId(extensionId)
        val target = File(extensionsDir, "$extensionId.$ext").canonicalFile
        if (!target.parentFile.canonicalFile.equals(extensionsDir.canonicalFile)) {
            throw InvalidExtensionIdException("resolved path escapes extensions dir: $extensionId")
        }
        return target
    }

    fun loadAll() {
        val packaged = extensionsDir.listFiles { file ->
            file.extension == "apk" || file.extension == "jar"
        }.orEmpty()
        tsunagu.loader.Dex2JarConverter.prune(packaged.filter { it.extension == "apk" })
        packaged.forEach { file ->
            runCatching { ExtensionLoader.peekPackageName(file) }
                .onSuccess { packageName -> pendingFiles[packageName] = file }
                .onFailure { println("FAILED to peek $file: ${it.stackTraceToString()}") }
        }
        if (novelEnabled) {
            extensionsDir.listFiles { file -> file.extension == "js" }?.forEach { file ->
                val named = renameSideload(file)
                pendingFiles[named.nameWithoutExtension] = named
            }
        }
    }

    // Rename legacy sideload-<nanos>.js files to <plugin id>.js.
    private fun renameSideload(file: File): File {
        if (!file.name.startsWith("sideload-")) return file
        return runCatching {
            val target = targetFile(ExtensionLoader.peekPackageName(file), "js")
            if (!target.exists()) Files.move(file.toPath(), target.toPath()) else file.delete()
            target
        }.getOrElse {
            println("FAILED to rename sideloaded plugin $file: ${it.message}")
            file
        }
    }

    fun load(file: File): LoadedExtension {
        val extension = ExtensionLoader.load(file)
        extensions[extension.packageName] = extension
        return extension
    }

    fun get(extensionId: String): LoadedExtension? {
        // RPC callers may pass packageName@sourceId to address a specific language
        // variant. Resolve the package first; never use the composite key as a file name.
        val separator = extensionId.lastIndexOf('@')
        val requestedSourceId = if (separator > 0) extensionId.substring(separator + 1).toLongOrNull() else null
        val packageName = if (requestedSourceId != null) extensionId.substring(0, separator) else extensionId

        val loaded = extensions[packageName] ?: run {
            val pendingFile = pendingFiles[packageName] ?: return null
            val lock = loadLocks.computeIfAbsent(packageName) { Any() }
            synchronized(lock) {
                extensions[packageName]?.let { return@synchronized it }
                if (!pendingFiles.containsKey(packageName)) {
                    return@synchronized extensions.values.firstOrNull { it.packageName == packageName }
                }
                val result = runCatching { load(pendingFile) }.getOrElse { e ->
                    println("FAILED to lazily load extension $packageName: ${e.stackTraceToString()}")
                    pendingFiles.remove(packageName)
                    return@synchronized null
                }
                pendingFiles.remove(packageName)
                if (result.packageName != packageName) {
                    println("WARNING: extension file '${pendingFile.name}' declares id '${result.packageName}' (key mismatch, was cataloged as '$packageName')")
                }
                result
            }
        } ?: return null

        return if (requestedSourceId == null) loaded else loaded.forSourceId(requestedSourceId)
    }

    fun list(): List<LoadedExtension> = extensions.values.toList()

    fun install(sourceFile: File, extensionId: String): LoadedExtension =
        installAndUse(sourceFile, extensionId) { it }

    /**
     * Runs a short operation against the installed extension before releasing its
     * exclusive lifecycle lock. Use this when the caller needs source objects only
     * to build an immutable response and must not retain them after installation.
     */
    internal fun <T> installAndUse(
        sourceFile: File,
        extensionId: String,
        block: (LoadedExtension) -> T,
    ): T {
        val ext = sourceFile.extension.ifBlank { "apk" }
        if (ext == "js" && !novelEnabled) {
            throw InvalidExtensionIdException("novel extensions are disabled: $extensionId")
        }
        val target = targetFile(extensionId, ext)
        return withExclusiveAccess(extensionId) {
            val upToDate = hasSameExtensionContents(target, sourceFile)
            // Active RPC calls hold read access until their source operation finishes.
            if (upToDate) get(extensionId)?.let { return@withExclusiveAccess block(it) }
            evict(extensionId)
            if (!upToDate) {
                retryWhileLocked(target) { Files.copy(sourceFile.toPath(), target.toPath(), StandardCopyOption.REPLACE_EXISTING) }
            }
            block(load(target))
        }
    }

    private fun evict(extensionId: String) {
        extensions.remove(extensionId)?.let(::closeLoadedExtension)
        pendingFiles.remove(extensionId)
    }

    // Windows keeps jars locked briefly after their classloader closes.
    private fun retryWhileLocked(target: File, write: () -> Unit) {
        var lastErr: Throwable? = null
        repeat(8) { attempt ->
            try {
                write()
                return
            } catch (e: FileSystemException) {
                lastErr = e
                System.gc()
                Thread.sleep(100L * (attempt + 1))
            }
        }
        throw lastErr ?: IllegalStateException("could not write $target")
    }

    fun installFromUrl(apkUrl: String?, jarUrl: String?, jsUrl: String?, extensionId: String): LoadedExtension {
        if (jsUrl != null && !novelEnabled) {
            throw InvalidExtensionIdException("novel extensions are disabled: $extensionId")
        }
        val (url, ext) = when {
            jsUrl != null -> jsUrl to "js"
            jarUrl != null -> jarUrl to "jar"
            apkUrl != null -> apkUrl to "apk"
            else -> throw ExtensionDownloadException("no download url provided for $extensionId")
        }

        val request = Request.Builder().url(url).build()
        val response = client.newCall(request).execute()
        if (!response.isSuccessful) {
            response.close()
            throw ExtensionDownloadException("failed to download $url: HTTP ${response.code}")
        }
        val bytes = response.body.bytes()

        return withExclusiveAccess(extensionId) {
            val target = targetFile(extensionId, ext)
            val upToDate = hasSameExtensionContents(target, bytes)
            if (upToDate) get(extensionId)?.let { return@withExclusiveAccess it }
            evict(extensionId)
            if (!upToDate) {
                retryWhileLocked(target) { Files.write(target.toPath(), bytes) }
            }
            load(target)
        }
    }

    fun uninstall(extensionId: String) {
        requireSafeExtensionId(extensionId)
        withExclusiveAccess(extensionId) {
            evict(extensionId)
            for (ext in listOf("apk", "jar", "js")) {
                val file = File(extensionsDir, "$extensionId.$ext")
                if (file.exists()) retryWhileLocked(file) { Files.delete(file.toPath()) }
            }
        }
    }

    fun invalidateAll() {
        extensions.keys.toList().forEach { extensionId ->
            withExclusiveAccess(extensionId) { evict(extensionId) }
        }
        loadAll()
    }
}
