package fx_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/fx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFrankfurterProvider_V2BlendedProviderSpecificAttributionInversionAndCross(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()

		// Single-pair endpoint: GET /v2/rate/EUR/GBP
		if r.URL.Path == "/v2/rate/EUR/GBP" {
			_, _ = w.Write([]byte(`{
				"date": "2026-12-04",
				"base": "EUR",
				"quote": "GBP",
				"rate": 0.8523,
				"providers": [
					{"key": "ECB", "rate": 0.8523},
					{"key": "BOE", "rate": 0.8521}
				]
			}`))
			return
		}

		require.Equal(t, "/v2/rates", r.URL.Path)
		base := q.Get("base")
		quotes := q.Get("quotes")
		prov := q.Get("providers")
		date := q.Get("date")

		// Official provider-specific ECB rate
		if prov == "ecb" && base == "EUR" && quotes == "GBP" {
			obsDate := "2026-12-04"
			if date == "2026-06-15" {
				obsDate = "2026-06-15"
			}
			_, _ = w.Write([]byte(`[{
				"date": "` + obsDate + `",
				"base": "EUR",
				"quote": "GBP",
				"rate": 0.8510,
				"providers": [{"key": "ECB", "rate": 0.8510}]
			}]`))
			return
		}

		// Blended rate EUR -> GBP with expand=providers
		if prov == "" && base == "EUR" && quotes == "GBP" {
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-04",
				"base": "EUR",
				"quote": "GBP",
				"rate": 0.8523456,
				"providers": [
					{"key": "ECB", "rate": 0.8523},
					{"key": "FRED", "rate": 0.8524}
				]
			}]`))
			return
		}

		// Reverse-only response to test exact rational inversion (requested GBP -> EUR, upstream returns EUR -> GBP)
		if base == "GBP" && quotes == "EUR" {
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-04",
				"base": "EUR",
				"quote": "GBP",
				"rate": 0.8000,
				"providers": [{"key": "ECB", "rate": 0.8000}]
			}]`))
			return
		}

		// Cross-rate test: GBP -> CHF returns empty direct array (actually returns unrelated pair) -> triggers EUR pivot call
		if base == "GBP" && quotes == "CHF" {
			_, _ = w.Write([]byte(`[{"date": "2026-12-04", "base": "EUR", "quote": "USD", "rate": 1.08}]`))
			return
		}
		if base == "EUR" && quotes == "GBP,CHF" {
			_, _ = w.Write([]byte(`[
				{"date": "2026-12-04", "base": "EUR", "quote": "GBP", "rate": 0.8000, "providers": [{"key": "ECB", "rate": 0.8000}]},
				{"date": "2026-12-03", "base": "EUR", "quote": "CHF", "rate": 0.9600, "providers": [{"key": "SNB", "rate": 0.9600}]}
			]`))
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	provider, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{
		BaseURL: srv.URL,
		NowFn:   func() time.Time { return fixedNow },
	})
	require.NoError(t, err)

	// 1. Identity pair (no HTTP call)
	idRec, err := provider.FetchRate(ctx, "EUR", "EUR", fixedNow)
	require.NoError(t, err)
	assert.Equal(t, int64(1_000_000), idRec.RateMicros)
	assert.Equal(t, billing_models.FXProviderIdentity, idRec.Provider)
	assert.False(t, idRec.IsBlended)

	// 2. Blended rate with expand=providers & half-up micros rounding (0.8523456 -> 852346)
	blended, err := provider.FetchRate(ctx, "EUR", "GBP", fixedNow)
	require.NoError(t, err)
	assert.Equal(t, int64(852346), blended.RateMicros)
	assert.Equal(t, "2026-12-04", blended.EffectiveDate)
	assert.Equal(t, billing_models.FXProviderFrankfurterBlended, blended.Provider)
	assert.Equal(t, "frankfurter", blended.Source)
	assert.True(t, blended.IsBlended)
	assert.Equal(t, fx.FrankfurterRoundingRule, blended.RoundingRule)
	var attrs []billing_models.FXProviderAttribution
	require.NoError(t, json.Unmarshal([]byte(blended.AttributionJSON), &attrs))
	require.Len(t, attrs, 2)
	assert.Equal(t, "ECB", attrs[0].Key)
	assert.Equal(t, "0.8523", attrs[0].Rate)

	// 3. Official provider-specific rate (providers=ecb) + historical date
	histDate := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	ecbRec, err := provider.FetchRateWithOptions(ctx, "EUR", "GBP", histDate, billing_models.FXFetchOptions{
		ProviderFilter:  "ecb",
		ExpandProviders: true,
		Historical:      true,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(851000), ecbRec.RateMicros)
	assert.Equal(t, "2026-06-15", ecbRec.EffectiveDate)
	assert.Equal(t, billing_models.FXProviderFrankfurterECB, ecbRec.Provider)
	assert.Equal(t, "ecb", ecbRec.Source)
	assert.False(t, ecbRec.IsBlended)

	// 4. Exact rational inversion: 1 / 0.8000 = 1.250000 -> 1_250_000
	invRec, err := provider.FetchRate(ctx, "GBP", "EUR", fixedNow)
	require.NoError(t, err)
	assert.Equal(t, int64(1_250_000), invRec.RateMicros)
	assert.Contains(t, invRec.SeriesKey, ":inv")

	// 5. Exact EUR-pivot cross conversion: (0.9600 / 0.8000) = 1.200000 -> 1_200_000, older leg date preserved (2026-12-03)
	crossRec, err := provider.FetchRate(ctx, "GBP", "CHF", fixedNow)
	require.NoError(t, err)
	assert.Equal(t, int64(1_200_000), crossRec.RateMicros)
	assert.Equal(t, "2026-12-03", crossRec.EffectiveDate)
	assert.Contains(t, crossRec.SeriesKey, ":cross")

	// 6. Single-pair endpoint GET /v2/rate/EUR/GBP
	singleRec, err := provider.FetchSinglePair(ctx, "EUR", "GBP", fixedNow, billing_models.FXFetchOptions{
		ExpandProviders: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(852300), singleRec.RateMicros)
	assert.Equal(t, "2026-12-04", singleRec.EffectiveDate)
}

func TestFrankfurterProvider_CompleteAttributionProvenanceDatesExcludedAndExtraFields(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		quotes := r.URL.Query().Get("quotes")
		switch quotes {
		case "GBP":
			// Multiple providers with distinct observation dates, excluded=true, excluded=false,
			// omitted excluded, and unknown optional provenance fields ("weight", "reason").
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-04",
				"base": "EUR",
				"quote": "GBP",
				"rate": 0.8523,
				"providers": [
					{"key": "ECB",  "date": "2026-12-04", "rate": 0.8521, "excluded": false, "weight": 0.5},
					{"key": "BOE",  "date": "2026-12-03", "rate": 0.8525},
					{"key": "FRED", "date": "2026-12-02", "rate": 0.8999, "excluded": true, "reason": "outlier"}
				]
			}]`))
		case "CHF":
			// Absent providers field (e.g. pegged/minimal response)
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-04",
				"base": "EUR",
				"quote": "CHF",
				"rate": 0.9410
			}]`))
		default:
			// Explicit empty providers array
			_, _ = w.Write([]byte(`[{
				"date": "2026-12-04",
				"base": "GBP",
				"quote": "EUR",
				"rate": 1.1733,
				"providers": []
			}]`))
		}
	}))
	defer srv.Close()

	provider, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{
		BaseURL: srv.URL,
		NowFn:   func() time.Time { return fixedNow },
	})
	require.NoError(t, err)

	// 1. Complete attribution with distinct dates, excluded flags, omitted excluded, and extra fields.
	gbpRec, err := provider.FetchRate(ctx, "EUR", "GBP", fixedNow)
	require.NoError(t, err)
	assert.Equal(t, "2026-12-04", gbpRec.EffectiveDate)
	assert.True(t, gbpRec.IsBlended)

	var attrs []billing_models.FXProviderAttribution
	require.NoError(t, json.Unmarshal([]byte(gbpRec.AttributionJSON), &attrs))
	require.Len(t, attrs, 3)

	// Provider 0: ECB with date=2026-12-04, excluded=false, extra weight=0.5
	assert.Equal(t, "ECB", attrs[0].Key)
	assert.Equal(t, "2026-12-04", attrs[0].Date)
	assert.Equal(t, "0.8521", attrs[0].Rate)
	require.NotNil(t, attrs[0].Excluded)
	assert.False(t, *attrs[0].Excluded)
	assert.Equal(t, json.RawMessage(`0.5`), attrs[0].Extra["weight"])

	// Provider 1: BOE with DIFFERENT observation date=2026-12-03 and omitted excluded (nil)
	assert.Equal(t, "BOE", attrs[1].Key)
	assert.Equal(t, "2026-12-03", attrs[1].Date)
	assert.Equal(t, "0.8525", attrs[1].Rate)
	assert.Nil(t, attrs[1].Excluded)

	// Provider 2: FRED with DIFFERENT observation date=2026-12-02, excluded=true, extra reason="outlier"
	assert.Equal(t, "FRED", attrs[2].Key)
	assert.Equal(t, "2026-12-02", attrs[2].Date)
	assert.Equal(t, "0.8999", attrs[2].Rate)
	require.NotNil(t, attrs[2].Excluded)
	assert.True(t, *attrs[2].Excluded)
	assert.Equal(t, json.RawMessage(`"outlier"`), attrs[2].Extra["reason"])

	// 2. Absent providers field -> stored cleanly as "[]"
	chfRec, err := provider.FetchRate(ctx, "EUR", "CHF", fixedNow)
	require.NoError(t, err)
	assert.Equal(t, "[]", chfRec.AttributionJSON)

	// 3. Empty providers array -> stored cleanly as "[]"
	invRec, err := provider.FetchRate(ctx, "GBP", "EUR", fixedNow)
	require.NoError(t, err)
	assert.Equal(t, "[]", invRec.AttributionJSON)

	// 4. Backward compatibility with previously stored legacy attribution JSON ({"key","rate"} only).
	legacyJSON := `[{"key":"ECB","rate":"0.8523"}]`
	var legacyAttrs []billing_models.FXProviderAttribution
	require.NoError(t, json.Unmarshal([]byte(legacyJSON), &legacyAttrs))
	require.Len(t, legacyAttrs, 1)
	assert.Equal(t, "ECB", legacyAttrs[0].Key)
	assert.Equal(t, "0.8523", legacyAttrs[0].Rate)
	assert.Empty(t, legacyAttrs[0].Date)
	assert.Nil(t, legacyAttrs[0].Excluded)
	assert.Empty(t, legacyAttrs[0].Extra)
}

