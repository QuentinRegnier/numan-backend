package telemetry_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncTelemetryHandler(t *testing.T) {
	t.Run("202_accepts_valid_telemetry_payload", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))

		vec := make([]float64, 224)
		vec[0] = 0.5
		payload := map[string]any{
			"schema_version": 1,
			"vector": map[string]any{
				"dims":   224,
				"values": vec,
			},
			"meta": map[string]any{
				"confidence_score":  0.75,
				"client_updated_at": domain.NowMillis(),
			},
		}
		body, err := json.Marshal(payload)
		require.NoError(t, err)

		r := setupTelemetryRouter(42)
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.True(t, w.Code == http.StatusOK || w.Code == http.StatusAccepted, "got %d: %s", w.Code, w.Body.String())
		var out telemetry_models.SyncTelemetryOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTelemetryRouter(0)
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusUnauthorized, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
	})

	t.Run("400_malformed_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTelemetryRouter(42)
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewBufferString(`{bad`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})
}
