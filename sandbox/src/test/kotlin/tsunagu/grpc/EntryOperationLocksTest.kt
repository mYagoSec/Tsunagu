package tsunagu.grpc

import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.async
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlin.test.Test
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class EntryOperationLocksTest {
    @Test
    fun operationsForTheSameEntryRemainSerializedAcrossServiceInstances() = runBlocking {
        val extensionId = "entry-lock-test"
        val entryId = "/series/one"
        val firstEntered = CompletableDeferred<Unit>()
        val releaseFirst = CompletableDeferred<Unit>()
        val secondEntered = CompletableDeferred<Unit>()

        val first = async {
            EntryOperationLocks.withLock(extensionId, entryId) {
                firstEntered.complete(Unit)
                releaseFirst.await()
            }
        }
        val second = async(start = CoroutineStart.LAZY) {
            // A separate service instance uses the same shared lock registry.
            EntryOperationLocks.withLock(extensionId, entryId) {
                secondEntered.complete(Unit)
            }
        }

        try {
            firstEntered.await()
            second.start()
            delay(25)
            assertFalse(secondEntered.isCompleted)

            releaseFirst.complete(Unit)
            first.await()
            secondEntered.await()
            second.await()

            EntryOperationLocks.clearExtension(extensionId)
            EntryOperationLocks.withLock(extensionId, entryId) {
                assertTrue(secondEntered.isCompleted)
            }
        } finally {
            releaseFirst.complete(Unit)
            first.cancel()
            second.cancel()
            EntryOperationLocks.clearExtension(extensionId)
        }
    }
}
