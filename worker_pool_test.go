//go:build !js

package nextgin

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestPoolReprobeRestoresLiveWorker(t *testing.T) {
	p := startFakePool(t, 2)
	srv := httptest.NewServer(p)
	defer srv.Close()

	w0 := p.workers[0]
	w0.mu.Lock()
	origPID := w0.cmd.Process.Pid
	w0.mu.Unlock()

	tmpSock := w0.sock + ".bak"
	if err := os.Rename(w0.sock, tmpSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(tmpSock) })

	for i := 0; i < 6; i++ {
		res, err := http.Get(srv.URL + "/")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("request %d: err=%v res=%v", i, err, res)
		}
		res.Body.Close()
	}
	if w0.ready.Load() {
		t.Fatal("worker 0 should be marked not ready after dial failure")
	}

	if err := os.Rename(tmpSock, w0.sock); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !w0.ready.Load() {
		if time.Now().After(deadline) {
			t.Fatal("worker 0 did not become ready again within 2s")
		}
		time.Sleep(20 * time.Millisecond)
	}

	w0.mu.Lock()
	curCmd := w0.cmd
	w0.mu.Unlock()
	if curCmd == nil || curCmd.Process == nil || curCmd.Process.Pid != origPID {
		t.Fatalf("worker 0 should not have restarted (orig pid %d, cur %v)", origPID, curCmd)
	}

	wantPrefix := fmt.Sprintf("pid=%d", origPID)
	seenOrig := false
	for i := 0; i < 6; i++ {
		if pidOf(t, srv.URL+"/") == wantPrefix {
			seenOrig = true
		}
	}
	if !seenOrig {
		t.Fatalf("restored worker 0 (%s) did not serve any requests", wantPrefix)
	}
}

func TestPoolReprobeKillsUnreachableWorker(t *testing.T) {
	p := startFakePool(t, 2)
	srv := httptest.NewServer(p)
	defer srv.Close()

	w0 := p.workers[0]
	w0.mu.Lock()
	origProc := w0.cmd.Process
	origPID := origProc.Pid
	w0.mu.Unlock()

	if err := os.Remove(w0.sock); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 4; i++ {
		res, err := http.Get(srv.URL + "/")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("request %d: err=%v res=%v", i, err, res)
		}
		res.Body.Close()
	}
	if w0.ready.Load() {
		t.Fatal("worker 0 should be marked not ready after dial failure")
	}

	deadline := time.Now().Add(8 * time.Second)
	var newPID int
	for {
		w0.mu.Lock()
		cmd := w0.cmd
		w0.mu.Unlock()
		if w0.ready.Load() && cmd != nil && cmd.Process != nil && cmd.Process.Pid != origPID {
			newPID = cmd.Process.Pid
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker 0 was not killed and restarted within 8s (ready=%v)", w0.ready.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := origProc.Signal(syscall.Signal(0)); err == nil {
		t.Fatalf("original worker process %d is still alive", origPID)
	}

	wantPrefix := fmt.Sprintf("pid=%d", newPID)
	seenNew := false
	for i := 0; i < 6; i++ {
		if pidOf(t, srv.URL+"/") == wantPrefix {
			seenNew = true
		}
	}
	if !seenNew {
		t.Fatalf("restarted worker 0 (%s) did not serve any requests", wantPrefix)
	}
}

