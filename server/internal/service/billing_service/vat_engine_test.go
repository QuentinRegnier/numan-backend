package billing_service

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

func testVATProvider() *StaticVATRateProvider {
	y2024 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	y2026 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	return &StaticVATRateProvider{
		Rates: []billing_models.VATRateRecord{
			{CountryCode: "FR", RateBps: 2000, RateType: "standard", EffectiveFromMs: y2024, LegislationRef: "CGI Art. 278"},
			{CountryCode: "DE", RateBps: 1900, RateType: "standard", EffectiveFromMs: y2024, LegislationRef: "UStG §12 Abs. 1"},
			{CountryCode: "BE", RateBps: 2100, RateType: "standard", EffectiveFromMs: y2024, LegislationRef: "Code TVA BE Art. 37"},
			{CountryCode: "FI", RateBps: 2400, RateType: "standard", EffectiveFromMs: y2024, EffectiveToMs: &y2026, LegislationRef: "AVL FI 2024"},
			{CountryCode: "FI", RateBps: 2550, RateType: "standard", EffectiveFromMs: y2026, LegislationRef: "AVL FI 2026"},
			{CountryCode: "GB", RateBps: 2000, RateType: "standard", EffectiveFromMs: y2024, LegislationRef: "UK VATA 1994"},
			{CountryCode: "CH", RateBps: 810, RateType: "standard", EffectiveFromMs: y2024, LegislationRef: "CH LTVA Art. 25 (8.1%)"},
		},
	}
}

func snapshotBillingVars(t *testing.T) {
	t.Helper()
	origUK := variables.UKSalesEnabled
	origCH := variables.CHSalesEnabled
	origOSS := variables.OSSModeEnabled
	origOSSThresh := variables.EUOSSThresholdEURMinor
	origOSSAlert := variables.EUOSSAlertEURMinor
	origCHThresh := variables.CHVATThresholdCHFMinor
	origFranchise := variables.BillingFranchiseEnabled
	t.Cleanup(func() {
		variables.UKSalesEnabled = origUK
		variables.CHSalesEnabled = origCH
		variables.OSSModeEnabled = origOSS
		variables.EUOSSThresholdEURMinor = origOSSThresh
		variables.EUOSSAlertEURMinor = origOSSAlert
		variables.CHVATThresholdCHFMinor = origCHThresh
		variables.BillingFranchiseEnabled = origFranchise
	})
}

func TestIntegerArithmeticOverflowAndHalfUpRounding(t *testing.T) {
	// SafeAddInt64 & SafeSubInt64 overflow rejection
	_, err := SafeAddInt64(math.MaxInt64, 1)
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	require.Equal(t, numan_error.CodeBillingArithmeticOverflow, appErr.Code)

	_, err = SafeAddInt64(math.MinInt64, -1)
	require.Error(t, err)

	_, err = SafeSubInt64(math.MinInt64, 1)
	require.Error(t, err)

	_, err = SafeSubInt64(math.MaxInt64, -1)
	require.Error(t, err)

	// SafeMulDivHalfUp half-up deterministic cases
	v, err := SafeMulDivHalfUp(1, 1, 2)
	require.NoError(t, err)
	require.Equal(t, int64(1), v) // 0.5 -> 1

	v, err = SafeMulDivHalfUp(3, 1, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), v) // 1.5 -> 2

	v, err = SafeMulDivHalfUp(1, 1, 3)
	require.NoError(t, err)
	require.Equal(t, int64(0), v) // 0.333 -> 0

	v, err = SafeMulDivHalfUp(2, 1, 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), v) // 0.666 -> 1

	// Symmetric negative half-up for credit notes
	v, err = SafeMulDivHalfUp(-1, 1, 2)
	require.NoError(t, err)
	require.Equal(t, int64(-1), v)

	// Non-positive denominator rejection
	_, err = SafeMulDivHalfUp(100, 10, 0)
	require.Error(t, err)
	appErr, _ = numan_error.AsAppError(err)
	require.Equal(t, numan_error.CodeBillingArithmeticOverflow, appErr.Code)

	_, err = SafeMulDivHalfUp(100, 10, -5)
	require.Error(t, err)

	// Final int64 overflow rejection
	_, err = SafeMulDivHalfUp(math.MaxInt64, 2, 1)
	require.Error(t, err)
	appErr, _ = numan_error.AsAppError(err)
	require.Equal(t, numan_error.CodeBillingArithmeticOverflow, appErr.Code)

	// Intermediate product > MaxInt64 that fits in int64 after division MUST succeed cleanly via big.Int
	v, err = SafeMulDivHalfUp(math.MaxInt64, 10_000, 20_000)
	require.NoError(t, err)
	require.Equal(t, int64(4611686018427387904), v)
}

