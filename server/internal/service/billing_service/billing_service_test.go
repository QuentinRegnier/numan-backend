package billing_service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubPaymentGateway struct {
	mu                sync.Mutex
	activeProvider    string
	checkoutCalls     int
	checkoutCmds      []billing_models.CheckoutCommand
	cancelMandateCmds []billing_models.CancelMandateCommand
	chargeMandateCmds []billing_models.RecurringChargeCommand
	refundCmds        []billing_models.RefundCommand
	statusResponses   map[string]billing_models.StatusResult
	checkoutErr       error
	chargeErr         error
	chargeSyncStatus  string
	refundErr         error
}

func (g *stubPaymentGateway) CreateCheckout(_ context.Context, cmd billing_models.CheckoutCommand) (billing_models.CheckoutSession, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.checkoutCalls++
	g.checkoutCmds = append(g.checkoutCmds, cmd)
	if g.checkoutErr != nil {
		return billing_models.CheckoutSession{}, g.checkoutErr
	}
	prov := g.activeProvider
	if prov == "" {
		prov = billing_models.ProviderMock
	}
	return billing_models.CheckoutSession{
		Version:           billing_models.ContractVersionV1,
		Provider:          prov,
		ExternalSessionID: fmt.Sprintf("sess_%d", g.checkoutCalls),
		ExternalRefID:     fmt.Sprintf("ref_%d", g.checkoutCalls),
		RedirectURL:       "https://checkout.provider.test/pay/123",
		Status:            "created",
		ExpiresAtMs:       time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC).UnixMilli(),
	}, nil
}

func (g *stubPaymentGateway) CancelMandate(_ context.Context, cmd billing_models.CancelMandateCommand) (billing_models.CancelMandateResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancelMandateCmds = append(g.cancelMandateCmds, cmd)
	return billing_models.CancelMandateResult{
		Version:            billing_models.ContractVersionV1,
		Provider:           cmd.Provider,
		ExternalMandateRef: cmd.ExternalMandateRef,
		Status:             billing_models.MandateStatusCancelled,
		CancelledAtMs:      time.Now().UTC().UnixMilli(),
	}, nil
}

func (g *stubPaymentGateway) ChargeMandate(_ context.Context, cmd billing_models.RecurringChargeCommand) (billing_models.RecurringChargeResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.chargeMandateCmds = append(g.chargeMandateCmds, cmd)
	if g.chargeErr != nil {
		return billing_models.RecurringChargeResult{}, g.chargeErr
	}
	st := g.chargeSyncStatus
	if st == "" {
		st = billing_models.PayStatusPendingSettlement
	}
	return billing_models.RecurringChargeResult{
		Version:            billing_models.ContractVersionV1,
		Provider:           cmd.Provider,
		ExternalPaymentRef: fmt.Sprintf("pm_ren_%d", len(g.chargeMandateCmds)),
		Status:             st,
		CreatedAtMs:        time.Now().UTC().UnixMilli(),
	}, nil
}

func (g *stubPaymentGateway) CreateRefund(_ context.Context, cmd billing_models.RefundCommand) (billing_models.RefundResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refundCmds = append(g.refundCmds, cmd)
	if g.refundErr != nil {
		return billing_models.RefundResult{}, g.refundErr
	}
	return billing_models.RefundResult{
		Version:           billing_models.ContractVersionV1,
		Provider:          cmd.Provider,
		ExternalRefundRef: fmt.Sprintf("re_%03d", len(g.refundCmds)),
		Status:            "refunded",
		RefundedAtMs:      time.Now().UTC().UnixMilli(),
	}, nil
}

func (g *stubPaymentGateway) QueryStatus(_ context.Context, q billing_models.StatusQuery) (billing_models.StatusResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if res, ok := g.statusResponses[q.ResourceType+":"+q.ExternalRefID]; ok {
		return res, nil
	}
	return billing_models.StatusResult{
		Version:         billing_models.ContractVersionV1,
		Provider:        q.Provider,
		ResourceType:    q.ResourceType,
		ExternalRefID:   q.ExternalRefID,
		CanonicalStatus: "pending",
	}, nil
}

func (g *stubPaymentGateway) ProvidersHealth(_ context.Context) (billing_models.ProvidersHealthResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return billing_models.ProvidersHealthResponse{
		Version:        billing_models.ContractVersionV1,
		ActiveProvider: g.activeProvider,
		Providers:      map[string]string{g.activeProvider: "healthy"},
	}, nil
}

type recordedWSEvent struct {
	EventType string
	Payload   any
	Users     []int64
}

type recordedEmail struct {
	To       string
	Template string
	Subject  string
	Data     map[string]any
}

type recordedNotif struct {
	UserID     int64
	EventType  string
	ResourceID int64
}

type billingTestHarness struct {
	mu           sync.Mutex
	now          time.Time
	pools        *test.TestMinioPools
	gw           *stubPaymentGateway
	svc          *Service
	failNextTx   error
	failOnUpsert error

	nextID         int64
	docSeq         map[string]int64
	webhooks       map[string]string
	checkouts      map[int64]billing_models.CheckoutRecord
	consents       map[int64]billing_models.ConsumerConsentRecord
	vatProofs      []billing_models.VATCountryProofRecord
	mandates       map[int64]billing_models.MandateRecord
	subs           map[int64]billing_models.SubscriptionRecord
	payments       map[int64]billing_models.PaymentRecord
	refunds        map[int64]billing_models.RefundRecord
	invoices       map[int64]billing_models.InvoiceRecord
	creditNotes    map[int64]billing_models.CreditNoteRecord
	products       map[string]billing_models.ProductRecord
	orders         map[int64]billing_models.OrderRecord
	ibanBlacklist  map[string]string
	hardBannedUIDs []int64
	entitlements   map[int64]billing_models.EntitlementView
	wsEvents       []recordedWSEvent
	emails         []recordedEmail
	notifications  []recordedNotif
	durableSentIDs []int64
	userEmails     map[int64]string
	txMutex        sync.Mutex
}

