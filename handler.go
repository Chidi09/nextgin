package nextgin

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"time"
)

// draftModeCookie is set by Next.js draftMode().enable(); such requests must
// render dynamically.
const draftModeCookie = "__prerender_bypass"

// HandlerOptions tunes the core handler.
type HandlerOptions struct {
	// DisablePrerendered sends every page request to Next.js, even fully
	// static ones. Enable this if you call revalidatePath/revalidateTag on
	// pages that were prerendered with revalidate=false.
	DisablePrerendered bool
	// DisableCompression disables Go-side gzip compression.
	DisableCompression bool
	// DebugHeaders adds `X-Nextgin-Source: static|prerendered|worker` to
	// responses so you can see which layer answered.
	DebugHeaders bool
	// SSRCache enables optional Go-side micro-caching and singleflight
	// coalescing for dynamic / ISR responses from Next.js workers.
	SSRCache *SSRCacheConfig
}

// Handler is the engine-agnostic core: an http.Handler that serves build
// assets and fully static pages from the .nextgin output and streams
// everything else (SSR, RSC, Server Actions, ISR, middleware, redirects)
// from the Next.js workers.
//
// Mount it anywhere: net/http, chi (r.NotFound(h.ServeHTTP)), or Gin via
// App.MountFrontend / gin.WrapH.
type Handler struct {
	m        *Manifest
	assets   fs.FS
	upstream http.Handler
	opts     HandlerOptions
	cache    *ssrCache

	static    map[string]*StaticFile
	pre       map[string]*prerendered
	nextBuild string // basePath + "/_next/static/"

	staticHits         atomic.Int64
	prerenderedHits    atomic.Int64
	prerenderedRSCHits atomic.Int64
	workerForwards     atomic.Int64
}

type prerendered struct {
	entry       *Prerender
	body        []byte
	etag        string
	gzipBody    []byte
	gzipETag    string
	rscBody     []byte
	rscETag     string
	rscGzipBody []byte
	rscGzipETag string
}

// NewHandler builds the core handler. assets is the .nextgin directory (or an
// embedded copy of it); upstream receives requests Go cannot answer itself,
// usually a *Pool.
func NewHandler(m *Manifest, assets fs.FS, upstream http.Handler, opts HandlerOptions) (*Handler, error) {
	h := &Handler{
		m:         m,
		assets:    assets,
		upstream:  upstream,
		opts:      opts,
		static:    make(map[string]*StaticFile, len(m.StaticFiles)),
		pre:       make(map[string]*prerendered, len(m.Prerendered)),
		nextBuild: m.BasePath + "/_next/static/",
	}
	if opts.SSRCache != nil && opts.SSRCache.Enabled {
		h.cache = newSSRCache(*opts.SSRCache)
	}
	for i := range m.StaticFiles {
		f := &m.StaticFiles[i]
		h.static[f.Pathname] = f
	}
	if !opts.DisablePrerendered {
		// Prerendered pages are small; keep them in memory with a strong ETag.
		for i := range m.Prerendered {
			e := &m.Prerendered[i]
			body, err := fs.ReadFile(assets, e.File)
			if err != nil {
				return nil, fmt.Errorf("nextgin: prerendered %s: %w", e.Pathname, err)
			}
			sum := sha256.Sum256(body)
			etag := `"` + base64.RawURLEncoding.EncodeToString(sum[:16]) + `"`
			var gzBody []byte
			var gzETag string
			if !opts.DisableCompression {
				if gb, ok := gzipBytes(body); ok {
					gzBody = gb
					gzETag = gzipETag(etag)
				}
			}
			pr := &prerendered{
				entry:    e,
				body:     body,
				etag:     etag,
				gzipBody: gzBody,
				gzipETag: gzETag,
			}
			if e.RSCFile != "" {
				rscBody, err := fs.ReadFile(assets, e.RSCFile)
				if err != nil {
					return nil, fmt.Errorf("nextgin: prerendered rsc %s: %w", e.Pathname, err)
				}
				rsum := sha256.Sum256(rscBody)
				rETag := `"` + base64.RawURLEncoding.EncodeToString(rsum[:16]) + `"`
				pr.rscBody = rscBody
				pr.rscETag = rETag
				if !opts.DisableCompression {
					if gb, ok := gzipBytes(rscBody); ok {
						pr.rscGzipBody = gb
						pr.rscGzipETag = gzipETag(rETag)
					}
				}
			}
			h.pre[e.Pathname] = pr
		}
	}
	return h, nil
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// Server Actions, form posts, route handlers with bodies.
		h.forward(w, r)
		return
	}
	if isRSCRequest(r) {
		p := r.URL.Path
		if h.canServeStaticRSC(r) {
			if pr, ok := h.pre[p]; ok && len(pr.rscBody) > 0 {
				if extra, bypass := h.m.evaluate(p); !bypass {
					h.servePrerenderedRSC(w, r, pr, extra)
					return
				}
			}
		}
		// Dynamic RSC navigations/prefetches/actions go to the worker.
		h.forward(w, r)
		return
	}

	p := r.URL.Path
	if f, ok := h.static[p]; ok {
		if strings.HasPrefix(p, h.nextBuild) {
			// Content-hashed build output: always safe to serve directly.
			h.serveStatic(w, r, f, nil)
			return
		}
		if extra, bypass := h.m.evaluate(p); !bypass {
			h.serveStatic(w, r, f, extra)
			return
		}
	}

	if pr, ok := h.pre[p]; ok && h.canServePrerendered(r) {
		if extra, bypass := h.m.evaluate(p); !bypass {
			h.servePrerendered(w, r, pr, extra)
			return
		}
	}

	h.forward(w, r)
}

