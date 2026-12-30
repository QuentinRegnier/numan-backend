package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

const headerMollieSignature = "X-Mollie-Signature"

// MollieAdapter implements PaymentGateway against Mollie REST API v2.
type MollieAdapter struct {
	baseURL        string
	apiKey         string
	secretActive   string
	secretPrevious string
	httpClient     *http.Client
	ibanHasher     *iban.Hasher
}

// NewMollieAdapter constructs a Mollie REST API v2 gateway adapter.
func NewMollieAdapter(baseURL, apiKey, secretActive, secretPrevious string, httpClient *http.Client, hasher *iban.Hasher) (*MollieAdapter, error) {
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("mollie base URL is required")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("mollie API key is required")
	}
	if hasher == nil {
		return nil, errors.New("iban hasher is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &MollieAdapter{
		baseURL:        strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:         strings.TrimSpace(apiKey),
		secretActive:   secretActive,
		secretPrevious: secretPrevious,
		httpClient:     httpClient,
		ibanHasher:     hasher,
	}, nil
}

// Name returns "mollie".
func (m *MollieAdapter) Name() string {
	return contract.ProviderMollie
}

type mollieAmount struct {
	Currency string `json:"currency"`
	Value    string `json:"value"`
}

type molliePaymentResponse struct {
	ID                string        `json:"id"`
	Status            string        `json:"status"`
	Amount            mollieAmount  `json:"amount"`
	AmountRefunded    *mollieAmount `json:"amountRefunded,omitempty"`
	AmountChargedBack *mollieAmount `json:"amountChargedBack,omitempty"`
	CustomerID        string        `json:"customerId,omitempty"`
	MandateID         string        `json:"mandateId,omitempty"`
	CreatedAt         string        `json:"createdAt,omitempty"`
	ExpiresAt         string        `json:"expiresAt,omitempty"`
	PaidAt            string        `json:"paidAt,omitempty"`
	Details           struct {
		ConsumerAccount string `json:"consumerAccount,omitempty"`
		BankReasonCode  string `json:"bankReasonCode,omitempty"`
	} `json:"details"`
	Links struct {
		Checkout struct {
			Href string `json:"href"`
		} `json:"checkout"`
	} `json:"_links"`
}

