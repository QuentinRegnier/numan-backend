package variables_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/variables_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateVariablesHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedAdminUserL1(t, 4001, variables.UserGradeAdmin)
	seedAdminUserL1(t, 4002, variables.UserGradeUser)

	origFeedPageSize := variables.FeedPageSize
	t.Cleanup(func() {
		variables.FeedPageSize = origFeedPageSize
	})

	t.Run("200 OK updates valid dynamic variable", func(t *testing.T) {
		r := setupVariablesTestRouter(int64(4001))
		body := bytes.NewBufferString(`{"FeedPageSize": 60}`)
		req := httptest.NewRequest(http.MethodPatch, "/admin/variables/update", body)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out variables_models.UpdateVariablesOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.GreaterOrEqual(t, out.Version, int64(1))
		assert.Contains(t, out.UpdatedVariables, "FeedPageSize")
	})

	t.Run("400 Bad Request on empty body", func(t *testing.T) {
		r := setupVariablesTestRouter(int64(4001))
		req := httptest.NewRequest(http.MethodPatch, "/admin/variables/update", bytes.NewBufferString(""))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeInvalidPayload, errResp.Code)
	})

	t.Run("400 Bad Request on unknown variable", func(t *testing.T) {
		r := setupVariablesTestRouter(int64(4001))
		req := httptest.NewRequest(http.MethodPatch, "/admin/variables/update", bytes.NewBufferString(`{"UnknownDynamicVar": 123}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeInvalidPayload, errResp.Code)
	})

	t.Run("401 when caller missing and 403 when non-admin", func(t *testing.T) {
		rNoAuth := setupVariablesTestRouter(nil)
		w1 := httptest.NewRecorder()
		rNoAuth.ServeHTTP(w1, httptest.NewRequest(http.MethodPatch, "/admin/variables/update", bytes.NewBufferString(`{"FeedPageSize": 50}`)))
		assert.Equal(t, http.StatusUnauthorized, w1.Code)

		rUser := setupVariablesTestRouter(int64(4002))
		w2 := httptest.NewRecorder()
		rUser.ServeHTTP(w2, httptest.NewRequest(http.MethodPatch, "/admin/variables/update", bytes.NewBufferString(`{"FeedPageSize": 50}`)))
		assert.Equal(t, http.StatusForbidden, w2.Code)
	})
}
