package metrics

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBillingMetricsRendering(t *testing.T) {
	reg := NewRegistry()
	reg.RecordBillingWebhook("gocardless", "payment.settled", "processed")
	reg.RecordBillingWebhook("gocardless", "payment.settled", "processed")
	reg.RecordBillingWebhook("mollie", "payment.chargeback", "processed")
	reg.RecordBillingCheckout("gocardless", "recurring", "created")
	reg.RecordBillingInvoice("FAC", "archived")
	reg.RecordBillingInvoice("AVO", "pending")
	reg.RecordBillingEntitlementCache("l1_hit")
	reg.RecordBillingEntitlementCache("l3_hit")
	reg.RecordBillingReconciliation("grace_expiry", "suspended")
	reg.RecordBillingOSSAlert("EU_OSS", "warning")

	out := reg.Render(context.Background())

	assert.Contains(t, out, `numan_billing_webhooks_total{provider="gocardless",event_type="payment.settled",outcome="processed"} 2`)
	assert.Contains(t, out, `numan_billing_webhooks_total{provider="mollie",event_type="payment.chargeback",outcome="processed"} 1`)
	assert.Contains(t, out, `numan_billing_checkouts_total{provider="gocardless",mode="recurring",outcome="created"} 1`)
	assert.Contains(t, out, `numan_billing_invoices_total{doc_kind="FAC",archive_status="archived"} 1`)
	assert.Contains(t, out, `numan_billing_invoices_total{doc_kind="AVO",archive_status="pending"} 1`)
	assert.Contains(t, out, `numan_billing_entitlement_cache_total{outcome="l1_hit"} 1`)
	assert.Contains(t, out, `numan_billing_entitlement_cache_total{outcome="l3_hit"} 1`)
	assert.Contains(t, out, `numan_billing_reconciliation_total{job="grace_expiry",outcome="suspended"} 1`)
	assert.Contains(t, out, `numan_billing_oss_alerts_total{jurisdiction="EU_OSS",level="warning"} 1`)
}
