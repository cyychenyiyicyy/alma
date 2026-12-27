package thumb

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func makeOpaquePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			// High-frequency pattern so PNG stays large and JPEG shrinks dramatically.
			r := uint8((x*7 + y*13) ^ (x >> 2))
			g := uint8((x*11 + y*5) ^ (y >> 1))
			b := uint8((x*3 + y*17) & 0xff)
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTransparentPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			if x < w/2 {
				img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 7), G: uint8(y * 11), B: 200, A: 255})
			} else {
				img.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
			}
		}
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeJPEGWithEXIF6(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), B: uint8((x ^ y) & 0xff), A: 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	exif := []byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	data := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(exif) + 2)}, exif...)
	return append(data, b.Bytes()[2:]...)
}

// makeMinimalPNGHeader builds a valid PNG signature + IHDR chunk claiming w×h
// without allocating an w×h image buffer, to test pixel-bomb rejection.
func makeMinimalPNGHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ihdr)))
	buf.Write(lenBuf[:])
	chunk := append([]byte("IHDR"), ihdr...)
	buf.Write(chunk)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc32.ChecksumIEEE(chunk))
	buf.Write(crcBuf[:])
	return buf.Bytes()
}

func TestParseSize(t *testing.T) {
	cases := []struct {
		target string
		want   int
	}{
		{"/api/gallery/cache/a.png", 0},
		{"/api/gallery/cache/a.png?v=1", 0},
		{"/api/gallery/cache/a.png?thumb=", 0},
		{"/api/gallery/cache/a.png?thumb=0", 0},
		{"/api/gallery/cache/a.png?thumb=-800", 0},
		{"/api/gallery/cache/a.png?thumb=abc", 0},
		{"/api/gallery/cache/a.png?thumb=800.5", 0},
		{"/api/gallery/cache/a.png?thumb=800&thumb=512", 0},
		{"/api/gallery/cache/a.png?thumb=1000000000", 0},
		{"/api/gallery/cache/a.png?thumb=1", 256},
		{"/api/gallery/cache/a.png?thumb=256", 256},
		{"/api/gallery/cache/a.png?thumb=400", 512},
		{"/api/gallery/cache/a.png?thumb=512", 512},
		{"/api/gallery/cache/a.png?thumb=700", 800},
		{"/api/gallery/cache/a.png?thumb=800", 800},
		{"/api/gallery/cache/a.png?thumb=900", 1024},
		{"/api/gallery/cache/a.png?thumb=1024", 1024},
		{"/api/gallery/cache/a.png?thumb=1600", 1600},
		{"/api/gallery/cache/a.png?thumb=5000", 1600},
		{"/api/files-abs-binary?path=/tmp/a.png&thumb=800", 800},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		if got := ParseSize(req); got != tc.want {
			t.Errorf("ParseSize(%q) = %d, want %d", tc.target, got, tc.want)
		}
	}
}

