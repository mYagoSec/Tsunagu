package tsunagu.source

import eu.kanade.tachiyomi.source.model.Page
import eu.kanade.tachiyomi.source.online.HttpSource
import java.lang.reflect.InvocationTargetException
import java.lang.reflect.Method
import kotlin.coroutines.Continuation
import kotlin.coroutines.intrinsics.suspendCoroutineUninterceptedOrReturn

// ProGuard strips NovelSource from extension jars, so match fetchPageText instead.
object NovelSources {
    private val none = Any()
    // Store reflection metadata with the Class lifecycle so novel extension
    // classes are not pinned by a process-wide strong-key map after unload.
    private val methods = object : ClassValue<Any>() {
        override fun computeValue(type: Class<*>): Any =
            runCatching {
                type.getMethod("fetchPageText", Page::class.java, Continuation::class.java)
                    .takeIf { it.returnType == Any::class.java }
            }.getOrNull() ?: none
    }

    private fun fetchPageText(cls: Class<*>): Method? = methods.get(cls) as? Method

    fun isNovel(cls: Class<*>): Boolean = fetchPageText(cls) != null

    suspend fun chapterText(source: HttpSource, pages: List<Page>): String {
        val method = fetchPageText(source.javaClass)
            ?: throw IllegalStateException("${source.name} is not a novel source")
        return pages.map { page -> method.invokeSuspend(source, page) as String }
            .joinToString("\n")
    }

    private suspend fun Method.invokeSuspend(target: Any, vararg args: Any?): Any? =
        suspendCoroutineUninterceptedOrReturn { cont ->
            try {
                invoke(target, *args, cont)
            } catch (e: InvocationTargetException) {
                throw e.targetException
            }
        }
}
