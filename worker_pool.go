//go:build !js

package nextgin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ReadyLine is printed by the worker once it is listening on its socket.
const ReadyLine = "NEXT_WORKER_READY"

// maxSocketPath stays under the smallest sun_path limit (104 on macOS/BSD).
const maxSocketPath = 103

const (
	reprobeInterval     = 100 * time.Millisecond
	reprobeTimeout      = 5 * time.Second
	proxyBufSize        = 32 * 1024
	workerPingPath      = "/_nextgin/worker-ping"
	healthProbeTimeout  = 2 * time.Second
	healthFailThreshold = 3
)

type sliceBufferPool struct {
	pool sync.Pool
}

var proxyBufferPool = &sliceBufferPool{
	pool: sync.Pool{
		New: func() any {
			b := make([]byte, proxyBufSize)
			return &b
		},
	},
}

func (p *sliceBufferPool) Get() []byte {
	return *p.pool.Get().(*[]byte)
}

func (p *sliceBufferPool) Put(b []byte) {
	if cap(b) == proxyBufSize {
		b = b[:proxyBufSize]
		p.pool.Put(&b)
	}
}

// PoolConfig configures the worker supervisor.
type PoolConfig struct {
	// Runtime is the JS runtime binary: "node" (default) or "bun", or a path.
	Runtime string
	// Workers is the number of worker processes.
	Workers int
	// Dir is the worker's working directory (the standalone app dir).
	Dir string
	// Entry is the absolute path of nextgin-worker.cjs.
	Entry string
	// Env is appended to the inherited environment of each worker.
	Env []string
	// SocketDir holds the Unix sockets. Defaults to os.TempDir().
	SocketDir string
	// StartupTimeout bounds how long Start waits for every worker to be ready.
	StartupTimeout time.Duration
	// ShutdownGrace is how long workers get to finish in-flight requests.
	ShutdownGrace time.Duration
	// TrustForwardedHeaders forwards inbound X-Forwarded-* unchanged (use only
	// behind a trusted proxy); otherwise they are set from the connection.
	TrustForwardedHeaders bool
	// DisableCompression stops stripping Accept-Encoding from worker requests.
	DisableCompression bool
	// RewriteWorkerRequest optionally customizes outbound worker requests.
	RewriteWorkerRequest func(out, in *http.Request)
	// MaxInFlightPerWorker caps concurrent requests per worker (0 = unlimited).
	MaxInFlightPerWorker int
	// QueueTimeout bounds how long requests wait when all workers are at cap.
	QueueTimeout time.Duration
	// HealthCheckInterval probes /_nextgin/worker-ping and restarts wedged workers.
	HealthCheckInterval time.Duration
	// MaxWorkerRequests triggers rolling worker recycling after N requests.
	MaxWorkerRequests int64
	// WarmupPaths lists routes hit on each worker before marking it ready.
	WarmupPaths []string
	Logger      *slog.Logger

	// command builds the worker process; overridable in tests.
	command func(ctx context.Context, sock string) *exec.Cmd
}

// Pool supervises N headless Next.js workers, each on its own Unix socket,
// and load-balances requests across the ready ones. It implements
// http.Handler as a streaming reverse proxy.
type Pool struct {
	cfg     PoolConfig
	workers []*worker
	rr      atomic.Uint64
	closing atomic.Bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	readyMu sync.Mutex
	readyCh chan struct{} // closed & replaced whenever a worker becomes ready

	slotMu    sync.Mutex
	slotCh    chan struct{} // closed & replaced whenever a worker slot frees
	recycling atomic.Bool
}

type worker struct {
	id            int
	sock          string
	proxy         *httputil.ReverseProxy
	tr            *http.Transport
	ready         atomic.Bool
	draining      atomic.Bool
	probing       atomic.Bool
	inFlight      atomic.Int64
	served        atomic.Int64
	totalRequests atomic.Int64
	totalErrors   atomic.Int64
	restarts      atomic.Int64
	startedAt     atomic.Int64

	mu  sync.Mutex
	cmd *exec.Cmd
}