// CreateCheckout calls POST /payments on Mollie REST API v2.
func (m *MollieAdapter) CreateCheckout(ctx context.Context, cmd contract.CheckoutCommand) (contract.CheckoutSession, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CheckoutSession{}, err
	}

	seqType := "oneoff"
	if cmd.Mode == contract.ModeRecurring {
		seqType = "first"
	}

	var customerID string
	if cmd.Metadata != nil {
		customerID = strings.TrimSpace(cmd.Metadata["mollie_customer_id"])
	}
	// Mollie API v2 strictly requires customerId when sequenceType == "first".
	if seqType == "first" && customerID == "" {
		custPayload := map[string]any{
			"name": fmt.Sprintf("Numan User %d", cmd.UserID),
			"metadata": map[string]string{
				"user_id": fmt.Sprintf("%d", cmd.UserID),
			},
		}
		if strings.TrimSpace(cmd.CustomerEmail) != "" {
			custPayload["email"] = strings.TrimSpace(cmd.CustomerEmail)
		}
		var custResp struct {
			ID string `json:"id"`
		}
		if err := m.doJSON(ctx, http.MethodPost, "/customers", cmd.IdempotencyKey+"-cust", custPayload, &custResp); err != nil {
			return contract.CheckoutSession{}, err
		}
		customerID = strings.TrimSpace(custResp.ID)
		if customerID == "" {
			return contract.CheckoutSession{}, fmt.Errorf("%w: mollie customer creation missing id", ErrProviderTransient)
		}
	}

	payload := map[string]any{
		"amount": mollieAmount{
			Currency: strings.ToUpper(cmd.Currency),
			Value:    formatMinorUnitsToDecimal(cmd.AmountMinor),
		},
		"description":  cmd.Description,
		"redirectUrl":  cmd.SuccessURL,
		"cancelUrl":    cmd.CancelURL,
		"sequenceType": seqType,
		"metadata": mergeMetadata(cmd.Metadata, map[string]string{
			"checkout_id": fmt.Sprintf("%d", cmd.CheckoutID),
			"user_id":     fmt.Sprintf("%d", cmd.UserID),
			"plan_code":   cmd.PlanCode,
		}),
	}
	if customerID != "" {
		payload["customerId"] = customerID
	}
	if cmd.Metadata != nil {
		if whURL := strings.TrimSpace(cmd.Metadata["webhook_url"]); whURL != "" {
			if !contract.IsValidHTTPSURL(whURL) {
				return contract.CheckoutSession{}, fmt.Errorf("%w: invalid mollie webhook_url metadata", ErrProviderRejected)
			}
			payload["webhookUrl"] = whURL
		}
	}

	var resp molliePaymentResponse
	if err := m.doJSON(ctx, http.MethodPost, "/payments", cmd.IdempotencyKey, payload, &resp); err != nil {
		return contract.CheckoutSession{}, err
	}
	expiresAtMs := time.Now().UTC().Add(15 * time.Minute).UnixMilli()
	if resp.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, resp.ExpiresAt); err == nil {
			expiresAtMs = t.UTC().UnixMilli()
		}
	}

	sess := contract.CheckoutSession{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderMollie,
		ExternalSessionID: resp.ID,
		ExternalRefID:     resp.ID,
		RedirectURL:       resp.Links.Checkout.Href,
		MandateID:         resp.MandateID,
		CustomerRefID:     firstNonEmptyString(resp.CustomerID, customerID),
		Status:            resp.Status,
		ExpiresAtMs:       expiresAtMs,
	}
	if err := sess.Validate(); err != nil {
		return contract.CheckoutSession{}, fmt.Errorf("%w: invalid mollie session: %v", ErrProviderTransient, err)
	}
	return sess, nil
}

// CreateMandate calls POST /customers/{customerId}/mandates on Mollie REST API v2.
func (m *MollieAdapter) CreateMandate(ctx context.Context, cmd contract.MandateCommand) (contract.MandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.MandateResult{}, err
	}
	customerID := strings.TrimSpace(cmd.CustomerRef)
	if customerID == "" {
		return contract.MandateResult{}, fmt.Errorf("%w: mollie customer_ref is required to create mandate", ErrProviderRejected)
	}
	if strings.TrimSpace(cmd.RawIBAN) == "" {
		return contract.MandateResult{}, fmt.Errorf("%w: raw_iban is required for Mollie directdebit mandate", ErrProviderRejected)
	}
	normIBAN, err := iban.Normalize(cmd.RawIBAN)
	if err != nil {
		return contract.MandateResult{}, fmt.Errorf("%w: invalid IBAN", ErrProviderRejected)
	}
	ibanHash, bankCountry, err := m.ibanHasher.Hash(normIBAN)
	if err != nil {
		return contract.MandateResult{}, err
	}

	payload := map[string]any{
		"method":          "directdebit",
		"consumerName":    firstNonEmptyString(cmd.CustomerName, fmt.Sprintf("Numan User %d", cmd.UserID)),
		"consumerAccount": normIBAN,
	}
	var resp struct {
		ID               string `json:"id"`
		Status           string `json:"status"`
		MandateReference string `json:"mandateReference"`
		CreatedAt        string `json:"createdAt"`
	}
	path := fmt.Sprintf("/customers/%s/mandates", url.PathEscape(customerID))
	if err := m.doJSON(ctx, http.MethodPost, path, cmd.IdempotencyKey, payload, &resp); err != nil {
		return contract.MandateResult{}, err
	}

	return contract.MandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderMollie,
		ExternalMandateRef: customerID + ":" + resp.ID,
		MandateRUM:         resp.MandateReference,
		Status:             mapMollieMandateStatus(resp.Status),
		BankCountryCode:    bankCountry,
		IBANHash:           ibanHash,
		CreatedAtMs:        parseRFC3339OrNowMs(resp.CreatedAt),
	}, nil
}