func newBillingTestHarness(t *testing.T) *billingTestHarness {
	t.Helper()
	pools := test.SetupTestMinioPools(t)
	h := &billingTestHarness{
		now:           time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		pools:         pools,
		gw:            &stubPaymentGateway{activeProvider: billing_models.ProviderGoCardless, statusResponses: map[string]billing_models.StatusResult{}},
		docSeq:        map[string]int64{},
		webhooks:      map[string]string{},
		checkouts:     map[int64]billing_models.CheckoutRecord{},
		consents:      map[int64]billing_models.ConsumerConsentRecord{},
		mandates:      map[int64]billing_models.MandateRecord{},
		subs:          map[int64]billing_models.SubscriptionRecord{},
		payments:      map[int64]billing_models.PaymentRecord{},
		refunds:       map[int64]billing_models.RefundRecord{},
		invoices:      map[int64]billing_models.InvoiceRecord{},
		creditNotes:   map[int64]billing_models.CreditNoteRecord{},
		products:      map[string]billing_models.ProductRecord{},
		orders:        map[int64]billing_models.OrderRecord{},
		ibanBlacklist: map[string]string{},
		entitlements:  map[int64]billing_models.EntitlementView{},
		userEmails:    map[int64]string{42: "alice@numan.test", 99: "bob@numan.test"},
	}

	rates := &StaticVATRateProvider{
		Rates: []billing_models.VATRateRecord{
			{ID: 1, CountryCode: "FR", RateBps: 2000, RateType: "standard", EffectiveFromMs: 1, LegislationRef: "CGI Art. 278"},
			{ID: 2, CountryCode: "DE", RateBps: 1900, RateType: "standard", EffectiveFromMs: 1, LegislationRef: "UStG §12"},
			{ID: 3, CountryCode: "GB", RateBps: 2000, RateType: "standard", EffectiveFromMs: 1, LegislationRef: "VATA 1994"},
			{ID: 4, CountryCode: "CH", RateBps: 810, RateType: "standard", EffectiveFromMs: 1, LegislationRef: "LTVA"},
		},
	}

	var idGen atomic.Int64
	idGen.Store(1000)

	h.svc = NewService(Dependencies{
		PaymentClient: h.gw,
		VaultStore:    NewMinioBillingVaultStore(),
		VATRates:      rates,
		LegalEntity:   testLegalEntity(),
		GetSignupRiskStatus: func(_ context.Context, _ int64) (int, error) {
			return variables.SignupRiskStatusApproved, nil
		},
		GetSignupRiskStatusForUpdateTx: func(_ context.Context, _ *sql.Tx, _ int64) (int, error) {
			return variables.SignupRiskStatusApproved, nil
		},
		AuthorizePriceCatalogAdmin: func(_ context.Context, actorUserID int64) error {
			if actorUserID <= 0 {
				return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Admin authentication required.", nil)
			}
			return nil
		},
		NowFn: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
		GenerateIDFn: func() int64 { return idGen.Add(1) },
		WithTx: func(ctx context.Context, fn func(tx *sql.Tx) error) error {
			// Serialize transactions to mimic PostgreSQL row-level locking + rollback semantics.
			h.txMutex.Lock()
			defer h.txMutex.Unlock()

			h.mu.Lock()
			if h.failNextTx != nil {
				err := h.failNextTx
				h.failNextTx = nil
				h.mu.Unlock()
				return err
			}
			// Snapshot state for true rollback on tx error
			snapWebhooks := cloneStringMap(h.webhooks)
			snapSubs := cloneSubMap(h.subs)
			snapPays := clonePayMap(h.payments)
			snapRefs := cloneRefundMap(h.refunds)
			snapInvs := cloneInvMap(h.invoices)
			snapCNs := cloneCNMap(h.creditNotes)
			snapBL := cloneStringMap(h.ibanBlacklist)
			h.mu.Unlock()

			err := fn(nil)
			if err != nil {
				h.mu.Lock()
				h.webhooks = snapWebhooks
				h.subs = snapSubs
				h.payments = snapPays
				h.refunds = snapRefs
				h.invoices = snapInvs
				h.creditNotes = snapCNs
				h.ibanBlacklist = snapBL
				h.mu.Unlock()
				return err
			}
			return nil
		},
		GetCheckoutByIdempotency: func(_ context.Context, userID int64, key string) (*billing_models.CheckoutRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, c := range h.checkouts {
				if c.UserID != nil && *c.UserID == userID && c.IdempotencyKey == key {
					cp := c
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
		},
		InsertCheckoutTx: func(_ context.Context, _ *sql.Tx, rec billing_models.CheckoutRecord) (billing_models.CheckoutRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, existing := range h.checkouts {
				if existing.UserID != nil && rec.UserID != nil && *existing.UserID == *rec.UserID && existing.IdempotencyKey == rec.IdempotencyKey {
					return billing_models.CheckoutRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "duplicate checkout idempotency_key", nil)
				}
			}
			if rec.ID == 0 {
				h.nextID++
				rec.ID = h.nextID
			}
			h.checkouts[rec.ID] = rec
			return rec, nil
		},
		UpdateCheckoutExternalTx: func(_ context.Context, _ *sql.Tx, checkoutID int64, provider, status, sessID, extRef, redir string, exp int64, consentID *int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			c := h.checkouts[checkoutID]
			if provider != "" {
				c.Provider = strings.ToLower(provider)
			}
			c.Status = status
			if sessID != "" {
				c.ExternalSessionID = sessID
			}
			if extRef != "" {
				c.ExternalRefID = extRef
			}
			if redir != "" {
				c.RedirectURL = redir
			}
			if exp > 0 {
				c.ExpiresAtMs = exp
			}
			if consentID != nil {
				c.ConsentID = consentID
			}
			h.checkouts[checkoutID] = c
			return nil
		},
		GetCheckoutByExternalRefTx: func(_ context.Context, _ *sql.Tx, provider, ref string) (*billing_models.CheckoutRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, c := range h.checkouts {
				if c.Provider == strings.ToLower(provider) && (c.ExternalRefID == ref || c.ExternalSessionID == ref) {
					cp := c
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
		},
		InsertConsentTx: func(_ context.Context, _ *sql.Tx, rec billing_models.ConsumerConsentRecord) (billing_models.ConsumerConsentRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.nextID++
			rec.ID = h.nextID
			h.consents[rec.ID] = rec
			return rec, nil
		},
		MarkConsentDurableMediumSent: func(_ context.Context, consentID int64, sentAtMs int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			c := h.consents[consentID]
			c.DurableMediumSentAtMs = sentAtMs
			h.consents[consentID] = c
			h.durableSentIDs = append(h.durableSentIDs, consentID)
			return nil
		},
		InsertVATProofTx: func(_ context.Context, _ *sql.Tx, rec billing_models.VATCountryProofRecord) (billing_models.VATCountryProofRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.nextID++
			rec.ID = h.nextID
			h.vatProofs = append(h.vatProofs, rec)
			return rec, nil
		},
		ClaimWebhookEventTx: func(_ context.Context, _ *sql.Tx, provider, eventID, _, _, _ string, _ int64) (bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			k := strings.ToLower(provider) + ":" + eventID
			if _, exists := h.webhooks[k]; exists {
				return false, nil
			}
			h.webhooks[k] = "claimed"
			return true, nil
		},
		MarkWebhookProcessedTx: func(_ context.Context, _ *sql.Tx, provider, eventID, status string, _ int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.webhooks[strings.ToLower(provider)+":"+eventID] = status
			return nil
		},
		UpsertMandateTx: func(_ context.Context, _ *sql.Tx, rec billing_models.MandateRecord) (billing_models.MandateRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for id, existing := range h.mandates {
				if existing.Provider == strings.ToLower(rec.Provider) && existing.ExternalMandateRef == rec.ExternalMandateRef {
					rec.ID = id
					if rec.UserID == nil {
						rec.UserID = existing.UserID
					}
					if rec.IBANHash == "" {
						rec.IBANHash = existing.IBANHash
					}
					h.mandates[id] = rec
					return rec, nil
				}
			}
			h.nextID++
			rec.ID = h.nextID
			rec.Provider = strings.ToLower(rec.Provider)
			h.mandates[rec.ID] = rec
			return rec, nil
		},
		GetMandateByExternalRefTx: func(_ context.Context, _ *sql.Tx, provider, ref string) (*billing_models.MandateRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, m := range h.mandates {
				if m.Provider == strings.ToLower(provider) && m.ExternalMandateRef == ref {
					cp := m
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
		},
		GetMandateByID: func(_ context.Context, mandateID int64) (*billing_models.MandateRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			m, ok := h.mandates[mandateID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
			}
			cp := m
			return &cp, nil
		},
		CreateOrUpdateSubscriptionTx: func(_ context.Context, _ *sql.Tx, rec billing_models.SubscriptionRecord) (billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.failOnUpsert != nil {
				err := h.failOnUpsert
				h.failOnUpsert = nil
				return billing_models.SubscriptionRecord{}, err
			}
			if rec.ID == 0 {
				h.nextID++
				rec.ID = h.nextID
				rec.Version = 1
			} else {
				existing, exists := h.subs[rec.ID]
				if !exists {
					return billing_models.SubscriptionRecord{}, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "not found", nil)
				}
				if rec.Version > 0 && existing.Version > 0 && rec.Version != existing.Version {
					return billing_models.SubscriptionRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "Subscription was modified concurrently.", nil)
				}
				rec.Version = existing.Version + 1
			}
			h.subs[rec.ID] = rec
			return rec, nil
		},
		GetSubscriptionByID: func(_ context.Context, subID int64) (*billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			s, ok := h.subs[subID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "not found", nil)
			}
			cp := s
			return &cp, nil
		},
		GetUserSubscription: func(_ context.Context, userID int64) (*billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, s := range h.subs {
				if s.UserID != nil && *s.UserID == userID {
					cp := s
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "not found", nil)
		},
		GetSubscriptionByExternalRefTx: func(_ context.Context, _ *sql.Tx, provider, ref string) (*billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			lp := strings.ToLower(provider)
			for _, p := range h.payments {
				if p.Provider == lp && p.ExternalPaymentRef == ref && p.SubscriptionID != nil {
					if s, ok := h.subs[*p.SubscriptionID]; ok {
						cp := s
						return &cp, nil
					}
				}
			}
			for _, m := range h.mandates {
				if m.Provider == lp && m.ExternalMandateRef == ref {
					for _, s := range h.subs {
						if s.MandateID != nil && *s.MandateID == m.ID {
							cp := s
							return &cp, nil
						}
					}
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "not found", nil)
		},
		UpsertPaymentTx: func(_ context.Context, _ *sql.Tx, rec billing_models.PaymentRecord) (billing_models.PaymentRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			lp := strings.ToLower(rec.Provider)
			rec.Provider = lp
			for id, existing := range h.payments {
				if existing.Provider == lp && existing.ExternalPaymentRef == rec.ExternalPaymentRef {
					rec.ID = id
					h.payments[id] = rec
					return rec, nil
				}
			}
			h.nextID++
			rec.ID = h.nextID
			h.payments[rec.ID] = rec
			return rec, nil
		},
		GetPaymentByExternalRefTx: func(_ context.Context, _ *sql.Tx, provider, ref string) (*billing_models.PaymentRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			lp := strings.ToLower(provider)
			for _, p := range h.payments {
				if p.Provider == lp && p.ExternalPaymentRef == ref {
					cp := p
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
		},
		GetPaymentByID: func(_ context.Context, paymentID int64) (*billing_models.PaymentRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			p, ok := h.payments[paymentID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
			}
			cp := p
			return &cp, nil
		},
		GetPaymentByIDForUpdateTx: func(_ context.Context, _ *sql.Tx, paymentID int64) (*billing_models.PaymentRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			p, ok := h.payments[paymentID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
			}
			cp := p
			return &cp, nil
		},
		GetRefundByIdempotencyTx: func(_ context.Context, _ *sql.Tx, idempotencyKey string) (*billing_models.RefundRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, r := range h.refunds {
				if r.IdempotencyKey == idempotencyKey {
					cp := r
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
		},
		GetRefundByExternalRefTx: func(_ context.Context, _ *sql.Tx, provider, externalRefundRef string) (*billing_models.RefundRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			lp := strings.ToLower(strings.TrimSpace(provider))
			for _, r := range h.refunds {
				if r.Provider == lp && r.ExternalRefundRef == externalRefundRef {
					cp := r
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
		},
		SumActiveRefundedAmountTx: func(_ context.Context, _ *sql.Tx, paymentID int64) (int64, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var sum int64
			for _, r := range h.refunds {
				if r.PaymentID == paymentID && (r.Status == billing_models.RefundStatusPending || r.Status == billing_models.RefundStatusSucceeded || r.Status == billing_models.RefundStatusAmbiguous) {
					sum += r.AmountMinor
				}
			}
			return sum, nil
		},
		SumSucceededRefundedAmountTx: func(_ context.Context, _ *sql.Tx, paymentID int64) (int64, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var sum int64
			for _, r := range h.refunds {
				if r.PaymentID == paymentID && r.Status == billing_models.RefundStatusSucceeded {
					sum += r.AmountMinor
				}
			}
			return sum, nil
		},
		InsertRefundTx: func(_ context.Context, _ *sql.Tx, rec billing_models.RefundRecord) (billing_models.RefundRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, existing := range h.refunds {
				if existing.IdempotencyKey == rec.IdempotencyKey {
					return billing_models.RefundRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "duplicate refund idempotency_key", nil)
				}
			}
			h.nextID++
			rec.ID = h.nextID
			rec.CreatedAtMs = h.now.UnixMilli()
			rec.UpdatedAtMs = h.now.UnixMilli()
			h.refunds[rec.ID] = rec
			return rec, nil
		},
		UpdateRefundStatus: func(_ context.Context, refundID int64, status, externalRefundRef string) (billing_models.RefundRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			r, ok := h.refunds[refundID]
			if !ok {
				return billing_models.RefundRecord{}, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
			}
			r.Status = status
			if externalRefundRef != "" {
				r.ExternalRefundRef = externalRefundRef
			}
			r.UpdatedAtMs = h.now.UnixMilli()
			h.refunds[refundID] = r
			return r, nil
		},
		UpdateRefundStatusTx: func(_ context.Context, _ *sql.Tx, refundID int64, status, externalRefundRef string) (billing_models.RefundRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			r, ok := h.refunds[refundID]
			if !ok {
				return billing_models.RefundRecord{}, numan_error.NewNotFound(numan_error.CodeNotFound, "not found", nil)
			}
			r.Status = status
			if externalRefundRef != "" {
				r.ExternalRefundRef = externalRefundRef
			}
			r.UpdatedAtMs = h.now.UnixMilli()
			h.refunds[refundID] = r
			return r, nil
		},
		ListPendingOrAmbiguousRefunds: func(_ context.Context, olderThanMs int64, _ int) ([]billing_models.RefundRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.RefundRecord
			for _, r := range h.refunds {
				if (r.Status == billing_models.RefundStatusPending || r.Status == billing_models.RefundStatusAmbiguous) && r.UpdatedAtMs <= olderThanMs {
					out = append(out, r)
				}
			}
			return out, nil
		},
		AllocateDocumentNumberTx: func(_ context.Context, _ *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			k := fmt.Sprintf("%s-%04d", docKind, fiscalYear)
			h.docSeq[k]++
			seq := h.docSeq[k]
			return fmt.Sprintf("%s-%04d-%06d", docKind, fiscalYear, seq), seq, nil
		},
		InsertInvoiceTx: func(_ context.Context, _ *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.nextID++
			rec.ID = h.nextID
			h.invoices[rec.ID] = rec
			return rec, nil
		},
		GetInvoiceByPaymentIDTx: func(_ context.Context, _ *sql.Tx, paymentID int64) (*billing_models.InvoiceRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, inv := range h.invoices {
				if inv.PaymentID == paymentID {
					cp := inv
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "not found", nil)
		},
		GetInvoiceByID: func(_ context.Context, invoiceID int64) (*billing_models.InvoiceRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			inv, ok := h.invoices[invoiceID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "not found", nil)
			}
			cp := inv
			return &cp, nil
		},
		ListUserInvoices: func(_ context.Context, userID int64, limit, offset int) ([]billing_models.InvoiceRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.InvoiceRecord
			for _, inv := range h.invoices {
				if inv.UserID != nil && *inv.UserID == userID {
					out = append(out, inv)
				}
			}
			return out, nil
		},
		UpdateInvoiceArchive: func(_ context.Context, invoiceID int64, storageKey, sha256Hex, archiveStatus string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			inv := h.invoices[invoiceID]
			inv.PDFStorageKey = storageKey
			inv.PDFSHA256 = sha256Hex
			inv.ArchiveStatus = archiveStatus
			h.invoices[invoiceID] = inv
			return nil
		},
		ListPendingArchiveInvoices: func(_ context.Context, _ int) ([]billing_models.InvoiceRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.InvoiceRecord
			for _, inv := range h.invoices {
				if inv.ArchiveStatus == billing_models.ArchiveStatusPending || inv.ArchiveStatus == billing_models.ArchiveStatusFailed {
					out = append(out, inv)
				}
			}
			return out, nil
		},
		InsertCreditNoteTx: func(_ context.Context, _ *sql.Tx, rec billing_models.CreditNoteRecord) (billing_models.CreditNoteRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.nextID++
			rec.ID = h.nextID
			h.creditNotes[rec.ID] = rec
			return rec, nil
		},
		GetCreditNoteByOriginalInvoiceIDTx: func(_ context.Context, _ *sql.Tx, originalInvoiceID int64) (*billing_models.CreditNoteRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, cn := range h.creditNotes {
				if cn.OriginalInvoiceID == originalInvoiceID {
					cp := cn
					return &cp, nil
				}
			}
			return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "not found", nil)
		},
		SumCreditedAmountByInvoiceTx: func(_ context.Context, _ *sql.Tx, originalInvoiceID int64) (int64, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var sum int64
			for _, cn := range h.creditNotes {
				if cn.OriginalInvoiceID == originalInvoiceID {
					if cn.GrossAmountMinor < 0 {
						sum += -cn.GrossAmountMinor
					} else {
						sum += cn.GrossAmountMinor
					}
				}
			}
			return sum, nil
		},
		UpdateCreditNoteArchive: func(_ context.Context, creditNoteID int64, storageKey, sha256Hex, archiveStatus string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			cn := h.creditNotes[creditNoteID]
			cn.PDFStorageKey = storageKey
			cn.PDFSHA256 = sha256Hex
			cn.ArchiveStatus = archiveStatus
			h.creditNotes[creditNoteID] = cn
			return nil
		},
		ListPendingArchiveCreditNotes: func(_ context.Context, _ int) ([]billing_models.CreditNoteRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.CreditNoteRecord
			for _, cn := range h.creditNotes {
				if cn.ArchiveStatus == billing_models.ArchiveStatusPending || cn.ArchiveStatus == billing_models.ArchiveStatusFailed {
					out = append(out, cn)
				}
			}
			return out, nil
		},
		IsIBANBlacklisted: func(_ context.Context, ibanHash string) (bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			_, ok := h.ibanBlacklist[ibanHash]
			return ok, nil
		},
		BlacklistIBANTx: func(_ context.Context, _ *sql.Tx, ibanHash, reason string, _, _ *int64, _ int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.ibanBlacklist[ibanHash] = reason
			return nil
		},
		GetRollingEUCrossBorderNet: func(_ context.Context, _ int) (int64, int64, error) { return 0, 0, nil },
		GetRollingCHTurnover:       func(_ context.Context, _ int) (int64, error) { return 0, nil },
		GetLatestFXRate: func(_ context.Context, base, quote, dateStr string) (*billing_models.FXRateRecord, error) {
			effDate := dateStr
			if effDate == "" {
				effDate = h.now.UTC().Format("2006-01-02")
			}
			return &billing_models.FXRateRecord{
				BaseCurrency:  base,
				QuoteCurrency: quote,
				RateMicros:    1_150_000,
				EffectiveDate: effDate,
				Source:        "ecb",
				Provider:      "ecb_data_portal_sdmx",
				RoundingRule:  FXRoundingRuleHalfUpMicros,
			}, nil
		},
		GetEntitlementCache: func(_ context.Context, userID int64) (billing_models.EntitlementView, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if v, ok := h.entitlements[userID]; ok {
				return v, nil
			}
			return billing_models.EntitlementView{UserID: userID, Tier: billing_models.TierFree, Status: "none"}, nil
		},
		PublishEntitlementUpdate: func(_ context.Context, view billing_models.EntitlementView) (int64, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			prev := h.entitlements[view.UserID]
			view.CacheVersion = prev.CacheVersion + 1
			h.entitlements[view.UserID] = view
			return view.CacheVersion, nil
		},
		InvalidateEntitlement: func(_ context.Context, userID int64) (int64, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.entitlements, userID)
			return 1, nil
		},
		PublishRealtimeEvent: func(_ context.Context, eventType string, payload any, targetUserIDs []int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.wsEvents = append(h.wsEvents, recordedWSEvent{EventType: eventType, Payload: payload, Users: targetUserIDs})
			return nil
		},
		SendEmail: func(_ context.Context, to, tmpl, subj string, data map[string]any) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.emails = append(h.emails, recordedEmail{To: to, Template: tmpl, Subject: subj, Data: data})
			return nil
		},
		SendNotification: func(_ context.Context, targetUserID, _ int64, eventType string, resourceID int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.notifications = append(h.notifications, recordedNotif{UserID: targetUserID, EventType: eventType, ResourceID: resourceID})
			return nil
		},
		LookupUserEmail: func(_ context.Context, userID int64) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.userEmails[userID], nil
		},
		HasUserChargebackHistory: func(_ context.Context, userID int64) (bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, p := range h.payments {
				if p.UserID != nil && *p.UserID == userID && p.Status == billing_models.PayStatusChargeback {
					return true, nil
				}
			}
			for _, s := range h.subs {
				if s.UserID != nil && *s.UserID == userID && s.Status == billing_models.SubStatusRevokedChargeback {
					return true, nil
				}
			}
			return false, nil
		},
		HardBanUserOnChargeback: func(_ context.Context, userID int64, _ string, _ int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.hardBannedUIDs = append(h.hardBannedUIDs, userID)
			return nil
		},
		ReserveRecurringPaymentTx: func(_ context.Context, _ *sql.Tx, rec billing_models.PaymentRecord) (billing_models.PaymentRecord, bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, existing := range h.payments {
				if existing.IdempotencyKey != "" && existing.IdempotencyKey == rec.IdempotencyKey {
					return existing, false, nil
				}
			}
			h.nextID++
			rec.ID = h.nextID
			if rec.ExternalPaymentRef == "" {
				rec.ExternalPaymentRef = "pending:" + rec.IdempotencyKey
			}
			rec.CreatedAtMs = h.now.UnixMilli()
			rec.UpdatedAtMs = h.now.UnixMilli()
			h.payments[rec.ID] = rec
			return rec, true, nil
		},
		FinalizeRecurringPaymentTx: func(_ context.Context, _ *sql.Tx, paymentID int64, extRef, status, reason string, recov bool) (billing_models.PaymentRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			p := h.payments[paymentID]
			if extRef != "" {
				p.ExternalPaymentRef = extRef
			}
			if status != "" {
				p.Status = status
			}
			if reason != "" {
				p.FailureReason = reason
			}
			p.FailureRecoverable = recov
			p.UpdatedAtMs = h.now.UnixMilli()
			h.payments[paymentID] = p
			return p, nil
		},
		ListUserPayments: func(_ context.Context, userID int64, limit, offset int) ([]billing_models.UserPaymentHistoryItem, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.UserPaymentHistoryItem
			for _, p := range h.payments {
				if p.UserID == nil || *p.UserID != userID {
					continue
				}
				item := billing_models.UserPaymentHistoryItem{
					PaymentID:        p.ID,
					SubscriptionID:   p.SubscriptionID,
					Provider:         p.Provider,
					Status:           p.Status,
					Currency:         p.Currency,
					NetAmountMinor:   p.NetAmountMinor,
					VATAmountMinor:   p.VATAmountMinor,
					GrossAmountMinor: p.GrossAmountMinor,
					VATRateBps:       p.VATRateBps,
					FailureReason:    p.FailureReason,
					SettledAtMs:      p.SettledAtMs,
					CreatedAtMs:      p.CreatedAtMs,
				}
				for _, inv := range h.invoices {
					if inv.PaymentID == p.ID {
						idCopy := inv.ID
						item.InvoiceID = &idCopy
						item.InvoiceNumber = inv.InvoiceNumber
						item.InvoiceArchiveStatus = inv.ArchiveStatus
						item.InvoiceDownloadable = inv.ArchiveStatus == billing_models.ArchiveStatusArchived && inv.PDFStorageKey != ""
						break
					}
				}
				for _, cn := range h.creditNotes {
					if cn.PaymentID != nil && *cn.PaymentID == p.ID {
						item.CreditNotes = append(item.CreditNotes, billing_models.PaymentCreditNoteSummary{
							CreditNoteID:     cn.ID,
							CreditNoteNumber: cn.CreditNoteNumber,
							GrossAmountMinor: cn.GrossAmountMinor,
							ArchiveStatus:    cn.ArchiveStatus,
							Downloadable:     cn.ArchiveStatus == billing_models.ArchiveStatusArchived && cn.PDFStorageKey != "",
							IssuedAtMs:       cn.IssuedAtMs,
						})
					}
				}
				out = append(out, item)
			}
			return out, nil
		},
		GetCreditNoteByID: func(_ context.Context, cnID int64) (*billing_models.CreditNoteRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			cn, ok := h.creditNotes[cnID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "credit note not found", nil)
			}
			cp := cn
			return &cp, nil
		},
		ListSubscriptionsDueForRenewal: func(_ context.Context, nowMs int64, _ int) ([]billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.SubscriptionRecord
			for _, s := range h.subs {
				if s.Status == billing_models.SubStatusActive && s.Mode == billing_models.ModeRecurring && !s.CancelAtPeriodEnd && s.MandateID != nil && s.CurrentPeriodEndMs > 0 && s.CurrentPeriodEndMs <= nowMs {
					out = append(out, s)
				}
			}
			return out, nil
		},
		ListExpiryReminderDue: func(_ context.Context, nowMs, windowEndMs int64, _ int) ([]billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.SubscriptionRecord
			for _, s := range h.subs {
				if ((s.Status == billing_models.SubStatusCancelledAtPeriodEnd) || (s.Status == billing_models.SubStatusActive && s.Mode == billing_models.ModeOneOff)) &&
					s.CurrentPeriodEndMs > nowMs && s.CurrentPeriodEndMs <= windowEndMs && s.ExpiryReminderSentAtMs < s.CurrentPeriodStartMs {
					out = append(out, s)
				}
			}
			return out, nil
		},
		MarkExpiryReminderSent: func(_ context.Context, subID, sentAtMs int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			s := h.subs[subID]
			s.ExpiryReminderSentAtMs = sentAtMs
			h.subs[subID] = s
			return nil
		},
		UpsertProductTx: func(_ context.Context, _ *sql.Tx, rec billing_models.ProductRecord) (billing_models.ProductRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			rec.CreatedAtMs = h.now.UnixMilli()
			rec.UpdatedAtMs = h.now.UnixMilli()
			h.products[rec.SKU] = rec
			return rec, nil
		},
		ListProducts: func(_ context.Context, kind string, activeOnly bool, _, _ int) ([]billing_models.ProductRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.ProductRecord
			for _, p := range h.products {
				if kind != "" && p.Kind != kind {
					continue
				}
				if activeOnly && !p.Active {
					continue
				}
				out = append(out, p)
			}
			return out, nil
		},
		CreateOrderTx: func(_ context.Context, _ *sql.Tx, order billing_models.OrderRecord, items []billing_models.OrderItemRecord) (billing_models.OrderRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.nextID++
			order.ID = h.nextID
			order.Items = items
			order.CreatedAtMs = h.now.UnixMilli()
			order.UpdatedAtMs = h.now.UnixMilli()
			h.orders[order.ID] = order
			return order, nil
		},
		UpdateOrderStatusByCheckoutTx: func(_ context.Context, _ *sql.Tx, checkoutID int64, paymentID *int64, status string, fulfilledAtMs int64) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			for id, o := range h.orders {
				if o.CheckoutID != nil && *o.CheckoutID == checkoutID {
					o.PaymentID = paymentID
					o.Status = status
					if fulfilledAtMs > 0 {
						o.FulfilledAtMs = fulfilledAtMs
					}
					h.orders[id] = o
				}
			}
			return nil
		},
		UpdateOrderStatusByPaymentTx: func(_ context.Context, _ *sql.Tx, paymentID int64, status string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			for id, o := range h.orders {
				if o.PaymentID != nil && *o.PaymentID == paymentID {
					o.Status = status
					h.orders[id] = o
				}
			}
			return nil
		},
		ListOrders: func(_ context.Context, userID int64, _, _ int) ([]billing_models.OrderRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.OrderRecord
			for _, o := range h.orders {
				if userID > 0 && (o.UserID == nil || *o.UserID != userID) {
					continue
				}
				out = append(out, o)
			}
			return out, nil
		},
		ListStalePendingPayments: func(_ context.Context, olderThanMs int64, _ int) ([]billing_models.PaymentRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.PaymentRecord
			for _, p := range h.payments {
				if (p.Status == billing_models.PayStatusInitiated || p.Status == billing_models.PayStatusPendingSettlement) && p.UpdatedAtMs <= olderThanMs {
					out = append(out, p)
				}
			}
			return out, nil
		},
		ListStalePendingMandates: func(_ context.Context, olderThanMs int64, _ int) ([]billing_models.MandateRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.MandateRecord
			for _, m := range h.mandates {
				if m.Status == billing_models.MandateStatusPending && m.UpdatedAtMs <= olderThanMs {
					out = append(out, m)
				}
			}
			return out, nil
		},
		ListExpiredGraceSubscriptions: func(_ context.Context, nowMs int64, _ int) ([]billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.SubscriptionRecord
			for _, s := range h.subs {
				if s.Status == billing_models.SubStatusGracePeriod && s.GraceUntilMs > 0 && s.GraceUntilMs <= nowMs {
					out = append(out, s)
				}
			}
			return out, nil
		},
		ListRetryDueSubscriptions: func(_ context.Context, nowMs int64, maxRetries int, _ int) ([]billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.SubscriptionRecord
			for _, s := range h.subs {
				if s.Status == billing_models.SubStatusGracePeriod && s.NextRetryAtMs > 0 && s.NextRetryAtMs <= nowMs && s.RetryCount < maxRetries {
					out = append(out, s)
				}
			}
			return out, nil
		},
		ListExpiredSubscriptions: func(_ context.Context, nowMs int64, _ int) ([]billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.SubscriptionRecord
			for _, s := range h.subs {
				if (s.Status == billing_models.SubStatusCancelledAtPeriodEnd || (s.Status == billing_models.SubStatusActive && s.Mode == billing_models.ModeOneOff)) &&
					s.CurrentPeriodEndMs > 0 && s.CurrentPeriodEndMs <= nowMs {
					out = append(out, s)
				}
			}
			return out, nil
		},
		ListAnnualRenewalReminderDue: func(_ context.Context, winStart, winEnd int64, _ int) ([]billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.SubscriptionRecord
			for _, s := range h.subs {
				if s.Status == billing_models.SubStatusActive && s.Mode == billing_models.ModeRecurring && !s.CancelAtPeriodEnd &&
					s.CurrentPeriodEndMs >= winStart && s.CurrentPeriodEndMs <= winEnd &&
					s.AnnualRenewalNotifiedMs < s.CurrentPeriodStartMs {
					out = append(out, s)
				}
			}
			return out, nil
		},
		ListSEPAPrenotificationDue: func(_ context.Context, winStart, winEnd int64, _ int) ([]billing_models.SubscriptionRecord, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []billing_models.SubscriptionRecord
			for _, s := range h.subs {
				if s.Status == billing_models.SubStatusActive && s.Mode == billing_models.ModeRecurring && !s.CancelAtPeriodEnd &&
					s.MandateID != nil && s.CurrentPeriodEndMs >= winStart && s.CurrentPeriodEndMs <= winEnd &&
					s.SEPAPrenotifiedAtMs < s.CurrentPeriodStartMs {
					out = append(out, s)
				}
			}
			return out, nil
		},
	})
	return h
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneRefundMap(in map[int64]billing_models.RefundRecord) map[int64]billing_models.RefundRecord {
	out := make(map[int64]billing_models.RefundRecord, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneSubMap(in map[int64]billing_models.SubscriptionRecord) map[int64]billing_models.SubscriptionRecord {
	out := make(map[int64]billing_models.SubscriptionRecord, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func clonePayMap(in map[int64]billing_models.PaymentRecord) map[int64]billing_models.PaymentRecord {
	out := make(map[int64]billing_models.PaymentRecord, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneInvMap(in map[int64]billing_models.InvoiceRecord) map[int64]billing_models.InvoiceRecord {
	out := make(map[int64]billing_models.InvoiceRecord, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneCNMap(in map[int64]billing_models.CreditNoteRecord) map[int64]billing_models.CreditNoteRecord {
	out := make(map[int64]billing_models.CreditNoteRecord, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func validConsent() billing_models.ConsentInput {
	return billing_models.ConsentInput{
		TermsVersion:             "2026-06-01",
		TermsAccepted:            true,
		AutoRenewalAccepted:      true,
		WithdrawalWaiverAccepted: true,
		WaiverTextHash:           strings.Repeat("a", 64),
	}
}

func TestBillingService_CreateCheckout_Idempotency_Consent_And_RedirectAllowlist(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	// 1. Redirect allowlist bypass attempts MUST be rejected before touching gateway
	badRedirects := []string{
		"http://numan.app/billing/ok",
		"https://evil.com/billing/ok",
		"https://numan.app.evil.com/billing/ok",
		"https://numan.app@evil.com/billing/ok",
		"https://numan.app\\@evil.com/billing/ok",
		"https://numan.app/ok\r\nX-Injected: 1",
		"//evil.com/ok",
	}
	for _, bad := range badRedirects {
		_, err := h.svc.CreateCheckout(ctx, 42, "FR", "ip_hash_1", "ua_hash_1", "alice@numan.test", billing_models.CreateCheckoutRequest{
			IdempotencyKey: "idem-bad-" + bad,
			PlanCode:       PlanCodePremiumMonthly,
			Currency:       billing_models.CurrencyEUR,
			SuccessURL:     bad,
			CancelURL:      "https://numan.app/billing/cancel",
			Consent:        validConsent(),
		})
		require.Error(t, err, "bad redirect URL %q must be rejected", bad)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeBillingInvalidRedirectURL, appErr.Code)
	}
	assert.Equal(t, 0, h.gw.checkoutCalls)

	// 2. Missing auto-renewal consent on recurring plan rejected with CodeBillingConsentRequired
	badConsent := validConsent()
	badConsent.AutoRenewalAccepted = false
	_, errCons := h.svc.CreateCheckout(ctx, 42, "FR", "ip_hash_1", "ua_hash_1", "alice@numan.test", billing_models.CreateCheckoutRequest{
		IdempotencyKey: "idem-no-consent",
		PlanCode:       PlanCodePremiumMonthly,
		Currency:       billing_models.CurrencyEUR,
		SuccessURL:     "https://numan.app/billing/ok",
		CancelURL:      "https://numan.app/billing/cancel",
		Consent:        badConsent,
	})
	require.Error(t, errCons)
	consErr, ok := numan_error.AsAppError(errCons)
	require.True(t, ok)
	assert.Equal(t, numan_error.CodeBillingConsentRequired, consErr.Code)
	assert.Equal(t, 0, h.gw.checkoutCalls)

	// 3. Valid checkout creates checkout, immutable consent evidence, VAT proof, and durable-medium email
	req := billing_models.CreateCheckoutRequest{
		IdempotencyKey:  "idem-valid-001",
		PlanCode:        PlanCodePremiumMonthly,
		Currency:        billing_models.CurrencyEUR,
		SuccessURL:      "https://numan.app/billing/ok",
		CancelURL:       "https://www.numan.app/billing/cancel",
		BankCountryCode: "FR",
		Consent:         validConsent(),
	}
	resp1, err := h.svc.CreateCheckout(ctx, 42, "FR", "sha256-ip", "sha256-ua", "alice@numan.test", req)
	require.NoError(t, err)
	assert.Equal(t, billing_models.ProviderGoCardless, resp1.Provider)
	assert.Equal(t, 1, h.gw.checkoutCalls)
	require.Len(t, h.consents, 1)
	require.Len(t, h.vatProofs, 1)
	require.Len(t, h.emails, 1)
	assert.Equal(t, billingEmailTemplateDurableMed, h.emails[0].Template)
	require.Len(t, h.durableSentIDs, 1)

	for _, c := range h.consents {
		assert.Equal(t, "2026-06-01", c.TermsVersion)
		assert.Equal(t, strings.Repeat("a", 64), c.WaiverTextHash)
		assert.Equal(t, "sha256-ip", c.IPHash)
		assert.Equal(t, "sha256-ua", c.UAHash)
		assert.Equal(t, h.now.UnixMilli(), c.ConsentedAtMs)
		assert.Greater(t, c.DurableMediumSentAtMs, int64(0))
		assert.Equal(t, variables.BillingStatutoryRetentionUntilMs(h.now), c.RetentionUntilMs)
	}

	// 4. Idempotency replay returns identical checkout WITHOUT calling gateway again
	resp2, err := h.svc.CreateCheckout(ctx, 42, "FR", "sha256-ip", "sha256-ua", "alice@numan.test", req)
	require.NoError(t, err)
	assert.Equal(t, resp1.CheckoutID, resp2.CheckoutID)
	assert.Equal(t, resp1.RedirectURL, resp2.RedirectURL)
	assert.Equal(t, 1, h.gw.checkoutCalls, "idempotent replay must not invoke payment gateway")

	// 5. Reusing idempotency key with conflicting plan returns 409 Conflict
	conflictReq := req
	conflictReq.PlanCode = PlanCodePlusAnnual
	_, errConf := h.svc.CreateCheckout(ctx, 42, "FR", "sha256-ip", "sha256-ua", "alice@numan.test", conflictReq)
	require.Error(t, errConf)
	confErr, ok := numan_error.AsAppError(errConf)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, confErr.HTTPStatus)
}

func TestBillingService_WebhookLifecycle_Duplicate_OutOfOrder_Chargeback_And_LateSettlement(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	// Seed a checkout so settlement activates a subscription and issues a gap-free invoice.
	chkResp, err := h.svc.CreateCheckout(ctx, 42, "FR", "iphash", "uahash", "alice@numan.test", billing_models.CreateCheckoutRequest{
		IdempotencyKey:  "idem-life-1",
		PlanCode:        PlanCodePremiumMonthly,
		Currency:        billing_models.CurrencyEUR,
		SuccessURL:      "https://numan.app/ok",
		CancelURL:       "https://numan.app/cancel",
		BankCountryCode: "FR",
		Consent:         validConsent(),
	})
	require.NoError(t, err)
	chk := h.checkouts[chkResp.CheckoutID]

	// 1. payment.settled -> activates subscription, issues FAC invoice, archives PDF, updates cache + WS
	settledEvt := billing_models.CanonicalWebhookEvent{
		Version:         billing_models.ContractVersionV1,
		EventID:         "ev_settle_1",
		Provider:        billing_models.ProviderGoCardless,
		ExternalRefID:   chk.ExternalRefID,
		EventType:       billing_models.EventPaymentSettled,
		AmountMinor:     999,
		Currency:        billing_models.CurrencyEUR,
		BankCountryCode: "FR",
		IBANHash:        "iban_salted_hash_001",
		OccurredAtMs:    h.now.UnixMilli(),
	}
	ack1, err := h.svc.ProcessCanonicalWebhook(ctx, settledEvt)
	require.NoError(t, err)
	assert.Equal(t, "processed", ack1.Status)
	require.Len(t, h.invoices, 1)

	ent, err := h.svc.GetEntitlement(ctx, 42)
	require.NoError(t, err)
	assert.Equal(t, billing_models.TierPremium, ent.Tier)
	assert.Equal(t, billing_models.SubStatusActive, ent.Status)
	require.Len(t, h.wsEvents, 1)
	assert.Equal(t, variables.NotificationBillingEntitlementUpdated, h.wsEvents[0].EventType)

	// Verify invoice PDF archived in dedicated Billing Vault ONLY
	for _, inv := range h.invoices {
		assert.Equal(t, billing_models.ArchiveStatusArchived, inv.ArchiveStatus)
		assert.True(t, h.pools.BillingVault.HasObject(infraMinio.BillingVaultBucketName(), inv.PDFStorageKey))
	}
	assert.Empty(t, h.pools.LegalVault.Buckets)

	// 2. Duplicate webhook idempotency -> returns "duplicate", zero extra invoices/WS
	ackDup, err := h.svc.ProcessCanonicalWebhook(ctx, settledEvt)
	require.NoError(t, err)
	assert.Equal(t, "duplicate", ackDup.Status)
	assert.Len(t, h.invoices, 1)
	assert.Len(t, h.wsEvents, 1)

	// 3. Out-of-order earlier event (payment.pending after payment.settled) -> safely ignored!
	pendingLate := settledEvt
	pendingLate.EventID = "ev_pending_late"
	pendingLate.EventType = billing_models.EventPaymentPending
	ackOOO, err := h.svc.ProcessCanonicalWebhook(ctx, pendingLate)
	require.NoError(t, err)
	assert.Equal(t, "ignored", ackOOO.Status)
	entAfterOOO, _ := h.svc.GetEntitlement(ctx, 42)
	assert.Equal(t, billing_models.TierPremium, entAfterOOO.Tier)

	// 4. payment.chargeback -> immediately revokes entitlement, blacklists IBAN, issues AVO credit note
	cbEvt := settledEvt
	cbEvt.EventID = "ev_chargeback_1"
	cbEvt.EventType = billing_models.EventPaymentChargeback
	cbEvt.FailureReason = "MD01_unauthorized_debit"
	ackCB, err := h.svc.ProcessCanonicalWebhook(ctx, cbEvt)
	require.NoError(t, err)
	assert.Equal(t, "processed", ackCB.Status)

	entCB, _ := h.svc.GetEntitlement(ctx, 42)
	assert.Equal(t, billing_models.TierFree, entCB.Tier)
	assert.Equal(t, billing_models.SubStatusRevokedChargeback, entCB.Status)
	assert.Equal(t, int64(0), entCB.ValidUntilMs)
	assert.Contains(t, h.ibanBlacklist, "iban_salted_hash_001")
	require.Len(t, h.creditNotes, 1)
	for _, cn := range h.creditNotes {
		assert.True(t, strings.HasPrefix(cn.CreditNoteNumber, "AVO-2026-"))
		assert.Equal(t, int64(-999), cn.GrossAmountMinor)
		assert.Equal(t, billing_models.ArchiveStatusArchived, cn.ArchiveStatus)
	}

	// 5. Late payment.settled AFTER revoked_chargeback MUST NEVER reactivate subscription!
	lateSettle := settledEvt
	lateSettle.EventID = "ev_late_settle_after_cb"
	lateSettle.EventType = billing_models.EventPaymentSettled
	ackLate, err := h.svc.ProcessCanonicalWebhook(ctx, lateSettle)
	require.NoError(t, err)
	assert.Equal(t, "ignored", ackLate.Status)

	entAfterLate, _ := h.svc.GetEntitlement(ctx, 42)
	assert.Equal(t, billing_models.TierFree, entAfterLate.Tier)
	assert.Equal(t, billing_models.SubStatusRevokedChargeback, entAfterLate.Status)
}

func TestBillingService_RecoverableRejectionGracePeriod_And_PermanentMandateRejection(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	// Seed active subscription + mandate + pending renewal payment
	uid := int64(42)
	mnd := billing_models.MandateRecord{
		ID:                 10,
		UserID:             &uid,
		Provider:           billing_models.ProviderGoCardless,
		ExternalMandateRef: "MD-10",
		MandateRUM:         "RUM-10",
		Status:             billing_models.MandateStatusActive,
	}
	h.mandates[10] = mnd
	sub := billing_models.SubscriptionRecord{
		ID:                   20,
		UserID:               &uid,
		Provider:             billing_models.ProviderGoCardless,
		PlanCode:             PlanCodePlusMonthly,
		Tier:                 billing_models.TierPlus,
		Mode:                 billing_models.ModeRecurring,
		Status:               billing_models.SubStatusActive,
		MandateID:            int64Ptr(10),
		Currency:             billing_models.CurrencyEUR,
		GrossAmountMinor:     499,
		CurrentPeriodStartMs: h.now.UnixMilli() - 20*24*time.Hour.Milliseconds(),
		CurrentPeriodEndMs:   h.now.UnixMilli() + 10*24*time.Hour.Milliseconds(),
		Version:              1,
	}
	h.subs[20] = sub
	h.payments[30] = billing_models.PaymentRecord{
		ID:                 30,
		UserID:             &uid,
		SubscriptionID:     int64Ptr(20),
		Provider:           billing_models.ProviderGoCardless,
		ExternalPaymentRef: "PM-RENEW-1",
		Status:             billing_models.PayStatusPendingSettlement,
		Currency:           billing_models.CurrencyEUR,
		GrossAmountMinor:   499,
	}

	// 1. Recoverable rejection -> enters grace_period (SEPAGracePeriodHours) + schedules retry + notifies customer
	ackRec, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version:       billing_models.ContractVersionV1,
		EventID:       "ev_fail_rec_1",
		Provider:      billing_models.ProviderGoCardless,
		ExternalRefID: "PM-RENEW-1",
		EventType:     billing_models.EventPaymentFailedRecover,
		FailureReason: "AM04_insufficient_funds",
		OccurredAtMs:  h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, "processed", ackRec.Status)

	updatedSub := h.subs[20]
	assert.Equal(t, billing_models.SubStatusGracePeriod, updatedSub.Status)
	expectedGrace := h.now.UnixMilli() + (time.Duration(variables.SEPAGracePeriodHours) * time.Hour).Milliseconds()
	assert.Equal(t, expectedGrace, updatedSub.GraceUntilMs)
	assert.Greater(t, updatedSub.NextRetryAtMs, h.now.UnixMilli())

	// Tier preserved during grace period
	entGrace, _ := h.svc.GetEntitlement(ctx, 42)
	assert.Equal(t, billing_models.TierPlus, entGrace.Tier)
	assert.Equal(t, billing_models.SubStatusGracePeriod, entGrace.Status)
	assert.NotEmpty(t, h.notifications)
	assert.NotEmpty(t, h.emails)

	// 2. Permanent mandate failure -> immediately transitions to suspended (TierFree)
	ackMndFail, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version:       billing_models.ContractVersionV1,
		EventID:       "ev_mnd_fail_1",
		Provider:      billing_models.ProviderGoCardless,
		ExternalRefID: "MD-10",
		EventType:     billing_models.EventMandateFailed,
		FailureReason: "AC04_closed_account",
		OccurredAtMs:  h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, "processed", ackMndFail.Status)
	assert.Equal(t, billing_models.SubStatusSuspended, h.subs[20].Status)
	assert.Equal(t, billing_models.MandateStatusFailed, h.mandates[10].Status)

	entSusp, _ := h.svc.GetEntitlement(ctx, 42)
	assert.Equal(t, billing_models.TierFree, entSusp.Tier)
	assert.Equal(t, billing_models.SubStatusSuspended, entSusp.Status)
}

func TestBillingService_DBRollback_Returns503_NoCacheOrWSLeaks(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	uid := int64(42)
	h.subs[20] = billing_models.SubscriptionRecord{
		ID:               20,
		UserID:           &uid,
		Provider:         billing_models.ProviderMollie,
		PlanCode:         PlanCodePremiumMonthly,
		Tier:             billing_models.TierPremium,
		Mode:             billing_models.ModeRecurring,
		Status:           billing_models.SubStatusPendingMandate,
		Currency:         billing_models.CurrencyEUR,
		GrossAmountMinor: 999,
	}
	h.payments[30] = billing_models.PaymentRecord{
		ID:                 30,
		UserID:             &uid,
		SubscriptionID:     int64Ptr(20),
		Provider:           billing_models.ProviderMollie,
		ExternalPaymentRef: "tr_db_fail",
		Status:             billing_models.PayStatusPendingSettlement,
		Currency:           billing_models.CurrencyEUR,
		GrossAmountMinor:   999,
	}

	// Inject DB failure mid-transaction (after payment upsert, during subscription update)
	h.failOnUpsert = numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "deadlock detected", nil)

	_, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version:       billing_models.ContractVersionV1,
		EventID:       "ev_tx_rollback",
		Provider:      billing_models.ProviderMollie,
		ExternalRefID: "tr_db_fail",
		EventType:     billing_models.EventPaymentSettled,
		AmountMinor:   999,
		Currency:      billing_models.CurrencyEUR,
		OccurredAtMs:  h.now.UnixMilli(),
	})
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusServiceUnavailable, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeServiceUnavailable, appErr.Code)

	// CRITICAL INVARIANTS: DB rolled back AND zero cache/WS/email/vault side effects!
	assert.Empty(t, h.entitlements, "cache must NOT be updated when DB tx fails")
	assert.Empty(t, h.wsEvents, "WebSocket must NOT publish when DB tx fails")
	assert.Empty(t, h.emails, "emails must NOT send when DB tx fails")
	assert.Empty(t, h.invoices, "invoices must NOT persist when DB tx rolls back")
	assert.Empty(t, h.pools.BillingVault.Buckets, "PDF must NOT be uploaded to vault when DB tx rolls back")
	assert.Equal(t, billing_models.PayStatusPendingSettlement, h.payments[30].Status)
}

func TestBillingService_ConcurrentWebhookProcessing_NoDuplicateInvoices(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	uid := int64(42)
	h.subs[1] = billing_models.SubscriptionRecord{
		ID:               1,
		UserID:           &uid,
		Provider:         billing_models.ProviderGoCardless,
		PlanCode:         PlanCodePlusMonthly,
		Tier:             billing_models.TierPlus,
		Mode:             billing_models.ModeRecurring,
		Status:           billing_models.SubStatusPendingMandate,
		Currency:         billing_models.CurrencyEUR,
		GrossAmountMinor: 499,
	}
	h.payments[1] = billing_models.PaymentRecord{
		ID:                 1,
		UserID:             &uid,
		SubscriptionID:     int64Ptr(1),
		Provider:           billing_models.ProviderGoCardless,
		ExternalPaymentRef: "PM-CONC-1",
		Status:             billing_models.PayStatusPendingSettlement,
		Currency:           billing_models.CurrencyEUR,
		NetAmountMinor:     499,
		GrossAmountMinor:   499,
		FXRateMicros:       FXRateMicrosScale,
		EURNetAmountMinor:  499,
		TaxCountryCode:     "FR",
	}

	const goroutines = 12
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		processed int
		dups      int
	)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ack, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
				Version:       billing_models.ContractVersionV1,
				EventID:       "ev_same_concurrent",
				Provider:      billing_models.ProviderGoCardless,
				ExternalRefID: "PM-CONC-1",
				EventType:     billing_models.EventPaymentSettled,
				AmountMinor:   499,
				Currency:      billing_models.CurrencyEUR,
				OccurredAtMs:  h.now.UnixMilli(),
			})
			require.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			switch ack.Status {
			case "processed":
				processed++
			case "duplicate":
				dups++
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, processed)
	assert.Equal(t, goroutines-1, dups)
	assert.Len(t, h.invoices, 1, "concurrent duplicate webhooks must emit strictly ONE invoice")
}

func TestBillingService_CancelSubscription_And_AdminRefund_RouteToOriginalProvider(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	// Active provider switched to Mollie, while user's historical subscription & payment belong to GoCardless!
	h.gw.activeProvider = billing_models.ProviderMollie

	uid := int64(42)
	periodEnd := h.now.Add(20 * 24 * time.Hour).UnixMilli()
	h.mandates[5] = billing_models.MandateRecord{
		ID:                 5,
		UserID:             &uid,
		Provider:           billing_models.ProviderGoCardless,
		ExternalMandateRef: "MD-ORIG-GC",
		MandateRUM:         "RUM-ORIG-GC",
		Status:             billing_models.MandateStatusActive,
	}
	h.subs[50] = billing_models.SubscriptionRecord{
		ID:                   50,
		UserID:               &uid,
		Provider:             billing_models.ProviderGoCardless,
		PlanCode:             PlanCodePremiumAnnual,
		Tier:                 billing_models.TierPremium,
		Mode:                 billing_models.ModeRecurring,
		Status:               billing_models.SubStatusActive,
		MandateID:            int64Ptr(5),
		Currency:             billing_models.CurrencyEUR,
		GrossAmountMinor:     9990,
		CurrentPeriodStartMs: h.now.Add(-10 * 24 * time.Hour).UnixMilli(),
		CurrentPeriodEndMs:   periodEnd,
		Version:              2,
	}
	h.payments[60] = billing_models.PaymentRecord{
		ID:                 60,
		UserID:             &uid,
		SubscriptionID:     int64Ptr(50),
		Provider:           billing_models.ProviderGoCardless,
		ExternalPaymentRef: "PM-ORIG-GC",
		Status:             billing_models.PayStatusSettled,
		Currency:           billing_models.CurrencyEUR,
		GrossAmountMinor:   9990,
	}

	// Cancel at period end (Immediate: false)
	cancelResp, err := h.svc.CancelSubscription(ctx, 42, "alice@numan.test", billing_models.CancelSubscriptionRequest{
		SubscriptionID: 50,
		Immediate:      false,
		Reason:         "user_requested",
	})
	require.NoError(t, err)
	assert.Equal(t, billing_models.SubStatusCancelledAtPeriodEnd, cancelResp.Status)
	assert.True(t, cancelResp.CancelAtPeriodEnd)
	assert.Equal(t, periodEnd, cancelResp.CurrentPeriodEndMs)

	// Verified routed to ORIGINAL provider ("gocardless"), NOT active provider ("mollie")!
	require.Len(t, h.gw.cancelMandateCmds, 1)
	assert.Equal(t, billing_models.ProviderGoCardless, h.gw.cancelMandateCmds[0].Provider)
	assert.Equal(t, "MD-ORIG-GC", h.gw.cancelMandateCmds[0].ExternalMandateRef)

	// Access preserved until period end
	ent, _ := h.svc.GetEntitlement(ctx, 42)
	assert.Equal(t, billing_models.TierPremium, ent.Tier)
	assert.Equal(t, billing_models.SubStatusCancelledAtPeriodEnd, ent.Status)
	assert.Equal(t, periodEnd, ent.ValidUntilMs)

	// Immediate cancellation confirmation email sent
	require.Len(t, h.emails, 1)
	assert.Equal(t, billingEmailTemplateCancelled, h.emails[0].Template)

	// Admin refund also routes to ORIGINAL payment provider ("gocardless")
	refRes, err := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		IdempotencyKey: "refund-idem-1",
		PaymentID:      60,
		AmountMinor:    0, // full refund
		Reason:         "commercial_goodwill",
	})
	require.NoError(t, err)
	assert.Equal(t, billing_models.ProviderGoCardless, refRes.Provider)
	require.Len(t, h.gw.refundCmds, 1)
	assert.Equal(t, billing_models.ProviderGoCardless, h.gw.refundCmds[0].Provider)
	assert.Equal(t, int64(9990), h.gw.refundCmds[0].AmountMinor)
}

func TestBillingService_ActiveReconciliationJobs(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	uid := int64(42)
	staleTime := h.now.Add(-5 * time.Hour).UnixMilli()

	// 1. Stale pending payment -> ReconcilePendingSettlements settles & invoices it
	h.subs[101] = billing_models.SubscriptionRecord{
		ID: 101, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePlusMonthly,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusPendingMandate,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, GrossAmountMinor: 499, TaxCountryCode: "FR",
	}
	h.payments[101] = billing_models.PaymentRecord{
		ID: 101, UserID: &uid, SubscriptionID: int64Ptr(101), Provider: billing_models.ProviderGoCardless,
		ExternalPaymentRef: "PM-STALE-1", Status: billing_models.PayStatusPendingSettlement,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, GrossAmountMinor: 499,
		FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 499, TaxCountryCode: "FR", UpdatedAtMs: staleTime,
	}
	h.gw.statusResponses["payment:PM-STALE-1"] = billing_models.StatusResult{
		Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderGoCardless,
		ResourceType: billing_models.ResourcePayment, ExternalRefID: "PM-STALE-1",
		CanonicalStatus: billing_models.PayStatusSettled, AmountMinor: 499, Currency: billing_models.CurrencyEUR,
		UpdatedAtMs: h.now.UnixMilli(),
	}

	nPay, err := h.svc.ReconcilePendingSettlements(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, nPay)
	assert.Equal(t, billing_models.PayStatusSettled, h.payments[101].Status)
	assert.Equal(t, billing_models.SubStatusActive, h.subs[101].Status)

	// Re-running reconciliation is idempotent (0 processed)
	nPay2, err := h.svc.ReconcilePendingSettlements(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, nPay2)

	// 2. Stale pending mandate -> ReconcilePendingMandates activates it
	h.mandates[201] = billing_models.MandateRecord{
		ID: 201, UserID: &uid, Provider: billing_models.ProviderGoCardless, ExternalMandateRef: "MD-STALE-1",
		Status: billing_models.MandateStatusPending, UpdatedAtMs: staleTime,
	}
	h.gw.statusResponses["mandate:MD-STALE-1"] = billing_models.StatusResult{
		Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderGoCardless,
		ResourceType: billing_models.ResourceMandate, ExternalRefID: "MD-STALE-1",
		CanonicalStatus: billing_models.MandateStatusActive, MandateRUM: "RUM-201", UpdatedAtMs: h.now.UnixMilli(),
	}
	nMnd, err := h.svc.ReconcilePendingMandates(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, nMnd)
	assert.Equal(t, billing_models.MandateStatusActive, h.mandates[201].Status)

	// 3. ProcessGracePeriodAndRetries: 1 expired grace -> suspended, 1 retry-due -> retry_count++
	h.subs[301] = billing_models.SubscriptionRecord{
		ID: 301, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePlusMonthly,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusGracePeriod,
		GraceUntilMs: h.now.Add(-1 * time.Hour).UnixMilli(), NextRetryAtMs: h.now.Add(-2 * time.Hour).UnixMilli(),
	}
	h.subs[302] = billing_models.SubscriptionRecord{
		ID: 302, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePlusMonthly,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusGracePeriod,
		GraceUntilMs: h.now.Add(24 * time.Hour).UnixMilli(), NextRetryAtMs: h.now.Add(-10 * time.Minute).UnixMilli(),
		RetryCount: 0,
	}
	nGrace, err := h.svc.ProcessGracePeriodAndRetries(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, nGrace)
	assert.Equal(t, billing_models.SubStatusSuspended, h.subs[301].Status)
	assert.Equal(t, 1, h.subs[302].RetryCount)

	// 4. ExpireEndedSubscriptions
	h.subs[401] = billing_models.SubscriptionRecord{
		ID: 401, UserID: &uid, Provider: billing_models.ProviderMollie, PlanCode: PlanCodePlusPass30D,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeOneOff, Status: billing_models.SubStatusActive,
		CurrentPeriodEndMs: h.now.Add(-1 * time.Minute).UnixMilli(),
	}
	nExp, err := h.svc.ExpireEndedSubscriptions(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, nExp)
	assert.Equal(t, billing_models.SubStatusExpired, h.subs[401].Status)

	// 5. Loi Chatel annual renewal reminder (sent once idempotently)
	h.subs[501] = billing_models.SubscriptionRecord{
		ID: 501, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePremiumAnnual,
		Tier: billing_models.TierPremium, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusActive,
		Currency: billing_models.CurrencyEUR, GrossAmountMinor: 9990,
		CurrentPeriodStartMs: h.now.Add(-300 * 24 * time.Hour).UnixMilli(),
		CurrentPeriodEndMs:   h.now.Add(60 * 24 * time.Hour).UnixMilli(),
	}
	nChatel, err := h.svc.SendLoiChatelAnnualReminders(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, nChatel)
	assert.Equal(t, h.now.UnixMilli(), h.subs[501].AnnualRenewalNotifiedMs)
	nChatel2, err := h.svc.SendLoiChatelAnnualReminders(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, nChatel2)

	// 6. SEPA pre-notification (sent once idempotently with RUM)
	h.subs[601] = billing_models.SubscriptionRecord{
		ID: 601, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePlusMonthly,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusActive,
		MandateID: int64Ptr(201), Currency: billing_models.CurrencyEUR, GrossAmountMinor: 499,
		CurrentPeriodStartMs: h.now.Add(-20 * 24 * time.Hour).UnixMilli(),
		CurrentPeriodEndMs:   h.now.Add(5 * 24 * time.Hour).UnixMilli(),
	}
	nSepa, err := h.svc.SendSEPAPrenotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, nSepa)
	assert.Equal(t, h.now.UnixMilli(), h.subs[601].SEPAPrenotifiedAtMs)
	nSepa2, err := h.svc.SendSEPAPrenotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, nSepa2)
}

