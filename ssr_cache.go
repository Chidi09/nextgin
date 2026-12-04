package nextgin

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultSSRCacheMaxEntries   = 512
	defaultSSRCacheMaxBodyBytes = 2 << 20 // 2 MiB
	defaultRevalidateTimeout    = 30 * time.Second
)

// SSRCacheConfig configures the optional Go-side micro-cache and singleflight
// coalescing layer for dynamic / ISR responses from Next.js workers.
//
// Only responses that explicitly opt into shared caching via
// `Cache-Control: s-maxage=<seconds>` (with optional `stale-while-revalidate`)
// and have no per-user credentials or Set-Cookie headers are cached.
type SSRCacheConfig struct {
	// Enabled turns on the Go-side SSR micro-cache and singleflight coalescer.
	Enabled bool
	// MaxEntries caps the number of cached responses (LRU evicted). Default 512.
	MaxEntries int
	// MaxBodyBytes skips caching responses larger than this size. Default 2 MiB.
	MaxBodyBytes int64
	// BypassCookies lists cookie names that bypass the cache when present.
	// When empty (default, fail-closed), any request with a Cookie header
	// bypasses the cache.
	BypassCookies []string
}

type ssrCacheEntry struct {
	key        string
	path       string
	status     int
	headers    http.Header
	body       []byte
	freshUntil time.Time
	staleUntil time.Time

	revalidating bool
	lastHit      atomic.Int64
}

type ssrFlight struct {
	headersReady chan struct{}
	readyOnce    sync.Once
	done         chan struct{}
	cacheable    bool
	entry        *ssrCacheEntry
}

func (f *ssrFlight) markReady(cacheable bool) {
	f.readyOnce.Do(func() {
		f.cacheable = cacheable
		close(f.headersReady)
	})
}

type ssrCache struct {
	cfg           SSRCacheConfig
	bypassCookies map[string]struct{}

	mu       sync.RWMutex
	entries  map[string]*ssrCacheEntry
	inflight map[string]*ssrFlight

	clock     atomic.Int64
	hits      atomic.Int64
	staleHits atomic.Int64
	coalesced atomic.Int64
	misses    atomic.Int64
	evictions atomic.Int64
	purges    atomic.Int64
}

func newSSRCache(cfg SSRCacheConfig) *ssrCache {
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = defaultSSRCacheMaxEntries
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultSSRCacheMaxBodyBytes
	}
	var bypass map[string]struct{}
	if len(cfg.BypassCookies) > 0 {
		bypass = make(map[string]struct{}, len(cfg.BypassCookies))
		for _, name := range cfg.BypassCookies {
			if name != "" {
				bypass[name] = struct{}{}
			}
		}
	}
	return &ssrCache{
		cfg:           cfg,
		bypassCookies: bypass,
		entries:       make(map[string]*ssrCacheEntry, min(cfg.MaxEntries, 64)),
		inflight:      make(map[string]*ssrFlight),
	}
}

func (c *ssrCache) canUseCache(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.Header.Get("Authorization") != "" ||
		r.Header.Get("Next-Action") != "" ||
		r.Header.Get("x-prerender-revalidate") != "" {
		return false
	}
	reqCC := strings.ToLower(r.Header.Get("Cache-Control"))
	if strings.Contains(reqCC, "no-store") || strings.Contains(reqCC, "no-cache") {
		return false
	}
	if _, err := r.Cookie(draftModeCookie); err == nil {
		return false
	}
	if len(c.bypassCookies) == 0 {
		return r.Header.Get("Cookie") == ""
	}
	for _, ck := range r.Cookies() {
		if _, skip := c.bypassCookies[ck.Name]; skip {
			return false
		}
	}
	return true
}

func ssrCacheKey(r *http.Request) string {
	var enc string
	if ae := strings.ToLower(r.Header.Get("Accept-Encoding")); strings.Contains(ae, "gzip") {
		enc = "gzip"
	}
	return r.URL.RequestURI() + "\x00" +
		r.Header.Get("RSC") + "\x00" +
		r.Header.Get("Next-Router-Prefetch") + "\x00" +
		enc
}

