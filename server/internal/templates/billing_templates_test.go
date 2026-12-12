package templates

import (
	"bytes"
	"html/template"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingEmailTemplates_ParseAndRender(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
		want string
	}{
		{
			name: "billing_durable_medium_confirmation",
			data: map[string]any{
				"Year": 2026, "CheckoutID": int64(42), "Description": "Numan Plus Monthly",
				"ConsentedAtUTC": "2026-12-06T12:00:00Z", "PlanCode": "plus_monthly", "Mode": "recurring",
				"NetAmountFormatted": "8.33 EUR", "VATRateFormatted": "20.00%", "VATAmountFormatted": "1.66 EUR",
				"GrossAmountFormatted": "9.99 EUR", "TermsVersion": "2026-12-v1",
				"AutoRenewalAccepted": true, "WithdrawalWaiverAccepted": true,
				"WaiverTextHash": "abcd", "LegalMention": "TVA incluse",
			},
			want: "support durable",
		},
		{
			name: "billing_subscription_cancelled",
			data: map[string]any{"Year": 2026, "SubscriptionID": int64(99), "Status": "cancelled_at_period_end", "CancelAtPeriodEnd": true, "AccessUntilUTC": "2027-01-01T00:00:00Z"},
			want: "2027-01-01T00:00:00Z",
		},
		{
			name: "billing_payment_grace_period",
			data: map[string]any{"Year": 2026, "SubscriptionID": int64(99), "PaymentID": int64(77), "FailureReason": "insufficient_funds", "GraceUntilUTC": "2026-12-09T00:00:00Z", "NextRetryUTC": "2026-12-08T00:00:00Z"},
			want: "insufficient_funds",
		},
		{
			name: "billing_subscription_suspended",
			data: map[string]any{"Year": 2026, "SubscriptionID": int64(99), "Reason": "account_closed"},
			want: "account_closed",
		},
		{
			name: "billing_chargeback_revoked",
			data: map[string]any{"Year": 2026, "SubscriptionID": int64(99), "PaymentID": int64(77), "Reason": "chargeback"},
			want: "chargeback",
		},
		{
			name: "billing_annual_renewal_reminder",
			data: map[string]any{"Year": 2026, "SubscriptionID": int64(99), "PlanCode": "plus_annual", "RenewalDateUTC": "2027-01-15", "GrossAmountFormatted": "99.90 EUR"},
			want: "Loi Chatel",
		},
		{
			name: "billing_sepa_prenotification",
			data: map[string]any{"Year": 2026, "SubscriptionID": int64(99), "PlanCode": "plus_monthly", "DebitDateUTC": "2026-12-20", "GrossAmountFormatted": "9.99 EUR", "MandateRUM": "NUMAN-RUM-001"},
			want: "NUMAN-RUM-001",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpl, err := template.ParseFS(EmailFS, "emails/layout.html", "emails/"+tc.name+".html")
			require.NoError(t, err)
			var buf bytes.Buffer
			require.NoError(t, tmpl.ExecuteTemplate(&buf, "layout.html", tc.data))
			assert.Contains(t, buf.String(), tc.want)
		})
	}
}
