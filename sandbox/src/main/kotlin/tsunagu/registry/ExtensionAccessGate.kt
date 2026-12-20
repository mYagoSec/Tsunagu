package tsunagu.registry

import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.locks.ReentrantReadWriteLock

/**
 * Read access represents an in-flight extension RPC. Exclusive access is used
 * for replacing, unloading, or deleting the extension and waits for those RPCs.
 */
internal class ExtensionAccessGate {
    private val lock = ReentrantReadWriteLock(true)

    fun acquire(): AutoCloseable {
        val readLock = lock.readLock()
        readLock.lock()
        val released = AtomicBoolean(false)
        return AutoCloseable {
            if (released.compareAndSet(false, true)) {
                readLock.unlock()
            }
        }
    }

    fun <T> withExclusive(block: () -> T): T {
        val writeLock = lock.writeLock()
        writeLock.lock()
        return try {
            block()
        } finally {
            writeLock.unlock()
        }
    }
}

internal class ExtensionLease(
    val extension: tsunagu.loader.LoadedExtension,
    private val access: AutoCloseable,
) : AutoCloseable {
    private val released = AtomicBoolean(false)

    override fun close() {
        if (released.compareAndSet(false, true)) {
            access.close()
        }
    }
}