func TestSplitGrossToNetAndVAT_InvariantAndExactRounding(t *testing.T) {
	// €9.99 at 20.00% VAT: 999 * 2000 / 12000 = 166.5 -> half-up VAT = 167, Net = 832; 832 + 167 == 999
	net, vat, err := SplitGrossToNetAndVAT(999, 2000)
	require.NoError(t, err)
	require.Equal(t, int64(832), net)
	require.Equal(t, int64(167), vat)
	require.Equal(t, int64(999), net+vat)

	// €12.00 at 20.00% VAT: exact 1000 + 200 = 1200
	net, vat, err = SplitGrossToNetAndVAT(1200, 2000)
	require.NoError(t, err)
	require.Equal(t, int64(1000), net)
	require.Equal(t, int64(200), vat)

	// CHF 9.99 at 8.10% VAT: 999 * 810 / 10810 = 809190 / 10810 = 74.855... -> VAT = 75, Net = 924
	net, vat, err = SplitGrossToNetAndVAT(999, 810)
	require.NoError(t, err)
	require.Equal(t, int64(924), net)
	require.Equal(t, int64(75), vat)
	require.Equal(t, int64(999), net+vat)

	// Sweep invariant net + vat == gross across all standard EU/CH rates and cent amounts
	for _, rate := range []int64{0, 810, 1700, 1900, 2000, 2100, 2200, 2550, 2700} {
		for gross := int64(0); gross <= 10_000; gross += 37 {
			n, v, splitErr := SplitGrossToNetAndVAT(gross, rate)
			require.NoError(t, splitErr)
			require.Equal(t, gross, n+v, "net+vat must equal gross for gross=%d rate=%d", gross, rate)
			require.GreaterOrEqual(t, n, int64(0))
			require.GreaterOrEqual(t, v, int64(0))
		}
	}
}

func TestConvertToEURMinor_HistoricalFXReproducibility(t *testing.T) {
	// EUR -> EUR (1.000000)
	eur, err := ConvertToEURMinor(999, 1_000_000)
	require.NoError(t, err)
	require.Equal(t, int64(999), eur)

	// GBP 899 (£8.99) at 1.175000 EUR/GBP -> 899 * 1.175 = 1056.325 -> 1056 EUR cents
	gbpToEUR, err := ConvertToEURMinor(899, 1_175_000)
	require.NoError(t, err)
	require.Equal(t, int64(1056), gbpToEUR)

	// Re-running with historical FX micros produces bit-identical result
	gbpToEURReplay, err := ConvertToEURMinor(899, 1_175_000)
	require.NoError(t, err)
	require.Equal(t, gbpToEUR, gbpToEURReplay)

	// CHF 999 at 1.052500 EUR/CHF -> 999 * 1.0525 = 1051.4475 -> 1051 EUR cents
	chfToEUR, err := ConvertToEURMinor(999, 1_052_500)
	require.NoError(t, err)
	require.Equal(t, int64(1051), chfToEUR)

	// Overflow on huge amount * FX rate
	_, err = ConvertToEURMinor(math.MaxInt64, 2_000_000)
	require.Error(t, err)
	appErr, _ := numan_error.AsAppError(err)
	require.Equal(t, numan_error.CodeBillingArithmeticOverflow, appErr.Code)

	// Zero/negative FX rejected
	_, err = ConvertToEURMinor(1000, 0)
	require.Error(t, err)
}

