package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

// version is set at build time via -ldflags="-X main.version=x.y.z".
// Falls back to "dev" when running locally with go run.
var version = "dev"

// Discogs API response shapes

type discogsArtist struct {
	Name string `json:"name"`
}

type discogsLabel struct {
	Name string `json:"name"`
}

type discogsBasicInfo struct {
	Title      string          `json:"title"`
	Year       int             `json:"year"`
	Artists    []discogsArtist `json:"artists"`
	Labels     []discogsLabel  `json:"labels"`
	CoverImage string          `json:"cover_image"`
}

type discogsRelease struct {
	ID               int              `json:"id"`
	DateAdded        string           `json:"date_added"`
	BasicInformation discogsBasicInfo `json:"basic_information"`
}

type discogsPagination struct {
	Page    int `json:"page"`
	Pages   int `json:"pages"`
	PerPage int `json:"per_page"`
	Items   int `json:"items"`
}

type discogsCollection struct {
	Pagination discogsPagination `json:"pagination"`
	Releases   []discogsRelease  `json:"releases"`
}

// Outbound shapes

type collectionItem struct {
	ID        int    `json:"id"`
	Artist    string `json:"artist"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	Label     string `json:"label"`
	CoverURL  string `json:"cover_url"`
	DateAdded string `json:"date_added"`
}

// collectionResponse is the envelope returned by GET /collection.
type collectionResponse struct {
	Page     int              `json:"page"`
	Pages    int              `json:"pages"`
	Items    int              `json:"items"`
	Releases []collectionItem `json:"releases"`
}

// app holds dependencies so handlers are testable without globals.
type app struct {
	discogsBase     string
	httpClient      *http.Client
	token           string
	tokenFile       string
	consumerKey     string
	consumerSecret  string
	defaultUsername string
	collectionSize  prometheus.Gauge
	discogsRequests *prometheus.CounterVec
	requestsTotal   *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	redisClient     *redis.Client // nil when cache is not configured
	cacheTTL        time.Duration
}

// cacheKeep is how long the default user's saved pages stay in Redis.
// Past cacheTTL a page is still served, and a refresh runs behind it.
const cacheKeep = 7 * 24 * time.Hour

// refreshEvery spaces out refreshes of one page, so a Discogs outage or rate
// limit gets one retry a minute instead of one per visitor.
const refreshEvery = time.Minute

// readBindingFile reads a single key from a Service Binding volume mount.
// Returns an empty string if the file does not exist or cannot be read.
func readBindingFile(root, binding, key string) string {
	b, err := os.ReadFile(filepath.Join(root, binding, key))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// discogsToken prefers the mounted file so a rotated token is picked up without a
// restart. The env var stays as the fallback, which is how it is set locally.
func (a *app) discogsToken() string {
	if a.tokenFile != "" {
		if b, err := os.ReadFile(a.tokenFile); err == nil {
			if t := strings.TrimSpace(string(b)); t != "" {
				return t
			}
		}
	}
	return a.token
}

// statusResponseWriter wraps http.ResponseWriter to capture the status code
// written by a handler so the metrics middleware can record it.
type statusResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *statusResponseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// metricsSkipPaths lists paths that are excluded from Prometheus instrumentation
// to avoid polluting metrics with noise (probes, browser auto-requests, etc.).
var metricsSkipPaths = map[string]struct{}{
	"/favicon.ico": {},
	"/healthz":     {},
	"/robots.txt":  {},
}

// metricsKnownPaths is the set of routes this API actually serves.
// Any request path not in this set is recorded under the label "unknown" to
// prevent a cardinality explosion when automated scanners probe arbitrary paths.
var metricsKnownPaths = map[string]struct{}{
	"/collection": {},
}

// metricsMiddleware records http_requests_total and http_request_duration_seconds
// for every request passing through it. Paths in metricsSkipPaths are not
// recorded. It is a no-op when metrics are not initialised (e.g. in unit tests
// that construct app directly).
func (a *app) metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.requestsTotal == nil || a.requestDuration == nil {
			next.ServeHTTP(w, r)
			return
		}
		if _, skip := metricsSkipPaths[r.URL.Path]; skip {
			next.ServeHTTP(w, r)
			return
		}
		rw := &statusResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		pathLabel := r.URL.Path
		if _, ok := metricsKnownPaths[pathLabel]; !ok {
			pathLabel = "unknown"
		}
		start := time.Now()
		next.ServeHTTP(rw, r)
		duration := time.Since(start).Seconds()
		a.requestsTotal.WithLabelValues(r.Method, pathLabel, strconv.Itoa(rw.statusCode)).Inc()
		a.requestDuration.WithLabelValues(r.Method, pathLabel).Observe(duration)
	})
}

// errUserNotFound is Discogs answering 404 for a username that does not exist.
var errUserNotFound = errors.New("discogs user not found")

// errPageOutOfRange is a page number past the end of the collection.
var errPageOutOfRange = errors.New("page out of range")

// fetchPage makes a single authenticated GET request to Discogs and decodes
// the response into a discogsCollection.
func (a *app) fetchPage(ctx context.Context, token, url string) (discogsCollection, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return discogsCollection{}, err
	}

	// Discogs requires a descriptive User-Agent - requests without one are rejected.
	req.Header.Set("User-Agent", "my-vinyl-api/1.0 +https://github.com/cujarrett/my-vinyl-api")
	if token != "" {
		req.Header.Set("Authorization", "Discogs token="+token)
	} else {
		req.Header.Set("Authorization", fmt.Sprintf("Discogs key=%s, secret=%s", a.consumerKey, a.consumerSecret))
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return discogsCollection{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if a.discogsRequests != nil {
		a.discogsRequests.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()
	}
	if resp.StatusCode == http.StatusNotFound {
		return discogsCollection{}, errUserNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return discogsCollection{}, fmt.Errorf("upstream status %d", resp.StatusCode)
	}

	var dc discogsCollection
	if err := json.NewDecoder(resp.Body).Decode(&dc); err != nil {
		return discogsCollection{}, err
	}
	return dc, nil
}

// writeJSONError is a small helper to send a consistent JSON error body.
// Setting the header before WriteHeader is important - headers can't be
// changed after the status code is written.
func writeJSONError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	b, _ := json.Marshal(map[string]string{"error": msg})
	w.Write(b) //nolint:errcheck
}

// corsMiddleware adds the CORS header to every response.
// allowedOrigin must be the exact origin of the SPA (scheme + hostname, no path).
func corsMiddleware(allowedOrigin string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
		next.ServeHTTP(w, r)
	})
}

// notFoundHandler is the catch-all route. It logs the request so that scanner
// and probe traffic is visible in structured logs, then returns a bare 404 with
// no body to avoid leaking information to automated scanners.
func notFoundHandler(w http.ResponseWriter, r *http.Request) {
	log.Printf("404 %s %s %q", r.Method, r.URL.Path, r.Header.Get("User-Agent"))
	w.WriteHeader(http.StatusNotFound)
}

// healthHandler is a simple liveness probe used by Kubernetes to know the
// container is up. No logic - just return 200 OK with a JSON body.
func healthHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"status":"ok","version":%q}`, version) //nolint:errcheck
}