func TestBillingService_DuplicateCreditNotePreventedOnRefundThenChargeback(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	uid := int64(42)
	subID := int64(50)

	h.subs[subID] = billing_models.SubscriptionRecord{
		ID: subID, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePlusMonthly,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusActive,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, GrossAmountMinor: 499, TaxCountryCode: "FR",
		Version: 1,
	}
	h.payments[70] = billing_models.PaymentRecord{
		ID: 70, UserID: &uid, SubscriptionID: &subID, Provider: billing_models.ProviderGoCardless,
		ExternalPaymentRef: "PM-DUP-CN", Status: billing_models.PayStatusSettled, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 499, GrossAmountMinor: 499, FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 499,
		TaxCountryCode: "FR", SettledAtMs: h.now.UnixMilli(),
	}
	h.invoices[80] = billing_models.InvoiceRecord{
		ID: 80, InvoiceNumber: "FAC-2026-000080", FiscalYear: 2026, UserID: &uid, PaymentID: 70,
		SubscriptionID: &subID, Provider: billing_models.ProviderGoCardless, ExternalRefID: "PM-DUP-CN",
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, GrossAmountMinor: 499, FXRateMicros: FXRateMicrosScale,
		EURNetAmountMinor: 499, CustomerCountryCode: "FR", FranchiseApplied: true, LegalMention: LegalMentionFRFranchise,
		IssuedAtMs: h.now.UnixMilli(), SettledAtMs: h.now.UnixMilli(), ArchiveStatus: billing_models.ArchiveStatusArchived,
	}

	// 1. Refund webhook issues the sole credit note AVO-2026-000001.
	ack1, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "evt-refund-1",
		Provider: billing_models.ProviderGoCardless, ExternalRefID: "PM-DUP-CN",
		EventType: billing_models.EventPaymentRefunded, AmountMinor: 499, Currency: billing_models.CurrencyEUR,
		OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, "processed", ack1.Status)
	require.Len(t, h.creditNotes, 1)

	// 2. Even if chargeback handler is invoked directly for the same payment/invoice, a duplicate credit note MUST NOT be created.
	var actions webhookPostCommitActions
	subCopy := h.subs[subID]
	err = h.svc.handlePaymentChargebackTx(ctx, nil, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "evt-cb-after-refund",
		Provider: billing_models.ProviderGoCardless, ExternalRefID: "PM-DUP-CN",
		EventType: billing_models.EventPaymentChargeback, AmountMinor: 499, Currency: billing_models.CurrencyEUR,
		OccurredAtMs: h.now.UnixMilli(),
	}, h.payments[70], &subCopy, h.now.UnixMilli(), &actions)
	require.NoError(t, err)
	assert.Len(t, h.creditNotes, 1, "original invoice must never receive a second full credit note")
	assert.Equal(t, billing_models.SubStatusRevokedChargeback, h.subs[subID].Status)
}

