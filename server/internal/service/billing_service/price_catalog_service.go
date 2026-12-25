package billing_service

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"math"
	"math/big"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/google/uuid"
)

const (
	priceBpsDenominator int64 = 10_000
)

// ConvertEURToCommercialMinor converts an authoritative EUR minor-unit price into target currency
// minor units using exact arbitrary-precision rational arithmetic (math/big.Rat — ZERO float32/float64).
//
// Separation of concerns:
//   - eurMinor: original canonical EUR amount (NEVER modified).
//   - rateMicros: Frankfurter v2 blended reference rate (target units per 1 EUR, scaled by 1_000_000).
//   - marginBps: optional configurable commercial margin in basis points (e.g. 150 = 1.50%), kept strictly
//     separate from rateMicros and NEVER applied to tax/accounting conversions.
//   - roundingPolicy: explicit deterministic commercial rounding ("half_up", "ceil_99", "ceil_95", "ceil_00").
//
// Returns (roundedMinor, unroundedMinor, err).
func ConvertEURToCommercialMinor(
	eurMinor int64,
	rateMicros int64,
	marginBps int64,
	roundingPolicy string,
) (int64, int64, error) {
	if eurMinor <= 0 || eurMinor > billing_models.MaxPriceAmountMinor {
		return 0, 0, numan_error.NewAppError(
			http.StatusUnprocessableEntity,
			numan_error.CodeInvalidPayload,
			"Original EUR minor amount must be strictly positive and within bounds.",
			nil,
		)
	}
	if rateMicros <= 0 {
		return 0, 0, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Valid positive FX rate is required for automatic commercial conversion.",
			nil,
		)
	}
	if marginBps < 0 || marginBps > variables.MaxBillingFXCommercialMarginBps {
		return 0, 0, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Commercial FX margin basis points out of safe bounds.",
			nil,
		)
	}
	rp := strings.ToLower(strings.TrimSpace(roundingPolicy))
	if rp == "" {
		rp = billing_models.RoundingPolicyHalfUp
	}
	if !billing_models.IsValidRoundingPolicy(rp) {
		return 0, 0, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Unsupported commercial rounding policy.",
			nil,
		)
	}

	// Exact rational formula:
	//   exactMinor = eurMinor * (rateMicros / 1_000_000) * ((10_000 + marginBps) / 10_000)
	num := new(big.Int).Mul(big.NewInt(eurMinor), big.NewInt(rateMicros))
	num.Mul(num, big.NewInt(priceBpsDenominator+marginBps))
	den := new(big.Int).Mul(big.NewInt(FXRateMicrosScale), big.NewInt(priceBpsDenominator))

	unroundedMinor, err := rationalIntDivHalfUp(num, den)
	if err != nil {
		return 0, 0, err
	}
	if unroundedMinor <= 0 {
		return 0, 0, numan_error.NewAppError(
			http.StatusUnprocessableEntity,
			numan_error.CodeInvalidPayload,
			"Converted commercial price underflowed to zero minor units.",
			nil,
		)
	}

	roundedMinor, err := ApplyCommercialRounding(unroundedMinor, rp)
	if err != nil {
		return 0, 0, err
	}
	return roundedMinor, unroundedMinor, nil
}

// ApplyCommercialRounding applies an explicit, deterministic integer rounding policy to minor units.
//   - "half_up": returns amountMinor unchanged (exact half-up minor unit).
//   - "ceil_99": rounds upward to the nearest ending in .99 (e.g. 856 -> 899, 899 -> 899, 900 -> 999).
//   - "ceil_95": rounds upward to the nearest ending in .95 (e.g. 856 -> 895, 896 -> 995).
//   - "ceil_00": rounds upward to the nearest whole major unit .00 (e.g. 856 -> 900, 900 -> 900).
func ApplyCommercialRounding(amountMinor int64, policy string) (int64, error) {
	if amountMinor <= 0 {
		return 0, numan_error.NewAppError(
			http.StatusUnprocessableEntity,
			numan_error.CodeInvalidPayload,
			"Amount must be strictly positive for commercial rounding.",
			nil,
		)
	}
	rp := strings.ToLower(strings.TrimSpace(policy))
	if rp == "" || rp == billing_models.RoundingPolicyHalfUp {
		return amountMinor, nil
	}

	switch rp {
	case billing_models.RoundingPolicyCeil99:
		return roundUpToMinorEnding(amountMinor, 99)
	case billing_models.RoundingPolicyCeil95:
		return roundUpToMinorEnding(amountMinor, 95)
	case billing_models.RoundingPolicyCeil00:
		rem := amountMinor % 100
		if rem == 0 {
			return amountMinor, nil
		}
		delta := 100 - rem
		if amountMinor > math.MaxInt64-delta {
			return 0, numan_error.NewAppError(http.StatusUnprocessableEntity, numan_error.CodeInvalidPayload, "Rounded amount overflows int64.", nil)
		}
		return amountMinor + delta, nil
	default:
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Unsupported commercial rounding policy.", nil)
	}
}

