package nextgin

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func newTestCachedHandler(t *testing.T, cfg SSRCacheConfig, upstream http.Handler) *Handler {
	t.Helper()
	m, err := ParseManifest([]byte(testManifest))
	if err != nil {
		t.Fatal(err)
	}
	fsys := fstest.MapFS{
		"static/_next/static/chunks/a.js": {Data: []byte("console.log(1)")},
		"static/robots.txt":               {Data: []byte("User-agent: *\n")},
		"static/mw/logo.png":              {Data: []byte("png")},
		"prerendered/index.html":          {Data: []byte("<html>home</html>")},
		"prerendered/about.html":          {Data: []byte("<html>about</html>")},
		"prerendered/old.html":            {Data: []byte("<html>old</html>")},
	}
	cfg.Enabled = true
	h, err := NewHandler(m, fsys, upstream, HandlerOptions{
		DebugHeaders: true,
		SSRCache:     &cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSSRCacheHitAndPurge(t *testing.T) {
	var calls atomic.Int64
	h := newTestCachedHandler(t, SSRCacheConfig{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "s-maxage=60, stale-while-revalidate=300")
		fmt.Fprintf(w, "render-%d", n)
	}))

	// Miss -> worker
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/todos", nil))
	if rec.Body.String() != "render-1" || rec.Header().Get("X-Nextgin-Source") != "worker" {
		t.Fatalf("miss: body=%q source=%q", rec.Body.String(), rec.Header().Get("X-Nextgin-Source"))
	}

	// Hit -> cache-hit
	for i := 0; i < 4; i++ {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/todos", nil))
		if rec.Body.String() != "render-1" || rec.Header().Get("X-Nextgin-Source") != "cache-hit" {
			t.Fatalf("hit %d: body=%q source=%q", i, rec.Body.String(), rec.Header().Get("X-Nextgin-Source"))
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}

	// HEAD uses cached headers without body
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/todos", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Purge prefix
	h.PurgeSSRCache("/todos")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/todos", nil))
	if rec.Body.String() != "render-2" || calls.Load() != 2 {
		t.Fatalf("after purge: body=%q calls=%d", rec.Body.String(), calls.Load())
	}
}

func TestSSRCacheSingleflightCoalesce(t *testing.T) {
	var calls atomic.Int64
	gate := make(chan struct{})
	h := newTestCachedHandler(t, SSRCacheConfig{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		<-gate
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "s-maxage=60")
		fmt.Fprintf(w, "coalesced-%d", n)
	}))

	const nReq = 20
	var wg sync.WaitGroup
	bodies := make([]string, nReq)
	for i := 0; i < nReq; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/feed", nil))
			bodies[idx] = rec.Body.String()
		}(i)
	}

	time.Sleep(40 * time.Millisecond)
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 coalesced upstream call, got %d", calls.Load())
	}
	for i, b := range bodies {
		if b != "coalesced-1" {
			t.Fatalf("req %d body = %q, want coalesced-1", i, b)
		}
	}
}

