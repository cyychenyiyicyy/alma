package me.yetone.alma.support

import kotlinx.coroutines.runBlocking
import me.yetone.alma.artifacts.fileBytes
import me.yetone.alma.networking.AlmaApi
import me.yetone.alma.networking.Backend
import me.yetone.alma.networking.BackendSocket
import me.yetone.alma.networking.HttpResponse
import me.yetone.alma.relay.RelayResponseHead
import me.yetone.alma.relay.TunnelBody
import org.junit.After
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File
import java.nio.file.Files

/** Attachments are kept on the phone once read: the second look at a chat full of pictures costs no trip over the relay. */
class DiskCacheTest {
    private class CountingBackend : Backend {
        val gets = mutableListOf<String>()
        var body = "picture".toByteArray()
        override val displayName = "fake"
        override val isEncrypted = true
        override suspend fun request(method: String, path: String, headers: Map<String, String>, body: ByteArray?): HttpResponse {
            synchronized(gets) { gets.add(path) }
            return HttpResponse(200, emptyMap(), this.body)
        }
        override suspend fun stream(method: String, path: String, headers: Map<String, String>, body: ByteArray?): Pair<RelayResponseHead, TunnelBody> =
            throw UnsupportedOperationException()
        override suspend fun socket(path: String): BackendSocket = throw UnsupportedOperationException()
        override suspend fun shutdown() {}
    }

    private val dir: File = Files.createTempDirectory("DiskCacheTest").toFile()

    @After fun cleanUp() { dir.deleteRecursively() }

    @Test fun keepsBytesAcrossInstancesAndKeepsComputersApart() {
        val k1 = DiskCache.key("mac-1", "/api/gallery/cache/x.png", "")
        val k2 = DiskCache.key("mac-2", "/api/gallery/cache/x.png", "")
        assertNotEquals(k1, k2)
        DiskCache(dir, 1L shl 20).store("one".toByteArray(), k1)
        // A later launch: a new instance over the same folder.
        val later = DiskCache(dir, 1L shl 20)
        assertArrayEquals("one".toByteArray(), later.data(k1))
        assertNull(later.data(k2))
    }

    @Test fun evictsTheLeastRecentlyReadPastTheCap() {
        val cache = DiskCache(dir, 1000)
        val blob = ByteArray(300) { 7 }
        cache.store(blob, "a"); cache.store(blob, "b"); cache.store(blob, "c")
        val now = System.currentTimeMillis()
        File(dir, "a").setLastModified(now - 400_000)
        File(dir, "b").setLastModified(now - 300_000)
        File(dir, "c").setLastModified(now - 200_000)
        assertNotNull(cache.data("a"))
        // 1200 > 1000: trims to 900, dropping b, the oldest read.
        cache.store(blob, "d")
        assertNull(cache.data("b"))
        assertNotNull(cache.data("a"))
        assertNotNull(cache.data("c"))
        assertNotNull(cache.data("d"))
    }

    @Test fun galleryImagesComeDownOnceAndOtherFilesEveryTime() = runBlocking {
        val backend = CountingBackend()
        val api = AlmaApi(backend, "mac-1", DiskCache(dir, 1L shl 20))
        val gallery = "http://localhost:23001/api/gallery/cache/upload-0123456789abcdef.png"
        api.imageData(gallery)
        assertArrayEquals("picture".toByteArray(), api.imageData(gallery))
        assertEquals(listOf("/api/gallery/cache/upload-0123456789abcdef.png"), backend.gets)
        // A file on the computer can be written again: never from the cache.
        api.imageData("/Users/me/outputs/chart.png")
        api.imageData("/Users/me/outputs/chart.png")
        assertEquals(3, backend.gets.size)
    }

    @Test fun anImageThatWouldNotDecodeIsFetchedAgain() = runBlocking {
        val backend = CountingBackend()
        val api = AlmaApi(backend, "mac-1", DiskCache(dir, 1L shl 20))
        val img = "/api/herdr/image/0123456789abcdef0123456789abcdef.png"
        backend.body = "<html>".toByteArray()
        api.imageData(img)
        api.forgetImage(img)
        backend.body = "picture".toByteArray()
        assertArrayEquals("picture".toByteArray(), api.imageData(img))
        assertArrayEquals("picture".toByteArray(), api.imageData(img))
        assertEquals(2, backend.gets.size)
    }

    @Test fun aWorkspaceFileIsKeptPerVersion() = runBlocking {
        val backend = CountingBackend()
        val api = AlmaApi(backend, "mac-1", DiskCache(dir, 1L shl 20))
        api.fileBytes("w", "a.pdf", "10@1")
        api.fileBytes("w", "a.pdf", "10@1")
        assertEquals(1, backend.gets.size)
        // Written again on the computer: a new version, fetched afresh.
        backend.body = "new".toByteArray()
        assertArrayEquals("new".toByteArray(), api.fileBytes("w", "a.pdf", "3@2"))
        assertEquals(2, backend.gets.size)
        // No version: always fetched.
        api.fileBytes("w", "a.pdf")
        assertEquals(3, backend.gets.size)
    }