func TestBillingService_CancelSubscription_OptimisticLockPreventsOverwritingChargeback(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	uid := int64(42)
	mndID := int64(11)
	subID := int64(22)

	h.mandates[mndID] = billing_models.MandateRecord{
		ID: mndID, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		ExternalMandateRef: "MD-RACE", Status: billing_models.MandateStatusActive,
	}
	h.subs[subID] = billing_models.SubscriptionRecord{
		ID: subID, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePlusMonthly,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusActive,
		MandateID: &mndID, Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, GrossAmountMinor: 499,
		TaxCountryCode: "FR", CurrentPeriodEndMs: h.now.Add(15 * 24 * time.Hour).UnixMilli(),
		Version: 3,
	}

	// Simulate a concurrent chargeback committing (version 3 -> 4, status -> revoked_chargeback)
	// while CancelSubscription is waiting on the outbound PSP CancelMandate call.
	origCancel := h.svc.deps.PaymentClient
	h.svc.deps.PaymentClient = &hookedCancelGateway{
		PaymentGatewayClient: origCancel,
		onCancel: func() {
			h.mu.Lock()
			s := h.subs[subID]
			s.Status = billing_models.SubStatusRevokedChargeback
			s.Version = 4
			h.subs[subID] = s
			h.mu.Unlock()
		},
	}

	_, err := h.svc.CancelSubscription(ctx, uid, "alice@numan.test", billing_models.CancelSubscriptionRequest{
		SubscriptionID: subID,
		Immediate:      false,
		Reason:         "user_requested",
	})
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	assert.Equal(t, billing_models.SubStatusRevokedChargeback, h.subs[subID].Status, "chargeback revocation must not be overwritten by concurrent cancel")
	assert.Equal(t, int64(4), h.subs[subID].Version)
}

