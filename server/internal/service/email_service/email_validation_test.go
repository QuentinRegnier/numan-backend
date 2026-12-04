package email_service

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertEmailBadRequest(t *testing.T, err error) {
	t.Helper()
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func assertEmailAppErrorNotDoubleWrapped(t *testing.T, err error, expectedStatus int, expectedCode string) {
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

func TestEmailService_ValidationGuardsAndSuccessEnqueue(t *testing.T) {
	srv := test.SetupTestRedis(t)
	ctx := context.Background()

	// Invalid inputs in DispatchEmail & DispatchSecurityEmail must reject with 400 and never enqueue
	invalidCases := []struct {
		name     string
		email    string
		template string
		subject  string
	}{
		{"invalid_email", "not-an-email", "welcome", "Bienvenue"},
		{"email_with_display_name", "Alice <alice@example.com>", "welcome", "Bienvenue"},
		{"email_crlf", "alice@example.com\r\nBcc:evil@example.com", "welcome", "Bienvenue"},
		{"template_empty", "alice@example.com", "   ", "Bienvenue"},
		{"template_traversal", "alice@example.com", "../secret", "Bienvenue"},
		{"template_slash", "alice@example.com", "auth/welcome", "Bienvenue"},
		{"subject_empty", "alice@example.com", "welcome", "   "},
		{"subject_crlf_injection", "alice@example.com", "welcome", "Code\r\nBcc: evil@example.com"},
		{"subject_too_long", "alice@example.com", "welcome", strings.Repeat("a", 256)},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := DispatchEmail(ctx, 10, tc.email, tc.template, tc.subject, map[string]any{"k": "v"})
			assertEmailBadRequest(t, err)

			errSec := DispatchSecurityEmail(ctx, tc.email, tc.template, tc.subject, map[string]any{"k": "v"})
			assertEmailBadRequest(t, errSec)
		})
	}

	assert.Empty(t, srv.Keys("*"), "Aucun payload email invalide ne doit atteindre Redis")

	// Valid email enqueues cleanly (with userID=0 bypassing privacy cache)
	require.NoError(t, DispatchEmail(ctx, 0, "alice@example.com", "welcome", "Bienvenue sur NUMAN", map[string]any{"name": "Alice"}))
	raw, errPop := redis.WorkerQueue.LPop(ctx, variables.EmailWorkerQueueName)
	require.NoError(t, errPop)
	assert.Contains(t, raw, `"recipient_email":"alice@example.com"`)
	assert.Contains(t, raw, `"template_name":"welcome"`)

	// Valid security email enqueues cleanly (via raw Core LPush on variables.EmailWorkerQueueName)
	require.NoError(t, DispatchSecurityEmail(ctx, "bob@example.com", "otp_2fa", "Votre code 2FA", map[string]any{"code": "123456"}))
	rawSec, errPopSec := redis.LPopOnCore(ctx, variables.EmailWorkerQueueName)
	require.NoError(t, errPopSec)
	assert.Contains(t, rawSec, `"recipient_email":"bob@example.com"`)
}

func TestEmailService_MasterEmailOptOutAndSecurityBypass(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:     501,
		UserID: 501,
		Notifications: user_settings_models.NotificationSettings{
			MasterEmailEnabled: false,
		},
	}))

	// Regular email is silently skipped when MasterEmailEnabled=false
	require.NoError(t, DispatchEmail(ctx, 501, "optout@example.com", "newsletter", "News", map[string]any{"a": "b"}))
	_, errPop := redis.WorkerQueue.LPop(ctx, variables.EmailWorkerQueueName)
	require.Error(t, errPop, "no regular email should be enqueued when MasterEmailEnabled is false")

	// Security email bypasses MasterEmailEnabled
	require.NoError(t, DispatchSecurityEmail(ctx, "optout@example.com", "otp_2fa", "Security code", map[string]any{"code": "654321"}))
	rawSec, errPopSec := redis.LPopOnCore(ctx, variables.EmailWorkerQueueName)
	require.NoError(t, errPopSec)
	assert.Contains(t, rawSec, `"recipient_email":"optout@example.com"`)
}

func TestEmailService_RedisFailureReturnsInternalAppError(t *testing.T) {
	srv := test.SetupTestRedis(t)
	ctx := context.Background()

	// Inject Redis LPUSH failure
	srv.SetFailCmd("LPUSH", numan_error.New("simulated redis lpush failure"))

	errEmail := DispatchEmail(ctx, 0, "fail@example.com", "welcome", "Welcome", map[string]any{"k": "v"})
	assertEmailAppErrorNotDoubleWrapped(t, errEmail, http.StatusInternalServerError, numan_error.CodeInternalError)

	errSec := DispatchSecurityEmail(ctx, "fail@example.com", "otp_2fa", "Code", map[string]any{"code": "111111"})
	assertEmailAppErrorNotDoubleWrapped(t, errSec, http.StatusInternalServerError, numan_error.CodeInternalError)
}