// Purge removes cached entries matching prefix, or clears all entries when
// prefix is empty.
func (c *ssrCache) Purge(prefix string) {
	c.purges.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if prefix == "" {
		clear(c.entries)
		return
	}
	for k, e := range c.entries {
		if strings.HasPrefix(e.path, prefix) {
			delete(c.entries, k)
		}
	}
}

// Stats returns a snapshot of SSR cache counters.
func (c *ssrCache) Stats() *SSRCacheStats {
	c.mu.RLock()
	entries := len(c.entries)
	c.mu.RUnlock()
	return &SSRCacheStats{
		Entries:   entries,
		Hits:      c.hits.Load(),
		StaleHits: c.staleHits.Load(),
		Coalesced: c.coalesced.Load(),
		Misses:    c.misses.Load(),
		Evictions: c.evictions.Load(),
		Purges:    c.purges.Load(),
	}
}

func (c *ssrCache) serve(w http.ResponseWriter, r *http.Request, upstream http.Handler, debugHeaders bool) {
	if upstream == nil {
		http.NotFound(w, r)
		return
	}
	key := ssrCacheKey(r)
	now := time.Now()

	// Fast concurrent read path for fresh cache hits.
	c.mu.RLock()
	if e, ok := c.entries[key]; ok && now.Before(e.freshUntil) {
		e.lastHit.Store(c.clock.Add(1))
		c.mu.RUnlock()
		c.hits.Add(1)
		writeCachedEntry(w, r, e, "cache-hit", debugHeaders)
		return
	}
	c.mu.RUnlock()

	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		if now.Before(e.freshUntil) {
			e.lastHit.Store(c.clock.Add(1))
			c.mu.Unlock()
			c.hits.Add(1)
			writeCachedEntry(w, r, e, "cache-hit", debugHeaders)
			return
		}
		if now.Before(e.staleUntil) {
			e.lastHit.Store(c.clock.Add(1))
			needRevalidate := !e.revalidating
			if needRevalidate {
				e.revalidating = true
			}
			c.mu.Unlock()
			if needRevalidate {
				go c.revalidateInBackground(key, r, upstream)
			}
			c.staleHits.Add(1)
			writeCachedEntry(w, r, e, "cache-stale", debugHeaders)
			return
		}
		// Expired past stale window: remove before coalescing a fresh render.
		delete(c.entries, key)
	}

	if flight, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-flight.headersReady:
		case <-r.Context().Done():
			return
		}
		if !flight.cacheable {
			// Leader is streaming or uncacheable: forward directly without waiting.
			if debugHeaders {
				w.Header().Set("X-Nextgin-Source", "worker")
			}
			upstream.ServeHTTP(w, r)
			return
		}
		select {
		case <-flight.done:
		case <-r.Context().Done():
			return
		}
		if flight.entry != nil {
			c.coalesced.Add(1)
			writeCachedEntry(w, r, flight.entry, "cache-coalesced", debugHeaders)
			return
		}
		if debugHeaders {
			w.Header().Set("X-Nextgin-Source", "worker")
		}
		upstream.ServeHTTP(w, r)
		return
	}

	flight := &ssrFlight{
		headersReady: make(chan struct{}),
		done:         make(chan struct{}),
	}
	c.inflight[key] = flight
	c.mu.Unlock()
	c.misses.Add(1)

	cw := &ssrCaptureWriter{
		w:        w,
		maxBytes: c.cfg.MaxBodyBytes,
		onHeader: func(status int, h http.Header) (bool, time.Duration, time.Duration) {
			ok, maxAge, swr := evaluateSSRCacheability(status, h)
			flight.markReady(ok)
			return ok, maxAge, swr
		},
	}

	defer func() {
		flight.markReady(false)
		var stored *ssrCacheEntry
		if cw.cacheable && !cw.overflow && cw.wroteHeader {
			now := time.Now()
			stored = &ssrCacheEntry{
				key:        key,
				path:       r.URL.Path,
				status:     cw.status,
				headers:    cloneResponseHeaders(cw.headers),
				body:       bytes.Clone(cw.buf.Bytes()),
				freshUntil: now.Add(cw.sMaxAge),
				staleUntil: now.Add(cw.sMaxAge + cw.swr),
			}
		}

		c.mu.Lock()
		if stored != nil {
			c.putLocked(stored)
		}
		delete(c.inflight, key)
		c.mu.Unlock()

		flight.entry = stored
		close(flight.done)
	}()

	if debugHeaders {
		w.Header().Set("X-Nextgin-Source", "worker")
	}
	upstream.ServeHTTP(cw, r)
}