func TestOpaqueImageThumbnailAndCache(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "big.png")
	raw := makeOpaquePNG(t, 2400, 1600)
	if err := os.WriteFile(src, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cache := New(filepath.Join(dir, "thumbs"))

	p1, ct1, ok := cache.Get(src, 800)
	if !ok || ct1 != "image/jpeg" {
		t.Fatalf("first Get: ok=%v ct=%q", ok, ct1)
	}
	st1, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if st1.Size() >= int64(len(raw)) {
		t.Fatalf("thumbnail (%d bytes) not smaller than source (%d bytes)", st1.Size(), len(raw))
	}
	f, err := os.Open(p1)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(f)
	f.Close()
	if err != nil || cfg.Width != 800 || cfg.Height != 533 {
		t.Fatalf("decoded %dx%d err=%v, want 800x533", cfg.Width, cfg.Height, err)
	}

	// Second call reuses the cached file without rewriting it.
	p2, ct2, ok := cache.Get(src, 800)
	if !ok || p2 != p1 || ct2 != "image/jpeg" {
		t.Fatalf("second Get: ok=%v p=%q ct=%q", ok, p2, ct2)
	}
	st2, err := os.Stat(p2)
	if err != nil || !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatalf("cache file unexpectedly rewritten")
	}

	// Serve: GET, HEAD, 304 Not Modified, and no-cache bypass.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/gallery/cache/big.png?thumb=800", nil)
	served, err := cache.Serve(rec, req, src, 800, "public, max-age=86400")
	if err != nil || !served || rec.Code != http.StatusOK {
		t.Fatalf("Serve GET: served=%v code=%d err=%v", served, rec.Code, err)
	}
	etag := rec.Header().Get("ETag")
	if rec.Header().Get("Content-Type") != "image/jpeg" || rec.Header().Get("Cache-Control") != "public, max-age=86400" || etag == "" {
		t.Fatalf("unexpected headers: %v", rec.Header())
	}

	recHead := httptest.NewRecorder()
	reqHead := httptest.NewRequest(http.MethodHead, "/api/gallery/cache/big.png?thumb=800", nil)
	served, err = cache.Serve(recHead, reqHead, src, 800, "public, max-age=86400")
	if err != nil || !served || recHead.Code != http.StatusOK || recHead.Body.Len() != 0 {
		t.Fatalf("Serve HEAD: served=%v code=%d bodyLen=%d err=%v", served, recHead.Code, recHead.Body.Len(), err)
	}

	rec304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/api/gallery/cache/big.png?thumb=800", nil)
	req304.Header.Set("If-None-Match", etag)
	served, err = cache.Serve(rec304, req304, src, 800, "public, max-age=86400")
	if err != nil || !served || rec304.Code != http.StatusNotModified {
		t.Fatalf("Serve 304: served=%v code=%d err=%v", served, rec304.Code, err)
	}

	recNC := httptest.NewRecorder()
	reqNC := httptest.NewRequest(http.MethodGet, "/api/gallery/cache/big.png?thumb=800", nil)
	reqNC.Header.Set("If-None-Match", etag)
	reqNC.Header.Set("Cache-Control", "no-cache")
	served, err = cache.Serve(recNC, reqNC, src, 800, "public, max-age=86400")
	if err != nil || !served || recNC.Code != http.StatusOK {
		t.Fatalf("Serve no-cache: served=%v code=%d err=%v", served, recNC.Code, err)
	}
}

