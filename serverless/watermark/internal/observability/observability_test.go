package observability

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewLogger_CanonicalSchemaAlignment(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(&buf, "debug", "fr-par-1")

	l.Warn("watermark_capability_rejected",
		KeyTraceID, "tr-987654",
		KeyErrorCode, "expired_capability",
		KeyHTTPStatus, http.StatusForbidden,
		KeyLatencyMs, LatencyMs(4250*time.Microsecond),
		KeyWorkerName, "watermark_http",
		KeyOperation, "verify_capability",
	)

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("failed to parse JSON log: %v (raw=%s)", err, buf.String())
	}

	if entry["level"] != "warn" {
		t.Fatalf("expected lowercase level 'warn', got %v", entry["level"])
	}
	if entry["message"] != "watermark_capability_rejected" {
		t.Fatalf("expected canonical 'message' field, got %v", entry["message"])
	}
	if _, hasMsg := entry["msg"]; hasMsg {
		t.Fatalf("legacy 'msg' key must be renamed to 'message'")
	}
	if entry[KeyService] != "numan-watermark" {
		t.Fatalf("expected service=numan-watermark, got %v", entry[KeyService])
	}
	if entry[KeyDatacenter] != "fr-par-1" {
		t.Fatalf("expected datacenter=fr-par-1, got %v", entry[KeyDatacenter])
	}
	if entry[KeyTraceID] != "tr-987654" {
		t.Fatalf("expected trace_id=tr-987654, got %v", entry[KeyTraceID])
	}
	if entry[KeyErrorCode] != "expired_capability" {
		t.Fatalf("expected error_code=expired_capability, got %v", entry[KeyErrorCode])
	}
	if entry[KeyHTTPStatus] != float64(http.StatusForbidden) {
		t.Fatalf("expected http_status=403, got %v", entry[KeyHTTPStatus])
	}
	if entry[KeyLatencyMs] != 4.25 {
		t.Fatalf("expected latency_ms=4.25, got %v", entry[KeyLatencyMs])
	}
}

func TestResolveOrGenerateTraceID(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/process", nil)
	req.Header.Set("X-Trace-ID", "trace_abc-123.45")
	if got := ResolveOrGenerateTraceID(req); got != "trace_abc-123.45" {
		t.Fatalf("expected propagated X-Trace-ID, got %q", got)
	}

	// Unsafe / overly long header must be ignored and replaced with a generated ID
	badReq := httptest.NewRequest(http.MethodGet, "/process", nil)
	badReq.Header.Set("X-Trace-ID", "bad\nnewline-injection")
	gen := ResolveOrGenerateTraceID(badReq)
	if gen == "" || strings.Contains(gen, "bad") {
		t.Fatalf("expected safe generated fallback trace_id, got %q", gen)
	}

	// Missing header generates non-empty fallback
	emptyReq := httptest.NewRequest(http.MethodGet, "/process", nil)
	if gen2 := ResolveOrGenerateTraceID(emptyReq); len(gen2) < 12 {
		t.Fatalf("expected generated fallback trace_id, got %q", gen2)
	}
}
