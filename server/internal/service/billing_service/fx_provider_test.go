package billing_service_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/fx"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/billing_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepositoryFXProvider_FrankfurterCacheThroughSourceIsolationFreshnessAndOutage(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)

	t.Cleanup(func() {
		_ = variables.ApplyRemoteState(map[string]string{}, 0)
	})

	// Configure a 150 bps (1.50%) commercial margin to prove margin stays separate from RateMicros
	// and is NEVER applied to tax_accounting or swiss_turnover.
	variables.BillingFXCommercialMarginBps = 150
	variables.BillingFXCommercialMaxAge = 48 * time.Hour
	variables.BillingFXTaxMaxAge = 7 * 24 * time.Hour

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	var upstreamHits atomic.Int32
	var upstreamFail atomic.Bool
	var rateRevision atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if upstreamFail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		if q.Get("providers") == "ecb" {
			// Official ECB rate from Friday 2026-12-04 (3 days old on Monday Dec 7 -> valid for 7d tax policy!)
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-04",
				"base": "EUR",
				"quote": "GBP",
				"rate": 0.8510,
				"providers": [{"key": "ECB", "rate": 0.8510}]
			}]`))
			return
		}
		// Blended Frankfurter commercial rate (today 2026-12-07; supports rate revision test).
		rateStr := "0.8535"
		if rateRevision.Load() > 0 {
			rateStr = "0.8542"
		}
		_, _ = w.Write([]byte(`[{
			"date": "2026-12-07",
			"base": "EUR",
			"quote": "GBP",
			"rate": ` + rateStr + `,
			"providers": [
				{"key": "ECB", "rate": 0.8510},
				{"key": "BOE", "rate": 0.8560}
			]
		}]`))
	}))
	defer srv.Close()

	adapter, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{
		BaseURL: srv.URL,
		NowFn:   func() time.Time { return fixedNow },
	})
	require.NoError(t, err)

	// In-memory PostgreSQL billing.fx_rates keyed by (base, quote, date, provider) mirroring the real UNIQUE constraint.
	var mu sync.Mutex
	pgStore := make(map[string]billing_models.FXRateRecord)
	storeKey := func(base, quote, date, prov string) string {
		return base + "|" + quote + "|" + date + "|" + prov
	}

	repoFX := &billing_service.RepositoryFXProvider{
		GetLatestByProvider: func(_ context.Context, base, quote, dateStr, provider string) (*billing_models.FXRateRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			var best *billing_models.FXRateRecord
			for _, rec := range pgStore {
				if rec.BaseCurrency == base && rec.QuoteCurrency == quote && (provider == "" || rec.Provider == provider) && rec.EffectiveDate <= dateStr {
					if best == nil || rec.EffectiveDate > best.EffectiveDate {
						cp := rec
						best = &cp
					}
				}
			}
			if best == nil {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
			}
			return best, nil
		},
		Upsert: func(_ context.Context, rec billing_models.FXRateRecord) (billing_models.FXRateRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			pgStore[storeKey(rec.BaseCurrency, rec.QuoteCurrency, rec.EffectiveDate, rec.Provider)] = rec
			return rec, nil
		},
		CacheGet:   cache_service.GetCachedFXRate,
		CacheSet:   cache_service.SetCachedFXRate,
		Upstream:   adapter,
		NowFn:      func() time.Time { return fixedNow },
		StrictDate: true,
	}

	// 1. Commercial lookup -> miss L1/L3 -> fetches blended Frankfurter v2, persists to PG, caches in Redis.
	qComm1, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseCommercial)
	require.NoError(t, err)
	assert.Equal(t, int64(853500), qComm1.RateMicros)
	assert.Equal(t, billing_models.FXProviderFrankfurterBlended, qComm1.Provider)
	assert.True(t, qComm1.IsBlended)
	assert.Len(t, qComm1.Attribution, 2)
	assert.Equal(t, int64(150), qComm1.CommercialMarginBps, "commercial margin must be reported separately, not folded into RateMicros")
	assert.Equal(t, int32(1), upstreamHits.Load())

	// 2. Second commercial lookup -> L1 Redis cache HIT (zero additional upstream calls!).
	qComm2, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseCommercial)
	require.NoError(t, err)
	assert.Equal(t, int64(853500), qComm2.RateMicros)
	assert.Equal(t, int32(1), upstreamHits.Load(), "Redis L1 cache hit must avoid upstream HTTP call")

	// 3. Tax accounting lookup on SAME pair & date -> MUST NOT reuse commercial blended rate!
	//    Must query providers=ecb, get 0.8510 (3 days old, valid for 7d tax policy), and report 0 margin.
	qTax, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseTaxAccounting)
	require.NoError(t, err)
	assert.Equal(t, int64(851000), qTax.RateMicros)
	assert.Equal(t, billing_models.FXProviderFrankfurterECB, qTax.Provider)
	assert.False(t, qTax.IsBlended)
	assert.Equal(t, int64(0), qTax.CommercialMarginBps, "tax_accounting MUST NEVER include commercial margin")
	assert.Equal(t, int32(2), upstreamHits.Load())

	// 4. Swiss turnover lookup -> strictly official ECB, 0 margin (already cached in L1/L3 from step 3!).
	qSwiss, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseSwissTurnover)
	require.NoError(t, err)
	assert.Equal(t, int64(851000), qSwiss.RateMicros)
	assert.False(t, qSwiss.IsBlended)
	assert.Equal(t, int64(0), qSwiss.CommercialMarginBps)

	// 5. Frankfurter outage WITH valid persisted rate in PostgreSQL (and Redis miss on a fresh test Redis) -> succeeds via PG!
	upstreamFail.Store(true)
	test.SetupTestRedis(t) // flush L1 Redis to simulate cache miss during upstream outage
	qOutageFallback, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseTaxAccounting)
	require.NoError(t, err)
	assert.Equal(t, int64(851000), qOutageFallback.RateMicros)

	// 6. Per-use-case freshness difference:
	//    Advance time to Dec 10 (3 days after Dec 7 blended rate, 6 days after Dec 4 ECB rate):
	//    - Commercial (MaxAge=48h): Dec 7 blended rate is 72h old -> STALE -> tries upstream (down) -> FAILS CLOSED 503!
	//    - TaxAccounting (MaxAge=7d): Dec 4 ECB rate is 6 days old -> STILL FRESH -> succeeds from PG!
	dec10 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	_, errCommStale := repoFX.GetRate(ctx, "EUR", "GBP", dec10, billing_service.FXUseCaseCommercial)
	require.Error(t, errCommStale)
	appErr, ok := numan_error.AsAppError(errCommStale)
	require.True(t, ok)
	assert.Equal(t, http.StatusServiceUnavailable, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeBillingFXRateUnavailable, appErr.Code)

	qTaxStillFresh, errTaxFresh := repoFX.GetRate(ctx, "EUR", "GBP", dec10, billing_service.FXUseCaseTaxAccounting)
	require.NoError(t, errTaxFresh)
	assert.Equal(t, int64(851000), qTaxStillFresh.RateMicros)

	// 7. Rate revision: when upstream recovers with revised rate for 2026-12-07 and PG/Redis are refreshed, Upsert updates cleanly.
	upstreamFail.Store(false)
	rateRevision.Store(1)
	test.SetupTestRedis(t)
	mu.Lock()
	delete(pgStore, storeKey("EUR", "GBP", "2026-12-07", billing_models.FXProviderFrankfurterBlended))
	mu.Unlock()
	qRevised, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseCommercial)
	require.NoError(t, err)
	assert.Equal(t, int64(854200), qRevised.RateMicros)
}

func TestRepositoryFXProvider_AttributionRoundTripPersistenceAndBackwardCompat(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{
			"date": "2026-12-07",
			"base": "EUR",
			"quote": "GBP",
			"rate": 0.8520,
			"providers": [
				{"key": "ECB", "date": "2026-12-07", "rate": 0.8518, "excluded": false},
				{"key": "BOE", "date": "2026-12-06", "rate": 0.8522},
				{"key": "outlier_src", "date": "2026-12-04", "rate": 0.9100, "excluded": true, "note": "trimmed"}
			]
		}]`))
	}))
	defer srv.Close()

	adapter, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{
		BaseURL: srv.URL,
		NowFn:   func() time.Time { return fixedNow },
	})
	require.NoError(t, err)

	var persisted billing_models.FXRateRecord
	var hasPersisted bool

	repoFX := &billing_service.RepositoryFXProvider{
		GetLatestByProvider: func(_ context.Context, base, quote, dateStr, provider string) (*billing_models.FXRateRecord, error) {
			if !hasPersisted {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
			}
			cp := persisted
			return &cp, nil
		},
		Upsert: func(_ context.Context, rec billing_models.FXRateRecord) (billing_models.FXRateRecord, error) {
			persisted = rec
			hasPersisted = true
			return rec, nil
		},
		CacheGet:   cache_service.GetCachedFXRate,
		CacheSet:   cache_service.SetCachedFXRate,
		Upstream:   adapter,
		NowFn:      func() time.Time { return fixedNow },
		StrictDate: true,
	}

	// 1. Live fetch -> persisted into PG JSONB -> returned in FXQuote
	q1, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseCommercial)
	require.NoError(t, err)
	require.Len(t, q1.Attribution, 3)
	assert.Equal(t, "2026-12-06", q1.Attribution[1].Date)
	assert.Nil(t, q1.Attribution[1].Excluded)
	require.NotNil(t, q1.Attribution[2].Excluded)
	assert.True(t, *q1.Attribution[2].Excluded)
	assert.Equal(t, `"trimmed"`, string(q1.Attribution[2].Extra["note"]))

	// 2. Flush Redis and retrieve from PostgreSQL -> complete provenance MUST survive lossless!
	test.SetupTestRedis(t)
	repoFX.Upstream = nil
	q2, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseCommercial)
	require.NoError(t, err)
	require.Len(t, q2.Attribution, 3)
	assert.Equal(t, "ECB", q2.Attribution[0].Key)
	assert.Equal(t, "2026-12-07", q2.Attribution[0].Date)
	require.NotNil(t, q2.Attribution[0].Excluded)
	assert.False(t, *q2.Attribution[0].Excluded)
	assert.Equal(t, "BOE", q2.Attribution[1].Key)
	assert.Equal(t, "2026-12-06", q2.Attribution[1].Date)
	assert.Nil(t, q2.Attribution[1].Excluded)
	assert.Equal(t, "outlier_src", q2.Attribution[2].Key)
	assert.Equal(t, "2026-12-04", q2.Attribution[2].Date)
	require.NotNil(t, q2.Attribution[2].Excluded)
	assert.True(t, *q2.Attribution[2].Excluded)
	assert.Equal(t, `"trimmed"`, string(q2.Attribution[2].Extra["note"]))

	// 3. Backward compatibility: retrieve a legacy PG row containing only {"key","rate"}.
	test.SetupTestRedis(t)
	persisted.AttributionJSON = `[{"key":"ECB","rate":"0.8510"}]`
	qLegacy, err := repoFX.GetRate(ctx, "EUR", "GBP", fixedNow, billing_service.FXUseCaseCommercial)
	require.NoError(t, err)
	require.Len(t, qLegacy.Attribution, 1)
	assert.Equal(t, "ECB", qLegacy.Attribution[0].Key)
	assert.Equal(t, "0.8510", qLegacy.Attribution[0].Rate)
	assert.Empty(t, qLegacy.Attribution[0].Date)
	assert.Nil(t, qLegacy.Attribution[0].Excluded)
}
