//go:build !js

package nextgin

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestInternalUnixSocketLifecycleAndRouting(t *testing.T) {
	r := NewRouter()
	r.GET("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"pong": "uds"})
	})
	app := &App{Router: r, cfg: Config{SocketDir: t.TempDir()}}
	if err := app.startInternalSocket(); err != nil {
		t.Fatal(err)
	}
	sock := app.internalSock
	if sock == "" {
		t.Fatal("expected internalSock to be set")
	}

	st, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat internal socket: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket perm = %o, want 0600", perm)
	}

	var envHasSock bool
	for _, kv := range app.cfg.Env {
		if kv == InternalSockEnv+"="+sock {
			envHasSock = true
		}
	}
	if !envHasSock {
		t.Fatalf("expected %s=%s in cfg.Env", InternalSockEnv, sock)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		},
		Timeout: 2 * time.Second,
	}
	resp, err := client.Get("http://nextgin-internal/api/ping")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"pong":"uds"`) {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, string(body))
	}

	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("expected socket %s to be removed on Close, got err=%v", sock, err)
	}
}
