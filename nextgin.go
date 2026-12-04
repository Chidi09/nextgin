// Package nextgin serves a Next.js application behind a Go HTTP server.
//
// Go owns the HTTP layer: your API routes, build assets and fully static
// pages are answered natively, while SSR, React Server Components, Server
// Actions, ISR and middleware are streamed from a pool of headless Next.js
// workers over Unix domain sockets.
//
// The core is a plain http.Handler (see Frontend / Handler); App adds an
// ergonomic stdlib net/http Router and cron scheduler on top.
package nextgin

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"time"
)

// CronLocker coordinates scheduled job execution across multiple instances or
// rolling deploys (for example via Postgres advisory locks or Redis SET NX).
// TryLock returns ok=true and an optional unlock callback when acquired.
type CronLocker interface {
	TryLock(ctx context.Context, jobName string, ttl time.Duration) (unlock func(), ok bool, err error)
}

// HealthPath is the built-in liveness route registered automatically by New.
// Because it lives under /_nextgin/, it is excluded from App.Export routes.
const HealthPath = "/_nextgin/health"

// DevURLEnv points nextgin at a running `next dev` server. When set (as
// `nextgin dev` does), no build output or workers are needed and every
// frontend request — including HMR websockets — is proxied to it.
const DevURLEnv = "NEXTGIN_DEV_URL"

// InternalURLEnv is set for workers (and by `nextgin dev` for next dev) to the
// URL where the Go server is reachable, so server-side React code can call
// Go API routes.
const InternalURLEnv = "NEXTGIN_INTERNAL_URL"

// InternalSockEnv is set for selfhost workers to an internal 0600 Unix domain
// socket serving the Go Router directly without TCP loopback overhead.
const InternalSockEnv = "NEXTGIN_INTERNAL_SOCK"

// Config configures a Frontend / App.
type Config struct {
	// Workers is the number of Next.js worker processes.
	// Default: runtime.NumCPU(), capped at 4 (each worker holds a full
	// Next.js server in memory; raise it explicitly for bigger machines).
	Workers int
	// Runtime is "node" (default), "bun", or a path to a JS runtime binary.
	Runtime string
	// Assets overrides where the manifest, static files and prerendered pages
	// are read from, e.g. an embed.FS sub-tree for single-binary deploys. The
	// worker's server bundle is always read from the on-disk directory.
	Assets fs.FS
	// DisablePrerendered sends all page requests to Next.js. See
	// HandlerOptions.DisablePrerendered.
	DisablePrerendered bool
	// DisableCompression disables Go-side gzip compression on selfhost
	// (pre-compressed prerendered pages and streaming gzip for dynamic SSR).
	DisableCompression bool
	// DebugHeaders adds X-Nextgin-Source to responses. Defaults to
	// $NEXTGIN_DEBUG_HEADERS == "1".
	DebugHeaders bool
	// TrustForwardedHeaders passes inbound X-Forwarded-* through to Next.js.
	// Enable only behind a trusted reverse proxy / load balancer.
	TrustForwardedHeaders bool
	// SocketDir holds worker sockets. Default os.TempDir().
	SocketDir string
	// StartupTimeout bounds worker boot. Default 30s.
	StartupTimeout time.Duration
	// ShutdownGrace bounds in-flight requests on Close. Default 10s.
	ShutdownGrace time.Duration
	// WarmupPaths lists routes (e.g. "/", "/todos") hit on each worker over
	// UDS after boot and before marking it ready for traffic, eliminating
	// cold module-load latency spikes.
	WarmupPaths []string
	// EnableStatsRoute registers GET /_nextgin/stats guarded by RequireInternal().
	EnableStatsRoute bool
	// SSRCache configures optional Go-side micro-caching (s-maxage /
	// stale-while-revalidate) and singleflight coalescing for dynamic SSR
	// responses from Next.js workers.
	SSRCache *SSRCacheConfig
	// RewriteWorkerRequest optionally customizes outbound worker requests after
	// nextgin strips untrusted internal headers and injects SSR context.
	RewriteWorkerRequest func(out, in *http.Request)
	// MaxInFlightPerWorker caps concurrent requests per worker (0 = unlimited).
	// When all ready workers are at capacity, requests wait up to QueueTimeout
	// before receiving 503 Service Unavailable.
	MaxInFlightPerWorker int
	// QueueTimeout bounds how long requests wait for a worker slot when
	// MaxInFlightPerWorker is set. Default 2s.
	QueueTimeout time.Duration
	// HealthCheckInterval probes each worker's event loop on
	// /_nextgin/worker-ping and restarts workers that fail 3 consecutive probes.
	// 0 disables active probing.
	HealthCheckInterval time.Duration
	// MaxWorkerRequests triggers zero-downtime rolling worker recycling after
	// a worker serves this many requests (when >1 worker is ready). 0 disables.
	MaxWorkerRequests int64
	// CronTimeout is the per-run timeout for scheduled jobs on the selfhost
	// and backend targets. Default 5m.
	CronTimeout time.Duration
	// CronLocker is an optional distributed lock used by the in-process
	// scheduler to prevent duplicate runs during rolling deploys or across
	// replicas. When nil, only the in-process overlap guard is used.
	CronLocker CronLocker
	// ReadHeaderTimeout bounds reading request headers. Default 10s.
	ReadHeaderTimeout time.Duration
	// ReadTimeout bounds reading the entire request (headers + body).
	// Default 15s on backend/vercel targets; 0 (disabled) on selfhost.
	ReadTimeout time.Duration
	// WriteTimeout bounds writing the response.
	// Default 30s on backend/vercel targets; 0 (disabled) on selfhost so SSR
	// streaming is not interrupted.
	WriteTimeout time.Duration
	// IdleTimeout bounds idle keep-alive connections. Default 60s.
	IdleTimeout time.Duration
	// Env is extra environment for workers ("KEY=value").
	Env []string
	// Port is passed to workers as PORT, used by Next.js for self-referencing
	// URLs. Defaults to $PORT. Set it to the port you pass to Run.
	Port string
	// DevURL proxies everything to a `next dev` server instead of using the
	// build output. Defaults to $NEXTGIN_DEV_URL.
	DevURL string
	// Router is an existing Router to use. Default NewRouter() with Recovery.
	Router *Router
	// Logger receives runtime and worker logs. Default slog.Default().
	Logger *slog.Logger
}

