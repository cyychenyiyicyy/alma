// Package thumb generates and caches on-demand thumbnails for image-serving
// routes when a client passes ?thumb=<maxLongSide>.
//
// Any request without a valid ?thumb= parameter, or for a non-image, corrupt,
// oversized, or already-smaller file, falls back cleanly to serving the
// original file unchanged.
package thumb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "golang.org/x/image/bmp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/lazyre"
	"github.com/yetone/alma/server-go/internal/upright"
)

const (
	// MaxSourceBytes caps the source file size read for thumbnail generation.
	MaxSourceBytes = 50 << 20 // 50 MiB
	// MaxPixels caps decoded pixel count to guard against image bombs.
	MaxPixels = 80_000_000
	// SmallSkipBytes skips re-encoding when the source is already within the
	// requested dimensions and small enough to send as-is.
	SmallSkipBytes = 64 << 10 // 64 KiB
	// JPEGQuality matches board attachment thumbnails.
	JPEGQuality = 82

	maxSkipEntries = 2048
)

// Buckets bounds the set of cached thumbnail sizes so arbitrary query values
// cannot exhaust disk space.
var Buckets = [...]int{256, 512, 800, 1024, 1600}

var noCacheDirective = lazyre.New(`(?:^|,)\s*?no-cache\s*?(?:,|$)`)

// ParseSize reads a positive integer ?thumb= query parameter and snaps it up
// to the nearest allowed bucket (clamped to the largest bucket). Missing,
// repeated, non-integer, or non-positive values return 0.
func ParseSize(r *http.Request) int {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return 0
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0
	}
	vals := q["thumb"]
	if len(vals) != 1 {
		return 0
	}
	raw := vals[0]
	if raw == "" || len(raw) > 9 {
		return 0
	}
	n := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	if n <= 0 {
		return 0
	}
	return snapBucket(n)
}

func snapBucket(n int) int {
	for _, b := range Buckets {
		if b >= n {
			return b
		}
	}
	return Buckets[len(Buckets)-1]
}

// isRasterImageExt filters out non-raster files (videos, PDFs, SVGs, HEIC,
// etc.) without reading their bytes.
func isRasterImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".bmp", ".tif", ".tiff":
		return true
	default:
		return false
	}
}

type flight struct {
	done        chan struct{}
	path        string
	contentType string
	ok          bool
}

// Cache generates and persists thumbnails under a dedicated cache directory,
// deduplicating concurrent builds for the same source version and size.
type Cache struct {
	dir      string
	mu       sync.Mutex
	inflight map[string]*flight
	skip     map[string]struct{}
}

// New returns a Cache backed by dir, or nil if dir is empty.
func New(dir string) *Cache {
	if dir == "" {
		return nil
	}
	return &Cache{dir: dir}
}

// Get returns the cached thumbnail path and MIME type for src at the bucketed
// max long-side size, generating it on demand if needed. ok=false tells the
// caller to fall back to serving src directly.
func (c *Cache) Get(src string, size int) (path, contentType string, ok bool) {
	if c == nil || c.dir == "" || src == "" || size <= 0 {
		return "", "", false
	}
	if !isRasterImageExt(src) {
		return "", "", false
	}
	st, err := os.Stat(src)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > MaxSourceBytes {
		return "", "", false
	}
	bucket := snapBucket(size)
	key := cacheKey(src, bucket, st)
	if p, ct, hit := c.lookupDisk(key); hit {
		return p, ct, true
	}

	c.mu.Lock()
	if _, skipped := c.skip[key]; skipped {
		c.mu.Unlock()
		return "", "", false
	}
	if f := c.inflight[key]; f != nil {
		c.mu.Unlock()
		<-f.done
		return f.path, f.contentType, f.ok
	}
	f := &flight{done: make(chan struct{})}
	if c.inflight == nil {
		c.inflight = map[string]*flight{}
	}
	c.inflight[key] = f
	c.mu.Unlock()

	p, ct, built := c.generate(src, bucket, st, key)
	f.path, f.contentType, f.ok = p, ct, built

	c.mu.Lock()
	delete(c.inflight, key)
	if !built {
		if c.skip == nil || len(c.skip) >= maxSkipEntries {
			c.skip = map[string]struct{}{}
		}
		c.skip[key] = struct{}{}
	}
	c.mu.Unlock()
	close(f.done)
	return p, ct, built
}

