package nextgin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

const statsManifest = `{
  "version": 1, "buildId": "b1", "nextVersion": "16.4.6", "basePath": "", "trailingSlash": false,
  "worker": {"dir": "server", "entry": "server/nextgin-worker.cjs"},
  "staticFiles": [
    {"pathname": "/robots.txt", "file": "static/robots.txt", "immutable": false, "headers": {"cache-control": "public, max-age=0"}}
  ],
  "prerendered": [
    {"pathname": "/", "file": "prerendered/index.html", "status": 200, "headers": {"content-type": "text/html; charset=utf-8"}}
  ],
  "bypass": []
}`

func TestHandlerAndCacheStats(t *testing.T) {
	m, err := ParseManifest([]byte(statsManifest))
	if err != nil {
		t.Fatal(err)
	}
	fsys := fstest.MapFS{
		"static/robots.txt":      {Data: []byte("User-agent: *\n")},
		"prerendered/index.html": {Data: []byte("<html>home</html>")},
	}
	h, err := NewHandler(m, fsys, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "s-maxage=60")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}), HandlerOptions{
		SSRCache: &SSRCacheConfig{Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/todos", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/todos", nil))
	h.PurgeSSRCache("/todos")

	st := h.Stats()
	if st.StaticHits != 1 || st.PrerenderedHits != 1 || st.WorkerForwards != 2 {
		t.Fatalf("unexpected handler stats: %+v", st)
	}
	if st.Cache == nil || st.Cache.Misses != 1 || st.Cache.Hits != 1 || st.Cache.Purges != 1 || st.Cache.Entries != 0 {
		t.Fatalf("unexpected cache stats: %+v", st.Cache)
	}
}

func TestStatsRouteRequiresInternalSecret(t *testing.T) {
	t.Setenv(InternalSecretEnv, "super-secret")
	r := NewRouter()
	app := &App{Router: r}
	r.GET(StatsPath, RequireInternal()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, app.Stats())
	})).ServeHTTP)

	rec401 := httptest.NewRecorder()
	r.ServeHTTP(rec401, httptest.NewRequest(http.MethodGet, StatsPath, nil))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("status without secret = %d, want 401", rec401.Code)
	}

	req200 := httptest.NewRequest(http.MethodGet, StatsPath, nil)
	req200.Header.Set(InternalHeader, "super-secret")
	rec200 := httptest.NewRecorder()
	r.ServeHTTP(rec200, req200)
	if rec200.Code != http.StatusOK {
		t.Fatalf("status with secret = %d, want 200", rec200.Code)
	}
	var decoded RuntimeStats
	if err := json.Unmarshal(rec200.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
}
