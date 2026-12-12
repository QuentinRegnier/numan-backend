package billing_service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const (
	// VATBasisPointsScale represents 100.00% in basis points (10000 bps = 100%).
	VATBasisPointsScale int64 = 10_000
	// FXRateMicrosScale represents 1.000000 in fixed-point integer micros.
	FXRateMicrosScale int64 = 1_000_000

	// Statutory legal mentions for invoices and quotes.
	LegalMentionFRFranchise      = "TVA non applicable, art. 293 B du CGI"
	LegalMentionEUOSS            = "TVA UE - Guichet unique OSS (art. 298 sexdecies F CGI)"
	LegalMentionFRStandard       = "TVA francaise applicable (art. 256 CGI)"
	LegalMentionCHBelowThreshold = "Exportation hors UE - exoneration de TVA (chiffre d'affaires suisse inferieur au seuil de 100 000 CHF)"
	LegalMentionCHStandard       = "TVA suisse applicable (LTVA)"
	LegalMentionUKStandard       = "UK VAT applicable (VATA 1994)"

	// Country proof decision policies (EU Council Implementing Regulation 282/2011 Art. 24b).
	// Note: two-signal policies are recorded explicitly in audit trails and remain subject to legal/compliance validation.
	PolicyTwoMatchingSignalsIPBank        = "two_matching_signals_ip_bank"
	PolicyTwoMatchingSignalsIPDeclared    = "two_matching_signals_ip_declared"
	PolicyProvisionalIPOnly               = "provisional_ip_only"
	PolicyProvisionalIPConflictNeedsProof = "provisional_ip_conflict_needs_third_proof"
	PolicyThirdProofTiebreakIP            = "third_proof_tiebreak_ip"
	PolicyThirdProofTiebreakBank          = "third_proof_tiebreak_bank"

	// Fiscal treatment classification codes for audit/accounting exports.
	FiscalTreatmentFRFranchise293B     = "FR_FRANCHISE_293B"
	FiscalTreatmentFRDomesticStandard  = "FR_DOMESTIC_STANDARD"
	FiscalTreatmentEUOriginFRFranchise = "EU_ORIGIN_FR_FRANCHISE_293B"
	FiscalTreatmentEUOriginFRStandard  = "EU_ORIGIN_FR_STANDARD"
	FiscalTreatmentEUOSSDestination    = "EU_OSS_DESTINATION"
	FiscalTreatmentUKVATStandard       = "UK_VAT_STANDARD"
	FiscalTreatmentCHBelowThreshold    = "CH_BELOW_THRESHOLD_EXEMPT"
	FiscalTreatmentCHVATStandard       = "CH_VAT_STANDARD"

	// Default VAT rate type used for digital B2C services.
	VATRateTypeStandard = "standard"
)

// eu27MemberStates contains the exact 27 EU member states (ISO-3166-1 alpha-2).
// Neither GB (United Kingdom) nor CH (Switzerland) is an EU member state.
var eu27MemberStates = map[string]bool{
	"AT": true, "BE": true, "BG": true, "HR": true, "CY": true,
	"CZ": true, "DK": true, "EE": true, "FI": true, "FR": true,
	"DE": true, "GR": true, "HU": true, "IE": true, "IT": true,
	"LV": true, "LT": true, "LU": true, "MT": true, "NL": true,
	"PL": true, "PT": true, "RO": true, "SK": true, "SI": true,
	"ES": true, "SE": true,
}

// IsEUMemberState reports whether `countryCode` is one of the 27 European Union member states.
func IsEUMemberState(countryCode string) bool {
	return eu27MemberStates[strings.ToUpper(strings.TrimSpace(countryCode))]
}

// SafeAddInt64 performs overflow-checked int64 addition.
func SafeAddInt64(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeBillingArithmeticOverflow,
			"Integer addition overflow in monetary calculation.",
			nil,
		)
	}
	return a + b, nil
}

// SafeSubInt64 performs overflow-checked int64 subtraction.
func SafeSubInt64(a, b int64) (int64, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeBillingArithmeticOverflow,
			"Integer subtraction overflow in monetary calculation.",
			nil,
		)
	}
	return a - b, nil
}

