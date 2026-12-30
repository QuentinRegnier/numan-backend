// Package server implements the HTTP transport layer for numan-payment,
// exposing /healthz, /readyz, public PSP webhook intake endpoints, and
// Direction-1 HMAC v1 protected internal command endpoints.
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/gateway"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/ingestclient"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/observability"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/registry"
)

// Options configures the PaymentServer.
type Options struct {
	Registry            *registry.GatewayRegistry
	CmdVerifier         *auth.Verifier
	IngestClient        ingestclient.Forwarder
	Logger              *observability.Logger
	Metrics             *observability.Metrics
	MaxCmdBodyBytes     int64
	MaxWebhookBodyBytes int64
	HealthTimeout       time.Duration
}

// PaymentServer handles all main-port HTTP traffic for numan-payment.
type PaymentServer struct {
	registry            *registry.GatewayRegistry
	cmdVerifier         *auth.Verifier
	ingestClient        ingestclient.Forwarder
	logger              *observability.Logger
	metrics             *observability.Metrics
	maxCmdBodyBytes     int64
	maxWebhookBodyBytes int64
	healthTimeout       time.Duration
	shuttingDown        atomic.Bool
}

// New constructs a validated PaymentServer.
func New(opts Options) (*PaymentServer, error) {
	if opts.Registry == nil {
		return nil, errors.New("gateway registry is required")
	}
	if opts.CmdVerifier == nil {
		return nil, errors.New("direction-1 HMAC verifier is required")
	}
	if opts.IngestClient == nil {
		return nil, errors.New("direction-2 ingest client is required")
	}
	if opts.Logger == nil {
		opts.Logger = observability.NewLogger(nil, "info")
	}
	if opts.Metrics == nil {
		opts.Metrics = observability.NewMetrics()
	}
	if opts.MaxCmdBodyBytes <= 0 {
		opts.MaxCmdBodyBytes = 262144
	}
	if opts.MaxWebhookBodyBytes <= 0 {
		opts.MaxWebhookBodyBytes = 1048576
	}
	if opts.HealthTimeout <= 0 {
		opts.HealthTimeout = 3 * time.Second
	}
	return &PaymentServer{
		registry:            opts.Registry,
		cmdVerifier:         opts.CmdVerifier,
		ingestClient:        opts.IngestClient,
		logger:              opts.Logger,
		metrics:             opts.Metrics,
		maxCmdBodyBytes:     opts.MaxCmdBodyBytes,
		maxWebhookBodyBytes: opts.MaxWebhookBodyBytes,
		healthTimeout:       opts.HealthTimeout,
	}, nil
}

// MarkShuttingDown flips /readyz to 503 immediately while allowing in-flight requests to drain.
func (s *PaymentServer) MarkShuttingDown() {
	s.shuttingDown.Store(true)
}

// Handler returns the configured HTTP router.
func (s *PaymentServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)

	// Public PSP webhook intake (primary + Ingress path alias).
	mux.HandleFunc("/webhooks/v1/", s.handleWebhook)
	mux.HandleFunc("/webhooks/payment/", s.handleWebhook)

	// Direction-1 HMAC-protected internal command endpoints (server -> payment).
	mux.HandleFunc("/internal/payment/v1/checkouts", s.withCmdAuth("/internal/payment/v1/checkouts", http.MethodPost, s.handleCreateCheckout))
	mux.HandleFunc("/internal/payment/v1/mandates/cancel", s.withCmdAuth("/internal/payment/v1/mandates/cancel", http.MethodPost, s.handleCancelMandate))
	mux.HandleFunc("/internal/payment/v1/charges", s.withCmdAuth("/internal/payment/v1/charges", http.MethodPost, s.handleChargeMandate))
	mux.HandleFunc("/internal/payment/v1/refunds", s.withCmdAuth("/internal/payment/v1/refunds", http.MethodPost, s.handleCreateRefund))
	mux.HandleFunc("/internal/payment/v1/status", s.withCmdAuth("/internal/payment/v1/status", http.MethodPost, s.handleStatusQuery))
	mux.HandleFunc("/internal/payment/v1/providers/health", s.withCmdAuth("/internal/payment/v1/providers/health", http.MethodGet, s.handleProvidersHealth))

	return s.withPanicRecovery(mux)
}