func TestSSRCacheStaleWhileRevalidate(t *testing.T) {
	var calls atomic.Int64
	h := newTestCachedHandler(t, SSRCacheConfig{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "s-maxage=1, stale-while-revalidate=60")
		fmt.Fprintf(w, "v%d", n)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swr", nil))
	if rec.Body.String() != "v1" {
		t.Fatalf("initial = %q", rec.Body.String())
	}

	// Force entry into stale window.
	key := ssrCacheKey(httptest.NewRequest(http.MethodGet, "/swr", nil))
	h.cache.mu.Lock()
	h.cache.entries[key].freshUntil = time.Now().Add(-time.Second)
	h.cache.entries[key].staleUntil = time.Now().Add(time.Minute)
	h.cache.mu.Unlock()

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swr", nil))
	if rec.Body.String() != "v1" || rec.Header().Get("X-Nextgin-Source") != "cache-stale" {
		t.Fatalf("stale serve: body=%q source=%q", rec.Body.String(), rec.Header().Get("X-Nextgin-Source"))
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swr", nil))
		if rec.Body.String() == "v2" && rec.Header().Get("X-Nextgin-Source") == "cache-hit" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("background revalidation did not refresh entry (calls=%d)", calls.Load())
}

func TestSSRCacheUncacheableStreamingDoesNotBlock(t *testing.T) {
	var calls atomic.Int64
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

	h := newTestCachedHandler(t, SSRCacheConfig{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "chunk1;")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		fmt.Fprintf(w, "chunk2-%d", n)
	}))

	firstDone := make(chan string, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))
		firstDone <- rec.Body.String()
	}()

	<-firstStarted
	// Second request must not wait for releaseFirst once headers are known uncacheable.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if rec2.Body.String() != "chunk1;chunk2-2" {
		t.Fatalf("second request body = %q", rec2.Body.String())
	}

	close(releaseFirst)
	if got := <-firstDone; got != "chunk1;chunk2-1" {
		t.Fatalf("first request body = %q", got)
	}
}

func TestSSRCacheBypassRulesAndBounds(t *testing.T) {
	var calls atomic.Int64
	h := newTestCachedHandler(t, SSRCacheConfig{
		MaxEntries:    2,
		MaxBodyBytes:  16,
		BypassCookies: []string{"session"},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/set-cookie" {
			w.Header().Add("Set-Cookie", "a=1")
		}
		if r.URL.Path == "/vary-cookie" {
			w.Header().Set("Vary", "Accept-Encoding, Cookie")
		}
		if r.URL.Path == "/private" {
			w.Header().Set("Cache-Control", "private, s-maxage=60")
		} else {
			w.Header().Set("Cache-Control", "s-maxage=60")
		}
		if r.URL.Path == "/big" {
			io.WriteString(w, strings.Repeat("x", 32))
			return
		}
		fmt.Fprintf(w, "r%d", n)
	}))

	// Non-bypass cookie is cached; bypass cookie ("session") is not cached.
	r1 := httptest.NewRequest(http.MethodGet, "/p", nil)
	r1.Header.Set("Cookie", "theme=dark")
	h.ServeHTTP(httptest.NewRecorder(), r1)
	h.ServeHTTP(httptest.NewRecorder(), r1)
	if calls.Load() != 1 {
		t.Fatalf("non-bypass cookie should cache, calls=%d", calls.Load())
	}

	r2 := httptest.NewRequest(http.MethodGet, "/p", nil)
	r2.Header.Set("Cookie", "session=secret")
	h.ServeHTTP(httptest.NewRecorder(), r2)
	h.ServeHTTP(httptest.NewRecorder(), r2)
	if calls.Load() != 3 {
		t.Fatalf("bypass cookie should not cache, calls=%d", calls.Load())
	}

	// Authorization header bypasses cache.
	rAuth := httptest.NewRequest(http.MethodGet, "/p", nil)
	rAuth.Header.Set("Authorization", "Bearer tok")
	h.ServeHTTP(httptest.NewRecorder(), rAuth)
	if calls.Load() != 4 {
		t.Fatalf("Authorization should bypass, calls=%d", calls.Load())
	}

	// Set-Cookie, Vary: Cookie, private, and oversized body are never cached.
	for _, path := range []string{"/set-cookie", "/vary-cookie", "/private", "/big"} {
		before := calls.Load()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		if calls.Load() != before+2 {
			t.Fatalf("path %s should not be cached (calls %d -> %d)", path, before, calls.Load())
		}
	}

	// MaxEntries=2 LRU eviction: /p is in cache; adding /q and /r evicts /p.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/q", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/r", nil))
	before := calls.Load()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/p", nil))
	if calls.Load() != before+1 {
		t.Fatalf("/p should have been evicted by LRU (calls=%d, before=%d)", calls.Load(), before)
	}
}
