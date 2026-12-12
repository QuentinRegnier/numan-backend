package billing_service

import (
	"sort"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// Canonical plan codes.
const (
	PlanCodePlusMonthly    = "plus_monthly"
	PlanCodePlusAnnual     = "plus_annual"
	PlanCodePremiumMonthly = "premium_monthly"
	PlanCodePremiumAnnual  = "premium_annual"
	PlanCodePlusPass30D    = "plus_pass_30d"
	PlanCodePremiumPass30D = "premium_pass_30d"
)

// defaultPlanCatalog holds immutable pricing plan definitions in integer minor units (cents/pence/rappen).
var defaultPlanCatalog = map[string]billing_models.PlanCatalogEntry{
	PlanCodePlusMonthly: {
		PlanCode:      PlanCodePlusMonthly,
		Tier:          billing_models.TierPlus,
		Mode:          billing_models.ModeRecurring,
		PeriodDays:    30,
		GrossEURMinor: 499,
		GrossGBPMinor: 449,
		GrossCHFMinor: 499,
		Description:   "Numan Plus - Monthly Subscription",
	},
	PlanCodePlusAnnual: {
		PlanCode:      PlanCodePlusAnnual,
		Tier:          billing_models.TierPlus,
		Mode:          billing_models.ModeRecurring,
		PeriodDays:    365,
		GrossEURMinor: 4990,
		GrossGBPMinor: 4490,
		GrossCHFMinor: 4990,
		Description:   "Numan Plus - Annual Subscription",
	},
	PlanCodePremiumMonthly: {
		PlanCode:      PlanCodePremiumMonthly,
		Tier:          billing_models.TierPremium,
		Mode:          billing_models.ModeRecurring,
		PeriodDays:    30,
		GrossEURMinor: 999,
		GrossGBPMinor: 899,
		GrossCHFMinor: 999,
		Description:   "Numan Premium - Monthly Subscription",
	},
	PlanCodePremiumAnnual: {
		PlanCode:      PlanCodePremiumAnnual,
		Tier:          billing_models.TierPremium,
		Mode:          billing_models.ModeRecurring,
		PeriodDays:    365,
		GrossEURMinor: 9990,
		GrossGBPMinor: 8990,
		GrossCHFMinor: 9990,
		Description:   "Numan Premium - Annual Subscription",
	},
	PlanCodePlusPass30D: {
		PlanCode:      PlanCodePlusPass30D,
		Tier:          billing_models.TierPlus,
		Mode:          billing_models.ModeOneOff,
		PeriodDays:    30,
		GrossEURMinor: 599,
		GrossGBPMinor: 549,
		GrossCHFMinor: 599,
		Description:   "Numan Plus - 30-Day Pass",
	},
	PlanCodePremiumPass30D: {
		PlanCode:      PlanCodePremiumPass30D,
		Tier:          billing_models.TierPremium,
		Mode:          billing_models.ModeOneOff,
		PeriodDays:    30,
		GrossEURMinor: 1199,
		GrossGBPMinor: 1049,
		GrossCHFMinor: 1199,
		Description:   "Numan Premium - 30-Day Pass",
	},
}

// LookupPlan resolves a billing plan by its canonical plan code.
func LookupPlan(planCode string) (billing_models.PlanCatalogEntry, error) {
	normalized := strings.ToLower(strings.TrimSpace(planCode))
	entry, ok := defaultPlanCatalog[normalized]
	if !ok {
		return billing_models.PlanCatalogEntry{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Unknown billing plan code.",
			nil,
		)
	}
	return entry, nil
}

// ListPlans returns all configured billing plans in deterministic sorted order.
func ListPlans() []billing_models.PlanCatalogEntry {
	keys := make([]string, 0, len(defaultPlanCatalog))
	for k := range defaultPlanCatalog {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	plans := make([]billing_models.PlanCatalogEntry, 0, len(keys))
	for _, k := range keys {
		plans = append(plans, defaultPlanCatalog[k])
	}
	return plans
}

// PlanGrossAmountMinor returns the gross price in integer minor units for the given currency (EUR, GBP, CHF).
func PlanGrossAmountMinor(plan billing_models.PlanCatalogEntry, currency string) (int64, error) {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case billing_models.CurrencyEUR:
		if plan.GrossEURMinor <= 0 {
			return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Plan EUR price is not configured.", nil)
		}
		return plan.GrossEURMinor, nil
	case billing_models.CurrencyGBP:
		if plan.GrossGBPMinor <= 0 {
			return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Plan GBP price is not configured.", nil)
		}
		return plan.GrossGBPMinor, nil
	case billing_models.CurrencyCHF:
		if plan.GrossCHFMinor <= 0 {
			return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Plan CHF price is not configured.", nil)
		}
		return plan.GrossCHFMinor, nil
	default:
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}
}