func roundUpToMinorEnding(amountMinor int64, ending int64) (int64, error) {
	major := amountMinor / 100
	rem := amountMinor % 100
	if rem > ending {
		major++
	}
	if major > (math.MaxInt64-ending)/100 {
		return 0, numan_error.NewAppError(http.StatusUnprocessableEntity, numan_error.CodeInvalidPayload, "Rounded commercial amount overflows int64.", nil)
	}
	res := major*100 + ending
	if res <= 0 {
		res = ending
	}
	return res, nil
}

func rationalIntDivHalfUp(num, den *big.Int) (int64, error) {
	if den == nil || den.Sign() <= 0 || num == nil || num.Sign() < 0 {
		return 0, numan_error.NewAppError(http.StatusUnprocessableEntity, numan_error.CodeInvalidPayload, "Invalid rational inputs.", nil)
	}
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	twoRem := new(big.Int).Lsh(rem, 1)
	if twoRem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, numan_error.NewAppError(http.StatusUnprocessableEntity, numan_error.CodeInvalidPayload, "Converted amount overflows int64.", nil)
	}
	return q.Int64(), nil
}

// BuildAcceptedPriceSnapshot constructs the immutable financial commitment snapshot persisted
// when a customer accepts a checkout or subscription price.
func BuildAcceptedPriceSnapshot(resolved billing_models.ResolvedPrice, acceptedAtMs int64) billing_models.AcceptedPriceSnapshot {
	attrs := make([]billing_models.FXProviderAttribution, len(resolved.FXAttribution))
	copy(attrs, resolved.FXAttribution)
	return billing_models.AcceptedPriceSnapshot{
		PriceID:              resolved.PriceID,
		PriceVersion:         resolved.PriceVersion,
		PriceType:            resolved.PriceType,
		BillingInterval:      resolved.BillingInterval,
		BillingIntervalCount: resolved.BillingIntervalCount,
		AcceptedAmountMinor:  resolved.AmountMinor,
		UnroundedAmountMinor: resolved.UnroundedAmountMinor,
		Currency:             resolved.Currency,
		OriginalEURMinor:     resolved.OriginalEURMinor,
		FXRateMicros:         resolved.FXRateMicros,
		FXObservationDate:    resolved.FXObservationDate,
		FXProvider:           resolved.FXProvider,
		FXSource:             resolved.FXSource,
		FXIsBlended:          resolved.FXIsBlended,
		FXAttribution:        attrs,
		CommercialMarginBps:  resolved.CommercialMarginBps,
		RoundingPolicy:       resolved.RoundingPolicy,
		PricingMode:          resolved.PricingMode,
		AcceptedAtMs:         acceptedAtMs,
	}
}

// ResolveSubscriptionRenewalPrice returns the immutable accepted currency and gross amount
// for an existing customer's recurring renewal. It strictly reads from the subscription's
// persisted AcceptedPriceSnapshot (or accepted SubscriptionRecord amounts) and NEVER recalculates
// from the mutable billing.prices catalog or live EUR FX rates.
func ResolveSubscriptionRenewalPrice(sub billing_models.SubscriptionRecord) (currency string, grossAmountMinor int64, err error) {
	rawSnap := strings.TrimSpace(sub.PriceSnapshotJSON)
	if rawSnap != "" && rawSnap != "{}" {
		var snap billing_models.AcceptedPriceSnapshot
		if errUn := json.Unmarshal([]byte(rawSnap), &snap); errUn == nil && snap.AcceptedAmountMinor > 0 && billing_models.IsSupportedCurrency(snap.Currency) {
			return strings.ToUpper(strings.TrimSpace(snap.Currency)), snap.AcceptedAmountMinor, nil
		}
	}
	cur := strings.ToUpper(strings.TrimSpace(sub.Currency))
	if !billing_models.IsSupportedCurrency(cur) || sub.GrossAmountMinor <= 0 {
		return "", 0, numan_error.NewAppError(
			http.StatusUnprocessableEntity,
			numan_error.CodeInvalidPayload,
			"Subscription lacks a valid accepted renewal price.",
			nil,
		)
	}
	return cur, sub.GrossAmountMinor, nil
}

