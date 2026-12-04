package auth_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/auth_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertAuthBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func assertAuthAppErrorNotDoubleWrapped(t *testing.T, err error, expectedStatus int, expectedCode string) {
	t.Helper()
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok, "expected *numan_error.AppError, got %T", err)
	assert.Equal(t, expectedStatus, appErr.HTTPStatus)
	assert.Equal(t, expectedCode, appErr.Code)
	if appErr.Unwrap() != nil {
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(t, innerIsAppErr, "AppError must never double-wrap another AppError: %v", innerAppErr)
	}
}

func authTestUserCols() []string {
	return []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
	}
}

func TestAuthServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// 1. CreateUser rejects malformed inputs before uniqueness or cache/queue calls
	_, err = auth_service.CreateUser(ctx, auth_models.SignUpInput{
		Username:               "ab",
		Email:                  "alice@numan.app",
		Phone:                  "+33612345678",
		PasswordHash:           "secret1234",
		Birthdate:              "15051995",
		FirebaseInstallationID: "fb-1",
	}, "127.0.0.1")
	assertAuthBadRequest(t, err)

	_, err = auth_service.CreateUser(ctx, auth_models.SignUpInput{
		Username:               "Alice123",
		Email:                  "alice@numan.app",
		Phone:                  "+33612345678",
		PasswordHash:           "secret1234",
		Birthdate:              "01012022", // < 13 years
		FirebaseInstallationID: "fb-1",
	}, "127.0.0.1")
	assertAuthBadRequest(t, err)

	// 2. Login rejects invalid LoginInput before DB queries
	_, err = auth_service.Login(ctx, auth_models.LoginInput{
		Email:                  "bad-email",
		PasswordHash:           "hash",
		FirebaseInstallationID: "fb-1",
	}, []string{"127.0.0.1"})
	assertAuthBadRequest(t, err)

	_, err = auth_service.Login(ctx, auth_models.LoginInput{
		Email:                  "alice@numan.app",
		PasswordHash:           "  ",
		FirebaseInstallationID: "fb-1",
	}, []string{"127.0.0.1"})
	assertAuthBadRequest(t, err)

	// 3. Logout rejects invalid callerID, preserves idempotent empty firebaseInstallationID
	assertAuthBadRequest(t, auth_service.Logout(ctx, 0, "fb-1"))
	require.NoError(t, auth_service.Logout(ctx, 1, ""))

	// 4. RevokeSession rejects invalid callerID or targetSessionID
	assertAuthBadRequest(t, auth_service.RevokeSession(ctx, 0, 10))
	assertAuthBadRequest(t, auth_service.RevokeSession(ctx, 1, 0))

	// 5. GetUserSessions rejects invalid userID
	_, err = auth_service.GetUserSessions(ctx, 0)
	assertAuthBadRequest(t, err)

	// 6. AddCertification rejects invalid userID or input before federation call
	_, err = auth_service.AddCertification(ctx, 0, auth_models.AddCertificationInput{
		Prestataire:     "federation_francaise",
		CertificationID: "LIC-12345",
	})
	assertAuthBadRequest(t, err)

	_, err = auth_service.AddCertification(ctx, 1, auth_models.AddCertificationInput{
		Prestataire:     "federation_francaise",
		CertificationID: "LIC INVALID!",
	})
	assertAuthBadRequest(t, err)

	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestGetUserSessions_ErrorPropagationAndSuccess(t *testing.T) {
	ctx := context.Background()

	t.Run("L3 database error propagates without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("simulated pg error")
		}, nil)

		_, err := auth_service.GetUserSessions(ctx, 42)
		assertAuthAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("L3 returns active session views", func(t *testing.T) {
		test.SetupTestRedis(t)
		nowMs := domain.NowMillis()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"id", "device_info", "ip_history", "created_at", "expires_at"},
				[][]driver.Value{{
					int64(9001),
					[]byte(`{"model":"iPhone","os":"iOS"}`),
					"{127.0.0.1}",
					nowMs,
					nowMs,
				}},
			), nil
		}, nil)

		sessions, err := auth_service.GetUserSessions(ctx, 42)
		require.NoError(t, err)
		require.Len(t, sessions, 1)
		assert.Equal(t, int64(9001), sessions[0].ID)
	})
}