func TestResolveTaxCountry_AllProofScenarios(t *testing.T) {
	t.Run("ip_and_bank_agree", func(t *testing.T) {
		res, err := ResolveTaxCountry("fr", "FR", "", "")
		require.NoError(t, err)
		require.Equal(t, "FR", res.ResolvedCountryCode)
		require.Equal(t, PolicyTwoMatchingSignalsIPBank, res.DecisionPolicy)
		require.False(t, res.RequiresThirdProof)
		require.Len(t, res.EvidenceHash, 64)

		// Determinism check
		res2, err := ResolveTaxCountry("FR", "fr", "", "")
		require.NoError(t, err)
		require.Equal(t, res.EvidenceHash, res2.EvidenceHash)
	})

	t.Run("bank_absent_precheckout_provisional_and_corroborated", func(t *testing.T) {
		res, err := ResolveTaxCountry("DE", "", "", "")
		require.NoError(t, err)
		require.Equal(t, "DE", res.ResolvedCountryCode)
		require.Equal(t, PolicyProvisionalIPOnly, res.DecisionPolicy)
		require.False(t, res.RequiresThirdProof)

		resMatch, err := ResolveTaxCountry("DE", "", "billing_address", "DE")
		require.NoError(t, err)
		require.Equal(t, "DE", resMatch.ResolvedCountryCode)
		require.Equal(t, PolicyTwoMatchingSignalsIPDeclared, resMatch.DecisionPolicy)
		require.False(t, resMatch.RequiresThirdProof)

		resConflict, err := ResolveTaxCountry("DE", "", "billing_address", "FR")
		require.NoError(t, err)
		require.Equal(t, "DE", resConflict.ResolvedCountryCode)
		require.Equal(t, PolicyProvisionalIPConflictNeedsProof, resConflict.DecisionPolicy)
		require.True(t, resConflict.RequiresThirdProof)
	})

	t.Run("ip_and_bank_disagree_without_third_proof_fails", func(t *testing.T) {
		_, err := ResolveTaxCountry("FR", "DE", "", "")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		require.Equal(t, numan_error.CodeBillingCountryProofRequired, appErr.Code)
	})

	t.Run("ip_and_bank_disagree_tiebreak_to_ip_or_bank", func(t *testing.T) {
		resIP, err := ResolveTaxCountry("FR", "DE", "billing_address", "FR")
		require.NoError(t, err)
		require.Equal(t, "FR", resIP.ResolvedCountryCode)
		require.Equal(t, PolicyThirdProofTiebreakIP, resIP.DecisionPolicy)
		require.False(t, resIP.RequiresThirdProof)

		resBank, err := ResolveTaxCountry("FR", "DE", "billing_address", "DE")
		require.NoError(t, err)
		require.Equal(t, "DE", resBank.ResolvedCountryCode)
		require.Equal(t, PolicyThirdProofTiebreakBank, resBank.DecisionPolicy)
		require.False(t, resBank.RequiresThirdProof)
	})

	t.Run("three_way_conflict_fails_closed", func(t *testing.T) {
		_, err := ResolveTaxCountry("FR", "DE", "billing_address", "BE")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		require.Equal(t, numan_error.CodeBillingCountryProofRequired, appErr.Code)
	})
}

