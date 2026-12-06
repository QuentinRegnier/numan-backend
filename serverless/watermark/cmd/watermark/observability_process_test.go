package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/config"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/observability"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/storage"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/workerclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleProcess_TraceIDPropagationAndNoSecretLeak(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	verifier, err := auth.NewEd25519Verifier(
		map[string]string{"wm-v1": base64.StdEncoding.EncodeToString(pub)},
		config.DefaultCapabilityAudience,
		300,
		15,
	)
	require.NoError(t, err)

	var logBuf bytes.Buffer
	logger := observability.NewLogger(&logBuf, "info", "fr-par")
	metrics := observability.NewMetrics("fr-par")
	workerStub := &stubWorkerAPI{canonicalID: 123456789}
	coord, err := workerclient.NewCoordinator(workerStub, 100, 0.2, time.Minute, 100, 16, metrics, logger)
	require.NoError(t, err)
	defer coord.Close()

	svc := &Service{
		cfg:         &config.Config{DatacenterID: "fr-par", AVIFQuality: 70, AVIFSpeed: 6},
		verifier:    verifier,
		storage:     &memStorage{objs: map[string]*storage.SourceObject{}},
		coordinator: coord,
		metrics:     metrics,
		logger:      logger,
		nowFn:       time.Now,
	}
	mux := svc.Handler()

	t.Run("propagates X-Trace-ID on rejected capability without leaking cap", func(t *testing.T) {
		logBuf.Reset()
		req := httptest.NewRequest(http.MethodGet, "/process?cap=super-secret-invalid-cap", nil)
		req.Header.Set("X-Trace-ID", "trace-inbound-42")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, "trace-inbound-42", rec.Header().Get("X-Trace-ID"))
		assert.NotContains(t, logBuf.String(), "super-secret-invalid-cap")

		var entry map[string]any
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry))
		assert.Equal(t, "warn", entry["level"])
		assert.Equal(t, "watermark_capability_rejected", entry["message"])
		assert.Equal(t, "trace-inbound-42", entry[observability.KeyTraceID])
		assert.Equal(t, float64(http.StatusUnauthorized), entry[observability.KeyHTTPStatus])
		assert.NotNil(t, entry[observability.KeyLatencyMs])
		assert.NotEmpty(t, entry[observability.KeyErrorCode])
	})

	t.Run("generates fallback trace_id and hides object_key and user IDs on storage 404", func(t *testing.T) {
		logBuf.Reset()
		now := time.Now().UTC()
		claims := auth.CapabilityClaims{
			Version:     auth.CapabilityVersionV1,
			Audience:    config.DefaultCapabilityAudience,
			Method:      http.MethodGet,
			MediaID:     777,
			ObjectKey:   "users/88888/private-secret-photo.avif",
			ObjectETag:  "etag-1",
			AuthorID:    88888,
			RecipientID: 99999,
			ContextType: auth.ContextTypePost,
			ContextID:   500,
			IssuedAt:    now.Unix(),
			ExpiresAt:   now.Unix() + 300,
			KeyID:       "wm-v1",
			JTI:         "jti-obs-test",
		}
		rawClaims, _ := json.Marshal(claims)
		p := base64.RawURLEncoding.EncodeToString(rawClaims)
		capToken := p + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(p)))

		req := httptest.NewRequest(http.MethodGet, "/process?cap="+capToken, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		genTraceID := rec.Header().Get("X-Trace-ID")
		assert.NotEmpty(t, genTraceID)

		rawLog := logBuf.String()
		assert.NotContains(t, rawLog, capToken)
		assert.NotContains(t, rawLog, "private-secret-photo.avif")
		assert.NotContains(t, rawLog, "88888")
		assert.NotContains(t, rawLog, "99999")

		var entry map[string]any
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry))
		assert.Equal(t, "warn", entry["level"])
		assert.Equal(t, "source_media_fetch_failed", entry["message"])
		assert.Equal(t, genTraceID, entry[observability.KeyTraceID])
		assert.Equal(t, "media_not_found", entry[observability.KeyErrorCode])
		assert.Equal(t, float64(http.StatusNotFound), entry[observability.KeyHTTPStatus])
		assert.NotNil(t, entry[observability.KeyLatencyMs])
	})
}