// StartPool spawns the workers and blocks until all are ready or the startup
// timeout elapses.
func StartPool(cfg PoolConfig) (*Pool, error) {
	if cfg.Workers <= 0 {
		cfg.Workers = 1
	}
	if cfg.Runtime == "" {
		cfg.Runtime = "node"
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 30 * time.Second
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = 10 * time.Second
	}
	if cfg.MaxInFlightPerWorker > 0 && cfg.QueueTimeout <= 0 {
		cfg.QueueTimeout = 2 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.command == nil {
		cfg.command = func(ctx context.Context, sock string) *exec.Cmd {
			return exec.CommandContext(ctx, cfg.Runtime, cfg.Entry)
		}
	}
	sockDir := cfg.SocketDir
	if sockDir == "" {
		sockDir = os.TempDir()
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &Pool{
		cfg:     cfg,
		ctx:     ctx,
		cancel:  cancel,
		readyCh: make(chan struct{}),
		slotCh:  make(chan struct{}),
	}
	for i := 0; i < cfg.Workers; i++ {
		sock, err := socketPath(sockDir, i)
		if err != nil {
			cancel()
			return nil, err
		}
		p.workers = append(p.workers, p.newWorker(i, sock))
	}

	allReady := make(chan struct{})
	var once sync.Once
	for _, w := range p.workers {
		p.wg.Add(1)
		go p.supervise(w, func() {
			if p.readyCount() == len(p.workers) {
				once.Do(func() { close(allReady) })
			}
		})
	}

	select {
	case <-allReady:
		if cfg.HealthCheckInterval > 0 {
			p.wg.Add(1)
			go p.runHealthChecks()
		}
		cfg.Logger.Info("nextgin: workers ready", "count", len(p.workers), "runtime", cfg.Runtime)
		return p, nil
	case <-time.After(cfg.StartupTimeout):
		_ = p.Close()
		return nil, fmt.Errorf("nextgin: %d/%d workers ready after %s (check worker logs above)", p.readyCount(), len(p.workers), cfg.StartupTimeout)
	}
}

func socketPath(dir string, i int) (string, error) {
	name := fmt.Sprintf("nextgin-%d-%d.sock", os.Getpid(), i)
	p := filepath.Join(dir, name)
	if len(p) > maxSocketPath {
		p = filepath.Join("/tmp", name)
	}
	if len(p) > maxSocketPath {
		return "", fmt.Errorf("nextgin: socket path %q exceeds %d bytes; set Config.SocketDir", p, maxSocketPath)
	}
	return p, nil
}

func (p *Pool) newWorker(id int, sock string) *worker {
	w := &worker{id: id, sock: sock}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			c, err := d.DialContext(ctx, "unix", sock)
			if err != nil && ctx.Err() == nil {
				// The process died or temporarily refused the connection:
				// stop routing to it right away and probe until it recovers
				// or times out.
				w.ready.Store(false)
				p.startReprobe(w)
			}
			return c, err
		},
		MaxIdleConns:        512,
		MaxIdleConnsPerHost: 512,
		ReadBufferSize:      proxyBufSize,
		WriteBufferSize:     16 * 1024,
		// Shorter than the worker's keepAliveTimeout (65s) to avoid reusing a
		// connection Node is closing.
		IdleConnTimeout: 60 * time.Second,
		// Pass the worker's Content-Encoding through untouched.
		DisableCompression: true,
	}
	trust := p.cfg.TrustForwardedHeaders
	disableCompression := p.cfg.DisableCompression
	rewriteHook := p.cfg.RewriteWorkerRequest
	w.tr = tr
	w.proxy = &httputil.ReverseProxy{
		Transport:  tr,
		BufferPool: proxyBufferPool,
		// Flush every write immediately: required for React Suspense / RSC
		// streaming to reach the client chunk by chunk.
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "nextgin-worker"
			pr.Out.Host = pr.In.Host // Next uses Host for absolute URLs and Server Action origin checks.
			// Fail-closed: never trust client-supplied SSR context headers.
			pr.Out.Header.Del(SSRContextHeader)
			if v, ok := ssrContextFromRequest(pr.In); ok {
				if encoded, err := encodeSSRContextHeader(v); err == nil {
					pr.Out.Header.Set(SSRContextHeader, encoded)
				} else {
					p.cfg.Logger.Warn("nextgin: failed to encode SSR context", "err", err)
				}
			}
			if !disableCompression {
				// Let Go handle gzip across all cores instead of Node's single-threaded event loop.
				pr.Out.Header.Del("Accept-Encoding")
			}
			if rewriteHook != nil {
				rewriteHook(pr.Out, pr.In)
			}
			if trust {
				for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
					if v := pr.In.Header.Values(h); len(v) > 0 {
						pr.Out.Header[h] = v
					}
				}
				if pr.Out.Header.Get("X-Forwarded-Host") == "" || pr.Out.Header.Get("X-Forwarded-Proto") == "" {
					pr.SetXForwarded()
				}
			} else {
				pr.SetXForwarded()
			}
		},
		ErrorHandler: func(rw http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return // client went away
			}
			if isDialError(err) && replayable(r) {
				attempts, _ := r.Context().Value(attemptsKey{}).(int)
				if attempts+1 < len(p.workers) {
					p.cfg.Logger.Warn("nextgin: worker unreachable, retrying on another", "worker", id, "path", r.URL.Path)
					p.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), attemptsKey{}, attempts+1)))
					return
				}
			}
			p.cfg.Logger.Error("nextgin: worker proxy error", "worker", id, "path", r.URL.Path, "err", err)
			w.totalErrors.Add(1)
			rw.WriteHeader(http.StatusBadGateway)
		},
	}
	return w
}

