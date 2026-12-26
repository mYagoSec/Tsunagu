package tsunagu

import eu.kanade.tachiyomi.network.NetworkHelper
import java.io.File
import java.net.URLConnection
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.json.Json
import kotlinx.serialization.protobuf.ProtoBuf
import org.koin.core.context.startKoin
import org.koin.dsl.module
import tsunagu.grpc.MemoStore
import tsunagu.grpc.EntryModelCache
import tsunagu.grpc.EntryOperationLocks
import tsunagu.grpc.PageRequests
import tsunagu.novel.PluginStorage
import tsunagu.loader.Dex2JarConverter
import tsunagu.registry.ExtensionRegistry
import tsunagu.registry.readLegacyArtifactRuntimeIds
import tsunagu.source.GetSource

internal fun bootstrap(extensionsDir: File, storageDir: File, novelEnabled: Boolean): ExtensionRegistry {
    // Cached JarFile handles keep extension jars locked on Windows after unload, breaking updates.
    URLConnection.setDefaultUseCaches("jar", false)
    startKoin { modules(extensionModule(storageDir)) }
    PluginStorage.baseDir = storageDir
    MemoStore.baseDir = File(storageDir, "memo")
    android.app.Application.prefsRoot = File(storageDir, "shared-prefs")
    Dex2JarConverter.cacheDir = File(storageDir, "converted-extensions")
    val legacyArtifactMap = System.getenv("SANDBOX_LEGACY_ARTIFACT_MAP")
        ?.takeIf { it.isNotBlank() }
        ?.let(::File)
        ?.let(::readLegacyArtifactRuntimeIds)
        ?: emptyMap()
    if (legacyArtifactMap.isNotEmpty()) {
        println("sandbox_registry legacy_artifact_identity_map entries=${legacyArtifactMap.size}")
    }
    val registry = ExtensionRegistry(extensionsDir, novelEnabled, legacyArtifactMap)
    GetSource.bind(registry) { extensionId ->
        EntryModelCache.clearExtension(extensionId)
        PageRequests.clearExtension(extensionId)
        MemoStore.clearExtension(extensionId)
        PluginStorage.clearNamespace(extensionId)
        EntryOperationLocks.clearExtension(extensionId)
    }
    registry.loadAll()
    return registry
}

// Extensions resolve these through Koin; a missing binding fails them at load.
@OptIn(ExperimentalSerializationApi::class)
internal fun extensionModule(storageDir: File) = module {
    // explicitNulls = false lets absent nullable keys decode; some extensions rely on it.
    single { Json { ignoreUnknownKeys = true; explicitNulls = false } }
    // Typed explicitly: the companion object's own type is ProtoBuf.Default, which a lookup for ProtoBuf misses.
    single<ProtoBuf> { ProtoBuf }
    single { NetworkHelper(File(storageDir, "cookies.json")) }
    single { android.app.Application() }
}
