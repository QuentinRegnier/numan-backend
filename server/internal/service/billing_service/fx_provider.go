package billing_service

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// FXUseCase separates commercial pricing conversions from statutory tax/accounting and
// Swiss turnover conversions. Callers MUST declare the business purpose explicitly so
// source selection (Frankfurter blended vs official provider-specific ECB) and per-use-case
// freshness windows never mix silently.
type FXUseCase string

const (
	// FXUseCaseCommercial applies to indicative currency conversions and automatically converted
	// commercial catalog prices. Uses Frankfurter v2 blended rates.
	FXUseCaseCommercial FXUseCase = "commercial"
	// FXUseCaseTaxAccounting applies to EU OSS / VAT EUR net reporting on invoices and credit notes.
	// Strictly requires official provider-specific ECB rates (providers=ecb); NEVER adds commercial margin.
	FXUseCaseTaxAccounting FXUseCase = "tax_accounting"
	// FXUseCaseSwissTurnover applies to Swiss 100,000 CHF annual turnover threshold conversions.
	// Uses official provider-specific ECB reference rates (providers=ecb); NEVER adds commercial margin.
	FXUseCaseSwissTurnover FXUseCase = "swiss_turnover"

	// DefaultFXCommercialMaxAge is the default freshness window for blended commercial rates (72h).
	DefaultFXCommercialMaxAge = 72 * time.Hour
	// DefaultFXTaxMaxAge tolerates weekends and multi-day ECB TARGET closing windows (7 days).
	DefaultFXTaxMaxAge = 7 * 24 * time.Hour
	// DefaultFXSwissTurnoverMaxAge tolerates weekends and official central bank publication schedules (7 days).
	DefaultFXSwissTurnoverMaxAge = 7 * 24 * time.Hour

	// DefaultFXMaxAge is preserved as the fallback default for tax/official schedules (7 days).
	DefaultFXMaxAge = DefaultFXTaxMaxAge

	// FXRoundingRuleHalfUpMicros documents the deterministic rounding rule stored with every persisted FX rate.
	FXRoundingRuleHalfUpMicros = "half_up_integer_micros"
	// FXPrecisionMicros indicates 6 decimal places (1_000_000 = 1.000000).
	FXPrecisionMicros = 6
)

// FXUseCasePolicy explicitly binds an FXUseCase to its permitted upstream provider,
// blended vs official classification, freshness window, and Redis short-lived cache TTL.
type FXUseCasePolicy struct {
	UseCase         FXUseCase
	ProviderKey     string // e.g. "frankfurter_v2_blended" or "frankfurter_v2_ecb"
	ProviderFilter  string // "" (blended) or "ecb"
	IsBlended       bool
	ExpandProviders bool
	AllowMargin     bool
	MaxAge          time.Duration
	CacheTTL        time.Duration
}

// DefaultFXPolicyForUseCase resolves the explicit, configurable FX policy for a given business use case.
// Per-use-case freshness durations come from dynamic variables (BILLING_FX_*_MAX_AGE) with safe defaults.
func DefaultFXPolicyForUseCase(useCase FXUseCase) FXUseCasePolicy {
	commAge, taxAge, chAge := variables.GetBillingFXMaxAges()
	if commAge <= 0 {
		commAge = DefaultFXCommercialMaxAge
	}
	if taxAge <= 0 {
		taxAge = DefaultFXTaxMaxAge
	}
	if chAge <= 0 {
		chAge = DefaultFXSwissTurnoverMaxAge
	}
	cacheTTL := variables.VeryShortTTL
	if cacheTTL <= 0 {
		cacheTTL = 5 * time.Minute
	}

	switch useCase {
	case FXUseCaseCommercial:
		return FXUseCasePolicy{
			UseCase:         FXUseCaseCommercial,
			ProviderKey:     billing_models.FXProviderFrankfurterBlended,
			ProviderFilter:  "",
			IsBlended:       true,
			ExpandProviders: true,
			AllowMargin:     true,
			MaxAge:          commAge,
			CacheTTL:        cacheTTL,
		}
	case FXUseCaseSwissTurnover:
		return FXUseCasePolicy{
			UseCase:         FXUseCaseSwissTurnover,
			ProviderKey:     billing_models.FXProviderFrankfurterECB,
			ProviderFilter:  "ecb",
			IsBlended:       false,
			ExpandProviders: true,
			AllowMargin:     false,
			MaxAge:          chAge,
			CacheTTL:        cacheTTL,
		}
	case FXUseCaseTaxAccounting:
		fallthrough
	default:
		uc := useCase
		if uc == "" {
			uc = FXUseCaseTaxAccounting
		}
		return FXUseCasePolicy{
			UseCase:         uc,
			ProviderKey:     billing_models.FXProviderFrankfurterECB,
			ProviderFilter:  "ecb",
			IsBlended:       false,
			ExpandProviders: true,
			AllowMargin:     false,
			MaxAge:          taxAge,
			CacheTTL:        cacheTTL,
		}
	}
}

