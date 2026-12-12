package middleware

import (
	"context"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionGracePeriod_ConfigParsing(t *testing.T) {
	// Empty value MUST fail closed.
	_, errEmpty := billing_models.ParseSubscriptionGracePeriod("")
	require.Error(t, errEmpty)

	dZero, err := billing_models.ParseSubscriptionGracePeriod("0s")
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), dZero)

	d15m, err := billing_models.ParseSubscriptionGracePeriod("15m")
	require.NoError(t, err)
	assert.Equal(t, 15*time.Minute, d15m)

	d72h, err := billing_models.ParseSubscriptionGracePeriod("72h")
	require.NoError(t, err)
	assert.Equal(t, 72*time.Hour, d72h)

	dExtreme, err := billing_models.ParseSubscriptionGracePeriod("8760h")
	require.NoError(t, err)
	assert.Equal(t, 8760*time.Hour, dExtreme)

	// Invalid syntax, negative durations, and overflow MUST fail fast.
	_, errInvalid := billing_models.ParseSubscriptionGracePeriod("not-a-duration")
	require.Error(t, errInvalid)

	_, errNeg := billing_models.ParseSubscriptionGracePeriod("-5m")
	require.Error(t, errNeg)

	_, errOverflow := billing_models.ParseSubscriptionGracePeriod("999999999999h")
	require.Error(t, errOverflow)
}

func TestRequireEntitlementMiddleware_AuthOrderBoundariesRevocationAndRedisOutage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("unauthenticated_returns_401_before_resolver_and_handler", func(t *testing.T) {
		var resolverCalls, handlerCalls atomic.Int32
		r := gin.New()
		r.GET("/paid", RequireEntitlementWithResolver(billing_models.TierPlus, func(ctx context.Context, userID int64) (billing_models.EntitlementView, error) {
			resolverCalls.Add(1)
			return billing_models.EntitlementView{UserID: userID, Tier: billing_models.TierPremium, Status: billing_models.SubStatusActive}, nil
		}), func(c *gin.Context) {
			handlerCalls.Add(1)
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/paid", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Equal(t, int32(0), resolverCalls.Load(), "resolver must not run when unauthenticated")
		assert.Equal(t, int32(0), handlerCalls.Load(), "business handler must not run when unauthenticated")
	})

	t.Run("authenticated_free_or_lower_tier_returns_403_and_blocks_handler", func(t *testing.T) {
		var handlerCalls atomic.Int32
		r := gin.New()
		r.GET("/premium-only", func(c *gin.Context) {
			c.Set("userID", int64(42))
			c.Next()
		}, RequireEntitlementWithResolver(billing_models.TierPremium, func(_ context.Context, userID int64) (billing_models.EntitlementView, error) {
			return billing_models.EntitlementView{UserID: userID, Tier: billing_models.TierPlus, Status: billing_models.SubStatusActive}, nil
		}), func(c *gin.Context) {
			handlerCalls.Add(1)
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/premium-only", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeBillingEntitlementRequired)
		assert.Equal(t, int32(0), handlerCalls.Load(), "business handler must NEVER run when unentitled")
	})

	t.Run("grace_period_exact_boundaries_revocation_and_redis_outage_pipeline", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		origMongo := repoMongo.BillingEntitlements
		repoMongo.BillingEntitlements = nil
		t.Cleanup(func() { repoMongo.BillingEntitlements = origMongo })

		periodEnd := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		periodEndMs := periodEnd.UnixMilli()

		var currentNow atomic.Int64
		restoreClock := cache_service.SetBillingClockForTest(func() time.Time {
			return time.UnixMilli(currentNow.Load()).UTC()
		})
		t.Cleanup(restoreClock)
		t.Cleanup(func() { _ = billing_models.SetSubscriptionGracePeriod(0) })

		var pgStatus atomic.Value
		pgStatus.Store(billing_models.SubStatusActive)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			st := pgStatus.Load().(string)
			tier := billing_models.TierPlus
			validUntil := periodEndMs
			if st == billing_models.SubStatusRevokedChargeback {
				tier = billing_models.TierFree
				validUntil = 0
			}
			return test.NewMockRows(
				[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
				[][]driver.Value{{int64(777), tier, st, validUntil, periodEndMs - 1000}},
			), nil
		}, nil)

		var handlerCalls atomic.Int32
		r := gin.New()
		r.GET("/plus", func(c *gin.Context) {
			c.Set("userID", int64(777))
			c.Next()
		}, RequireEntitlementMiddleware(billing_models.TierPlus), func(c *gin.Context) {
			handlerCalls.Add(1)
			c.Status(http.StatusOK)
		})

		hit := func() int {
			req := httptest.NewRequest(http.MethodGet, "/plus", nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			return w.Code
		}

		// 1. SUBSCRIPTION_GRACE_PERIOD = 0s: periodEnd - 1ms allowed (200), periodEnd exact denied (403).
		require.NoError(t, billing_models.SetSubscriptionGracePeriod(0))
		currentNow.Store(periodEndMs - 1)
		assert.Equal(t, http.StatusOK, hit())
		assert.Equal(t, int32(1), handlerCalls.Load())

		// Even with warm L1 Redis cache, exact boundary now == periodEnd denies immediately!
		currentNow.Store(periodEndMs)
		assert.Equal(t, http.StatusForbidden, hit())
		assert.Equal(t, int32(1), handlerCalls.Load())

		// 2. SUBSCRIPTION_GRACE_PERIOD = 15m: deadline = periodEnd + 15m.
		grace := 15 * time.Minute
		require.NoError(t, billing_models.SetSubscriptionGracePeriod(grace))
		deadlineMs := periodEndMs + grace.Milliseconds()

		currentNow.Store(deadlineMs - 1)
		assert.Equal(t, http.StatusOK, hit(), "deadline - 1ms must be allowed during configured grace")

		currentNow.Store(deadlineMs)
		assert.Equal(t, http.StatusForbidden, hit(), "exact deadline must be denied")

		currentNow.Store(deadlineMs + 1)
		assert.Equal(t, http.StatusForbidden, hit(), "deadline + 1ms must be denied")

		// 3. Revocation (chargeback) invalidates stale cache and denies IMMEDIATELY even before periodEnd.
		currentNow.Store(periodEndMs - 60_000)
		pgStatus.Store(billing_models.SubStatusRevokedChargeback)
		_, errInv := cache_service.InvalidateUserEntitlement(context.Background(), 777)
		require.NoError(t, errInv)
		assert.Equal(t, http.StatusForbidden, hit(), "revoked_chargeback must never be extended by grace period")

		// 4. Redis outage falls back to authoritative PostgreSQL L3 (denies revoked, allows active).
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()
		assert.Equal(t, http.StatusForbidden, hit(), "Redis outage must deny revoked user via L3 PG")

		pgStatus.Store(billing_models.SubStatusActive)
		assert.Equal(t, http.StatusOK, hit(), "Redis outage must fall back to L3 PG for active user")
	})

	t.Run("cache_and_postgres_unreachable_fails_closed_503", func(t *testing.T) {
		var handlerCalls atomic.Int32
		r := gin.New()
		r.GET("/paid", func(c *gin.Context) {
			c.Set("userID", int64(42))
			c.Next()
		}, RequireEntitlementWithResolver(billing_models.TierPlus, func(_ context.Context, _ int64) (billing_models.EntitlementView, error) {
			return billing_models.EntitlementView{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "postgres down", nil)
		}), func(c *gin.Context) {
			handlerCalls.Add(1)
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/paid", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Equal(t, int32(0), handlerCalls.Load(), "handler must NEVER run when entitlement backend is unreachable")
	})
}
