package nextgin

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func gunzipAll(t *testing.T, b []byte) string {
	t.Helper()
	gr, err := gzip.NewReader(strings.NewReader(string(b)))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip ReadAll: %v", err)
	}
	return string(out)
}

const compressManifest = `{
  "version": 1, "buildId": "b1", "nextVersion": "16.4.6", "basePath": "", "trailingSlash": false,
  "worker": {"dir": "server", "entry": "server/nextgin-worker.cjs"},
  "staticFiles": [],
  "prerendered": [
    {"pathname": "/", "file": "prerendered/index.html", "status": 200, "headers": {"content-type": "text/html; charset=utf-8"}}
  ],
  "bypass": []
}`

func TestPrerenderedGzipAndETag(t *testing.T) {
	m, err := ParseManifest([]byte(compressManifest))
	if err != nil {
		t.Fatal(err)
	}
	largeHTML := "<html><body>" + strings.Repeat("<p>nextgin prerendered content</p>", 40) + "</body></html>"
	fsys := fstest.MapFS{
		"prerendered/index.html": {Data: []byte(largeHTML)},
	}
	h, err := NewHandler(m, fsys, http.NotFoundHandler(), HandlerOptions{DebugHeaders: true})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	if got := gunzipAll(t, rec.Body.Bytes()); got != largeHTML {
		t.Fatalf("gunzipped body mismatch (len %d vs %d)", len(got), len(largeHTML))
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	req304 := httptest.NewRequest(http.MethodGet, "/", nil)
	req304.Header.Set("Accept-Encoding", "gzip")
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("304 status = %d", rec304.Code)
	}

	// Plain request without Accept-Encoding gets uncompressed body.
	recPlain := httptest.NewRecorder()
	h.ServeHTTP(recPlain, httptest.NewRequest(http.MethodGet, "/", nil))
	if recPlain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain request got Content-Encoding=%q", recPlain.Header().Get("Content-Encoding"))
	}
	if recPlain.Body.String() != largeHTML {
		t.Fatalf("plain body mismatch")
	}
}

func TestDynamicSSRStreamingGzip(t *testing.T) {
	m, err := ParseManifest([]byte(testManifest))
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(m, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "<shell>")
		w.(http.Flusher).Flush()
		io.WriteString(w, "<suspended/>")
	}), HandlerOptions{DisablePrerendered: true})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/todos", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q", rec.Header().Get("Content-Encoding"))
	}
	if !rec.Flushed {
		t.Fatal("expected Flushed=true on underlying ResponseWriter")
	}
	if got := gunzipAll(t, rec.Body.Bytes()); got != "<shell><suspended/>" {
		t.Fatalf("got %q", got)
	}
}

func TestGzipSkipsBinaryAndEncodedAndDisabled(t *testing.T) {
	m, err := ParseManifest([]byte(testManifest))
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(m, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/img":
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "pngbytes")
		case "/pre":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "br")
			io.WriteString(w, "brbytes")
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "plain")
		}
	}), HandlerOptions{DisablePrerendered: true})
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/img", "/pre", "/empty"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("Content-Encoding") == "gzip" {
			t.Fatalf("path %s should not be gzipped", path)
		}
	}

	// DisableCompression: true
	hOff, err := NewHandler(m, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "uncompressed")
	}), HandlerOptions{DisablePrerendered: true, DisableCompression: true})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/todos", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	hOff.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "uncompressed" {
		t.Fatalf("DisableCompression failed: ce=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.String())
	}
}