// FXQuote carries an exact integer fixed-point FX conversion rate along with complete audit provenance.
// RateMicros expresses how many units of QuoteCurrency equal 1.000000 unit of BaseCurrency, scaled by 1_000_000.
// CommercialMarginBps is kept strictly separate from RateMicros and is ALWAYS 0 for non-commercial use cases.
type FXQuote struct {
	BaseCurrency        string
	QuoteCurrency       string
	RateMicros          int64
	EffectiveDate       string // YYYY-MM-DD (upstream observation date)
	RetrievedAtMs       int64  // Unix ms when fetched from upstream provider
	Provider            string // e.g. "frankfurter_v2_blended", "frankfurter_v2_ecb", or "identity"
	Source              string // e.g. "frankfurter", "ecb", or "identity"
	IsBlended           bool
	Attribution         []billing_models.FXProviderAttribution
	AttributionJSON     string
	SeriesKey           string
	Precision           int    // decimal digits represented by RateMicros (6)
	RoundingRule        string // e.g. "half_up_integer_micros"
	UseCase             FXUseCase
	CommercialMarginBps int64 // Strictly separate from RateMicros; ALWAYS 0 for tax_accounting / swiss_turnover
}

// ExchangeRateProvider is the provider-agnostic domain abstraction for FX rates inside server/.
// Swapping Frankfurter for another reference-rate provider requires ZERO changes to billing_service domain logic.
type ExchangeRateProvider interface {
	GetRate(ctx context.Context, baseCurrency, quoteCurrency string, asOf time.Time, useCase FXUseCase) (FXQuote, error)
}

// RawFXFetcher is the narrow adapter interface satisfied by infrastructure/fx.FrankfurterProvider
// (returning billing_models.FXRateRecord so billing_service never imports infrastructure/fx).
type RawFXFetcher interface {
	FetchRate(ctx context.Context, baseCurrency, quoteCurrency string, asOf time.Time) (billing_models.FXRateRecord, error)
}

// ConfigurableFXFetcher extends RawFXFetcher with provider-specific selection and provenance options.
// Satisfied by infrastructure/fx.FrankfurterProvider without importing infrastructure/fx here.
type ConfigurableFXFetcher interface {
	FetchRateWithOptions(ctx context.Context, baseCurrency, quoteCurrency string, asOf time.Time, opts billing_models.FXFetchOptions) (billing_models.FXRateRecord, error)
}

// ValidateFXRateFreshness checks that effectiveDate (YYYY-MM-DD) is valid, not in the future
// beyond 24h (timezone tolerance), and not older than maxAge relative to asOf.
// Fails closed with HTTP 503 CodeBillingFXRateUnavailable when stale or malformed.
func ValidateFXRateFreshness(effectiveDate string, asOf time.Time, maxAge time.Duration) error {
	trimmed := strings.TrimSpace(effectiveDate)
	if trimmed == "" {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"FX rate effective date is missing.",
			nil,
		)
	}
	obsDate, err := time.Parse("2006-01-02", trimmed)
	if err != nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"FX rate effective date is malformed.",
			err,
		)
	}
	if maxAge <= 0 {
		maxAge = DefaultFXMaxAge
	}
	refUTC := asOf.UTC()
	refDay := time.Date(refUTC.Year(), refUTC.Month(), refUTC.Day(), 0, 0, 0, 0, time.UTC)

	if obsDate.After(refDay.Add(24 * time.Hour)) {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"FX rate observation date is in the future.",
			nil,
		)
	}
	age := refDay.Sub(obsDate)
	if age > maxAge {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Available FX reference rate is stale and exceeds maximum freshness window.",
			nil,
		)
	}
	return nil
}

