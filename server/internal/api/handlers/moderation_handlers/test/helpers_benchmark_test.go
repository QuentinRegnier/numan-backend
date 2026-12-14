package moderation_handlers_benchmark_test

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func doModBenchReq(b *testing.B, r *gin.Engine, method, path string, payload []byte) {
	b.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
	}
}
