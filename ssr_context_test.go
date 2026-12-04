//go:build !js

package nextgin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestSSRContextStripsSpoofedHeaderAndForwardsVerified(t *testing.T) {
	tmp := t.TempDir()
	sock := filepath.Join(tmp, "ctx.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Got-Context", r.Header.Get(SSRContextHeader))
			w.Header().Set("X-Got-Custom", r.Header.Get("X-Custom-User"))
			w.WriteHeader(http.StatusOK)
		}),
	}
	go srv.Serve(ln)
	defer srv.Close()

	p := &Pool{
		cfg: PoolConfig{
			Workers: 1,
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			RewriteWorkerRequest: func(out, in *http.Request) {
				out.Header.Set("X-Custom-User", "u-42")
			},
		},
		readyCh: make(chan struct{}),
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	defer p.cancel()

	w := p.newWorker(0, sock)
	w.ready.Store(true)
	p.workers = []*worker{w}
	defer w.tr.CloseIdleConnections()

	// 1. Spoofed inbound header without WithSSRContext must be stripped.
	reqSpoof := httptest.NewRequest(http.MethodGet, "http://localhost/todos", nil)
	reqSpoof.Header.Set(SSRContextHeader, "eyJyb2xlIjoiYWRtaW4ifQ")
	rec1 := httptest.NewRecorder()
	p.ServeHTTP(rec1, reqSpoof)
	if got := rec1.Header().Get("X-Got-Context"); got != "" {
		t.Fatalf("spoofed SSRContextHeader leaked: %q", got)
	}
	if got := rec1.Header().Get("X-Got-Custom"); got != "u-42" {
		t.Fatalf("X-Got-Custom = %q, want u-42", got)
	}

	// 2. Verified WithSSRContext replaces any spoofed header.
	reqAuth := httptest.NewRequest(http.MethodGet, "http://localhost/todos", nil)
	reqAuth.Header.Set(SSRContextHeader, "spoof")
	reqAuth = WithSSRContext(reqAuth, map[string]any{"id": 7, "role": "member"})
	rec2 := httptest.NewRecorder()
	p.ServeHTTP(rec2, reqAuth)

	encoded := rec2.Header().Get("X-Got-Context")
	if encoded == "" || encoded == "spoof" {
		t.Fatalf("unexpected encoded header: %q", encoded)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["role"] != "member" || got["id"] != float64(7) {
		t.Fatalf("decoded = %#v", got)
	}
	_ = os.Remove(sock)
}
