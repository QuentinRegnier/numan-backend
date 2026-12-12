package variables

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingVariables_DefaultsAndSnakeCaseAliases(t *testing.T) {
	assert.Equal(t, time.Duration(0), BillingSubscriptionGracePeriod)
	assert.Equal(t, int64(0), BillingFXCommercialMarginBps)
	assert.Equal(t, 72*time.Hour, BillingFXCommercialMaxAge)
	assert.Equal(t, 7*24*time.Hour, BillingFXTaxMaxAge)
	assert.Equal(t, 7*24*time.Hour, BillingFXSwissTurnoverMaxAge)
	assert.False(t, UKSalesEnabled)
	assert.False(t, CHSalesEnabled)
	assert.False(t, OSSModeEnabled)
	assert.Equal(t, 72, SEPAGracePeriodHours)
	assert.Equal(t, int64(1_000_000), EUOSSThresholdEURMinor)
	assert.Equal(t, int64(800_000), EUOSSAlertEURMinor)
	assert.Equal(t, int64(10_000_000), CHVATThresholdCHFMinor)

	t.Cleanup(func() {
		SetBillingSubscriptionGracePeriodHook(nil)
		_ = ApplyRemoteState(map[string]string{}, 0)
	})

	var hookValues []time.Duration
	SetBillingSubscriptionGracePeriodHook(func(d time.Duration) {
		hookValues = append(hookValues, d)
	})
	require.Equal(t, []time.Duration{0}, hookValues)

	patch := map[string]json.RawMessage{
		"BILLING_SUBSCRIPTION_GRACE_PERIOD": json.RawMessage(`"24h"`),
		"BILLING_FX_COMMERCIAL_MARGIN_BPS":  json.RawMessage(`150`),
		"BILLING_FX_COMMERCIAL_MAX_AGE":     json.RawMessage(`"48h"`),
		"UK_SALES_ENABLED":                  json.RawMessage(`true`),
		"CH_SALES_ENABLED":                  json.RawMessage(`true`),
		"OSS_MODE_ENABLED":                  json.RawMessage(`true`),
		"SEPA_GRACE_PERIOD_HOURS":           json.RawMessage(`96`),
	}
	prepared, err := ValidateAndPreparePatch(patch)
	require.NoError(t, err)
	ApplyPreparedPatchInMemory(prepared, 1)

	assert.Equal(t, 24*time.Hour, BillingSubscriptionGracePeriod)
	assert.Equal(t, 24*time.Hour, GetBillingSubscriptionGracePeriod())
	assert.Equal(t, int64(150), GetBillingFXCommercialMarginBps())
	commAge, taxAge, chAge := GetBillingFXMaxAges()
	assert.Equal(t, 48*time.Hour, commAge)
	assert.Equal(t, 7*24*time.Hour, taxAge)
	assert.Equal(t, 7*24*time.Hour, chAge)
	assert.True(t, UKSalesEnabled)
	assert.True(t, CHSalesEnabled)
	assert.True(t, OSSModeEnabled)
	assert.Equal(t, 96, SEPAGracePeriodHours)
	assert.Equal(t, []time.Duration{0, 24 * time.Hour}, hookValues)
}

func TestBillingSubscriptionGracePeriod_StrictValidationAndFailClosed(t *testing.T) {
	t.Cleanup(func() {
		SetBillingSubscriptionGracePeriodHook(nil)
		_ = ApplyRemoteState(map[string]string{}, 0)
	})

	// Valid durations: 0s, 30m, 168h, extreme valid duration (8760h = 1 year).
	for _, valid := range []struct {
		raw      string
		expected time.Duration
	}{
		{`"0s"`, 0},
		{`"30m"`, 30 * time.Minute},
		{`"168h"`, 168 * time.Hour},
		{`"8760h"`, 8760 * time.Hour},
	} {
		prep, err := ValidateAndPreparePatch(map[string]json.RawMessage{
			"BILLING_SUBSCRIPTION_GRACE_PERIOD": json.RawMessage(valid.raw),
		})
		require.NoError(t, err, "expected valid grace duration %s", valid.raw)
		ApplyPreparedPatchInMemory(prep, GetVersion()+1)
		assert.Equal(t, valid.expected, GetBillingSubscriptionGracePeriod())
	}

	// Invalid values MUST be rejected without mutating memory.
	prevGrace := GetBillingSubscriptionGracePeriod()
	invalidInputs := []string{
		`""`,
		`"   "`,
		`null`,
		`"-1s"`,
		`"-24h"`,
		`"not-a-duration"`,
		`"999999999999h"`, // time.ParseDuration int64 overflow
		`"1000000h"`,      // exceeds MaxBillingSubscriptionGracePeriod (100y = 876000h)
		`1234`,            // raw non-zero integer rejected
		`true`,
	}
	for _, bad := range invalidInputs {
		_, err := ValidateAndPreparePatch(map[string]json.RawMessage{
			"BILLING_SUBSCRIPTION_GRACE_PERIOD": json.RawMessage(bad),
		})
		require.Error(t, err, "expected rejection for invalid grace duration %s", bad)
		assert.Equal(t, prevGrace, GetBillingSubscriptionGracePeriod(), "failed validation must not mutate grace period")
	}

	// Corrupt Redis override in ApplyRemoteState MUST fail closed to 0s (never a permissive grace).
	var hookGot time.Duration = 99 * time.Hour
	SetBillingSubscriptionGracePeriodHook(func(d time.Duration) {
		hookGot = d
	})
	errRemote := ApplyRemoteState(map[string]string{
		"BillingSubscriptionGracePeriod": `"-48h"`,
	}, GetVersion()+1)
	require.Error(t, errRemote)
	assert.Equal(t, time.Duration(0), GetBillingSubscriptionGracePeriod())
	assert.Equal(t, time.Duration(0), hookGot)
}
