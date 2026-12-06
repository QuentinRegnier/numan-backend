package numan_error

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := logger.Log
	logger.Log = zerolog.New(&buf)
	t.Cleanup(func() {
		logger.Log = orig
	})
	return &buf
}

func TestRespondWithError_4xxClientAppError_LogsDebugAndHidesInternalCause(t *testing.T) {
	gin.SetMode(gin.TestMode)
	buf := captureLogs(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Set("trace_id", "trace-4xx")

	internalCause := New("sql: secret table column_x constraint")
	RespondWithError(c, NewBadRequest(CodeInvalidPayload, "Payload invalide", internalCause))

	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var resp PublicErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "Payload invalide", resp.Error)
	assert.Equal(t, CodeInvalidPayload, resp.Code)
	assert.Equal(t, "trace-4xx", resp.TraceID)
	assert.NotContains(t, rec.Body.String(), "secret table")

	rawLog := buf.String()
	assert.Equal(t, 1, bytes.Count(buf.Bytes(), []byte(`"trace_id"`)), "trace_id must not be duplicated")

	var logEntry map[string]any
	require.NoError(t, json.Unmarshal([]byte(rawLog), &logEntry))
	assert.Equal(t, "debug", logEntry["level"])
	assert.Equal(t, "http_client_error_response", logEntry["message"])
	assert.Equal(t, "trace-4xx", logEntry[numan_log.LogKeyTraceID])
	assert.Equal(t, CodeInvalidPayload, logEntry[numan_log.LogKeyErrorCode])
	assert.Equal(t, float64(http.StatusBadRequest), logEntry[numan_log.LogKeyHTTPStatus])
	assert.Equal(t, "sql: secret table column_x constraint", logEntry["error"])
}

func TestRespondWithError_SecurityStatus_LogsWarnEvenWithoutUnderlyingErr(t *testing.T) {
	gin.SetMode(gin.TestMode)
	buf := captureLogs(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Set("trace_id", "trace-401")

	RespondWithError(c, NewUnauthorized(CodeInvalidToken, "Token invalide.", nil))

	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	var logEntry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &logEntry))
	assert.Equal(t, "warn", logEntry["level"])
	assert.Equal(t, "http_security_error_response", logEntry["message"])
	assert.Equal(t, "trace-401", logEntry[numan_log.LogKeyTraceID])
	assert.Equal(t, CodeInvalidToken, logEntry[numan_log.LogKeyErrorCode])
	assert.Equal(t, float64(http.StatusUnauthorized), logEntry[numan_log.LogKeyHTTPStatus])
	assert.Contains(t, logEntry["error"], CodeInvalidToken)
}

func TestRespondWithError_5xxAppError_LogsErrorAndUsesUnknownTraceFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	buf := captureLogs(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	rawErr := New("postgres dial tcp 10.0.0.5:5432: connection refused")
	RespondWithError(c, NewInternal(rawErr))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	var resp PublicErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, CodeInternalError, resp.Code)
	assert.Equal(t, "unknown", resp.TraceID)
	assert.NotContains(t, rec.Body.String(), "10.0.0.5")
	assert.NotContains(t, rec.Body.String(), "postgres")

	var logEntry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &logEntry))
	assert.Equal(t, "error", logEntry["level"])
	assert.Equal(t, "http_error_response", logEntry["message"])
	assert.Equal(t, "unknown", logEntry[numan_log.LogKeyTraceID])
	assert.Equal(t, CodeInternalError, logEntry[numan_log.LogKeyErrorCode])
	assert.Equal(t, float64(http.StatusInternalServerError), logEntry[numan_log.LogKeyHTTPStatus])
	assert.Contains(t, logEntry["error"], "connection refused")
}

func TestRespondWithError_RawError_MasksDetailsFromClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	buf := captureLogs(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Set("trace_id", "trace-raw")

	RespondWithError(c, New("mongo topology closed: mongodb://user:pass@host"))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	var resp PublicErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, CodeInternalError, resp.Code)
	assert.Equal(t, "trace-raw", resp.TraceID)
	assert.NotContains(t, rec.Body.String(), "mongo")
	assert.NotContains(t, rec.Body.String(), "pass@host")

	var logEntry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &logEntry))
	assert.Equal(t, "error", logEntry["level"])
	assert.Equal(t, "unhandled_internal_error", logEntry["message"])
	assert.Equal(t, "trace-raw", logEntry[numan_log.LogKeyTraceID])
	assert.Contains(t, logEntry["error"], "mongo topology closed")
}

func TestNumanLogIntegration_ExtractsAppErrorMetadata(t *testing.T) {
	buf := captureLogs(t)

	cause := New("redis timeout")
	appErr := NewAppError(http.StatusServiceUnavailable, CodeCacheError, "Cache indisponible", cause)

	ctx := context.WithValue(context.Background(), numan_log.LogKeyTraceID, "trace-log-1")
	numan_log.Error(ctx).Err(appErr).Entity("post", 42).Action(numan_log.ActionHydrate).Msg("cache lookup failed")

	var logEntry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &logEntry))
	assert.Equal(t, "error", logEntry["level"])
	assert.Equal(t, "trace-log-1", logEntry[numan_log.LogKeyTraceID])
	assert.Equal(t, CodeCacheError, logEntry[numan_log.LogKeyErrorCode])
	assert.Equal(t, float64(http.StatusServiceUnavailable), logEntry[numan_log.LogKeyHTTPStatus])
	assert.Equal(t, "redis timeout", logEntry["error"])
	assert.Equal(t, "post", logEntry[numan_log.LogKeyEntityType])
	assert.Equal(t, float64(42), logEntry[numan_log.LogKeyEntityID])
	assert.Equal(t, numan_log.ActionHydrate, logEntry[numan_log.LogKeyAction])
}
