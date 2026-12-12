package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

const (
	goCardlessAPIVersion       = "2015-07-06"
	headerGoCardlessVersion    = "GoCardless-Version"
	headerGoCardlessWebhookSig = "Webhook-Signature"
)

// GoCardlessAdapter implements PaymentGateway against GoCardless REST API v2.
type GoCardlessAdapter struct {
	baseURL        string
	apiToken       string
	secretActive   string
	secretPrevious string
	httpClient     *http.Client
	ibanHasher     *iban.Hasher
}

// NewGoCardlessAdapter constructs a GoCardless REST API v2 gateway adapter.
func NewGoCardlessAdapter(baseURL, apiToken, secretActive, secretPrevious string, httpClient *http.Client, hasher *iban.Hasher) (*GoCardlessAdapter, error) {
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("gocardless base URL is required")
	}
	if strings.TrimSpace(apiToken) == "" {
		return nil, errors.New("gocardless API token is required")
	}
	if len(secretActive) < 16 {
		return nil, errors.New("gocardless active webhook secret must be at least 16 characters")
	}
	if hasher == nil {
		return nil, errors.New("iban hasher is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &GoCardlessAdapter{
		baseURL:        strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiToken:       strings.TrimSpace(apiToken),
		secretActive:   secretActive,
		secretPrevious: secretPrevious,
		httpClient:     httpClient,
		ibanHasher:     hasher,
	}, nil
}

// Name returns "gocardless".
func (g *GoCardlessAdapter) Name() string {
	return contract.ProviderGoCardless
}

// CreateCheckout initializes a GoCardless Billing Request followed by a Billing Request Flow.
func (g *GoCardlessAdapter) CreateCheckout(ctx context.Context, cmd contract.CheckoutCommand) (contract.CheckoutSession, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CheckoutSession{}, err
	}

	brPayload := map[string]any{
		"metadata": mergeGoCardlessMetadata(cmd.Metadata, map[string]string{
			"checkout_id": fmt.Sprintf("%d", cmd.CheckoutID),
			"user_id":     fmt.Sprintf("%d", cmd.UserID),
			"plan_code":   cmd.PlanCode,
		}),
	}
	if cmd.Mode == contract.ModeRecurring {
		scheme, err := goCardlessSchemeForCurrencyStrict(cmd.Currency)
		if err != nil {
			return contract.CheckoutSession{}, err
		}
		brPayload["mandate_request"] = map[string]any{
			"currency": cmd.Currency,
			"scheme":   scheme,
		}
	}
	brPayload["payment_request"] = map[string]any{
		"description": cmd.Description,
		"amount":      cmd.AmountMinor,
		"currency":    cmd.Currency,
	}

	var brResp struct {
		BillingRequests struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Links  struct {
				MandateRequest string `json:"mandate_request"`
				PaymentRequest string `json:"payment_request"`
			} `json:"links"`
		} `json:"billing_requests"`
	}
	if err := g.doJSON(ctx, http.MethodPost, "/billing_requests", boundGoCardlessIdempotencyKey(cmd.IdempotencyKey, "-br"), map[string]any{"billing_requests": brPayload}, &brResp); err != nil {
		return contract.CheckoutSession{}, err
	}
	brID := strings.TrimSpace(brResp.BillingRequests.ID)
	if brID == "" {
		return contract.CheckoutSession{}, fmt.Errorf("%w: gocardless billing_request missing id", ErrProviderTransient)
	}

	flowReq := map[string]any{
		"billing_request_flows": map[string]any{
			"redirect_uri": cmd.SuccessURL,
			"exit_uri":     cmd.CancelURL,
			"links": map[string]string{
				"billing_request": brID,
			},
		},
	}
	var flowResp struct {
		BillingRequestFlows struct {
			ID               string `json:"id"`
			AuthorisationURL string `json:"authorisation_url"`
			ExpiresAt        string `json:"expires_at"`
		} `json:"billing_request_flows"`
	}
	if err := g.doJSON(ctx, http.MethodPost, "/billing_request_flows", boundGoCardlessIdempotencyKey(cmd.IdempotencyKey, "-flow"), flowReq, &flowResp); err != nil {
		return contract.CheckoutSession{}, err
	}

	expiresAtMs := time.Now().UTC().Add(30 * time.Minute).UnixMilli()
	if flowResp.BillingRequestFlows.ExpiresAt != "" {
		if parsed, err := time.Parse(time.RFC3339, flowResp.BillingRequestFlows.ExpiresAt); err == nil {
			expiresAtMs = parsed.UTC().UnixMilli()
		}
	}

	sess := contract.CheckoutSession{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderGoCardless,
		ExternalSessionID: flowResp.BillingRequestFlows.ID,
		ExternalRefID:     brID,
		RedirectURL:       flowResp.BillingRequestFlows.AuthorisationURL,
		MandateID:         brResp.BillingRequests.Links.MandateRequest,
		Status:            "pending",
		ExpiresAtMs:       expiresAtMs,
	}
	if err := sess.Validate(); err != nil {
		return contract.CheckoutSession{}, fmt.Errorf("%w: invalid gocardless session: %v", ErrProviderTransient, err)
	}
	return sess, nil
}

