package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

const (
	// HeaderMockSignature carries the hex HMAC-SHA256 signature on mock PSP webhooks.
	HeaderMockSignature = "X-Mock-Signature"
)

type mockPaymentRecord struct {
	ExternalRefID   string
	Status          string
	AmountMinor     int64
	RefundedMinor   int64
	Currency        string
	BankCountryCode string
	IBANHash        string
	FailureReason   string
	UpdatedAtMs     int64
}

type mockRefundRecord struct {
	ExternalRefundRef  string
	ExternalPaymentRef string
	Status             string
	AmountMinor        int64
	Currency           string
	UpdatedAtMs        int64
}

type mockMandateRecord struct {
	ExternalMandateRef string
	MandateRUM         string
	Status             string
	BankCountryCode    string
	IBANHash           string
	UpdatedAtMs        int64
}

// MockGateway is a full thread-safe deterministic in-memory PaymentGateway for
// local development, CI, and end-to-end tests.
type MockGateway struct {
	mu             sync.RWMutex
	secretActive   string
	secretPrevious string
	ibanHasher     *iban.Hasher
	healthy        bool
	nowFn          func() time.Time
	seq            int64

	idempCheckouts map[string]contract.CheckoutSession
	idempMandates  map[string]contract.MandateResult
	idempCharges   map[string]contract.RecurringChargeResult
	idempRefunds   map[string]contract.RefundResult
	payments       map[string]*mockPaymentRecord
	mandates       map[string]*mockMandateRecord
	refunds        map[string]*mockRefundRecord
}

// NewMockGateway constructs a deterministic MockGateway with dual webhook secret support.
func NewMockGateway(secretActive, secretPrevious string, hasher *iban.Hasher) (*MockGateway, error) {
	if len(secretActive) < 16 {
		return nil, errors.New("mock active webhook secret must be at least 16 characters")
	}
	if hasher == nil {
		return nil, errors.New("iban hasher is required")
	}
	return &MockGateway{
		secretActive:   secretActive,
		secretPrevious: secretPrevious,
		ibanHasher:     hasher,
		healthy:        true,
		nowFn:          time.Now,
		idempCheckouts: make(map[string]contract.CheckoutSession),
		idempMandates:  make(map[string]contract.MandateResult),
		idempCharges:   make(map[string]contract.RecurringChargeResult),
		idempRefunds:   make(map[string]contract.RefundResult),
		payments:       make(map[string]*mockPaymentRecord),
		mandates:       make(map[string]*mockMandateRecord),
		refunds:        make(map[string]*mockRefundRecord),
	}, nil
}

// Name returns the canonical provider name ("mock").
func (m *MockGateway) Name() string {
	return contract.ProviderMock
}

// SetHealthy toggles the mock provider's health check state.
func (m *MockGateway) SetHealthy(ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.healthy = ok
}

// RotateWebhookSecrets updates active and previous webhook secrets safely.
func (m *MockGateway) RotateWebhookSecrets(active, previous string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.secretActive = active
	m.secretPrevious = previous
}

