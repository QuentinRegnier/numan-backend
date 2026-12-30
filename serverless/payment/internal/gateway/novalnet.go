package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

const (
	headerNovalnetAccessKey = "X-NN-Access-Key"
	headerNovalnetChecksum  = "X-Novalnet-Checksum"
)

// NovalnetAdapter implements PaymentGateway against Novalnet REST API v2.
type NovalnetAdapter struct {
	baseURL           string
	accessKeyB64      string
	tariffID          string
	merchantSignature string
	secretActive      string
	secretPrevious    string
	httpClient        *http.Client
	ibanHasher        *iban.Hasher
}

// SetProductActivationKey configures Novalnet API v2's mandatory merchant.signature field.
func (n *NovalnetAdapter) SetProductActivationKey(signature string) {
	n.merchantSignature = strings.TrimSpace(signature)
}

func (n *NovalnetAdapter) merchantPayload() map[string]any {
	m := map[string]any{
		"tariff": n.tariffID,
	}
	if n.merchantSignature != "" {
		m["signature"] = n.merchantSignature
	}
	return m
}

// NewNovalnetAdapter constructs a Novalnet REST API v2 gateway adapter.
func NewNovalnetAdapter(baseURL, apiKey, tariffID, secretActive, secretPrevious string, httpClient *http.Client, hasher *iban.Hasher) (*NovalnetAdapter, error) {
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("novalnet base URL is required")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("novalnet API key is required")
	}
	if strings.TrimSpace(tariffID) == "" {
		return nil, errors.New("novalnet tariff ID is required")
	}
	if len(secretActive) < 16 {
		return nil, errors.New("novalnet active webhook secret must be at least 16 characters")
	}
	if hasher == nil {
		return nil, errors.New("iban hasher is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &NovalnetAdapter{
		baseURL:        strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		accessKeyB64:   base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(apiKey))),
		tariffID:       strings.TrimSpace(tariffID),
		secretActive:   secretActive,
		secretPrevious: secretPrevious,
		httpClient:     httpClient,
		ibanHasher:     hasher,
	}, nil
}

// Name returns "novalnet".
func (n *NovalnetAdapter) Name() string {
	return contract.ProviderNovalnet
}

type novalnetResult struct {
	RedirectURL string `json:"redirect_url"`
	Status      string `json:"status"`
	StatusCode  int    `json:"status_code"`
	StatusText  string `json:"status_text"`
}

type novalnetTransaction struct {
	TID         json.Number `json:"tid"`
	Status      string      `json:"status"`
	Amount      *int64      `json:"amount,omitempty"`
	Currency    string      `json:"currency"`
	OrderNo     string      `json:"order_no"`
	PaymentType string      `json:"payment_type"`
	Date        string      `json:"date"`
	BankDetails struct {
		IBAN string `json:"iban"`
		BIC  string `json:"bic"`
	} `json:"bank_details"`
}