type attemptsKey struct{}

// isDialError reports a failure to connect, i.e. nothing was sent upstream.
func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// replayable reports whether the request body (if any) can be sent again.
func replayable(r *http.Request) bool {
	return r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0
}

// supervise runs a worker, restarting it with backoff until the pool closes.
func (p *Pool) supervise(w *worker, onReady func()) {
	defer p.wg.Done()
	backoff := 100 * time.Millisecond
	firstStart := true
	for !p.closing.Load() {
		if !firstStart {
			w.restarts.Add(1)
		}
		firstStart = false
		started := time.Now()
		err := p.runOnce(w, onReady)
		w.ready.Store(false)
		w.draining.Store(false)
		w.tr.CloseIdleConnections()
		if p.closing.Load() {
			return
		}
		if time.Since(started) > 30*time.Second {
			backoff = 100 * time.Millisecond
		}
		p.cfg.Logger.Warn("nextgin: worker exited; restarting", "worker", w.id, "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-p.ctx.Done():
			return
		}
		backoff = min(backoff*2, 5*time.Second)
	}
}

func (p *Pool) runOnce(w *worker, onReady func()) error {
	cmd := p.cfg.command(p.ctx, w.sock)
	cmd.Dir = p.cfg.Dir
	base := cmd.Env
	if base == nil {
		base = os.Environ()
	}
	cmd.Env = append(append(base, p.cfg.Env...), "NEXT_UDS_PATH="+w.sock)
	cmd.SysProcAttr = workerSysProcAttr()
	// Graceful stop on context cancel; WaitDelay escalates to SIGKILL.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = p.cfg.ShutdownGrace + time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	w.mu.Lock()
	w.cmd = cmd
	w.mu.Unlock()
	w.served.Store(0)
	w.draining.Store(false)
	w.startedAt.Store(time.Now().UnixNano())

	log := p.cfg.Logger.With("worker", w.id)
	go p.pipeLogs(stderr, log, nil)
	p.pipeLogs(stdout, log, func() {
		p.warmupWorker(w)
		w.ready.Store(true)
		p.signalReady()
		onReady()
	})
	err = cmd.Wait()
	w.mu.Lock()
	if w.cmd == cmd {
		w.cmd = nil
	}
	w.mu.Unlock()
	return err
}

func (p *Pool) startReprobe(w *worker) {
	if p.closing.Load() || p.ctx.Err() != nil {
		return
	}
	if !w.probing.CompareAndSwap(false, true) {
		return
	}
	go p.reprobe(w)
}