func TestCalculateTax_EUOSSBoundariesAndAlert(t *testing.T) {
	snapshotBillingVars(t)
	variables.BillingFranchiseEnabled = true
	variables.OSSModeEnabled = false
	variables.EUOSSAlertEURMinor = 800_000       // €8,000.00
	variables.EUOSSThresholdEURMinor = 1_000_000 // €10,000.00

	provider := testVATProvider()
	nowMs := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	ctx := context.Background()

	// Alert boundary: 799999 (€7,999.99) -> AlertTriggered == false
	resBelowAlert, err := CalculateTax(ctx, TaxContext{
		CountryCode:                    "DE",
		Currency:                       billing_models.CurrencyEUR,
		GrossMinor:                     999,
		FXRateMicros:                   FXRateMicrosScale,
		EURCrossBorderCurrentYearMinor: 799_999,
		EURCrossBorderPrevYearMinor:    0,
		VATRateProvider:                provider,
		NowMs:                          nowMs,
	})
	require.NoError(t, err)
	require.False(t, resBelowAlert.AlertTriggered)
	require.False(t, resBelowAlert.ThresholdCrossed)
	require.False(t, resBelowAlert.OSSApplied)
	require.True(t, resBelowAlert.FranchiseApplied)
	require.Equal(t, int64(0), resBelowAlert.VATRateBps)
	require.Equal(t, LegalMentionFRFranchise, resBelowAlert.LegalMention)

	// Alert boundary: 800000 (€8,000.00) -> AlertTriggered == true, ThresholdCrossed == false
	resAtAlert, err := CalculateTax(ctx, TaxContext{
		CountryCode:                    "DE",
		Currency:                       billing_models.CurrencyEUR,
		GrossMinor:                     999,
		FXRateMicros:                   FXRateMicrosScale,
		EURCrossBorderCurrentYearMinor: 800_000,
		EURCrossBorderPrevYearMinor:    0,
		VATRateProvider:                provider,
		NowMs:                          nowMs,
	})
	require.NoError(t, err)
	require.True(t, resAtAlert.AlertTriggered)
	require.False(t, resAtAlert.ThresholdCrossed)
	require.False(t, resAtAlert.OSSApplied)

	// OSS threshold boundary: 999999 (€9,999.99) + €9.99 crosses €10,000.00 -> EU VAT Directive Art. 59c(4)
	// requires destination VAT (OSS) ON the threshold-crossing transaction itself.
	res999999, err := CalculateTax(ctx, TaxContext{
		CountryCode:                    "DE",
		Currency:                       billing_models.CurrencyEUR,
		GrossMinor:                     999,
		FXRateMicros:                   FXRateMicrosScale,
		EURCrossBorderCurrentYearMinor: 999_999,
		EURCrossBorderPrevYearMinor:    0,
		VATRateProvider:                provider,
		NowMs:                          nowMs,
	})
	require.NoError(t, err)
	require.True(t, res999999.AlertTriggered)
	require.False(t, res999999.ThresholdCrossed)
	require.True(t, res999999.ProjectedCrossesThreshold)
	require.True(t, res999999.OSSApplied)
	require.False(t, res999999.FranchiseApplied)
	require.Equal(t, int64(1900), res999999.VATRateBps)

	// Strictly below threshold even after adding this sale (€9,900.00 + €9.99 = €9,909.99 < €10,000.00) -> Franchise still applies.
	resBelowCrossing, err := CalculateTax(ctx, TaxContext{
		CountryCode:                    "DE",
		Currency:                       billing_models.CurrencyEUR,
		GrossMinor:                     999,
		FXRateMicros:                   FXRateMicrosScale,
		EURCrossBorderCurrentYearMinor: 990_000,
		EURCrossBorderPrevYearMinor:    0,
		VATRateProvider:                provider,
		NowMs:                          nowMs,
	})
	require.NoError(t, err)
	require.True(t, resBelowCrossing.AlertTriggered)
	require.False(t, resBelowCrossing.ThresholdCrossed)
	require.False(t, resBelowCrossing.ProjectedCrossesThreshold)
	require.False(t, resBelowCrossing.OSSApplied)
	require.True(t, resBelowCrossing.FranchiseApplied)

	// OSS threshold boundary: 1000000 (€10,000.00) -> ThresholdCrossed == true, DE 19% destination VAT + OSS mention
	res1000000, err := CalculateTax(ctx, TaxContext{
		CountryCode:                    "DE",
		Currency:                       billing_models.CurrencyEUR,
		GrossMinor:                     1190,
		FXRateMicros:                   FXRateMicrosScale,
		EURCrossBorderCurrentYearMinor: 1_000_000,
		EURCrossBorderPrevYearMinor:    0,
		VATRateProvider:                provider,
		NowMs:                          nowMs,
	})
	require.NoError(t, err)
	require.True(t, res1000000.AlertTriggered)
	require.True(t, res1000000.ThresholdCrossed)
	require.True(t, res1000000.OSSApplied)
	require.False(t, res1000000.FranchiseApplied)
	require.Equal(t, int64(1900), res1000000.VATRateBps)
	require.Equal(t, int64(1000), res1000000.NetMinor)
	require.Equal(t, int64(190), res1000000.VATMinor)
	require.Equal(t, LegalMentionEUOSS, res1000000.LegalMention)

	// Previous calendar year >= €10,000 ALSO triggers OSS even when current year is 0
	resPrevYear, err := CalculateTax(ctx, TaxContext{
		CountryCode:                    "BE",
		Currency:                       billing_models.CurrencyEUR,
		GrossMinor:                     1210,
		FXRateMicros:                   FXRateMicrosScale,
		EURCrossBorderCurrentYearMinor: 0,
		EURCrossBorderPrevYearMinor:    1_000_000,
		VATRateProvider:                provider,
		NowMs:                          nowMs,
	})
	require.NoError(t, err)
	require.True(t, resPrevYear.OSSApplied)
	require.Equal(t, int64(2100), resPrevYear.VATRateBps)
	require.Equal(t, int64(1000), resPrevYear.NetMinor)
	require.Equal(t, int64(210), resPrevYear.VATMinor)
}

