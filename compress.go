package nextgin

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

const minGzipBytes = 512

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

var gzipRespWriterPool = sync.Pool{
	New: func() any {
		return &gzipResponseWriter{}
	},
}

func acceptsGzip(r *http.Request) bool {
	if r.Method == http.MethodHead || r.Header.Get("Range") != "" {
		return false
	}
	ae := r.Header.Get("Accept-Encoding")
	for len(ae) > 0 {
		var part string
		if comma := strings.IndexByte(ae, ','); comma >= 0 {
			part = ae[:comma]
			ae = ae[comma+1:]
		} else {
			part = ae
			ae = ""
		}
		// Trim leading/trailing ASCII whitespace.
		for len(part) > 0 && (part[0] == ' ' || part[0] == '\t') {
			part = part[1:]
		}
		for len(part) > 0 && (part[len(part)-1] == ' ' || part[len(part)-1] == '\t') {
			part = part[:len(part)-1]
		}
		name := part
		var params string
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			name = part[:semi]
			params = part[semi+1:]
			for len(name) > 0 && (name[len(name)-1] == ' ' || name[len(name)-1] == '\t') {
				name = name[:len(name)-1]
			}
		}
		if len(name) == 4 && strings.EqualFold(name, "gzip") {
			if params != "" && isQZero(params) {
				return false
			}
			return true
		}
	}
	return false
}

func isQZero(params string) bool {
	for i := 0; i < len(params); i++ {
		if params[i] == 'q' || params[i] == 'Q' {
			j := i + 1
			for j < len(params) && (params[j] == ' ' || params[j] == '\t') {
				j++
			}
			if j < len(params) && params[j] == '=' {
				j++
				for j < len(params) && (params[j] == ' ' || params[j] == '\t') {
					j++
				}
				if j < len(params) && params[j] == '0' {
					if j+1 >= len(params) || params[j+1] != '.' {
						return true
					}
					// Check e.g. q=0.000
					k := j + 2
					allZero := true
					for k < len(params) && params[k] >= '0' && params[k] <= '9' {
						if params[k] != '0' {
							allZero = false
							break
						}
						k++
					}
					if allZero {
						return true
					}
				}
			}
		}
	}
	return false
}

func appendVary(h http.Header, token string) {
	for _, v := range h.Values("Vary") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

func isCompressibleContentType(ct string) bool {
	if ct == "" {
		return true
	}
	mediaType, _, _ := strings.Cut(strings.ToLower(ct), ";")
	mediaType = strings.TrimSpace(mediaType)
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json",
		"application/javascript",
		"application/x-javascript",
		"application/xml",
		"application/xhtml+xml",
		"application/rss+xml",
		"application/atom+xml",
		"image/svg+xml":
		return true
	}
	return false
}

func gzipBytes(b []byte) ([]byte, bool) {
	if len(b) < minGzipBytes {
		return nil, false
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(b); err != nil {
		return nil, false
	}
	if err := gz.Close(); err != nil {
		return nil, false
	}
	if buf.Len() >= len(b) {
		return nil, false
	}
	return buf.Bytes(), true
}

func gzipETag(etag string) string {
	if etag == "" {
		return ""
	}
	if strings.HasSuffix(etag, `"`) {
		return etag[:len(etag)-1] + `-gzip"`
	}
	return etag + "-gzip"
}

type gzipResponseWriter struct {
	w           http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	compressing bool
}

func newGzipResponseWriter(w http.ResponseWriter) *gzipResponseWriter {
	g := gzipRespWriterPool.Get().(*gzipResponseWriter)
	g.w = w
	g.gz = nil
	g.wroteHeader = false
	g.compressing = false
	return g
}

func (g *gzipResponseWriter) Header() http.Header {
	return g.w.Header()
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	h := g.w.Header()
	if code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified &&
		h.Get("Content-Encoding") == "" &&
		isCompressibleContentType(h.Get("Content-Type")) {
		g.compressing = true
		h.Set("Content-Encoding", "gzip")
		appendVary(h, "Accept-Encoding")
		h.Del("Content-Length")
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(g.w)
		g.gz = gz
	}
	g.w.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.compressing {
		return g.gz.Write(p)
	}
	return g.w.Write(p)
}

func (g *gzipResponseWriter) Flush() {
	if g.compressing && g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.w
}

func (g *gzipResponseWriter) Close() {
	if g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(io.Discard)
		gzipWriterPool.Put(g.gz)
		g.gz = nil
	}
	g.w = nil
	g.wroteHeader = false
	g.compressing = false
	gzipRespWriterPool.Put(g)
}
