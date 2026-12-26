package tsunagu.registry

import java.io.File

private val legacyPackageNamePattern = Regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$")
private val localRuntimeIdPattern = Regex("^(?:ext-[1-9][0-9]*|[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$")

internal fun readLegacyArtifactRuntimeIds(file: File?): Map<String, String> {
    if (file == null || !file.isFile) return emptyMap()

    val parsed = mutableListOf<Pair<String, String>>()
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
            parsed += packageName to runtimeId
        }
    }.onFailure {
        println("sandbox_registry legacy artifact identity map could not be read: ${it.message}")
        return emptyMap()
    }

    val packageCounts = parsed.groupingBy { it.first }.eachCount()
    val runtimeIdCounts = parsed.groupingBy { it.second }.eachCount()
    return parsed.asSequence()
        .filter { (packageName, runtimeId) ->
            packageCounts[packageName] == 1 && runtimeIdCounts[runtimeId] == 1
        }
        .associate { it.first to it.second }
}