// CreateCheckout initiates a Novalnet hosted payment page session via POST /seamless/payment.
func (n *NovalnetAdapter) CreateCheckout(ctx context.Context, cmd contract.CheckoutCommand) (contract.CheckoutSession, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CheckoutSession{}, err
	}

	txPayload := map[string]any{
		"amount":           cmd.AmountMinor,
		"currency":         strings.ToUpper(cmd.Currency),
		"order_no":         fmt.Sprintf("CHK-%d", cmd.CheckoutID),
		"return_url":       cmd.SuccessURL,
		"error_return_url": cmd.CancelURL,
	}
	if cmd.Mode == contract.ModeRecurring {
		txPayload["create_token"] = 1
	}

	reqBody := map[string]any{
		"merchant": n.merchantPayload(),
		"customer": map[string]any{
			"customer_no": fmt.Sprintf("USR-%d", cmd.UserID),
			"email":       cmd.CustomerEmail,
			"billing": map[string]string{
				"country_code": cmd.CountryCode,
			},
		},
		"transaction": txPayload,
		"hosted_page": map[string]any{
			"return_url": cmd.SuccessURL,
			"error_url":  cmd.CancelURL,
		},
		"custom": map[string]any{
			"input1":    "idempotency_key",
			"inputval1": cmd.IdempotencyKey,
			"input2":    "plan_code",
			"inputval2": cmd.PlanCode,
		},
	}

	var resp struct {
		Result      novalnetResult      `json:"result"`
		Transaction novalnetTransaction `json:"transaction"`
	}
	if err := n.doJSON(ctx, http.MethodPost, "/seamless/payment", reqBody, &resp); err != nil {
		return contract.CheckoutSession{}, err
	}
	if strings.ToUpper(resp.Result.Status) != "SUCCESS" {
		return contract.CheckoutSession{}, fmt.Errorf("%w: novalnet checkout rejected (%s)", ErrProviderRejected, iban.Redact(resp.Result.StatusText))
	}

	tid := strings.TrimSpace(resp.Transaction.TID.String())
	if tid == "" {
		return contract.CheckoutSession{}, fmt.Errorf("%w: novalnet response missing tid", ErrProviderTransient)
	}
	sess := contract.CheckoutSession{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderNovalnet,
		ExternalSessionID: tid,
		ExternalRefID:     tid,
		RedirectURL:       resp.Result.RedirectURL,
		Status:            strings.ToLower(resp.Transaction.Status),
		ExpiresAtMs:       time.Now().UTC().Add(30 * time.Minute).UnixMilli(),
	}
	if err := sess.Validate(); err != nil {
		return contract.CheckoutSession{}, fmt.Errorf("%w: invalid novalnet session: %v", ErrProviderTransient, err)
	}
	return sess, nil
}

// CreateMandate initiates a Novalnet SEPA mandate token via POST /payment.
func (n *NovalnetAdapter) CreateMandate(ctx context.Context, cmd contract.MandateCommand) (contract.MandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.MandateResult{}, err
	}
	var normIBAN, ibanHash, bankCountry string
	if strings.TrimSpace(cmd.RawIBAN) != "" {
		var err error
		normIBAN, err = iban.Normalize(cmd.RawIBAN)
		if err != nil {
			return contract.MandateResult{}, fmt.Errorf("%w: invalid IBAN", ErrProviderRejected)
		}
		ibanHash, bankCountry, err = n.ibanHasher.Hash(normIBAN)
		if err != nil {
			return contract.MandateResult{}, err
		}
	}

	txPayload := map[string]any{
		"payment_type": "DIRECT_DEBIT_SEPA",
		"amount":       0,
		"currency":     strings.ToUpper(cmd.Currency),
		"create_token": 1,
	}
	if normIBAN != "" {
		txPayload["payment_data"] = map[string]string{
			"iban": normIBAN,
		}
	}

	reqBody := map[string]any{
		"merchant": n.merchantPayload(),
		"customer": map[string]any{
			"customer_no": fmt.Sprintf("USR-%d", cmd.UserID),
			"email":       cmd.CustomerEmail,
			"billing":     map[string]string{"country_code": cmd.CountryCode},
		},
		"transaction": txPayload,
	}
	var resp struct {
		Result      novalnetResult      `json:"result"`
		Transaction novalnetTransaction `json:"transaction"`
	}
	if err := n.doJSON(ctx, http.MethodPost, "/payment", reqBody, &resp); err != nil {
		return contract.MandateResult{}, err
	}
	if strings.ToUpper(resp.Result.Status) != "SUCCESS" {
		return contract.MandateResult{}, fmt.Errorf("%w: novalnet mandate rejected (%s)", ErrProviderRejected, iban.Redact(resp.Result.StatusText))
	}
	return contract.MandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderNovalnet,
		ExternalMandateRef: strings.TrimSpace(resp.Transaction.TID.String()),
		Status:             contract.EventMandateActive,
		BankCountryCode:    bankCountry,
		IBANHash:           ibanHash,
		CreatedAtMs:        time.Now().UTC().UnixMilli(),
	}, nil
}