func (s *PaymentServer) withPanicRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				traceID := observability.ResolveOrGenerateTraceID(r)
				s.metrics.IncRequest(r.URL.Path, http.StatusInternalServerError)
				s.logger.Error("http_handler_panic_recovered",
					observability.KeyTraceID, traceID,
					observability.KeyRoute, r.URL.Path,
					observability.KeyMethod, r.Method,
					"panic", iban.Redact(fmt.Sprint(rec)),
				)
				setSecurityHeaders(w)
				w.Header().Set("X-Trace-ID", traceID)
				writeErrorJSON(w, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *PaymentServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErrorJSON(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func (s *PaymentServer) handleReadyz(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErrorJSON(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	if s.shuttingDown.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "shutting_down"})
		return
	}
	activeGW, err := s.registry.Active()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "no_active_provider"})
		return
	}
	// Local process readiness ONLY: never block Kubernetes readinessProbe on external PSP network I/O,
	// otherwise a brief upstream PSP hiccup removes all payment pods from Service/payment, drops webhooks
	// for other providers, and deadlocks RollingUpdate (maxUnavailable: 0).
	// Live upstream PSP connectivity checks are exposed via GET /internal/payment/v1/providers/health.
	writeJSON(w, http.StatusOK, map[string]string{
		"status":          "ready",
		"active_provider": activeGW.Name(),
	})
}

type authedHandler func(w http.ResponseWriter, r *http.Request, body []byte, traceID string)

func (s *PaymentServer) withCmdAuth(route, requiredMethod string, next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		traceID := observability.ResolveOrGenerateTraceID(r)
		s.metrics.IncInFlight()
		defer s.metrics.DecInFlight()

		r = r.WithContext(observability.WithTraceID(r.Context(), traceID))
		setSecurityHeaders(w)
		w.Header().Set("X-Trace-ID", traceID)

		if r.Method != requiredMethod {
			s.metrics.IncRequest(route, http.StatusMethodNotAllowed)
			writeErrorJSON(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
			return
		}

		body, tooLarge, err := readLimitedBody(w, r.Body, s.maxCmdBodyBytes)
		if tooLarge {
			s.metrics.IncRequest(route, http.StatusRequestEntityTooLarge)
			writeErrorJSON(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body exceeds maximum size")
			return
		}
		if err != nil {
			s.metrics.IncRequest(route, http.StatusBadRequest)
			writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "unable to read request body")
			return
		}

		kid, authErr := s.cmdVerifier.VerifyRequest(r, body)
		if authErr != nil {
			s.metrics.IncAuthFailure(authErr.Reason)
			s.metrics.IncRequest(route, authErr.HTTPStatus)
			s.logger.Warn("internal_cmd_auth_rejected",
				observability.KeyTraceID, traceID,
				observability.KeyRoute, route,
				observability.KeyMethod, r.Method,
				observability.KeyErrorCode, authErr.Reason,
				observability.KeyHTTPStatus, authErr.HTTPStatus,
				observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
			)
			clientMsg := authErr.Message
			if authErr.HTTPStatus == http.StatusUnauthorized {
				// Avoid exposing granular auth failure oracles externally; exact reason is logged above.
				clientMsg = "authentication failed"
			}
			writeErrorJSON(w, authErr.HTTPStatus, "AUTH_FAILED", clientMsg)
			return
		}

		s.logger.Debug("internal_cmd_authenticated",
			observability.KeyTraceID, traceID,
			observability.KeyRoute, route,
			observability.KeyKeyID, kid,
		)
		next(w, r, body, traceID)
	}
}