// RepositoryFXProvider resolves FX rates following the strict tiered pipeline:
//  1. Short-lived L1 Redis FX lookup cache (provider-scoped, collision-free).
//  2. Durable L3 PostgreSQL historical store (billing.fx_rates, provider-scoped).
//  3. Upstream Frankfurter v2 cache-through refresh (blended vs official provider-specific).
//
// Fails closed (HTTP 503 CodeBillingFXRateUnavailable) when no fresh, policy-compliant rate is
// available; NEVER defaults to 1:1 and NEVER silently substitutes blended rates for official tax rates.
type RepositoryFXProvider struct {
	// Legacy provider-agnostic getter (used if GetLatestByProvider is nil, e.g. legacy tests).
	GetLatest func(ctx context.Context, baseCurrency, quoteCurrency, effectiveDate string) (*billing_models.FXRateRecord, error)
	// Preferred provider-scoped PostgreSQL getter preventing blended/official cross-contamination.
	GetLatestByProvider func(ctx context.Context, baseCurrency, quoteCurrency, effectiveDate, provider string) (*billing_models.FXRateRecord, error)
	Upsert              func(ctx context.Context, rate billing_models.FXRateRecord) (billing_models.FXRateRecord, error)

	// Optional Redis short-lived cache hooks (wired via cache_service -> repository/redis).
	CacheGet func(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string) (*billing_models.FXRateRecord, bool)
	CacheSet func(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string, rec billing_models.FXRateRecord, ttl time.Duration)

	// Optional upstream fetcher (FrankfurterProvider satisfies both RawFXFetcher and ConfigurableFXFetcher).
	Upstream RawFXFetcher

	// Optional per-use-case policy overrides (when nil, uses DefaultFXPolicyForUseCase).
	Policies map[FXUseCase]FXUseCasePolicy
	// Optional single MaxAge override for backward compatibility with tests setting MaxAge directly.
	MaxAge time.Duration

	NowFn      func() time.Time
	StrictDate bool // when true (default), enforce ValidateFXRateFreshness on cached & persisted rates

	inflightMu sync.Mutex
	inflight   map[string]*fxInflightCall
}

type fxInflightCall struct {
	done chan struct{}
	rec  billing_models.FXRateRecord
	err  error
}

func (p *RepositoryFXProvider) resolvePolicy(useCase FXUseCase) FXUseCasePolicy {
	if p.Policies != nil {
		if pol, ok := p.Policies[useCase]; ok {
			if pol.MaxAge <= 0 {
				pol.MaxAge = DefaultFXPolicyForUseCase(useCase).MaxAge
			}
			if pol.ProviderKey == "" {
				pol.ProviderKey = DefaultFXPolicyForUseCase(useCase).ProviderKey
			}
			return pol
		}
	}
	pol := DefaultFXPolicyForUseCase(useCase)
	if p.MaxAge > 0 {
		pol.MaxAge = p.MaxAge
	}
	return pol
}