// SafeMulDivHalfUp computes round_half_up((a * mul) / div) using exact arbitrary-precision big.Int
// intermediate arithmetic and strict int64 bounds checking. Zero floating-point arithmetic is used.
// Rejects non-positive denominators and int64 overflow with CodeBillingArithmeticOverflow.
func SafeMulDivHalfUp(a, mul, div int64) (int64, error) {
	if div <= 0 {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeBillingArithmeticOverflow,
			"Non-positive denominator in monetary calculation.",
			nil,
		)
	}

	prod := new(big.Int).Mul(big.NewInt(a), big.NewInt(mul))
	neg := prod.Sign() < 0
	if neg {
		prod.Neg(prod)
	}

	divisor := big.NewInt(div)
	q, r := new(big.Int).QuoRem(prod, divisor, new(big.Int))

	// Half-up rounding (symmetric half-away-from-zero for negative credit-note amounts):
	// increment |q| whenever 2*r >= div.
	twiceRem := new(big.Int).Lsh(r, 1)
	if twiceRem.Cmp(divisor) >= 0 {
		q.Add(q, big.NewInt(1))
	}

	if neg {
		q.Neg(q)
	}

	if !q.IsInt64() {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeBillingArithmeticOverflow,
			"Integer overflow in monetary multiply-divide calculation.",
			nil,
		)
	}
	return q.Int64(), nil
}

// SplitGrossToNetAndVAT splits a tax-inclusive gross amount in integer minor units into
// exact integer (netMinor, vatMinor) using deterministic half-up rounding on VAT.
// Invariant: netMinor + vatMinor == grossMinor ALWAYS holds.
func SplitGrossToNetAndVAT(grossMinor, rateBps int64) (netMinor, vatMinor int64, err error) {
	if grossMinor < 0 {
		return 0, 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Gross amount must be non-negative.", nil)
	}
	if rateBps < 0 || rateBps > VATBasisPointsScale {
		return 0, 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "VAT rate basis points must be between 0 and 10000.", nil)
	}
	if rateBps == 0 || grossMinor == 0 {
		return grossMinor, 0, nil
	}

	denom, err := SafeAddInt64(VATBasisPointsScale, rateBps)
	if err != nil {
		return 0, 0, err
	}

	vatMinor, err = SafeMulDivHalfUp(grossMinor, rateBps, denom)
	if err != nil {
		return 0, 0, err
	}

	netMinor, err = SafeSubInt64(grossMinor, vatMinor)
	if err != nil {
		return 0, 0, err
	}
	return netMinor, vatMinor, nil
}

// ConvertToEURMinor converts an integer minor-unit amount into EUR minor units using
// integer fixed-point micros (1_000_000 = 1.000000 EUR per 1 unit of source currency)
// with deterministic half-up rounding and overflow protection.
func ConvertToEURMinor(amountMinor, fxRateMicros int64) (int64, error) {
	if fxRateMicros <= 0 {
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "FX rate micros must be strictly positive.", nil)
	}
	return SafeMulDivHalfUp(amountMinor, fxRateMicros, FXRateMicrosScale)
}

// ConvertEURToCHFMinor converts an integer EUR minor-unit amount into CHF minor units using
// integer fixed-point FX micros (zero float64, deterministic half-up rounding, fail-closed on non-positive rates).
//   - When rateIsCHFToEUR is true: fxRateMicros is EUR per 1 CHF (e.g. 1_065_000 for 1 CHF = 1.065000 EUR).
//   - When rateIsCHFToEUR is false: fxRateMicros is CHF per 1 EUR (e.g. 938_967 for 1 EUR = 0.938967 CHF).
func ConvertEURToCHFMinor(eurMinor, fxRateMicros int64, rateIsCHFToEUR bool) (int64, error) {
	if fxRateMicros <= 0 {
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "CHF/EUR FX rate micros must be strictly positive.", nil)
	}
	if rateIsCHFToEUR {
		return SafeMulDivHalfUp(eurMinor, FXRateMicrosScale, fxRateMicros)
	}
	return SafeMulDivHalfUp(eurMinor, fxRateMicros, FXRateMicrosScale)
}

// CountryProofResolution captures the deterministic tax jurisdiction resolution and its audit evidence hash.
type CountryProofResolution struct {
	IPCountryCode         string
	BankCountryCode       string
	ThirdProofType        string
	ThirdProofCountryCode string
	ResolvedCountryCode   string
	DecisionPolicy        string
	EvidenceHash          string
	RequiresThirdProof    bool
}

