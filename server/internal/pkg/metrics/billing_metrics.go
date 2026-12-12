package metrics

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

type billingWebhookKey struct {
	provider  string
	eventType string
	outcome   string
}

type billingCheckoutKey struct {
	provider string
	mode     string
	outcome  string
}

type billingInvoiceKey struct {
	docKind       string
	archiveStatus string
}

type billingReconKey struct {
	job     string
	outcome string
}

type billingOSSAlertKey struct {
	jurisdiction string
	level        string
}

type billingMetricsState struct {
	mu               sync.RWMutex
	webhooks         map[billingWebhookKey]uint64
	checkouts        map[billingCheckoutKey]uint64
	invoices         map[billingInvoiceKey]uint64
	entitlementCache map[string]uint64
	reconciliation   map[billingReconKey]uint64
	ossAlerts        map[billingOSSAlertKey]uint64
}

func newBillingMetricsState() *billingMetricsState {
	return &billingMetricsState{
		webhooks:         make(map[billingWebhookKey]uint64),
		checkouts:        make(map[billingCheckoutKey]uint64),
		invoices:         make(map[billingInvoiceKey]uint64),
		entitlementCache: make(map[string]uint64),
		reconciliation:   make(map[billingReconKey]uint64),
		ossAlerts:        make(map[billingOSSAlertKey]uint64),
	}
}

func normalizeBillingLabel(v string) string {
	s := strings.TrimSpace(v)
	if s == "" {
		return "unknown"
	}
	return s
}

// RecordBillingWebhook increments the canonical billing webhook ingestion counter.
func (r *Registry) RecordBillingWebhook(provider, eventType, outcome string) {
	if r == nil || r.billing == nil {
		return
	}
	key := billingWebhookKey{
		provider:  normalizeBillingLabel(provider),
		eventType: normalizeBillingLabel(eventType),
		outcome:   normalizeBillingLabel(outcome),
	}
	r.billing.mu.Lock()
	r.billing.webhooks[key]++
	r.billing.mu.Unlock()
}

// RecordBillingWebhook increments the billing webhook counter on the default registry.
func RecordBillingWebhook(provider, eventType, outcome string) {
	defaultRegistry.RecordBillingWebhook(provider, eventType, outcome)
}

// RecordBillingCheckout increments the checkout initialization counter.
func (r *Registry) RecordBillingCheckout(provider, mode, outcome string) {
	if r == nil || r.billing == nil {
		return
	}
	key := billingCheckoutKey{
		provider: normalizeBillingLabel(provider),
		mode:     normalizeBillingLabel(mode),
		outcome:  normalizeBillingLabel(outcome),
	}
	r.billing.mu.Lock()
	r.billing.checkouts[key]++
	r.billing.mu.Unlock()
}

// RecordBillingCheckout increments the billing checkout counter on the default registry.
func RecordBillingCheckout(provider, mode, outcome string) {
	defaultRegistry.RecordBillingCheckout(provider, mode, outcome)
}

// RecordBillingInvoice increments invoice / credit-note issuance & vault archiving counters.
func (r *Registry) RecordBillingInvoice(docKind, archiveStatus string) {
	if r == nil || r.billing == nil {
		return
	}
	key := billingInvoiceKey{
		docKind:       normalizeBillingLabel(docKind),
		archiveStatus: normalizeBillingLabel(archiveStatus),
	}
	r.billing.mu.Lock()
	r.billing.invoices[key]++
	r.billing.mu.Unlock()
}

// RecordBillingInvoice increments the billing invoice counter on the default registry.
func RecordBillingInvoice(docKind, archiveStatus string) {
	defaultRegistry.RecordBillingInvoice(docKind, archiveStatus)
}

// RecordBillingEntitlementCache increments L1/L2/L3 billing entitlement cache outcomes.
func (r *Registry) RecordBillingEntitlementCache(outcome string) {
	if r == nil || r.billing == nil {
		return
	}
	k := normalizeBillingLabel(outcome)
	r.billing.mu.Lock()
	r.billing.entitlementCache[k]++
	r.billing.mu.Unlock()
}

// RecordBillingEntitlementCache increments the billing entitlement cache counter on the default registry.
func RecordBillingEntitlementCache(outcome string) {
	defaultRegistry.RecordBillingEntitlementCache(outcome)
}

// RecordBillingReconciliation increments billing reconciliation job counters.
func (r *Registry) RecordBillingReconciliation(job, outcome string) {
	if r == nil || r.billing == nil {
		return
	}
	key := billingReconKey{
		job:     normalizeBillingLabel(job),
		outcome: normalizeBillingLabel(outcome),
	}
	r.billing.mu.Lock()
	r.billing.reconciliation[key]++
	r.billing.mu.Unlock()
}

// RecordBillingReconciliation increments the billing reconciliation counter on the default registry.
func RecordBillingReconciliation(job, outcome string) {
	defaultRegistry.RecordBillingReconciliation(job, outcome)
}

// RecordBillingOSSAlert increments EU OSS / Swiss VAT fiscal threshold alert counters.
func (r *Registry) RecordBillingOSSAlert(jurisdiction, level string) {
	if r == nil || r.billing == nil {
		return
	}
	key := billingOSSAlertKey{
		jurisdiction: normalizeBillingLabel(jurisdiction),
		level:        normalizeBillingLabel(level),
	}
	r.billing.mu.Lock()
	r.billing.ossAlerts[key]++
	r.billing.mu.Unlock()
}

// RecordBillingOSSAlert increments the billing OSS/VAT threshold alert counter on the default registry.
func RecordBillingOSSAlert(jurisdiction, level string) {
	defaultRegistry.RecordBillingOSSAlert(jurisdiction, level)
}

