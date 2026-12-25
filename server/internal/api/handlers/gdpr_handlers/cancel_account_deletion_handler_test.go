package gdpr_handlers

import (
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCancelAccountDeletionHandler(t *testing.T) {
	test.SetupTestRedis(t)

	t.Run("401 unauthorized when userID missing", func(t *testing.T) {
		w := httptest.NewRecorder()
		setupGDPRTestRouter(0).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/users/me/cancel-deletion", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("200 OK on POST /users/me/cancel-deletion with empty body", func(t *testing.T) {
		cols := []string{
			"id", "user_id", "email_sha256", "request_type", "state", "grace_until_ms", "requested_by",
			"reason", "progress_json", "report_json", "last_error", "created_at", "updated_at", "completed_at",
		}
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "SET state = 'CANCELED'") {
					return test.NewMockRows(cols, [][]driver.Value{{
						int64(77), int64(42), strings.Repeat("a", 64), int64(0), "CANCELED", domain.NowMillis() + 100000, int64(42),
						"", []byte(`{}`), []byte(`{}`), "", domain.NowMillis(), domain.NowMillis(), int64(0),
					}}), nil
				}
				return mockHandlerUserRows(42), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		w := httptest.NewRecorder()
		setupGDPRTestRouter(42).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/users/me/cancel-deletion", nil))
		require.Equal(t, http.StatusOK, w.Code)
	})
}
