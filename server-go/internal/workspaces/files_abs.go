package workspaces

import (
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/router"
	"github.com/yetone/alma/server-go/internal/thumb"
)

// Groups of the absolute-path previews (agent outputs outside a workspace).
const (
	AbsGroup       = "files-abs"
	AbsBinaryGroup = "files-abs-binary"
)

// RegisterAbs adds GET /api/files-abs and /api/files-abs-binary. They need
// no database: Node reads the path as given, with no workspace behind it.
func RegisterAbs(r *router.Registry, cache ...*thumb.Cache) {
	var thumbs *thumb.Cache
	if len(cache) > 0 {
		thumbs = cache[0]
	}
	r.Handle(http.MethodGet, "/api/files-abs", AbsGroup, false, absContent)
	r.Handle(http.MethodGet, "/api/files-abs-binary", AbsBinaryGroup, false, func(w http.ResponseWriter, req *http.Request, body []byte, over bool) error {
		return absBinary(w, req, thumbs)
	})
}

// absPath is Node's `typeof req.query.path === 'string' ? … : ”` plus its
// path.isAbsolute check. ok=false defers: bracketed keys qs would fold into
// path or maxBytes, and (on Windows) relative-looking paths whose
// path.isAbsolute answer differs from Go's.
func absPath(q url.Values) (p string, abs, ok bool) {
	for k := range q {
		if strings.HasPrefix(k, "path[") || strings.HasPrefix(k, "maxBytes[") {
			return "", false, false
		}
	}
	p, _, rep := qone(q, "path")
	if rep || p == "" {
		return "", false, true
	}
	if filepath.IsAbs(p) {
		return p, true, true
	}
	if runtime.GOOS == "windows" {
		return "", false, false
	}
	return p, false, true
}

func absContent(w http.ResponseWriter, r *http.Request, _ []byte, _ bool) error {
	q, ok := query(r)
	if !ok {
		return errDefer
	}
	p, abs, ok := absPath(q)
	if !ok {
		return errDefer
	}
	if !abs {
		httpx.Error(w, r, 400, "Absolute file path is required")
		return nil
	}
	maxBytes, ok := maxBytesParam(q)
	if !ok {
		return errDefer
	}
	return textPreview(w, r, p, p, maxBytes)
}

func absBinary(w http.ResponseWriter, r *http.Request, thumbs *thumb.Cache) error {
	if r.Method != http.MethodGet {
		return errDefer
	}
	q, ok := query(r)
	if !ok {
		return errDefer
	}
	p, abs, ok := absPath(q)
	if !ok {
		return errDefer
	}
	if !abs {
		httpx.Error(w, r, 400, "Absolute file path is required")
		return nil
	}
	if dl := r.URL.Query().Get("download"); dl != "1" && dl != "true" && r.Header.Get("Range") == "" {
		if size := thumb.ParseSize(r); size > 0 {
			if served, err := thumbs.Serve(w, r, p, size, "private, no-cache"); served {
				return err
			}
		}
	}
	return serveBytes(w, r, p, p)
}