// CreateMandate creates a standalone GoCardless mandate billing request.
func (g *GoCardlessAdapter) CreateMandate(ctx context.Context, cmd contract.MandateCommand) (contract.MandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.MandateResult{}, err
	}
	// Validate and hash raw IBAN BEFORE creating an upstream Billing Request so invalid IBANs
	// fail fast with 400 and never leak orphaned GoCardless Billing Requests.
	var ibanHash, bankCountry string
	if strings.TrimSpace(cmd.RawIBAN) != "" {
		h, c, err := g.ibanHasher.Hash(cmd.RawIBAN)
		if err != nil {
			return contract.MandateResult{}, fmt.Errorf("%w: %v", ErrProviderRejected, err)
		}
		ibanHash = h
		bankCountry = c
	}

	scheme := cmd.Scheme
	if scheme == "" {
		var errScheme error
		scheme, errScheme = goCardlessSchemeForCurrencyStrict(cmd.Currency)
		if errScheme != nil {
			return contract.MandateResult{}, errScheme
		}
	}
	reqBody := map[string]any{
		"billing_requests": map[string]any{
			"mandate_request": map[string]any{
				"currency": cmd.Currency,
				"scheme":   scheme,
			},
			"metadata": mergeGoCardlessMetadata(cmd.Metadata, map[string]string{
				"user_id": fmt.Sprintf("%d", cmd.UserID),
			}),
		},
	}
	var resp struct {
		BillingRequests struct {
			ID        string `json:"id"`
			Status    string `json:"status"`
			CreatedAt string `json:"created_at"`
			Links     struct {
				MandateRequest string `json:"mandate_request"`
			} `json:"links"`
		} `json:"billing_requests"`
	}
	if err := g.doJSON(ctx, http.MethodPost, "/billing_requests", boundGoCardlessIdempotencyKey(cmd.IdempotencyKey, ""), reqBody, &resp); err != nil {
		return contract.MandateResult{}, err
	}

	ref := resp.BillingRequests.Links.MandateRequest
	if ref == "" {
		ref = resp.BillingRequests.ID
	}
	createdMs := parseRFC3339OrNowMs(resp.BillingRequests.CreatedAt)
	return contract.MandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderGoCardless,
		ExternalMandateRef: ref,
		Status:             contract.EventMandateCreated,
		BankCountryCode:    bankCountry,
		IBANHash:           ibanHash,
		CreatedAtMs:        createdMs,
	}, nil
}

