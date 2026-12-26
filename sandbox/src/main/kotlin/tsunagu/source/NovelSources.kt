package tsunagu.source

import eu.kanade.tachiyomi.source.model.Page
import eu.kanade.tachiyomi.source.online.HttpSource
import java.lang.reflect.InvocationTargetException
import java.lang.ref.WeakReference
import java.lang.reflect.Method
import java.util.WeakHashMap
import kotlin.coroutines.Continuation
import kotlin.coroutines.intrinsics.suspendCoroutineUninterceptedOrReturn

// ProGuard strips NovelSource from extension jars, so match fetchPageText instead.
object NovelSources {
    private val none = Any()
    // Weak keys avoid pinning plugin classes. Method also references its declaring
    // Class, so values are weak too; the negative sentinel remains strongly reachable.
    private val methods = WeakHashMap<Class<*>, WeakReference<Any>>()

    private fun fetchPageText(cls: Class<*>): Method? {
        val cached = synchronized(methods) {
            methods[cls]?.get() ?: run {
                val value = runCatching {
                    cls.getMethod("fetchPageText", Page::class.java, Continuation::class.java)
                        .takeIf { it.returnType == Any::class.java }
                }.getOrNull() ?: none
                methods[cls] = WeakReference(value)
                value
            }
        }
        return cached as? Method
    }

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
