package tsunagu.registry

import tsunagu.loader.ExtensionLoader
import tsunagu.loader.LoadedExtension
import java.io.Closeable
import java.io.File
import java.nio.file.FileAlreadyExistsException
import java.nio.file.FileSystemException
import java.nio.file.Files
import java.nio.file.StandardCopyOption
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicBoolean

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
    private val legacyRuntimeIdsByPackage: Map<String, String> = emptyMap(),
) {
    private val extensions = ConcurrentHashMap<String, LoadedExtension>()
    private val pendingFiles = ConcurrentHashMap<String, File>()
    private val loadLocks = ConcurrentHashMap<String, Any>()
    private val accessGates = ConcurrentHashMap<String, ExtensionAccessGate>()

    // Injectable only for deterministic registry tests; production always uses ExtensionLoader.
    internal var extensionLoader: (File) -> LoadedExtension = ExtensionLoader::load
    internal var extensionPackageName: (File) -> String = ExtensionLoader::peekPackageName

    init {
        extensionsDir.mkdirs()
    }

    /**
     * Retains a gate atomically with its map lookup. The optional creation check
     * avoids allocating gates for unknown IDs while still reusing a writer's gate
     * if an install/uninstall is already queued.
     */
    private fun retainAccessGate(extensionId: String, createIfMissing: Boolean): ExtensionAccessGate? {
        var retained: ExtensionAccessGate? = null
        accessGates.compute(extensionId) { _, current ->
            if (current == null && !createIfMissing) {
                null
            } else {
                (current ?: ExtensionAccessGate()).also {
                    it.retain()
                    retained = it
                }
            }
        }
        return retained
    }

    private fun releaseAccessGate(extensionId: String, gate: ExtensionAccessGate) {
        accessGates.computeIfPresent(extensionId) { _, current ->
            if (current !== gate) {
                current
            } else if (gate.release()) {
                null
            } else {
                current
            }
        }
    }

    private fun <T> withExclusiveAccess(extensionId: String, block: () -> T): T {
        val gate = retainAccessGate(extensionId, createIfMissing = true)
            ?: error("could not retain extension access gate for $extensionId")
        return try {
            gate.withExclusive(block)
        } finally {
            releaseAccessGate(extensionId, gate)
        }
    }

    /**
     * Keeps an extension alive for the full duration of an RPC call.
     * An install or uninstall takes the matching write lock and therefore
     * cannot close a source/classloader while a request is using it.
     */
    internal fun acquire(extensionId: String): ExtensionLease? {
        val separator = extensionId.lastIndexOf('@')
        val requestedSourceId = if (separator > 0) extensionId.substring(separator + 1).toLongOrNull() else null
        val runtimeId = if (requestedSourceId != null) extensionId.substring(0, separator) else extensionId
        if (!Regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$").matches(runtimeId)) return null

        // Retain an existing writer's gate even while it has evicted the old
        // entry; otherwise an acquire could split onto a second independent lock.
        val gate = retainAccessGate(
            runtimeId,
            createIfMissing = extensions.containsKey(runtimeId) || pendingFiles.containsKey(runtimeId),
        ) ?: return null
        val access = try {
            gate.acquire()
        } catch (failure: Throwable) {
            releaseAccessGate(runtimeId, gate)
            throw failure
        }
        val released = AtomicBoolean(false)
        val leaseAccess = AutoCloseable {
            if (released.compareAndSet(false, true)) {
                try {
                    access.close()
                } finally {
                    releaseAccessGate(runtimeId, gate)
                }
            }
        }
        return try {
            val loaded = get(extensionId)
            if (loaded == null) {
                leaseAccess.close()
                null
            } else {
                ExtensionLease(loaded, leaseAccess)
            }
        } catch (failure: Throwable) {
            leaseAccess.close()
            throw failure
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

    internal fun loadAll() {
        val totalStarted = System.nanoTime()
        val reconciliationStarted = System.nanoTime()
        val legacyArtifacts = extensionsDir.listFiles { file ->
            file.isFile && (
                file.extension == "apk" || file.extension == "jar" ||
                    (novelEnabled && file.extension == "js")
                )
        }.orEmpty().toList()
        val reconciliation = reconcileLegacyArtifactFiles(legacyArtifacts)
        println(
            "sandbox_registry_perf stage=legacy_identity_reconcile duration_ms=${(System.nanoTime() - reconciliationStarted) / 1_000_000} " +
                "candidates=${reconciliation.candidates} migrated=${reconciliation.migrated} " +
                "ambiguous=${reconciliation.ambiguous} collisions=${reconciliation.collisions} failures=${reconciliation.failures}",
        )

        val listingStarted = System.nanoTime()
        val packaged = extensionsDir.listFiles { file ->
            file.isFile && (file.extension == "apk" || file.extension == "jar")
        }.orEmpty()
        println(
            "sandbox_registry_perf stage=list_files duration_ms=${(System.nanoTime() - listingStarted) / 1_000_000} files=${packaged.size}",
        )

        val pruneStarted = System.nanoTime()
        val apks = packaged.filter { it.extension == "apk" }
        tsunagu.loader.Dex2JarConverter.prune(apks)
        println(
            "sandbox_registry_perf stage=apk_prune duration_ms=${(System.nanoTime() - pruneStarted) / 1_000_000} files=${apks.size}",
        )

        val indexStarted = System.nanoTime()
        var indexed = 0
        var failures = 0
        packaged.forEach { file ->
            val runtimeId = file.nameWithoutExtension
            runCatching { requireSafeExtensionId(runtimeId) }
                .onSuccess {
                    pendingFiles[runtimeId] = file
                    indexed++
                }
                .onFailure { failure ->
                    failures++
                    println("FAILED to index extension artifact ${file.name}: ${failure.message}")
                }
        }
        println(
            "sandbox_registry_perf stage=runtime_index duration_ms=${(System.nanoTime() - indexStarted) / 1_000_000} files=${packaged.size} indexed=$indexed failures=$failures",
        )

        var indexedNovel = 0
        if (novelEnabled) {
            val novelStarted = System.nanoTime()
            val novelFiles = extensionsDir.listFiles { file -> file.isFile && file.extension == "js" }.orEmpty()
            novelFiles.forEach { file ->
                pendingFiles[file.nameWithoutExtension] = file
                indexedNovel++
            }
            println(
                "sandbox_registry_perf stage=novel_index duration_ms=${(System.nanoTime() - novelStarted) / 1_000_000} files=$indexedNovel",
            )
        }

        println(
            "sandbox_registry_perf stage=load_all_total duration_ms=${(System.nanoTime() - totalStarted) / 1_000_000} indexed=${indexed + indexedNovel}",
        )
    }

    private data class LegacyReconciliationSummary(
        val candidates: Int,
        val migrated: Int,
        val ambiguous: Int,
        val collisions: Int,
        val failures: Int,
    )

    // A legacy artifact is assigned a local runtime ID only when the backend supplied
    // an exact, unique package-to-row mapping and the artifact itself confirms that package.
    // Missing mappings and every collision remain on disk under their old names.
    private fun reconcileLegacyArtifactFiles(files: List<File>): LegacyReconciliationSummary {
        if (legacyRuntimeIdsByPackage.isEmpty()) {
            return LegacyReconciliationSummary(0, 0, 0, 0, 0)
        }

        val candidatesByPackage = linkedMapOf<String, MutableList<File>>()
        files.forEach { file ->
            val packageName = when {
                file.extension == "js" && file.name.startsWith("sideload-") ->
                    runCatching { extensionPackageName(file) }.getOrNull()

                legacyRuntimeIdsByPackage.containsKey(file.nameWithoutExtension) ->
                    runCatching { extensionPackageName(file) }
                        .getOrNull()
                        ?.takeIf { it == file.nameWithoutExtension }

                else -> null
            } ?: return@forEach

            if (legacyRuntimeIdsByPackage.containsKey(packageName)) {
                candidatesByPackage.getOrPut(packageName) { mutableListOf() }.add(file)
            }
        }

        var migrated = 0
        var ambiguous = 0
        var collisions = 0
        var failures = 0
        candidatesByPackage.forEach { (packageName, candidates) ->
            if (candidates.size != 1) {
                ambiguous++
                println(
                    "Keeping legacy artifacts for $packageName: ${candidates.size} physical candidates make the mapping ambiguous",
                )
                return@forEach
            }

            val source = candidates.single()
            val runtimeId = legacyRuntimeIdsByPackage[packageName] ?: return@forEach
            val target = try {
                targetFile(runtimeId, source.extension)
            } catch (failure: Throwable) {
                failures++
                println("FAILED to map legacy artifact ${source.name}: ${failure.message}")
                return@forEach
            }

            if (target.canonicalFile == source.canonicalFile) return@forEach
            val occupiedRuntimePath = listOf("apk", "jar", "js")
                .asSequence()
                .map { extension -> File(extensionsDir, "$runtimeId.$extension") }
                .firstOrNull { candidate ->
                    candidate.exists() && candidate.canonicalFile != source.canonicalFile
                }
            if (occupiedRuntimePath != null || target.exists() && target.canonicalFile != source.canonicalFile) {
                collisions++
                val occupied = occupiedRuntimePath ?: target
                println("Keeping legacy artifact ${source.name}: runtime ID $runtimeId is already occupied by ${occupied.name}")
                return@forEach
            }

            try {
                Files.move(source.toPath(), target.toPath())
                migrated++
                println("Migrated legacy artifact ${source.name} to runtime ID $runtimeId")
            } catch (_: FileAlreadyExistsException) {
                collisions++
                println("Keeping legacy artifact ${source.name}: runtime target ${target.name} appeared during migration")
            } catch (failure: Throwable) {
                failures++
                println("FAILED to migrate legacy artifact ${source.name}: ${failure.message}")
            }
        }

        return LegacyReconciliationSummary(
            candidates = candidatesByPackage.values.sumOf { it.size },
            migrated = migrated,
            ambiguous = ambiguous,
            collisions = collisions,
            failures = failures,
        )
    }

    private fun load(file: File, runtimeId: String): LoadedExtension {
        val extension = extensionLoader(file).copy(runtimeId = runtimeId)
        extensions[runtimeId] = extension
        return extension
    }

    private fun get(extensionId: String): LoadedExtension? {
        // RPC callers may append @sourceId to address a language variant.
        // The base ID is always the local runtime ID, never the package declared in the APK.
        val separator = extensionId.lastIndexOf('@')
        val requestedSourceId = if (separator > 0) extensionId.substring(separator + 1).toLongOrNull() else null
        val runtimeId = if (requestedSourceId != null) extensionId.substring(0, separator) else extensionId

        val loaded = extensions[runtimeId] ?: run {
            val pendingFile = pendingFiles[runtimeId] ?: return null
            val lock = loadLocks.computeIfAbsent(runtimeId) { Any() }
            synchronized(lock) {
                extensions[runtimeId]?.let { return@synchronized it }
                if (!pendingFiles.containsKey(runtimeId)) {
                    return@synchronized extensions[runtimeId]
                }
                val result = runCatching { load(pendingFile, runtimeId) }.getOrElse { e ->
                    println("FAILED to lazily load runtime extension $runtimeId: ${e.stackTraceToString()}")
                    // Keep the artifact indexed. A transient classloader, IO, or
                    // filesystem failure must not turn one request into a permanent
                    // uninstall; the next RPC will retry while sharing this lock.
                    return@synchronized null
                }
                pendingFiles.remove(runtimeId)
                result
            }
        } ?: return null

        return if (requestedSourceId == null) loaded else loaded.forSourceId(requestedSourceId)
    }

    /**
     * Runs a short operation against the installed extension before releasing its
     * exclusive lifecycle lock. Use this when the caller needs source objects only
     * to build an immutable response and must not retain them after installation.
     */
    internal fun <T> installAndUse(
        sourceFile: File,
        extensionId: String,
        beforeReplace: () -> Unit = {},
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
            beforeReplace()
            evict(extensionId)
            if (!upToDate) {
                retryWhileLocked(target) { Files.copy(sourceFile.toPath(), target.toPath(), StandardCopyOption.REPLACE_EXISTING) }
            }
            val loaded = try {
                load(target, extensionId)
            } catch (failure: Throwable) {
                // The artifact has already been copied to its durable runtime path.
                // Keep it indexed so a transient classloader failure during explicit
                // install can be retried by the next first-use RPC without a restart.
                pendingFiles[extensionId] = target
                throw failure
            }
            block(loaded)
        }
    }

    private fun evict(extensionId: String) {
        extensions.remove(extensionId)?.let(::closeLoadedExtension)
        pendingFiles.remove(extensionId)
        // evict runs under the extension's exclusive lifecycle gate, so no
        // lazy get() can still be synchronizing on this per-ID load lock.
        loadLocks.remove(extensionId)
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

    internal fun uninstall(extensionId: String, beforeUninstall: () -> Unit = {}) {
        requireSafeExtensionId(extensionId)
        withExclusiveAccess(extensionId) {
            beforeUninstall()
            evict(extensionId)
            for (ext in listOf("apk", "jar", "js")) {
                val file = File(extensionsDir, "$extensionId.$ext")
                if (file.exists()) retryWhileLocked(file) { Files.delete(file.toPath()) }
            }
        }
    }

    internal fun invalidateAll(beforeInvalidate: (String) -> Unit = {}) {
        extensions.keys.toList().forEach { extensionId ->
            withExclusiveAccess(extensionId) {
                beforeInvalidate(extensionId)
                evict(extensionId)
            }
        }
        loadAll()
    }
}