// CancelMandate calls DELETE /customers/{customerId}/mandates/{mandateId}.
// ExternalMandateRef must be formatted as "<customerId>:<mandateId>".
func (m *MollieAdapter) CancelMandate(ctx context.Context, cmd contract.CancelMandateCommand) (contract.CancelMandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CancelMandateResult{}, err
	}
	custID, mandateID, err := splitMollieMandateRef(cmd.ExternalMandateRef)
	if err != nil {
		return contract.CancelMandateResult{}, err
	}
	path := fmt.Sprintf("/customers/%s/mandates/%s", url.PathEscape(custID), url.PathEscape(mandateID))
	if err := m.doJSON(ctx, http.MethodDelete, path, "", nil, nil); err != nil {
		return contract.CancelMandateResult{}, err
	}
	return contract.CancelMandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderMollie,
		ExternalMandateRef: cmd.ExternalMandateRef,
		Status:             contract.EventMandateCancelled,
		CancelledAtMs:      time.Now().UTC().UnixMilli(),
	}, nil
}

// ChargeMandate initiates an off-session recurring payment against a Mollie mandate via POST /payments (sequenceType=recurring).
func (m *MollieAdapter) ChargeMandate(ctx context.Context, cmd contract.RecurringChargeCommand) (contract.RecurringChargeResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	custID := strings.TrimSpace(cmd.ExternalCustomerRef)
	mandateID := strings.TrimSpace(cmd.ExternalMandateRef)
	if strings.Contains(mandateID, ":") {
		c, mid, err := splitMollieMandateRef(mandateID)
		if err != nil {
			return contract.RecurringChargeResult{}, err
		}
		if custID == "" {
			custID = c
		}
		mandateID = mid
	}
	if custID == "" {
		return contract.RecurringChargeResult{}, fmt.Errorf("%w: mollie recurring charge requires external_customer_ref (customerId)", ErrProviderRejected)
	}
	payload := map[string]any{
		"amount": mollieAmount{
			Currency: strings.ToUpper(cmd.Currency),
			Value:    formatMinorUnitsToDecimal(cmd.AmountMinor),
		},
		"description":  cmd.Description,
		"sequenceType": "recurring",
		"customerId":   custID,
		"mandateId":    mandateID,
		"metadata": mergeMetadata(cmd.Metadata, map[string]string{
			"subscription_id": fmt.Sprintf("%d", cmd.SubscriptionID),
			"user_id":         fmt.Sprintf("%d", cmd.UserID),
		}),
	}
	if cmd.Metadata != nil {
		if whURL := strings.TrimSpace(cmd.Metadata["webhook_url"]); whURL != "" {
			if !contract.IsValidHTTPSURL(whURL) {
				return contract.RecurringChargeResult{}, fmt.Errorf("%w: invalid mollie webhook_url metadata", ErrProviderRejected)
			}
			payload["webhookUrl"] = whURL
		}
	}
	var resp molliePaymentResponse
	if err := m.doJSON(ctx, http.MethodPost, "/payments", cmd.IdempotencyKey, payload, &resp); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	if strings.TrimSpace(resp.ID) == "" {
		return contract.RecurringChargeResult{}, fmt.Errorf("%w: mollie recurring payment missing id", ErrProviderTransient)
	}
	return contract.RecurringChargeResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderMollie,
		ExternalPaymentRef: resp.ID,
		Status:             mapMolliePaymentCanonicalStatus(&resp),
		CreatedAtMs:        parseRFC3339OrNowMs(resp.CreatedAt),
	}, nil
}