func (c *ssrCache) putLocked(entry *ssrCacheEntry) {
	entry.lastHit.Store(c.clock.Add(1))
	c.entries[entry.key] = entry
	for len(c.entries) > c.cfg.MaxEntries {
		var victimKey string
		var oldestSeq int64
		for k, e := range c.entries {
			if k == entry.key {
				continue
			}
			seq := e.lastHit.Load()
			if victimKey == "" || seq < oldestSeq {
				victimKey = k
				oldestSeq = seq
			}
		}
		if victimKey == "" {
			break
		}
		delete(c.entries, victimKey)
		c.evictions.Add(1)
	}
}

func (c *ssrCache) revalidateInBackground(key string, origReq *http.Request, upstream http.Handler) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(origReq.Context()), defaultRevalidateTimeout)
	defer cancel()

	req := origReq.Clone(ctx)
	bw := &ssrBufferedWriter{maxBytes: c.cfg.MaxBodyBytes}

	defer func() {
		var updated *ssrCacheEntry
		if bw.cacheable && !bw.overflow && bw.wroteHeader {
			now := time.Now()
			updated = &ssrCacheEntry{
				key:        key,
				path:       req.URL.Path,
				status:     bw.status,
				headers:    cloneResponseHeaders(bw.headers),
				body:       bytes.Clone(bw.buf.Bytes()),
				freshUntil: now.Add(bw.sMaxAge),
				staleUntil: now.Add(bw.sMaxAge + bw.swr),
			}
		}
		c.mu.Lock()
		if updated != nil {
			c.putLocked(updated)
		} else if existing, ok := c.entries[key]; ok {
			existing.revalidating = false
		}
		c.mu.Unlock()
	}()

	upstream.ServeHTTP(bw, req)
}

func writeCachedEntry(w http.ResponseWriter, r *http.Request, e *ssrCacheEntry, source string, debugHeaders bool) {
	dst := w.Header()
	for k, vs := range e.headers {
		dst[k] = append([]string(nil), vs...)
	}
	if debugHeaders {
		dst.Set("X-Nextgin-Source", source)
	}
	w.WriteHeader(e.status)
	if r.Method != http.MethodHead && len(e.body) > 0 {
		_, _ = w.Write(e.body)
	}
}

func cloneResponseHeaders(src http.Header) http.Header {
	dst := src.Clone()
	dst.Del("X-Nextgin-Source")
	return dst
}