// Serve responds with a cached or freshly generated thumbnail for src. When
// served is false, nothing has been written to w and the caller should serve
// the original file.
func (c *Cache) Serve(w http.ResponseWriter, r *http.Request, src string, size int, cacheControl string) (bool, error) {
	if c == nil || size <= 0 || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false, nil
	}
	p, ct, ok := c.Get(src, size)
	if !ok {
		return false, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false, nil
	}
	h := w.Header()
	httpx.Common(h)
	if cacheControl != "" {
		h.Set("Cache-Control", cacheControl)
	}
	h.Set("Content-Type", ct)
	h.Set("Accept-Ranges", "bytes")
	ms := st.ModTime().UnixMilli()
	modTime := time.UnixMilli(ms).UTC()
	h.Set("Last-Modified", modTime.Format(http.TimeFormat))
	h.Set("ETag", fmt.Sprintf(`W/"%x-%x"`, st.Size(), ms))
	req := r
	if noCacheDirective.MatchString(r.Header.Get("Cache-Control")) &&
		(r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "") {
		cp := r.Clone(r.Context())
		cp.Header.Del("If-None-Match")
		cp.Header.Del("If-Modified-Since")
		req = cp
	}
	http.ServeContent(w, req, filepath.Base(p), modTime, f)
	return true, nil
}

func cacheKey(src string, bucket int, st os.FileInfo) string {
	var b strings.Builder
	b.WriteString(filepath.Clean(src))
	b.WriteByte(0)
	b.WriteString(strconv.Itoa(bucket))
	b.WriteByte(0)
	b.WriteString(strconv.FormatInt(st.ModTime().UnixNano(), 10))
	b.WriteByte(0)
	b.WriteString(strconv.FormatInt(st.Size(), 10))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:16])
}

func (c *Cache) lookupDisk(key string) (string, string, bool) {
	for _, cand := range [...]struct {
		ext string
		ct  string
	}{
		{".jpg", "image/jpeg"},
		{".png", "image/png"},
	} {
		p := filepath.Join(c.dir, key+cand.ext)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return p, cand.ct, true
		}
	}
	return "", "", false
}

func (c *Cache) generate(src string, bucket int, st os.FileInfo, key string) (string, string, bool) {
	if p, ct, hit := c.lookupDisk(key); hit {
		return p, ct, true
	}

	// Inspect image header first to reject huge pixel dimensions before
	// loading the full file into memory.
	f, err := os.Open(src)
	if err != nil {
		return "", "", false
	}
	cfg, _, cfgErr := image.DecodeConfig(f)
	f.Close()
	if cfgErr != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return "", "", false
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return "", "", false
	}
	if max(cfg.Width, cfg.Height) <= bucket && st.Size() <= SmallSkipBytes {
		return "", "", false
	}

	raw, err := readBounded(src, MaxSourceBytes)
	if err != nil {
		return "", "", false
	}
	img, _, err := upright.Decode(raw)
	if err != nil {
		return "", "", false
	}
	b := img.Bounds()
	iw, ih := b.Dx(), b.Dy()
	if iw <= 0 || ih <= 0 {
		return "", "", false
	}

	long := max(iw, ih)
	resized := long > bucket
	var target image.Image = img
	var opaque bool

	if resized {
		scale := float64(bucket) / float64(long)
		w := max(1, int(math.Round(float64(iw)*scale)))
		h := max(1, int(math.Round(float64(ih)*scale)))
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
		target = dst
		opaque = dst.Opaque()
	} else {
		opaque = isOpaque(img)
		if !opaque {
			// Already within bounds and transparent: keep original PNG/WebP.
			return "", "", false
		}
	}

	var buf bytes.Buffer
	ext, ct := ".jpg", "image/jpeg"
	if opaque {
		if err := jpeg.Encode(&buf, target, &jpeg.Options{Quality: JPEGQuality}); err != nil {
			return "", "", false
		}
	} else {
		ext, ct = ".png", "image/png"
		if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, target); err != nil {
			return "", "", false
		}
	}
	encoded := buf.Bytes()
	if len(encoded) == 0 || int64(len(encoded)) >= st.Size() {
		return "", "", false
	}

	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return "", "", false
	}
	finalPath := filepath.Join(c.dir, key+ext)
	if err := writeAtomic(c.dir, finalPath, encoded); err != nil {
		return "", "", false
	}
	return finalPath, ct, true
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, io.ErrShortBuffer
	}
	return data, nil
}

func isOpaque(img image.Image) bool {
	type opaquer interface{ Opaque() bool }
	if o, ok := img.(opaquer); ok {
		return o.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0xffff {
				return false
			}
		}
	}
	return true
}

func writeAtomic(dir, dst string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".thumb-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil {
		_ = os.Remove(tmpName)
		return werr
	}
	if cerr != nil {
		_ = os.Remove(tmpName)
		return cerr
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		// Another process or race may have written the identical immutable key.
		if st, serr := os.Stat(dst); serr == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return nil
		}
		return err
	}
	return nil
}