// CreateRefund calls POST /payments/{id}/refunds on Mollie REST API v2.
func (m *MollieAdapter) CreateRefund(ctx context.Context, cmd contract.RefundCommand) (contract.RefundResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RefundResult{}, err
	}
	payload := map[string]any{
		"amount": mollieAmount{
			Currency: strings.ToUpper(cmd.Currency),
			Value:    formatMinorUnitsToDecimal(cmd.AmountMinor),
		},
		"description": firstNonEmptyString(cmd.Reason, "Numan refund"),
	}
	var resp struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		CreatedAt string `json:"createdAt"`
	}
	path := fmt.Sprintf("/payments/%s/refunds", url.PathEscape(cmd.ExternalPaymentRef))
	if err := m.doJSON(ctx, http.MethodPost, path, cmd.IdempotencyKey, payload, &resp); err != nil {
		return contract.RefundResult{}, err
	}
	return contract.RefundResult{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderMollie,
		ExternalRefundRef: resp.ID,
		Status:            contract.EventPaymentRefunded,
		RefundedAtMs:      parseRFC3339OrNowMs(resp.CreatedAt),
	}, nil
}

// QueryPaymentStatus fetches GET /payments/{id}, hashes consumerAccount IBAN,
// and returns the canonical status without ever returning a raw IBAN.
func (m *MollieAdapter) QueryPaymentStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error) {
	p, err := m.fetchPayment(ctx, externalRefID)
	if err != nil {
		return contract.StatusResult{}, err
	}
	amtMinor, _ := parseDecimalToMinorUnits(p.Amount.Value)
	var ibanHash, bankCountry string
	if strings.TrimSpace(p.Details.ConsumerAccount) != "" {
		if h, c, hErr := m.ibanHasher.Hash(p.Details.ConsumerAccount); hErr == nil {
			ibanHash = h
			bankCountry = c
		}
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderMollie,
		ResourceType:    contract.ResourcePayment,
		ExternalRefID:   p.ID,
		CanonicalStatus: mapMolliePaymentCanonicalStatus(p),
		AmountMinor:     amtMinor,
		Currency:        strings.ToUpper(strings.TrimSpace(p.Amount.Currency)),
		BankCountryCode: bankCountry,
		IBANHash:        ibanHash,
		FailureReason:   iban.Redact(p.Details.BankReasonCode),
		UpdatedAtMs:     parseRFC3339OrNowMs(firstNonEmptyString(p.PaidAt, p.CreatedAt)),
	}, nil
}

// QueryMandateStatus fetches GET /customers/{customerId}/mandates/{mandateId}.
func (m *MollieAdapter) QueryMandateStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error) {
	custID, mandateID, err := splitMollieMandateRef(externalRefID)
	if err != nil {
		return contract.StatusResult{}, err
	}
	var resp struct {
		ID               string `json:"id"`
		Status           string `json:"status"`
		MandateReference string `json:"mandateReference"`
		CreatedAt        string `json:"createdAt"`
		Details          struct {
			ConsumerAccount string `json:"consumerAccount"`
		} `json:"details"`
	}
	path := fmt.Sprintf("/customers/%s/mandates/%s", url.PathEscape(custID), url.PathEscape(mandateID))
	if err := m.doJSON(ctx, http.MethodGet, path, "", nil, &resp); err != nil {
		return contract.StatusResult{}, err
	}
	var ibanHash, bankCountry string
	if strings.TrimSpace(resp.Details.ConsumerAccount) != "" {
		if h, c, hErr := m.ibanHasher.Hash(resp.Details.ConsumerAccount); hErr == nil {
			ibanHash = h
			bankCountry = c
		}
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderMollie,
		ResourceType:    contract.ResourceMandate,
		ExternalRefID:   externalRefID,
		CanonicalStatus: mapMollieMandateCanonicalStatus(resp.Status),
		MandateRUM:      resp.MandateReference,
		BankCountryCode: bankCountry,
		IBANHash:        ibanHash,
		UpdatedAtMs:     parseRFC3339OrNowMs(resp.CreatedAt),
	}, nil
}