// ============================================================================
// PRICE CATALOG READ & RESOLUTION (POSTGRESQL AUTHORITATIVE + REDIS CACHE)
// ============================================================================

// GetPriceByID retrieves a PriceRecord by stable UUID via L1 Redis cache -> L3 PostgreSQL fallback.
// Degrades safely to authoritative PostgreSQL whenever Redis is unavailable.
func (s *Service) GetPriceByID(ctx context.Context, priceID string) (billing_models.PriceRecord, error) {
	id := strings.TrimSpace(priceID)
	if !billing_models.IsValidPriceUUID(id) {
		return billing_models.PriceRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID is required.", nil)
	}

	var observedVer int64
	if s.deps.PriceCacheGet != nil {
		if cached, ver, hit := s.deps.PriceCacheGet(ctx, id); hit && cached != nil {
			return *cached, nil
		} else {
			observedVer = ver
		}
	}

	rec, err := s.deps.GetPriceByID(ctx, id)
	if err != nil {
		return billing_models.PriceRecord{}, err
	}
	if rec == nil {
		return billing_models.PriceRecord{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing price not found.", nil)
	}

	if s.deps.PriceCacheSetCAS != nil {
		s.deps.PriceCacheSetCAS(ctx, observedVer, *rec)
	}
	return *rec, nil
}

// ResolvePriceForCurrency calculates or retrieves the authoritative commercial price for a given
// price UUID and requested currency (EUR, GBP, CHF).
// When requireActive is true, inactive prices are rejected so they cannot be used for new checkouts.
func (s *Service) ResolvePriceForCurrency(
	ctx context.Context,
	priceID string,
	currency string,
	requireActive bool,
) (billing_models.ResolvedPrice, error) {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if !billing_models.IsSupportedCurrency(cur) {
		return billing_models.ResolvedPrice{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}

	price, err := s.GetPriceByID(ctx, priceID)
	if err != nil {
		return billing_models.ResolvedPrice{}, err
	}
	if requireActive && !price.Active {
		return billing_models.ResolvedPrice{}, numan_error.NewConflict(
			numan_error.CodeConflict,
			"Requested billing price is inactive and cannot be used for new purchases.",
			nil,
		)
	}

	nowUTC := s.deps.NowFn().UTC()
	nowMs := nowUTC.UnixMilli()
	rounding := strings.ToLower(strings.TrimSpace(price.RoundingPolicy))
	if rounding == "" {
		rounding = billing_models.RoundingPolicyHalfUp
	}

	// 1. Manual pricing mode (auto_convert = false): strictly use configured amount; NEVER auto-convert or substitute.
	if !price.AutoConvert {
		var amount int64
		switch cur {
		case billing_models.CurrencyEUR:
			amount = price.AmountEURMinor
		case billing_models.CurrencyGBP:
			if price.AmountGBPMinor == nil {
				return billing_models.ResolvedPrice{}, numan_error.NewAppError(
					http.StatusUnprocessableEntity,
					numan_error.CodeInvalidPayload,
					"Requested currency GBP is not configured for this manual price.",
					nil,
				)
			}
			amount = *price.AmountGBPMinor
		case billing_models.CurrencyCHF:
			if price.AmountCHFMinor == nil {
				return billing_models.ResolvedPrice{}, numan_error.NewAppError(
					http.StatusUnprocessableEntity,
					numan_error.CodeInvalidPayload,
					"Requested currency CHF is not configured for this manual price.",
					nil,
				)
			}
			amount = *price.AmountCHFMinor
		}
		if amount <= 0 {
			return billing_models.ResolvedPrice{}, numan_error.NewAppError(
				http.StatusUnprocessableEntity,
				numan_error.CodeInvalidPayload,
				"Configured manual price amount is invalid.",
				nil,
			)
		}

		var cacheKey string
		if s.deps.ResolvedPriceCacheKey != nil {
			cacheKey = s.deps.ResolvedPriceCacheKey(price.ID, price.Version, cur, billing_models.PricingModeManual, "manual", FXRateMicrosScale, 0, rounding)
			if s.deps.ResolvedPriceCacheGet != nil {
				if cached, hit := s.deps.ResolvedPriceCacheGet(ctx, cacheKey); hit && cached != nil {
					return *cached, nil
				}
			}
		}

		manualFXRate := int64(0)
		manualFXProvider := "manual_fixed"
		if cur == billing_models.CurrencyEUR {
			manualFXRate = FXRateMicrosScale
			manualFXProvider = billing_models.FXProviderIdentity
		}
		resolved := billing_models.ResolvedPrice{
			PriceID:              price.ID,
			PriceVersion:         price.Version,
			PriceType:            price.PriceType,
			BillingInterval:      price.BillingInterval,
			BillingIntervalCount: price.BillingIntervalCount,
			Currency:             cur,
			PricingMode:          billing_models.PricingModeManual,
			AmountMinor:          amount,
			UnroundedAmountMinor: amount,
			OriginalEURMinor:     price.AmountEURMinor,
			FXRateMicros:         manualFXRate,
			FXProvider:           manualFXProvider,
			FXSource:             "manual_catalog",
			FXIsBlended:          false,
			CommercialMarginBps:  0,
			RoundingPolicy:       rounding,
			ResolvedAtMs:         nowMs,
		}
		if cacheKey != "" && s.deps.ResolvedPriceCacheSet != nil {
			s.deps.ResolvedPriceCacheSet(ctx, cacheKey, resolved, variables.MinuteTTL)
		}
		return resolved, nil
	}

	// 2. Automatic conversion mode (auto_convert = true): EUR is canonical reference.
	if cur == billing_models.CurrencyEUR {
		return billing_models.ResolvedPrice{
			PriceID:              price.ID,
			PriceVersion:         price.Version,
			PriceType:            price.PriceType,
			BillingInterval:      price.BillingInterval,
			BillingIntervalCount: price.BillingIntervalCount,
			Currency:             billing_models.CurrencyEUR,
			PricingMode:          billing_models.PricingModeAutoConvert,
			AmountMinor:          price.AmountEURMinor,
			UnroundedAmountMinor: price.AmountEURMinor,
			OriginalEURMinor:     price.AmountEURMinor,
			FXRateMicros:         FXRateMicrosScale,
			FXObservationDate:    nowUTC.Format("2006-01-02"),
			FXRetrievedAtMs:      nowMs,
			FXProvider:           billing_models.FXProviderIdentity,
			FXSource:             "identity",
			FXIsBlended:          false,
			CommercialMarginBps:  0,
			RoundingPolicy:       rounding,
			ResolvedAtMs:         nowMs,
		}, nil
	}

	// Fetch Frankfurter v2 blended commercial reference rate (EUR -> GBP or EUR -> CHF).
	fxQuote, errFX := s.deps.FXProvider.GetRate(ctx, billing_models.CurrencyEUR, cur, nowUTC, FXUseCaseCommercial)
	if errFX != nil {
		return billing_models.ResolvedPrice{}, errFX
	}

	marginBps := fxQuote.CommercialMarginBps
	if marginBps == 0 {
		marginBps = variables.GetBillingFXCommercialMarginBps()
	}

	var cacheKey string
	if s.deps.ResolvedPriceCacheKey != nil {
		cacheKey = s.deps.ResolvedPriceCacheKey(
			price.ID,
			price.Version,
			cur,
			billing_models.PricingModeAutoConvert,
			fxQuote.EffectiveDate,
			fxQuote.RateMicros,
			marginBps,
			rounding,
		)
		if s.deps.ResolvedPriceCacheGet != nil {
			if cached, hit := s.deps.ResolvedPriceCacheGet(ctx, cacheKey); hit && cached != nil {
				return *cached, nil
			}
		}
	}

	roundedMinor, unroundedMinor, errConv := ConvertEURToCommercialMinor(
		price.AmountEURMinor,
		fxQuote.RateMicros,
		marginBps,
		rounding,
	)
	if errConv != nil {
		return billing_models.ResolvedPrice{}, errConv
	}

	attrs := make([]billing_models.FXProviderAttribution, len(fxQuote.Attribution))
	copy(attrs, fxQuote.Attribution)

	resolved := billing_models.ResolvedPrice{
		PriceID:              price.ID,
		PriceVersion:         price.Version,
		PriceType:            price.PriceType,
		BillingInterval:      price.BillingInterval,
		BillingIntervalCount: price.BillingIntervalCount,
		Currency:             cur,
		PricingMode:          billing_models.PricingModeAutoConvert,
		AmountMinor:          roundedMinor,
		UnroundedAmountMinor: unroundedMinor,
		OriginalEURMinor:     price.AmountEURMinor,
		FXRateMicros:         fxQuote.RateMicros,
		FXObservationDate:    fxQuote.EffectiveDate,
		FXRetrievedAtMs:      fxQuote.RetrievedAtMs,
		FXProvider:           fxQuote.Provider,
		FXSource:             fxQuote.Source,
		FXIsBlended:          fxQuote.IsBlended,
		FXAttribution:        attrs,
		CommercialMarginBps:  marginBps,
		RoundingPolicy:       rounding,
		ResolvedAtMs:         nowMs,
	}

	if cacheKey != "" && s.deps.ResolvedPriceCacheSet != nil {
		s.deps.ResolvedPriceCacheSet(ctx, cacheKey, resolved, variables.MinuteTTL)
	}
	return resolved, nil
}

// ============================================================================
// ADMINISTRATIVE PRICE CATALOG CRUD (AUTHENTICATED, AUTHORIZED, AUDITED)
// ============================================================================

func (s *Service) authorizePriceAdmin(ctx context.Context, actorUserID int64) error {
	if actorUserID <= 0 {
		return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authenticated administrator identity is required.", nil)
	}
	if s.deps.AuthorizePriceCatalogAdmin != nil {
		return s.deps.AuthorizePriceCatalogAdmin(ctx, actorUserID)
	}
	return nil
}

// AdminCreatePrice creates a new durable multi-currency price catalog entry transactionally,
// persists an immutable audit record, invalidates/broadcasts via Redis, and returns the record.
func (s *Service) AdminCreatePrice(
	ctx context.Context,
	actorUserID int64,
	req billing_models.AdminCreatePriceRequest,
) (billing_models.PriceRecord, error) {
	if err := s.authorizePriceAdmin(ctx, actorUserID); err != nil {
		return billing_models.PriceRecord{}, err
	}
	if err := req.Validate(); err != nil {
		return billing_models.PriceRecord{}, err
	}

	rounding := strings.ToLower(strings.TrimSpace(req.RoundingPolicy))
	if rounding == "" {
		rounding = billing_models.RoundingPolicyHalfUp
	}

	nowMs := s.deps.NowFn().UTC().UnixMilli()
	newID := uuid.NewString()
	toInsert := billing_models.PriceRecord{
		ID:                   newID,
		Name:                 strings.TrimSpace(req.Name),
		Description:          strings.TrimSpace(req.Description),
		PriceType:            strings.ToLower(strings.TrimSpace(req.PriceType)),
		Active:               true,
		BillingInterval:      strings.ToLower(strings.TrimSpace(req.BillingInterval)),
		BillingIntervalCount: req.BillingIntervalCount,
		AmountEURMinor:       req.AmountEURMinor,
		AmountGBPMinor:       cloneInt64Ptr(req.AmountGBPMinor),
		AmountCHFMinor:       cloneInt64Ptr(req.AmountCHFMinor),
		AutoConvert:          req.AutoConvert,
		RoundingPolicy:       rounding,
		Version:              1,
		CreatedByUserID:      actorUserID,
		UpdatedByUserID:      actorUserID,
		CreatedAtMs:          nowMs,
		UpdatedAtMs:          nowMs,
	}

	var (
		created     billing_models.PriceRecord
		outboxEntry billing_models.PriceCacheOutboxEvent
	)
	errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		ins, errIns := s.deps.InsertPriceTx(ctx, tx, toInsert)
		if errIns != nil {
			return errIns
		}
		if s.deps.InsertPriceAuditTx != nil {
			newJSON, _ := json.Marshal(ins)
			if errAud := s.deps.InsertPriceAuditTx(ctx, tx, billing_models.PriceAuditEvent{
				PriceID:       ins.ID,
				ActorUserID:   actorUserID,
				Action:        billing_models.PriceAuditActionCreate,
				PreviousState: "{}",
				NewState:      string(newJSON),
				CreatedAtMs:   nowMs,
			}); errAud != nil {
				return errAud
			}
		}
		if s.deps.InsertPriceCacheOutboxTx != nil {
			ob, errOb := s.deps.InsertPriceCacheOutboxTx(ctx, tx, billing_models.PriceCacheOutboxEvent{
				PriceID:      ins.ID,
				PriceVersion: ins.Version,
				Action:       billing_models.PriceAuditActionCreate,
				CreatedAtMs:  nowMs,
			})
			if errOb != nil {
				return errOb
			}
			outboxEntry = ob
		}
		created = ins
		return nil
	})
	if errTx != nil {
		return billing_models.PriceRecord{}, errTx
	}

	// Best-effort immediate cache invalidation & Pub/Sub flush after commit.
	// If Redis fails or the process crashes before this step, the durable outbox row remains
	// pending and is reliably reconciled by ReconcilePendingPriceCacheOutbox (plus 60s MinuteTTL cap).
	// The API returns the committed PriceRecord so the caller is never misled into repeating a committed write.
	s.flushPriceCacheOutboxEntry(ctx, created.ID, created.Version, billing_models.PriceAuditActionCreate, outboxEntry.ID)
	numan_log.Info(ctx).
		Int64("admin_id", actorUserID).
		Str("price_id", created.ID).
		Str("price_type", created.PriceType).
		Bool("auto_convert", created.AutoConvert).
		Action(numan_log.ActionCreate).
		Msg("billing_price_catalog_created")

	return created, nil
}