// ResolveTaxCountry resolves a customer's tax jurisdiction under EU Council Implementing Regulation 282/2011 Art. 24b
// (two non-contradictory independent pieces of evidence) with deterministic SHA-256 evidence hashing.
//
// Policy rules:
//   - If ipCountry and bankCountry are both present and equal -> resolved to ipCountry (two_matching_signals_ip_bank;
//     documented as subject to legal/compliance validation).
//   - If bankCountry is absent (e.g. pre-checkout quote before bank selection):
//   - If thirdProofCountry matches ipCountry -> resolved to ipCountry (two_matching_signals_ip_declared).
//   - If thirdProofCountry is absent -> provisional ipCountry (provisional_ip_only).
//   - If thirdProofCountry conflicts with ipCountry -> provisional ipCountry with RequiresThirdProof = true.
//   - If ipCountry and bankCountry disagree -> thirdProofCountry is mandatory (CodeBillingCountryProofRequired if absent);
//     if thirdProofCountry matches either ipCountry or bankCountry, resolve to the corroborated country;
//     if all three disagree, fail closed with CodeBillingCountryProofRequired.
func ResolveTaxCountry(ipCountry, bankCountry, thirdProofType, thirdProofCountry string) (CountryProofResolution, error) {
	ip := strings.ToUpper(strings.TrimSpace(ipCountry))
	bank := strings.ToUpper(strings.TrimSpace(bankCountry))
	tType := strings.ToLower(strings.TrimSpace(thirdProofType))
	tCountry := strings.ToUpper(strings.TrimSpace(thirdProofCountry))

	if !billing_models.IsValidISO2Country(ip) {
		return CountryProofResolution{}, numan_error.NewBadRequest(
			numan_error.CodeBillingCountryProofRequired,
			"Valid ISO-3166-1 alpha-2 IP country code is required.",
			nil,
		)
	}
	if bank != "" && !billing_models.IsValidISO2Country(bank) {
		return CountryProofResolution{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Bank country code must be ISO-3166-1 alpha-2.",
			nil,
		)
	}
	if tCountry != "" {
		if !billing_models.IsValidISO2Country(tCountry) {
			return CountryProofResolution{}, numan_error.NewBadRequest(
				numan_error.CodeInvalidPayload,
				"Third proof country code must be ISO-3166-1 alpha-2.",
				nil,
			)
		}
		if tType == "" {
			return CountryProofResolution{}, numan_error.NewBadRequest(
				numan_error.CodeInvalidPayload,
				"Third proof type is required when third proof country is provided.",
				nil,
			)
		}
	}

	res := CountryProofResolution{
		IPCountryCode:         ip,
		BankCountryCode:       bank,
		ThirdProofType:        tType,
		ThirdProofCountryCode: tCountry,
	}

	switch {
	case bank == "":
		// Pre-checkout quote path before bank/IBAN country is known.
		if tCountry == "" {
			res.ResolvedCountryCode = ip
			res.DecisionPolicy = PolicyProvisionalIPOnly
			res.RequiresThirdProof = false
		} else if tCountry == ip {
			res.ResolvedCountryCode = ip
			res.DecisionPolicy = PolicyTwoMatchingSignalsIPDeclared
			res.RequiresThirdProof = false
		} else {
			res.ResolvedCountryCode = ip
			res.DecisionPolicy = PolicyProvisionalIPConflictNeedsProof
			res.RequiresThirdProof = true
		}

	case ip == bank:
		// Two non-contradictory independent pieces of evidence agree (IP + bank country).
		res.ResolvedCountryCode = ip
		res.DecisionPolicy = PolicyTwoMatchingSignalsIPBank
		res.RequiresThirdProof = false

	default:
		// ip != bank: statutory conflict requires a third corroborating piece of evidence.
		if tCountry == "" {
			return CountryProofResolution{}, numan_error.NewBadRequest(
				numan_error.CodeBillingCountryProofRequired,
				"IP country and bank country disagree; a third country proof is required.",
				nil,
			)
		}
		if tCountry == ip {
			res.ResolvedCountryCode = ip
			res.DecisionPolicy = PolicyThirdProofTiebreakIP
			res.RequiresThirdProof = false
		} else if tCountry == bank {
			res.ResolvedCountryCode = bank
			res.DecisionPolicy = PolicyThirdProofTiebreakBank
			res.RequiresThirdProof = false
		} else {
			return CountryProofResolution{}, numan_error.NewBadRequest(
				numan_error.CodeBillingCountryProofRequired,
				"All three country proofs disagree; tax jurisdiction cannot be resolved.",
				nil,
			)
		}
	}

	res.EvidenceHash = computeCountryProofHash(res)
	return res, nil
}