// CancelMandate calls POST /subscription/cancel on Novalnet REST API v2.
// Note: Novalnet v2 does not enforce an HTTP Idempotency-Key header on this endpoint;
// cmd.IdempotencyKey is attached in custom metadata for audit correlation while server/
// owns durable deduplication.
func (n *NovalnetAdapter) CancelMandate(ctx context.Context, cmd contract.CancelMandateCommand) (contract.CancelMandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CancelMandateResult{}, err
	}
	reqBody := map[string]any{
		"subscription": map[string]any{
			"tid":    cmd.ExternalMandateRef,
			"reason": firstNonEmptyString(cmd.Reason, "User cancelled"),
		},
		"custom": map[string]any{
			"input1":    "idempotency_key",
			"inputval1": cmd.IdempotencyKey,
		},
	}
	var resp struct {
		Result novalnetResult `json:"result"`
	}
	if err := n.doJSON(ctx, http.MethodPost, "/subscription/cancel", reqBody, &resp); err != nil {
		return contract.CancelMandateResult{}, err
	}
	if strings.ToUpper(resp.Result.Status) != "SUCCESS" {
		return contract.CancelMandateResult{}, fmt.Errorf("%w: novalnet cancel rejected (%s)", ErrProviderRejected, iban.Redact(resp.Result.StatusText))
	}
	return contract.CancelMandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderNovalnet,
		ExternalMandateRef: cmd.ExternalMandateRef,
		Status:             contract.EventMandateCancelled,
		CancelledAtMs:      time.Now().UTC().UnixMilli(),
	}, nil
}

// ChargeMandate initiates an off-session recurring payment using a tokenized Novalnet payment/mandate reference via POST /payment.
func (n *NovalnetAdapter) ChargeMandate(ctx context.Context, cmd contract.RecurringChargeCommand) (contract.RecurringChargeResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	idemDigest := sha256.Sum256([]byte(cmd.IdempotencyKey))
	orderNo := fmt.Sprintf("REN-%d-%s", cmd.SubscriptionID, hex.EncodeToString(idemDigest[:4]))
	reqBody := map[string]any{
		"merchant": n.merchantPayload(),
		"customer": map[string]any{
			"customer_no": fmt.Sprintf("USR-%d", cmd.UserID),
		},
		"transaction": map[string]any{
			"amount":   cmd.AmountMinor,
			"currency": strings.ToUpper(cmd.Currency),
			"order_no": orderNo,
			"payment_data": map[string]string{
				"token": cmd.ExternalMandateRef,
			},
		},
		"custom": map[string]any{
			"input1":    "idempotency_key",
			"inputval1": cmd.IdempotencyKey,
			"input2":    "subscription_id",
			"inputval2": fmt.Sprintf("%d", cmd.SubscriptionID),
		},
	}
	var resp struct {
		Result      novalnetResult      `json:"result"`
		Transaction novalnetTransaction `json:"transaction"`
	}
	if err := n.doJSON(ctx, http.MethodPost, "/payment", reqBody, &resp); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	if strings.ToUpper(resp.Result.Status) != "SUCCESS" {
		return contract.RecurringChargeResult{}, fmt.Errorf("%w: novalnet recurring charge rejected (%s)", ErrProviderRejected, iban.Redact(resp.Result.StatusText))
	}
	tid := strings.TrimSpace(resp.Transaction.TID.String())
	if tid == "" {
		return contract.RecurringChargeResult{}, fmt.Errorf("%w: novalnet recurring charge missing tid", ErrProviderTransient)
	}
	return contract.RecurringChargeResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderNovalnet,
		ExternalPaymentRef: tid,
		Status:             mapNovalnetStatus(contract.ResourcePayment, resp.Transaction.Status, resp.Result.StatusText),
		CreatedAtMs:        time.Now().UTC().UnixMilli(),
	}, nil
}

