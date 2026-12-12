package variables_service_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/variables_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/variables_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/variables_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingSubscriptionGracePeriod_DynamicUpdatePropagationAndEntitlements(t *testing.T) {
	ctx := context.Background()
	gin.SetMode(gin.TestMode)

	srv := test.SetupTestRedis(t)
	cache_service.BindVariablesCacheHooks()

	origMongo := repoMongo.BillingEntitlements
	repoMongo.BillingEntitlements = nil
	t.Cleanup(func() {
		repoMongo.BillingEntitlements = origMongo
		_ = variables.ApplyRemoteState(map[string]string{}, 0)
		_ = billing_models.SetSubscriptionGracePeriod(0)
	})

	adminUser := auth_models.UserPayload{ID: 9001, Username: "billing_admin", Grade: variables.UserGradeAdmin}
	require.NoError(t, cache_service.AddUserToSpeedCache(ctx, adminUser, user_settings_models.UserSettingsPayload{}))

	// Subscribe to Redis Pub/Sub DynamicVariablesSync BEFORE the admin update to verify real propagation.
	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()
	msgChan, unsub := cache_service.SubscribeDynamicVariablesSync(subCtx)
	defer unsub()

	// Seed authoritative PostgreSQL subscription ending at T0.
	baseNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	periodEnd := baseNow
	periodEndMs := periodEnd.UnixMilli()

	// 1. Default missing variable in Redis -> safe default 0s.
	require.NoError(t, variables_service.SyncVariablesFromRedis(ctx))
	assert.Equal(t, time.Duration(0), billing_models.SubscriptionGracePeriod())

	// Seed PG for user 501 with active subscription ending at periodEnd.
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows(
			[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
			[][]driver.Value{
				{int64(501), billing_models.TierPremium, billing_models.SubStatusActive, periodEndMs, periodEndMs - 1000},
			},
		), nil
	}, nil)

	// At exact expiration boundary (now == periodEnd) with grace = 0s -> DENIED (TierFree).
	restoreClock := cache_service.SetBillingClockForTest(func() time.Time { return periodEnd })
	defer restoreClock()
	view0, err := cache_service.GetUserEntitlement(ctx, 501)
	require.NoError(t, err)
	assert.Equal(t, billing_models.TierFree, view0.Tier)
	assert.Equal(t, billing_models.SubStatusExpired, view0.Status)

	// 2. Admin updates BILLING_SUBSCRIPTION_GRACE_PERIOD via HTTP route PATCH /admin/variables/update to "30m" (no restart!).
	r := gin.New()
	r.PATCH("/admin/variables/update", func(c *gin.Context) {
		c.Set("userID", "9001")
		c.Next()
	}, variables_handlers.UpdateVariablesHandler)

	body := bytes.NewBufferString(`{"BILLING_SUBSCRIPTION_GRACE_PERIOD":"30m"}`)
	req := httptest.NewRequest(http.MethodPatch, "/admin/variables/update", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "unexpected body: %s", w.Body.String())

	// Verify Redis Pub/Sub broadcast fired with the bumped version.
	select {
	case rawEvt := <-msgChan:
		var evt cache_service.VariablesSyncEvent
		require.NoError(t, json.Unmarshal(rawEvt, &evt))
		assert.GreaterOrEqual(t, evt.Version, int64(1))
	case <-time.After(2 * time.Second):
		t.Fatal("expected Redis DynamicVariablesSync Pub/Sub notification on BILLING_SUBSCRIPTION_GRACE_PERIOD update")
	}

	// Verify entitlement policy received the updated 30m value hot without restart.
	assert.Equal(t, 30*time.Minute, billing_models.SubscriptionGracePeriod())

	// At periodEnd + 29m59s -> ALLOWED (TierPremium).
	cache_service.SetBillingClockForTest(func() time.Time { return periodEnd.Add(30*time.Minute - time.Second) })
	viewWithinGrace, err := cache_service.GetUserEntitlement(ctx, 501)
	require.NoError(t, err)
	assert.Equal(t, billing_models.TierPremium, viewWithinGrace.Tier)
	assert.Equal(t, billing_models.SubStatusActive, viewWithinGrace.Status)

	// At exact expiration boundary periodEnd + 30m -> DENIED (TierFree).
	cache_service.SetBillingClockForTest(func() time.Time { return periodEnd.Add(30 * time.Minute) })
	viewAtBoundary, err := cache_service.GetUserEntitlement(ctx, 501)
	require.NoError(t, err)
	assert.Equal(t, billing_models.TierFree, viewAtBoundary.Tier)
	assert.Equal(t, billing_models.SubStatusExpired, viewAtBoundary.Status)

	// 3. Simulate a peer replica syncing from Redis without restart (reset memory to 0, then SyncVariablesFromRedis).
	_ = variables.ApplyRemoteState(map[string]string{}, 0)
	assert.Equal(t, time.Duration(0), billing_models.SubscriptionGracePeriod())
	require.NoError(t, variables_service.SyncVariablesFromRedis(ctx))
	assert.Equal(t, 30*time.Minute, billing_models.SubscriptionGracePeriod())

	// 4. Invalid values submitted via admin HTTP route MUST return 400 and leave active grace unchanged.
	for _, invalidPayload := range []string{
		`{"BILLING_SUBSCRIPTION_GRACE_PERIOD":""}`,
		`{"BILLING_SUBSCRIPTION_GRACE_PERIOD":"-10m"}`,
		`{"BILLING_SUBSCRIPTION_GRACE_PERIOD":"invalid"}`,
		`{"BILLING_SUBSCRIPTION_GRACE_PERIOD":"999999999999h"}`,
		`{"BILLING_SUBSCRIPTION_GRACE_PERIOD":null}`,
	} {
		reqBad := httptest.NewRequest(http.MethodPatch, "/admin/variables/update", bytes.NewBufferString(invalidPayload))
		reqBad.Header.Set("Content-Type", "application/json")
		wBad := httptest.NewRecorder()
		r.ServeHTTP(wBad, reqBad)
		assert.Equal(t, http.StatusBadRequest, wBad.Code, "payload=%s body=%s", invalidPayload, wBad.Body.String())
		assert.Equal(t, 30*time.Minute, billing_models.SubscriptionGracePeriod())
	}

	// 5. Revoked and suspended subscriptions MUST remain denied even with a generous grace period (168h).
	_, err = variables_service.UpdateVariables(ctx, 9001, variables_models.UpdateVariablesInput{
		"BILLING_SUBSCRIPTION_GRACE_PERIOD": json.RawMessage(`"168h"`),
	})
	require.NoError(t, err)
	assert.Equal(t, 168*time.Hour, billing_models.SubscriptionGracePeriod())

	revoked := billing_models.EvaluateEntitlementAt(billing_models.EntitlementView{
		UserID:       502,
		Tier:         billing_models.TierPremium,
		Status:       billing_models.SubStatusRevokedChargeback,
		ValidUntilMs: periodEndMs + int64(24*time.Hour/time.Millisecond),
	}, billing_models.SubscriptionGracePeriod(), periodEndMs)
	assert.Equal(t, billing_models.TierFree, revoked.Tier)
	assert.Equal(t, billing_models.SubStatusRevokedChargeback, revoked.Status)

	suspended := billing_models.EvaluateEntitlementAt(billing_models.EntitlementView{
		UserID:       503,
		Tier:         billing_models.TierPlus,
		Status:       billing_models.SubStatusSuspended,
		ValidUntilMs: periodEndMs + int64(24*time.Hour/time.Millisecond),
	}, billing_models.SubscriptionGracePeriod(), periodEndMs)
	assert.Equal(t, billing_models.TierFree, suspended.Tier)
	assert.Equal(t, billing_models.SubStatusSuspended, suspended.Status)

	// 6. Extreme valid duration + timestamp overflow safety (no int64 wrap-around).
	overflowSafe := billing_models.EvaluateEntitlementAt(billing_models.EntitlementView{
		UserID:       504,
		Tier:         billing_models.TierPremium,
		Status:       billing_models.SubStatusActive,
		ValidUntilMs: math.MaxInt64 - 100,
	}, 8760*time.Hour, math.MaxInt64-1)
	assert.Equal(t, billing_models.TierPremium, overflowSafe.Tier)

	// 7. Redis temporarily unavailable: admin update fails closed (500 CodeCacheError),
	//    while entitlement reads safely fall back to authoritative L3 PostgreSQL.
	srv.SetFailCmd("EVAL", numan_error.New("redis down"))
	_, errWriteDown := variables_service.UpdateVariables(ctx, 9001, variables_models.UpdateVariablesInput{
		"BILLING_SUBSCRIPTION_GRACE_PERIOD": json.RawMessage(`"1h"`),
	})
	assertSingleWrappedAppError(t, errWriteDown, http.StatusInternalServerError, numan_error.CodeCacheError)
	assert.Equal(t, 168*time.Hour, billing_models.SubscriptionGracePeriod())

	srv.SetFailCmd("GET", numan_error.New("redis read down"))
	cache_service.SetBillingClockForTest(func() time.Time { return periodEnd.Add(24 * time.Hour) })
	viewFallbackPG, errFB := cache_service.GetUserEntitlement(ctx, 501)
	require.NoError(t, errFB)
	assert.Equal(t, billing_models.TierPremium, viewFallbackPG.Tier)

	srv.SetFailCmd("GET", nil)
	srv.SetFailCmd("EVAL", nil)
}