// QueryRefundStatus fetches GET /payments/{paymentId}/refunds/{refundId}.
// Supports either separate parentPaymentRef + refundID or composite "paymentId:refundId".
func (m *MollieAdapter) QueryRefundStatus(ctx context.Context, externalRefID, parentPaymentRef string) (contract.StatusResult, error) {
	paymentID := strings.TrimSpace(parentPaymentRef)
	refundID := strings.TrimSpace(externalRefID)
	if paymentID == "" {
		var err error
		paymentID, refundID, err = splitMollieMandateRef(refundID)
		if err != nil {
			return contract.StatusResult{}, fmt.Errorf("%w: mollie refund status query requires parent_ref_id (paymentId)", ErrProviderRejected)
		}
	}
	var resp struct {
		ID        string       `json:"id"`
		Status    string       `json:"status"`
		Amount    mollieAmount `json:"amount"`
		CreatedAt string       `json:"createdAt"`
	}
	path := fmt.Sprintf("/payments/%s/refunds/%s", url.PathEscape(paymentID), url.PathEscape(refundID))
	if err := m.doJSON(ctx, http.MethodGet, path, "", nil, &resp); err != nil {
		return contract.StatusResult{}, err
	}
	amtMinor, _ := parseDecimalToMinorUnits(resp.Amount.Value)
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderMollie,
		ResourceType:    contract.ResourceRefund,
		ExternalRefID:   firstNonEmptyString(resp.ID, refundID),
		CanonicalStatus: mapMollieRefundStatus(resp.Status),
		AmountMinor:     amtMinor,
		Currency:        strings.ToUpper(strings.TrimSpace(resp.Amount.Currency)),
		UpdatedAtMs:     parseRFC3339OrNowMs(resp.CreatedAt),
	}, nil
}

