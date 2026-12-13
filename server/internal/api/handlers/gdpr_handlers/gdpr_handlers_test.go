package gdpr_handlers

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupGDPRTestRouter(userID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if userID > 0 {
			c.Set("userID", userID)
		}
		c.Next()
	})
	r.DELETE("/users/me", RequestAccountDeletionHandler)
	r.POST("/users/me/delete-request", RequestAccountDeletionHandler)
	r.POST("/users/me/cancel-deletion", CancelAccountDeletionHandler)
	r.GET("/users/me/deletion-status", GetDeletionStatusHandler)
	r.POST("/admin/gdpr/erasure", AdminForceErasureHandler)
	r.POST("/admin/gdpr/requisition/export", AdminExportRequisitionHandler)
	r.POST("/admin/gdpr/replay-erasures", AdminReplayErasuresHandler)
	r.POST("/admin/gdpr/redact-message", AdminRedactMessageHandler)
	return r
}

func mockHandlerUserRows(userID int64) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret",
		"trust_score", "last_infraction_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		userID, "bob", "bob@numan.test", true, "+33600000001", true,
		"pw-hash-ok", "Bob", "Martin", "1992-05-05T00:00:00Z", int64(0), "",
		nil, int64(0), "", "", "", []byte("{}"),
		false, false, nil, nil, now, now,
		false, int64(0), nil,
		float64(1.0), int64(0),
	}})
}

func TestGDPRHandlers_AuthAndValidationAndHappyPaths(t *testing.T) {
	test.SetupTestRedis(t)

	t.Run("DELETE /users/me returns 401 when unauthenticated", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/users/me", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(0).ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("DELETE /users/me returns 400 when acknowledge_dm_retention is false", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/users/me", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":false}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("DELETE /users/me returns 200 OK when authenticated and valid", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockHandlerUserRows(42), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/users/me", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.DeleteAccountRequestOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.RequestID, int64(0))
	})

	t.Run("401 unauthorized when userID missing on GET /users/me/deletion-status", func(t *testing.T) {
		w := httptest.NewRecorder()
		setupGDPRTestRouter(0).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/users/me/deletion-status", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400 bad request on POST /users/me/delete-request without acknowledge_dm_retention", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/users/me/delete-request", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":false}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("200 OK on POST /users/me/delete-request", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockHandlerUserRows(42), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/users/me/delete-request", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.DeleteAccountRequestOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.RequestID, int64(0))
	})

	t.Run("200 OK on GET /users/me/deletion-status with no request", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		w := httptest.NewRecorder()
		setupGDPRTestRouter(42).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/users/me/deletion-status", nil))
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.DeletionStatusOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.False(t, out.HasRequest)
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

	t.Run("200 OK on POST /admin/gdpr/erasure, /requisition/export, and /replay-erasures", func(t *testing.T) {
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

		// 1. Force erasure
		w1 := httptest.NewRecorder()
		req1 := httptest.NewRequest(http.MethodPost, "/admin/gdpr/erasure", bytes.NewBufferString(`{"user_id":42,"legal_basis_ref":"CNIL-2026-1"}`))
		req1.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(1).ServeHTTP(w1, req1)
		require.Equal(t, http.StatusOK, w1.Code)

		// 2. Requisition export
		w2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPost, "/admin/gdpr/requisition/export", bytes.NewBufferString(`{"user_id":42,"legal_basis_ref":"REQ-TJ-2026-1"}`))
		req2.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(1).ServeHTTP(w2, req2)
		require.Equal(t, http.StatusOK, w2.Code)

		// 3. Replay erasures
		w3 := httptest.NewRecorder()
		req3 := httptest.NewRequest(http.MethodPost, "/admin/gdpr/replay-erasures", bytes.NewBufferString(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
		req3.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(1).ServeHTTP(w3, req3)
		require.Equal(t, http.StatusOK, w3.Code)
	})

	t.Run("POST /admin/gdpr/redact-message validates and returns 200 OK", func(t *testing.T) {
		// Invalid mode -> 400
		wBad := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodPost, "/admin/gdpr/redact-message", bytes.NewBufferString(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-1","redact_mode":"NOPE"}`))
		reqBad.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(1).ServeHTTP(wBad, reqBad)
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
		setupGDPRTestRouter(1).ServeHTTP(wOK, reqOK)
		require.Equal(t, http.StatusOK, wOK.Code)

		var out gdpr_models.AdminRedactMessageOutput
		require.NoError(t, json.Unmarshal(wOK.Body.Bytes(), &out))
		assert.Equal(t, gdpr_models.RedactModeContent, out.RedactMode)
		assert.Equal(t, int64(20), out.MessageID)
	})
}