func (s *PaymentServer) handleCreateCheckout(w http.ResponseWriter, r *http.Request, body []byte, traceID string) {
	const route = "/internal/payment/v1/checkouts"
	start := time.Now()

	var cmd contract.CheckoutCommand
	if err := decodeStrictJSON(body, &cmd); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "malformed checkout command")
		return
	}
	if err := cmd.Validate(); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeValidationError(w, err)
		return
	}

	var (
		gw  gateway.PaymentGateway
		err error
	)
	if strings.TrimSpace(cmd.Provider) != "" {
		gw, err = s.registry.Get(cmd.Provider)
	} else {
		gw, err = s.registry.Active()
	}
	if err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "BILLING_INVALID_PROVIDER", "requested payment provider is not enabled")
		return
	}

	s.metrics.IncProviderCall(gw.Name(), "create_checkout")
	sess, err := gw.CreateCheckout(r.Context(), cmd)
	if err != nil {
		s.metrics.IncProviderError(gw.Name(), "create_checkout")
		status, code := mapGatewayError(err)
		s.metrics.IncRequest(route, status)
		s.logger.Error("provider_create_checkout_failed",
			observability.KeyTraceID, traceID,
			observability.KeyProvider, gw.Name(),
			observability.KeyOperation, "create_checkout",
			observability.KeyHTTPStatus, status,
			observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
			"error", err.Error(),
		)
		writeErrorJSON(w, status, code, "failed to create checkout session")
		return
	}

	s.metrics.IncRequest(route, http.StatusOK)
	s.logger.Info("provider_create_checkout_succeeded",
		observability.KeyTraceID, traceID,
		observability.KeyProvider, gw.Name(),
		observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
	)
	writeJSON(w, http.StatusOK, sess)
}

func (s *PaymentServer) handleCancelMandate(w http.ResponseWriter, r *http.Request, body []byte, traceID string) {
	const route = "/internal/payment/v1/mandates/cancel"
	start := time.Now()

	var cmd contract.CancelMandateCommand
	if err := decodeStrictJSON(body, &cmd); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "malformed cancel mandate command")
		return
	}
	if err := cmd.Validate(); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeValidationError(w, err)
		return
	}

	gw, err := s.registry.Get(cmd.Provider)
	if err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "BILLING_INVALID_PROVIDER", "requested payment provider is not enabled")
		return
	}

	s.metrics.IncProviderCall(gw.Name(), "cancel_mandate")
	res, err := gw.CancelMandate(r.Context(), cmd)
	if err != nil {
		s.metrics.IncProviderError(gw.Name(), "cancel_mandate")
		status, code := mapGatewayError(err)
		s.metrics.IncRequest(route, status)
		s.logger.Error("provider_cancel_mandate_failed",
			observability.KeyTraceID, traceID,
			observability.KeyProvider, gw.Name(),
			observability.KeyHTTPStatus, status,
			observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
			"error", err.Error(),
		)
		writeErrorJSON(w, status, code, "failed to cancel mandate")
		return
	}

	s.metrics.IncRequest(route, http.StatusOK)
	writeJSON(w, http.StatusOK, res)
}

func (s *PaymentServer) handleChargeMandate(w http.ResponseWriter, r *http.Request, body []byte, traceID string) {
	const route = "/internal/payment/v1/charges"
	start := time.Now()

	var cmd contract.RecurringChargeCommand
	if err := decodeStrictJSON(body, &cmd); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "malformed recurring charge command")
		return
	}
	if err := cmd.Validate(); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeValidationError(w, err)
		return
	}

	gw, err := s.registry.Get(cmd.Provider)
	if err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "BILLING_INVALID_PROVIDER", "requested payment provider is not enabled")
		return
	}

	s.metrics.IncProviderCall(gw.Name(), "charge_mandate")
	res, err := gw.ChargeMandate(r.Context(), cmd)
	if err != nil {
		s.metrics.IncProviderError(gw.Name(), "charge_mandate")
		status, code := mapGatewayError(err)
		s.metrics.IncRequest(route, status)
		s.logger.Error("provider_charge_mandate_failed",
			observability.KeyTraceID, traceID,
			observability.KeyProvider, gw.Name(),
			observability.KeyOperation, "charge_mandate",
			observability.KeyHTTPStatus, status,
			observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
			"error", err.Error(),
		)
		writeErrorJSON(w, status, code, "failed to initiate recurring charge")
		return
	}

	s.metrics.IncRequest(route, http.StatusOK)
	s.logger.Info("provider_charge_mandate_succeeded",
		observability.KeyTraceID, traceID,
		observability.KeyProvider, gw.Name(),
		observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
	)
	writeJSON(w, http.StatusOK, res)
}