    @Test fun anUnscopedApiKeepsNothing() {
        assertNull(AlmaApi(CountingBackend()).disk)
        assertFalse(AlmaApi.isImmutable("/api/files-abs-binary?path=/x.png"))
        assertTrue(AlmaApi.isImmutable("/api/gallery/cache/inline-abc.png"))
        assertTrue(AlmaApi.isImmutable("/api/gallery/cache/inline-abc.png?thumb=800"))
        assertTrue(AlmaApi.isImmutable("/api/herdr/image/0123456789abcdef0123456789abcdef.png?thumb=800"))
        assertFalse(AlmaApi.isImmutable("/api/gallery/cache/inline-abc.png?thumb=800&v=1"))
        assertFalse(AlmaApi.isImmutable("/api/gallery/cache/inline-abc.png?thumb=bad"))
        assertFalse(AlmaApi.isImmutable("/api/files-abs-binary?path=/x.png&thumb=800"))
    }

    @Test fun thumbnailPathsOnlyTargetSupportedServerRoutes() {
        assertEquals(
            "/api/gallery/cache/upload-1.png?thumb=800",
            AlmaApi.thumbnailPath("http://localhost:23001/api/gallery/cache/upload-1.png", 800),
        )
        assertEquals(
            "/api/gallery/cache/joined/a.png,b.png?thumb=800",
            AlmaApi.thumbnailPath("/api/gallery/cache/joined/a.png,b.png", 800),
        )
        assertEquals(
            "/api/herdr/image/0123456789abcdef0123456789abcdef.png?thumb=800",
            AlmaApi.thumbnailPath("/api/herdr/image/0123456789abcdef0123456789abcdef.png", 800),
        )
        assertEquals(
            "/api/herdr/file?path=/tmp/shot.png&thumb=800",
            AlmaApi.thumbnailPath("/api/herdr/file?path=/tmp/shot.png", 800),
        )
        assertEquals(
            "/api/herdr/sent?pane=p1&path=/tmp/photo.png&thumb=800",
            AlmaApi.thumbnailPath("/api/herdr/sent?pane=p1&path=/tmp/photo.png", 800),
        )
        assertEquals(
            "/api/files-abs-binary?path=%2FUsers%2Fme%2Foutputs%2Fchart.png&thumb=800",
            AlmaApi.thumbnailPath("/Users/me/outputs/chart.png", 800),
        )
        assertNull(AlmaApi.thumbnailPath("/api/bots/pictures/0123456789abcdef0123456789abcdef", 800))
        assertNull(AlmaApi.thumbnailPath("/api/boards/cards/c1/attachments/a1?thumb=512", 800))
        assertNull(AlmaApi.thumbnailPath("https://example.com/a.png", 800))
        assertNull(AlmaApi.thumbnailPath("data:image/png;base64,AA==", 800))
        assertNull(AlmaApi.thumbnailPath("/api/gallery/cache/upload-1.png", 0))
    }

    @Test fun thumbnailsAndOriginalsCacheSeparatelyAndReuseCachedOriginal() = runBlocking {
        val backend = CountingBackend()
        val api = AlmaApi(backend, "mac-1", DiskCache(dir, 1L shl 20))
        val gallery = "http://localhost:23001/api/gallery/cache/upload-abcdef0123456789.png"

        backend.body = "thumb".toByteArray()
        assertArrayEquals("thumb".toByteArray(), api.imageData(gallery, thumb = 800))
        // Repeated preview fetch hits DiskCache with no extra relay trip.
        assertArrayEquals("thumb".toByteArray(), api.imageData(gallery, thumb = 800))
        assertEquals(listOf("/api/gallery/cache/upload-abcdef0123456789.png?thumb=800"), backend.gets)

        // Opening full screen fetches the original URL without ?thumb=.
        backend.body = "original".toByteArray()
        assertArrayEquals("original".toByteArray(), api.imageData(gallery))
        assertEquals(
            listOf(
                "/api/gallery/cache/upload-abcdef0123456789.png?thumb=800",
                "/api/gallery/cache/upload-abcdef0123456789.png",
            ),
            backend.gets,
        )

        // Once the original is cached on disk, even a preview request for a new
        // size reuses it locally without hitting the network again.
        assertArrayEquals("original".toByteArray(), api.imageData(gallery, thumb = 512))
        assertEquals(2, backend.gets.size)
    }

    @Test fun forgettingACorruptThumbnailFetchesItAgain() = runBlocking {
        val backend = CountingBackend()
        val api = AlmaApi(backend, "mac-1", DiskCache(dir, 1L shl 20))
        val gallery = "/api/gallery/cache/upload-deadbeef.png"
        backend.body = "<html>".toByteArray()
        api.imageData(gallery, thumb = 800)
        api.forgetImage(gallery, thumb = 800)
        backend.body = "thumb".toByteArray()
        assertArrayEquals("thumb".toByteArray(), api.imageData(gallery, thumb = 800))
        assertEquals(2, backend.gets.size)
    }
}