// AdminGetPrice reads a catalog price by UUID and optionally resolves its commercial amount in req.Currency.
func (s *Service) AdminGetPrice(
	ctx context.Context,
	actorUserID int64,
	req billing_models.AdminGetPriceRequest,
) (billing_models.AdminPriceResponse, error) {
	if err := s.authorizePriceAdmin(ctx, actorUserID); err != nil {
		return billing_models.AdminPriceResponse{}, err
	}
	if err := req.Validate(); err != nil {
		return billing_models.AdminPriceResponse{}, err
	}

	price, err := s.GetPriceByID(ctx, req.PriceID)
	if err != nil {
		return billing_models.AdminPriceResponse{}, err
	}

	resp := billing_models.AdminPriceResponse{Price: price}
	if strings.TrimSpace(req.Currency) != "" {
		resolved, errRes := s.ResolvePriceForCurrency(ctx, price.ID, req.Currency, false)
		if errRes != nil {
			return billing_models.AdminPriceResponse{}, errRes
		}
		resp.Resolved = &resolved
	}
	return resp, nil
}

// AdminUpdatePrice transactionally updates a mutable price catalog entry using optimistic version concurrency,
// records an immutable audit event, and invalidates/broadcasts the updated price across Redis & peer replicas.
// Existing customer subscriptions and accepted snapshots are NEVER modified.
func (s *Service) AdminUpdatePrice(
	ctx context.Context,
	actorUserID int64,
	req billing_models.AdminUpdatePriceRequest,
) (billing_models.PriceRecord, error) {
	if err := s.authorizePriceAdmin(ctx, actorUserID); err != nil {
		return billing_models.PriceRecord{}, err
	}
	if err := req.Validate(); err != nil {
		return billing_models.PriceRecord{}, err
	}

	rounding := strings.ToLower(strings.TrimSpace(req.RoundingPolicy))
	if rounding == "" {
		rounding = billing_models.RoundingPolicyHalfUp
	}
	nowMs := s.deps.NowFn().UTC().UnixMilli()

	var (
		updated     billing_models.PriceRecord
		outboxEntry billing_models.PriceCacheOutboxEvent
	)
	errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		prev, errLock := s.deps.GetPriceByIDForUpdateTx(ctx, tx, req.PriceID)
		if errLock != nil {
			return errLock
		}
		if prev == nil {
			return numan_error.NewNotFound(numan_error.CodeNotFound, "Billing price not found.", nil)
		}
		if prev.Version != req.ExpectedVersion {
			return numan_error.NewConflict(
				numan_error.CodeConflict,
				"Billing price update conflict: expected_version does not match current version.",
				nil,
			)
		}

		candidate := billing_models.PriceRecord{
			ID:                   prev.ID,
			Name:                 strings.TrimSpace(req.Name),
			Description:          strings.TrimSpace(req.Description),
			PriceType:            strings.ToLower(strings.TrimSpace(req.PriceType)),
			Active:               prev.Active,
			BillingInterval:      strings.ToLower(strings.TrimSpace(req.BillingInterval)),
			BillingIntervalCount: req.BillingIntervalCount,
			AmountEURMinor:       req.AmountEURMinor,
			AmountGBPMinor:       cloneInt64Ptr(req.AmountGBPMinor),
			AmountCHFMinor:       cloneInt64Ptr(req.AmountCHFMinor),
			AutoConvert:          req.AutoConvert,
			RoundingPolicy:       rounding,
			UpdatedByUserID:      actorUserID,
			UpdatedAtMs:          nowMs,
		}
		upd, errUpd := s.deps.UpdatePriceTx(ctx, tx, candidate, req.ExpectedVersion)
		if errUpd != nil {
			return errUpd
		}
		if s.deps.InsertPriceAuditTx != nil {
			prevJSON, _ := json.Marshal(prev)
			newJSON, _ := json.Marshal(upd)
			if errAud := s.deps.InsertPriceAuditTx(ctx, tx, billing_models.PriceAuditEvent{
				PriceID:       upd.ID,
				ActorUserID:   actorUserID,
				Action:        billing_models.PriceAuditActionUpdate,
				PreviousState: string(prevJSON),
				NewState:      string(newJSON),
				Reason:        strings.TrimSpace(req.Reason),
				CreatedAtMs:   nowMs,
			}); errAud != nil {
				return errAud
			}
		}
		if s.deps.InsertPriceCacheOutboxTx != nil {
			ob, errOb := s.deps.InsertPriceCacheOutboxTx(ctx, tx, billing_models.PriceCacheOutboxEvent{
				PriceID:      upd.ID,
				PriceVersion: upd.Version,
				Action:       billing_models.PriceAuditActionUpdate,
				CreatedAtMs:  nowMs,
			})
			if errOb != nil {
				return errOb
			}
			outboxEntry = ob
		}
		updated = upd
		return nil
	})
	if errTx != nil {
		return billing_models.PriceRecord{}, errTx
	}

	s.flushPriceCacheOutboxEntry(ctx, updated.ID, updated.Version, billing_models.PriceAuditActionUpdate, outboxEntry.ID)
	numan_log.Info(ctx).
		Int64("admin_id", actorUserID).
		Str("price_id", updated.ID).
		Int64("version", updated.Version).
		Action(numan_log.ActionUpdate).
		Msg("billing_price_catalog_updated")

	return updated, nil
}