func computeCountryProofHash(res CountryProofResolution) string {
	canonical := fmt.Sprintf(
		"v1|ip=%s|bank=%s|third_type=%s|third_country=%s|resolved=%s|policy=%s",
		res.IPCountryCode,
		res.BankCountryCode,
		res.ThirdProofType,
		res.ThirdProofCountryCode,
		res.ResolvedCountryCode,
		res.DecisionPolicy,
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// VATRateProvider retrieves a versioned VAT rate effective at a specific UTC Unix millisecond timestamp.
type VATRateProvider interface {
	GetEffectiveVATRate(ctx context.Context, countryCode, rateType string, atMs int64) (billing_models.VATRateRecord, error)
}

// StaticVATRateProvider is an in-memory versioned VATRateProvider intended for unit testing
// and deterministic replays over historical VAT rate snapshots.
type StaticVATRateProvider struct {
	Rates []billing_models.VATRateRecord
}

// GetEffectiveVATRate selects the active VATRateRecord for (countryCode, rateType) at `atMs`.
// If multiple records cover `atMs`, the record with the most recent EffectiveFromMs wins.
func (p *StaticVATRateProvider) GetEffectiveVATRate(_ context.Context, countryCode, rateType string, atMs int64) (billing_models.VATRateRecord, error) {
	cc := strings.ToUpper(strings.TrimSpace(countryCode))
	rt := strings.ToLower(strings.TrimSpace(rateType))

	var matched *billing_models.VATRateRecord
	for i := range p.Rates {
		rec := p.Rates[i]
		if strings.ToUpper(strings.TrimSpace(rec.CountryCode)) != cc {
			continue
		}
		if strings.ToLower(strings.TrimSpace(rec.RateType)) != rt {
			continue
		}
		if atMs < rec.EffectiveFromMs {
			continue
		}
		if rec.EffectiveToMs != nil && atMs >= *rec.EffectiveToMs {
			continue
		}
		if matched == nil || rec.EffectiveFromMs > matched.EffectiveFromMs {
			copyRec := rec
			matched = &copyRec
		}
	}

	if matched == nil {
		return billing_models.VATRateRecord{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			fmt.Sprintf("No effective %s VAT rate found for country %s.", rt, cc),
			nil,
		)
	}
	return *matched, nil
}

// TaxContext holds all inputs required to compute deterministic EU/FR/UK/CH VAT & FX amounts.
type TaxContext struct {
	CountryCode                    string
	Currency                       string
	GrossMinor                     int64
	FXRateMicros                   int64
	EURCrossBorderCurrentYearMinor int64
	EURCrossBorderPrevYearMinor    int64
	CHTurnoverCurrentYearCHFMinor  int64
	VATRateProvider                VATRateProvider
	NowMs                          int64
}

// TaxResult holds the complete deterministic integer tax breakdown and compliance metadata.
type TaxResult struct {
	CountryCode               string
	Currency                  string
	NetMinor                  int64
	VATMinor                  int64
	GrossMinor                int64
	VATRateBps                int64
	FXRateMicros              int64
	EURNetMinor               int64
	OSSApplied                bool
	FranchiseApplied          bool
	CHExemptApplied           bool
	AlertTriggered            bool
	ThresholdCrossed          bool
	ProjectedCrossesThreshold bool
	LegalMention              string
	LegislationRef            string
	FiscalTreatmentCode       string
}

// CalculateTax computes exact integer Net/VAT/Gross, EUR net conversion, and statutory legal mentions
// for France, EU-27 (OSS & €10k/€8k rolling calendar-year thresholds), United Kingdom, and Switzerland.
func CalculateTax(ctx context.Context, tc TaxContext) (TaxResult, error) {
	country := strings.ToUpper(strings.TrimSpace(tc.CountryCode))
	currency := strings.ToUpper(strings.TrimSpace(tc.Currency))

	if !billing_models.IsValidISO2Country(country) {
		return TaxResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "CountryCode must be ISO-3166-1 alpha-2.", nil)
	}
	if !billing_models.IsSupportedCurrency(currency) {
		return TaxResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}
	if tc.GrossMinor < 0 {
		return TaxResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "GrossMinor must be non-negative.", nil)
	}
	if tc.FXRateMicros <= 0 {
		return TaxResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "FXRateMicros must be strictly positive.", nil)
	}
	if tc.NowMs <= 0 {
		return TaxResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "NowMs must be positive Unix milliseconds.", nil)
	}
	if tc.EURCrossBorderCurrentYearMinor < 0 || tc.EURCrossBorderPrevYearMinor < 0 || tc.CHTurnoverCurrentYearCHFMinor < 0 {
		return TaxResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Cumulative turnover figures cannot be negative.", nil)
	}

	// Snapshot dynamic configuration variables thread-safely once for consistent evaluation.
	taxCfg := variables.GetBillingTaxConfig()
	ukEnabled := taxCfg.UKSalesEnabled
	chEnabled := taxCfg.CHSalesEnabled
	ossForced := taxCfg.OSSModeEnabled
	ossThreshold := taxCfg.EUOSSThresholdEURMinor
	ossAlert := taxCfg.EUOSSAlertEURMinor
	chThreshold := taxCfg.CHVATThresholdCHFMinor
	franchiseEnabled := taxCfg.FranchiseEnabled

	alertTriggered := tc.EURCrossBorderCurrentYearMinor >= ossAlert || tc.EURCrossBorderPrevYearMinor >= ossAlert
	thresholdCrossed := ossForced || tc.EURCrossBorderCurrentYearMinor >= ossThreshold || tc.EURCrossBorderPrevYearMinor >= ossThreshold

	lookupRate := func(rateCountry string) (billing_models.VATRateRecord, error) {
		if tc.VATRateProvider == nil {
			return billing_models.VATRateRecord{}, numan_error.NewInternal(numan_error.New("vat rate provider is nil"))
		}
		return tc.VATRateProvider.GetEffectiveVATRate(ctx, rateCountry, VATRateTypeStandard, tc.NowMs)
	}

	buildResult := func(
		rateBps int64,
		ossApplied bool,
		franchiseApplied bool,
		chExempt bool,
		legalMention string,
		legislationRef string,
		treatmentCode string,
	) (TaxResult, error) {
		netMinor, vatMinor, err := SplitGrossToNetAndVAT(tc.GrossMinor, rateBps)
		if err != nil {
			return TaxResult{}, err
		}
		eurNetMinor, err := ConvertToEURMinor(netMinor, tc.FXRateMicros)
		if err != nil {
			return TaxResult{}, err
		}

		projectedCrosses := thresholdCrossed
		if IsEUMemberState(country) && country != "FR" {
			projectedTotal, addErr := SafeAddInt64(tc.EURCrossBorderCurrentYearMinor, eurNetMinor)
			if addErr != nil {
				return TaxResult{}, addErr
			}
			if projectedTotal >= ossThreshold {
				projectedCrosses = true
			}
		}

		return TaxResult{
			CountryCode:               country,
			Currency:                  currency,
			NetMinor:                  netMinor,
			VATMinor:                  vatMinor,
			GrossMinor:                tc.GrossMinor,
			VATRateBps:                rateBps,
			FXRateMicros:              tc.FXRateMicros,
			EURNetMinor:               eurNetMinor,
			OSSApplied:                ossApplied,
			FranchiseApplied:          franchiseApplied,
			CHExemptApplied:           chExempt,
			AlertTriggered:            alertTriggered,
			ThresholdCrossed:          thresholdCrossed,
			ProjectedCrossesThreshold: projectedCrosses,
			LegalMention:              legalMention,
			LegislationRef:            legislationRef,
			FiscalTreatmentCode:       treatmentCode,
		}, nil
	}

	// 1. United Kingdom (non-EU, dynamic feature flag gate).
	if country == "GB" {
		if !ukEnabled {
			return TaxResult{}, numan_error.NewForbidden(
				numan_error.CodeBillingCountryNotSupported,
				"Sales to the United Kingdom are currently disabled.",
				nil,
			)
		}
		rateRec, err := lookupRate("GB")
		if err != nil {
			return TaxResult{}, err
		}
		return buildResult(
			rateRec.RateBps,
			false,
			false,
			false,
			LegalMentionUKStandard,
			rateRec.LegislationRef,
			FiscalTreatmentUKVATStandard,
		)
	}

	// 2. Switzerland (non-EU, dynamic feature flag gate + CHF 100,000 turnover threshold).
	if country == "CH" {
		if !chEnabled {
			return TaxResult{}, numan_error.NewForbidden(
				numan_error.CodeBillingCountryNotSupported,
				"Sales to Switzerland are currently disabled.",
				nil,
			)
		}
		if tc.CHTurnoverCurrentYearCHFMinor < chThreshold {
			return buildResult(
				0,
				false,
				false,
				true,
				LegalMentionCHBelowThreshold,
				"LTVA Art. 10 al. 2 let. a (below CHF 100,000 threshold)",
				FiscalTreatmentCHBelowThreshold,
			)
		}
		rateRec, err := lookupRate("CH")
		if err != nil {
			return TaxResult{}, err
		}
		return buildResult(
			rateRec.RateBps,
			false,
			false,
			false,
			LegalMentionCHStandard,
			rateRec.LegislationRef,
			FiscalTreatmentCHVATStandard,
		)
	}

	// 3. France (seller establishment country).
	if country == "FR" {
		if franchiseEnabled && !thresholdCrossed {
			return buildResult(
				0,
				false,
				true,
				false,
				LegalMentionFRFranchise,
				"CGI Art. 293 B",
				FiscalTreatmentFRFranchise293B,
			)
		}
		rateRec, err := lookupRate("FR")
		if err != nil {
			return TaxResult{}, err
		}
		return buildResult(
			rateRec.RateBps,
			false,
			false,
			false,
			LegalMentionFRStandard,
			rateRec.LegislationRef,
			FiscalTreatmentFRDomesticStandard,
		)
	}

	// 4. Other EU-27 member states (cross-border B2C OSS rules).
	// Under EU VAT Directive Art. 59c(4) & French CGI Art. 259 D, both transactions after the €10,000
	// threshold is reached AND the specific transaction that causes cross-border EU B2C turnover to
	// reach/exceed €10,000 are subject to destination-country OSS VAT.
	if IsEUMemberState(country) {
		effectiveOSS := thresholdCrossed
		if !effectiveOSS {
			// Evaluate whether this transaction itself crosses ossThreshold using destination rate.
			destRate, errDest := lookupRate(country)
			if errDest == nil {
				destNet, _, errSplit := SplitGrossToNetAndVAT(tc.GrossMinor, destRate.RateBps)
				if errSplit == nil {
					if destEURNet, errConv := ConvertToEURMinor(destNet, tc.FXRateMicros); errConv == nil {
						if projected, errAdd := SafeAddInt64(tc.EURCrossBorderCurrentYearMinor, destEURNet); errAdd == nil && projected >= ossThreshold {
							effectiveOSS = true
						}
					}
				}
			}
		}
		if effectiveOSS {
			rateRec, err := lookupRate(country)
			if err != nil {
				return TaxResult{}, err
			}
			return buildResult(
				rateRec.RateBps,
				true,
				false,
				false,
				LegalMentionEUOSS,
				rateRec.LegislationRef,
				FiscalTreatmentEUOSSDestination,
			)
		}

		// Below €10,000 cross-border threshold and OSS not forced: apply French origin treatment.
		if franchiseEnabled {
			return buildResult(
				0,
				false,
				true,
				false,
				LegalMentionFRFranchise,
				"CGI Art. 293 B (EU cross-border below EUR 10,000 threshold)",
				FiscalTreatmentEUOriginFRFranchise,
			)
		}
		rateRec, err := lookupRate("FR")
		if err != nil {
			return TaxResult{}, err
		}
		return buildResult(
			rateRec.RateBps,
			false,
			false,
			false,
			LegalMentionFRStandard,
			rateRec.LegislationRef,
			FiscalTreatmentEUOriginFRStandard,
		)
	}

	// 5. All other jurisdictions fail closed.
	return TaxResult{}, numan_error.NewForbidden(
		numan_error.CodeBillingCountryNotSupported,
		"Billing is not supported in this country.",
		nil,
	)
}