func (p *Pool) reprobe(w *worker) {
	defer w.probing.Store(false)

	w.mu.Lock()
	origCmd := w.cmd
	w.mu.Unlock()
	if origCmd == nil {
		return
	}

	ticker := time.NewTicker(reprobeInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(reprobeTimeout)
	defer deadline.Stop()

	for {
		select {
		case <-p.ctx.Done():
			return
		case <-deadline.C:
			w.mu.Lock()
			same := w.cmd == origCmd
			w.mu.Unlock()
			if same && origCmd.Process != nil && !p.closing.Load() {
				p.cfg.Logger.Warn("nextgin: worker unresponsive to re-probe; killing", "worker", w.id)
				_ = origCmd.Process.Kill()
			}
			return
		case <-ticker.C:
			if p.closing.Load() {
				return
			}
			w.mu.Lock()
			same := w.cmd == origCmd
			w.mu.Unlock()
			if !same {
				return
			}
			if p.probeSocket(w.sock) {
				w.mu.Lock()
				same = w.cmd == origCmd && !p.closing.Load()
				if same {
					w.ready.Store(true)
				}
				w.mu.Unlock()
				if same {
					p.signalReady()
				}
				return
			}
		}
	}
}

func (p *Pool) probeSocket(sock string) bool {
	ctx, cancel := context.WithTimeout(p.ctx, reprobeInterval)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// pipeLogs forwards worker output to the logger, firing onReady on ReadyLine.
func (p *Pool) pipeLogs(r io.Reader, log *slog.Logger, onReady func()) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if onReady != nil && line == ReadyLine {
			onReady()
			continue
		}
		log.Info(line)
	}
}

func (p *Pool) signalReady() {
	p.readyMu.Lock()
	close(p.readyCh)
	p.readyCh = make(chan struct{})
	p.readyMu.Unlock()
}

func (p *Pool) signalSlot() {
	p.slotMu.Lock()
	close(p.slotCh)
	p.slotCh = make(chan struct{})
	p.slotMu.Unlock()
}

func (p *Pool) runHealthChecks() {
	defer p.wg.Done()
	ticker := time.NewTicker(p.cfg.HealthCheckInterval)
	defer ticker.Stop()

	fails := make([]int, len(p.workers))
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			if p.closing.Load() {
				return
			}
			for i, w := range p.workers {
				if !w.ready.Load() || w.draining.Load() {
					fails[i] = 0
					continue
				}
				if p.pingWorker(w) {
					fails[i] = 0
					continue
				}
				fails[i]++
				if fails[i] >= healthFailThreshold {
					fails[i] = 0
					w.ready.Store(false)
					w.mu.Lock()
					cmd := w.cmd
					w.mu.Unlock()
					if cmd != nil && cmd.Process != nil && !p.closing.Load() {
						p.cfg.Logger.Warn("nextgin: worker stalled health probe; killing", "worker", w.id)
						_ = cmd.Process.Kill()
					}
				}
			}
		}
	}
}

