package tsunagu.source

import eu.kanade.tachiyomi.source.Source
import tsunagu.registry.ExtensionRegistry

object GetSource {
    @Volatile
    private var registry: ExtensionRegistry? = null

    @Volatile
    private var beforeInvalidate: ((String) -> Unit)? = null

    fun bind(
        extensionRegistry: ExtensionRegistry,
        cleanupExtensionState: (String) -> Unit = {},
    ) {
        registry = extensionRegistry
        beforeInvalidate = cleanupExtensionState
    }

    fun unregisterAllSources() {
        val cleanup = beforeInvalidate ?: return
        registry?.invalidateAll(cleanup)
    }
}

typealias LoadedSource = Source