func (s *PaymentServer) handleCreateRefund(w http.ResponseWriter, r *http.Request, body []byte, traceID string) {
	const route = "/internal/payment/v1/refunds"
	start := time.Now()

	var cmd contract.RefundCommand
	if err := decodeStrictJSON(body, &cmd); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "malformed refund command")
		return
	}
	if err := cmd.Validate(); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeValidationError(w, err)
		return
	}

	gw, err := s.registry.Get(cmd.Provider)
	if err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "BILLING_INVALID_PROVIDER", "requested payment provider is not enabled")
		return
	}

	s.metrics.IncProviderCall(gw.Name(), "create_refund")
	res, err := gw.CreateRefund(r.Context(), cmd)
	if err != nil {
		s.metrics.IncProviderError(gw.Name(), "create_refund")
		status, code := mapGatewayError(err)
		s.metrics.IncRequest(route, status)
		s.logger.Error("provider_create_refund_failed",
			observability.KeyTraceID, traceID,
			observability.KeyProvider, gw.Name(),
			observability.KeyHTTPStatus, status,
			observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
			"error", err.Error(),
		)
		writeErrorJSON(w, status, code, "failed to create refund")
		return
	}

	s.metrics.IncRequest(route, http.StatusOK)
	writeJSON(w, http.StatusOK, res)
}

func (s *PaymentServer) handleStatusQuery(w http.ResponseWriter, r *http.Request, body []byte, traceID string) {
	const route = "/internal/payment/v1/status"
	start := time.Now()

	var query contract.StatusQuery
	if err := decodeStrictJSON(body, &query); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "malformed status query")
		return
	}
	if err := query.Validate(); err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeValidationError(w, err)
		return
	}

	gw, err := s.registry.Get(query.Provider)
	if err != nil {
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "BILLING_INVALID_PROVIDER", "requested payment provider is not enabled")
		return
	}

	var (
		res contract.StatusResult
		op  string
	)
	switch query.ResourceType {
	case contract.ResourceMandate:
		op = "query_mandate_status"
		s.metrics.IncProviderCall(gw.Name(), op)
		res, err = gw.QueryMandateStatus(r.Context(), query.ExternalRefID)
	case contract.ResourceRefund:
		op = "query_refund_status"
		s.metrics.IncProviderCall(gw.Name(), op)
		res, err = gw.QueryRefundStatus(r.Context(), query.ExternalRefID, query.ParentRefID)
	default:
		op = "query_payment_status"
		s.metrics.IncProviderCall(gw.Name(), op)
		res, err = gw.QueryPaymentStatus(r.Context(), query.ExternalRefID)
	}
	if err != nil {
		s.metrics.IncProviderError(gw.Name(), op)
		status, code := mapGatewayError(err)
		s.metrics.IncRequest(route, status)
		s.logger.Warn("provider_status_query_failed",
			observability.KeyTraceID, traceID,
			observability.KeyProvider, gw.Name(),
			observability.KeyOperation, op,
			observability.KeyHTTPStatus, status,
			observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
			"error", err.Error(),
		)
		writeErrorJSON(w, status, code, "failed to query resource status")
		return
	}

	s.metrics.IncRequest(route, http.StatusOK)
	writeJSON(w, http.StatusOK, res)
}

func (s *PaymentServer) handleProvidersHealth(w http.ResponseWriter, r *http.Request, _ []byte, _ string) {
	const route = "/internal/payment/v1/providers/health"
	active, statuses := s.registry.HealthCheckAll(r.Context(), s.healthTimeout)
	s.metrics.IncRequest(route, http.StatusOK)
	writeJSON(w, http.StatusOK, contract.ProvidersHealthResponse{
		Version:        contract.ContractVersionV1,
		ActiveProvider: active,
		Providers:      statuses,
	})
}

