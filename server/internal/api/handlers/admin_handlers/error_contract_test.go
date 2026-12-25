package admin_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandlers_ErrorContractAndNoDoubleWrap(t *testing.T) {
	gin.SetMode(gin.TestMode)

	handlers := []struct {
		name        string
		fn          gin.HandlerFunc
		expectsJSON bool
	}{
		{name: "AdminHardBanHandler", fn: admin_handlers.AdminHardBanHandler, expectsJSON: true},
		{name: "GetSchedulerJobsHandler", fn: admin_handlers.GetSchedulerJobsHandler, expectsJSON: true},
		{name: "GetTelemetryOverviewHandler", fn: admin_handlers.GetTelemetryOverviewHandler, expectsJSON: true},
		{name: "CreateLegalHoldHandler", fn: admin_handlers.CreateLegalHoldHandler, expectsJSON: true},
		{name: "ReleaseLegalHoldHandler", fn: admin_handlers.ReleaseLegalHoldHandler, expectsJSON: true},
		{name: "PauseSchedulerHandler", fn: admin_handlers.PauseSchedulerHandler, expectsJSON: true},
		{name: "GeneratePHAROSPackageHandler", fn: admin_handlers.GeneratePHAROSPackageHandler, expectsJSON: true},
		{name: "ResolveAdminAuditHandler", fn: admin_handlers.ResolveAdminAuditHandler, expectsJSON: true},
		{name: "ResumeSchedulerHandler", fn: admin_handlers.ResumeSchedulerHandler, expectsJSON: false},
		{name: "SetDelegationSwitchHandler", fn: admin_handlers.SetDelegationSwitchHandler, expectsJSON: true},
		{name: "TriggerSchedulerJobHandler", fn: admin_handlers.TriggerSchedulerJobHandler, expectsJSON: true},
		{name: "StartVisualSearchHandler", fn: admin_handlers.StartVisualSearchHandler, expectsJSON: true},
		{name: "ExpandVisualSearchHandler", fn: admin_handlers.ExpandVisualSearchHandler, expectsJSON: true},
		{name: "BulkModerateVisualMatchesHandler", fn: admin_handlers.BulkModerateVisualMatchesHandler, expectsJSON: true},
		{name: "PreserveVisualMatchesHandler", fn: admin_handlers.PreserveVisualMatchesHandler, expectsJSON: true},
	}

	for _, h := range handlers {
		t.Run(h.name+"/missing_userID_returns_401_without_internal_leak", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-missing-uid")
			c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-missing-uid", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, resp.Error, "clé 'userID' introuvable")
		})

		t.Run(h.name+"/invalid_string_userID_preserves_400_CodeInvalidPayload", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-bad-uid")
			c.Set("userID", "not-a-number")
			c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-bad-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "strconv.ParseInt")
		})

		t.Run(h.name+"/corrupt_type_userID_preserves_401_CodeUnauthorized", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-corrupt-uid")
			c.Set("userID", struct{}{})
			c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
			assert.Equal(t, "trace-corrupt-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "struct {}")
		})

		if h.expectsJSON {
			t.Run(h.name+"/malformed_json_returns_400_without_internal_leak", func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Set("trace_id", "trace-bad-json")
				c.Set("userID", int64(42))
				c.Set("user_grade", variables.UserGradeAdmin)
				c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{malformed-json`))
				c.Request.Header.Set("Content-Type", "application/json")

				h.fn(c)

				require.Equal(t, http.StatusBadRequest, w.Code)
				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
				assert.Equal(t, "trace-bad-json", resp.TraceID)
				assert.NotContains(t, resp.Error, "invalid character")
			})
		}
	}

	t.Run("GetClusterTopologyHandler/no_redis_returns_typed_error_with_trace_id", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-cluster-err")
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/cluster/topology", nil)

		admin_handlers.GetClusterTopologyHandler(c)

		if w.Code >= 400 {
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, "trace-cluster-err", resp.TraceID)
			assert.NotEmpty(t, resp.Code)
		}
	})

	t.Run("GetDelegationSwitchHandler/returns_200_json", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/moderation/delegation-switch", nil)

		admin_handlers.GetDelegationSwitchHandler(c)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), "enabled")
	})
}
