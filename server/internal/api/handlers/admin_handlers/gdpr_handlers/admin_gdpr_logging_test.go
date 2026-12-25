package gdpr_handlers

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type adminGDPRTestSecrets struct {
	JWT           string
	HMACSig       string
	HMACSecret    string
	Password      string
	TOTP          string
	DeviceID      string
	DBInternal    string
	MinIOVaultErr string
	VaultKey      string
	VaultPepper   string
	CivilFirst    string
	CivilLast     string
	CivilEmail    string
	CivilPhone    string
}

func defaultAdminGDPRTestSecrets() adminGDPRTestSecrets {
	return adminGDPRTestSecrets{
		JWT:           "eyJhbGciOiJIUzI1NiJ9.SENTINEL_ADMIN_GDPR_JWT_TOKEN.sig",
		HMACSig:       "SENTINEL_ADMIN_GDPR_HMAC_SIG_9988776655",
		HMACSecret:    "SENTINEL_ADMIN_GDPR_X_SECRET_XYZ_123",
		Password:      "SENTINEL_ADMIN_GDPR_PASSWORD_HASH_BCRYPT",
		TOTP:          "SENTINEL_ADMIN_GDPR_TOTP_BASE32_SECRET",
		DeviceID:      "SENTINEL_ADMIN_GDPR_FIREBASE_DEVICE_ID_001",
		DBInternal:    "pq: password=SENTINEL_ADMIN_GDPR_DB_PASS host=10.0.0.99 sslmode=disable",
		MinIOVaultErr: "minio-legal-vault: AccessDenied secretKey=SENTINEL_MINIO_VAULT_SECRET bucket=numan-legal-vault",
		VaultKey:      "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		VaultPepper:   "SENTINEL_COMPLIANCE_HASH_PEPPER_NEVER_LOG",
		CivilFirst:    "Jean-Secret-PII",
		CivilLast:     "Dupont-Confidentiel",
		CivilEmail:    "jean.secret.pii@numan.test",
		CivilPhone:    "+33699887766",
	}
}

func captureAdminGDPRLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	origLog := logger.Log
	origLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logger.Log = zerolog.New(&buf)
	t.Cleanup(func() {
		logger.Log = origLog
		zerolog.SetGlobalLevel(origLevel)
	})
	return &buf
}

func seedAdminGDPRUsers(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(9901), lite_models.UserLiteRequest{
		ID:       9901,
		Username: "dpo_admin_user",
		Grade:    variables.UserGradeAdmin,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2001), lite_models.UserLiteRequest{
		ID:       2001,
		Username: "regular_non_admin_user",
		Grade:    variables.UserGradeUser,
	}))
}

func buildAdminGDPRLoggingRouter(userIDVal any, hasUser bool, withAdminGuard bool, traceID string, secrets adminGDPRTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		if hasUser {
			c.Set("userID", userIDVal)
			if id, ok := userIDVal.(int64); ok && id > 0 {
				c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), id))
			}
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Next()
	})

	group := r.Group("/admin/gdpr")
	if withAdminGuard {
		group.Use(middleware.AdminGuard())
	}
	group.POST("/erasure", AdminForceErasureHandler)
	group.POST("/requisition/export", AdminExportRequisitionHandler)
	group.POST("/replay-erasures", AdminReplayErasuresHandler)
	group.POST("/redact-message", AdminRedactMessageHandler)
	return r
}

func performAdminGDPRRequest(r *gin.Engine, path, remoteAddr string, body []byte, secrets adminGDPRTestSecrets) *httptest.ResponseRecorder {
	var bodyReader *bytes.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(http.MethodPost, path, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTP)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertAdminGDPRNoSecretLeaks(t *testing.T, logs, respBody string, secrets adminGDPRTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTP,
		secrets.DeviceID,
		secrets.VaultKey,
		secrets.VaultPepper,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{
		secrets.DBInternal,
		secrets.MinIOVaultErr,
		"pq:",
		"minio-legal-vault:",
		"strconv.ParseInt",
		"struct {}",
		"invalid character",
		"clé 'userID' introuvable",
		"SENTINEL_MINIO_VAULT_SECRET",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseAdminGDPRLogLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		entries = append(entries, entry)
	}
	return entries
}

func mockAdminGDPRUserRowsWithSecrets(userID int64, secrets adminGDPRTestSecrets) driver.Rows {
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
		userID, "bob", secrets.CivilEmail, true, secrets.CivilPhone, true,
		secrets.Password, secrets.CivilFirst, secrets.CivilLast, "1992-05-05T00:00:00Z", int64(0), "",
		nil, int64(0), "", "", "", []byte("{}"),
		false, false, nil, nil, now, now,
		false, int64(0), secrets.TOTP,
		float64(1.0), int64(0),
	}})
}

