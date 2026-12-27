import XCTest
@testable import Alma

/// Attachments are kept on the phone once read: the second look at a chat
/// full of pictures costs no trip over the relay.
final class DiskCacheTests: XCTestCase {
    private final class CountingBackend: Backend, @unchecked Sendable {
        let lock = NSLock()
        var gets: [String] = []
        var body = Data("picture".utf8)
        var displayName: String { "fake" }
        var isEncrypted: Bool { true }
        func request(_ method: String, _ path: String, headers: [String: String], body: Data?) async throws -> HTTPResponse {
            lock.withLock { gets.append(path) }
            return HTTPResponse(status: 200, headers: [:], body: self.body)
        }
        func stream(_ method: String, _ path: String, headers: [String: String], body: Data?) async throws -> (RelayResponseHead, AsyncThrowingStream<Data, Error>) {
            throw RelayError.notConnected
        }
        func socket(path: String) async throws -> any BackendSocket { throw RelayError.notConnected }
        func shutdown() async {}
    }

    private var dir: URL!

    override func setUp() {
        dir = FileManager.default.temporaryDirectory.appendingPathComponent("DiskCacheTests-\(UUID().uuidString)")
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: dir)
    }

    func testKeepsBytesAcrossInstancesAndKeepsComputersApart() {
        let a = DiskCache(directory: dir, capacity: 1 << 20)
        let k1 = DiskCache.key("mac-1", "/api/gallery/cache/x.png", "")
        let k2 = DiskCache.key("mac-2", "/api/gallery/cache/x.png", "")
        XCTAssertNotEqual(k1, k2)
        a.store(Data("one".utf8), for: k1)
        // A later launch: a new instance over the same folder.
        let b = DiskCache(directory: dir, capacity: 1 << 20)
        XCTAssertEqual(b.data(for: k1), Data("one".utf8))
        XCTAssertNil(b.data(for: k2))
    }

    func testEvictsTheLeastRecentlyReadPastTheCap() throws {
        let cache = DiskCache(directory: dir, capacity: 1000)
        let blob = Data(repeating: 7, count: 300)
        cache.store(blob, for: "a")
        cache.store(blob, for: "b")
        cache.store(blob, for: "c")
        // Make the order plain: a read long ago, b and c later; then a is read.
        let fm = FileManager.default
        try fm.setAttributes([.modificationDate: Date(timeIntervalSinceNow: -300)], ofItemAtPath: dir.appendingPathComponent("b").path)
        try fm.setAttributes([.modificationDate: Date(timeIntervalSinceNow: -200)], ofItemAtPath: dir.appendingPathComponent("c").path)
        try fm.setAttributes([.modificationDate: Date(timeIntervalSinceNow: -400)], ofItemAtPath: dir.appendingPathComponent("a").path)
        XCTAssertNotNil(cache.data(for: "a"))
        // 1200 > 1000: trims to 900, dropping b, the oldest read.
        cache.store(blob, for: "d")
        XCTAssertNil(cache.data(for: "b"))
        XCTAssertNotNil(cache.data(for: "a"))
        XCTAssertNotNil(cache.data(for: "c"))
        XCTAssertNotNil(cache.data(for: "d"))
    }

    func testGalleryImagesComeDownOnceAndOtherFilesEveryTime() async throws {
        let backend = CountingBackend()
        let api = AlmaAPI(backend: backend, scope: "mac-1", disk: DiskCache(directory: dir, capacity: 1 << 20))
        let gallery = "http://localhost:23001/api/gallery/cache/upload-0123456789abcdef.png"
        _ = try await api.imageData(url: gallery)
        let second = try await api.imageData(url: gallery)
        XCTAssertEqual(second, Data("picture".utf8))
        XCTAssertEqual(backend.gets, ["/api/gallery/cache/upload-0123456789abcdef.png"])

        // A file on the Mac can be written again: never from the cache.
        _ = try await api.imageData(url: "/Users/me/outputs/chart.png")
        _ = try await api.imageData(url: "/Users/me/outputs/chart.png")
        XCTAssertEqual(backend.gets.count, 3)
    }

    func testAnImageThatWouldNotDecodeIsFetchedAgain() async throws {
        let backend = CountingBackend()
        let api = AlmaAPI(backend: backend, scope: "mac-1", disk: DiskCache(directory: dir, capacity: 1 << 20))
        let img = "/api/herdr/image/0123456789abcdef0123456789abcdef.png"
        backend.body = Data("<html>".utf8)
        _ = try await api.imageData(url: img)
        api.forgetImage(url: img)
        backend.body = Data("picture".utf8)
        let again = try await api.imageData(url: img)
        XCTAssertEqual(again, Data("picture".utf8))
        _ = try await api.imageData(url: img)
        XCTAssertEqual(backend.gets.count, 2)
    }

    func testAWorkspaceFileIsKeptPerVersion() async throws {
        let backend = CountingBackend()
        let api = AlmaAPI(backend: backend, scope: "mac-1", disk: DiskCache(directory: dir, capacity: 1 << 20))
        _ = try await api.fileBytes(workspaceId: "w", path: "a.pdf", version: "10@1")
        _ = try await api.fileBytes(workspaceId: "w", path: "a.pdf", version: "10@1")
        XCTAssertEqual(backend.gets.count, 1)
        // Written again on the Mac: a new version, fetched afresh.
        backend.body = Data("new".utf8)
        let changed = try await api.fileBytes(workspaceId: "w", path: "a.pdf", version: "3@2")
        XCTAssertEqual(changed, Data("new".utf8))
        XCTAssertEqual(backend.gets.count, 2)
        // No version: always fetched.
        _ = try await api.fileBytes(workspaceId: "w", path: "a.pdf")
        XCTAssertEqual(backend.gets.count, 3)
    }

    func testUnscopedAPIKeepsNothing() {
        XCTAssertNil(AlmaAPI(backend: CountingBackend()).disk)
        XCTAssertFalse(AlmaAPI.isImmutable("/api/files-abs-binary?path=/x.png"))
        XCTAssertTrue(AlmaAPI.isImmutable("/api/gallery/cache/inline-abc.png"))
        XCTAssertTrue(AlmaAPI.isImmutable("/api/gallery/cache/inline-abc.png?thumb=800"))
        XCTAssertTrue(AlmaAPI.isImmutable("/api/herdr/image/0123456789abcdef0123456789abcdef.png?thumb=800"))
        XCTAssertFalse(AlmaAPI.isImmutable("/api/gallery/cache/inline-abc.png?thumb=800&v=1"))
        XCTAssertFalse(AlmaAPI.isImmutable("/api/gallery/cache/inline-abc.png?thumb=bad"))
        XCTAssertFalse(AlmaAPI.isImmutable("/api/files-abs-binary?path=/x.png&thumb=800"))
    }

    func testThumbnailPathsOnlyTargetSupportedServerRoutes() {
        XCTAssertEqual(AlmaAPI.thumbnailPath(for: "http://localhost:23001/api/gallery/cache/upload-1.png", size: 800),
                       "/api/gallery/cache/upload-1.png?thumb=800")
        XCTAssertEqual(AlmaAPI.thumbnailPath(for: "/api/gallery/cache/joined/a.png,b.png", size: 800),
                       "/api/gallery/cache/joined/a.png,b.png?thumb=800")
        XCTAssertEqual(AlmaAPI.thumbnailPath(for: "/api/herdr/image/0123456789abcdef0123456789abcdef.png", size: 800),
                       "/api/herdr/image/0123456789abcdef0123456789abcdef.png?thumb=800")
        XCTAssertEqual(AlmaAPI.thumbnailPath(for: "/api/herdr/file?path=/tmp/shot.png", size: 800),
                       "/api/herdr/file?path=/tmp/shot.png&thumb=800")
        XCTAssertEqual(AlmaAPI.thumbnailPath(for: "/api/herdr/sent?pane=p1&path=/tmp/photo.png", size: 800),
                       "/api/herdr/sent?pane=p1&path=/tmp/photo.png&thumb=800")
        XCTAssertEqual(AlmaAPI.thumbnailPath(for: "/Users/me/outputs/chart.png", size: 800),
                       "/api/files-abs-binary?path=/Users/me/outputs/chart.png&thumb=800")
        XCTAssertNil(AlmaAPI.thumbnailPath(for: "/api/bots/pictures/0123456789abcdef0123456789abcdef", size: 800))
        XCTAssertNil(AlmaAPI.thumbnailPath(for: "/api/boards/cards/c1/attachments/a1?thumb=512", size: 800))
        XCTAssertNil(AlmaAPI.thumbnailPath(for: "https://example.com/a.png", size: 800))
        XCTAssertNil(AlmaAPI.thumbnailPath(for: "data:image/png;base64,AA==", size: 800))
        XCTAssertNil(AlmaAPI.thumbnailPath(for: "/api/gallery/cache/upload-1.png", size: 0))
    }

    func testThumbnailsAndOriginalsCacheSeparatelyAndReuseCachedOriginal() async throws {
        let backend = CountingBackend()
        let api = AlmaAPI(backend: backend, scope: "mac-1", disk: DiskCache(directory: dir, capacity: 1 << 20))
        let gallery = "http://localhost:23001/api/gallery/cache/upload-abcdef0123456789.png"

        backend.body = Data("thumb".utf8)
        let preview = try await api.imageData(url: gallery, thumb: 800)
        XCTAssertEqual(preview, Data("thumb".utf8))
        // Repeated preview fetch hits DiskCache with no extra relay trip.
        XCTAssertEqual(try await api.imageData(url: gallery, thumb: 800), Data("thumb".utf8))
        XCTAssertEqual(backend.gets, ["/api/gallery/cache/upload-abcdef0123456789.png?thumb=800"])

        // Opening full screen fetches the original URL without ?thumb=.
        backend.body = Data("original".utf8)
        let full = try await api.imageData(url: gallery)
        XCTAssertEqual(full, Data("original".utf8))
        XCTAssertEqual(backend.gets, [
            "/api/gallery/cache/upload-abcdef0123456789.png?thumb=800",
            "/api/gallery/cache/upload-abcdef0123456789.png",
        ])

        // Once the original is cached on disk, even a preview request for a new
        // size reuses it locally without hitting the network again.
        XCTAssertEqual(try await api.imageData(url: gallery, thumb: 512), Data("original".utf8))
        XCTAssertEqual(backend.gets.count, 2)
    }

    func testForgettingACorruptThumbnailFetchesItAgain() async throws {
        let backend = CountingBackend()
        let api = AlmaAPI(backend: backend, scope: "mac-1", disk: DiskCache(directory: dir, capacity: 1 << 20))
        let gallery = "/api/gallery/cache/upload-deadbeef.png"
        backend.body = Data("<html>".utf8)
        _ = try await api.imageData(url: gallery, thumb: 800)
        api.forgetImage(url: gallery, thumb: 800)
        backend.body = Data("thumb".utf8)
        XCTAssertEqual(try await api.imageData(url: gallery, thumb: 800), Data("thumb".utf8))
        XCTAssertEqual(backend.gets.count, 2)
    }
}