// handleWebhook serves POST /webhooks/v1/{provider} and POST /webhooks/payment/{provider}.
// Critical durability guarantee: returns HTTP 200 OK ONLY after server/'s ingest endpoint
// has confirmed durable PostgreSQL commit for EVERY canonical event extracted from the webhook.
func (s *PaymentServer) handleWebhook(w http.ResponseWriter, r *http.Request) {
	const route = "/webhooks/{provider}"
	start := time.Now()
	traceID := observability.ResolveOrGenerateTraceID(r)
	s.metrics.IncInFlight()
	defer s.metrics.DecInFlight()

	r = r.WithContext(observability.WithTraceID(r.Context(), traceID))
	setSecurityHeaders(w)
	w.Header().Set("X-Trace-ID", traceID)

	if r.Method != http.MethodPost {
		s.metrics.IncRequest(route, http.StatusMethodNotAllowed)
		writeErrorJSON(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}

	provider := extractWebhookProvider(r.URL.Path)
	if provider == "" {
		s.metrics.IncRequest(route, http.StatusNotFound)
		writeErrorJSON(w, http.StatusNotFound, "BILLING_INVALID_PROVIDER", "unknown payment provider")
		return
	}
	gw, err := s.registry.Get(provider)
	if err != nil {
		s.metrics.IncRequest(route, http.StatusNotFound)
		writeErrorJSON(w, http.StatusNotFound, "BILLING_INVALID_PROVIDER", "payment provider not enabled")
		return
	}

	body, tooLarge, err := readLimitedBody(w, r.Body, s.maxWebhookBodyBytes)
	if tooLarge {
		s.metrics.IncWebhook(provider, "payload_too_large")
		s.metrics.IncRequest(route, http.StatusRequestEntityTooLarge)
		writeErrorJSON(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "webhook payload exceeds maximum size")
		return
	}
	if err != nil {
		s.metrics.IncWebhook(provider, "read_error")
		s.metrics.IncRequest(route, http.StatusBadRequest)
		writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "unable to read webhook payload")
		return
	}

	events, err := gw.VerifyAndParseWebhook(r.Context(), r.Header, body)
	if err != nil {
		switch {
		case errors.Is(err, gateway.ErrInvalidSignature):
			s.metrics.IncAuthFailure("webhook_signature_" + provider)
			s.metrics.IncWebhook(provider, "invalid_signature")
			s.metrics.IncRequest(route, http.StatusUnauthorized)
			s.logger.Warn("psp_webhook_signature_rejected",
				observability.KeyTraceID, traceID,
				observability.KeyProvider, provider,
				observability.KeyHTTPStatus, http.StatusUnauthorized,
			)
			writeErrorJSON(w, http.StatusUnauthorized, "BILLING_WEBHOOK_AUTH_FAILED", "invalid webhook signature")
		case errors.Is(err, gateway.ErrInvalidWebhookPayload), errors.Is(err, gateway.ErrNotFound):
			s.metrics.IncWebhook(provider, "invalid_payload")
			s.metrics.IncRequest(route, http.StatusBadRequest)
			writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", "invalid webhook payload")
		case errors.Is(err, gateway.ErrProviderTransient):
			s.metrics.IncWebhook(provider, "provider_transient")
			s.metrics.IncRequest(route, http.StatusServiceUnavailable)
			writeErrorJSON(w, http.StatusServiceUnavailable, "BILLING_PAYMENT_GATEWAY_ERROR", "temporary provider fetch error")
		default:
			s.metrics.IncWebhook(provider, "parse_error")
			s.metrics.IncRequest(route, http.StatusBadGateway)
			writeErrorJSON(w, http.StatusBadGateway, "BILLING_PAYMENT_GATEWAY_ERROR", "webhook normalization failed")
		}
		return
	}

	acks := make([]contract.WebhookIngestAck, 0, len(events))
	for _, evt := range events {
		ack, fwdErr := s.ingestClient.ForwardEvent(r.Context(), evt)
		if fwdErr != nil {
			if errors.Is(fwdErr, ingestclient.ErrTransientIngest) {
				s.metrics.IncWebhook(provider, "ingest_transient")
				s.metrics.IncRequest(route, http.StatusServiceUnavailable)
				s.logger.Warn("webhook_ingest_transient_failure",
					observability.KeyTraceID, traceID,
					observability.KeyProvider, provider,
					observability.KeyEventID, evt.EventID,
					observability.KeyEventType, evt.EventType,
					observability.KeyHTTPStatus, http.StatusServiceUnavailable,
					"error", fwdErr.Error(),
				)
				writeErrorJSON(w, http.StatusServiceUnavailable, "INGEST_UNAVAILABLE", "downstream ingest temporarily unavailable")
				return
			}
			// Permanent ingest rejection (contract/schema 4xx): return 422 instead of 502 so PSPs
			// do not enter infinite retry storms on permanently invalid payloads.
			s.metrics.IncWebhook(provider, "ingest_rejected")
			s.metrics.IncRequest(route, http.StatusUnprocessableEntity)
			s.logger.Error("webhook_ingest_permanent_failure",
				observability.KeyTraceID, traceID,
				observability.KeyProvider, provider,
				observability.KeyEventID, evt.EventID,
				observability.KeyEventType, evt.EventType,
				observability.KeyHTTPStatus, http.StatusUnprocessableEntity,
				"error", fwdErr.Error(),
			)
			writeErrorJSON(w, http.StatusUnprocessableEntity, "INGEST_REJECTED", "downstream ingest rejected event")
			return
		}
		acks = append(acks, ack)
	}

	s.metrics.IncWebhook(provider, "committed")
	s.metrics.IncRequest(route, http.StatusOK)
	s.logger.Info("psp_webhook_committed",
		observability.KeyTraceID, traceID,
		observability.KeyProvider, provider,
		"events_committed", len(acks),
		observability.KeyLatencyMs, observability.LatencyMs(time.Since(start)),
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           "ok",
		"provider":         provider,
		"events_committed": len(acks),
	})
}

