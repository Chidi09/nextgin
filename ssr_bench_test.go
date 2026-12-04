//go:build !js

package nextgin

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

func BenchmarkPoolProxy(b *testing.B) {
	payload := bytes.Repeat([]byte("<div>ssr-row</div>"), 900) // ~16 KiB
	tmp := b.TempDir()

	workers := make([]*worker, 2)

	p := &Pool{
		cfg: PoolConfig{
			Workers: 2,
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
		readyCh: make(chan struct{}),
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	defer p.cancel()

	for i := 0; i < 2; i++ {
		sock := filepath.Join(tmp, "w"+string(rune('0'+i))+".sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			b.Fatal(err)
		}
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
			}),
		}
		go srv.Serve(ln)
		b.Cleanup(func() {
			srv.Close()
			_ = os.Remove(sock)
		})

		w := p.newWorker(i, sock)
		w.ready.Store(true)
		workers[i] = w
	}
	p.workers = workers

	req := httptest.NewRequest(http.MethodGet, "http://localhost/todos", nil)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status: %d", rec.Code)
			}
		}
	})
	b.StopTimer()
	for _, w := range workers {
		w.tr.CloseIdleConnections()
	}
}

func BenchmarkSSRCacheHit(b *testing.B) {
	payload := bytes.Repeat([]byte("<div>ssr-row</div>"), 900)
	m, err := ParseManifest([]byte(testManifest))
	if err != nil {
		b.Fatal(err)
	}
	h, err := NewHandler(m, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "s-maxage=60, stale-while-revalidate=300")
		_, _ = w.Write(payload)
	}), HandlerOptions{
		DisablePrerendered: true,
		SSRCache:           &SSRCacheConfig{Enabled: true},
	})
	if err != nil {
		b.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://localhost/todos", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status: %d", rec.Code)
			}
		}
	})
}

func BenchmarkRouterDispatch(b *testing.B) {
	r := NewRouter()
	r.Use(Recovery(slog.New(slog.NewTextHandler(io.Discard, nil))))
	r.Use(CORS("https://next-gin.dev"))
	r.GET("/api/ping", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "http://localhost/api/ping", nil)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status: %d", rec.Code)
			}
		}
	})
}

func BenchmarkWriteJSON(b *testing.B) {
	type item struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
		Done  bool   `json:"done"`
	}
	payload := []item{
		{ID: 1, Title: "Serve Next.js from Go", Done: true},
		{ID: 2, Title: "Write the Go API", Done: false},
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec := httptest.NewRecorder()
			WriteJSON(rec, http.StatusOK, payload)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status: %d", rec.Code)
			}
		}
	})
}

func BenchmarkPrerenderedServe(b *testing.B) {
	manifestJSON := `{
  "version": 1, "buildId": "b1", "nextVersion": "16.4.6", "basePath": "", "trailingSlash": false,
  "worker": {"dir": "server", "entry": "server/nextgin-worker.cjs"},
  "staticFiles": [],
  "prerendered": [
    {"pathname": "/", "file": "prerendered/index.html", "status": 200,
     "headers": {"content-type": "text/html; charset=utf-8", "cache-control": "s-maxage=31536000"},
     "rscFile": "prerendered/index.rsc",
     "rscHeaders": {"content-type": "text/x-component", "cache-control": "s-maxage=31536000"}}
  ],
  "bypass": [
    {"kind": "headers", "source": "/about", "sourceRegex": "^\\/about(?:\\/)?$", "headers": {"x-powered-by-go": "gin"}, "applicable": true},
    {"kind": "redirect", "source": "/home", "sourceRegex": "^\\/home(?:\\/)?$", "applicable": false},
    {"kind": "middleware", "source": "/todos/:path*", "sourceRegex": "^\\/todos(?:\\/.*)?$", "applicable": false}
  ]
}`
	m, err := ParseManifest([]byte(manifestJSON))
	if err != nil {
		b.Fatal(err)
	}
	html := bytes.Repeat([]byte("<div>prerendered-row</div>"), 200)
	rsc := bytes.Repeat([]byte("0:[\"$\",\"div\",null,{\"children\":\"row\"}]\n"), 100)
	fsys := fstest.MapFS{
		"prerendered/index.html": {Data: html},
		"prerendered/index.rsc":  {Data: rsc},
	}
	h, err := NewHandler(m, fsys, http.NotFoundHandler(), HandlerOptions{})
	if err != nil {
		b.Fatal(err)
	}

	b.Run("plain", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status=%d", rec.Code)
				}
			}
		})
	})

	b.Run("gzip", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate, br")
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status=%d", rec.Code)
				}
			}
		})
	})

	b.Run("rsc-gzip", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/?_rsc=1", nil)
		req.Header.Set("RSC", "1")
		req.Header.Set("Accept-Encoding", "gzip")
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status=%d", rec.Code)
				}
			}
		})
	})
}

func BenchmarkRateLimitParallel(b *testing.B) {
	mw := RateLimit(1e9, 1e9)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	addrs := make([]string, 16)
	for i := range addrs {
		addrs[i] = fmt.Sprintf("10.0.0.%d:12345", i+1)
	}
	var seq atomic.Uint64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			idx := seq.Add(1) & 15
			req := httptest.NewRequest(http.MethodGet, "http://localhost/api/todos", nil)
			req.RemoteAddr = addrs[idx]
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d", rec.Code)
			}
		}
	})
}

func BenchmarkAcceptsGzip(b *testing.B) {
	req := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !acceptsGzip(req) {
			b.Fatal("expected true")
		}
	}
}
