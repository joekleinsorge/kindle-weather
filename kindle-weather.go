package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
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
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	secretMountPath        = "/etc/secrets"
	weatherAPIURLTemplate  = "https://api.openweathermap.org/data/3.0/onecall?lat=29.65&lon=-81.20&exclude=minutely&appid=%s&units=imperial"
	noaaAPIURLDefault      = "https://api.tidesandcurrents.noaa.gov/api/prod/datagetter?product=predictions&application=NOS.COOPS.TAC.WL&datum=MLLW&station=8720218&time_zone=lst_ldt&units=english&interval=hilo&format=json&date=today"
	spacedevsAPIURLDefault = "https://ll.thespacedevs.com/2.3.0/launches/upcoming/?location__ids=27&format=json"
	maxAPIResponseBytes    = 2 << 20
)

//go:embed templates/*
var templatesFS embed.FS

var (
	tmpl    = template.Must(template.ParseFS(templatesFS, "templates/index.html"))
	svgTmpl = template.Must(template.ParseFS(templatesFS, "templates/dashboard.svg"))

	weatherAPIURL   string
	noaaAPIURL      = noaaAPIURLDefault
	spacedevsAPIURL = spacedevsAPIURLDefault
	surfAPIURL      = surfAPIURLDefault
	upstream        = newUpstream()

	httpClient = &http.Client{Timeout: 8 * time.Second, Transport: otelhttp.NewTransport(http.DefaultTransport)}
	// OpenWeather requires its API key in the URL query. Keep that request out
	// of automatic HTTP client tracing so query parameters cannot reach traces.
	weatherHTTPClient   = &http.Client{Timeout: 8 * time.Second, Transport: http.DefaultTransport}
	launchHTTPClient    = &http.Client{Timeout: 2 * time.Second, Transport: otelhttp.NewTransport(http.DefaultTransport)}
	autoRefresh         = 30 * time.Minute
	enableRocketPreview bool

	httpRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Total number of HTTP requests",
	}, []string{"method", "path", "status"})

	httpRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request duration in seconds",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"method", "path"})

	apiRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "api_requests_total",
		Help: "Total number of external API requests",
	}, []string{"api"})

	apiRequestErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "api_request_errors_total",
		Help: "Total number of external API refresh failures",
	}, []string{"api"})

	apiRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "api_request_duration_seconds",
		Help:    "External API request duration in seconds",
		Buckets: []float64{.05, .1, .25, .5, 1, 2, 4, 8},
	}, []string{"api"})

	cacheRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cache_requests_total",
		Help: "Cache request outcomes",
	}, []string{"source", "result"})

	sourceDataAgeSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "source_data_age_seconds",
		Help: "Age of the data currently presented by source",
	}, []string{"source"})
)

type APIError struct {
	URL       string
	Operation string
	Err       error
}

type logEntry struct {
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Message   string `json:"message"`
	Method    string `json:"method,omitempty"`
	Path      string `json:"path,omitempty"`
	Status    int    `json:"status,omitempty"`
	Duration  string `json:"duration,omitempty"`
	IP        string `json:"ip,omitempty"`
}

func configureRuntime() error {
	weatherAPIURL = strings.TrimSpace(os.Getenv("WEATHER_API_URL"))
	if weatherAPIURL == "" {
		openWeatherAPIKey := strings.TrimSpace(os.Getenv("OPENWEATHER_API_KEY"))
		if openWeatherAPIKey == "" {
			var err error
			openWeatherAPIKey, err = readSecret("openweather-api-key")
			if err != nil {
				return fmt.Errorf("failed to read OpenWeather API key: %w", err)
			}
		}
		weatherAPIURL = fmt.Sprintf(weatherAPIURLTemplate, openWeatherAPIKey)
	}
	noaaAPIURL = envOr("NOAA_API_URL", noaaAPIURLDefault)
	spacedevsAPIURL = envOr("SPACEDEVS_API_URL", spacedevsAPIURLDefault)
	surfAPIURL = envOr("SURF_API_URL", surfAPIURLDefault)
	upstream = newUpstream()
	autoRefresh = parseEnvDurationSeconds("AUTO_REFRESH_SECONDS", 30*time.Minute)
	launchHTTPClient.Timeout = parseEnvDurationSeconds("LAUNCH_API_TIMEOUT_SECONDS", 2*time.Second)
	enableRocketPreview = parseEnvBool("ENABLE_ROCKET_PREVIEW")
	return nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func readSecret(secretName string) (string, error) {
	secretValue, err := os.ReadFile(filepath.Join(secretMountPath, secretName))
	if err != nil {
		return "", fmt.Errorf("failed to read secret file: %v", err)
	}
	return strings.TrimSpace(string(secretValue)), nil
}

// parseEnvDurationSeconds reads a positive whole number of seconds.
func parseEnvDurationSeconds(key string, def time.Duration) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil || secs <= 0 {
		return def
	}
	return time.Duration(secs) * time.Second
}

func parseEnvBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func setupOpenTelemetry(ctx context.Context) (func(context.Context) error, error) {
	if envOr("OTEL_EXPORTER_OTLP_ENDPOINT", "") == "" && envOr("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "") == "" {
		return nil, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("create OTLP trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(resource.NewWithAttributes("", attribute.String("service.name", envOr("OTEL_SERVICE_NAME", "kindle-weather")))),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Shutdown, nil
}

func logJSON(entry logEntry) {
	jsonEntry, err := json.Marshal(entry)
	if err != nil {
		log.Println("Error marshalling log entry:", err)
		return
	}
	fmt.Println(string(jsonEntry))
}

func logMessage(level, format string, args ...any) {
	logJSON(logEntry{Timestamp: time.Now().Format(time.RFC3339), Level: level, Message: fmt.Sprintf(format, args...)})
}

type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lrw := &loggingResponseWriter{w, http.StatusOK}
		next.ServeHTTP(lrw, r)
		duration := time.Since(start)

		httpRequestsTotal.WithLabelValues(r.Method, r.URL.Path, strconv.Itoa(lrw.statusCode)).Inc()
		httpRequestDuration.WithLabelValues(r.Method, r.URL.Path).Observe(duration.Seconds())
		logJSON(logEntry{
			Timestamp: time.Now().Format(time.RFC3339),
			Level:     "INFO",
			Message:   "Request completed",
			Method:    r.Method,
			Path:      r.URL.Path,
			Status:    lrw.statusCode,
			Duration:  duration.String(),
			IP:        r.RemoteAddr,
		})
	})
}

func recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				logMessage("ERROR", "Recovered request panic: %v", recovered)
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (e *APIError) Error() string {
	return fmt.Sprintf("error during %s: %v (url: %s)", e.Operation, e.Err, redactURL(e.URL))
}

func redactURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "[invalid URL]"
	}
	q := u.Query()
	for key := range q {
		switch strings.ToLower(key) {
		case "appid", "api_key", "apikey", "key", "token", "access_token":
			q.Set(key, "REDACTED")
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--healthcheck" {
		os.Exit(runHealthcheck())
	}
	if err := configureRuntime(); err != nil {
		logMessage("FATAL", "%s", err)
		os.Exit(1)
	}
	otelShutdown, err := setupOpenTelemetry(context.Background())
	if err != nil {
		logMessage("ERROR", "Failed to initialize OpenTelemetry: %v", err)
	}

	server := &http.Server{
		Addr:              ":8080",
		Handler:           recoveryMiddleware(newMux()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      12 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	serverErrors := make(chan error, 1)
	go func() {
		logMessage("INFO", "Server started at http://localhost:8080")
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErrors <- err
		}
	}()

	shutdownSignal, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case <-shutdownSignal.Done():
	case err := <-serverErrors:
		logMessage("FATAL", "Server failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	if otelShutdown != nil {
		if err := otelShutdown(ctx); err != nil {
			logMessage("ERROR", "Failed to shut down OpenTelemetry: %v", err)
		}
	}
}

// newMux routes every endpoint. Dashboard and asset requests are logged.
func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	traced := func(pattern, name string, h http.Handler) { mux.Handle(pattern, otelhttp.NewHandler(h, name)) }
	logged := func(pattern, name string, h http.Handler) {
		mux.Handle(pattern, loggingMiddleware(otelhttp.NewHandler(h, name)))
	}
	logged("GET /{$}", "GET /", dashboardHandler(tmpl, "text/html; charset=utf-8"))
	logged("GET /dashboard.svg", "GET /dashboard.svg", dashboardHandler(svgTmpl, "image/svg+xml; charset=utf-8"))
	logged("GET /css/", "GET /css", http.StripPrefix("/css/", http.FileServer(http.Dir("css"))))
	logged("GET /font/", "GET /font", http.StripPrefix("/font/", http.FileServer(http.Dir("font"))))
	traced("GET /metrics", "GET /metrics", promhttp.Handler())
	traced("GET /health", "GET /health", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, `{"status":"healthy"}`+"\n")
	}))
	traced("GET /ready", "GET /ready", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if weatherAPIURL == "" {
			writeJSON(w, http.StatusServiceUnavailable, `{"status":"not ready"}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"status":"ready"}`)
	}))
	return mux
}

func writeJSON(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

func runHealthcheck() int {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:8080/health")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