// SeedPayment inserts or updates an in-memory payment record for testing.
func (m *MockGateway) SeedPayment(refID, canonicalStatus string, amountMinor int64, currency, rawIBAN string) error {
	var ibanHash, bankCountry string
	if strings.TrimSpace(rawIBAN) != "" {
		var err error
		ibanHash, bankCountry, err = m.ibanHasher.Hash(rawIBAN)
		if err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.payments[refID] = &mockPaymentRecord{
		ExternalRefID:   refID,
		Status:          canonicalStatus,
		AmountMinor:     amountMinor,
		Currency:        currency,
		BankCountryCode: bankCountry,
		IBANHash:        ibanHash,
		UpdatedAtMs:     m.nowFn().UTC().UnixMilli(),
	}
	return nil
}

// CreateCheckout deterministically creates (or replays by idempotency key) a checkout session.
func (m *MockGateway) CreateCheckout(_ context.Context, cmd contract.CheckoutCommand) (contract.CheckoutSession, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CheckoutSession{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.idempCheckouts[cmd.IdempotencyKey]; ok {
		return existing, nil
	}
	m.seq++
	now := m.nowFn().UTC()
	sessionID := fmt.Sprintf("mock_sess_%d_%d", cmd.CheckoutID, m.seq)
	payRef := fmt.Sprintf("mock_pay_%d_%d", cmd.CheckoutID, m.seq)
	mandateID := ""
	mandateRUM := ""
	if cmd.Mode == contract.ModeRecurring {
		mandateID = fmt.Sprintf("mock_md_%d_%d", cmd.CheckoutID, m.seq)
		mandateRUM = fmt.Sprintf("RUM-MOCK-%06d", m.seq)
		m.mandates[mandateID] = &mockMandateRecord{
			ExternalMandateRef: mandateID,
			MandateRUM:         mandateRUM,
			Status:             contract.StatusMandatePending,
			UpdatedAtMs:        now.UnixMilli(),
		}
	}
	m.payments[payRef] = &mockPaymentRecord{
		ExternalRefID: payRef,
		Status:        contract.StatusPaymentPending,
		AmountMinor:   cmd.AmountMinor,
		Currency:      cmd.Currency,
		UpdatedAtMs:   now.UnixMilli(),
	}

	sess := contract.CheckoutSession{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderMock,
		ExternalSessionID: sessionID,
		ExternalRefID:     payRef,
		RedirectURL:       fmt.Sprintf("https://mock-pay.numan.internal/checkout/%s", sessionID),
		MandateID:         mandateID,
		MandateRUM:        mandateRUM,
		Status:            "pending",
		ExpiresAtMs:       now.Add(30 * time.Minute).UnixMilli(),
	}
	m.idempCheckouts[cmd.IdempotencyKey] = sess
	return sess, nil
}

// CreateMandate creates an in-memory mandate and hashes any provided raw IBAN.
func (m *MockGateway) CreateMandate(_ context.Context, cmd contract.MandateCommand) (contract.MandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.MandateResult{}, err
	}
	var ibanHash, bankCountry string
	if strings.TrimSpace(cmd.RawIBAN) != "" {
		var err error
		ibanHash, bankCountry, err = m.ibanHasher.Hash(cmd.RawIBAN)
		if err != nil {
			return contract.MandateResult{}, err
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.idempMandates[cmd.IdempotencyKey]; ok {
		return existing, nil
	}
	m.seq++
	nowMs := m.nowFn().UTC().UnixMilli()
	ref := fmt.Sprintf("mock_md_%d_%d", cmd.UserID, m.seq)
	rum := fmt.Sprintf("RUM-MOCK-%06d", m.seq)
	m.mandates[ref] = &mockMandateRecord{
		ExternalMandateRef: ref,
		MandateRUM:         rum,
		Status:             contract.StatusMandateActive,
		BankCountryCode:    bankCountry,
		IBANHash:           ibanHash,
		UpdatedAtMs:        nowMs,
	}
	res := contract.MandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderMock,
		ExternalMandateRef: ref,
		MandateRUM:         rum,
		Status:             contract.EventMandateActive,
		BankCountryCode:    bankCountry,
		IBANHash:           ibanHash,
		CreatedAtMs:        nowMs,
	}
	m.idempMandates[cmd.IdempotencyKey] = res
	return res, nil
}

// CancelMandate transitions a tracked mandate to mandate.cancelled.
func (m *MockGateway) CancelMandate(_ context.Context, cmd contract.CancelMandateCommand) (contract.CancelMandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CancelMandateResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	md, ok := m.mandates[cmd.ExternalMandateRef]
	if !ok {
		return contract.CancelMandateResult{}, fmt.Errorf("%w: mandate %s", ErrNotFound, cmd.ExternalMandateRef)
	}
	nowMs := m.nowFn().UTC().UnixMilli()
	md.Status = contract.StatusMandateCancelled
	md.UpdatedAtMs = nowMs
	return contract.CancelMandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderMock,
		ExternalMandateRef: cmd.ExternalMandateRef,
		Status:             contract.EventMandateCancelled,
		CancelledAtMs:      nowMs,
	}, nil
}

// ChargeMandate initiates a deterministic in-memory recurring charge against an active mock mandate.
func (m *MockGateway) ChargeMandate(_ context.Context, cmd contract.RecurringChargeCommand) (contract.RecurringChargeResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.idempCharges[cmd.IdempotencyKey]; ok {
		return existing, nil
	}
	md, ok := m.mandates[cmd.ExternalMandateRef]
	if !ok {
		return contract.RecurringChargeResult{}, fmt.Errorf("%w: mandate %s", ErrNotFound, cmd.ExternalMandateRef)
	}
	if md.Status == contract.StatusMandateCancelled || md.Status == contract.StatusMandateFailed || md.Status == contract.StatusMandateExpired {
		return contract.RecurringChargeResult{}, fmt.Errorf("%w: mandate %s is %s", ErrProviderRejected, cmd.ExternalMandateRef, md.Status)
	}
	m.seq++
	nowMs := m.nowFn().UTC().UnixMilli()
	payID := fmt.Sprintf("mock_ren_%d", m.seq)
	m.payments[payID] = &mockPaymentRecord{
		ExternalRefID:   payID,
		Status:          contract.StatusPaymentPending,
		AmountMinor:     cmd.AmountMinor,
		Currency:        strings.ToUpper(cmd.Currency),
		BankCountryCode: md.BankCountryCode,
		IBANHash:        md.IBANHash,
		UpdatedAtMs:     nowMs,
	}
	res := contract.RecurringChargeResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderMock,
		ExternalPaymentRef: payID,
		Status:             contract.StatusPaymentPending,
		CreatedAtMs:        nowMs,
	}
	m.idempCharges[cmd.IdempotencyKey] = res
	return res, nil
}