func TestTransparentImagePreservesAlpha(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "alpha.png")
	if err := os.WriteFile(src, makeTransparentPNG(t, 1600, 1200), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := New(filepath.Join(dir, "thumbs"))
	p, ct, ok := cache.Get(src, 800)
	if !ok || ct != "image/png" {
		t.Fatalf("transparent Get: ok=%v ct=%q", ok, ct)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 800 || b.Dy() != 600 {
		t.Fatalf("dimensions %dx%d, want 800x600", b.Dx(), b.Dy())
	}
	// Right half should remain transparent.
	if _, _, _, a := img.At(700, 300).RGBA(); a != 0 {
		t.Fatalf("expected transparent pixel on right half, got alpha=%d", a)
	}
}

func TestEXIFOrientationUpright(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(src, makeJPEGWithEXIF6(t, 1600, 1200), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := New(filepath.Join(dir, "thumbs"))
	p, ct, ok := cache.Get(src, 800)
	if !ok || ct != "image/jpeg" {
		t.Fatalf("EXIF Get: ok=%v ct=%q", ok, ct)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(f)
	if err != nil || cfg.Width != 600 || cfg.Height != 800 {
		t.Fatalf("upright %dx%d err=%v, want 600x800", cfg.Width, cfg.Height, err)
	}
}

func TestFallbacks(t *testing.T) {
	dir := t.TempDir()
	cache := New(filepath.Join(dir, "thumbs"))

	// Non-image files (e.g. videos, PDFs, SVGs) fall back cleanly.
	for _, name := range []string{"clip.mp4", "doc.pdf", "icon.svg", "notes.txt"} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("not a raster image"), 0o644)
		if _, _, ok := cache.Get(p, 800); ok {
			t.Errorf("%s: want fallback", name)
		}
	}

	// Corrupt image falls back cleanly.
	corrupt := filepath.Join(dir, "corrupt.png")
	os.WriteFile(corrupt, []byte("not-a-valid-png"), 0o644)
	if _, _, ok := cache.Get(corrupt, 800); ok {
		t.Error("corrupt.png: want fallback")
	}

	// Tiny image already under size and SmallSkipBytes falls back cleanly.
	var smallBuf bytes.Buffer
	jpeg.Encode(&smallBuf, image.NewRGBA(image.Rect(0, 0, 200, 150)), &jpeg.Options{Quality: 85})
	small := filepath.Join(dir, "small.jpg")
	os.WriteFile(small, smallBuf.Bytes(), 0o644)
	if _, _, ok := cache.Get(small, 800); ok {
		t.Error("small.jpg: want fallback")
	}

	// Heavily compressed 1000x800 JPEG whose Quality-82 thumbnail would be
	// larger than the source falls back to original so we never send more bytes.
	noisy := image.NewRGBA(image.Rect(0, 0, 1000, 800))
	for y := range 800 {
		for x := range 1000 {
			h := uint32(x*374761393 + y*668265263)
			noisy.SetRGBA(x, y, color.RGBA{R: uint8(h >> 24), G: uint8(h >> 16), B: uint8(h >> 8), A: 255})
		}
	}
	var lowQBuf bytes.Buffer
	jpeg.Encode(&lowQBuf, noisy, &jpeg.Options{Quality: 5})
	lowQ := filepath.Join(dir, "lowq.jpg")
	os.WriteFile(lowQ, lowQBuf.Bytes(), 0o644)
	if _, _, ok := cache.Get(lowQ, 800); ok {
		t.Error("lowq.jpg: want fallback when thumbnail would not save bytes")
	}

	// Pixel bomb rejected at DecodeConfig without decoding.
	bomb := filepath.Join(dir, "bomb.png")
	os.WriteFile(bomb, makeMinimalPNGHeader(20000, 20000), 0o644)
	if _, _, ok := cache.Get(bomb, 800); ok {
		t.Error("bomb.png: want fallback")
	}

	// Missing file, directory, nil cache.
	if _, _, ok := cache.Get(filepath.Join(dir, "missing.png"), 800); ok {
		t.Error("missing.png: want fallback")
	}
	if _, _, ok := cache.Get(dir, 800); ok {
		t.Error("directory: want fallback")
	}
	var nilCache *Cache
	if _, _, ok := nilCache.Get(small, 800); ok {
		t.Error("nil cache: want fallback")
	}
}

func TestSmallDimensionLargePNGIsCompressed(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "dense.png")
	raw := makeOpaquePNG(t, 600, 400)
	if len(raw) <= SmallSkipBytes {
		t.Fatalf("test fixture too small: %d bytes", len(raw))
	}
	os.WriteFile(src, raw, 0o644)
	cache := New(filepath.Join(dir, "thumbs"))
	p, ct, ok := cache.Get(src, 800)
	if !ok || ct != "image/jpeg" {
		t.Fatalf("dense PNG Get: ok=%v ct=%q", ok, ct)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(f)
	if err != nil || cfg.Width != 600 || cfg.Height != 400 {
		t.Fatalf("compressed %dx%d err=%v, want 600x400", cfg.Width, cfg.Height, err)
	}
}

func TestMutableFileInvalidatesCache(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "chart.png")
	os.WriteFile(src, makeOpaquePNG(t, 1600, 800), 0o644)
	cache := New(filepath.Join(dir, "thumbs"))

	p1, _, ok := cache.Get(src, 800)
	if !ok {
		t.Fatal("first Get failed")
	}
	// Overwrite with different dimensions (and advance mtime explicitly for coarse FS).
	os.WriteFile(src, makeOpaquePNG(t, 1200, 1200), 0o644)
	future := time.Now().Add(2 * time.Second)
	os.Chtimes(src, future, future)

	p2, _, ok := cache.Get(src, 800)
	if !ok || p2 == p1 {
		t.Fatalf("updated file should produce new cache key: p1=%q p2=%q ok=%v", p1, p2, ok)
	}
	f, err := os.Open(p2)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(f)
	if err != nil || cfg.Width != 800 || cfg.Height != 800 {
		t.Fatalf("updated %dx%d err=%v, want 800x800", cfg.Width, cfg.Height, err)
	}
}

func TestConcurrentSingleflight(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "concurrent.png")
	os.WriteFile(src, makeOpaquePNG(t, 1800, 1200), 0o644)
	cache := New(filepath.Join(dir, "thumbs"))

	const workers = 16
	paths := make([]string, workers)
	cts := make([]string, workers)
	oks := make([]bool, workers)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			paths[idx], cts[idx], oks[idx] = cache.Get(src, 800)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		if !oks[i] || cts[i] != "image/jpeg" || paths[i] != paths[0] {
			t.Fatalf("worker %d: ok=%v ct=%q path=%q (want %q)", i, oks[i], cts[i], paths[i], paths[0])
		}
	}
}
