package gallery

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/routetest"
)

// serve runs GET target (with header hd set when not empty); a path no
// Go route matches is Node's too.
func serve(reg *router.Registry, target, hd string) error {
	req := httptest.NewRequest("GET", target, nil)
	if hd != "" {
		req.Header.Set(hd, "x")
	}
	rt := reg.Lookup(req)
	if rt == nil {
		return httpx.ErrDefer
	}
	return rt.Handler(httptest.NewRecorder(), req, nil, false)
}

func TestCache(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "gallery_cache")
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "a.png"), []byte("PNG!"), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "b.webp"), []byte("W"), 0o644)
	os.WriteFile(filepath.Join(dir, "c.PNG"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "d.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, ".hidden.png"), []byte("x"), 0o644)
	reg := router.New("")
	RegisterCache(reg, data)

	rec, err := routetest.Do(t, reg, "GET", "/api/gallery/cache/a.png", "")
	if err != nil || rec.Code != 200 || rec.Body.String() != "PNG!" {
		t.Fatal(err, rec.Code, rec.Body.String())
	}
	h := rec.Header()
	if h.Get("Content-Type") != "image/png" || h.Get("Cache-Control") != "public, max-age=86400" || h.Get("Content-Length") != "4" || h.Get("Accept-Ranges") != "bytes" || h.Get("ETag") == "" || h.Get("Last-Modified") == "" {
		t.Fatal(h)
	}
	if rec, err := routetest.Do(t, reg, "GET", "/api/gallery/cache/sub/b.webp?v=1", ""); err != nil || rec.Code != 200 || rec.Body.String() != "W" {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/api/gallery/cache/missing.png",
		"/api/gallery/cache/c.PNG",
		"/api/gallery/cache/d.txt",
		"/api/gallery/cache/.hidden.png",
		"/api/gallery/cache/sub",
		"/api/gallery/cache/sub/",
		"/api/gallery/cache/sub//b.webp",
		"/api/gallery/cache/sub/./b.webp",
		"/api/gallery/cache/sub/../a.png",
		"/api/gallery/cache/a%2epng",
		"/api/gallery/cache/a.png%00",
		"/api/gallery/cache/x:a.png",
	} {
		if err := serve(reg, p, ""); !errors.Is(err, httpx.ErrDefer) {
			t.Errorf("%s: want defer, got %v", p, err)
		}
	}
}

func TestCacheConditionalDefers(t *testing.T) {
	data := t.TempDir()
	os.MkdirAll(filepath.Join(data, "gallery_cache"), 0o755)
	os.WriteFile(filepath.Join(data, "gallery_cache", "a.png"), []byte("x"), 0o644)
	reg := router.New("")
	RegisterCache(reg, data)
	// G234: send's 304/200 for validators is Go's; a precondition, a range
	// on a stale answer and a date Go cannot read stay Node's.
	for _, hd := range []string{"If-Modified-Since", "Range", "If-Match", "If-Unmodified-Since"} {
		if err := serve(reg, "/api/gallery/cache/a.png", hd); !errors.Is(err, httpx.ErrDefer) {
			t.Errorf("%s: want defer, got %v", hd, err)
		}
	}
	for _, hd := range []string{"If-None-Match", "If-Range"} {
		if err := serve(reg, "/api/gallery/cache/a.png", hd); err != nil {
			t.Errorf("%s: want Go's 200, got %v", hd, err)
		}
	}
	t.Setenv("ALMA_NODE_FILE_CONDITIONAL", "1")
	for _, hd := range []string{"If-None-Match", "If-Range"} {
		if err := serve(reg, "/api/gallery/cache/a.png", hd); !errors.Is(err, httpx.ErrDefer) {
			t.Errorf("kill switch %s: want defer, got %v", hd, err)
		}
	}
}

func makeDensePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*7 + y*13) ^ (x >> 2)),
				G: uint8((x*11 + y*5) ^ (y >> 1)),
				B: uint8((x*3 + y*17) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCacheThumb(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "gallery_cache")
	os.MkdirAll(dir, 0o755)
	orig := makeDensePNG(t, 2000, 1200)
	os.WriteFile(filepath.Join(dir, "big.png"), orig, 0o644)
	os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("not-an-image"), 0o644)

	reg := router.New("")
	RegisterCache(reg, data)

	// Without ?thumb=, old clients receive exact original PNG bytes.
	recOrig, err := routetest.Do(t, reg, "GET", "/api/gallery/cache/big.png", "")
	if err != nil || recOrig.Code != 200 || recOrig.Header().Get("Content-Type") != "image/png" || !bytes.Equal(recOrig.Body.Bytes(), orig) {
		t.Fatalf("original: err=%v code=%d ct=%q len=%d", err, recOrig.Code, recOrig.Header().Get("Content-Type"), recOrig.Body.Len())
	}

	// With ?thumb=800, server returns a smaller 800x480 JPEG thumbnail.
	recThumb, err := routetest.Do(t, reg, "GET", "/api/gallery/cache/big.png?thumb=800", "")
	if err != nil || recThumb.Code != 200 || recThumb.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumb: err=%v code=%d ct=%q", err, recThumb.Code, recThumb.Header().Get("Content-Type"))
	}
	if recThumb.Body.Len() >= len(orig) {
		t.Fatalf("thumb (%d bytes) not smaller than original (%d bytes)", recThumb.Body.Len(), len(orig))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(recThumb.Body.Bytes()))
	if err != nil || cfg.Width != 800 || cfg.Height != 480 {
		t.Fatalf("thumb dims %dx%d err=%v, want 800x480", cfg.Width, cfg.Height, err)
	}

	// Invalid ?thumb= falls back to original.
	recBad, err := routetest.Do(t, reg, "GET", "/api/gallery/cache/big.png?thumb=abc", "")
	if err != nil || recBad.Code != 200 || !bytes.Equal(recBad.Body.Bytes(), orig) {
		t.Fatalf("bad thumb param: err=%v code=%d", err, recBad.Code)
	}

	// Non-image with ?thumb=800 falls through cleanly (defers to Node static).
	if err := serve(reg, "/api/gallery/cache/clip.mp4?thumb=800", ""); !errors.Is(err, httpx.ErrDefer) {
		t.Fatalf("mp4 thumb: want defer, got %v", err)
	}
}