// evaluateSSRCacheability checks whether a response is safe and eligible for
// shared Go-side caching based on status, Set-Cookie, Vary, Content-Type, and
// Cache-Control directives.
func evaluateSSRCacheability(status int, h http.Header) (ok bool, sMaxAge, swr time.Duration) {
	if status != http.StatusOK {
		return false, 0, 0
	}
	if len(h.Values("Set-Cookie")) > 0 {
		return false, 0, 0
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	if strings.HasPrefix(ct, "text/event-stream") {
		return false, 0, 0
	}
	for _, varyVal := range h.Values("Vary") {
		for _, tok := range strings.Split(varyVal, ",") {
			switch strings.TrimSpace(strings.ToLower(tok)) {
			case "*", "cookie", "authorization":
				return false, 0, 0
			}
		}
	}
	sMaxAge, swr, cacheable := parseCacheControl(h.Get("Cache-Control"))
	if !cacheable || sMaxAge <= 0 {
		return false, 0, 0
	}
	return true, sMaxAge, swr
}

func parseCacheControl(cc string) (sMaxAge, swr time.Duration, ok bool) {
	if cc == "" {
		return 0, 0, false
	}
	for _, part := range strings.Split(cc, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			continue
		}
		if part == "private" || part == "no-store" || part == "no-cache" {
			return 0, 0, false
		}
		if strings.HasPrefix(part, "s-maxage=") {
			secs, err := strconv.Atoi(strings.TrimPrefix(part, "s-maxage="))
			if err == nil && secs > 0 {
				sMaxAge = time.Duration(secs) * time.Second
			}
		} else if strings.HasPrefix(part, "stale-while-revalidate=") {
			secs, err := strconv.Atoi(strings.TrimPrefix(part, "stale-while-revalidate="))
			if err == nil && secs > 0 {
				swr = time.Duration(secs) * time.Second
			}
		}
	}
	return sMaxAge, swr, sMaxAge > 0
}

type ssrCaptureWriter struct {
	w           http.ResponseWriter
	maxBytes    int64
	onHeader    func(status int, h http.Header) (bool, time.Duration, time.Duration)
	wroteHeader bool
	status      int
	headers     http.Header
	cacheable   bool
	sMaxAge     time.Duration
	swr         time.Duration
	overflow    bool
	buf         bytes.Buffer
}

func (cw *ssrCaptureWriter) Header() http.Header {
	return cw.w.Header()
}

func (cw *ssrCaptureWriter) WriteHeader(code int) {
	if cw.wroteHeader {
		return
	}
	cw.wroteHeader = true
	cw.status = code
	cw.headers = cw.w.Header().Clone()
	if cw.onHeader != nil {
		cw.cacheable, cw.sMaxAge, cw.swr = cw.onHeader(code, cw.headers)
	}
	cw.w.WriteHeader(code)
}

func (cw *ssrCaptureWriter) Write(p []byte) (int, error) {
	if !cw.wroteHeader {
		cw.WriteHeader(http.StatusOK)
	}
	if cw.cacheable && !cw.overflow {
		if int64(cw.buf.Len()+len(p)) <= cw.maxBytes {
			cw.buf.Write(p)
		} else {
			cw.overflow = true
			cw.buf.Reset()
		}
	}
	return cw.w.Write(p)
}

func (cw *ssrCaptureWriter) Flush() {
	if f, ok := cw.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (cw *ssrCaptureWriter) Unwrap() http.ResponseWriter {
	return cw.w
}

type ssrBufferedWriter struct {
	maxBytes    int64
	headers     http.Header
	wroteHeader bool
	status      int
	cacheable   bool
	sMaxAge     time.Duration
	swr         time.Duration
	overflow    bool
	buf         bytes.Buffer
}

func (bw *ssrBufferedWriter) Header() http.Header {
	if bw.headers == nil {
		bw.headers = make(http.Header)
	}
	return bw.headers
}

func (bw *ssrBufferedWriter) WriteHeader(code int) {
	if bw.wroteHeader {
		return
	}
	bw.wroteHeader = true
	bw.status = code
	bw.cacheable, bw.sMaxAge, bw.swr = evaluateSSRCacheability(code, bw.headers)
}

func (bw *ssrBufferedWriter) Write(p []byte) (int, error) {
	if !bw.wroteHeader {
		bw.WriteHeader(http.StatusOK)
	}
	if bw.cacheable && !bw.overflow {
		if int64(bw.buf.Len()+len(p)) <= bw.maxBytes {
			bw.buf.Write(p)
		} else {
			bw.overflow = true
			bw.buf.Reset()
		}
	}
	return len(p), nil
}
