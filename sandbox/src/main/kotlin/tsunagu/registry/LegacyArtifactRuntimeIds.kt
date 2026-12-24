package tsunagu.registry

import java.io.File

private val legacyPackageNamePattern = Regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$")
private val localRuntimeIdPattern = Regex("^ext-[1-9][0-9]*$")

internal fun readLegacyArtifactRuntimeIds(file: File?): Map<String, String> {
    if (file == null || !file.isFile) return emptyMap()

    val result = linkedMapOf<String, String>()
    val ambiguous = mutableSetOf<String>()
    runCatching {
        file.forEachLine(Charsets.UTF_8) { line ->
            if (line.isEmpty()) return@forEachLine
            val separator = line.indexOf('\t')
            if (separator <= 0 || separator != line.lastIndexOf('\t')) return@forEachLine
            val packageName = line.substring(0, separator)
            val runtimeId = line.substring(separator + 1)
            if (!legacyPackageNamePattern.matches(packageName) || !localRuntimeIdPattern.matches(runtimeId)) {
                return@forEachLine
            }
            if (packageName in ambiguous) return@forEachLine
            if (result.containsKey(packageName)) {
                result.remove(packageName)
                ambiguous += packageName
            } else {
                result[packageName] = runtimeId
            }
        }
    }.onFailure {
        println("sandbox_registry legacy artifact identity map could not be read: ${it.message}")
        return emptyMap()
    }
    return result
}