type hookedCancelGateway struct {
	PaymentGatewayClient
	onCancel func()
}

func (g *hookedCancelGateway) CancelMandate(ctx context.Context, cmd billing_models.CancelMandateCommand) (billing_models.CancelMandateResult, error) {
	if g.onCancel != nil {
		g.onCancel()
	}
	return g.PaymentGatewayClient.CancelMandate(ctx, cmd)
}

func TestBillingService_M3_PartialRefunds_OverRefund_Idempotency_And_Concurrency(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	uid := int64(42)

	h.payments[901] = billing_models.PaymentRecord{
		ID: 901, UserID: &uid, Provider: billing_models.ProviderMollie, ExternalPaymentRef: "tr_partial_901",
		Status: billing_models.PayStatusSettled, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000,
		FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 833, TaxCountryCode: "FR",
	}

	// 1. First partial refund of 400 minor units succeeds.
	r1, err := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 901, AmountMinor: 400, IdempotencyKey: "ref-901-part-1", Reason: "partial_goodwill_1",
	})
	require.NoError(t, err)
	assert.Equal(t, "re_001", r1.ExternalRefundRef)
	assert.Len(t, h.gw.refundCmds, 1)

	// 2. Idempotent retry with same key replays recorded result WITHOUT re-invoking PSP.
	r1Replay, err := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 901, AmountMinor: 400, IdempotencyKey: "ref-901-part-1", Reason: "partial_goodwill_1",
	})
	require.NoError(t, err)
	assert.Equal(t, r1.ExternalRefundRef, r1Replay.ExternalRefundRef)
	assert.Len(t, h.gw.refundCmds, 1, "idempotent replay must not invoke PSP a second time")

	// 3. Reusing the same idempotency key with a DIFFERENT amount is rejected with 409 Conflict.
	_, errMismatch := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 901, AmountMinor: 250, IdempotencyKey: "ref-901-part-1", Reason: "tampered",
	})
	require.Error(t, errMismatch)
	appErr, ok := numan_error.AsAppError(errMismatch)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, appErr.HTTPStatus)

	// 4. Exceeding remaining refundable balance (remaining = 600, requested = 601) is rejected BEFORE calling PSP.
	_, errOver := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 901, AmountMinor: 601, IdempotencyKey: "ref-901-over", Reason: "too_much",
	})
	require.Error(t, errOver)
	assert.Len(t, h.gw.refundCmds, 1, "over-refund must never reach PSP")

	// 5. Concurrent partial refunds (2 goroutines each requesting 400 against 600 remaining):
	//    synchronization barrier proves EXACTLY ONE succeeds and ONE is rejected (cumulative <= 1000).
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		rejected  atomic.Int32
	)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errC := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
				PaymentID: 901, AmountMinor: 400, IdempotencyKey: fmt.Sprintf("ref-901-conc-%d", idx), Reason: "concurrent_partial",
			})
			if errC == nil {
				succeeded.Add(1)
			} else {
				rejected.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int32(1), succeeded.Load())
	assert.Equal(t, int32(1), rejected.Load())

	// 6. Definitive 4xx PSP rejection releases the reserved balance (status = failed) so a subsequent retry can use remaining 200.
	h.gw.mu.Lock()
	h.gw.refundErr = numan_error.NewBadRequest(numan_error.CodeBillingPaymentGatewayError, "provider rejected", nil)
	h.gw.mu.Unlock()
	_, err4xx := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 901, AmountMinor: 200, IdempotencyKey: "ref-901-4xx", Reason: "rejected_once",
	})
	require.Error(t, err4xx)

	// Clear error: remaining 200 (AmountMinor: 0 defaults to full remaining balance) succeeds!
	h.gw.mu.Lock()
	h.gw.refundErr = nil
	h.gw.mu.Unlock()
	rFinal, errFinal := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 901, AmountMinor: 0, IdempotencyKey: "ref-901-final-rem", Reason: "final_remainder",
	})
	require.NoError(t, errFinal)
	assert.NotEmpty(t, rFinal.ExternalRefundRef)

	// 7. Payment balance is now 0 -> any further refund fails with 409 Conflict.
	_, errZero := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 901, AmountMinor: 1, IdempotencyKey: "ref-901-exhausted", Reason: "after_zero",
	})
	require.Error(t, errZero)
	appErrZero, ok := numan_error.AsAppError(errZero)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, appErrZero.HTTPStatus)

	// 8. Transient 5xx error marks reservation ambiguous (fail-safe: blocks another refund from exceeding balance).
	h.payments[902] = billing_models.PaymentRecord{
		ID: 902, UserID: &uid, Provider: billing_models.ProviderGoCardless, ExternalPaymentRef: "PM-902",
		Status: billing_models.PayStatusSettled, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 500, GrossAmountMinor: 500, FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 500, TaxCountryCode: "FR",
	}
	h.gw.mu.Lock()
	h.gw.refundErr = numan_error.NewAppError(http.StatusBadGateway, numan_error.CodeBillingPaymentGatewayError, "upstream timeout", nil)
	h.gw.mu.Unlock()
	_, err5xx := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 902, AmountMinor: 500, IdempotencyKey: "ref-902-timeout", Reason: "timeout_case",
	})
	require.Error(t, err5xx)
	// Subsequent refund for full 500 is blocked because 500 is locked as ambiguous!
	h.gw.mu.Lock()
	h.gw.refundErr = nil
	h.gw.mu.Unlock()
	_, errBlocked := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 902, AmountMinor: 500, IdempotencyKey: "ref-902-second", Reason: "should_block",
	})
	require.Error(t, errBlocked)
}