func extractWebhookProvider(urlPath string) string {
	var tail string
	switch {
	case strings.HasPrefix(urlPath, "/webhooks/v1/"):
		tail = strings.TrimPrefix(urlPath, "/webhooks/v1/")
	case strings.HasPrefix(urlPath, "/webhooks/payment/"):
		tail = strings.TrimPrefix(urlPath, "/webhooks/payment/")
	default:
		return ""
	}
	tail = strings.Trim(tail, "/")
	if tail == "" || strings.Contains(tail, "/") {
		return ""
	}
	return strings.ToLower(tail)
}

func readLimitedBody(w http.ResponseWriter, r io.ReadCloser, maxBytes int64) ([]byte, bool, error) {
	if r == nil {
		return nil, false, nil
	}
	defer func() { _ = r.Close() }()
	limited := http.MaxBytesReader(w, r, maxBytes)
	data, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return data, false, nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func mapGatewayError(err error) (int, string) {
	switch {
	case errors.Is(err, gateway.ErrNotFound):
		return http.StatusNotFound, "RESOURCE_NOT_FOUND"
	case errors.Is(err, gateway.ErrProviderRejected):
		return http.StatusBadRequest, "BILLING_PAYMENT_GATEWAY_ERROR"
	case errors.Is(err, gateway.ErrProviderTransient):
		return http.StatusServiceUnavailable, "BILLING_PAYMENT_GATEWAY_ERROR"
	default:
		return http.StatusBadGateway, "BILLING_PAYMENT_GATEWAY_ERROR"
	}
}

func writeValidationError(w http.ResponseWriter, err error) {
	var vErr *contract.ValidationError
	if errors.As(err, &vErr) {
		writeErrorJSON(w, http.StatusBadRequest, vErr.Code, vErr.Message)
		return
	}
	writeErrorJSON(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErrorJSON(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{
		"code":    code,
		"message": msg,
	})
}