// CreateRefund calls POST /transaction/refund on Novalnet REST API v2.
// Note: Novalnet v2 does not enforce HTTP Idempotency-Key deduplication natively on refunds;
// cmd.IdempotencyKey is carried in custom metadata and server/ enforces durable reservation + reconciliation.
func (n *NovalnetAdapter) CreateRefund(ctx context.Context, cmd contract.RefundCommand) (contract.RefundResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RefundResult{}, err
	}
	reqBody := map[string]any{
		"transaction": map[string]any{
			"tid":    cmd.ExternalPaymentRef,
			"amount": cmd.AmountMinor,
			"reason": firstNonEmptyString(cmd.Reason, "Refund"),
		},
		"custom": map[string]any{
			"input1":    "idempotency_key",
			"inputval1": cmd.IdempotencyKey,
		},
	}
	var resp struct {
		Result      novalnetResult      `json:"result"`
		Transaction novalnetTransaction `json:"transaction"`
	}
	if err := n.doJSON(ctx, http.MethodPost, "/transaction/refund", reqBody, &resp); err != nil {
		return contract.RefundResult{}, err
	}
	if strings.ToUpper(resp.Result.Status) != "SUCCESS" {
		return contract.RefundResult{}, fmt.Errorf("%w: novalnet refund rejected (%s)", ErrProviderRejected, iban.Redact(resp.Result.StatusText))
	}
	refundRef := strings.TrimSpace(resp.Transaction.TID.String())
	if refundRef == "" {
		refundRef = cmd.ExternalPaymentRef + "-refund"
	}
	return contract.RefundResult{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderNovalnet,
		ExternalRefundRef: refundRef,
		Status:            contract.EventPaymentRefunded,
		RefundedAtMs:      time.Now().UTC().UnixMilli(),
	}, nil
}

// QueryPaymentStatus calls POST /transaction/details on Novalnet REST API v2.
func (n *NovalnetAdapter) QueryPaymentStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error) {
	return n.queryTransactionDetails(ctx, contract.ResourcePayment, externalRefID)
}

// QueryMandateStatus calls POST /transaction/details on Novalnet REST API v2.
func (n *NovalnetAdapter) QueryMandateStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error) {
	return n.queryTransactionDetails(ctx, contract.ResourceMandate, externalRefID)
}

// QueryRefundStatus calls POST /transaction/details on Novalnet REST API v2.
func (n *NovalnetAdapter) QueryRefundStatus(ctx context.Context, externalRefID, _ string) (contract.StatusResult, error) {
	return n.queryTransactionDetails(ctx, contract.ResourceRefund, externalRefID)
}

func (n *NovalnetAdapter) queryTransactionDetails(ctx context.Context, resourceType, externalRefID string) (contract.StatusResult, error) {
	reqBody := map[string]any{
		"transaction": map[string]any{"tid": externalRefID},
	}
	var resp struct {
		Result      novalnetResult      `json:"result"`
		Transaction novalnetTransaction `json:"transaction"`
	}
	if err := n.doJSON(ctx, http.MethodPost, "/transaction/details", reqBody, &resp); err != nil {
		return contract.StatusResult{}, err
	}
	txTID := strings.TrimSpace(resp.Transaction.TID.String())
	txStatus := strings.TrimSpace(resp.Transaction.Status)
	if strings.ToUpper(resp.Result.Status) != "SUCCESS" {
		// Novalnet returns result.status="FAILURE" alongside transaction.status="FAILURE" for failed
		// payments (e.g. status_code 106 Insufficient funds). Only classify as ErrNotFound when no
		// transaction record was returned.
		if txTID == "" || txStatus == "" {
			return contract.StatusResult{}, fmt.Errorf("%w: novalnet details failed (%s)", ErrNotFound, iban.Redact(resp.Result.StatusText))
		}
	}

	var amt int64
	if resp.Transaction.Amount != nil {
		amt = *resp.Transaction.Amount
	}
	var ibanHash, bankCountry string
	if strings.TrimSpace(resp.Transaction.BankDetails.IBAN) != "" {
		if h, c, err := n.ibanHasher.Hash(resp.Transaction.BankDetails.IBAN); err == nil {
			ibanHash = h
			bankCountry = c
		}
	}
	canonicalStatus := mapNovalnetStatus(resourceType, txStatus, resp.Result.StatusText)
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderNovalnet,
		ResourceType:    resourceType,
		ExternalRefID:   firstNonEmptyString(txTID, externalRefID),
		CanonicalStatus: canonicalStatus,
		AmountMinor:     amt,
		Currency:        strings.ToUpper(strings.TrimSpace(resp.Transaction.Currency)),
		BankCountryCode: bankCountry,
		IBANHash:        ibanHash,
		FailureReason:   iban.Redact(resp.Result.StatusText),
		UpdatedAtMs:     time.Now().UTC().UnixMilli(),
	}, nil
}

