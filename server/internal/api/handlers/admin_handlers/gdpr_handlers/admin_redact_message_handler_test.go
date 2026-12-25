package gdpr_handlers

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminRedactMessageHandler(t *testing.T) {
	test.SetupTestRedis(t)

	t.Run("POST /admin/gdpr/redact-message validates and returns 200 OK", func(t *testing.T) {
		// Invalid mode -> 400
		wBad := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodPost, "/admin/gdpr/redact-message", bytes.NewBufferString(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-1","redact_mode":"NOPE"}`))
		reqBad.Header.Set("Content-Type", "application/json")
		setupAdminGDPRTestRouter(1).ServeHTTP(wBad, reqBad)
		assert.Equal(t, http.StatusBadRequest, wBad.Code)

		// Valid REDACT_CONTENT -> 200
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM messaging.messages") {
					return test.NewMockRows([]string{"attachments"}, [][]driver.Value{{[]byte(`{}`)}}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		wOK := httptest.NewRecorder()
		reqOK := httptest.NewRequest(http.MethodPost, "/admin/gdpr/redact-message", bytes.NewBufferString(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-ART17-1","redact_mode":"REDACT_CONTENT","purge_attachments":false}`))
		reqOK.Header.Set("Content-Type", "application/json")
		setupAdminGDPRTestRouter(1).ServeHTTP(wOK, reqOK)
		require.Equal(t, http.StatusOK, wOK.Code)

		var out gdpr_models.AdminRedactMessageOutput
		require.NoError(t, json.Unmarshal(wOK.Body.Bytes(), &out))
		assert.Equal(t, gdpr_models.RedactModeContent, out.RedactMode)
		assert.Equal(t, int64(20), out.MessageID)
	})
}
