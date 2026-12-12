// Package web serves the warmbox dashboard (a Vite + React + Tailwind SPA)
// from the daemon binary. The built assets live in ./dist and are embedded at
// compile time, so `warmbox daemon` serves a UI with no extra files to ship.
package web

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io"
	"io/fs"
	"mime"
	"net/http"
	pathpkg "path"
	"strconv"
	"strings"
	"sync"
)

//go:embed all:dist
var dist embed.FS

// gzipWriters pools compressors so serving a gzipped asset costs no
// allocation of the (comparatively heavy) writer itself per request.
var gzipWriters = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return w
	},
}

// compressibleExt lists the static asset types worth gzipping. Fonts and
// other already-compressed formats are deliberately excluded. This handler
// only ever serves embedded static files, so there are no streaming paths
// to keep clear of compression.
var compressibleExt = map[string]bool{
	".html": true,
	".css":  true,
	".js":   true,
	".mjs":  true,
	".json": true,
	".svg":  true,
	".txt":  true,
	".xml":  true,
}

// minGzipSize skips compression overhead for tiny files (index.html, the
// favicon), where the saving would be a handful of bytes at best.
const minGzipSize = 1024

// Assets returns the built SPA filesystem (the contents of web/dist).
func Assets() (fs.FS, error) {
	return fs.Sub(dist, "dist")
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		token, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(token), "gzip") {
			continue
		}
		// A q=0 parameter means "gzip is not acceptable".
		if strings.Contains(strings.ReplaceAll(params, " ", ""), "q=0") {
			continue
		}
		return true
	}
	return false
}

func contentType(name string, raw []byte) string {
	if ct := mime.TypeByExtension(pathpkg.Ext(name)); ct != "" {
		return ct
	}
	return http.DetectContentType(raw)
}

// Handler serves the SPA: hashed assets get long-lived caching, index.html is
// revalidated, and unknown paths fall back to index.html so client-side routes
// resolve on a hard refresh. Compressible static assets are gzip-encoded on
// the fly when the client accepts it (pooled writers, results in memory —
// the embedded assets are all small and immutable-hashed).
func Handler() http.Handler {
	sub, err := Assets()
	if err != nil {
		return http.NotFoundHandler()
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		resolved := p
		fallback := false
		if _, err := fs.Stat(sub, p); err != nil {
			// SPA fallback: let the client router handle it.
			resolved = "index.html"
			fallback = true
		}
		cacheControl := "no-cache"
		if !fallback && strings.HasPrefix(p, "assets/") {
			cacheControl = "public, max-age=31536000, immutable"
		}
		compressible := compressibleExt[pathpkg.Ext(resolved)]

		// Gzip path (GET only, no Range — a byte range of a compressed body
		// would be meaningless to the client).
		if r.Method == http.MethodGet && compressible &&
			r.Header.Get("Range") == "" && acceptsGzip(r) {
			if serveGzipped(w, sub, resolved, cacheControl) {
				return
			}
			// Fall through to the plain path on any read/compress failure.
		}

		if compressible {
			w.Header().Set("Vary", "Accept-Encoding")
		}
		w.Header().Set("Cache-Control", cacheControl)
		if fallback {
			http.ServeFileFS(w, r, sub, "index.html")
			return
		}
		files.ServeHTTP(w, r)
	})
}

// serveGzipped writes the named embedded file gzip-encoded. It reports false
// (having written nothing) when the file shouldn't be compressed.
func serveGzipped(w http.ResponseWriter, sub fs.FS, name, cacheControl string) bool {
	raw, err := fs.ReadFile(sub, name)
	if err != nil || len(raw) < minGzipSize {
		return false
	}
	var buf bytes.Buffer
	gz := gzipWriters.Get().(*gzip.Writer)
	gz.Reset(&buf)
	_, werr := gz.Write(raw)
	cerr := gz.Close()
	gzipWriters.Put(gz)
	if werr != nil || cerr != nil {
		return false
	}
	h := w.Header()
	h.Set("Content-Type", contentType(name, raw))
	h.Set("Content-Encoding", "gzip")
	h.Set("Vary", "Accept-Encoding")
	h.Set("Cache-Control", cacheControl)
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	return true
}
