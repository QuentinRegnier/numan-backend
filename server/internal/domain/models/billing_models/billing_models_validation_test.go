package billing_models

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckoutCommand_Validate(t *testing.T) {
	valid := CheckoutCommand{
		Version:        ContractVersionV1,
		IdempotencyKey: "idem-123",
		CheckoutID:     1001,
		UserID:         42,
		Provider:       ProviderGoCardless,
		Mode:           ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    999,
		Currency:       CurrencyEUR,
		CountryCode:    "FR",
		Description:    "Numan Plus Monthly",
		SuccessURL:     "https://numan.app/billing/success",
		CancelURL:      "https://numan.app/billing/cancel",
	}
	require.NoError(t, valid.Validate())

	// DDD provider replaceability: server/ accepts any well-formed opaque provider slug
	// without requiring code changes when a new PSP adapter is added to serverless/payment/.
	customProvider := valid
	customProvider.Provider = "adyen_sepa"
	require.NoError(t, customProvider.Validate())

	cases := []struct {
		name   string
		mutate func(*CheckoutCommand)
	}{
		{"bad_version", func(c *CheckoutCommand) { c.Version = "v2" }},
		{"missing_idempotency", func(c *CheckoutCommand) { c.IdempotencyKey = "" }},
		{"bad_provider_format", func(c *CheckoutCommand) { c.Provider = "INVALID PROVIDER!" }},
		{"bad_provider_numeric_start", func(c *CheckoutCommand) { c.Provider = "9provider" }},
		{"bad_mode", func(c *CheckoutCommand) { c.Mode = "crypto" }},
		{"zero_amount", func(c *CheckoutCommand) { c.AmountMinor = 0 }},
		{"bad_currency", func(c *CheckoutCommand) { c.Currency = "USD" }},
		{"bad_country", func(c *CheckoutCommand) { c.CountryCode = "FRA" }},
		{"http_redirect", func(c *CheckoutCommand) { c.SuccessURL = "http://numan.app/ok" }},
		{"userinfo_redirect", func(c *CheckoutCommand) { c.CancelURL = "https://user@numan.app/cancel" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := valid
			tc.mutate(&cmd)
			assert.Error(t, cmd.Validate())
		})
	}
}

func TestCanonicalWebhookEvent_Validate(t *testing.T) {
	valid := CanonicalWebhookEvent{
		Version:         ContractVersionV1,
		EventID:         "EV-001",
		Provider:        ProviderMollie,
		ExternalRefID:   "tr_12345",
		EventType:       EventPaymentSettled,
		AmountMinor:     999,
		Currency:        CurrencyEUR,
		BankCountryCode: "DE",
		IBANHash:        "v1:" + strings.Repeat("a", 64),
		OccurredAtMs:    1735689600000,
	}
	require.NoError(t, valid.Validate())

	bad := valid
	bad.EventType = "payment.unknown"
	assert.Error(t, bad.Validate())

	badNeg := valid
	badNeg.AmountMinor = -1
	assert.Error(t, badNeg.Validate())

	badCountry := valid
	badCountry.BankCountryCode = "de"
	assert.Error(t, badCountry.Validate())
}

func TestConsentInput_Validate(t *testing.T) {
	valid := ConsentInput{
		TermsVersion:             "2026-12-v1",
		TermsAccepted:            true,
		AutoRenewalAccepted:      true,
		WithdrawalWaiverAccepted: true,
		WaiverTextHash:           strings.Repeat("b", 64),
	}
	require.NoError(t, valid.Validate(ModeRecurring))

	noRenewal := valid
	noRenewal.AutoRenewalAccepted = false
	assert.Error(t, noRenewal.Validate(ModeRecurring))
	assert.NoError(t, noRenewal.Validate(ModeOneOff))

	noWaiver := valid
	noWaiver.WithdrawalWaiverAccepted = false
	assert.Error(t, noWaiver.Validate(ModeOneOff))

	shortHash := valid
	shortHash.WaiverTextHash = "abc"
	assert.Error(t, shortHash.Validate(ModeRecurring))
}

func TestAdminModels_Validate(t *testing.T) {
	require.NoError(t, AdminExportRequest{Year: 2026, Quarter: 4, Format: "csv"}.Validate())
	assert.Error(t, AdminExportRequest{Year: 2026, Quarter: 5}.Validate())
	assert.Error(t, AdminExportRequest{Year: 2026, Quarter: 1, Format: "xml"}.Validate())

	require.NoError(t, AdminRefundRequest{IdempotencyKey: "ref-1", PaymentID: 10, AmountMinor: 500, Reason: "Customer request"}.Validate())
	assert.Error(t, AdminRefundRequest{IdempotencyKey: "", PaymentID: 10, Reason: "x"}.Validate())

	toMs := int64(2000)
	require.NoError(t, AdminUpsertVATRateRequest{CountryCode: "FR", RateBps: 2000, RateType: "standard", EffectiveFromMs: 1000, EffectiveToMs: &toMs, LegislationRef: "CGI Art. 278"}.Validate())
	assert.Error(t, AdminUpsertVATRateRequest{CountryCode: "FR", RateBps: 6000, RateType: "standard", EffectiveFromMs: 1000, LegislationRef: "x"}.Validate())
}
