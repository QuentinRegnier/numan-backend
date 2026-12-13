package auth_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/auth_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddCertification_PublishesVerifiedIdentityEvent(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	userID := int64(456789)
	now := domain.NowTime()

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		// Mock pour postgres.FuncLoadUser (29 colonnes)
		return test.NewMockRows(
			[]string{
				"id", "username", "email", "email_verified", "phone", "phone_verified",
				"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
				"profile_picture_id", "grade", "location", "school", "work", "badges",
				"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
				"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
			},
			[][]driver.Value{{
				userID, "alice", "alice@example.com", true, "+33123456789", true,
				"hash", "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
				nil, 0, "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				false, 0, nil, 0.40, int64(0),
			}},
		), nil
	}, nil)

	out, err := auth_service.AddCertification(ctx, userID, auth_models.AddCertificationInput{
		Prestataire:     "federation_francaise",
		CertificationID: "LIC-12345",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, out.Badges)

	// Vérifie que l'événement de certification d'identité (+0.10) a été publié dans la file
	rawEvt, errPop := redis.WorkerQueue.LPop(ctx, variables.WorkerQueueTrustScore)
	require.NoError(t, errPop)
	assert.Contains(t, rawEvt, variables.TrustTriggerVerifiedIdentity)
	assert.Contains(t, rawEvt, "456789")

	// Vérifie que le CertHash est bien stocké sur le badge
	badgeMeta, exists := out.Badges["certification_federation_francaise"]
	require.True(t, exists)
	assert.Equal(t, security.HashCertification("federation_francaise", "LIC-12345"), badgeMeta.CertHash)
}

func TestAddCertification_RejectsBlacklistedCertificationHash(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	bannedHash := security.HashCertification("federation_francaise", "LIC-HARDBANNED-99")
	require.NoError(t, cache_service.AddBannedCertificationHash(ctx, bannedHash))

	_, err := auth_service.AddCertification(ctx, 999001, auth_models.AddCertificationInput{
		Prestataire:     "federation_francaise",
		CertificationID: "LIC-HARDBANNED-99",
	})
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeForbidden, appErr.Code)
}