func TestCalculateTax_FranceUKCHAndUnsupportedCountries(t *testing.T) {
	snapshotBillingVars(t)
	provider := testVATProvider()
	nowMs := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	ctx := context.Background()

	// France with franchise enabled & OSS inactive -> 0% Art. 293 B CGI
	variables.BillingFranchiseEnabled = true
	variables.OSSModeEnabled = false
	frFranchise, err := CalculateTax(ctx, TaxContext{
		CountryCode:     "FR",
		Currency:        billing_models.CurrencyEUR,
		GrossMinor:      999,
		FXRateMicros:    FXRateMicrosScale,
		VATRateProvider: provider,
		NowMs:           nowMs,
	})
	require.NoError(t, err)
	require.True(t, frFranchise.FranchiseApplied)
	require.Equal(t, int64(0), frFranchise.VATRateBps)
	require.Equal(t, int64(999), frFranchise.NetMinor)
	require.Equal(t, LegalMentionFRFranchise, frFranchise.LegalMention)

	// France with franchise disabled -> 20% FR standard VAT
	variables.BillingFranchiseEnabled = false
	frStd, err := CalculateTax(ctx, TaxContext{
		CountryCode:     "FR",
		Currency:        billing_models.CurrencyEUR,
		GrossMinor:      1200,
		FXRateMicros:    FXRateMicrosScale,
		VATRateProvider: provider,
		NowMs:           nowMs,
	})
	require.NoError(t, err)
	require.False(t, frStd.FranchiseApplied)
	require.Equal(t, int64(2000), frStd.VATRateBps)
	require.Equal(t, int64(1000), frStd.NetMinor)
	require.Equal(t, int64(200), frStd.VATMinor)

	// UK disabled -> 403 CodeBillingCountryNotSupported
	variables.UKSalesEnabled = false
	_, err = CalculateTax(ctx, TaxContext{
		CountryCode:     "GB",
		Currency:        billing_models.CurrencyGBP,
		GrossMinor:      899,
		FXRateMicros:    1_175_000,
		VATRateProvider: provider,
		NowMs:           nowMs,
	})
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	require.Equal(t, 403, appErr.HTTPStatus)
	require.Equal(t, numan_error.CodeBillingCountryNotSupported, appErr.Code)

	// UK enabled -> 20% UK VAT
	variables.UKSalesEnabled = true
	ukRes, err := CalculateTax(ctx, TaxContext{
		CountryCode:     "GB",
		Currency:        billing_models.CurrencyGBP,
		GrossMinor:      1200,
		FXRateMicros:    1_175_000,
		VATRateProvider: provider,
		NowMs:           nowMs,
	})
	require.NoError(t, err)
	require.Equal(t, int64(2000), ukRes.VATRateBps)
	require.Equal(t, int64(1000), ukRes.NetMinor)
	require.Equal(t, int64(200), ukRes.VATMinor)
	require.Equal(t, int64(1175), ukRes.EURNetMinor)

	// CH disabled -> 403 CodeBillingCountryNotSupported
	variables.CHSalesEnabled = false
	_, err = CalculateTax(ctx, TaxContext{
		CountryCode:     "CH",
		Currency:        billing_models.CurrencyCHF,
		GrossMinor:      999,
		FXRateMicros:    1_050_000,
		VATRateProvider: provider,
		NowMs:           nowMs,
	})
	require.Error(t, err)
	appErr, _ = numan_error.AsAppError(err)
	require.Equal(t, 403, appErr.HTTPStatus)
	require.Equal(t, numan_error.CodeBillingCountryNotSupported, appErr.Code)

	// CH enabled below CHF 100,000 -> 0% export exempt
	variables.CHSalesEnabled = true
	variables.CHVATThresholdCHFMinor = 10_000_000
	chBelow, err := CalculateTax(ctx, TaxContext{
		CountryCode:                   "CH",
		Currency:                      billing_models.CurrencyCHF,
		GrossMinor:                    999,
		FXRateMicros:                  1_050_000,
		CHTurnoverCurrentYearCHFMinor: 9_999_999,
		VATRateProvider:               provider,
		NowMs:                         nowMs,
	})
	require.NoError(t, err)
	require.True(t, chBelow.CHExemptApplied)
	require.Equal(t, int64(0), chBelow.VATRateBps)
	require.Equal(t, FiscalTreatmentCHBelowThreshold, chBelow.FiscalTreatmentCode)

	// CH enabled at/above CHF 100,000 -> 8.1% (810 bps) Swiss VAT
	chAbove, err := CalculateTax(ctx, TaxContext{
		CountryCode:                   "CH",
		Currency:                      billing_models.CurrencyCHF,
		GrossMinor:                    1081,
		FXRateMicros:                  1_050_000,
		CHTurnoverCurrentYearCHFMinor: 10_000_000,
		VATRateProvider:               provider,
		NowMs:                         nowMs,
	})
	require.NoError(t, err)
	require.False(t, chAbove.CHExemptApplied)
	require.Equal(t, int64(810), chAbove.VATRateBps)
	require.Equal(t, int64(1000), chAbove.NetMinor)
	require.Equal(t, int64(81), chAbove.VATMinor)
	require.Equal(t, int64(1050), chAbove.EURNetMinor)

	// Unsupported country (US) -> 403 CodeBillingCountryNotSupported
	_, err = CalculateTax(ctx, TaxContext{
		CountryCode:     "US",
		Currency:        billing_models.CurrencyEUR,
		GrossMinor:      999,
		FXRateMicros:    FXRateMicrosScale,
		VATRateProvider: provider,
		NowMs:           nowMs,
	})
	require.Error(t, err)
	appErr, _ = numan_error.AsAppError(err)
	require.Equal(t, 403, appErr.HTTPStatus)
	require.Equal(t, numan_error.CodeBillingCountryNotSupported, appErr.Code)
}