type novalnetWebhookPayload struct {
	Event struct {
		Type     string      `json:"type"`
		Checksum string      `json:"checksum"`
		TID      json.Number `json:"tid"`
		ParentID json.Number `json:"parent_tid"`
	} `json:"event"`
	Result      novalnetResult      `json:"result"`
	Transaction novalnetTransaction `json:"transaction"`
}

// VerifyAndParseWebhook verifies Novalnet's documented SHA-256 checksum over:
//
//	tid + event.type + result.status + [transaction.amount] + [transaction.currency] + reverse(secret)
//
// supporting dual active + previous secret rotation in constant time, hashes any
// raw IBAN in transaction.bank_details.iban, and emits a CanonicalWebhookEvent.
func (n *NovalnetAdapter) VerifyAndParseWebhook(_ context.Context, headers http.Header, body []byte) ([]contract.CanonicalWebhookEvent, error) {
	var payload novalnetWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: decode novalnet webhook: %v", ErrInvalidWebhookPayload, err)
	}

	providedChecksum := strings.ToLower(strings.TrimSpace(headers.Get(headerNovalnetChecksum)))
	if providedChecksum == "" {
		providedChecksum = strings.ToLower(strings.TrimSpace(payload.Event.Checksum))
	}
	if providedChecksum == "" {
		return nil, ErrInvalidSignature
	}

	tid := strings.TrimSpace(payload.Event.TID.String())
	if tid == "" {
		tid = strings.TrimSpace(payload.Transaction.TID.String())
	}
	if tid == "" || strings.TrimSpace(payload.Event.Type) == "" || strings.TrimSpace(payload.Result.Status) == "" {
		return nil, fmt.Errorf("%w: novalnet webhook missing tid, event.type, or result.status", ErrInvalidWebhookPayload)
	}

	tokenBase := tid + payload.Event.Type + payload.Result.Status
	if payload.Transaction.Amount != nil {
		tokenBase += strconv.FormatInt(*payload.Transaction.Amount, 10)
	}
	if payload.Transaction.Currency != "" {
		tokenBase += payload.Transaction.Currency
	}

	if !verifyNovalnetDualChecksum(providedChecksum, tokenBase, n.secretActive, n.secretPrevious) {
		return nil, ErrInvalidSignature
	}

	// Reject mismatched unchecked transaction.tid vs checksum-bound event.tid on primary payment events
	// to prevent cross-user transaction spoofing with a captured checksum.
	eventTID := strings.TrimSpace(payload.Event.TID.String())
	txTID := strings.TrimSpace(payload.Transaction.TID.String())
	etUpper := strings.ToUpper(strings.TrimSpace(payload.Event.Type))
	if eventTID != "" && txTID != "" && eventTID != txTID && (etUpper == "PAYMENT" || etUpper == "TRANSACTION_CAPTURE") {
		return nil, fmt.Errorf("%w: novalnet event.tid and transaction.tid mismatch", ErrInvalidWebhookPayload)
	}

	eventType, ok := mapNovalnetWebhookEventType(payload.Event.Type, payload.Result.Status, payload.Transaction.Status, payload.Result.StatusText)
	if !ok {
		return nil, nil
	}

	var amt int64
	if payload.Transaction.Amount != nil && *payload.Transaction.Amount >= 0 {
		amt = *payload.Transaction.Amount
	}
	var ibanHash, bankCountry string
	if strings.TrimSpace(payload.Transaction.BankDetails.IBAN) != "" {
		if h, c, err := n.ibanHasher.Hash(payload.Transaction.BankDetails.IBAN); err == nil {
			ibanHash = h
			bankCountry = c
		}
	}

	parentTID := strings.TrimSpace(payload.Event.ParentID.String())

	var extRef, parentRef, mandateRef, extRefundRef string
	switch etUpper {
	case "RENEWAL", "INSTALMENT":
		// Prefer checksum-bound tid first; parent_tid links back to the original subscription.
		extRef = firstNonEmptyString(tid, txTID)
		parentRef = parentTID
	case "TRANSACTION_REFUND":
		extRef = firstNonEmptyString(parentTID, tid, txTID)
		parentRef = parentTID
		extRefundRef = firstNonEmptyString(tid, txTID)
	case "CHARGEBACK":
		extRef = firstNonEmptyString(parentTID, tid, txTID)
		parentRef = parentTID
	case "SUBSCRIPTION_CANCEL", "SUBSCRIPTION_SUSPEND", "SUBSCRIPTION_REACTIVATE":
		extRef = firstNonEmptyString(parentTID, tid, txTID)
		mandateRef = extRef
	default:
		// Always bind primary payment events to the checksum-verified event.tid first.
		extRef = firstNonEmptyString(tid, txTID, parentTID)
		parentRef = parentTID
	}

	evt := contract.CanonicalWebhookEvent{
		Version:           contract.ContractVersionV1,
		EventID:           fmt.Sprintf("novalnet:%s:%s:%s", tid, strings.ToLower(payload.Event.Type), eventType),
		Provider:          contract.ProviderNovalnet,
		ExternalRefID:     extRef,
		ParentRefID:       parentRef,
		MandateRefID:      mandateRef,
		ExternalRefundRef: extRefundRef,
		EventType:         eventType,
		AmountMinor:       amt,
		Currency:          strings.ToUpper(strings.TrimSpace(payload.Transaction.Currency)),
		BankCountryCode:   bankCountry,
		IBANHash:          ibanHash,
		FailureReason:     iban.Redact(payload.Result.StatusText),
		OccurredAtMs:      parseNovalnetTimestampOrNowMs(payload.Transaction.Date),
	}
	if err := evt.Validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid normalized novalnet event: %v", ErrInvalidWebhookPayload, err)
	}
	return []contract.CanonicalWebhookEvent{evt}, nil
}