// GetRate resolves a fresh, reproducible, policy-compliant FXQuote for (baseCurrency -> quoteCurrency) at asOf.
func (p *RepositoryFXProvider) GetRate(
	ctx context.Context,
	baseCurrency, quoteCurrency string,
	asOf time.Time,
	useCase FXUseCase,
) (FXQuote, error) {
	base := strings.ToUpper(strings.TrimSpace(baseCurrency))
	quote := strings.ToUpper(strings.TrimSpace(quoteCurrency))
	if !billing_models.IsSupportedCurrency(base) || !billing_models.IsSupportedCurrency(quote) {
		return FXQuote{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Unsupported base or quote currency for FX conversion.",
			nil,
		)
	}

	nowUTC := time.Now().UTC()
	if p.NowFn != nil {
		nowUTC = p.NowFn().UTC()
	}
	isHistorical := !asOf.IsZero()
	if asOf.IsZero() {
		asOf = nowUTC
	} else {
		asOf = asOf.UTC()
	}
	dateStr := asOf.Format("2006-01-02")

	// Same-currency identity conversion (EUR -> EUR, GBP -> GBP, CHF -> CHF).
	if base == quote {
		return FXQuote{
			BaseCurrency:        base,
			QuoteCurrency:       quote,
			RateMicros:          FXRateMicrosScale,
			EffectiveDate:       dateStr,
			RetrievedAtMs:       asOf.UnixMilli(),
			Provider:            billing_models.FXProviderIdentity,
			Source:              "identity",
			IsBlended:           false,
			AttributionJSON:     "[]",
			SeriesKey:           "IDENTITY." + base + "." + quote,
			Precision:           FXPrecisionMicros,
			RoundingRule:        FXRoundingRuleHalfUpMicros,
			UseCase:             useCase,
			CommercialMarginBps: 0,
		}, nil
	}

	policy := p.resolvePolicy(useCase)

	// 1. Check short-lived L1 Redis FX lookup cache (strictly scoped by policy.ProviderKey).
	if p.CacheGet != nil {
		if cached, hit := p.CacheGet(ctx, policy.ProviderKey, base, quote, dateStr); hit && cached != nil && cached.RateMicros > 0 {
			if providerMatchesPolicy(*cached, policy) {
				if !p.StrictDate || ValidateFXRateFreshness(cached.EffectiveDate, asOf, policy.MaxAge) == nil {
					return fxQuoteFromRecord(*cached, policy), nil
				}
			}
		}
	}

	// 2. Check durable authoritative PostgreSQL ledger (billing.fx_rates, scoped to policy.ProviderKey).
	var staleFreshErr error
	rec, errPG := p.lookupPostgres(ctx, base, quote, dateStr, policy)
	if errPG != nil && !isNotFoundAppError(errPG) {
		return FXQuote{}, errPG
	}
	if rec != nil && rec.RateMicros > 0 && providerMatchesPolicy(*rec, policy) {
		freshErr := ValidateFXRateFreshness(rec.EffectiveDate, asOf, policy.MaxAge)
		if freshErr == nil || !p.StrictDate {
			if p.CacheSet != nil {
				p.CacheSet(ctx, policy.ProviderKey, base, quote, dateStr, *rec, policy.CacheTTL)
			}
			return fxQuoteFromRecord(*rec, policy), nil
		}
		staleFreshErr = freshErr
	}

	// 3. Cache miss or stale persisted rate: fetch from configured upstream adapter (Frankfurter v2)
	// using singleflight deduplication so concurrent requests do not stampede the external API.
	if p.Upstream == nil {
		if staleFreshErr != nil {
			return FXQuote{}, staleFreshErr
		}
		return FXQuote{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Authoritative FX rate is unavailable for requested currency pair and use case.",
			nil,
		)
	}

	sfKey := fmt.Sprintf("%s|%s|%s|%s|%t", policy.ProviderKey, base, quote, dateStr, isHistorical)
	fetched, errFetch := p.fetchUpstreamSingleflight(ctx, sfKey, func(fetchCtx context.Context) (billing_models.FXRateRecord, error) {
		if cfgFetcher, ok := p.Upstream.(ConfigurableFXFetcher); ok {
			return cfgFetcher.FetchRateWithOptions(fetchCtx, base, quote, asOf, billing_models.FXFetchOptions{
				ProviderFilter:  policy.ProviderFilter,
				ExpandProviders: policy.ExpandProviders,
				Historical:      isHistorical,
			})
		}
		return p.Upstream.FetchRate(fetchCtx, base, quote, asOf)
	})
	if errFetch != nil {
		// Fail closed — never substitute a stale rate or a different provider's rate on outage.
		return FXQuote{}, errFetch
	}
	if fetched.RateMicros <= 0 {
		return FXQuote{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Upstream FX provider returned non-positive exchange rate.",
			nil,
		)
	}
	if !providerMatchesPolicy(fetched, policy) {
		return FXQuote{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Upstream FX provider returned a rate that violates the required use-case source policy.",
			nil,
		)
	}
	if errFresh := ValidateFXRateFreshness(fetched.EffectiveDate, asOf, policy.MaxAge); errFresh != nil {
		return FXQuote{}, errFresh
	}

	// Persist fetched rate into durable PostgreSQL for historical reproducibility and audit trail.
	if p.Upsert != nil {
		if saved, errSave := p.Upsert(ctx, fetched); errSave != nil {
			numan_log.Warn(ctx).
				Err(errSave).
				Dep(numan_log.DepPostgres).
				Str("base_currency", base).
				Str("quote_currency", quote).
				Str("provider", fetched.Provider).
				Str("effective_date", fetched.EffectiveDate).
				Msg("billing_fx_rate_pg_upsert_failed")
		} else {
			fetched = saved
		}
	}

	// Populate short-lived L1 Redis cache (best-effort; Redis outage never breaks resolution).
	if p.CacheSet != nil {
		p.CacheSet(ctx, policy.ProviderKey, base, quote, dateStr, fetched, policy.CacheTTL)
	}

	return fxQuoteFromRecord(fetched, policy), nil
}

