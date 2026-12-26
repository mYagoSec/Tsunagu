package tsunagu.registry

import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.test.Test
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class ExtensionAccessGateTest {
    @Test
    fun exclusiveUpdateWaitsForActiveCallsAndBlocksNewCalls() {
        val gate = ExtensionAccessGate()
        val activeCall = gate.acquire()
        val updateStarted = CountDownLatch(1)
        val updateEntered = CountDownLatch(1)
        val releaseUpdate = CountDownLatch(1)
        val newCallStarted = CountDownLatch(1)
        val newCallEntered = CountDownLatch(1)

        val updateThread = Thread {
            updateStarted.countDown()
            gate.withExclusive {
                updateEntered.countDown()
                releaseUpdate.await(5, TimeUnit.SECONDS)
            }
        }
        var newCallThread: Thread? = null

        try {
            updateThread.start()
            assertTrue(updateStarted.await(5, TimeUnit.SECONDS))
            assertFalse(updateEntered.await(100, TimeUnit.MILLISECONDS))

            activeCall.close()
            assertTrue(updateEntered.await(5, TimeUnit.SECONDS))

            newCallThread = Thread {
                newCallStarted.countDown()
                gate.acquire().use { newCallEntered.countDown() }
            }
            newCallThread.start()
            assertTrue(newCallStarted.await(5, TimeUnit.SECONDS))
            assertFalse(newCallEntered.await(100, TimeUnit.MILLISECONDS))

            releaseUpdate.countDown()
            assertTrue(newCallEntered.await(5, TimeUnit.SECONDS))
        } finally {
            releaseUpdate.countDown()
            activeCall.close()
            updateThread.join(5_000)
            newCallThread?.join(5_000)
        }

        assertFalse(updateThread.isAlive)
        assertFalse(newCallThread.isAlive)
    }
    @Test
    fun retainedGateBecomesEvictableOnlyAfterLastReference() {
        val gate = ExtensionAccessGate()
        gate.retain()
        gate.retain()

        assertFalse(gate.release())
        assertTrue(gate.release())
    }

}
