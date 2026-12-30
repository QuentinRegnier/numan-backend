package observability

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Canonical structured log field keys aligned with server/internal/domain/numan_log (zero coupling).
const (
	KeyService    = "service"
	KeyDatacenter = "datacenter"
	KeyTraceID    = "trace_id"
	KeyErrorCode  = "error_code"
	KeyHTTPStatus = "http_status"
	KeyLatencyMs  = "latency_ms"
	KeyWorkerName = "worker_name"
	KeyOperation  = "operation"
	KeyMethod     = "method"
	KeyRoute      = "route"
	KeyDependency = "dependency"
)

const maxTraceIDLen = 64

// ResolveOrGenerateTraceID extracts a safe X-Trace-ID header from r or generates a random fallback ID.
func ResolveOrGenerateTraceID(r *http.Request) string {
	if r != nil {
		if raw := strings.TrimSpace(r.Header.Get("X-Trace-ID")); isSafeTraceID(raw) {
			return raw
		}
	}
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("wm-%d", time.Now().UTC().UnixNano())
}

func isSafeTraceID(s string) bool {
	if len(s) == 0 || len(s) > maxTraceIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// LatencyMs converts a time.Duration to milliseconds with microsecond precision.
func LatencyMs(d time.Duration) float64 {
	if d < 0 {
		return 0
	}
	return float64(d.Microseconds()) / 1000.0
}

// Logger wraps slog.Logger with JSON output to stdout (12-Factor, safe for readOnlyRootFilesystem).
type Logger struct {
	*slog.Logger
}

// NewLogger constructs a structured JSON logger writing exclusively to stdout (or w if non-nil).
// Sensitive fields (capabilities, secrets, signed query strings) must never be passed to it.
func NewLogger(w io.Writer, level string, datacenterID string) *Logger {
	if w == nil {
		w = os.Stdout
	}
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}

	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: lvl,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.MessageKey:
				a.Key = "message"
			case slog.LevelKey:
				if l, ok := a.Value.Any().(slog.Level); ok {
					a.Value = slog.StringValue(strings.ToLower(l.String()))
				}
			}
			return a
		},
	})
	base := slog.New(handler).With(
		slog.String(KeyService, "numan-watermark"),
		slog.String(KeyDatacenter, datacenterID),
	)
	return &Logger{Logger: base}
}

// Metrics provides lightweight, zero-dependency Prometheus text-format metrics for the standalone
// watermark service without importing any server package.
type Metrics struct {
	datacenter string

	requestsTotal   sync.Map // key: "<route>|<status>" -> *atomic.Uint64
	authFailures    sync.Map // key: "<reason>" -> *atomic.Uint64
	workerErrors    sync.Map // key: "<op>" -> *atomic.Uint64
	renderDuration  atomic.Uint64
	renderCount     atomic.Uint64
	leaseAllocTotal atomic.Uint64
	leaseRemaining  atomic.Int64
	cacheHits       atomic.Uint64
	cacheMisses     atomic.Uint64
	asyncDropped    atomic.Uint64
	inFlight        atomic.Int64
}

// NewMetrics creates a new Metrics registry bound to a datacenter label.
func NewMetrics(datacenter string) *Metrics {
	if strings.TrimSpace(datacenter) == "" {
		datacenter = "unknown"
	}
	return &Metrics{datacenter: datacenter}
}

func incMapCounter(m *sync.Map, key string) {
	if existing, ok := m.Load(key); ok {
		existing.(*atomic.Uint64).Add(1)
		return
	}
	v := &atomic.Uint64{}
	actual, _ := m.LoadOrStore(key, v)
	actual.(*atomic.Uint64).Add(1)
}

func (m *Metrics) IncRequest(route string, status int) {
	if m == nil {
		return
	}
	incMapCounter(&m.requestsTotal, fmt.Sprintf("%s|%d", route, status))
}

func (m *Metrics) IncAuthFailure(reason string) {
	if m == nil {
		return
	}
	incMapCounter(&m.authFailures, reason)
}

func (m *Metrics) IncWorkerError(op string) {
	if m == nil {
		return
	}
	incMapCounter(&m.workerErrors, op)
}

func (m *Metrics) ObserveRenderDurationMs(ms int64) {
	if m == nil {
		return
	}
	if ms < 0 {
		ms = 0
	}
	m.renderDuration.Add(uint64(ms))
	m.renderCount.Add(1)
}

func (m *Metrics) IncLeaseAllocated() {
	if m == nil {
		return
	}
	m.leaseAllocTotal.Add(1)
}

func (m *Metrics) SetLeaseRemaining(n int64) {
	if m == nil {
		return
	}
	m.leaseRemaining.Store(n)
}

func (m *Metrics) IncCanonicalCacheHit() {
	if m == nil {
		return
	}
	m.cacheHits.Add(1)
}

func (m *Metrics) IncCanonicalCacheMiss() {
	if m == nil {
		return
	}
	m.cacheMisses.Add(1)
}

func (m *Metrics) IncAsyncEventDropped() {
	if m == nil {
		return
	}
	m.asyncDropped.Add(1)
}