func TestRevokeSession_ErrorPropagationAndOwnership(t *testing.T) {
	ctx := context.Background()

	t.Run("L3 database error propagates without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("simulated pg error")
		}, nil)

		err := auth_service.RevokeSession(ctx, 10, 500)
		assertAuthAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("L1 cached session enforces ownership and revokes cleanly", func(t *testing.T) {
		test.SetupTestRedis(t)
		sess := auth_models.SessionsPayload{
			ID:                     501,
			UserID:                 10,
			FirebaseInstallationID: "fb-revoke-1",
		}
		require.NoError(t, cache_service.SetSessionInCache(ctx, sess))

		// Another user cannot revoke caller's session
		errForbidden := auth_service.RevokeSession(ctx, 99, 501)
		assertAuthAppErrorNotDoubleWrapped(t, errForbidden, http.StatusForbidden, numan_error.CodeForbidden)

		// Owner revokes successfully
		require.NoError(t, auth_service.RevokeSession(ctx, 10, 501))
	})
}

func TestLoginAndLogout_CascadeAndErrorPropagation(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, pkg.InitSnowflake(1))

	t.Run("Login propagates L3 database error without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("simulated pg error")
		}, nil)

		_, err := auth_service.Login(ctx, auth_models.LoginInput{
			Email:                  "alice@numan.app",
			PasswordHash:           "secret-hash",
			FirebaseInstallationID: "fb-login-1",
		}, []string{"127.0.0.1"})
		assertAuthAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("Login rejects wrong password and banned account", func(t *testing.T) {
		test.SetupTestRedis(t)
		now := domain.NowTime()

		// Wrong password -> 401
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(authTestUserCols(), [][]driver.Value{{
				int64(701), "alice", "alice@numan.app", true, "+33612345678", true,
				"expected-hash", "Alice", "Dupont", "1995-05-15T00:00:00Z", int64(1), "Bio",
				nil, int64(0), "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				false, int64(0), nil, 0.9, int64(0),
			}}), nil
		}, nil)

		_, errWrong := auth_service.Login(ctx, auth_models.LoginInput{
			Email:                  "alice@numan.app",
			PasswordHash:           "wrong-hash",
			FirebaseInstallationID: "fb-login-2",
		}, []string{"127.0.0.1"})
		assertAuthAppErrorNotDoubleWrapped(t, errWrong, http.StatusUnauthorized, numan_error.CodeUnauthorized)

		// Banned user -> 403 CodeUserBanned
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(authTestUserCols(), [][]driver.Value{{
				int64(702), "banned", "banned@numan.app", true, "+33612345679", true,
				"expected-hash", "Ban", "User", "1995-05-15T00:00:00Z", int64(1), "Bio",
				nil, int64(0), "Paris", nil, nil, "{}",
				false, true, "abuse", nil, now, now,
				false, int64(0), nil, 0.0, int64(0),
			}}), nil
		}, nil)

		_, errBan := auth_service.Login(ctx, auth_models.LoginInput{
			Email:                  "banned@numan.app",
			PasswordHash:           "expected-hash",
			FirebaseInstallationID: "fb-login-3",
		}, []string{"127.0.0.1"})
		assertAuthAppErrorNotDoubleWrapped(t, errBan, http.StatusForbidden, numan_error.CodeUserBanned)
	})

	t.Run("Login succeeds on cold L1/L2 session miss and Logout revokes cleanly", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "unit-test-jwt-secret")
		test.SetupTestRedis(t)
		now := domain.NowTime()

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_load_user") {
				return test.NewMockRows(authTestUserCols(), [][]driver.Value{{
					int64(703), "aliceok", "aliceok@numan.app", true, "+33612345680", true,
					"valid-hash", "Alice", "Ok", "1995-05-15T00:00:00Z", int64(1), "Bio",
					nil, int64(0), "Paris", nil, nil, "{}",
					false, false, nil, nil, now, now,
					false, int64(0), nil, 0.9, int64(0),
				}}), nil
			}
			// Cold miss for FuncLoadSession and any secondary L3 lookup
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		resp, err := auth_service.Login(ctx, auth_models.LoginInput{
			Email:                  "aliceok@numan.app",
			PasswordHash:           "valid-hash",
			FirebaseInstallationID: "fb-login-ok",
		}, []string{"127.0.0.1"})
		require.NoError(t, err)
		assert.NotEmpty(t, resp.JWT)
		assert.NotEmpty(t, resp.MasterToken)
		assert.Equal(t, int64(703), resp.UserID)

		// Logout finds the cached L1 session and deletes it
		require.NoError(t, auth_service.Logout(ctx, 703, "fb-login-ok"))

		// Second Logout on L1/L2/L3 miss is idempotent (nil)
		require.NoError(t, auth_service.Logout(ctx, 703, "fb-login-ok"))
	})
}
