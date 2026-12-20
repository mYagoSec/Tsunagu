package tsunagu.grpc

import okhttp3.Request
import kotlin.test.Test
import kotlin.test.assertNotNull
import kotlin.test.assertNull

class PageRequestsTest {
    @Test
    fun clearExtensionRemovesRequestsForAllSourceVariants() {
        val extensionId = "page-request-cleanup"
        val baseRequest = Request.Builder().url("https://example.com/base").build()
        val variantRequest = Request.Builder().url("https://example.com/variant").build()
        val otherRequest = Request.Builder().url("https://example.com/other").build()

        val baseUrl = PageRequests.remember(extensionId, baseRequest)
        val variantUrl = PageRequests.remember("$extensionId@21", variantRequest)
        val otherUrl = PageRequests.remember("$extensionId-other", otherRequest)

        assertNotNull(PageRequests.get(extensionId, baseUrl))
        assertNotNull(PageRequests.get("$extensionId@21", variantUrl))

        PageRequests.clearExtension(extensionId)

        assertNull(PageRequests.get(extensionId, baseUrl))
        assertNull(PageRequests.get("$extensionId@21", variantUrl))
        assertNotNull(PageRequests.get("$extensionId-other", otherUrl))
    }
}