func (m *Metrics) IncInFlight() {
	if m == nil {
		return
	}
	m.inFlight.Add(1)
}

func (m *Metrics) DecInFlight() {
	if m == nil {
		return
	}
	m.inFlight.Add(-1)
}

// Handler returns an http.Handler serving Prometheus exposition format (v0.0.4).
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}

		var sb strings.Builder
		dc := escapeLabel(m.datacenter)

		sb.WriteString("# HELP numan_watermark_http_requests_total Total HTTP requests handled by watermark service.\n")
		sb.WriteString("# TYPE numan_watermark_http_requests_total counter\n")
		for _, kv := range sortedCounters(&m.requestsTotal) {
			parts := strings.SplitN(kv.key, "|", 2)
			if len(parts) != 2 {
				continue
			}
			_, _ = fmt.Fprintf(&sb, "numan_watermark_http_requests_total{datacenter=%q,route=%q,status=%q} %d\n", dc, escapeLabel(parts[0]), escapeLabel(parts[1]), kv.val)
		}

		sb.WriteString("# HELP numan_watermark_auth_failures_total Total rejected capability requests by reason.\n")
		sb.WriteString("# TYPE numan_watermark_auth_failures_total counter\n")
		for _, kv := range sortedCounters(&m.authFailures) {
			_, _ = fmt.Fprintf(&sb, "numan_watermark_auth_failures_total{datacenter=%q,reason=%q} %d\n", dc, escapeLabel(kv.key), kv.val)
		}

		sb.WriteString("# HELP numan_watermark_worker_errors_total Total worker-ingest errors by operation.\n")
		sb.WriteString("# TYPE numan_watermark_worker_errors_total counter\n")
		for _, kv := range sortedCounters(&m.workerErrors) {
			_, _ = fmt.Fprintf(&sb, "numan_watermark_worker_errors_total{datacenter=%q,op=%q} %d\n", dc, escapeLabel(kv.key), kv.val)
		}

		sb.WriteString("# HELP numan_watermark_render_duration_ms_sum Cumulative AVIF watermark render duration in milliseconds.\n")
		sb.WriteString("# TYPE numan_watermark_render_duration_ms_sum counter\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_render_duration_ms_sum{datacenter=%q} %d\n", dc, m.renderDuration.Load())

		sb.WriteString("# HELP numan_watermark_render_total Total AVIF watermark renders completed.\n")
		sb.WriteString("# TYPE numan_watermark_render_total counter\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_render_total{datacenter=%q} %d\n", dc, m.renderCount.Load())

		sb.WriteString("# HELP numan_watermark_hilo_leases_allocated_total Total HiLo ID leases allocated from local worker-ingest.\n")
		sb.WriteString("# TYPE numan_watermark_hilo_leases_allocated_total counter\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_hilo_leases_allocated_total{datacenter=%q} %d\n", dc, m.leaseAllocTotal.Load())

		sb.WriteString("# HELP numan_watermark_hilo_lease_remaining Remaining candidate IDs in active local HiLo lease.\n")
		sb.WriteString("# TYPE numan_watermark_hilo_lease_remaining gauge\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_hilo_lease_remaining{datacenter=%q} %d\n", dc, m.leaseRemaining.Load())

		sb.WriteString("# HELP numan_watermark_canonical_cache_hits_total Canonical delivery ID cache hits.\n")
		sb.WriteString("# TYPE numan_watermark_canonical_cache_hits_total counter\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_canonical_cache_hits_total{datacenter=%q} %d\n", dc, m.cacheHits.Load())

		sb.WriteString("# HELP numan_watermark_canonical_cache_misses_total Canonical delivery ID cache misses.\n")
		sb.WriteString("# TYPE numan_watermark_canonical_cache_misses_total counter\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_canonical_cache_misses_total{datacenter=%q} %d\n", dc, m.cacheMisses.Load())

		sb.WriteString("# HELP numan_watermark_async_events_dropped_total Dropped non-critical post-render events due to full buffer.\n")
		sb.WriteString("# TYPE numan_watermark_async_events_dropped_total counter\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_async_events_dropped_total{datacenter=%q} %d\n", dc, m.asyncDropped.Load())

		sb.WriteString("# HELP numan_watermark_in_flight_requests Current in-flight /process requests.\n")
		sb.WriteString("# TYPE numan_watermark_in_flight_requests gauge\n")
		_, _ = fmt.Fprintf(&sb, "numan_watermark_in_flight_requests{datacenter=%q} %d\n", dc, m.inFlight.Load())

		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, sb.String())
	})
}

type counterKV struct {
	key string
	val uint64
}

func sortedCounters(m *sync.Map) []counterKV {
	var list []counterKV
	m.Range(func(k, v any) bool {
		ks, ok1 := k.(string)
		cv, ok2 := v.(*atomic.Uint64)
		if ok1 && ok2 {
			list = append(list, counterKV{key: ks, val: cv.Load()})
		}
		return true
	})
	sort.Slice(list, func(i, j int) bool { return list[i].key < list[j].key })
	return list
}

func escapeLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}