// VerifyAndParseWebhook verifies optional X-Mollie-Signature (when configured or present),
// extracts payment ID from form body `id=tr_xxx`, performs an authoritative server-side
// GET /payments/{id} fetch, hashes details.consumerAccount IBAN, and returns canonical events.
func (m *MollieAdapter) VerifyAndParseWebhook(ctx context.Context, headers http.Header, body []byte) ([]contract.CanonicalWebhookEvent, error) {
	sig := strings.TrimSpace(headers.Get(headerMollieSignature))
	if m.secretActive != "" || m.secretPrevious != "" || sig != "" {
		if !verifyDualHMACSHA256Hex(sig, body, m.secretActive, m.secretPrevious) {
			return nil, ErrInvalidSignature
		}
	}

	paymentID, isPingOrNonPayment := extractMolliePaymentID(body)
	if isPingOrNonPayment {
		return nil, nil
	}
	if paymentID == "" {
		return nil, fmt.Errorf("%w: mollie webhook missing payment id", ErrInvalidWebhookPayload)
	}

	// Authoritative server-side fetch: never trust unverified webhook body alone.
	p, err := m.fetchPayment(ctx, paymentID)
	if err != nil {
		return nil, err
	}

	eventType := mapMolliePaymentEventType(p)
	amtMinor, errAmt := parseDecimalToMinorUnits(p.Amount.Value)
	if errAmt != nil {
		return nil, fmt.Errorf("%w: invalid mollie payment amount: %v", ErrInvalidWebhookPayload, errAmt)
	}
	eventID := fmt.Sprintf("mollie:%s:%s", p.ID, eventType)
	if eventType == contract.EventPaymentRefunded && p.AmountRefunded != nil {
		if refMinor, rErr := parseDecimalToMinorUnits(p.AmountRefunded.Value); rErr == nil && refMinor > 0 {
			amtMinor = refMinor
			eventID = fmt.Sprintf("mollie:%s:%s:%d", p.ID, eventType, refMinor)
		}
	}
	if eventType == contract.EventPaymentChargeback && p.AmountChargedBack != nil {
		if cbMinor, cbErr := parseDecimalToMinorUnits(p.AmountChargedBack.Value); cbErr == nil && cbMinor > 0 {
			amtMinor = cbMinor
			eventID = fmt.Sprintf("mollie:%s:%s:%d", p.ID, eventType, cbMinor)
		}
	}

	var mandateRefID string
	if strings.TrimSpace(p.CustomerID) != "" && strings.TrimSpace(p.MandateID) != "" {
		mandateRefID = strings.TrimSpace(p.CustomerID) + ":" + strings.TrimSpace(p.MandateID)
	}

	var ibanHash, bankCountry string
	if strings.TrimSpace(p.Details.ConsumerAccount) != "" {
		if h, c, hErr := m.ibanHasher.Hash(p.Details.ConsumerAccount); hErr == nil {
			ibanHash = h
			bankCountry = c
		}
	}

	occurredMs := parseRFC3339OrNowMs(firstNonEmptyString(p.PaidAt, p.CreatedAt))
	evt := contract.CanonicalWebhookEvent{
		Version:         contract.ContractVersionV1,
		EventID:         eventID,
		Provider:        contract.ProviderMollie,
		ExternalRefID:   p.ID,
		MandateRefID:    mandateRefID,
		CustomerRefID:   strings.TrimSpace(p.CustomerID),
		EventType:       eventType,
		AmountMinor:     amtMinor,
		Currency:        strings.ToUpper(strings.TrimSpace(p.Amount.Currency)),
		BankCountryCode: bankCountry,
		IBANHash:        ibanHash,
		FailureReason:   iban.Redact(p.Details.BankReasonCode),
		OccurredAtMs:    occurredMs,
	}
	if err := evt.Validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid normalized mollie event: %v", ErrInvalidWebhookPayload, err)
	}
	return []contract.CanonicalWebhookEvent{evt}, nil
}

// HealthCheck verifies API key and connectivity via GET /methods.
func (m *MollieAdapter) HealthCheck(ctx context.Context) error {
	return m.doJSON(ctx, http.MethodGet, "/methods", "", nil, nil)
}

func (m *MollieAdapter) fetchPayment(ctx context.Context, paymentID string) (*molliePaymentResponse, error) {
	var resp molliePaymentResponse
	path := fmt.Sprintf("/payments/%s", url.PathEscape(strings.TrimSpace(paymentID)))
	if err := m.doJSON(ctx, http.MethodGet, path, "", nil, &resp); err != nil {
		return nil, err
	}
	if strings.TrimSpace(resp.ID) == "" {
		return nil, fmt.Errorf("%w: mollie payment response missing id", ErrProviderTransient)
	}
	return &resp, nil
}

func (m *MollieAdapter) doJSON(ctx context.Context, method, path, idempotencyKey string, reqBody any, dst any) error {
	var bodyReader *bytes.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal mollie request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, m.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("build mollie request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" && method == http.MethodPost {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: mollie request failed: %v", ErrProviderTransient, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := readBoundedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("%w: read mollie response: %v", ErrProviderTransient, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyHTTPStatusError(contract.ProviderMollie, resp.StatusCode, iban.Redact(extractErrorType(respBytes)))
	}
	if dst != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("%w: decode mollie response: %v", ErrProviderTransient, err)
		}
	}
	return nil
}

