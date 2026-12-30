package auth_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/golang-jwt/jwt/v5"
	cuckoolib "github.com/seiflotfy/cuckoofilter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSignUpHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-signup-handler")
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "test-hmac-secret-key-for-signup")

	t.Run("200 OK creates new user and session", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.SignUpInput{
			Username:               "FreshUser2026",
			Email:                  "fresh.user2026@numan.app",
			Phone:                  "+33611223344",
			PasswordHash:           "SuperSecretPass123",
			FirstName:              "Fresh",
			LastName:               "User",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: "fb-signup-clean-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out auth_models.SignUpResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.UserID, int64(0))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)

		// Verify generated JWT is RFC 7519 compatible with golang-jwt/jwt/v5 parser
		parsed, errParse := jwt.Parse(out.JWT, func(tok *jwt.Token) (any, error) {
			assert.Equal(t, jwt.SigningMethodHS256.Alg(), tok.Method.Alg())
			return []byte("test-jwt-secret-key-for-signup-handler"), nil
		})
		require.NoError(t, errParse)
		require.True(t, parsed.Valid)
		claims, ok := parsed.Claims.(jwt.MapClaims)
		require.True(t, ok)
		assert.Equal(t, "fb-signup-clean-1", claims["dev"])
	})

	t.Run("200 OK short-circuits uniqueness via GlobalCuckoo without querying unique SQL", func(t *testing.T) {
		prev := cuckoo.GlobalCuckoo
		cuckoo.GlobalCuckoo = cuckoolib.NewFilter(1024)
		t.Cleanup(func() { cuckoo.GlobalCuckoo = prev })

		uniqueQueries := 0
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			q := strings.ToLower(query)
			if strings.Contains(q, "unique") {
				uniqueQueries++
			}
			return test.NewMockRows([]string{"identity_banned", "device_banned"}, [][]driver.Value{{false, false}}), nil
		}, nil)

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.SignUpInput{
			Username:               "CuckooFast2026",
			Email:                  "cuckoo.fast@numan.app",
			Phone:                  "+33611998877",
			PasswordHash:           "SuperSecretPass123",
			FirstName:              "Fast",
			LastName:               "Cuckoo",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: "fb-signup-cuckoo-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, 0, uniqueQueries, "GlobalCuckoo must short-circuit uniqueness checks")
		found, active := cuckoo.LookupGlobal("username", "CuckooFast2026")
		assert.True(t, active)
		assert.True(t, found)
	})

	t.Run("409 Conflict when username already exists", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			q := strings.ToLower(query)
			if strings.Contains(q, "unique") {
				return test.NewMockRows([]string{"exists"}, [][]driver.Value{{true}}), nil
			}
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, nil)

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.SignUpInput{
			Username:               "TakenUser2026",
			Email:                  "taken.user2026@numan.app",
			Phone:                  "+33611223355",
			PasswordHash:           "SuperSecretPass123",
			FirstName:              "Taken",
			LastName:               "User",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: "fb-signup-conflict-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusConflict, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeConflict, errResp.Code)
	})

	t.Run("403 Forbidden on hard-banned email", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			q := strings.ToLower(query)
			if strings.Contains(q, "banned") {
				return test.NewMockRows([]string{"exists"}, [][]driver.Value{{true}}), nil
			}
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, nil)

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.SignUpInput{
			Username:               "BannedUser2026",
			Email:                  "banned.user2026@numan.app",
			Phone:                  "+33611223366",
			PasswordHash:           "SuperSecretPass123",
			FirstName:              "Banned",
			LastName:               "User",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: "fb-signup-banned-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeUserBanned, errResp.Code)
	})

	t.Run("400 Bad Request on invalid JSON or underage", func(t *testing.T) {
		r := setupAuthTestRouter(nil, "")
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewBufferString(`{"username":"ab"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeInvalidPayload, errResp.Code)
	})
}