func mockAdminGDPRSessionRowsWithSecrets(userID int64, secrets adminGDPRTestSecrets) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "user_id", "master_token", "firebase_installation_id",
		"device_info", "ip_history", "created_at", "expires_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		int64(9001), userID, secrets.JWT, secrets.DeviceID,
		[]byte(`{"model":"Pixel"}`), nil, now, now.Add(24 * time.Hour),
	}})
}

func TestAdminGDPRHandlers_NominalStructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	secrets := defaultAdminGDPRTestSecrets()
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	t.Setenv("COMPLIANCE_VAULT_ENCRYPTION_KEY", secrets.VaultKey)
	t.Setenv("COMPLIANCE_HASH_PEPPER", secrets.VaultPepper)

	fakeRedis := test.SetupTestRedis(t)
	seedAdminGDPRUsers(t)
	logBuf := captureAdminGDPRLogger(t)

	t.Run("POST /admin/gdpr/erasure emits audit + access logs and leaks no secrets", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockAdminGDPRUserRowsWithSecrets(42, secrets), nil
				}
				if strings.Contains(query, "auth.func_load_sessions") {
					return mockAdminGDPRSessionRowsWithSecrets(42, secrets), nil
				}
				return test.NewMockRows([]string{"id"}, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		logBuf.Reset()
		router := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-erase-200", secrets)
		w := performAdminGDPRRequest(router, "/admin/gdpr/erasure", "10.8.0.5:44321",
			[]byte(`{"user_id":42,"legal_basis_ref":"CNIL-ART17-2026","reason":"GDPR administrative purge"}`), secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.AdminForceErasureOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(42), out.UserID)
		assert.Greater(t, out.RequestID, int64(0))

		logs := logBuf.String()
		assertAdminGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseAdminGDPRLogLines(t, logs)
		var sawAudit, sawHTTPCompleted bool
		for _, entry := range entries {
			assert.Equal(t, "trace-admgdpr-erase-200", entry[numan_log.LogKeyTraceID])
			switch entry["message"] {
			case "vault_access_audit_recorded":
				sawAudit = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, float64(9901), entry["actor_user_id"])
			case "http_request_completed":
				sawHTTPCompleted = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, float64(9901), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "/admin/gdpr/erasure", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAudit, "expected vault_access_audit_recorded log")
		assert.True(t, sawHTTPCompleted, "expected http_request_completed log")
	})

	t.Run("POST /admin/gdpr/requisition/export decrypts vault PII without ever logging decrypted PII or secrets", func(t *testing.T) {
		vc, err := compliance_service.NewVaultCrypto(secrets.VaultKey, secrets.VaultPepper, compliance_service.DefaultVaultKeyVersion)
		require.NoError(t, err)
		nowMs := domain.NowMillis()
		civilEnc, keyVer, err := vc.EncryptJSON(compliance_models.CivilIdentityVaultPayload{
			UserID:    42,
			FirstName: secrets.CivilFirst,
			LastName:  secrets.CivilLast,
			Email:     secrets.CivilEmail,
			Phone:     secrets.CivilPhone,
		})
		require.NoError(t, err)
		metaEnc, _, err := vc.EncryptJSON(compliance_models.AccountMetaVaultPayload{
			UserID:       42,
			Username:     "bob_vault",
			PasswordHash: secrets.Password,
			CreatedAt:    nowMs - 10000,
			SessionCount: 1,
			DeviceIDs:    []string{secrets.DeviceID},
		})
		require.NoError(t, err)
		emailHash := vc.HashEmailDeterministic(secrets.CivilEmail)

		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM compliance.lcen_identity_vault") {
					cols := []string{
						"user_id", "email_sha256", "civil_identity_enc", "account_meta_enc",
						"key_version", "closed_at", "account_expires_at", "civil_expires_at", "created_at",
					}
					return test.NewMockRows(cols, [][]driver.Value{{
						int64(42), emailHash, civilEnc, metaEnc,
						int64(keyVer), nowMs, nowMs + 86400000, nowMs + 86400000, nowMs,
					}}), nil
				}
				if strings.Contains(query, "FROM compliance.lcen_activity_logs") {
					return test.NewMockRows([]string{"id", "user_id", "session_id", "ip_addr", "source_port", "action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at"}, nil), nil
				}
				if strings.Contains(query, "moderation.legal_holds") {
					return test.NewMockRows([]string{"id", "target_type", "target_id", "post_id", "reason", "case_ref", "created_by", "snapshot_json", "vault_media_paths", "expires_at", "released_at", "created_at"}, nil), nil
				}
				return test.NewMockRows([]string{"id"}, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		logBuf.Reset()
		router := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-export-200", secrets)
		w := performAdminGDPRRequest(router, "/admin/gdpr/requisition/export", "10.8.0.5:44321",
			[]byte(`{"user_id":42,"legal_basis_ref":"REQ-TJ-PARIS-2026-42"}`), secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.AdminRequisitionExportOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.NotNil(t, out.CivilIdentity)
		assert.Equal(t, secrets.CivilFirst, out.CivilIdentity.FirstName)
		assert.Equal(t, secrets.CivilLast, out.CivilIdentity.LastName)
		assert.Equal(t, secrets.CivilEmail, out.CivilIdentity.Email)

		logs := logBuf.String()
		// Critical CNIL/LCEN invariant: decrypted PII and crypto material MUST NEVER appear in logs.
		for _, pii := range []string{secrets.CivilFirst, secrets.CivilLast, secrets.CivilEmail, secrets.CivilPhone} {
			assert.NotContains(t, logs, pii, "logs must never contain decrypted civil identity PII %q", pii)
		}
		assert.NotContains(t, logs, secrets.JWT)
		assert.NotContains(t, logs, secrets.HMACSig)
		assert.NotContains(t, logs, secrets.HMACSecret)
		assert.NotContains(t, logs, secrets.Password)
		assert.NotContains(t, logs, secrets.TOTP)
		assert.NotContains(t, logs, secrets.DeviceID)
		assert.NotContains(t, logs, secrets.VaultKey)
		assert.NotContains(t, logs, secrets.VaultPepper)

		entries := parseAdminGDPRLogLines(t, logs)
		var sawAudit, sawExport, sawHTTPCompleted bool
		for _, entry := range entries {
			assert.Equal(t, "trace-admgdpr-export-200", entry[numan_log.LogKeyTraceID])
			switch entry["message"] {
			case "vault_access_audit_recorded":
				sawAudit = true
			case "lcen_requisition_export_generated":
				sawExport = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, float64(9901), entry["admin_id"])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyTargetUserID])
				assert.Equal(t, true, entry["vault_record_found"])
			case "http_request_completed":
				sawHTTPCompleted = true
				assert.Equal(t, "/admin/gdpr/requisition/export", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAudit)
		assert.True(t, sawExport)
		assert.True(t, sawHTTPCompleted)
	})

	t.Run("POST /admin/gdpr/replay-erasures emits structured logs and leaks no secrets", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "func_list_completed_erasures_since") {
					return test.NewMockRows([]string{"request_id", "user_id", "email_sha256", "completed_at"}, [][]driver.Value{{
						int64(801), int64(55), strings.Repeat("b", 64), domain.NowMillis() - 1000,
					}}), nil
				}
				if strings.Contains(query, "FROM auth.users WHERE id = ANY") {
					return test.NewMockRows([]string{"id"}, nil), nil
				}
				return test.NewMockRows([]string{"id"}, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		logBuf.Reset()
		router := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-replay-200", secrets)
		w := performAdminGDPRRequest(router, "/admin/gdpr/replay-erasures", "10.8.0.5:44321",
			[]byte(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-01","dry_run":true}`), secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.AdminReplayErasuresOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, 1, out.FoundCompleted)
		assert.Equal(t, 1, out.AlreadyPurgedCount)

		logs := logBuf.String()
		assertAdminGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseAdminGDPRLogLines(t, logs)
		var sawAudit, sawReplay, sawHTTPCompleted bool
		for _, entry := range entries {
			assert.Equal(t, "trace-admgdpr-replay-200", entry[numan_log.LogKeyTraceID])
			switch entry["message"] {
			case "vault_access_audit_recorded":
				sawAudit = true
			case "gdpr_dr_erasure_replay_executed":
				sawReplay = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, float64(9901), entry["admin_id"])
			case "http_request_completed":
				sawHTTPCompleted = true
				assert.Equal(t, "/admin/gdpr/replay-erasures", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAudit)
		assert.True(t, sawReplay)
		assert.True(t, sawHTTPCompleted)
	})

	t.Run("POST /admin/gdpr/redact-message emits structured logs (REDACT_CONTENT + HARD_DELETE_MESSAGE Write-Behind) and leaks no secrets", func(t *testing.T) {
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

		for _, tc := range []struct {
			mode    string
			traceID string
		}{
			{mode: gdpr_models.RedactModeContent, traceID: "trace-admgdpr-redact-200"},
			{mode: gdpr_models.RedactModeHardDelete, traceID: "trace-admgdpr-harddel-200"},
		} {
			logBuf.Reset()
			router := buildAdminGDPRLoggingRouter(int64(9901), true, true, tc.traceID, secrets)
			body := []byte(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-ART17-1","redact_mode":"` + tc.mode + `","purge_attachments":false}`)
			w := performAdminGDPRRequest(router, "/admin/gdpr/redact-message", "10.8.0.5:44321", body, secrets)
			require.Equal(t, http.StatusOK, w.Code)

			logs := logBuf.String()
			assertAdminGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseAdminGDPRLogLines(t, logs)
			var sawAudit, sawRedacted, sawHTTPCompleted bool
			for _, entry := range entries {
				assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
				switch entry["message"] {
				case "vault_access_audit_recorded":
					sawAudit = true
				case "gdpr_message_redacted_by_dpo":
					sawRedacted = true
					assert.Equal(t, "info", entry["level"])
					assert.Equal(t, float64(9901), entry["admin_id"])
					assert.Equal(t, float64(10), entry[numan_log.LogKeyConversationID])
					assert.Equal(t, float64(20), entry[numan_log.LogKeyMessageID])
					assert.Equal(t, tc.mode, entry["redact_mode"])
				case "http_request_completed":
					sawHTTPCompleted = true
					assert.Equal(t, "/admin/gdpr/redact-message", entry[numan_log.LogKeyRoute])
					assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawAudit)
			assert.True(t, sawRedacted)
			assert.True(t, sawHTTPCompleted)
		}

		// Verify HARD_DELETE_MESSAGE enqueued Write-Behind ActionHardDelete in request_cache:q:*
		keys := fakeRedis.Keys("request_cache:q:*")
		require.NotEmpty(t, keys, "expected Write-Behind queue key in request_cache:q:*")
		var foundHardDelete bool
		for _, k := range keys {
			items, errL := fakeRedis.LRange(k, 0, -1)
			require.NoError(t, errL)
			for _, item := range items {
				if strings.Contains(item, string(redis.ActionHardDelete)) && strings.Contains(item, string(redis.EntityMessage)) {
					foundHardDelete = true
				}
			}
		}
		assert.True(t, foundHardDelete, "expected ActionHardDelete AsyncEvent for EntityMessage in Redis Write-Behind queue")
	})
}

func TestAdminGDPRHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	secrets := defaultAdminGDPRTestSecrets()
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	t.Setenv("COMPLIANCE_VAULT_ENCRYPTION_KEY", secrets.VaultKey)
	t.Setenv("COMPLIANCE_HASH_PEPPER", secrets.VaultPepper)

	test.SetupTestRedis(t)
	seedAdminGDPRUsers(t)
	logBuf := captureAdminGDPRLogger(t)

	allRoutes := []struct {
		path string
		body []byte
	}{
		{"/admin/gdpr/erasure", []byte(`{"user_id":42,"legal_basis_ref":"CNIL-2026-1"}`)},
		{"/admin/gdpr/requisition/export", []byte(`{"user_id":42,"legal_basis_ref":"REQ-TJ-2026-1"}`)},
		{"/admin/gdpr/replay-erasures", []byte(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`)},
		{"/admin/gdpr/redact-message", []byte(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-1","redact_mode":"REDACT_CONTENT"}`)},
	}

	t.Run("404 WireGuard stealth and 403 non-admin forbidden via AdminGuard emit structured logs and zero secret leaks", func(t *testing.T) {
		for _, rt := range allRoutes {
			// 1. Non-WireGuard IP -> 404 stealth
			logBuf.Reset()
			adminRouter := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-nonwg", secrets)
			wNonWG := performAdminGDPRRequest(adminRouter, rt.path, "203.0.113.55:44321", rt.body, secrets)
			require.Equal(t, http.StatusNotFound, wNonWG.Code, rt.path)

			var respNonWG numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wNonWG.Body.Bytes(), &respNonWG))
			assert.Equal(t, numan_error.CodeNotFound, respNonWG.Code)
			assert.Equal(t, "trace-admgdpr-nonwg", respNonWG.TraceID)
			assertAdminGDPRNoSecretLeaks(t, logBuf.String(), wNonWG.Body.String(), secrets)

			// 2. WireGuard IP + non-admin user (Grade 0) -> 403 FORBIDDEN_ACCESS
			logBuf.Reset()
			nonAdminRouter := buildAdminGDPRLoggingRouter(int64(2001), true, true, "trace-admgdpr-403", secrets)
			w403 := performAdminGDPRRequest(nonAdminRouter, rt.path, "10.8.0.5:44321", rt.body, secrets)
			require.Equal(t, http.StatusForbidden, w403.Code, rt.path)

			var resp403 numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w403.Body.Bytes(), &resp403))
			assert.Equal(t, numan_error.CodeForbidden, resp403.Code)
			assert.Equal(t, "trace-admgdpr-403", resp403.TraceID)
			assert.Contains(t, logBuf.String(), `"level":"warn"`)
			assert.Contains(t, logBuf.String(), `"error_code":"FORBIDDEN_ACCESS"`)
			assertAdminGDPRNoSecretLeaks(t, logBuf.String(), w403.Body.String(), secrets)
		}
	})

	t.Run("401 missing or corrupt userID and 400 non-numeric userID across all 4 routes emit warn logs and zero secret leaks", func(t *testing.T) {
		for _, rt := range allRoutes {
			// Missing userID
			logBuf.Reset()
			rMissing := buildAdminGDPRLoggingRouter(nil, false, false, "trace-admgdpr-missing-uid", secrets)
			wMissing := performAdminGDPRRequest(rMissing, rt.path, "10.8.0.5:44321", rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code, rt.path)
			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-admgdpr-missing-uid", respMissing.TraceID)
			assert.Contains(t, logBuf.String(), `"level":"warn"`)
			assert.Contains(t, logBuf.String(), `"http_security_error_response"`)
			assertAdminGDPRNoSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

			// Corrupt userID type
			logBuf.Reset()
			rCorrupt := buildAdminGDPRLoggingRouter(struct{}{}, true, false, "trace-admgdpr-corrupt-uid", secrets)
			wCorrupt := performAdminGDPRRequest(rCorrupt, rt.path, "10.8.0.5:44321", rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, rt.path)
			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-admgdpr-corrupt-uid", respCorrupt.TraceID)
			assertAdminGDPRNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

			// Non-numeric string userID -> 400 without strconv.ParseInt leak
			logBuf.Reset()
			rBadStr := buildAdminGDPRLoggingRouter("not-a-number", true, false, "trace-admgdpr-badstr-uid", secrets)
			wBadStr := performAdminGDPRRequest(rBadStr, rt.path, "10.8.0.5:44321", rt.body, secrets)
			require.Equal(t, http.StatusBadRequest, wBadStr.Code, rt.path)
			var respBadStr numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadStr.Body.Bytes(), &respBadStr))
			assert.Equal(t, numan_error.CodeInvalidPayload, respBadStr.Code)
			assert.Equal(t, "trace-admgdpr-badstr-uid", respBadStr.TraceID)
			assertAdminGDPRNoSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
		}
	})

	t.Run("400 malformed JSON and Validate() boundary errors across all 4 routes sanitize PublicErrorResponse", func(t *testing.T) {
		router := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-400", secrets)
		cases := []struct {
			path string
			body []byte
		}{
			{"/admin/gdpr/erasure", []byte(`{malformed`)},
			{"/admin/gdpr/erasure", []byte(`{"user_id":0,"legal_basis_ref":"CNIL-1"}`)},
			{"/admin/gdpr/erasure", []byte(`{"user_id":42,"legal_basis_ref":"   "}`)},
			{"/admin/gdpr/requisition/export", []byte(`{malformed`)},
			{"/admin/gdpr/requisition/export", []byte(`{"legal_basis_ref":"REQ-1"}`)},
			{"/admin/gdpr/requisition/export", []byte(`{"user_id":42,"legal_basis_ref":"REQ-1","from_ms":200,"to_ms":100}`)},
			{"/admin/gdpr/replay-erasures", []byte(`{malformed`)},
			{"/admin/gdpr/replay-erasures", []byte(`{"since_ms":-5,"legal_basis_ref":"DR-1"}`)},
			{"/admin/gdpr/redact-message", []byte(`{malformed`)},
			{"/admin/gdpr/redact-message", []byte(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-1","redact_mode":"INVALID"}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performAdminGDPRRequest(router, tc.path, "10.8.0.5:44321", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, string(tc.body))
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-admgdpr-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assertAdminGDPRNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("409 conflict on erasure and 404 not found on redact-message emit clean envelopes without leaks", func(t *testing.T) {
		router := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-biz", secrets)

		// 409 Erasure already pending
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockAdminGDPRUserRowsWithSecrets(42, secrets), nil
				}
				return test.NewMockRows([]string{"id"}, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "INSERT INTO compliance.erasure_requests") {
					return nil, errors.New("duplicate key value violates unique constraint")
				}
				return driver.RowsAffected(1), nil
			},
		)
		logBuf.Reset()
		w409 := performAdminGDPRRequest(router, "/admin/gdpr/erasure", "10.8.0.5:44321",
			[]byte(`{"user_id":42,"legal_basis_ref":"CNIL-DUP-1"}`), secrets)
		require.Equal(t, http.StatusConflict, w409.Code)
		var resp409 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w409.Body.Bytes(), &resp409))
		assert.Equal(t, numan_error.CodeErasureAlreadyPending, resp409.Code)
		assert.Equal(t, "trace-admgdpr-biz", resp409.TraceID)
		assertAdminGDPRNoSecretLeaks(t, logBuf.String(), w409.Body.String(), secrets)

		// 404 Message not found on redact-message
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM messaging.messages") {
					return nil, sql.ErrNoRows
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)
		logBuf.Reset()
		w404 := performAdminGDPRRequest(router, "/admin/gdpr/redact-message", "10.8.0.5:44321",
			[]byte(`{"conversation_id":10,"message_id":999,"legal_basis_ref":"DPO-404","redact_mode":"REDACT_CONTENT"}`), secrets)
		require.Equal(t, http.StatusNotFound, w404.Code)
		var resp404 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w404.Body.Bytes(), &resp404))
		assert.Equal(t, numan_error.CodeNotFound, resp404.Code)
		assert.Equal(t, "trace-admgdpr-biz", resp404.TraceID)
		assertAdminGDPRNoSecretLeaks(t, logBuf.String(), w404.Body.String(), secrets)
	})

	t.Run("500 fail-closed audit DB failure across all 4 routes logs error with trace_id and user_id without leaking DB DSN or secrets", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return nil, errors.New(secrets.DBInternal)
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return nil, errors.New(secrets.DBInternal)
			},
		)

		for _, rt := range allRoutes {
			logBuf.Reset()
			router := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-500-db", secrets)
			w := performAdminGDPRRequest(router, rt.path, "10.8.0.5:44321", rt.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-admgdpr-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertAdminGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseAdminGDPRLogLines(t, logs)
			var sawAuditErr, sawHTTPErr bool
			for _, entry := range entries {
				switch entry["message"] {
				case "vault_access_audit_insert_failed":
					sawAuditErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-admgdpr-500-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(9901), entry["actor_user_id"])
				case "http_error_response":
					sawHTTPErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-admgdpr-500-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(9901), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawAuditErr, "expected vault_access_audit_insert_failed error log for %s", rt.path)
			assert.True(t, sawHTTPErr, "expected http_error_response error log for %s", rt.path)
		}
	})

	t.Run("500 vault crypto and MinIO legal vault internal error never leak credentials or vault details in HTTP body", func(t *testing.T) {
		// 1. Corrupted vault ciphertext -> CodeVaultCryptoError (500)
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM compliance.lcen_identity_vault") {
					nowMs := domain.NowMillis()
					cols := []string{
						"user_id", "email_sha256", "civil_identity_enc", "account_meta_enc",
						"key_version", "closed_at", "account_expires_at", "civil_expires_at", "created_at",
					}
					return test.NewMockRows(cols, [][]driver.Value{{
						int64(42), strings.Repeat("c", 64), []byte("corrupted-ciphertext-bytes"), []byte{},
						int64(1), nowMs, nowMs + 1000, nowMs + 1000, nowMs,
					}}), nil
				}
				return test.NewMockRows([]string{"id"}, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		logBuf.Reset()
		router := buildAdminGDPRLoggingRouter(int64(9901), true, true, "trace-admgdpr-500-vault", secrets)
		wVault := performAdminGDPRRequest(router, "/admin/gdpr/requisition/export", "10.8.0.5:44321",
			[]byte(`{"user_id":42,"legal_basis_ref":"REQ-CORRUPT-1"}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wVault.Code)
		var respVault numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wVault.Body.Bytes(), &respVault))
		assert.Equal(t, numan_error.CodeVaultCryptoError, respVault.Code)
		assert.Equal(t, "trace-admgdpr-500-vault", respVault.TraceID)
		assertAdminGDPRNoSecretLeaks(t, logBuf.String(), wVault.Body.String(), secrets)

		// 2. Simulated MinIO/S3 vault failure during 2-phase attachment purge -> 500 sanitized
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM messaging.messages") {
					return test.NewMockRows([]string{"attachments"}, [][]driver.Value{{[]byte(`{"media_id":777}`)}}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "UPDATE content.media") {
					return nil, errors.New(secrets.MinIOVaultErr)
				}
				return driver.RowsAffected(1), nil
			},
		)

		logBuf.Reset()
		wMinIO := performAdminGDPRRequest(router, "/admin/gdpr/redact-message", "10.8.0.5:44321",
			[]byte(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-MINIO-ERR","redact_mode":"REDACT_CONTENT","purge_attachments":true}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wMinIO.Code)
		var respMinIO numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wMinIO.Body.Bytes(), &respMinIO))
		assert.Equal(t, numan_error.CodeDatabaseError, respMinIO.Code)
		assert.Equal(t, "trace-admgdpr-500-vault", respMinIO.TraceID)
		assertAdminGDPRNoSecretLeaks(t, logBuf.String(), wMinIO.Body.String(), secrets)

		// 3. Release mode missing vault keys -> CodeVaultCryptoError (500)
		t.Setenv("GIN_MODE", "release")
		t.Setenv("COMPLIANCE_VAULT_ENCRYPTION_KEY", "")
		t.Setenv("COMPLIANCE_HASH_PEPPER", "")

		logBuf.Reset()
		wRel := performAdminGDPRRequest(router, "/admin/gdpr/requisition/export", "10.8.0.5:44321",
			[]byte(`{"user_id":42,"legal_basis_ref":"REQ-REL-ERR"}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wRel.Code)
		var respRel numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wRel.Body.Bytes(), &respRel))
		assert.Equal(t, numan_error.CodeVaultCryptoError, respRel.Code)
		assert.Equal(t, "trace-admgdpr-500-vault", respRel.TraceID)
		assertAdminGDPRNoSecretLeaks(t, logBuf.String(), wRel.Body.String(), secrets)
	})
}