func TestCalculateTax_VersionedVATRateEffectiveDates(t *testing.T) {
	snapshotBillingVars(t)
	variables.OSSModeEnabled = true
	provider := testVATProvider()
	ctx := context.Background()

	// Finland in 2025 -> 24.00% (2400 bps)
	res2025, err := CalculateTax(ctx, TaxContext{
		CountryCode:     "FI",
		Currency:        billing_models.CurrencyEUR,
		GrossMinor:      1240,
		FXRateMicros:    FXRateMicrosScale,
		VATRateProvider: provider,
		NowMs:           time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC).UnixMilli(),
	})
	require.NoError(t, err)
	require.Equal(t, int64(2400), res2025.VATRateBps)
	require.Equal(t, int64(1000), res2025.NetMinor)
	require.Equal(t, int64(240), res2025.VATMinor)
	require.Equal(t, "AVL FI 2024", res2025.LegislationRef)

	// Finland on/after 2026-01-01 -> 25.50% (2550 bps)
	res2026, err := CalculateTax(ctx, TaxContext{
		CountryCode:     "FI",
		Currency:        billing_models.CurrencyEUR,
		GrossMinor:      1255,
		FXRateMicros:    FXRateMicrosScale,
		VATRateProvider: provider,
		NowMs:           time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(),
	})
	require.NoError(t, err)
	require.Equal(t, int64(2550), res2026.VATRateBps)
	require.Equal(t, int64(1000), res2026.NetMinor)
	require.Equal(t, int64(255), res2026.VATMinor)
	require.Equal(t, "AVL FI 2026", res2026.LegislationRef)

	// Verify EU-27 count is exact and GB/CH are excluded
	require.Len(t, eu27MemberStates, 27)
	require.True(t, IsEUMemberState("FR"))
	require.True(t, IsEUMemberState("de"))
	require.False(t, IsEUMemberState("GB"))
	require.False(t, IsEUMemberState("CH"))
}
