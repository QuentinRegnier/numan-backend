package gdpr_service_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecuteAccountErasureSaga_Billing10YearCarveOut_OrderAndEntitlementInvalidation(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	_ = test.SetupTestMinioPools(t)

	// Seed an active premium entitlement in L1 Redis so we verify invalidation upon account erasure.
	verBefore, errPub := cache_service.PublishEntitlementUpdate(ctx, billing_models.EntitlementView{
		UserID:       42,
		Tier:         billing_models.TierPremium,
		Status:       billing_models.SubStatusActive,
		ValidUntilMs: domain.NowMillis() + 86_400_000,
		UpdatedAtMs:  domain.NowMillis(),
	})
	require.NoError(t, errPub)
	require.Greater(t, verBefore, int64(0))

	var (
		callOrder              []string
		billingAnonymizeCalled bool
		billingDeleteAttempted bool
	)

	test.SetupMockDB(t,
		func(query string, args []driver.NamedValue) (driver.Rows, error) {
			lower := strings.ToLower(query)
			if strings.Contains(lower, "delete from billing.") {
				billingDeleteAttempted = true
			}
			switch {
			case strings.Contains(query, "billing.func_anonymize_user_billing_records"):
				billingAnonymizeCalled = true
				callOrder = append(callOrder, "billing_anonymize")
				require.Len(t, args, 2)
				assert.Equal(t, int64(42), args[0].Value)
				return test.NewMockRows(
					[]string{"invoices_anonymized", "credit_notes_anonymized", "consents_decoupled"},
					[][]driver.Value{{int64(3), int64(1), int64(2)}},
				), nil
			case strings.Contains(query, "SELECT id FROM content.posts"):
				callOrder = append(callOrder, "l3_purge_posts")
				return test.NewMockRows([]string{"id"}, nil), nil
			}
			return test.NewMockRows(nil, nil), nil
		},
		func(query string, args []driver.NamedValue) (driver.Result, error) {
			lower := strings.ToLower(query)
			if strings.Contains(lower, "delete from billing.") {
				billingDeleteAttempted = true
			}
			if strings.Contains(lower, "delete from auth.users") {
				callOrder = append(callOrder, "l3_delete_auth_users")
			}
			return driver.RowsAffected(1), nil
		},
	)

	req := compliance_models.ErasureRequestRecord{
		ID:           99100,
		UserID:       42,
		EmailSHA256:  strings.Repeat("b", 64),
		RequestType:  compliance_models.ErasureTypeUserSelf,
		State:        compliance_models.ErasureStatePurgingL3,
		GraceUntilMs: domain.NowMillis() - 1000,
		RequestedBy:  42,
	}

	finalReq, err := gdpr_service.ExecuteAccountErasureSaga(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, compliance_models.ErasureStateCompleted, finalReq.State)

	// 1. Billing anonymization MUST run and MUST NEVER delete statutory financial tables
	assert.True(t, billingAnonymizeCalled, "billing.func_anonymize_user_billing_records must be called before L3 user purge")
	assert.False(t, billingDeleteAttempted, "statutory billing.* tables must NEVER be deleted during GDPR erasure")

	// 2. Billing anonymization MUST execute strictly BEFORE L3 auth.users purge
	require.GreaterOrEqual(t, len(callOrder), 2)
	assert.Equal(t, "billing_anonymize", callOrder[0], "billing carve-out must run before L3 purge begins")

	// 3. L1 Redis entitlement cache must be invalidated (version monotonically incremented, cached payload removed)
	raw, verAfter, found, errL1 := repoRedis.GetBillingEntitlementRaw(ctx, 42)
	require.NoError(t, errL1)
	assert.False(t, found, "L1 cached entitlement must be evicted after GDPR account erasure")
	assert.Empty(t, raw)
	assert.Greater(t, verAfter, verBefore, "L1 entitlement version must increment to prevent stale cache resurrection")
}

func TestExecuteAccountErasureSaga_BillingAnonymizeErrorHaltsBeforeAuthUsersPurge(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	_ = test.SetupTestMinioPools(t)

	l3PurgeCalled := false
	test.SetupMockDB(t,
		func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "billing.func_anonymize_user_billing_records") {
				return nil, errors.New("simulated postgres outage during billing anonymization")
			}
			if strings.Contains(query, "SELECT id FROM content.posts") {
				l3PurgeCalled = true
			}
			return test.NewMockRows(nil, nil), nil
		},
		func(query string, args []driver.NamedValue) (driver.Result, error) {
			if strings.Contains(strings.ToLower(query), "delete from auth.users") {
				l3PurgeCalled = true
			}
			return driver.RowsAffected(1), nil
		},
	)

	req := compliance_models.ErasureRequestRecord{
		ID:           99101,
		UserID:       77,
		EmailSHA256:  strings.Repeat("c", 64),
		State:        compliance_models.ErasureStatePurgingL3,
		GraceUntilMs: domain.NowMillis() - 1000,
	}

	pausedReq, err := gdpr_service.ExecuteAccountErasureSaga(ctx, req)
	require.Error(t, err)
	assert.Equal(t, compliance_models.ErasureStatePurgingL3, pausedReq.State)
	assert.False(t, l3PurgeCalled, "auth.users L3 purge MUST NOT run if billing anonymization fails")
}