func extractMolliePaymentID(body []byte) (paymentID string, isNonPayment bool) {
	// Classic Mollie form-encoded webhook: id=tr_WDqYK6vllg
	if vals, err := url.ParseQuery(strings.TrimSpace(string(body))); err == nil {
		if id := strings.TrimSpace(vals.Get("id")); id != "" {
			if isValidMolliePaymentID(id) {
				return id, false
			}
			return "", false
		}
	}
	// Next-gen JSON webhook fallback: {"type":"hook.ping"} or {"entityId":"tr_xxx"}
	var j struct {
		Type     string `json:"type"`
		ID       string `json:"id"`
		EntityID string `json:"entityId"`
	}
	if err := json.Unmarshal(body, &j); err == nil {
		if strings.EqualFold(strings.TrimSpace(j.Type), "hook.ping") || strings.HasPrefix(strings.TrimSpace(j.ID), "event_") && strings.TrimSpace(j.EntityID) == "" {
			return "", true
		}
		candidate := firstNonEmptyString(j.EntityID, j.ID)
		if isValidMolliePaymentID(candidate) {
			return candidate, false
		}
	}
	return "", false
}

func isValidMolliePaymentID(id string) bool {
	if len(id) < 4 || len(id) > 64 || !strings.HasPrefix(id, "tr_") {
		return false
	}
	for i := 3; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func mapMolliePaymentEventType(p *molliePaymentResponse) string {
	if p.AmountChargedBack != nil {
		if cb, err := parseDecimalToMinorUnits(p.AmountChargedBack.Value); err == nil && cb > 0 {
			return contract.EventPaymentChargeback
		}
	}
	if p.AmountRefunded != nil {
		if ref, err := parseDecimalToMinorUnits(p.AmountRefunded.Value); err == nil && ref > 0 {
			return contract.EventPaymentRefunded
		}
	}
	switch strings.ToLower(strings.TrimSpace(p.Status)) {
	case "paid":
		return contract.EventPaymentSettled
	case "canceled", "expired":
		return contract.EventPaymentFailedPermanent
	case "failed":
		if isPermanentFailureReason(p.Details.BankReasonCode) {
			return contract.EventPaymentFailedPermanent
		}
		return contract.EventPaymentFailedRecover
	default:
		return contract.EventPaymentPending
	}
}

func mapMolliePaymentCanonicalStatus(p *molliePaymentResponse) string {
	if p.AmountChargedBack != nil {
		if cb, err := parseDecimalToMinorUnits(p.AmountChargedBack.Value); err == nil && cb > 0 {
			return contract.StatusPaymentChargeback
		}
	}
	if p.AmountRefunded != nil {
		if ref, err := parseDecimalToMinorUnits(p.AmountRefunded.Value); err == nil && ref > 0 {
			total, _ := parseDecimalToMinorUnits(p.Amount.Value)
			if total > 0 && ref < total {
				return contract.StatusPaymentPartiallyRefunded
			}
			return contract.StatusPaymentRefunded
		}
	}
	switch strings.ToLower(strings.TrimSpace(p.Status)) {
	case "paid":
		return contract.StatusPaymentSettled
	case "canceled", "expired":
		return contract.StatusPaymentFailedPermanent
	case "failed":
		if isPermanentFailureReason(p.Details.BankReasonCode) {
			return contract.StatusPaymentFailedPermanent
		}
		return contract.StatusPaymentFailedRecover
	default:
		return contract.StatusPaymentPending
	}
}

func mapMollieMandateCanonicalStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "valid":
		return contract.StatusMandateActive
	case "invalid":
		return contract.StatusMandateCancelled
	default:
		return contract.StatusMandatePending
	}
}

func mapMollieRefundStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "refunded":
		return contract.StatusRefundSucceeded
	case "failed", "canceled":
		return contract.StatusRefundFailed
	default:
		return contract.StatusRefundPending
	}
}

func mapMollieMandateStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "valid":
		return contract.EventMandateActive
	case "invalid":
		return contract.EventMandateCancelled
	default:
		return contract.EventMandateCreated
	}
}

func splitMollieMandateRef(ref string) (customerID, mandateID string, err error) {
	parts := strings.SplitN(strings.TrimSpace(ref), ":", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", fmt.Errorf("%w: mollie external_mandate_ref must be formatted as customerId:mandateId", ErrProviderRejected)
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
}