// CreateRefund initiates a deterministic in-memory refund.
func (m *MockGateway) CreateRefund(_ context.Context, cmd contract.RefundCommand) (contract.RefundResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RefundResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.idempRefunds[cmd.IdempotencyKey]; ok {
		return existing, nil
	}
	p, ok := m.payments[cmd.ExternalPaymentRef]
	if !ok {
		return contract.RefundResult{}, fmt.Errorf("%w: payment %s", ErrNotFound, cmd.ExternalPaymentRef)
	}
	if p.RefundedMinor+cmd.AmountMinor > p.AmountMinor {
		return contract.RefundResult{}, fmt.Errorf("%w: refund exceeds remaining payment amount", ErrProviderRejected)
	}
	m.seq++
	nowMs := m.nowFn().UTC().UnixMilli()
	p.RefundedMinor += cmd.AmountMinor
	if p.RefundedMinor < p.AmountMinor {
		p.Status = contract.StatusPaymentPartiallyRefunded
	} else {
		p.Status = contract.StatusPaymentRefunded
	}
	p.UpdatedAtMs = nowMs

	refID := fmt.Sprintf("mock_ref_%d", m.seq)
	m.refunds[refID] = &mockRefundRecord{
		ExternalRefundRef:  refID,
		ExternalPaymentRef: cmd.ExternalPaymentRef,
		Status:             contract.StatusRefundSucceeded,
		AmountMinor:        cmd.AmountMinor,
		Currency:           cmd.Currency,
		UpdatedAtMs:        nowMs,
	}

	res := contract.RefundResult{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderMock,
		ExternalRefundRef: refID,
		Status:            contract.StatusRefundSucceeded,
		RefundedAtMs:      nowMs,
	}
	m.idempRefunds[cmd.IdempotencyKey] = res
	return res, nil
}

// QueryPaymentStatus returns the canonical payment status without exposing raw IBANs.
func (m *MockGateway) QueryPaymentStatus(_ context.Context, externalRefID string) (contract.StatusResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.payments[externalRefID]
	if !ok {
		return contract.StatusResult{}, fmt.Errorf("%w: payment %s", ErrNotFound, externalRefID)
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderMock,
		ResourceType:    contract.ResourcePayment,
		ExternalRefID:   p.ExternalRefID,
		CanonicalStatus: p.Status,
		AmountMinor:     p.AmountMinor,
		Currency:        p.Currency,
		BankCountryCode: p.BankCountryCode,
		IBANHash:        p.IBANHash,
		FailureReason:   p.FailureReason,
		UpdatedAtMs:     p.UpdatedAtMs,
	}, nil
}

// QueryMandateStatus returns the canonical mandate status without exposing raw IBANs.
func (m *MockGateway) QueryMandateStatus(_ context.Context, externalRefID string) (contract.StatusResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	md, ok := m.mandates[externalRefID]
	if !ok {
		return contract.StatusResult{}, fmt.Errorf("%w: mandate %s", ErrNotFound, externalRefID)
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderMock,
		ResourceType:    contract.ResourceMandate,
		ExternalRefID:   md.ExternalMandateRef,
		CanonicalStatus: md.Status,
		MandateRUM:      md.MandateRUM,
		BankCountryCode: md.BankCountryCode,
		IBANHash:        md.IBANHash,
		UpdatedAtMs:     md.UpdatedAtMs,
	}, nil
}

// QueryRefundStatus returns the canonical refund status for a tracked mock refund.
func (m *MockGateway) QueryRefundStatus(_ context.Context, externalRefID, _ string) (contract.StatusResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ref, ok := m.refunds[externalRefID]
	if !ok {
		return contract.StatusResult{}, fmt.Errorf("%w: refund %s", ErrNotFound, externalRefID)
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderMock,
		ResourceType:    contract.ResourceRefund,
		ExternalRefID:   ref.ExternalRefundRef,
		CanonicalStatus: ref.Status,
		AmountMinor:     ref.AmountMinor,
		Currency:        ref.Currency,
		UpdatedAtMs:     ref.UpdatedAtMs,
	}, nil
}