// CancelMandate calls POST /mandates/{id}/actions/cancel.
func (g *GoCardlessAdapter) CancelMandate(ctx context.Context, cmd contract.CancelMandateCommand) (contract.CancelMandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.CancelMandateResult{}, err
	}
	path := fmt.Sprintf("/mandates/%s/actions/cancel", url.PathEscape(cmd.ExternalMandateRef))
	payload := map[string]any{
		"data": map[string]any{
			"metadata": map[string]string{"reason": cmd.Reason},
		},
	}
	var resp struct {
		Mandates struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"mandates"`
	}
	if err := g.doJSON(ctx, http.MethodPost, path, cmd.IdempotencyKey, payload, &resp); err != nil {
		return contract.CancelMandateResult{}, err
	}
	return contract.CancelMandateResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderGoCardless,
		ExternalMandateRef: cmd.ExternalMandateRef,
		Status:             contract.EventMandateCancelled,
		CancelledAtMs:      time.Now().UTC().UnixMilli(),
	}, nil
}

// CreateRefund calls GET /payments/{id} to read amount_refunded and then POST /refunds on GoCardless
// with the mandatory total_amount_confirmation safeguard (GoCardless API v2).
// ChargeMandate creates a recurring payment against an active GoCardless mandate via POST /payments.
func (g *GoCardlessAdapter) ChargeMandate(ctx context.Context, cmd contract.RecurringChargeCommand) (contract.RecurringChargeResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	if _, err := goCardlessSchemeForCurrencyStrict(cmd.Currency); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	payload := map[string]any{
		"payments": map[string]any{
			"amount":      cmd.AmountMinor,
			"currency":    strings.ToUpper(cmd.Currency),
			"description": cmd.Description,
			"links": map[string]string{
				"mandate": cmd.ExternalMandateRef,
			},
			"metadata": mergeGoCardlessMetadata(cmd.Metadata, map[string]string{
				"subscription_id": fmt.Sprintf("%d", cmd.SubscriptionID),
				"user_id":         fmt.Sprintf("%d", cmd.UserID),
			}),
		},
	}
	var resp struct {
		Payments struct {
			ID        string `json:"id"`
			Status    string `json:"status"`
			CreatedAt string `json:"created_at"`
		} `json:"payments"`
	}
	if err := g.doJSON(ctx, http.MethodPost, "/payments", boundGoCardlessIdempotencyKey(cmd.IdempotencyKey, "-pay"), payload, &resp); err != nil {
		return contract.RecurringChargeResult{}, err
	}
	payID := strings.TrimSpace(resp.Payments.ID)
	if payID == "" {
		return contract.RecurringChargeResult{}, fmt.Errorf("%w: gocardless recurring payment missing id", ErrProviderTransient)
	}
	return contract.RecurringChargeResult{
		Version:            contract.ContractVersionV1,
		Provider:           contract.ProviderGoCardless,
		ExternalPaymentRef: payID,
		Status:             mapGoCardlessPaymentStatus(resp.Payments.Status),
		CreatedAtMs:        parseRFC3339OrNowMs(resp.Payments.CreatedAt),
	}, nil
}

// CreateRefund initiates a GoCardless refund via POST /refunds.
func (g *GoCardlessAdapter) CreateRefund(ctx context.Context, cmd contract.RefundCommand) (contract.RefundResult, error) {
	if err := cmd.Validate(); err != nil {
		return contract.RefundResult{}, err
	}
	payPath := fmt.Sprintf("/payments/%s", url.PathEscape(cmd.ExternalPaymentRef))
	var payResp struct {
		Payments struct {
			ID             string `json:"id"`
			Currency       string `json:"currency"`
			AmountRefunded int64  `json:"amount_refunded"`
		} `json:"payments"`
	}
	if err := g.doJSON(ctx, http.MethodGet, payPath, "", nil, &payResp); err != nil {
		return contract.RefundResult{}, err
	}
	if payCur := strings.ToUpper(strings.TrimSpace(payResp.Payments.Currency)); payCur != "" && payCur != strings.ToUpper(strings.TrimSpace(cmd.Currency)) {
		return contract.RefundResult{}, fmt.Errorf("%w: refund currency %s does not match payment currency %s", ErrProviderRejected, cmd.Currency, payCur)
	}
	totalConfirmation := payResp.Payments.AmountRefunded + cmd.AmountMinor

	payload := map[string]any{
		"refunds": map[string]any{
			"amount":                    cmd.AmountMinor,
			"total_amount_confirmation": totalConfirmation,
			"links": map[string]string{
				"payment": cmd.ExternalPaymentRef,
			},
			"metadata": map[string]string{
				"reason": cmd.Reason,
			},
		},
	}
	var resp struct {
		Refunds struct {
			ID        string `json:"id"`
			CreatedAt string `json:"created_at"`
		} `json:"refunds"`
	}
	if err := g.doJSON(ctx, http.MethodPost, "/refunds", boundGoCardlessIdempotencyKey(cmd.IdempotencyKey, ""), payload, &resp); err != nil {
		return contract.RefundResult{}, err
	}
	if strings.TrimSpace(resp.Refunds.ID) == "" {
		return contract.RefundResult{}, fmt.Errorf("%w: gocardless refund response missing id", ErrProviderTransient)
	}
	return contract.RefundResult{
		Version:           contract.ContractVersionV1,
		Provider:          contract.ProviderGoCardless,
		ExternalRefundRef: resp.Refunds.ID,
		Status:            contract.EventPaymentRefunded,
		RefundedAtMs:      parseRFC3339OrNowMs(resp.Refunds.CreatedAt),
	}, nil
}

// QueryPaymentStatus calls GET /payments/{id}.
func (g *GoCardlessAdapter) QueryPaymentStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error) {
	path := fmt.Sprintf("/payments/%s", url.PathEscape(externalRefID))
	var resp struct {
		Payments struct {
			ID        string `json:"id"`
			Amount    int64  `json:"amount"`
			Currency  string `json:"currency"`
			Status    string `json:"status"`
			CreatedAt string `json:"created_at"`
		} `json:"payments"`
	}
	if err := g.doJSON(ctx, http.MethodGet, path, "", nil, &resp); err != nil {
		return contract.StatusResult{}, err
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderGoCardless,
		ResourceType:    contract.ResourcePayment,
		ExternalRefID:   resp.Payments.ID,
		CanonicalStatus: mapGoCardlessPaymentStatus(resp.Payments.Status),
		AmountMinor:     resp.Payments.Amount,
		Currency:        strings.ToUpper(resp.Payments.Currency),
		UpdatedAtMs:     parseRFC3339OrNowMs(resp.Payments.CreatedAt),
	}, nil
}

// QueryMandateStatus calls GET /mandates/{id}.
func (g *GoCardlessAdapter) QueryMandateStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error) {
	path := fmt.Sprintf("/mandates/%s", url.PathEscape(externalRefID))
	var resp struct {
		Mandates struct {
			ID        string `json:"id"`
			Reference string `json:"reference"`
			Status    string `json:"status"`
			CreatedAt string `json:"created_at"`
		} `json:"mandates"`
	}
	if err := g.doJSON(ctx, http.MethodGet, path, "", nil, &resp); err != nil {
		return contract.StatusResult{}, err
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderGoCardless,
		ResourceType:    contract.ResourceMandate,
		ExternalRefID:   resp.Mandates.ID,
		CanonicalStatus: mapGoCardlessMandateStatus(resp.Mandates.Status),
		MandateRUM:      resp.Mandates.Reference,
		UpdatedAtMs:     parseRFC3339OrNowMs(resp.Mandates.CreatedAt),
	}, nil
}

// QueryRefundStatus calls GET /refunds/{id}.
func (g *GoCardlessAdapter) QueryRefundStatus(ctx context.Context, externalRefID, _ string) (contract.StatusResult, error) {
	path := fmt.Sprintf("/refunds/%s", url.PathEscape(externalRefID))
	var resp struct {
		Refunds struct {
			ID        string `json:"id"`
			Amount    int64  `json:"amount"`
			Currency  string `json:"currency"`
			Status    string `json:"status"`
			CreatedAt string `json:"created_at"`
		} `json:"refunds"`
	}
	if err := g.doJSON(ctx, http.MethodGet, path, "", nil, &resp); err != nil {
		return contract.StatusResult{}, err
	}
	return contract.StatusResult{
		Version:         contract.ContractVersionV1,
		Provider:        contract.ProviderGoCardless,
		ResourceType:    contract.ResourceRefund,
		ExternalRefID:   firstNonEmptyString(resp.Refunds.ID, externalRefID),
		CanonicalStatus: mapGoCardlessRefundStatus(resp.Refunds.Status),
		AmountMinor:     resp.Refunds.Amount,
		Currency:        strings.ToUpper(resp.Refunds.Currency),
		UpdatedAtMs:     parseRFC3339OrNowMs(resp.Refunds.CreatedAt),
	}, nil
}

type goCardlessWebhookPayload struct {
	Events []struct {
		ID           string `json:"id"`
		CreatedAt    string `json:"created_at"`
		ResourceType string `json:"resource_type"`
		Action       string `json:"action"`
		Links        struct {
			BillingRequest        string `json:"billing_request"`
			Mandate               string `json:"mandate"`
			MandateRequestMandate string `json:"mandate_request_mandate"`
			Payment               string `json:"payment"`
			PaymentRequestPayment string `json:"payment_request_payment"`
			Refund                string `json:"refund"`
		} `json:"links"`
		Details struct {
			Cause       string `json:"cause"`
			ReasonCode  string `json:"reason_code"`
			Description string `json:"description"`
			Currency    string `json:"currency"`
			Amount      int64  `json:"amount"`
			IBAN        string `json:"iban"`
		} `json:"details"`
		ResourceMetadata map[string]string `json:"resource_metadata"`
	} `json:"events"`
}

// VerifyAndParseWebhook verifies GoCardless Webhook-Signature (dual active/previous HMAC-SHA256)
// and normalizes mandate and payment events into canonical v1 events.
func (g *GoCardlessAdapter) VerifyAndParseWebhook(_ context.Context, headers http.Header, body []byte) ([]contract.CanonicalWebhookEvent, error) {
	sig := headers.Get(headerGoCardlessWebhookSig)
	if !verifyDualHMACSHA256Hex(sig, body, g.secretActive, g.secretPrevious) {
		return nil, ErrInvalidSignature
	}

	var payload goCardlessWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: decode gocardless webhook: %v", ErrInvalidWebhookPayload, err)
	}

	out := make([]contract.CanonicalWebhookEvent, 0, len(payload.Events))
	for _, ev := range payload.Events {
		mandateLink := firstNonEmptyString(ev.Links.Mandate, ev.Links.MandateRequestMandate)
		paymentLink := firstNonEmptyString(ev.Links.Payment, ev.Links.PaymentRequestPayment)
		brLink := strings.TrimSpace(ev.Links.BillingRequest)
		refundLink := strings.TrimSpace(ev.Links.Refund)

		var ibanHash, bankCountry string
		rawIBAN := firstNonEmptyString(ev.Details.IBAN, ev.ResourceMetadata["iban"])
		if rawIBAN != "" {
			if h, c, err := g.ibanHasher.Hash(rawIBAN); err == nil {
				ibanHash = h
				bankCountry = c
			}
		}

		// GoCardless Billing Request fulfillment links BRQ -> MD and optionally PM in a single event.
		// Emit both mandate activation and initial payment pending correlation events so server/
		// binds Checkout -> Mandate -> Payment before subsequent payments.confirmed webhooks arrive.
		if strings.EqualFold(strings.TrimSpace(ev.ResourceType), "billing_requests") &&
			strings.EqualFold(strings.TrimSpace(ev.Action), "fulfilled") {
			occurredMs := parseRFC3339OrNowMs(ev.CreatedAt)
			emitted := false
			if mandateLink != "" {
				mEvt := contract.CanonicalWebhookEvent{
					Version:         contract.ContractVersionV1,
					EventID:         strings.TrimSpace(ev.ID),
					Provider:        contract.ProviderGoCardless,
					ExternalRefID:   mandateLink,
					CheckoutRefID:   brLink,
					MandateRefID:    mandateLink,
					EventType:       contract.EventMandateActive,
					BankCountryCode: bankCountry,
					IBANHash:        ibanHash,
					MandateRUM:      strings.TrimSpace(ev.ResourceMetadata["mandate_rum"]),
					OccurredAtMs:    occurredMs,
				}
				if err := mEvt.Validate(); err != nil {
					return nil, fmt.Errorf("%w: invalid normalized gocardless event %s: %v", ErrInvalidWebhookPayload, ev.ID, err)
				}
				out = append(out, mEvt)
				emitted = true
			}
			if paymentLink != "" {
				payEventID := strings.TrimSpace(ev.ID)
				if emitted {
					payEventID += ":payment"
				}
				pEvt := contract.CanonicalWebhookEvent{
					Version:         contract.ContractVersionV1,
					EventID:         payEventID,
					Provider:        contract.ProviderGoCardless,
					ExternalRefID:   paymentLink,
					CheckoutRefID:   brLink,
					MandateRefID:    mandateLink,
					EventType:       contract.EventPaymentPending,
					AmountMinor:     ev.Details.Amount,
					Currency:        strings.ToUpper(strings.TrimSpace(ev.Details.Currency)),
					BankCountryCode: bankCountry,
					IBANHash:        ibanHash,
					OccurredAtMs:    occurredMs,
				}
				if err := pEvt.Validate(); err != nil {
					return nil, fmt.Errorf("%w: invalid normalized gocardless event %s: %v", ErrInvalidWebhookPayload, ev.ID, err)
				}
				out = append(out, pEvt)
				emitted = true
			}
			if !emitted && brLink != "" {
				bEvt := contract.CanonicalWebhookEvent{
					Version:       contract.ContractVersionV1,
					EventID:       strings.TrimSpace(ev.ID),
					Provider:      contract.ProviderGoCardless,
					ExternalRefID: brLink,
					CheckoutRefID: brLink,
					EventType:     contract.EventMandateCreated,
					OccurredAtMs:  occurredMs,
				}
				if err := bEvt.Validate(); err != nil {
					return nil, fmt.Errorf("%w: invalid normalized gocardless event %s: %v", ErrInvalidWebhookPayload, ev.ID, err)
				}
				out = append(out, bEvt)
			}
			continue
		}

		eventType, extRef, ok := mapGoCardlessWebhookEvent(ev.ResourceType, ev.Action, firstNonEmptyString(ev.Details.ReasonCode, ev.Details.Cause), ev.Details.Cause, mandateLink, paymentLink, brLink, refundLink)
		if !ok {
			// Ignore unrelated informational GoCardless webhook resource types/actions safely.
			continue
		}

		canonical := contract.CanonicalWebhookEvent{
			Version:           contract.ContractVersionV1,
			EventID:           strings.TrimSpace(ev.ID),
			Provider:          contract.ProviderGoCardless,
			ExternalRefID:     strings.TrimSpace(extRef),
			CheckoutRefID:     brLink,
			MandateRefID:      mandateLink,
			ExternalRefundRef: refundLink,
			EventType:         eventType,
			AmountMinor:       ev.Details.Amount,
			Currency:          strings.ToUpper(strings.TrimSpace(ev.Details.Currency)),
			BankCountryCode:   bankCountry,
			IBANHash:          ibanHash,
			MandateRUM:        strings.TrimSpace(ev.ResourceMetadata["mandate_rum"]),
			FailureReason:     iban.Redact(firstNonEmptyString(ev.Details.ReasonCode, ev.Details.Cause)),
			OccurredAtMs:      parseRFC3339OrNowMs(ev.CreatedAt),
		}
		if err := canonical.Validate(); err != nil {
			return nil, fmt.Errorf("%w: invalid normalized gocardless event %s: %v", ErrInvalidWebhookPayload, ev.ID, err)
		}
		out = append(out, canonical)
	}
	return out, nil
}

// HealthCheck checks connectivity and token validity via GET /creditors?limit=1.
func (g *GoCardlessAdapter) HealthCheck(ctx context.Context) error {
	return g.doJSON(ctx, http.MethodGet, "/creditors?limit=1", "", nil, nil)
}

func (g *GoCardlessAdapter) doJSON(ctx context.Context, method, path, idempotencyKey string, reqBody any, dst any) error {
	var bodyReader *bytes.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal gocardless request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, g.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("build gocardless request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+g.apiToken)
	req.Header.Set(headerGoCardlessVersion, goCardlessAPIVersion)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" && method == http.MethodPost {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: gocardless request failed: %v", ErrProviderTransient, err)
	}
	defer resp.Body.Close()

	respBytes, err := readBoundedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("%w: read gocardless response: %v", ErrProviderTransient, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyHTTPStatusError(contract.ProviderGoCardless, resp.StatusCode, iban.Redact(extractErrorType(respBytes)))
	}
	if dst != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("%w: decode gocardless response: %v", ErrProviderTransient, err)
		}
	}
	return nil
}

func goCardlessSchemeForCurrencyStrict(currency string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case contract.CurrencyEUR:
		return "sepa_core", nil
	case contract.CurrencyGBP:
		return "bacs", nil
	default:
		return "", fmt.Errorf("%w: gocardless does not support currency %s", ErrProviderRejected, currency)
	}
}

func boundGoCardlessIdempotencyKey(key, suffix string) string {
	full := strings.TrimSpace(key) + suffix
	if len(full) <= 128 {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return "gc_" + hex.EncodeToString(sum[:])
}

// mergeGoCardlessMetadata enforces GoCardless's strict 3-key metadata limit,
// always prioritizing required internal correlation keys from `extra`.
func mergeGoCardlessMetadata(base, extra map[string]string) map[string]string {
	out := make(map[string]string, 3)
	for _, k := range []string{"checkout_id", "user_id", "plan_code"} {
		if v, ok := extra[k]; ok && len(out) < 3 {
			out[k] = v
		}
	}
	for k, v := range extra {
		if len(out) >= 3 {
			break
		}
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	for k, v := range base {
		if len(out) >= 3 {
			break
		}
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	return out
}

func mapGoCardlessPaymentStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending_customer_approval", "pending_submission", "submitted":
		return contract.StatusPaymentPending
	case "confirmed", "paid_out":
		return contract.StatusPaymentSettled
	case "charged_back":
		return contract.StatusPaymentChargeback
	case "cancelled", "customer_approval_denied":
		return contract.StatusPaymentFailedPermanent
	case "failed":
		return contract.StatusPaymentFailedRecover
	default:
		return contract.StatusPaymentPending
	}
}

func mapGoCardlessMandateStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active":
		return contract.StatusMandateActive
	case "cancelled":
		return contract.StatusMandateCancelled
	case "failed":
		return contract.StatusMandateFailed
	case "expired":
		return contract.StatusMandateExpired
	default:
		return contract.StatusMandatePending
	}
}

func mapGoCardlessRefundStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "paid", "settled":
		return contract.StatusRefundSucceeded
	case "cancelled", "failed", "bounced":
		return contract.StatusRefundFailed
	default:
		return contract.StatusRefundPending
	}
}

func mapGoCardlessWebhookEvent(resourceType, action, reasonCode, cause, mandateID, paymentID, billingRequestID, refundID string) (string, string, bool) {
	rt := strings.ToLower(strings.TrimSpace(resourceType))
	act := strings.ToLower(strings.TrimSpace(action))
	switch rt {
	case "billing_requests":
		// Handled explicitly in VerifyAndParseWebhook for dual mandate+payment emission.
		if act == "fulfilled" {
			if mandateID != "" {
				return contract.EventMandateActive, mandateID, true
			}
			if paymentID != "" {
				return contract.EventPaymentPending, paymentID, true
			}
			if billingRequestID != "" {
				return contract.EventMandateCreated, billingRequestID, true
			}
		}
		return "", "", false
	case "mandates":
		if mandateID == "" {
			return "", "", false
		}
		switch act {
		case "created", "submitted":
			return contract.EventMandateCreated, mandateID, true
		case "active", "reinstated":
			return contract.EventMandateActive, mandateID, true
		case "cancelled":
			return contract.EventMandateCancelled, mandateID, true
		case "failed":
			return contract.EventMandateFailed, mandateID, true
		case "expired":
			return contract.EventMandateExpired, mandateID, true
		}
	case "payments":
		if paymentID == "" {
			return "", "", false
		}
		switch act {
		case "created", "submitted":
			return contract.EventPaymentPending, paymentID, true
		case "confirmed", "paid_out":
			return contract.EventPaymentSettled, paymentID, true
		case "failed":
			if isPermanentFailureReason(reasonCode) || isPermanentFailureReason(cause) {
				return contract.EventPaymentFailedPermanent, paymentID, true
			}
			return contract.EventPaymentFailedRecover, paymentID, true
		case "cancelled":
			return contract.EventPaymentFailedPermanent, paymentID, true
		case "charged_back":
			return contract.EventPaymentChargeback, paymentID, true
		case "refunded":
			return contract.EventPaymentRefunded, paymentID, true
		}
	case "refunds":
		// GoCardless emits refund lifecycle webhooks under resource_type="refunds" with links.payment + links.refund.
		// NOTE: "funds_returned" means the refund BOUNCED back to the merchant — MUST NOT emit EventPaymentRefunded!
		targetPayment := firstNonEmptyString(paymentID, refundID)
		if targetPayment == "" {
			return "", "", false
		}
		switch act {
		case "paid", "settled", "refund_settled":
			return contract.EventPaymentRefunded, targetPayment, true
		}
	}
	return "", "", false
}

func isPermanentFailureReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "bank_account_closed", "mandate_cancelled", "mandate_expired",
		"invalid_bank_details", "authorisation_disputed", "account_closed",
		// ISO 20022 SEPA Core Direct Debit permanent R-transaction codes:
		"ac01", // Incorrect account number
		"ac04", // Closed account number
		"ac06", // Blocked account
		"ag01", // Transaction forbidden on account type
		"md01", // No mandate / invalid mandate
		"md02", // Mandate data missing or incorrect
		"md06", // Refund request by end customer
		"md07", // End customer deceased
		"ms02", // Not specified reason customer generated (refusal)
		"ms03", // Not specified reason agent generated
		"rc01", // Bank identifier incorrect
		"sl01": // Specific service offered by debtor bank (blocklist)
		return true
	default:
		return false
	}
}

func mergeMetadata(base, extra map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func parseRFC3339OrNowMs(raw string) int64 {
	if raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC().UnixMilli()
		}
	}
	return time.Now().UTC().UnixMilli()
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func extractErrorType(raw []byte) string {
	var parsed struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ""
	}
	return firstNonEmptyString(parsed.Error.Type, parsed.Title, parsed.Error.Message, parsed.Detail)
}