// AdminDeactivatePrice marks a catalog price inactive transactionally, records an audit event,
// and invalidates/broadcasts via Redis so new purchases immediately reject the inactive price.
func (s *Service) AdminDeactivatePrice(
	ctx context.Context,
	actorUserID int64,
	req billing_models.AdminDeactivatePriceRequest,
) (billing_models.PriceRecord, error) {
	if err := s.authorizePriceAdmin(ctx, actorUserID); err != nil {
		return billing_models.PriceRecord{}, err
	}
	if err := req.Validate(); err != nil {
		return billing_models.PriceRecord{}, err
	}

	nowMs := s.deps.NowFn().UTC().UnixMilli()
	var (
		deactivated billing_models.PriceRecord
		outboxEntry billing_models.PriceCacheOutboxEvent
	)
	errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		prev, errLock := s.deps.GetPriceByIDForUpdateTx(ctx, tx, req.PriceID)
		if errLock != nil {
			return errLock
		}
		if prev == nil {
			return numan_error.NewNotFound(numan_error.CodeNotFound, "Billing price not found.", nil)
		}
		if req.ExpectedVersion > 0 && prev.Version != req.ExpectedVersion {
			return numan_error.NewConflict(
				numan_error.CodeConflict,
				"Billing price deactivation conflict: expected_version mismatch.",
				nil,
			)
		}
		if !prev.Active {
			return numan_error.NewConflict(
				numan_error.CodeConflict,
				"Billing price is already inactive.",
				nil,
			)
		}
		deact, errDeact := s.deps.DeactivatePriceTx(ctx, tx, prev.ID, req.ExpectedVersion, actorUserID, req.Reason, nowMs)
		if errDeact != nil {
			return errDeact
		}
		if s.deps.InsertPriceAuditTx != nil {
			prevJSON, _ := json.Marshal(prev)
			newJSON, _ := json.Marshal(deact)
			if errAud := s.deps.InsertPriceAuditTx(ctx, tx, billing_models.PriceAuditEvent{
				PriceID:       deact.ID,
				ActorUserID:   actorUserID,
				Action:        billing_models.PriceAuditActionDeactivate,
				PreviousState: string(prevJSON),
				NewState:      string(newJSON),
				Reason:        strings.TrimSpace(req.Reason),
				CreatedAtMs:   nowMs,
			}); errAud != nil {
				return errAud
			}
		}
		if s.deps.InsertPriceCacheOutboxTx != nil {
			ob, errOb := s.deps.InsertPriceCacheOutboxTx(ctx, tx, billing_models.PriceCacheOutboxEvent{
				PriceID:      deact.ID,
				PriceVersion: deact.Version,
				Action:       billing_models.PriceAuditActionDeactivate,
				CreatedAtMs:  nowMs,
			})
			if errOb != nil {
				return errOb
			}
			outboxEntry = ob
		}
		deactivated = deact
		return nil
	})
	if errTx != nil {
		return billing_models.PriceRecord{}, errTx
	}

	s.flushPriceCacheOutboxEntry(ctx, deactivated.ID, deactivated.Version, billing_models.PriceAuditActionDeactivate, outboxEntry.ID)
	numan_log.Info(ctx).
		Int64("admin_id", actorUserID).
		Str("price_id", deactivated.ID).
		Int64("version", deactivated.Version).
		Action(numan_log.ActionDelete).
		Msg("billing_price_catalog_deactivated")

	return deactivated, nil
}