// HealthCheck verifies API access key and connectivity via POST /merchant/details.
func (n *NovalnetAdapter) HealthCheck(ctx context.Context) error {
	var resp struct {
		Result novalnetResult `json:"result"`
	}
	if err := n.doJSON(ctx, http.MethodPost, "/merchant/details", map[string]any{"merchant": n.merchantPayload()}, &resp); err != nil {
		return err
	}
	if resp.Result.Status != "" && strings.ToUpper(resp.Result.Status) != "SUCCESS" {
		return fmt.Errorf("%w: novalnet health status %s", ErrProviderTransient, resp.Result.Status)
	}
	return nil
}

func (n *NovalnetAdapter) doJSON(ctx context.Context, method, path string, reqBody any, dst any) error {
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal novalnet request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, n.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("build novalnet request: %w", err)
	}
	req.Header.Set(headerNovalnetAccessKey, n.accessKeyB64)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := n.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: novalnet request failed: %v", ErrProviderTransient, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := readBoundedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("%w: read novalnet response: %v", ErrProviderTransient, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyHTTPStatusError(contract.ProviderNovalnet, resp.StatusCode, iban.Redact(extractErrorType(respBytes)))
	}
	if dst != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("%w: decode novalnet response: %v", ErrProviderTransient, err)
		}
	}
	return nil
}

// ComputeNovalnetChecksum computes Novalnet's documented SHA-256 hex checksum.
func ComputeNovalnetChecksum(tokenBase, secret string) string {
	sum := sha256.Sum256([]byte(tokenBase + reverseString(secret)))
	return hex.EncodeToString(sum[:])
}