func TestBillingService_M4_CHFEURIntegerConversion_NeverOneToOne(t *testing.T) {
	// 1. Direct EUR -> CHF rate: 1 EUR = 0.935000 CHF -> EUR 100.00 (10000) = CHF 93.50 (9350), never 10000.
	chfDirect, err := ConvertEURToCHFMinor(10000, 935_000, false)
	require.NoError(t, err)
	assert.Equal(t, int64(9350), chfDirect)
	assert.NotEqual(t, int64(10000), chfDirect)

	// 2. Inverse CHF -> EUR rate: 1 CHF = 1.065000 EUR -> EUR 106.50 (10650) = CHF 100.00 (10000).
	chfInverse, err := ConvertEURToCHFMinor(10650, 1_065_000, true)
	require.NoError(t, err)
	assert.Equal(t, int64(10000), chfInverse)

	// 3. Half-up rounding exactness: EUR 1.00 (100) * 0.935500 = 93.55 -> 94 minor units.
	chfRounded, err := ConvertEURToCHFMinor(100, 935_500, false)
	require.NoError(t, err)
	assert.Equal(t, int64(94), chfRounded)

	// 4. Fail-closed on zero or negative FX rates.
	_, errZero := ConvertEURToCHFMinor(10000, 0, false)
	require.Error(t, errZero)
	_, errNeg := ConvertEURToCHFMinor(10000, -500_000, true)
	require.Error(t, errNeg)
}