// App is the top-level integration: register API routes on Router, then call
// MountFrontend so every unmatched request falls through to Next.js.
type App struct {
	Router       *Router
	Frontend     *Frontend
	cfg          Config
	target       TargetKind
	jobs         []CronJob
	jobNames     map[string]bool
	internalSock string
	internalSrv  *http.Server
}

// New creates an App serving the .nextgin output in dir.
func New(dir string, cfg Config) (*App, error) {
	if cfg.Port == "" {
		cfg.Port = os.Getenv("PORT")
	}
	target, err := DetectTarget()
	if err != nil {
		return nil, err
	}
	r := cfg.Router
	if r == nil {
		r = NewRouter()
		r.Use(Recovery(cfg.loggerOrDefault()))
	}
	r.GET(HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	app := &App{Router: r, cfg: cfg, target: target}
	if cfg.EnableStatsRoute {
		r.GET(StatsPath, RequireInternal()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			WriteJSON(w, http.StatusOK, app.Stats())
		})).ServeHTTP)
	}
	if !exportMode() {
		if target == TargetSelfhost && cfg.DevURL == "" && os.Getenv(DevURLEnv) == "" {
			if err := app.startInternalSocket(); err != nil {
				return nil, err
			}
		}
		f, err := initFrontend(dir, app.cfg, target)
		if err != nil {
			_ = app.closeInternalSocket()
			return nil, err
		}
		app.Frontend = f
	}
	return app, nil
}

// Handler returns the engine-agnostic http.Handler for use with net/http or
// other routers (e.g. chi: r.NotFound(app.Handler().ServeHTTP)).
func (a *App) Handler() http.Handler {
	if a.Frontend == nil {
		return http.NotFoundHandler()
	}
	return a.Frontend
}

// MountFrontend routes every request Router has no route for to Next.js, so
// routes you register on Router (e.g. /api/*) always take priority.
func (a *App) MountFrontend() {
	if a.Frontend == nil {
		return
	}
	a.Router.setFallback(a.Frontend)
}

// Run serves on addr until SIGINT/SIGTERM, then drains in-flight requests
// and stops the workers.
func (a *App) Run(addr string) error {
	if exportMode() {
		if err := a.exportTo(os.Getenv(ExportFileEnv)); err != nil {
			return err
		}
		os.Exit(0)
	}
	return a.runTarget(addr)
}

// Close stops the Next.js workers and internal API Unix socket.
func (a *App) Close() error {
	var firstErr error
	if a.Frontend != nil {
		firstErr = a.Frontend.Close()
	}
	if err := a.closeInternalSocket(); firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// PurgeSSRCache evicts cached SSR entries whose path starts with prefix, or
// clears the entire SSR cache when prefix is empty.
func (a *App) PurgeSSRCache(prefix string) {
	if a.Frontend == nil {
		return
	}
	a.Frontend.PurgeSSRCache(prefix)
}

// Stats returns a snapshot of worker pool, handler, and SSR cache metrics.
func (a *App) Stats() RuntimeStats {
	if a.Frontend == nil {
		return RuntimeStats{}
	}
	return a.Frontend.Stats()
}

func (c Config) loggerOrDefault() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

// exportTo writes the export JSON to path, or to stdout when path is empty.
func (a *App) exportTo(path string) error {
	if path == "" {
		return a.writeExport(os.Stdout)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := a.writeExport(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