// flushPriceCacheOutboxEntry attempts immediate Redis invalidation & Pub/Sub publication right after
// PostgreSQL commit. On failure, records the error on the durable outbox row so the reconciler retries
// reliably without rolling back or obscuring the committed PostgreSQL mutation.
func (s *Service) flushPriceCacheOutboxEntry(ctx context.Context, priceID string, version int64, action string, outboxID int64) {
	if s.deps.PriceCacheInvalidate == nil {
		return
	}
	if errInv := s.deps.PriceCacheInvalidate(ctx, priceID, version, action); errInv != nil {
		numan_log.Warn(ctx).
			Err(errInv).
			Dep(numan_log.DepRedis).
			Str("price_id", priceID).
			Int64("outbox_id", outboxID).
			Msg("billing_price_cache_outbox_deferred_to_reconciler")
		if outboxID > 0 && s.deps.RecordPriceCacheOutboxFailure != nil {
			if errRec := s.deps.RecordPriceCacheOutboxFailure(ctx, outboxID, errInv.Error()); errRec != nil {
				numan_log.Warn(ctx).Err(errRec).Dep(numan_log.DepPostgres).Int64("outbox_id", outboxID).Msg("billing_price_cache_outbox_record_failure_error")
			}
		}
		return
	}
	if outboxID > 0 && s.deps.MarkPriceCacheOutboxProcessed != nil {
		if errMark := s.deps.MarkPriceCacheOutboxProcessed(ctx, outboxID, s.deps.NowFn().UTC().UnixMilli()); errMark != nil {
			numan_log.Warn(ctx).Err(errMark).Dep(numan_log.DepPostgres).Int64("outbox_id", outboxID).Msg("billing_price_cache_outbox_mark_processed_error")
		}
	}
}

