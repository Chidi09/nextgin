package nextgin

// StatsPath is the optional internal observability route registered when
// Config.EnableStatsRoute is true. Excluded from App.Export() under /_nextgin/.
const StatsPath = "/_nextgin/stats"

// RuntimeStats snapshots pool, handler, and SSR cache metrics.
type RuntimeStats struct {
	Pool    *PoolStats    `json:"pool,omitempty"`
	Handler *HandlerStats `json:"handler,omitempty"`
}

// PoolStats reports the current state of the Next.js worker pool.
type PoolStats struct {
	Workers []WorkerStats `json:"workers"`
}

// WorkerStats reports per-worker liveness, load, and lifetime counters.
type WorkerStats struct {
	ID            int     `json:"id"`
	Ready         bool    `json:"ready"`
	Draining      bool    `json:"draining"`
	InFlight      int64   `json:"inFlight"`
	RequestsTotal int64   `json:"requestsTotal"`
	ErrorsTotal   int64   `json:"errorsTotal"`
	RestartsTotal int64   `json:"restartsTotal"`
	UptimeSeconds float64 `json:"uptimeSeconds"`
}

// HandlerStats reports request routing counts across Go fast paths and workers.
type HandlerStats struct {
	StaticHits         int64          `json:"staticHits"`
	PrerenderedHits    int64          `json:"prerenderedHits"`
	PrerenderedRSCHits int64          `json:"prerenderedRscHits"`
	WorkerForwards     int64          `json:"workerForwards"`
	Cache              *SSRCacheStats `json:"cache,omitempty"`
}

// SSRCacheStats reports Go-side SSR micro-cache counters.
type SSRCacheStats struct {
	Entries   int   `json:"entries"`
	Hits      int64 `json:"hits"`
	StaleHits int64 `json:"staleHits"`
	Coalesced int64 `json:"coalesced"`
	Misses    int64 `json:"misses"`
	Evictions int64 `json:"evictions"`
	Purges    int64 `json:"purges"`
}
