package nextgin

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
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

	static    map[string]*staticEntry
	pre       map[string]*prerendered
	nextBuild string // basePath + "/_next/static/"

	staticHits         atomic.Int64
	prerenderedHits    atomic.Int64
	prerenderedRSCHits atomic.Int64
	workerForwards     atomic.Int64
}

type headerKV struct {
	key  string
	vals []string
}

type staticEntry struct {
	file     *StaticFile
	extra    http.Header
	headers  []headerKV
	bypassed bool
}

type prerendered struct {
	entry           *Prerender
	extra           http.Header
	bypassed        bool
	body            []byte
	etag            string
	plainHeaders    []headerKV
	gzipBody        []byte
	gzipETag        string
	gzipHeaders     []headerKV
	rscBody         []byte
	rscETag         string
	rscPlainHeaders []headerKV
	rscGzipBody     []byte
	rscGzipETag     string
	rscGzipHeaders  []headerKV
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
		static:    make(map[string]*staticEntry, len(m.StaticFiles)),
		pre:       make(map[string]*prerendered, len(m.Prerendered)),
		nextBuild: m.BasePath + "/_next/static/",
	}
	if opts.SSRCache != nil && opts.SSRCache.Enabled {
		h.cache = newSSRCache(*opts.SSRCache)
	}
	for i := range m.StaticFiles {
		f := &m.StaticFiles[i]
		var extra http.Header
		var bypass bool
		if !strings.HasPrefix(f.Pathname, h.nextBuild) {
			extra, bypass = m.evaluate(f.Pathname)
		}
		h.static[f.Pathname] = &staticEntry{
			file:     f,
			extra:    extra,
			bypassed: bypass,
			headers:  buildCanonicalHeaders(f.Headers, extra, false, "", "", -1, opts.DebugHeaders, "static"),
		}
	}
	if !opts.DisablePrerendered {
		// Prerendered pages are small; keep them in memory with a strong ETag.
		for i := range m.Prerendered {
			e := &m.Prerendered[i]
			extra, bypass := m.evaluate(e.Pathname)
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
			defaultCT := mime.TypeByExtension(path.Ext(e.File))
			pr := &prerendered{
				entry:        e,
				extra:        extra,
				bypassed:     bypass,
				body:         body,
				etag:         etag,
				plainHeaders: buildCanonicalHeaders(e.Headers, extra, !opts.DisableCompression, "", etag, len(body), opts.DebugHeaders, "prerendered", defaultCT),
				gzipBody:     gzBody,
				gzipETag:     gzETag,
			}
			if len(gzBody) > 0 {
				pr.gzipHeaders = buildCanonicalHeaders(e.Headers, extra, true, "gzip", gzETag, len(gzBody), opts.DebugHeaders, "prerendered", defaultCT)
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
				pr.rscPlainHeaders = buildCanonicalHeaders(e.RSCHeaders, extra, !opts.DisableCompression, "", rETag, len(rscBody), opts.DebugHeaders, "prerendered-rsc", "text/x-component")
				if !opts.DisableCompression {
					if gb, ok := gzipBytes(rscBody); ok {
						pr.rscGzipBody = gb
						pr.rscGzipETag = gzipETag(rETag)
						pr.rscGzipHeaders = buildCanonicalHeaders(e.RSCHeaders, extra, true, "gzip", pr.rscGzipETag, len(gb), opts.DebugHeaders, "prerendered-rsc", "text/x-component")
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
			if pr, ok := h.pre[p]; ok && len(pr.rscBody) > 0 && (!pr.bypassed || len(h.m.Bypass) == 0) {
				h.servePrerenderedRSC(w, r, pr)
				return
			}
		}
		// Dynamic RSC navigations/prefetches/actions go to the worker.
		h.forward(w, r)
		return
	}

	p := r.URL.Path
	if se, ok := h.static[p]; ok && (!se.bypassed || len(h.m.Bypass) == 0) {
		h.serveStatic(w, r, se)
		return
	}

	if pr, ok := h.pre[p]; ok && h.canServePrerendered(r) && (!pr.bypassed || len(h.m.Bypass) == 0) {
		h.servePrerendered(w, r, pr)
		return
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

func buildCanonicalHeaders(
	hv map[string]HeaderValues,
	extra http.Header,
	addVaryAE bool,
	contentEncoding string,
	etag string,
	contentLen int,
	debugHeaders bool,
	source string,
	defaultContentType ...string,
) []headerKV {
	hdr := make(http.Header, len(hv)+len(extra)+4)
	for k, vs := range hv {
		hdr[http.CanonicalHeaderKey(k)] = append([]string(nil), vs...)
	}
	for k, vs := range extra {
		hdr[k] = append([]string(nil), vs...)
	}
	if len(defaultContentType) > 0 && defaultContentType[0] != "" && hdr.Get("Content-Type") == "" {
		hdr.Set("Content-Type", defaultContentType[0])
	}
	if addVaryAE {
		appendVary(hdr, "Accept-Encoding")
	}
	if contentEncoding != "" {
		hdr.Set("Content-Encoding", contentEncoding)
	}
	if etag != "" {
		hdr.Set("ETag", etag)
	}
	if contentLen >= 0 {
		hdr.Set("Content-Length", strconv.Itoa(contentLen))
	}
	if debugHeaders && source != "" {
		hdr.Set("X-Nextgin-Source", source)
	}
	out := make([]headerKV, 0, len(hdr))
	for k, vs := range hdr {
		out = append(out, headerKV{key: k, vals: vs})
	}
	return out
}

func writeHeaderKVs(w http.ResponseWriter, kvs []headerKV) {
	dst := w.Header()
	for i := range kvs {
		dst[kvs[i].key] = kvs[i].vals
	}
}

func etagMatches(inm, etag string) bool {
	if inm == "" || etag == "" {
		return false
	}
	if strings.TrimSpace(inm) == "*" {
		return true
	}
	cleanTarget := strings.TrimPrefix(etag, "W/")
	for len(inm) > 0 {
		var tok string
		if comma := strings.IndexByte(inm, ','); comma >= 0 {
			tok = strings.TrimSpace(inm[:comma])
			inm = inm[comma+1:]
		} else {
			tok = strings.TrimSpace(inm)
			inm = ""
		}
		if tok == "" {
			continue
		}
		if strings.TrimPrefix(tok, "W/") == cleanTarget {
			return true
		}
	}
	return false
}

func (h *Handler) serveStatic(w http.ResponseWriter, r *http.Request, se *staticEntry) {
	f := se.file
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
	writeHeaderKVs(w, se.headers)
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

func (h *Handler) servePrerenderedRSC(w http.ResponseWriter, r *http.Request, pr *prerendered) {
	h.prerenderedRSCHits.Add(1)
	if r.Header.Get("Range") != "" {
		setHeaders(w, pr.entry.RSCHeaders, pr.extra)
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "text/x-component")
		}
		h.source(w, "prerendered-rsc")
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
		return
	}

	headers := pr.rscPlainHeaders
	body := pr.rscBody
	etag := pr.rscETag
	if !h.opts.DisableCompression && len(pr.rscGzipBody) > 0 && acceptsGzip(r) {
		headers = pr.rscGzipHeaders
		body = pr.rscGzipBody
		etag = pr.rscGzipETag
	}
	writeHeaderKVs(w, headers)
	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead && len(body) > 0 {
		_, _ = w.Write(body)
	}
}

func (h *Handler) servePrerendered(w http.ResponseWriter, r *http.Request, pr *prerendered) {
	h.prerenderedHits.Add(1)
	if r.Header.Get("Range") != "" {
		setHeaders(w, pr.entry.Headers, pr.extra)
		h.source(w, "prerendered")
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
		http.ServeContent(w, r, path.Base(pr.entry.File), time.Time{}, bytes.NewReader(pr.body))
		return
	}

	headers := pr.plainHeaders
	body := pr.body
	etag := pr.etag
	if !h.opts.DisableCompression && len(pr.gzipBody) > 0 && acceptsGzip(r) {
		headers = pr.gzipHeaders
		body = pr.gzipBody
		etag = pr.gzipETag
	}
	writeHeaderKVs(w, headers)
	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead && len(body) > 0 {
		_, _ = w.Write(body)
	}
}
