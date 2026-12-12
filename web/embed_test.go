package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func firstAsset(t *testing.T, ext string) string {
	t.Helper()
	sub, err := Assets()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(sub, "assets")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ext) {
			return "assets/" + e.Name()
		}
	}
	t.Fatalf("no %s asset in dist/assets", ext)
	return ""
}

func get(t *testing.T, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	return rec
}

func TestHandlerGzipsJSAsset(t *testing.T) {
	asset := firstAsset(t, ".js")
	sub, err := Assets()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fs.ReadFile(sub, asset)
	if err != nil {
		t.Fatal(err)
	}

	rec := get(t, "/"+asset, map[string]string{"Accept-Encoding": "gzip"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Fatalf("Vary = %q, want it to contain Accept-Encoding", got)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable hashed-asset caching", rec.Header().Get("Cache-Control"))
	}
	gz, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	inflated, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inflated, raw) {
		t.Fatal("gzipped body does not inflate to the embedded asset")
	}
	if rec.Body.Len() >= len(raw) {
		t.Fatalf("gzipped body (%d B) not smaller than raw (%d B)", rec.Body.Len(), len(raw))
	}
}

func TestHandlerServesPlainWithoutAcceptEncoding(t *testing.T) {
	asset := firstAsset(t, ".js")
	sub, err := Assets()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fs.ReadFile(sub, asset)
	if err != nil {
		t.Fatal(err)
	}

	rec := get(t, "/"+asset, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want none without Accept-Encoding: gzip", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatal("plain body differs from the embedded asset")
	}
}

func TestHandlerSPAFallback(t *testing.T) {
	rec := get(t, "/desktops", map[string]string{"Accept-Encoding": "gzip"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `id="root"`) {
		t.Fatal("SPA fallback did not serve index.html")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache for the fallback", got)
	}
}