func (r *Registry) renderBillingMetrics(b *strings.Builder) {
	if r == nil || r.billing == nil {
		return
	}

	r.billing.mu.RLock()
	webhooks := make(map[billingWebhookKey]uint64, len(r.billing.webhooks))
	for k, v := range r.billing.webhooks {
		webhooks[k] = v
	}
	checkouts := make(map[billingCheckoutKey]uint64, len(r.billing.checkouts))
	for k, v := range r.billing.checkouts {
		checkouts[k] = v
	}
	invoices := make(map[billingInvoiceKey]uint64, len(r.billing.invoices))
	for k, v := range r.billing.invoices {
		invoices[k] = v
	}
	entCache := make(map[string]uint64, len(r.billing.entitlementCache))
	for k, v := range r.billing.entitlementCache {
		entCache[k] = v
	}
	recons := make(map[billingReconKey]uint64, len(r.billing.reconciliation))
	for k, v := range r.billing.reconciliation {
		recons[k] = v
	}
	alerts := make(map[billingOSSAlertKey]uint64, len(r.billing.ossAlerts))
	for k, v := range r.billing.ossAlerts {
		alerts[k] = v
	}
	r.billing.mu.RUnlock()

	if len(webhooks) > 0 {
		keys := make([]billingWebhookKey, 0, len(webhooks))
		for k := range webhooks {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].provider != keys[j].provider {
				return keys[i].provider < keys[j].provider
			}
			if keys[i].eventType != keys[j].eventType {
				return keys[i].eventType < keys[j].eventType
			}
			return keys[i].outcome < keys[j].outcome
		})
		b.WriteString("# HELP numan_billing_webhooks_total Total canonical billing webhooks ingested.\n")
		b.WriteString("# TYPE numan_billing_webhooks_total counter\n")
		for _, k := range keys {
			fmt.Fprintf(b, "numan_billing_webhooks_total{provider=\"%s\",event_type=\"%s\",outcome=\"%s\"} %d\n",
				escapeLabelValue(k.provider), escapeLabelValue(k.eventType), escapeLabelValue(k.outcome), webhooks[k])
		}
	}

	if len(checkouts) > 0 {
		keys := make([]billingCheckoutKey, 0, len(checkouts))
		for k := range checkouts {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].provider != keys[j].provider {
				return keys[i].provider < keys[j].provider
			}
			if keys[i].mode != keys[j].mode {
				return keys[i].mode < keys[j].mode
			}
			return keys[i].outcome < keys[j].outcome
		})
		b.WriteString("# HELP numan_billing_checkouts_total Total billing checkouts processed.\n")
		b.WriteString("# TYPE numan_billing_checkouts_total counter\n")
		for _, k := range keys {
			fmt.Fprintf(b, "numan_billing_checkouts_total{provider=\"%s\",mode=\"%s\",outcome=\"%s\"} %d\n",
				escapeLabelValue(k.provider), escapeLabelValue(k.mode), escapeLabelValue(k.outcome), checkouts[k])
		}
	}

	if len(invoices) > 0 {
		keys := make([]billingInvoiceKey, 0, len(invoices))
		for k := range invoices {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].docKind != keys[j].docKind {
				return keys[i].docKind < keys[j].docKind
			}
			return keys[i].archiveStatus < keys[j].archiveStatus
		})
		b.WriteString("# HELP numan_billing_invoices_total Total billing invoices and credit notes issued or archived.\n")
		b.WriteString("# TYPE numan_billing_invoices_total counter\n")
		for _, k := range keys {
			fmt.Fprintf(b, "numan_billing_invoices_total{doc_kind=\"%s\",archive_status=\"%s\"} %d\n",
				escapeLabelValue(k.docKind), escapeLabelValue(k.archiveStatus), invoices[k])
		}
	}

	if len(entCache) > 0 {
		keys := make([]string, 0, len(entCache))
		for k := range entCache {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("# HELP numan_billing_entitlement_cache_total Total billing entitlement L1/L2/L3 cache operations.\n")
		b.WriteString("# TYPE numan_billing_entitlement_cache_total counter\n")
		for _, k := range keys {
			fmt.Fprintf(b, "numan_billing_entitlement_cache_total{outcome=\"%s\"} %d\n",
				escapeLabelValue(k), entCache[k])
		}
	}

	if len(recons) > 0 {
		keys := make([]billingReconKey, 0, len(recons))
		for k := range recons {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].job != keys[j].job {
				return keys[i].job < keys[j].job
			}
			return keys[i].outcome < keys[j].outcome
		})
		b.WriteString("# HELP numan_billing_reconciliation_total Total billing reconciliation job executions.\n")
		b.WriteString("# TYPE numan_billing_reconciliation_total counter\n")
		for _, k := range keys {
			fmt.Fprintf(b, "numan_billing_reconciliation_total{job=\"%s\",outcome=\"%s\"} %d\n",
				escapeLabelValue(k.job), escapeLabelValue(k.outcome), recons[k])
		}
	}

	if len(alerts) > 0 {
		keys := make([]billingOSSAlertKey, 0, len(alerts))
		for k := range alerts {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].jurisdiction != keys[j].jurisdiction {
				return keys[i].jurisdiction < keys[j].jurisdiction
			}
			return keys[i].level < keys[j].level
		})
		b.WriteString("# HELP numan_billing_oss_alerts_total Total EU OSS or Swiss VAT fiscal threshold alerts.\n")
		b.WriteString("# TYPE numan_billing_oss_alerts_total counter\n")
		for _, k := range keys {
			fmt.Fprintf(b, "numan_billing_oss_alerts_total{jurisdiction=\"%s\",level=\"%s\"} %d\n",
				escapeLabelValue(k.jurisdiction), escapeLabelValue(k.level), alerts[k])
		}
	}
}
