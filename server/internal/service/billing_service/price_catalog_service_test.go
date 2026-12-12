package billing_service_test

import (
	"context"
	"database/sql"
	"encoding/json"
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
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/billing_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func i64Ptr(v int64) *int64 { return &v }

func TestPriceCatalog_EndToEndManualAutoMarginRoundingCacheSnapshotsAndRenewals(t *testing.T) {
	ctx := context.Background()
	redisSrv := test.SetupTestRedis(t)

	t.Cleanup(func() {
		_ = variables.ApplyRemoteState(map[string]string{}, 0)
	})

	fixedNow := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)

	// Deterministic local Frankfurter v2 fixture server (ZERO live external calls).
	var fxCalls atomic.Int32
	var gbpRateStr atomic.Value
	gbpRateStr.Store("0.8500")
	fxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fxCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		quotes := r.URL.Query().Get("quotes")
		switch quotes {
		case "GBP":
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-07",
				"base": "EUR",
				"quote": "GBP",
				"rate": ` + gbpRateStr.Load().(string) + `,
				"providers": [{"key": "ECB", "rate": 0.8500}, {"key": "BOE", "rate": 0.8500}]
			}]`))
		case "CHF":
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-07",
				"base": "EUR",
				"quote": "CHF",
				"rate": 0.9400,
				"providers": [{"key": "ECB", "rate": 0.9400}, {"key": "SNB", "rate": 0.9400}]
			}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fxSrv.Close()

	fxAdapter, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{
		BaseURL: fxSrv.URL,
		NowFn:   func() time.Time { return fixedNow },
	})
	require.NoError(t, err)

	// In-memory authoritative PostgreSQL price & audit store.
	var (
		mu          sync.Mutex
		pricesDB    = make(map[string]billing_models.PriceRecord)
		auditsDB    []billing_models.PriceAuditEvent
		pgReadCount atomic.Int32
	)

	repoFX := &billing_service.RepositoryFXProvider{
		CacheGet:   cache_service.GetCachedFXRate,
		CacheSet:   cache_service.SetCachedFXRate,
		Upstream:   fxAdapter,
		NowFn:      func() time.Time { return fixedNow },
		StrictDate: true,
	}

	svc := billing_service.NewService(billing_service.Dependencies{
		FXProvider: repoFX,
		NowFn:      func() time.Time { return fixedNow },
		WithTx: func(ctx context.Context, fn func(tx *sql.Tx) error) error {
			return fn(nil)
		},
		AuthorizePriceCatalogAdmin: func(ctx context.Context, actorUserID int64) error {
			if actorUserID == 9001 {
				return nil
			}
			return numan_error.NewForbidden(numan_error.CodeForbidden, "Insufficient catalog privileges.", nil)
		},
		InsertPriceTx: func(ctx context.Context, _ *sql.Tx, rec billing_models.PriceRecord) (billing_models.PriceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			pricesDB[rec.ID] = rec
			return rec, nil
		},
		GetPriceByID: func(ctx context.Context, priceID string) (*billing_models.PriceRecord, error) {
			pgReadCount.Add(1)
			mu.Lock()
			defer mu.Unlock()
			rec, ok := pricesDB[priceID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing price not found.", nil)
			}
			cp := rec
			return &cp, nil
		},
		GetPriceByIDForUpdateTx: func(ctx context.Context, _ *sql.Tx, priceID string) (*billing_models.PriceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			rec, ok := pricesDB[priceID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing price not found.", nil)
			}
			cp := rec
			return &cp, nil
		},
		UpdatePriceTx: func(ctx context.Context, _ *sql.Tx, rec billing_models.PriceRecord, expectedVersion int64) (billing_models.PriceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			cur, ok := pricesDB[rec.ID]
			if !ok || cur.Version != expectedVersion {
				return billing_models.PriceRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "version conflict", nil)
			}
			rec.Version = cur.Version + 1
			rec.CreatedAtMs = cur.CreatedAtMs
			rec.CreatedByUserID = cur.CreatedByUserID
			pricesDB[rec.ID] = rec
			return rec, nil
		},
		DeactivatePriceTx: func(ctx context.Context, _ *sql.Tx, priceID string, expectedVersion int64, actorUserID int64, reason string, deactivatedAtMs int64) (billing_models.PriceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			cur, ok := pricesDB[priceID]
			if !ok || (expectedVersion > 0 && cur.Version != expectedVersion) {
				return billing_models.PriceRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "conflict", nil)
			}
			cur.Active = false
			cur.Version++
			cur.DeactivatedAtMs = deactivatedAtMs
			cur.DeactivationReason = reason
			cur.UpdatedByUserID = actorUserID
			pricesDB[priceID] = cur
			return cur, nil
		},
		ListPrices: func(ctx context.Context, activeOnly *bool, priceType string, limit, offset int) ([]billing_models.PriceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			var out []billing_models.PriceRecord
			for _, rec := range pricesDB {
				if activeOnly != nil && rec.Active != *activeOnly {
					continue
				}
				if priceType != "" && rec.PriceType != priceType {
					continue
				}
				out = append(out, rec)
			}
			return out, nil
		},
		InsertPriceAuditTx: func(ctx context.Context, _ *sql.Tx, ev billing_models.PriceAuditEvent) error {
			mu.Lock()
			defer mu.Unlock()
			ev.ID = int64(len(auditsDB) + 1)
			auditsDB = append(auditsDB, ev)
			return nil
		},
		InsertPriceCacheOutboxTx: func(ctx context.Context, _ *sql.Tx, ev billing_models.PriceCacheOutboxEvent) (billing_models.PriceCacheOutboxEvent, error) {
			ev.ID = 1
			return ev, nil
		},
		MarkPriceCacheOutboxProcessed: func(ctx context.Context, outboxID int64, processedAtMs int64) error {
			return nil
		},
		RecordPriceCacheOutboxFailure: func(ctx context.Context, outboxID int64, errMsg string) error {
			return nil
		},
	})

	// Subscribe to BillingPriceSync Pub/Sub to verify multi-replica invalidation broadcasts.
	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()
	syncCh, unsub := cache_service.SubscribeBillingPriceSync(subCtx)
	defer unsub()

	// 1. Authorization guard: non-admin fails with 403.
	_, errForb := svc.AdminCreatePrice(ctx, 42, billing_models.AdminCreatePriceRequest{
		Name:           "Unauthorized",
		PriceType:      billing_models.PriceTypeOneTime,
		AmountEURMinor: 500,
	})
	require.Error(t, errForb)
	appForb, ok := numan_error.AsAppError(errForb)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appForb.HTTPStatus)

	// 2. Create ONE-TIME manual price (EUR=999, GBP=899, CHF=nil intentionally unconfigured).
	oneTimeManual, err := svc.AdminCreatePrice(ctx, 9001, billing_models.AdminCreatePriceRequest{
		Name:           "One-time Pack",
		Description:    "Single purchase pack",
		PriceType:      billing_models.PriceTypeOneTime,
		AmountEURMinor: 999,
		AmountGBPMinor: i64Ptr(899),
		AmountCHFMinor: nil,
		AutoConvert:    false,
	})
	require.NoError(t, err)
	_, errUUID := uuid.Parse(oneTimeManual.ID)
	require.NoError(t, errUUID, "price ID must be a valid stable UUID")
	assert.Equal(t, billing_models.PriceTypeOneTime, oneTimeManual.PriceType)
	assert.Empty(t, oneTimeManual.BillingInterval)
	assert.Equal(t, 0, oneTimeManual.BillingIntervalCount)
	assert.True(t, oneTimeManual.Active)
	assert.Equal(t, int64(1), oneTimeManual.Version)

	// Confirm Pub/Sub invalidation event fired on create.
	select {
	case rawEvt := <-syncCh:
		var evt cache_service.BillingPriceSyncEvent
		require.NoError(t, json.Unmarshal(rawEvt, &evt))
		assert.Equal(t, oneTimeManual.ID, evt.PriceID)
		assert.Equal(t, billing_models.PriceAuditActionCreate, evt.Action)
	case <-time.After(2 * time.Second):
		t.Fatal("expected BillingPriceSync Pub/Sub event on price create")
	}

	// Manual EUR & GBP resolve to exact configured amounts; missing manual CHF MUST fail cleanly (422) without auto-converting!
	resEUR, err := svc.ResolvePriceForCurrency(ctx, oneTimeManual.ID, "EUR", true)
	require.NoError(t, err)
	assert.Equal(t, int64(999), resEUR.AmountMinor)
	assert.Equal(t, billing_models.PricingModeManual, resEUR.PricingMode)

	resGBP, err := svc.ResolvePriceForCurrency(ctx, oneTimeManual.ID, "GBP", true)
	require.NoError(t, err)
	assert.Equal(t, int64(899), resGBP.AmountMinor)

	_, errMissingCHF := svc.ResolvePriceForCurrency(ctx, oneTimeManual.ID, "CHF", true)
	require.Error(t, errMissingCHF)
	appMissing, ok := numan_error.AsAppError(errMissingCHF)
	require.True(t, ok)
	assert.Equal(t, http.StatusUnprocessableEntity, appMissing.HTTPStatus)

	// Verify Redis cache HIT on second read (PG read count does not increment).
	readsBefore := pgReadCount.Load()
	cachedPrice, err := svc.GetPriceByID(ctx, oneTimeManual.ID)
	require.NoError(t, err)
	assert.Equal(t, oneTimeManual.ID, cachedPrice.ID)
	assert.Equal(t, readsBefore, pgReadCount.Load(), "second GetPriceByID must be served from L1 Redis cache")

	// 3. Create SUBSCRIPTION monthly & yearly prices (manual CHF + automatic EUR->GBP/CHF with margin & rounding).
	monthlyAuto, err := svc.AdminCreatePrice(ctx, 9001, billing_models.AdminCreatePriceRequest{
		Name:                 "Pro Monthly Auto",
		PriceType:            billing_models.PriceTypeSubscription,
		BillingInterval:      billing_models.BillingIntervalMonth,
		BillingIntervalCount: 1,
		AmountEURMinor:       1000, // EUR 10.00
		AutoConvert:          true,
		RoundingPolicy:       billing_models.RoundingPolicyCeil99,
	})
	require.NoError(t, err)
	assert.Equal(t, billing_models.BillingIntervalMonth, monthlyAuto.BillingInterval)
	assert.Equal(t, 1, monthlyAuto.BillingIntervalCount)
	<-syncCh

	yearlyManual, err := svc.AdminCreatePrice(ctx, 9001, billing_models.AdminCreatePriceRequest{
		Name:                 "Pro Yearly Manual",
		PriceType:            billing_models.PriceTypeSubscription,
		BillingInterval:      billing_models.BillingIntervalYear,
		BillingIntervalCount: 1,
		AmountEURMinor:       9990,
		AmountGBPMinor:       i64Ptr(8990),
		AmountCHFMinor:       i64Ptr(9900),
		AutoConvert:          false,
	})
	require.NoError(t, err)
	assert.Equal(t, billing_models.BillingIntervalYear, yearlyManual.BillingInterval)
	<-syncCh

	resYearlyCHF, err := svc.ResolvePriceForCurrency(ctx, yearlyManual.ID, "CHF", true)
	require.NoError(t, err)
	assert.Equal(t, int64(9900), resYearlyCHF.AmountMinor)

	// 4. Automatic EUR->GBP and EUR->CHF conversion with 200 bps (2.00%) commercial margin and ceil_99 rounding.
	//    EUR 10.00 (1000) * 0.8500 * 1.02 = 867 pence unrounded -> ceil_99 = 899 pence!
	//    EUR 10.00 (1000) * 0.9400 * 1.02 = 958.8 -> half-up 959 centimes unrounded -> ceil_99 = 999 centimes!
	variables.BillingFXCommercialMarginBps = 200

	autoGBP, err := svc.ResolvePriceForCurrency(ctx, monthlyAuto.ID, "GBP", true)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), autoGBP.OriginalEURMinor, "original EUR reference must never be modified")
	assert.Equal(t, int64(850000), autoGBP.FXRateMicros, "FX rate must remain pure reference rate without margin folded in")
	assert.Equal(t, int64(200), autoGBP.CommercialMarginBps)
	assert.Equal(t, int64(867), autoGBP.UnroundedAmountMinor)
	assert.Equal(t, int64(899), autoGBP.AmountMinor)
	assert.Equal(t, billing_models.RoundingPolicyCeil99, autoGBP.RoundingPolicy)
	assert.Equal(t, billing_models.FXProviderFrankfurterBlended, autoGBP.FXProvider)
	assert.True(t, autoGBP.FXIsBlended)
	assert.Len(t, autoGBP.FXAttribution, 2)

	autoCHF, err := svc.ResolvePriceForCurrency(ctx, monthlyAuto.ID, "CHF", true)
	require.NoError(t, err)
	assert.Equal(t, int64(940000), autoCHF.FXRateMicros)
	assert.Equal(t, int64(959), autoCHF.UnroundedAmountMinor)
	assert.Equal(t, int64(999), autoCHF.AmountMinor)

	// 5. Immutable Accepted Price Snapshot & Renewal Stability across catalog edits & FX changes!
	snapshot := billing_service.BuildAcceptedPriceSnapshot(autoGBP, fixedNow.UnixMilli())
	assert.Equal(t, monthlyAuto.ID, snapshot.PriceID)
	assert.Equal(t, billing_models.PriceTypeSubscription, snapshot.PriceType)
	assert.Equal(t, int64(899), snapshot.AcceptedAmountMinor)
	assert.Equal(t, "GBP", snapshot.Currency)
	assert.Equal(t, int64(1000), snapshot.OriginalEURMinor)
	assert.Equal(t, int64(850000), snapshot.FXRateMicros)
	assert.Equal(t, "2026-12-07", snapshot.FXObservationDate)
	assert.Equal(t, billing_models.FXProviderFrankfurterBlended, snapshot.FXProvider)
	assert.Equal(t, int64(200), snapshot.CommercialMarginBps)
	assert.Equal(t, billing_models.RoundingPolicyCeil99, snapshot.RoundingPolicy)
	assert.Equal(t, billing_models.PricingModeAutoConvert, snapshot.PricingMode)
	assert.Equal(t, fixedNow.UnixMilli(), snapshot.AcceptedAtMs)

	snapBytes, err := json.Marshal(snapshot)
	require.NoError(t, err)
	priceIDCopy := monthlyAuto.ID
	existingSub := billing_models.SubscriptionRecord{
		ID:                7001,
		PriceID:           &priceIDCopy,
		PriceSnapshotJSON: string(snapBytes),
		Currency:          "GBP",
		GrossAmountMinor:  899,
		Status:            billing_models.SubStatusActive,
	}

	// Now admin updates catalog EUR price from 10.00 -> 15.00 AND live GBP FX rate changes!
	gbpRateStr.Store("0.9200")
	updatedMonthly, err := svc.AdminUpdatePrice(ctx, 9001, billing_models.AdminUpdatePriceRequest{
		PriceID:              monthlyAuto.ID,
		ExpectedVersion:      1,
		Name:                 "Pro Monthly Auto (Repriced)",
		PriceType:            billing_models.PriceTypeSubscription,
		BillingInterval:      billing_models.BillingIntervalMonth,
		BillingIntervalCount: 1,
		AmountEURMinor:       1500,
		AutoConvert:          true,
		RoundingPolicy:       billing_models.RoundingPolicyCeil99,
		Reason:               "2027 catalog repricing",
	})
	require.NoError(t, err)
	assert.Equal(t, monthlyAuto.ID, updatedMonthly.ID, "UUID must remain stable across updates")
	assert.Equal(t, int64(2), updatedMonthly.Version)

	// Confirm Pub/Sub invalidation event fired and subsequent GetPriceByID observes new EUR=1500 immediately!
	select {
	case rawEvt := <-syncCh:
		var evt cache_service.BillingPriceSyncEvent
		require.NoError(t, json.Unmarshal(rawEvt, &evt))
		assert.Equal(t, int64(2), evt.Version)
		assert.Equal(t, billing_models.PriceAuditActionUpdate, evt.Action)
	case <-time.After(2 * time.Second):
		t.Fatal("expected BillingPriceSync Pub/Sub event on price update")
	}

	freshRead, err := svc.GetPriceByID(ctx, monthlyAuto.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1500), freshRead.AmountEURMinor)

	// CRITICAL INVARIANT: Existing customer's recurring renewal MUST remain GBP 8.99 (899 pence)!
	renewCur, renewAmount, err := billing_service.ResolveSubscriptionRenewalPrice(existingSub)
	require.NoError(t, err)
	assert.Equal(t, "GBP", renewCur)
	assert.Equal(t, int64(899), renewAmount, "existing subscription renewal must NEVER recalculate from updated catalog price or live FX")

	// 6. Concurrent update conflict (stale expected_version=1 -> 409 Conflict).
	_, errConflict := svc.AdminUpdatePrice(ctx, 9001, billing_models.AdminUpdatePriceRequest{
		PriceID:              monthlyAuto.ID,
		ExpectedVersion:      1, // stale! current is 2
		Name:                 "Stale writer",
		PriceType:            billing_models.PriceTypeSubscription,
		BillingInterval:      billing_models.BillingIntervalMonth,
		BillingIntervalCount: 1,
		AmountEURMinor:       1200,
		AutoConvert:          true,
	})
	require.Error(t, errConflict)
	appConf, ok := numan_error.AsAppError(errConflict)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, appConf.HTTPStatus)

	// 7. Deactivate price -> invalidated in Redis -> rejected for new purchases (requireActive=true), still readable by admin.
	deact, err := svc.AdminDeactivatePrice(ctx, 9001, billing_models.AdminDeactivatePriceRequest{
		PriceID:         monthlyAuto.ID,
		ExpectedVersion: 2,
		Reason:          "Sunset plan",
	})
	require.NoError(t, err)
	assert.False(t, deact.Active)
	assert.Equal(t, int64(3), deact.Version)
	<-syncCh

	_, errInactive := svc.ResolvePriceForCurrency(ctx, monthlyAuto.ID, "EUR", true)
	require.Error(t, errInactive)
	appInact, ok := numan_error.AsAppError(errInactive)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, appInact.HTTPStatus)

	// Existing subscription STILL renews cleanly at GBP 8.99 even after catalog price deactivation!
	renewCur2, renewAmount2, err := billing_service.ResolveSubscriptionRenewalPrice(existingSub)
	require.NoError(t, err)
	assert.Equal(t, "GBP", renewCur2)
	assert.Equal(t, int64(899), renewAmount2)

	// 8. Redis outage: reads & updates fall back cleanly to authoritative PostgreSQL without data loss!
	redisSrv.SetFailCmd("GET", numan_error.New("redis unavailable"))
	redisSrv.SetFailCmd("SET", numan_error.New("redis unavailable"))
	redisSrv.SetFailCmd("EVAL", numan_error.New("redis unavailable"))
	redisSrv.SetFailCmd("INCR", numan_error.New("redis unavailable"))

	fromPG, err := svc.GetPriceByID(ctx, oneTimeManual.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(999), fromPG.AmountEURMinor)

	listResp, err := svc.AdminListPrices(ctx, 9001, billing_models.AdminListPricesRequest{})
	require.NoError(t, err)
	assert.Equal(t, 3, listResp.Count)

	// Verify immutable transactional audit trail recorded create(3) + update(1) + deactivate(1) = 5 events.
	mu.Lock()
	auditCount := len(auditsDB)
	mu.Unlock()
	assert.Equal(t, 5, auditCount)

	redisSrv.SetFailCmd("GET", nil)
	redisSrv.SetFailCmd("SET", nil)
	redisSrv.SetFailCmd("EVAL", nil)
	redisSrv.SetFailCmd("INCR", nil)
}

func TestPriceCatalog_ValidationAndRoundingEdgeCases(t *testing.T) {
	// Invalid payloads
	invalidCreate := []billing_models.AdminCreatePriceRequest{
		// One-time with interval forbidden
		{Name: "Bad OneTime", PriceType: billing_models.PriceTypeOneTime, BillingInterval: billing_models.BillingIntervalMonth, BillingIntervalCount: 1, AmountEURMinor: 500},
		// Subscription missing interval
		{Name: "Bad Sub", PriceType: billing_models.PriceTypeSubscription, AmountEURMinor: 500},
		// Subscription invalid interval count
		{Name: "Bad Sub Count", PriceType: billing_models.PriceTypeSubscription, BillingInterval: billing_models.BillingIntervalMonth, BillingIntervalCount: 0, AmountEURMinor: 500},
		// Negative / zero EUR amount
		{Name: "Zero EUR", PriceType: billing_models.PriceTypeOneTime, AmountEURMinor: 0},
		{Name: "Neg EUR", PriceType: billing_models.PriceTypeOneTime, AmountEURMinor: -100},
		// Negative manual GBP / CHF
		{Name: "Neg GBP", PriceType: billing_models.PriceTypeOneTime, AmountEURMinor: 500, AmountGBPMinor: i64Ptr(-1)},
		{Name: "Zero CHF", PriceType: billing_models.PriceTypeOneTime, AmountEURMinor: 500, AmountCHFMinor: i64Ptr(0)},
		// Ambiguous auto_convert=true with manual GBP/CHF supplied
		{Name: "Competing Auto+Manual", PriceType: billing_models.PriceTypeOneTime, AmountEURMinor: 500, AmountGBPMinor: i64Ptr(450), AutoConvert: true},
		// Unsupported rounding policy
		{Name: "Bad Rounding", PriceType: billing_models.PriceTypeOneTime, AmountEURMinor: 500, RoundingPolicy: "random"},
	}
	for _, req := range invalidCreate {
		assert.Error(t, req.Validate(), "expected validation failure for %s", req.Name)
	}

	// Deterministic commercial rounding policies
	rHalf, uHalf, err := billing_service.ConvertEURToCommercialMinor(1000, 856000, 0, billing_models.RoundingPolicyHalfUp)
	require.NoError(t, err)
	assert.Equal(t, int64(856), uHalf)
	assert.Equal(t, int64(856), rHalf)

	r99, _, err := billing_service.ConvertEURToCommercialMinor(1000, 856000, 0, billing_models.RoundingPolicyCeil99)
	require.NoError(t, err)
	assert.Equal(t, int64(899), r99)

	r95, _, err := billing_service.ConvertEURToCommercialMinor(1000, 856000, 0, billing_models.RoundingPolicyCeil95)
	require.NoError(t, err)
	assert.Equal(t, int64(895), r95)

	r00, _, err := billing_service.ConvertEURToCommercialMinor(1000, 856000, 0, billing_models.RoundingPolicyCeil00)
	require.NoError(t, err)
	assert.Equal(t, int64(900), r00)

	// Collision-free Redis resolved key differs on every parameter
	k1 := cache_service.BuildResolvedPriceCacheKey("11111111-1111-4111-8111-111111111111", 1, "GBP", "auto_convert", "2026-12-07", 850000, 100, "ceil_99")
	k2 := cache_service.BuildResolvedPriceCacheKey("11111111-1111-4111-8111-111111111111", 2, "GBP", "auto_convert", "2026-12-07", 850000, 100, "ceil_99")
	k3 := cache_service.BuildResolvedPriceCacheKey("11111111-1111-4111-8111-111111111111", 1, "CHF", "auto_convert", "2026-12-07", 850000, 100, "ceil_99")
	k4 := cache_service.BuildResolvedPriceCacheKey("11111111-1111-4111-8111-111111111111", 1, "GBP", "manual", "2026-12-07", 850000, 100, "ceil_99")
	k5 := cache_service.BuildResolvedPriceCacheKey("11111111-1111-4111-8111-111111111111", 1, "GBP", "auto_convert", "2026-12-08", 850000, 100, "ceil_99")
	k6 := cache_service.BuildResolvedPriceCacheKey("11111111-1111-4111-8111-111111111111", 1, "GBP", "auto_convert", "2026-12-07", 850000, 200, "ceil_99")
	keys := map[string]bool{k1: true, k2: true, k3: true, k4: true, k5: true, k6: true}
	assert.Len(t, keys, 6, "all resolved price cache keys must be strictly distinct")
}

// TestPriceCatalog_CrashRecoveryOutboxMultiReplicaConvergenceAndAuditRollback covers all
// Area 2 (crash-safe Redis cache consistency) and Area 3 (audit transactional rollback) scenarios.
func TestPriceCatalog_CrashRecoveryOutboxMultiReplicaConvergenceAndAuditRollback(t *testing.T) {
	ctx := context.Background()
	redisSrv := test.SetupTestRedis(t)
	fixedNow := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)

	// Transactional fake PostgreSQL store supporting real rollback on error!
	type pgState struct {
		prices map[string]billing_models.PriceRecord
		audits []billing_models.PriceAuditEvent
		outbox []billing_models.PriceCacheOutboxEvent
	}
	var (
		mu             sync.Mutex
		db             = pgState{prices: make(map[string]billing_models.PriceRecord)}
		failAuditNext  atomic.Bool
		simulateCrash  atomic.Bool
		failPubSubNext atomic.Bool
	)

	cloneState := func(s pgState) pgState {
		cp := pgState{
			prices: make(map[string]billing_models.PriceRecord, len(s.prices)),
			audits: append([]billing_models.PriceAuditEvent(nil), s.audits...),
			outbox: append([]billing_models.PriceCacheOutboxEvent(nil), s.outbox...),
		}
		for k, v := range s.prices {
			cp.prices[k] = v
		}
		return cp
	}

	makeReplicaService := func() *billing_service.Service {
		return billing_service.NewService(billing_service.Dependencies{
			NowFn: func() time.Time { return fixedNow },
			AuthorizePriceCatalogAdmin: func(_ context.Context, actorID int64) error {
				if actorID <= 0 {
					return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "unauthenticated", nil)
				}
				if actorID != 9001 {
					return numan_error.NewForbidden(numan_error.CodeForbidden, "forbidden", nil)
				}
				return nil
			},
			WithTx: func(txCtx context.Context, fn func(tx *sql.Tx) error) error {
				mu.Lock()
				snapshot := cloneState(db)
				mu.Unlock()
				if err := fn(nil); err != nil {
					// Real rollback to pre-transaction snapshot!
					mu.Lock()
					db = snapshot
					mu.Unlock()
					return err
				}
				return nil
			},
			InsertPriceTx: func(_ context.Context, _ *sql.Tx, rec billing_models.PriceRecord) (billing_models.PriceRecord, error) {
				mu.Lock()
				defer mu.Unlock()
				db.prices[rec.ID] = rec
				return rec, nil
			},
			GetPriceByID: func(_ context.Context, priceID string) (*billing_models.PriceRecord, error) {
				mu.Lock()
				defer mu.Unlock()
				rec, ok := db.prices[priceID]
				if !ok {
					return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
				}
				cp := rec
				return &cp, nil
			},
			GetPriceByIDForUpdateTx: func(_ context.Context, _ *sql.Tx, priceID string) (*billing_models.PriceRecord, error) {
				mu.Lock()
				defer mu.Unlock()
				rec, ok := db.prices[priceID]
				if !ok {
					return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
				}
				cp := rec
				return &cp, nil
			},
			UpdatePriceTx: func(_ context.Context, _ *sql.Tx, rec billing_models.PriceRecord, expectedVersion int64) (billing_models.PriceRecord, error) {
				mu.Lock()
				defer mu.Unlock()
				cur, ok := db.prices[rec.ID]
				if !ok || cur.Version != expectedVersion {
					return billing_models.PriceRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "conflict", nil)
				}
				rec.Version = cur.Version + 1
				rec.CreatedAtMs = cur.CreatedAtMs
				rec.CreatedByUserID = cur.CreatedByUserID
				db.prices[rec.ID] = rec
				return rec, nil
			},
			DeactivatePriceTx: func(_ context.Context, _ *sql.Tx, priceID string, expectedVersion int64, actorID int64, reason string, deactivatedAtMs int64) (billing_models.PriceRecord, error) {
				mu.Lock()
				defer mu.Unlock()
				cur, ok := db.prices[priceID]
				if !ok || (expectedVersion > 0 && cur.Version != expectedVersion) {
					return billing_models.PriceRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "conflict", nil)
				}
				cur.Active = false
				cur.Version++
				cur.DeactivatedAtMs = deactivatedAtMs
				cur.DeactivationReason = reason
				cur.UpdatedByUserID = actorID
				db.prices[priceID] = cur
				return cur, nil
			},
			InsertPriceAuditTx: func(_ context.Context, _ *sql.Tx, ev billing_models.PriceAuditEvent) error {
				if failAuditNext.Load() {
					return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "simulated audit insert failure", nil)
				}
				mu.Lock()
				defer mu.Unlock()
				ev.ID = int64(len(db.audits) + 1)
				db.audits = append(db.audits, ev)
				return nil
			},
			InsertPriceCacheOutboxTx: func(_ context.Context, _ *sql.Tx, ev billing_models.PriceCacheOutboxEvent) (billing_models.PriceCacheOutboxEvent, error) {
				mu.Lock()
				defer mu.Unlock()
				ev.ID = int64(len(db.outbox) + 1)
				db.outbox = append(db.outbox, ev)
				return ev, nil
			},
			ListPendingPriceCacheOutbox: func(_ context.Context, limit int) ([]billing_models.PriceCacheOutboxEvent, error) {
				mu.Lock()
				defer mu.Unlock()
				var out []billing_models.PriceCacheOutboxEvent
				for _, ev := range db.outbox {
					if ev.ProcessedAtMs == 0 {
						out = append(out, ev)
					}
				}
				return out, nil
			},
			MarkPriceCacheOutboxProcessed: func(_ context.Context, outboxID int64, processedAtMs int64) error {
				mu.Lock()
				defer mu.Unlock()
				for i := range db.outbox {
					if db.outbox[i].ID == outboxID {
						db.outbox[i].ProcessedAtMs = processedAtMs
						db.outbox[i].Attempts++
						db.outbox[i].LastError = ""
					}
				}
				return nil
			},
			RecordPriceCacheOutboxFailure: func(_ context.Context, outboxID int64, errMsg string) error {
				mu.Lock()
				defer mu.Unlock()
				for i := range db.outbox {
					if db.outbox[i].ID == outboxID {
						db.outbox[i].Attempts++
						db.outbox[i].LastError = errMsg
					}
				}
				return nil
			},
			PriceCacheInvalidate: func(invCtx context.Context, priceID string, priceVersion int64, action string) error {
				if simulateCrash.Load() {
					// Simulate abrupt process crash immediately after PG commit before touching Redis!
					return numan_error.New("simulated post-commit process crash before redis invalidation")
				}
				if failPubSubNext.Load() {
					// Invalidation succeeded in Redis, but Pub/Sub failed!
					_, err := repoRedis.BumpAndInvalidateBillingPrice(invCtx, priceID)
					if err != nil {
						return err
					}
					return numan_error.New("simulated pubsub publish failure")
				}
				return cache_service.InvalidateAndBroadcastPrice(invCtx, priceID, priceVersion, action)
			},
		})
	}

	replicaA := makeReplicaService()
	replicaB := makeReplicaService()

	// 1. Audit insertion failure MUST roll back the entire price mutation (zero row in billing.prices, zero outbox).
	failAuditNext.Store(true)
	_, errAuditFail := replicaA.AdminCreatePrice(ctx, 9001, billing_models.AdminCreatePriceRequest{
		Name:           "Should Rollback",
		PriceType:      billing_models.PriceTypeOneTime,
		AmountEURMinor: 500,
	})
	require.Error(t, errAuditFail)
	failAuditNext.Store(false)
	mu.Lock()
	assert.Empty(t, db.prices, "audit failure must roll back billing.prices insert")
	assert.Empty(t, db.outbox, "audit failure must roll back billing.price_cache_outbox insert")
	assert.Empty(t, db.audits)
	mu.Unlock()

	// Create baseline v1 price on Replica A and warm Redis cache via Replica B.
	v1, err := replicaA.AdminCreatePrice(ctx, 9001, billing_models.AdminCreatePriceRequest{
		Name:           "Pro Pass",
		PriceType:      billing_models.PriceTypeOneTime,
		AmountEURMinor: 1000,
		AutoConvert:    false,
	})
	require.NoError(t, err)
	gotB1, err := replicaB.GetPriceByID(ctx, v1.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), gotB1.AmountEURMinor)

	// 2. Scenario: PostgreSQL commit succeeds, then process CRASHES before Redis invalidation.
	simulateCrash.Store(true)
	v2, err := replicaA.AdminUpdatePrice(ctx, 9001, billing_models.AdminUpdatePriceRequest{
		PriceID:         v1.ID,
		ExpectedVersion: 1,
		Name:            "Pro Pass v2",
		PriceType:       billing_models.PriceTypeOneTime,
		AmountEURMinor:  1200,
	})
	// Explicit API semantics: PG committed, so caller gets 200 OK with v2 (no ambiguous error encouraging duplicate retry).
	require.NoError(t, err)
	assert.Equal(t, int64(2), v2.Version)
	simulateCrash.Store(false)

	// Before reconciler runs, stale v1 is still in Redis AND outbox row is pending.
	staleBeforeReconcile, err := replicaB.GetPriceByID(ctx, v1.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), staleBeforeReconcile.AmountEURMinor)

	// Reconciler drains durable outbox -> invalidates Redis -> Replica B immediately converges to v2 (1200)!
	drained, err := replicaA.ReconcilePendingPriceCacheOutbox(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, drained)

	convergedB2, err := replicaB.GetPriceByID(ctx, v1.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1200), convergedB2.AmountEURMinor)
	assert.Equal(t, int64(2), convergedB2.Version)

	// 3. Scenario: Redis unavailable during price update -> PG commits, API returns v3, reads fall back to authoritative PG!
	redisSrv.SetFailCmd("GET", numan_error.New("redis down"))
	redisSrv.SetFailCmd("SET", numan_error.New("redis down"))
	redisSrv.SetFailCmd("INCR", numan_error.New("redis down"))
	redisSrv.SetFailCmd("EVAL", numan_error.New("redis down"))

	v3, err := replicaA.AdminUpdatePrice(ctx, 9001, billing_models.AdminUpdatePriceRequest{
		PriceID:         v1.ID,
		ExpectedVersion: 2,
		Name:            "Pro Pass v3",
		PriceType:       billing_models.PriceTypeOneTime,
		AmountEURMinor:  1400,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), v3.Version)

	// While Redis is down, Replica B falls back directly to authoritative PG (sees v3 = 1400 immediately!).
	fallbackB3, err := replicaB.GetPriceByID(ctx, v1.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1400), fallbackB3.AmountEURMinor)

	// Reconciler while Redis is still down returns error and leaves outbox pending.
	_, errStillDown := replicaA.ReconcilePendingPriceCacheOutbox(ctx)
	require.Error(t, errStillDown)

	// Redis recovers -> Reconciler drains outbox -> clean convergence!
	redisSrv.SetFailCmd("GET", nil)
	redisSrv.SetFailCmd("SET", nil)
	redisSrv.SetFailCmd("INCR", nil)
	redisSrv.SetFailCmd("EVAL", nil)

	drainedAfterOutage, err := replicaA.ReconcilePendingPriceCacheOutbox(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, drainedAfterOutage)

	// 4. Scenario: Pub/Sub publication fails -> outbox retains entry and reconciler retries until Pub/Sub succeeds!
	failPubSubNext.Store(true)
	v4, err := replicaA.AdminUpdatePrice(ctx, 9001, billing_models.AdminUpdatePriceRequest{
		PriceID:         v1.ID,
		ExpectedVersion: 3,
		Name:            "Pro Pass v4",
		PriceType:       billing_models.PriceTypeOneTime,
		AmountEURMinor:  1600,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(4), v4.Version)
	failPubSubNext.Store(false)

	// Replica B misses the Pub/Sub message, yet STILL converges because Redis key was evicted AND reconciler replays outbox!
	gotB4, err := replicaB.GetPriceByID(ctx, v1.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1600), gotB4.AmountEURMinor)
	drainedPubSub, err := replicaA.ReconcilePendingPriceCacheOutbox(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, drainedPubSub)

	// 5. Scenario: Replica restarts with a stale in-flight cache write -> CAS version guard blocks resurrection!
	_, observedBeforeBump, _ := cache_service.GetCachedPrice(ctx, v1.ID)
	_, errBump := repoRedis.BumpAndInvalidateBillingPrice(ctx, v1.ID)
	require.NoError(t, errBump)
	// Attempting to write stale v1 with old observedBeforeBump MUST be rejected by Lua/CAS guard!
	cache_service.CachePriceIfVersionCurrent(ctx, observedBeforeBump, v1)
	_, _, hitStale := cache_service.GetCachedPrice(ctx, v1.ID)
	assert.False(t, hitStale, "stale in-flight replica write must NOT resurrect old price version after version bump")

	// 6. Scenario: Price deactivated while Replica B had a cached copy -> propagates reliably and blocks new purchases!
	_, err = replicaB.GetPriceByID(ctx, v1.ID) // warm cache on Replica B with active v4
	require.NoError(t, err)
	deact, err := replicaA.AdminDeactivatePrice(ctx, 9001, billing_models.AdminDeactivatePriceRequest{
		PriceID:         v1.ID,
		ExpectedVersion: 4,
		Reason:          "end of sale",
	})
	require.NoError(t, err)
	assert.False(t, deact.Active)

	_, errInactiveB := replicaB.ResolvePriceForCurrency(ctx, v1.ID, "EUR", true)
	require.Error(t, errInactiveB)
	appInact, ok := numan_error.AsAppError(errInactiveB)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, appInact.HTTPStatus)

	// 7. Scenario: Cache TTL is tightly bounded to MinuteTTL (60s) and upon TTL expiration,
	//    the next read misses Redis and reloads the authoritative price cleanly from PostgreSQL!
	assert.Equal(t, variables.MinuteTTL, repoRedis.BillingPrices.DefaultTTL, "BillingPrices cache TTL must be tightly bounded to MinuteTTL (60s)")
	assert.Equal(t, variables.MinuteTTL, repoRedis.BillingPriceResolved.DefaultTTL, "BillingPriceResolved cache TTL must be tightly bounded to MinuteTTL (60s)")

	// Populate cache and verify Redis recorded the exact 60s MinuteTTL on the key.
	_, err = replicaB.GetPriceByID(ctx, v1.ID)
	require.NoError(t, err)
	priceTag := "{" + v1.ID + "}"
	ttlBefore, errTTL := repoRedis.BillingPrices.TTL(ctx, priceTag)
	require.NoError(t, errTTL)
	assert.Equal(t, variables.MinuteTTL, ttlBefore, "Redis SET must store exact MinuteTTL (60s) on billing:price:{uuid}")

	// Simulate TTL expiry eviction in Redis and verify the next read cleanly reloads
	// authoritative v5 (inactive) from PostgreSQL and re-caches with exact 60s MinuteTTL.
	require.NoError(t, repoRedis.BillingPrices.DeletePrimitive(ctx, priceTag))
	_, _, hitAfterTTL := cache_service.GetCachedPrice(ctx, v1.ID)
	assert.False(t, hitAfterTTL, "cache must miss once TTL expires")
	reloaded, err := replicaB.GetPriceByID(ctx, v1.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(5), reloaded.Version)
	assert.False(t, reloaded.Active)
	ttlAfter, errTTL2 := repoRedis.BillingPrices.TTL(ctx, priceTag)
	require.NoError(t, errTTL2)
	assert.Equal(t, variables.MinuteTTL, ttlAfter, "reloaded cache entry must carry MinuteTTL (60s)")
}