func (p *Pool) pingWorker(w *worker) bool {
	ctx, cancel := context.WithTimeout(p.ctx, healthProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://nextgin-worker"+workerPingPath, nil)
	if err != nil {
		return false
	}
	client := &http.Client{Transport: w.tr, Timeout: healthProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode < 500
}

func (p *Pool) maybeRecycle(w *worker) {
	if len(p.workers) <= 1 || p.readyCount() <= 1 || p.closing.Load() {
		return
	}
	if !p.recycling.CompareAndSwap(false, true) {
		return
	}
	w.draining.Store(true)
	w.ready.Store(false)
	p.wg.Add(1)
	go p.drainAndRecycle(w)
}

func (p *Pool) drainAndRecycle(w *worker) {
	defer p.wg.Done()
	defer p.recycling.Store(false)

	deadline := time.Now().Add(p.cfg.ShutdownGrace)
	for w.inFlight.Load() > 0 && time.Now().Before(deadline) && !p.closing.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	w.mu.Lock()
	cmd := w.cmd
	w.mu.Unlock()
	if cmd != nil && cmd.Process != nil && !p.closing.Load() {
		p.cfg.Logger.Info("nextgin: recycling worker after max requests", "worker", w.id, "served", w.served.Load())
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
}

func (p *Pool) readyCount() int {
	n := 0
	for _, w := range p.workers {
		if w.ready.Load() {
			n++
		}
	}
	return n
}

// warmupWorker hits configured WarmupPaths over UDS before traffic arrives.
func (p *Pool) warmupWorker(w *worker) {
	if len(p.cfg.WarmupPaths) == 0 {
		return
	}
	client := &http.Client{
		Transport: w.tr,
		Timeout:   5 * time.Second,
	}
	for _, rawPath := range p.cfg.WarmupPaths {
		if rawPath == "" {
			continue
		}
		if rawPath[0] != '/' {
			rawPath = "/" + rawPath
		}
		req, err := http.NewRequestWithContext(p.ctx, http.MethodGet, "http://nextgin-worker"+rawPath, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			p.cfg.Logger.Warn("nextgin: worker warmup failed", "worker", w.id, "path", rawPath, "err", err)
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

// pick returns the least-loaded ready worker with round-robin tie-breaking.
func (p *Pool) pick() *worker {
	n := uint64(len(p.workers))
	start := p.rr.Add(1)
	maxInFlight := int64(p.cfg.MaxInFlightPerWorker)
	var best *worker
	var bestLoad int64
	for i := uint64(0); i < n; i++ {
		w := p.workers[(start+i)%n]
		if !w.ready.Load() || w.draining.Load() {
			continue
		}
		load := w.inFlight.Load()
		if maxInFlight > 0 && load >= maxInFlight {
			continue
		}
		if best == nil || load < bestLoad {
			best = w
			bestLoad = load
			if load == 0 {
				break
			}
		}
	}
	return best
}

// ServeHTTP proxies the request to a ready worker, waiting briefly if all
// workers are restarting or at MaxInFlightPerWorker capacity.
func (p *Pool) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w := p.pick()
	if w == nil {
		saturated := p.cfg.MaxInFlightPerWorker > 0 && p.readyCount() > 0
		waitDur := 5 * time.Second
		if saturated {
			waitDur = p.cfg.QueueTimeout
		}
		deadline := time.NewTimer(waitDur)
		defer deadline.Stop()
		for w == nil {
			p.readyMu.Lock()
			rch := p.readyCh
			p.readyMu.Unlock()
			p.slotMu.Lock()
			sch := p.slotCh
			p.slotMu.Unlock()
			if w = p.pick(); w != nil {
				break
			}
			select {
			case <-rch:
				w = p.pick()
			case <-sch:
				w = p.pick()
			case <-deadline.C:
				if saturated {
					rw.Header().Set("Retry-After", "1")
				}
				http.Error(rw, "Service Unavailable", http.StatusServiceUnavailable)
				return
			case <-r.Context().Done():
				return
			}
		}
	}
	w.inFlight.Add(1)
	w.totalRequests.Add(1)
	defer func() {
		w.inFlight.Add(-1)
		if p.cfg.MaxInFlightPerWorker > 0 {
			p.signalSlot()
		}
		if p.cfg.MaxWorkerRequests > 0 && w.served.Add(1) >= p.cfg.MaxWorkerRequests {
			p.maybeRecycle(w)
		}
	}()
	w.proxy.ServeHTTP(rw, r)
}

// Stats returns a snapshot of worker pool liveness and request counters.
func (p *Pool) Stats() *PoolStats {
	now := time.Now()
	out := &PoolStats{Workers: make([]WorkerStats, 0, len(p.workers))}
	for _, w := range p.workers {
		var uptime float64
		if ns := w.startedAt.Load(); ns > 0 {
			uptime = now.Sub(time.Unix(0, ns)).Seconds()
		}
		out.Workers = append(out.Workers, WorkerStats{
			ID:            w.id,
			Ready:         w.ready.Load(),
			Draining:      w.draining.Load(),
			InFlight:      w.inFlight.Load(),
			RequestsTotal: w.totalRequests.Load(),
			ErrorsTotal:   w.totalErrors.Load(),
			RestartsTotal: w.restarts.Load(),
			UptimeSeconds: uptime,
		})
	}
	return out
}

// Close stops all workers gracefully and removes their sockets.
func (p *Pool) Close() error {
	if !p.closing.CompareAndSwap(false, true) {
		return nil
	}
	p.cancel() // SIGTERM via cmd.Cancel, SIGKILL after WaitDelay
	p.wg.Wait()
	for _, w := range p.workers {
		w.tr.CloseIdleConnections()
		_ = os.Remove(w.sock)
	}
	return nil
}