// ReconcilePendingPriceCacheOutbox drains pending durable PostgreSQL outbox entries (caused by
// post-commit process crashes, Redis outages, or Pub/Sub failures), re-applying idempotent Redis
// invalidations and Pub/Sub broadcasts until every committed price version converges across replicas.
func (s *Service) ReconcilePendingPriceCacheOutbox(ctx context.Context) (int, error) {
	if s.deps.ListPendingPriceCacheOutbox == nil || s.deps.PriceCacheInvalidate == nil {
		return 0, nil
	}
	pending, err := s.deps.ListPendingPriceCacheOutbox(ctx, defaultReconciliationBatchLimit)
	if err != nil {
		return 0, err
	}
	processed := 0
	var lastErr error
	for _, ev := range pending {
		if errInv := s.deps.PriceCacheInvalidate(ctx, ev.PriceID, ev.PriceVersion, ev.Action); errInv != nil {
			lastErr = errInv
			if s.deps.RecordPriceCacheOutboxFailure != nil {
				if errRec := s.deps.RecordPriceCacheOutboxFailure(ctx, ev.ID, errInv.Error()); errRec != nil {
					numan_log.Warn(ctx).Err(errRec).Dep(numan_log.DepPostgres).Int64("outbox_id", ev.ID).Msg("billing_price_cache_outbox_reconcile_record_failure_error")
				}
			}
			continue
		}
		if s.deps.MarkPriceCacheOutboxProcessed != nil {
			if errMark := s.deps.MarkPriceCacheOutboxProcessed(ctx, ev.ID, s.deps.NowFn().UTC().UnixMilli()); errMark != nil {
				lastErr = errMark
				continue
			}
		}
		processed++
	}
	return processed, lastErr
}

// AdminListPrices lists price catalog entries with optional active/type filtering.
func (s *Service) AdminListPrices(
	ctx context.Context,
	actorUserID int64,
	req billing_models.AdminListPricesRequest,
) (billing_models.AdminListPricesResponse, error) {
	if err := s.authorizePriceAdmin(ctx, actorUserID); err != nil {
		return billing_models.AdminListPricesResponse{}, err
	}
	if err := req.Validate(); err != nil {
		return billing_models.AdminListPricesResponse{}, err
	}
	limit := req.Limit
	if limit == 0 {
		limit = 50
	}
	prices, err := s.deps.ListPrices(ctx, req.ActiveOnly, req.PriceType, limit, req.Offset)
	if err != nil {
		return billing_models.AdminListPricesResponse{}, err
	}
	if prices == nil {
		prices = []billing_models.PriceRecord{}
	}
	return billing_models.AdminListPricesResponse{
		Prices: prices,
		Count:  len(prices),
	}, nil
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