func (p *RepositoryFXProvider) fetchUpstreamSingleflight(
	ctx context.Context,
	key string,
	fn func(ctx context.Context) (billing_models.FXRateRecord, error),
) (billing_models.FXRateRecord, error) {
	p.inflightMu.Lock()
	if p.inflight == nil {
		p.inflight = make(map[string]*fxInflightCall)
	}
	if call, ok := p.inflight[key]; ok {
		p.inflightMu.Unlock()
		select {
		case <-call.done:
			return call.rec, call.err
		case <-ctx.Done():
			return billing_models.FXRateRecord{}, ctx.Err()
		}
	}
	call := &fxInflightCall{done: make(chan struct{})}
	p.inflight[key] = call
	p.inflightMu.Unlock()

	defer func() {
		p.inflightMu.Lock()
		delete(p.inflight, key)
		p.inflightMu.Unlock()
		close(call.done)
	}()

	call.rec, call.err = fn(ctx)
	return call.rec, call.err
}

func (p *RepositoryFXProvider) lookupPostgres(
	ctx context.Context,
	base, quote, dateStr string,
	policy FXUseCasePolicy,
) (*billing_models.FXRateRecord, error) {
	if p.GetLatestByProvider != nil {
		return p.GetLatestByProvider(ctx, base, quote, dateStr, policy.ProviderKey)
	}
	if p.GetLatest != nil {
		return p.GetLatest(ctx, base, quote, dateStr)
	}
	return nil, nil
}

// providerMatchesPolicy enforces strict isolation between blended commercial rates and
// official provider-specific rates: a tax_accounting or swiss_turnover lookup MUST NEVER
// accept a blended rate.
func providerMatchesPolicy(rec billing_models.FXRateRecord, policy FXUseCasePolicy) bool {
	if !policy.IsBlended && rec.IsBlended {
		return false
	}
	prov := strings.TrimSpace(rec.Provider)
	if prov == "" {
		// Legacy test fixtures without explicit Provider field are accepted when blended constraint holds.
		return true
	}
	if prov == policy.ProviderKey {
		return true
	}
	// Accept legacy non-blended ECB persisted rows for official ECB use cases to preserve historical records.
	if !policy.IsBlended && policy.ProviderFilter == "ecb" && (prov == "ecb" || prov == "ecb_data_portal_sdmx") {
		return true
	}
	return false
}

func fxQuoteFromRecord(rec billing_models.FXRateRecord, policy FXUseCasePolicy) FXQuote {
	provider := strings.TrimSpace(rec.Provider)
	if provider == "" {
		provider = policy.ProviderKey
	}
	source := strings.TrimSpace(rec.Source)
	if source == "" {
		source = provider
	}
	rounding := strings.TrimSpace(rec.RoundingRule)
	if rounding == "" {
		rounding = FXRoundingRuleHalfUpMicros
	}
	attrJSON := strings.TrimSpace(rec.AttributionJSON)
	if attrJSON == "" {
		attrJSON = "[]"
	}
	var attrs []billing_models.FXProviderAttribution
	_ = json.Unmarshal([]byte(attrJSON), &attrs)

	// Commercial margin is kept strictly separate from RateMicros and is ALWAYS 0 for tax/statutory use cases.
	var marginBps int64
	if policy.AllowMargin {
		marginBps = variables.GetBillingFXCommercialMarginBps()
	}

	return FXQuote{
		BaseCurrency:        strings.ToUpper(strings.TrimSpace(rec.BaseCurrency)),
		QuoteCurrency:       strings.ToUpper(strings.TrimSpace(rec.QuoteCurrency)),
		RateMicros:          rec.RateMicros,
		EffectiveDate:       strings.TrimSpace(rec.EffectiveDate),
		RetrievedAtMs:       rec.RetrievedAtMs,
		Provider:            provider,
		Source:              source,
		IsBlended:           rec.IsBlended,
		Attribution:         attrs,
		AttributionJSON:     attrJSON,
		SeriesKey:           strings.TrimSpace(rec.SeriesKey),
		Precision:           FXPrecisionMicros,
		RoundingRule:        rounding,
		UseCase:             policy.UseCase,
		CommercialMarginBps: marginBps,
	}
}