func TestPoolLeastInFlightRoutesAroundSlowWorker(t *testing.T) {
	p := startFakePool(t, 2)
	srv := httptest.NewServer(p)
	defer srv.Close()

	streamDone := make(chan string, 1)
	go func() {
		res, err := http.Get(srv.URL + "/stream")
		if err != nil {
			streamDone <- "err:" + err.Error()
			return
		}
		_, _ = io.ReadAll(res.Body)
		res.Body.Close()
		streamDone <- "ok"
	}()

	// Wait until one worker has an active in-flight /stream request.
	var busyIdx = -1
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for i, w := range p.workers {
			if w.inFlight.Load() > 0 {
				busyIdx = i
				break
			}
		}
		if busyIdx != -1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if busyIdx == -1 {
		t.Fatal("no worker became busy on /stream")
	}

	idleWorker := p.workers[1-busyIdx]
	idleWorker.mu.Lock()
	idlePID := fmt.Sprintf("pid=%d", idleWorker.cmd.Process.Pid)
	idleWorker.mu.Unlock()

	start := time.Now()
	for i := 0; i < 6; i++ {
		res, err := http.Get(srv.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if !strings.HasPrefix(string(body), idlePID) {
			t.Fatalf("req %d: expected idle worker %s, got %q", i, idlePID, string(body))
		}
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("fast requests took %s; expected routing around busy worker", elapsed)
	}
	if got := <-streamDone; got != "ok" {
		t.Fatalf("/stream failed: %s", got)
	}
}

func TestPoolWarmupPaths(t *testing.T) {
	p, err := StartPool(PoolConfig{
		Workers:        2,
		StartupTimeout: 10 * time.Second,
		ShutdownGrace:  2 * time.Second,
		WarmupPaths:    []string{"/", "/redirect"},
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		command:        fakeWorkerCommand,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if got := p.readyCount(); got != 2 {
		t.Fatalf("readyCount = %d, want 2", got)
	}
}

func TestPoolMaxInFlightLoadShedding(t *testing.T) {
	p, err := StartPool(PoolConfig{
		Workers:              1,
		MaxInFlightPerWorker: 1,
		QueueTimeout:         80 * time.Millisecond,
		StartupTimeout:       10 * time.Second,
		ShutdownGrace:        2 * time.Second,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		command:              fakeWorkerCommand,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	srv := httptest.NewServer(p)
	defer srv.Close()

	streamDone := make(chan int, 1)
	go func() {
		res, err := http.Get(srv.URL + "/stream")
		if err != nil {
			streamDone <- 0
			return
		}
		_, _ = io.ReadAll(res.Body)
		res.Body.Close()
		streamDone <- res.StatusCode
	}()

	deadline := time.Now().Add(2 * time.Second)
	for p.workers[0].inFlight.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", res.StatusCode)
	}
	if res.Header.Get("Retry-After") != "1" {
		t.Fatalf("Retry-After = %q, want 1", res.Header.Get("Retry-After"))
	}
	if code := <-streamDone; code != http.StatusOK {
		t.Fatalf("/stream status = %d, want 200", code)
	}
}

func TestPoolHealthCheckKillsWedgedWorker(t *testing.T) {
	var first atomic.Bool
	first.Store(true)
	p, err := StartPool(PoolConfig{
		Workers:             1,
		HealthCheckInterval: 50 * time.Millisecond,
		StartupTimeout:      10 * time.Second,
		ShutdownGrace:       2 * time.Second,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		command: func(ctx context.Context, sock string) *exec.Cmd {
			cmd := fakeWorkerCommand(ctx, sock)
			if first.Swap(false) {
				cmd.Env = append(cmd.Env, "NEXTGIN_FAKE_WEDGED=1")
			}
			return cmd
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// healthProbeTimeout is 2s, 3 consecutive failures => ~6s max; wait up to 10s.
	deadline := time.Now().Add(10 * time.Second)
	for p.workers[0].restarts.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("wedged worker was not restarted within 10s")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPoolRollingRecycleZeroDrops(t *testing.T) {
	p, err := StartPool(PoolConfig{
		Workers:           2,
		MaxWorkerRequests: 3,
		StartupTimeout:    10 * time.Second,
		ShutdownGrace:     2 * time.Second,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		command:           fakeWorkerCommand,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	srv := httptest.NewServer(p)
	defer srv.Close()

	for i := 0; i < 16; i++ {
		res, err := http.Get(srv.URL + "/")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("req %d failed: err=%v res=%v", i, err, res)
		}
		res.Body.Close()
		time.Sleep(15 * time.Millisecond)
	}

	deadline := time.Now().Add(3 * time.Second)
	for p.workers[0].restarts.Load()+p.workers[1].restarts.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("expected at least 1 rolling worker recycle after 16 requests")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