type mockWebhookItem struct {
	EventID           string `json:"event_id"`
	ExternalRefID     string `json:"external_ref_id"`
	CheckoutRefID     string `json:"checkout_ref_id,omitempty"`
	MandateRefID      string `json:"mandate_ref_id,omitempty"`
	ParentRefID       string `json:"parent_ref_id,omitempty"`
	ExternalRefundRef string `json:"external_refund_ref,omitempty"`
	EventType         string `json:"event_type"`
	AmountMinor       int64  `json:"amount_minor,omitempty"`
	Currency          string `json:"currency,omitempty"`
	RawIBAN           string `json:"raw_iban,omitempty"`
	BankCountryCode   string `json:"bank_country_code,omitempty"`
	MandateRUM        string `json:"mandate_rum,omitempty"`
	FailureReason     string `json:"failure_reason,omitempty"`
	OccurredAtMs      int64  `json:"occurred_at_ms,omitempty"`
}

type mockWebhookEnvelope struct {
	Events []mockWebhookItem `json:"events"`
}

// VerifyAndParseWebhook verifies X-Mock-Signature against active/previous secrets
// and normalizes events, hashing any raw_iban before emitting CanonicalWebhookEvent.
func (m *MockGateway) VerifyAndParseWebhook(_ context.Context, headers http.Header, body []byte) ([]contract.CanonicalWebhookEvent, error) {
	m.mu.RLock()
	active := m.secretActive
	previous := m.secretPrevious
	m.mu.RUnlock()

	sig := headers.Get(HeaderMockSignature)
	if !verifyDualHMACSHA256Hex(sig, body, active, previous) {
		return nil, ErrInvalidSignature
	}

	var items []mockWebhookItem
	var env mockWebhookEnvelope
	if err := json.Unmarshal(body, &env); err == nil && len(env.Events) > 0 {
		items = env.Events
	} else {
		var single mockWebhookItem
		if err := json.Unmarshal(body, &single); err != nil || strings.TrimSpace(single.EventID) == "" {
			return nil, fmt.Errorf("%w: unable to decode mock webhook body", ErrInvalidWebhookPayload)
		}
		items = []mockWebhookItem{single}
	}

	nowMs := m.nowFn().UTC().UnixMilli()
	out := make([]contract.CanonicalWebhookEvent, 0, len(items))
	for _, it := range items {
		occurred := it.OccurredAtMs
		if occurred <= 0 {
			occurred = nowMs
		}
		ibanHash := ""
		bankCountry := strings.ToUpper(strings.TrimSpace(it.BankCountryCode))
		if strings.TrimSpace(it.RawIBAN) != "" {
			h, c, err := m.ibanHasher.Hash(it.RawIBAN)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid IBAN in webhook", ErrInvalidWebhookPayload)
			}
			ibanHash = h
			bankCountry = c
		}
		evt := contract.CanonicalWebhookEvent{
			Version:           contract.ContractVersionV1,
			EventID:           strings.TrimSpace(it.EventID),
			Provider:          contract.ProviderMock,
			ExternalRefID:     strings.TrimSpace(it.ExternalRefID),
			CheckoutRefID:     strings.TrimSpace(it.CheckoutRefID),
			MandateRefID:      strings.TrimSpace(it.MandateRefID),
			ParentRefID:       strings.TrimSpace(it.ParentRefID),
			ExternalRefundRef: strings.TrimSpace(it.ExternalRefundRef),
			EventType:         strings.TrimSpace(it.EventType),
			AmountMinor:       it.AmountMinor,
			Currency:          strings.ToUpper(strings.TrimSpace(it.Currency)),
			BankCountryCode:   bankCountry,
			IBANHash:          ibanHash,
			MandateRUM:        strings.TrimSpace(it.MandateRUM),
			FailureReason:     iban.Redact(strings.TrimSpace(it.FailureReason)),
			OccurredAtMs:      occurred,
		}
		if err := evt.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidWebhookPayload, err)
		}
		out = append(out, evt)
	}
	return out, nil
}

// HealthCheck reports whether the mock gateway is currently healthy.
func (m *MockGateway) HealthCheck(_ context.Context) error {
	m.mu.RLock()
	ok := m.healthy
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: mock gateway marked unhealthy", ErrProviderTransient)
	}
	return nil
}
