// Package observability provides zero-dependency structured JSON logging
// (with defensive IBAN redaction) and Prometheus text-format v0.0.4 metrics
// for the standalone numan-payment microservice.
package observability

import (
	"context"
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

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

const (
	KeyService    = "service"
	KeyTraceID    = "trace_id"
	KeyErrorCode  = "error_code"
	KeyHTTPStatus = "http_status"
	KeyLatencyMs  = "latency_ms"
	KeyMethod     = "method"
	KeyRoute      = "route"
	KeyProvider   = "provider"
	KeyOperation  = "operation"
	KeyKeyID      = "key_id"
	KeyEventID    = "event_id"
	KeyEventType  = "event_type"
)

const maxTraceIDLen = 64

type traceIDContextKey struct{}

// WithTraceID stores traceID in ctx for cross-service propagation (e.g. X-Trace-ID).
func WithTraceID(ctx context.Context, traceID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !isSafeTraceID(traceID) {
		return ctx
	}
	return context.WithValue(ctx, traceIDContextKey{}, traceID)
}

// TraceIDFromContext returns the propagated trace ID from ctx, if present.
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(traceIDContextKey{}).(string); ok && isSafeTraceID(v) {
		return v
	}
	return ""
}

// ResolveOrGenerateTraceID extracts a safe X-Trace-ID header or generates a random fallback ID.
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
	return fmt.Sprintf("pay-%d", time.Now().UTC().UnixNano())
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

// LatencyMs converts a duration into milliseconds with microsecond precision.
func LatencyMs(d time.Duration) float64 {
	if d < 0 {
		return 0
	}
	return float64(d.Microseconds()) / 1000.0
}

// Logger wraps slog.Logger outputting JSON to stdout with automatic IBAN redaction.
type Logger struct {
	*slog.Logger
}

// NewLogger constructs a structured JSON logger writing to stdout (or w if non-nil).
// Every string attribute is defensively passed through iban.Redact so raw IBANs
// can never leak into logs.
func NewLogger(w io.Writer, level string) *Logger {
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
			switch a.Value.Kind() {
			case slog.KindString:
				a.Value = slog.StringValue(iban.Redact(a.Value.String()))
			case slog.KindAny:
				switch v := a.Value.Any().(type) {
				case error:
					if v != nil {
						a.Value = slog.StringValue(iban.Redact(v.Error()))
					}
				case fmt.Stringer:
					if v != nil {
						a.Value = slog.StringValue(iban.Redact(v.String()))
					}
				}
			default:
				// Other slog.Kind variants (numeric, bool, time, duration, group, logvaluer) cannot hold raw IBAN strings directly;
				// group members are visited recursively by slog.JSONHandler.
			}
			return a
		},
	})
	base := slog.New(handler).With(
		slog.String(KeyService, "numan-payment"),
	)
	return &Logger{Logger: base}
}

// Metrics provides zero-dependency Prometheus text-format v0.0.4 metrics.
type Metrics struct {
	requestsTotal  sync.Map // "<route>|<status>" -> *atomic.Uint64
	authFailures   sync.Map // "<reason>" -> *atomic.Uint64
	webhooksTotal  sync.Map // "<provider>|<outcome>" -> *atomic.Uint64
	providerCalls  sync.Map // "<provider>|<op>" -> *atomic.Uint64
	providerErrors sync.Map // "<provider>|<op>" -> *atomic.Uint64
	inFlight       atomic.Int64
}

// NewMetrics constructs a new zero-dependency Metrics registry.
func NewMetrics() *Metrics {
	return &Metrics{}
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

func (m *Metrics) IncWebhook(provider, outcome string) {
	if m == nil {
		return
	}
	incMapCounter(&m.webhooksTotal, fmt.Sprintf("%s|%s", provider, outcome))
}

func (m *Metrics) IncProviderCall(provider, op string) {
	if m == nil {
		return
	}
	incMapCounter(&m.providerCalls, fmt.Sprintf("%s|%s", provider, op))
}

func (m *Metrics) IncProviderError(provider, op string) {
	if m == nil {
		return
	}
	incMapCounter(&m.providerErrors, fmt.Sprintf("%s|%s", provider, op))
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

// Handler serves Prometheus exposition format v0.0.4 on the internal metrics port.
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

		sb.WriteString("# HELP numan_payment_http_requests_total Total HTTP requests handled by numan-payment.\n")
		sb.WriteString("# TYPE numan_payment_http_requests_total counter\n")
		for _, kv := range sortedCounters(&m.requestsTotal) {
			parts := strings.SplitN(kv.key, "|", 2)
			if len(parts) != 2 {
				continue
			}
			_, _ = fmt.Fprintf(&sb, "numan_payment_http_requests_total{route=\"%s\",status=\"%s\"} %d\n", escapeLabel(parts[0]), escapeLabel(parts[1]), kv.val)
		}

		sb.WriteString("# HELP numan_payment_auth_failures_total Total rejected HMAC or webhook signature authentication attempts by reason.\n")
		sb.WriteString("# TYPE numan_payment_auth_failures_total counter\n")
		for _, kv := range sortedCounters(&m.authFailures) {
			_, _ = fmt.Fprintf(&sb, "numan_payment_auth_failures_total{reason=\"%s\"} %d\n", escapeLabel(kv.key), kv.val)
		}

		sb.WriteString("# HELP numan_payment_webhooks_total Total PSP webhooks processed by provider and outcome.\n")
		sb.WriteString("# TYPE numan_payment_webhooks_total counter\n")
		for _, kv := range sortedCounters(&m.webhooksTotal) {
			parts := strings.SplitN(kv.key, "|", 2)
			if len(parts) != 2 {
				continue
			}
			_, _ = fmt.Fprintf(&sb, "numan_payment_webhooks_total{provider=\"%s\",outcome=\"%s\"} %d\n", escapeLabel(parts[0]), escapeLabel(parts[1]), kv.val)
		}

		sb.WriteString("# HELP numan_payment_provider_calls_total Total outbound PSP API calls by provider and operation.\n")
		sb.WriteString("# TYPE numan_payment_provider_calls_total counter\n")
		for _, kv := range sortedCounters(&m.providerCalls) {
			parts := strings.SplitN(kv.key, "|", 2)
			if len(parts) != 2 {
				continue
			}
			_, _ = fmt.Fprintf(&sb, "numan_payment_provider_calls_total{provider=\"%s\",operation=\"%s\"} %d\n", escapeLabel(parts[0]), escapeLabel(parts[1]), kv.val)
		}

		sb.WriteString("# HELP numan_payment_provider_errors_total Total outbound PSP API call errors by provider and operation.\n")
		sb.WriteString("# TYPE numan_payment_provider_errors_total counter\n")
		for _, kv := range sortedCounters(&m.providerErrors) {
			parts := strings.SplitN(kv.key, "|", 2)
			if len(parts) != 2 {
				continue
			}
			_, _ = fmt.Fprintf(&sb, "numan_payment_provider_errors_total{provider=\"%s\",operation=\"%s\"} %d\n", escapeLabel(parts[0]), escapeLabel(parts[1]), kv.val)
		}

		sb.WriteString("# HELP numan_payment_in_flight_requests Current in-flight HTTP requests in numan-payment.\n")
		sb.WriteString("# TYPE numan_payment_in_flight_requests gauge\n")
		_, _ = fmt.Fprintf(&sb, "numan_payment_in_flight_requests %d\n", m.inFlight.Load())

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
