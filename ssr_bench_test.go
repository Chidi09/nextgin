//go:build !js

package nextgin

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
