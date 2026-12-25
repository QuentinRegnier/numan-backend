package gdpr_handlers

import (
	"bytes"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminExportRequisitionHandler(t *testing.T) {
	test.SetupTestRedis(t)

	t.Run("401 unauthorized when admin userID missing", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/requisition/export", bytes.NewBufferString(`{"user_id":42,"legal_basis_ref":"REQ-TJ-2026-1"}`))
		req.Header.Set("Content-Type", "application/json")
		setupAdminGDPRTestRouter(0).ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("200 OK on POST /admin/gdpr/requisition/export", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockHandlerUserRows(42), nil
				}
				return test.NewMockRows([]string{"id"}, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/requisition/export", bytes.NewBufferString(`{"user_id":42,"legal_basis_ref":"REQ-TJ-2026-1"}`))
		req.Header.Set("Content-Type", "application/json")
		setupAdminGDPRTestRouter(1).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	})
}
