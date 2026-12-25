package gdpr_handlers

import (
	"bytes"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminReplayErasuresHandler(t *testing.T) {
	test.SetupTestRedis(t)

	t.Run("401 unauthorized when admin userID missing", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/replay-erasures", bytes.NewBufferString(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupAdminGDPRTestRouter(0).ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("200 OK on POST /admin/gdpr/replay-erasures", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return test.NewMockRows([]string{"id"}, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/replay-erasures", bytes.NewBufferString(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupAdminGDPRTestRouter(1).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	})
}