// collectionHandler proxies a single page of the Discogs collection and returns
// it as a paginated envelope. Discogs sorts the pages, so a client can show
// each page as it arrives without reordering what is already on screen.
func (a *app) collectionHandler(w http.ResponseWriter, r *http.Request) {
	username := a.defaultUsername
	if q := r.URL.Query().Get("username"); q != "" {
		username = q
	}
	if username == "" {
		writeJSONError(w, "missing configuration", http.StatusInternalServerError)
		return
	}

	// Parse page param (default 1, must be >= 1).
	page := 1
	if q := r.URL.Query().Get("page"); q != "" {
		var err error
		page, err = strconv.Atoi(q)
		if err != nil || page < 1 {
			writeJSONError(w, "page must be a positive integer", http.StatusBadRequest)
			return
		}
	}

	// sort=added: newest first. Anything else: A to Z by artist.
	sort := "sort=artist&sort_order=asc"
	if r.URL.Query().Get("sort") == "added" {
		sort = "sort=added&sort_order=desc"
	}

	// 100 is the largest page Discogs serves.
	// A 5,000 record collection then stays under its 60 requests a minute.
	pageURL := fmt.Sprintf(
		"%s/users/%s/collection/folders/0/releases?per_page=100&page=%d&%s",
		a.discogsBase, url.PathEscape(username), page, sort,
	)

	cacheKey := fmt.Sprintf("collection:%s:%s:%d", username, sort, page)
	// Anyone can ask for any username, and Redis has little memory.
	// Only the default user's pages are kept past cacheTTL.
	keep := a.cacheTTL
	if username == a.defaultUsername {
		keep = max(cacheKeep, a.cacheTTL)
	}

	if saved, age, ok := a.savedPage(r.Context(), cacheKey, keep); ok {
		cacheStatus := "HIT"
		if age >= a.cacheTTL {
			cacheStatus = "STALE"
			go a.refreshPage(cacheKey, pageURL, page, keep)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", cacheStatus)
		w.Write(saved) //nolint:errcheck
		return
	}

	b, err := a.buildPage(r.Context(), cacheKey, pageURL, page, keep)
	switch {
	case errors.Is(err, errUserNotFound):
		writeJSONError(w, "user not found", http.StatusNotFound)
		return
	case errors.Is(err, errPageOutOfRange):
		writeJSONError(w, "page out of range", http.StatusBadRequest)
		return
	case err != nil:
		writeJSONError(w, "failed to fetch collection", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b) //nolint:errcheck
}

// savedPage returns a page from Redis and its age.
// Every page is saved for keep, so the time it has left gives its age.
func (a *app) savedPage(ctx context.Context, cacheKey string, keep time.Duration) ([]byte, time.Duration, bool) {
	if a.redisClient == nil {
		return nil, 0, false
	}
	pipe := a.redisClient.Pipeline()
	get := pipe.Get(ctx, cacheKey)
	left := pipe.PTTL(ctx, cacheKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, 0, false
	}
	return []byte(get.Val()), keep - left.Val(), true
}

// refreshPage fetches a page again after the visitor already has the saved copy.
//   - Discogs fails: the saved copy stays.
//   - The user or page is gone: the saved copy is deleted.
func (a *app) refreshPage(cacheKey, pageURL string, page int, keep time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Only the first caller each refreshEvery gets to set this key.
	first, err := a.redisClient.SetNX(ctx, "refreshing:"+cacheKey, 1, refreshEvery).Result()
	if err != nil || !first {
		return
	}
	_, err = a.buildPage(ctx, cacheKey, pageURL, page, keep)
	if errors.Is(err, errUserNotFound) || errors.Is(err, errPageOutOfRange) {
		a.redisClient.Del(ctx, cacheKey)
		return
	}
	if err != nil {
		log.Printf("refresh failed, keeping the saved page: %v", err)
	}
}

// buildPage fetches one page from Discogs, converts it to the response body
// and saves it in Redis.
func (a *app) buildPage(ctx context.Context, cacheKey, pageURL string, page int, keep time.Duration) ([]byte, error) {
	dc, err := a.fetchPage(ctx, a.discogsToken(), pageURL)
	if err != nil {
		return nil, err
	}

	// Validate the requested page doesn't exceed the Discogs total.
	// Guard against pages=0 for empty collections by treating it as 1.
	totalPages := dc.Pagination.Pages
	if totalPages == 0 {
		totalPages = 1
	}
	if page > totalPages {
		return nil, errPageOutOfRange
	}

	items := make([]collectionItem, 0, len(dc.Releases))
	for _, rel := range dc.Releases {
		item := collectionItem{
			ID:        rel.ID,
			Title:     rel.BasicInformation.Title,
			Year:      rel.BasicInformation.Year,
			CoverURL:  rel.BasicInformation.CoverImage,
			DateAdded: rel.DateAdded,
		}
		// Guard against empty slices before indexing - some releases have no artist/label.
		if len(rel.BasicInformation.Artists) > 0 {
			item.Artist = rel.BasicInformation.Artists[0].Name
		}
		if len(rel.BasicInformation.Labels) > 0 {
			item.Label = rel.BasicInformation.Labels[0].Name
		}
		items = append(items, item)
	}

	if a.collectionSize != nil {
		a.collectionSize.Set(float64(dc.Pagination.Items))
	}

	resp := collectionResponse{
		Page:     dc.Pagination.Page,
		Pages:    dc.Pagination.Pages,
		Items:    dc.Pagination.Items,
		Releases: items,
	}

	b, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	if a.redisClient != nil {
		if err := a.redisClient.Set(ctx, cacheKey, b, keep).Err(); err != nil {
			log.Printf("cache set error: %v", err)
		}
	}
	return b, nil
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	metricsPort := os.Getenv("METRICS_PORT")
	if metricsPort == "" {
		metricsPort = "9090"
	}

	// Set up a dedicated Prometheus registry so /metrics is never accidentally
	// served on the main port and the default global registry is not polluted.
	reg := prometheus.NewRegistry()
	requestsTotal := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total number of HTTP requests by method, path, and status code.",
		},
		[]string{"method", "path", "status_code"},
	)
	requestDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "HTTP request duration in seconds by method and path.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "path"},
	)
	collectionSize := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "discogs_collection_size",
		Help: "Number of records returned from Discogs on the most recent successful fetch.",
	})
	// Discogs allows 60 requests a minute and answers 429 past that.
	// The rate of this counter shows how close the API runs to the limit.
	discogsRequests := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "discogs_requests_total",
			Help: "Total number of requests sent to Discogs by response status code.",
		},
		[]string{"status_code"},
	)
	reg.MustRegister(requestsTotal, requestDuration, collectionSize, discogsRequests)
	// Prometheus sees no increase when a series is born at 1.
	// Starting 429 at zero lets the first one fire the alert.
	discogsRequests.WithLabelValues("429")

	// Service Binding root - $SERVICE_BINDING_ROOT env or /bindings by convention.
	bindingRoot := os.Getenv("SERVICE_BINDING_ROOT")
	if bindingRoot == "" {
		bindingRoot = "/bindings"
	}
	var redisClient *redis.Client
	if host := readBindingFile(bindingRoot, "cache", "host"); host != "" {
		port := readBindingFile(bindingRoot, "cache", "port")
		if port == "" {
			port = "6379"
		}
		redisClient = redis.NewClient(&redis.Options{
			Addr: host + ":" + port,
		})
		log.Printf("cache: Redis at %s:%s", host, port)
	} else {
		log.Printf("cache: no binding found, caching disabled")
	}
	cacheTTL := 5 * time.Minute
	if ttlStr := os.Getenv("CACHE_TTL"); ttlStr != "" {
		if d, err := time.ParseDuration(ttlStr); err == nil {
			cacheTTL = d
		}
	}

	// The platform mounts secretsFrom Secrets at /secrets/<secret>/<key>.
	tokenFile := os.Getenv("DISCOGS_TOKEN_FILE")
	if tokenFile == "" {
		tokenFile = "/secrets/discogs-credentials/DISCOGS_TOKEN"
	}
	a := &app{
		discogsBase:     "https://api.discogs.com",
		httpClient:      &http.Client{Timeout: 15 * time.Second},
		token:           os.Getenv("DISCOGS_TOKEN"),
		tokenFile:       tokenFile,
		consumerKey:     os.Getenv("DISCOGS_CONSUMER_KEY"),
		consumerSecret:  os.Getenv("DISCOGS_CONSUMER_SECRET"),
		defaultUsername: "cujarrett",
		collectionSize:  collectionSize,
		discogsRequests: discogsRequests,
		requestsTotal:   requestsTotal,
		requestDuration: requestDuration,
		redisClient:     redisClient,
		cacheTTL:        cacheTTL,
	}
	// Fail fast at startup rather than returning errors on every request.
	if a.discogsToken() == "" && (a.consumerKey == "" || a.consumerSecret == "") {
		log.Fatal("DISCOGS_TOKEN or both DISCOGS_CONSUMER_KEY and DISCOGS_CONSUMER_SECRET are required")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/collection", a.collectionHandler)
	mux.HandleFunc("/", notFoundHandler)

	// Wrap the whole mux: metrics outermost so every request is counted, then CORS.
	// Only the SPA origin is allowed - browsers will block requests from any other site.
	handler := a.metricsMiddleware(corsMiddleware("https://myvinyl.mattjarrett.dev", mux))

	// Start the metrics server on a separate port. This port is never publicly
	// exposed - only the in-cluster Prometheus scraper reaches it.
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	metricsSrv := &http.Server{
		Addr:              ":" + metricsPort,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		log.Printf("metrics server listening on :%s", metricsPort)
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("my-vinyl-api %s listening on :%s", version, port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	log.Printf("shutting down")
	// Kubernetes sends SIGKILL after 30s, so finish draining well before that.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("metrics shutdown: %v", err)
	}
}