func (h *Handler) source(w http.ResponseWriter, s string) {
	if h.opts.DebugHeaders {
		w.Header().Set("X-Nextgin-Source", s)
	}
}

func (h *Handler) forward(w http.ResponseWriter, r *http.Request) {
	h.workerForwards.Add(1)
	if !h.opts.DisableCompression && acceptsGzip(r) {
		gzw := newGzipResponseWriter(w)
		defer gzw.Close()
		w = gzw
	}
	if h.cache != nil && h.cache.canUseCache(r) {
		h.cache.serve(w, r, h.upstream, h.opts.DebugHeaders)
		return
	}
	h.source(w, "worker")
	if h.upstream == nil {
		http.NotFound(w, r)
		return
	}
	h.upstream.ServeHTTP(w, r)
}

// Stats returns a snapshot of handler routing and SSR cache counters.
func (h *Handler) Stats() *HandlerStats {
	out := &HandlerStats{
		StaticHits:         h.staticHits.Load(),
		PrerenderedHits:    h.prerenderedHits.Load(),
		PrerenderedRSCHits: h.prerenderedRSCHits.Load(),
		WorkerForwards:     h.workerForwards.Load(),
	}
	if h.cache != nil {
		out.Cache = h.cache.Stats()
	}
	return out
}

// PurgeSSRCache evicts cached SSR entries whose path starts with prefix, or
// clears the entire SSR cache when prefix is empty.
func (h *Handler) PurgeSSRCache(prefix string) {
	if h.cache != nil {
		h.cache.Purge(prefix)
	}
}

func isRSCRequest(r *http.Request) bool {
	return r.Header.Get("RSC") == "1" ||
		r.Header.Get("Next-Action") != "" ||
		r.URL.Query().Has("_rsc")
}

func (h *Handler) canServeStaticRSC(r *http.Request) bool {
	if r.Header.Get("RSC") != "1" || !r.URL.Query().Has("_rsc") {
		return false
	}
	if r.Header.Get("Next-Action") != "" ||
		r.Header.Get("Next-Router-Segment-Prefetch") != "" ||
		r.Header.Get("Next-Router-State-Tree") != "" {
		return false
	}
	return h.canServePrerendered(r)
}

func (h *Handler) canServePrerendered(r *http.Request) bool {
	if r.Header.Get("x-prerender-revalidate") != "" {
		return false // on-demand revalidation request
	}
	if _, err := r.Cookie(draftModeCookie); err == nil {
		return false
	}
	return true
}

func setHeaders(w http.ResponseWriter, hv map[string]HeaderValues, extra http.Header) {
	dst := w.Header()
	for k, vs := range hv {
		dst[http.CanonicalHeaderKey(k)] = append([]string(nil), vs...)
	}
	for k, vs := range extra {
		dst[k] = vs
	}
}

func (h *Handler) serveStatic(w http.ResponseWriter, r *http.Request, f *StaticFile, extra http.Header) {
	file, err := h.assets.Open(f.File)
	if err != nil {
		h.forward(w, r) // let Next.js produce its 404 page
		return
	}
	defer file.Close()

	var modTime time.Time
	if st, err := file.Stat(); err == nil {
		modTime = st.ModTime()
	}
	setHeaders(w, f.Headers, extra)
	h.source(w, "static")
	h.staticHits.Add(1)
	if rs, ok := file.(io.ReadSeeker); ok {
		// Content-Type is derived from the file name when not set.
		http.ServeContent(w, r, path.Base(f.File), modTime, rs)
		return
	}
	body, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, path.Base(f.File), modTime, bytes.NewReader(body))
}

func (h *Handler) servePrerenderedRSC(w http.ResponseWriter, r *http.Request, pr *prerendered, extra http.Header) {
	setHeaders(w, pr.entry.RSCHeaders, extra)
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/x-component")
	}
	h.source(w, "prerendered-rsc")
	h.prerenderedRSCHits.Add(1)
	if !h.opts.DisableCompression {
		appendVary(w.Header(), "Accept-Encoding")
		if len(pr.rscGzipBody) > 0 && acceptsGzip(r) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("ETag", pr.rscGzipETag)
			http.ServeContent(w, r, path.Base(pr.entry.RSCFile), time.Time{}, bytes.NewReader(pr.rscGzipBody))
			return
		}
	}
	w.Header().Set("ETag", pr.rscETag)
	http.ServeContent(w, r, path.Base(pr.entry.RSCFile), time.Time{}, bytes.NewReader(pr.rscBody))
}

func (h *Handler) servePrerendered(w http.ResponseWriter, r *http.Request, pr *prerendered, extra http.Header) {
	setHeaders(w, pr.entry.Headers, extra)
	h.source(w, "prerendered")
	h.prerenderedHits.Add(1)
	if !h.opts.DisableCompression {
		appendVary(w.Header(), "Accept-Encoding")
		if len(pr.gzipBody) > 0 && acceptsGzip(r) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("ETag", pr.gzipETag)
			http.ServeContent(w, r, path.Base(pr.entry.File), time.Time{}, bytes.NewReader(pr.gzipBody))
			return
		}
	}
	w.Header().Set("ETag", pr.etag)
	// ServeContent handles If-None-Match, Range and HEAD, and always writes
	// an explicit status (important under Gin's NoRoute, which presets 404).
	http.ServeContent(w, r, path.Base(pr.entry.File), time.Time{}, bytes.NewReader(pr.body))
}