func TestFrankfurterProvider_FailClosedSecurityAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	t.Run("require_tls_rejects_http_url", func(t *testing.T) {
		_, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{
			BaseURL:    "http://api.frankfurter.dev",
			RequireTLS: true,
		})
		require.Error(t, err)
	})

	t.Run("redirect_rejected_fail_closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.example/v2/rates", http.StatusFound)
		}))
		defer srv.Close()
		p, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{BaseURL: srv.URL})
		require.NoError(t, err)
		_, err = p.FetchRate(ctx, "EUR", "GBP", fixedNow)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusServiceUnavailable, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeBillingFXRateUnavailable, appErr.Code)
	})

	t.Run("oversized_body_rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[` + strings.Repeat(" ", 600*1024) + `]`))
		}))
		defer srv.Close()
		p, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{BaseURL: srv.URL})
		require.NoError(t, err)
		_, err = p.FetchRate(ctx, "EUR", "GBP", fixedNow)
		require.Error(t, err)
	})

	t.Run("timeout_fails_closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(150 * time.Millisecond)
			_, _ = w.Write([]byte(`[]`))
		}))
		defer srv.Close()
		p, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{
			BaseURL: srv.URL,
			Timeout: 30 * time.Millisecond,
		})
		require.NoError(t, err)
		_, err = p.FetchRate(ctx, "EUR", "GBP", fixedNow)
		require.Error(t, err)
	})

	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"http_500", http.StatusInternalServerError, `{"error":"internal"}`},
		{"http_429_rate_limited", http.StatusTooManyRequests, `{"error":"rate limit"}`},
		{"invalid_json", http.StatusOK, `{not-json`},
		{"empty_array", http.StatusOK, `[]`},
		{"missing_currency_pair", http.StatusOK, `[{"date":"2026-12-04","base":"EUR","quote":"USD","rate":1.08}]`},
		{"zero_rate", http.StatusOK, `[{"date":"2026-12-04","base":"EUR","quote":"GBP","rate":0}]`},
		{"negative_rate", http.StatusOK, `[{"date":"2026-12-04","base":"EUR","quote":"GBP","rate":-0.85}]`},
		{"overflow_rate", http.StatusOK, `[{"date":"2026-12-04","base":"EUR","quote":"GBP","rate":999999999999999999999}]`},
		{"underflow_tiny_rate", http.StatusOK, `[{"date":"2026-12-04","base":"EUR","quote":"GBP","rate":0.00000001}]`},
		{"malformed_date", http.StatusOK, `[{"date":"12-04-2026","base":"EUR","quote":"GBP","rate":0.85}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			p, err := fx.NewFrankfurterProvider(fx.FrankfurterConfig{BaseURL: srv.URL})
			require.NoError(t, err)
			_, err = p.FetchRate(ctx, "EUR", "GBP", fixedNow)
			require.Error(t, err)
		})
	}
}