func verifyNovalnetDualChecksum(providedHex, tokenBase, activeSecret, previousSecret string) bool {
	if len(providedHex) != 64 {
		return false
	}
	if activeSecret != "" {
		expected := ComputeNovalnetChecksum(tokenBase, activeSecret)
		if subtle.ConstantTimeCompare([]byte(providedHex), []byte(expected)) == 1 {
			return true
		}
	}
	if previousSecret != "" {
		expected := ComputeNovalnetChecksum(tokenBase, previousSecret)
		if subtle.ConstantTimeCompare([]byte(providedHex), []byte(expected)) == 1 {
			return true
		}
	}
	return false
}

func reverseString(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

func mapNovalnetStatus(resourceType, txStatus, statusText string) string {
	st := strings.ToUpper(strings.TrimSpace(txStatus))
	switch resourceType {
	case contract.ResourceMandate:
		switch st {
		case "CONFIRMED", "ACTIVE":
			return contract.StatusMandateActive
		case "DEACTIVATED", "CANCELLED":
			return contract.StatusMandateCancelled
		case "FAILURE":
			return contract.StatusMandateFailed
		default:
			return contract.StatusMandatePending
		}
	case contract.ResourceRefund:
		switch st {
		case "CONFIRMED":
			return contract.StatusRefundSucceeded
		case "DEACTIVATED", "FAILURE":
			return contract.StatusRefundFailed
		default:
			return contract.StatusRefundPending
		}
	default:
		switch st {
		case "CONFIRMED":
			return contract.StatusPaymentSettled
		case "PENDING", "ON_HOLD":
			return contract.StatusPaymentPending
		case "DEACTIVATED":
			return contract.StatusPaymentFailedPermanent
		case "FAILURE":
			if isPermanentFailureReason(statusText) {
				return contract.StatusPaymentFailedPermanent
			}
			return contract.StatusPaymentFailedRecover
		default:
			return contract.StatusPaymentPending
		}
	}
}

func mapNovalnetWebhookEventType(eventType, resultStatus, txStatus, statusText string) (string, bool) {
	et := strings.ToUpper(strings.TrimSpace(eventType))
	rs := strings.ToUpper(strings.TrimSpace(resultStatus))
	st := strings.ToUpper(strings.TrimSpace(txStatus))
	switch et {
	case "PAYMENT", "TRANSACTION_CAPTURE", "TRANSACTION_UPDATE", "RENEWAL", "INSTALMENT":
		if rs != "SUCCESS" {
			if st == "DEACTIVATED" || isPermanentFailureReason(statusText) {
				return contract.EventPaymentFailedPermanent, true
			}
			return contract.EventPaymentFailedRecover, true
		}
		if st == "CONFIRMED" {
			return contract.EventPaymentSettled, true
		}
		if st == "PENDING" || st == "ON_HOLD" {
			return contract.EventPaymentPending, true
		}
		if st == "DEACTIVATED" {
			return contract.EventPaymentFailedPermanent, true
		}
		if st == "" {
			return "", false
		}
		if isPermanentFailureReason(statusText) {
			return contract.EventPaymentFailedPermanent, true
		}
		return contract.EventPaymentFailedRecover, true
	case "TRANSACTION_CANCEL":
		return contract.EventPaymentFailedPermanent, true
	case "TRANSACTION_REFUND":
		if rs != "SUCCESS" {
			return "", false
		}
		return contract.EventPaymentRefunded, true
	case "CHARGEBACK":
		return contract.EventPaymentChargeback, true
	case "SUBSCRIPTION_CANCEL", "SUBSCRIPTION_SUSPEND":
		if rs != "SUCCESS" {
			return "", false
		}
		return contract.EventMandateCancelled, true
	case "SUBSCRIPTION_REACTIVATE":
		if rs != "SUCCESS" {
			return "", false
		}
		return contract.EventMandateActive, true
	default:
		return "", false
	}
}

func parseNovalnetTimestampOrNowMs(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().UnixMilli()
	}
	loc, locErr := time.LoadLocation("Europe/Berlin")
	if locErr != nil {
		loc = time.UTC
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", raw, loc); err == nil {
		return t.UTC().UnixMilli()
	}
	return time.Now().UTC().UnixMilli()
}
