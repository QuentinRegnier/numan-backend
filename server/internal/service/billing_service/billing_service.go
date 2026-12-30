package billing_service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/email_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const (
	defaultStaleReconciliationAge    = 2 * time.Hour
	defaultRefundReconciliationAge   = 5 * time.Minute
	defaultReconciliationBatchLimit  = 100
	defaultLoiChatelWindowStartDays  = 30
	defaultLoiChatelWindowEndDays    = 90
	defaultSEPAPrenotificationDays   = 14
	defaultFallbackPeriodDays        = 30
	billingSystemActorUserID         = int64(0)
	billingNotifTypeGracePeriod      = "billing_payment_grace_period"
	billingNotifTypeSuspended        = "billing_subscription_suspended"
	billingNotifTypeChargeback       = "billing_subscription_revoked_chargeback"
	billingNotifTypeRetryScheduled   = "billing_payment_retry_scheduled"
	billingNotifTypeMandateFailed    = "billing_mandate_failed"
	billingNotifTypeSubExpired       = "billing_subscription_expired"
	billingEmailTemplateDurableMed   = "billing_durable_medium_confirmation"
	billingEmailTemplateCancelled    = "billing_subscription_cancelled"
	billingEmailTemplateGracePeriod  = "billing_payment_grace_period"
	billingEmailTemplateSuspended    = "billing_subscription_suspended"
	billingEmailTemplateChargeback   = "billing_chargeback_revoked"
	billingEmailTemplateLoiChatel    = "billing_annual_renewal_reminder"
	billingEmailTemplateSEPAPrenotif = "billing_sepa_prenotification"
	billingEmailTemplateActivated    = "billing_subscription_activated"
	billingEmailTemplateRenewed      = "billing_subscription_renewed"
	billingEmailTemplateExpiryRem    = "billing_expiry_reminder"
	billingEmailTemplateExpired      = "billing_subscription_expired"
)

// Dependencies defines all injectable collaborators for the billing lifecycle orchestrator.
// Any omitted field defaults to its production PostgreSQL / Redis / MinIO / HTTP implementation.
type Dependencies struct {
	PaymentClient PaymentGatewayClient
	VaultStore    BillingVaultStore
	VATRates      VATRateProvider
	FXProvider    ExchangeRateProvider
	LegalEntity   LegalEntityConfig
	NowFn         func() time.Time
	GenerateIDFn  func() int64
	WithTx        func(ctx context.Context, fn func(tx *sql.Tx) error) error

	// Checkout, consent, and VAT country proof persistence.
	GetCheckoutByIdempotency     func(ctx context.Context, userID int64, idempotencyKey string) (*billing_models.CheckoutRecord, error)
	InsertCheckoutTx             func(ctx context.Context, tx *sql.Tx, rec billing_models.CheckoutRecord) (billing_models.CheckoutRecord, error)
	UpdateCheckoutExternalTx     func(ctx context.Context, tx *sql.Tx, checkoutID int64, provider, status, externalSessionID, externalRefID, redirectURL string, expiresAtMs int64, consentID *int64) error
	GetCheckoutByExternalRefTx   func(ctx context.Context, tx *sql.Tx, provider, externalRefID string) (*billing_models.CheckoutRecord, error)
	InsertConsentTx              func(ctx context.Context, tx *sql.Tx, rec billing_models.ConsumerConsentRecord) (billing_models.ConsumerConsentRecord, error)
	MarkConsentDurableMediumSent func(ctx context.Context, consentID int64, sentAtMs int64) error
	InsertVATProofTx             func(ctx context.Context, tx *sql.Tx, rec billing_models.VATCountryProofRecord) (billing_models.VATCountryProofRecord, error)

	// Webhook idempotency.
	ClaimWebhookEventTx    func(ctx context.Context, tx *sql.Tx, provider, eventID, externalRefID, eventType, payloadSHA256 string, occurredAtMs int64) (bool, error)
	MarkWebhookProcessedTx func(ctx context.Context, tx *sql.Tx, provider, eventID, status string, processedAtMs int64) error

	// Mandates, subscriptions, and payments.
	UpsertMandateTx                func(ctx context.Context, tx *sql.Tx, rec billing_models.MandateRecord) (billing_models.MandateRecord, error)
	GetMandateByExternalRefTx      func(ctx context.Context, tx *sql.Tx, provider, externalMandateRef string) (*billing_models.MandateRecord, error)
	GetMandateByID                 func(ctx context.Context, mandateID int64) (*billing_models.MandateRecord, error)
	ListUserActiveMandates         func(ctx context.Context, userID int64) ([]billing_models.MandateRecord, error)
	CreateOrUpdateSubscriptionTx   func(ctx context.Context, tx *sql.Tx, rec billing_models.SubscriptionRecord) (billing_models.SubscriptionRecord, error)
	GetSubscriptionByID            func(ctx context.Context, subscriptionID int64) (*billing_models.SubscriptionRecord, error)
	GetUserSubscription            func(ctx context.Context, userID int64) (*billing_models.SubscriptionRecord, error)
	GetSubscriptionByExternalRefTx func(ctx context.Context, tx *sql.Tx, provider, externalRefID string) (*billing_models.SubscriptionRecord, error)
	UpsertPaymentTx                func(ctx context.Context, tx *sql.Tx, rec billing_models.PaymentRecord) (billing_models.PaymentRecord, error)
	ReserveRecurringPaymentTx      func(ctx context.Context, tx *sql.Tx, rec billing_models.PaymentRecord) (billing_models.PaymentRecord, bool, error)
	FinalizeRecurringPaymentTx     func(ctx context.Context, tx *sql.Tx, paymentID int64, externalPaymentRef, status, failureReason string, failureRecoverable bool) (billing_models.PaymentRecord, error)
	GetPaymentByExternalRefTx      func(ctx context.Context, tx *sql.Tx, provider, externalPaymentRef string) (*billing_models.PaymentRecord, error)
	GetPaymentByID                 func(ctx context.Context, paymentID int64) (*billing_models.PaymentRecord, error)
	GetPaymentByIDForUpdateTx      func(ctx context.Context, tx *sql.Tx, paymentID int64) (*billing_models.PaymentRecord, error)
	ListUserPayments               func(ctx context.Context, userID int64, limit, offset int) ([]billing_models.UserPaymentHistoryItem, error)
	GetRefundByIdempotencyTx       func(ctx context.Context, tx *sql.Tx, idempotencyKey string) (*billing_models.RefundRecord, error)
	GetRefundByExternalRefTx       func(ctx context.Context, tx *sql.Tx, provider, externalRefundRef string) (*billing_models.RefundRecord, error)
	SumActiveRefundedAmountTx      func(ctx context.Context, tx *sql.Tx, paymentID int64) (int64, error)
	SumSucceededRefundedAmountTx   func(ctx context.Context, tx *sql.Tx, paymentID int64) (int64, error)
	InsertRefundTx                 func(ctx context.Context, tx *sql.Tx, rec billing_models.RefundRecord) (billing_models.RefundRecord, error)
	UpdateRefundStatus             func(ctx context.Context, refundID int64, status, externalRefundRef string) (billing_models.RefundRecord, error)
	UpdateRefundStatusTx           func(ctx context.Context, tx *sql.Tx, refundID int64, status, externalRefundRef string) (billing_models.RefundRecord, error)
	ListPendingOrAmbiguousRefunds  func(ctx context.Context, olderThanMs int64, limit int) ([]billing_models.RefundRecord, error)

	// Invoicing, credit notes, and accounting exports.
	AllocateDocumentNumberTx           func(ctx context.Context, tx *sql.Tx, docKind string, fiscalYear int) (string, int64, error)
	InsertInvoiceTx                    func(ctx context.Context, tx *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error)
	GetInvoiceByPaymentIDTx            func(ctx context.Context, tx *sql.Tx, paymentID int64) (*billing_models.InvoiceRecord, error)
	GetInvoiceByID                     func(ctx context.Context, invoiceID int64) (*billing_models.InvoiceRecord, error)
	ListUserInvoices                   func(ctx context.Context, userID int64, limit, offset int) ([]billing_models.InvoiceRecord, error)
	UpdateInvoiceArchive               func(ctx context.Context, invoiceID int64, storageKey, sha256Hex, archiveStatus string) error
	ListPendingArchiveInvoices         func(ctx context.Context, limit int) ([]billing_models.InvoiceRecord, error)
	InsertCreditNoteTx                 func(ctx context.Context, tx *sql.Tx, rec billing_models.CreditNoteRecord) (billing_models.CreditNoteRecord, error)
	GetCreditNoteByID                  func(ctx context.Context, creditNoteID int64) (*billing_models.CreditNoteRecord, error)
	GetCreditNoteByOriginalInvoiceIDTx func(ctx context.Context, tx *sql.Tx, originalInvoiceID int64) (*billing_models.CreditNoteRecord, error)
	SumCreditedAmountByInvoiceTx       func(ctx context.Context, tx *sql.Tx, originalInvoiceID int64) (int64, error)
	UpdateCreditNoteArchive            func(ctx context.Context, creditNoteID int64, storageKey, sha256Hex, archiveStatus string) error
	ListPendingArchiveCreditNotes      func(ctx context.Context, limit int) ([]billing_models.CreditNoteRecord, error)
	ListAccountingExport               func(ctx context.Context, startMs, endMs int64, ossOnly bool) ([]billing_models.AccountingExportRow, error)

	// Blacklist, fiscal rates, and rolling turnover.
	IsIBANBlacklisted          func(ctx context.Context, ibanHash string) (bool, error)
	HasUserChargebackHistory   func(ctx context.Context, userID int64) (bool, error)
	BlacklistIBANTx            func(ctx context.Context, tx *sql.Tx, ibanHash, reason string, sourcePaymentID, sourceUserID *int64, retentionUntilMs int64) error
	GetActiveVATRate           func(ctx context.Context, countryCode, rateType string, atMs int64) (*billing_models.VATRateRecord, error)
	UpsertVATRate              func(ctx context.Context, rate billing_models.VATRateRecord) (billing_models.VATRateRecord, error)
	GetLatestFXRate            func(ctx context.Context, baseCurrency, quoteCurrency, effectiveDate string) (*billing_models.FXRateRecord, error)
	GetLatestFXRateByProvider  func(ctx context.Context, baseCurrency, quoteCurrency, effectiveDate, provider string) (*billing_models.FXRateRecord, error)
	UpsertFXRate               func(ctx context.Context, rate billing_models.FXRateRecord) (billing_models.FXRateRecord, error)
	FXCacheGet                 func(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string) (*billing_models.FXRateRecord, bool)
	FXCacheSet                 func(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string, rec billing_models.FXRateRecord, ttl time.Duration)
	GetRollingEUCrossBorderNet func(ctx context.Context, year int) (currentYearEURMinor int64, prevYearEURMinor int64, err error)
	GetRollingCHTurnover       func(ctx context.Context, year int) (int64, error)

	// Active reconciliation listing queries.
	ListStalePendingPayments       func(ctx context.Context, olderThanMs int64, limit int) ([]billing_models.PaymentRecord, error)
	ListStalePendingMandates       func(ctx context.Context, olderThanMs int64, limit int) ([]billing_models.MandateRecord, error)
	ListExpiredGraceSubscriptions  func(ctx context.Context, nowMs int64, limit int) ([]billing_models.SubscriptionRecord, error)
	ListRetryDueSubscriptions      func(ctx context.Context, nowMs int64, maxRetries int, limit int) ([]billing_models.SubscriptionRecord, error)
	ListExpiredSubscriptions       func(ctx context.Context, nowMs int64, limit int) ([]billing_models.SubscriptionRecord, error)
	ListAnnualRenewalReminderDue   func(ctx context.Context, windowStartMs, windowEndMs int64, limit int) ([]billing_models.SubscriptionRecord, error)
	ListSEPAPrenotificationDue     func(ctx context.Context, windowStartMs, windowEndMs int64, limit int) ([]billing_models.SubscriptionRecord, error)
	ListSubscriptionsDueForRenewal func(ctx context.Context, nowMs int64, limit int) ([]billing_models.SubscriptionRecord, error)
	ListExpiryReminderDue          func(ctx context.Context, nowMs, windowEndMs int64, limit int) ([]billing_models.SubscriptionRecord, error)
	MarkExpiryReminderSent         func(ctx context.Context, subscriptionID, sentAtMs int64) error

	// Generic commerce catalog & orders (billing.products / billing.orders / billing.order_items).
	UpsertProductTx               func(ctx context.Context, tx *sql.Tx, rec billing_models.ProductRecord) (billing_models.ProductRecord, error)
	ListProducts                  func(ctx context.Context, kind string, activeOnly bool, limit, offset int) ([]billing_models.ProductRecord, error)
	CreateOrderTx                 func(ctx context.Context, tx *sql.Tx, order billing_models.OrderRecord, items []billing_models.OrderItemRecord) (billing_models.OrderRecord, error)
	UpdateOrderStatusByCheckoutTx func(ctx context.Context, tx *sql.Tx, checkoutID int64, paymentID *int64, status string, fulfilledAtMs int64) error
	UpdateOrderStatusByPaymentTx  func(ctx context.Context, tx *sql.Tx, paymentID int64, status string) error
	ListOrders                    func(ctx context.Context, userID int64, limit, offset int) ([]billing_models.OrderRecord, error)

	// Anti-fraud hard-ban hook triggered post-commit on SEPA/card chargeback when BILLING_CHARGEBACK_AUTO_BAN_ENABLED=true.
	HardBanUserOnChargeback func(ctx context.Context, userID int64, reason string, paymentID int64) error

	// NL-6 : Double gate obligatoire EvaluateSignupRisk avant création du checkout ET avant activation webhook.
	GetSignupRiskStatus            func(ctx context.Context, userID int64) (int, error)
	GetSignupRiskStatusForUpdateTx func(ctx context.Context, tx *sql.Tx, userID int64) (int, error)

	// Multi-currency commercial price catalog (PostgreSQL authoritative + transactional outbox + Redis cache & Pub/Sub invalidation).
	AuthorizePriceCatalogAdmin    func(ctx context.Context, actorUserID int64) error
	InsertPriceTx                 func(ctx context.Context, tx *sql.Tx, rec billing_models.PriceRecord) (billing_models.PriceRecord, error)
	GetPriceByID                  func(ctx context.Context, priceID string) (*billing_models.PriceRecord, error)
	GetPriceByIDForUpdateTx       func(ctx context.Context, tx *sql.Tx, priceID string) (*billing_models.PriceRecord, error)
	UpdatePriceTx                 func(ctx context.Context, tx *sql.Tx, rec billing_models.PriceRecord, expectedVersion int64) (billing_models.PriceRecord, error)
	DeactivatePriceTx             func(ctx context.Context, tx *sql.Tx, priceID string, expectedVersion int64, actorUserID int64, reason string, deactivatedAtMs int64) (billing_models.PriceRecord, error)
	ListPrices                    func(ctx context.Context, activeOnly *bool, priceType string, limit, offset int) ([]billing_models.PriceRecord, error)
	InsertPriceAuditTx            func(ctx context.Context, tx *sql.Tx, ev billing_models.PriceAuditEvent) error
	InsertPriceCacheOutboxTx      func(ctx context.Context, tx *sql.Tx, ev billing_models.PriceCacheOutboxEvent) (billing_models.PriceCacheOutboxEvent, error)
	ListPendingPriceCacheOutbox   func(ctx context.Context, limit int) ([]billing_models.PriceCacheOutboxEvent, error)
	MarkPriceCacheOutboxProcessed func(ctx context.Context, outboxID int64, processedAtMs int64) error
	RecordPriceCacheOutboxFailure func(ctx context.Context, outboxID int64, errMsg string) error
	PriceCacheGet                 func(ctx context.Context, priceID string) (*billing_models.PriceRecord, int64, bool)
	PriceCacheSetCAS              func(ctx context.Context, observedVer int64, rec billing_models.PriceRecord)
	PriceCacheInvalidate          func(ctx context.Context, priceID string, priceVersion int64, action string) error
	ResolvedPriceCacheKey         func(priceID string, priceVersion int64, currency, pricingMode, fxDate string, fxRateMicros, marginBps int64, roundingPolicy string) string
	ResolvedPriceCacheGet         func(ctx context.Context, cacheKey string) (*billing_models.ResolvedPrice, bool)
	ResolvedPriceCacheSet         func(ctx context.Context, cacheKey string, rp billing_models.ResolvedPrice, ttl time.Duration)

	// Cache, realtime WebSocket, email, and push notification collaborators.
	GetEntitlementCache      func(ctx context.Context, userID int64) (billing_models.EntitlementView, error)
	PublishEntitlementUpdate func(ctx context.Context, view billing_models.EntitlementView) (int64, error)
	InvalidateEntitlement    func(ctx context.Context, userID int64) (int64, error)
	PublishRealtimeEvent     func(ctx context.Context, eventType string, payload any, targetUserIDs []int64) error
	SendEmail                func(ctx context.Context, targetEmail, templateName, subject string, data map[string]any) error
	SendNotification         func(ctx context.Context, targetUserID, actorUserID int64, eventType string, targetResourceID int64) error
	LookupUserEmail          func(ctx context.Context, userID int64) (string, error)
}

type funcVATRateProvider struct {
	fn func(ctx context.Context, countryCode, rateType string, atMs int64) (*billing_models.VATRateRecord, error)
}

func (p funcVATRateProvider) GetEffectiveVATRate(ctx context.Context, countryCode, rateType string, atMs int64) (billing_models.VATRateRecord, error) {
	rec, err := p.fn(ctx, countryCode, rateType, atMs)
	if err != nil {
		return billing_models.VATRateRecord{}, err
	}
	if rec == nil {
		return billing_models.VATRateRecord{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Active VAT rate not found.", nil)
	}
	return *rec, nil
}

// Service is the authoritative billing lifecycle orchestrator for quotes, checkouts,
// idempotent webhook ingestion, invoicing, refunds, cancellations, accounting exports,
// and active reconciliation jobs.
type Service struct {
	deps     Dependencies
	invoices *InvoiceService
	exports  *ExportService
}

var (
	defaultServiceMu    sync.RWMutex
	defaultService      *Service
	defaultFXUpstreamMu sync.RWMutex
	defaultFXUpstream   RawFXFetcher
)

// SetDefaultFXUpstream injects an isolated external FX adapter (e.g. Frankfurter v2)
// into the default billing service without coupling billing_service to infrastructure/fx.
func SetDefaultFXUpstream(fetcher RawFXFetcher) {
	defaultFXUpstreamMu.Lock()
	defaultFXUpstream = fetcher
	defaultFXUpstreamMu.Unlock()
}

func getDefaultFXUpstream() RawFXFetcher {
	defaultFXUpstreamMu.RLock()
	f := defaultFXUpstream
	defaultFXUpstreamMu.RUnlock()
	return f
}

// DefaultService returns the process-wide billing Service singleton, lazily initialized with production defaults.
func DefaultService() *Service {
	defaultServiceMu.RLock()
	svc := defaultService
	defaultServiceMu.RUnlock()
	if svc != nil {
		return svc
	}

	defaultServiceMu.Lock()
	defer defaultServiceMu.Unlock()
	if defaultService == nil {
		var deps Dependencies
		if client, err := NewHTTPPaymentClientFromEnv(); err == nil {
			deps.PaymentClient = client
		}
		defaultService = NewService(deps)
	}
	return defaultService
}

// SetDefaultService replaces the process-wide billing Service singleton (used by bootstrap wiring and tests).
func SetDefaultService(s *Service) {
	defaultServiceMu.Lock()
	defaultService = s
	defaultServiceMu.Unlock()
}

// NewService constructs a Service, filling any nil dependency with its production default.
func NewService(deps Dependencies) *Service {
	if deps.VaultStore == nil {
		deps.VaultStore = NewMinioBillingVaultStore()
	}
	if strings.TrimSpace(deps.LegalEntity.Name) == "" {
		deps.LegalEntity = DefaultLegalEntityConfig()
	}
	if deps.NowFn == nil {
		deps.NowFn = time.Now
	}
	if deps.GenerateIDFn == nil {
		deps.GenerateIDFn = pkg.GenerateID
	}
	if deps.WithTx == nil {
		deps.WithTx = postgres.WithBillingTx
	}

	// Checkout / consent / VAT proof defaults.
	if deps.GetCheckoutByIdempotency == nil {
		deps.GetCheckoutByIdempotency = postgres.FuncGetCheckoutByIdempotencyPG
	}
	if deps.InsertCheckoutTx == nil {
		deps.InsertCheckoutTx = postgres.FuncInsertCheckoutTx
	}
	if deps.UpdateCheckoutExternalTx == nil {
		deps.UpdateCheckoutExternalTx = postgres.FuncUpdateCheckoutExternalTx
	}
	if deps.GetCheckoutByExternalRefTx == nil {
		deps.GetCheckoutByExternalRefTx = postgres.FuncGetCheckoutByExternalRefTx
	}
	if deps.InsertConsentTx == nil {
		deps.InsertConsentTx = postgres.FuncInsertConsentTx
	}
	if deps.MarkConsentDurableMediumSent == nil {
		deps.MarkConsentDurableMediumSent = postgres.FuncMarkConsentDurableMediumSentPG
	}
	if deps.InsertVATProofTx == nil {
		deps.InsertVATProofTx = postgres.FuncInsertVATProofTx
	}

	// NL-6 : Gate #1 (L1 -> PG fail-closed) et Gate #2 (PG FOR UPDATE dans la tx webhook).
	if deps.GetSignupRiskStatus == nil {
		deps.GetSignupRiskStatus = cache_service.GetSignupRiskStatusCascade
	}
	if deps.GetSignupRiskStatusForUpdateTx == nil {
		deps.GetSignupRiskStatusForUpdateTx = postgres.FuncGetSignupRiskStatusForUpdateTx
	}

	// Webhook idempotency defaults.
	if deps.ClaimWebhookEventTx == nil {
		deps.ClaimWebhookEventTx = postgres.FuncClaimWebhookEventTx
	}
	if deps.MarkWebhookProcessedTx == nil {
		deps.MarkWebhookProcessedTx = postgres.FuncMarkWebhookProcessedTx
	}

	// Mandate / subscription / payment defaults.
	if deps.UpsertMandateTx == nil {
		deps.UpsertMandateTx = postgres.FuncUpsertMandateTx
	}
	if deps.GetMandateByExternalRefTx == nil {
		deps.GetMandateByExternalRefTx = postgres.FuncGetMandateByExternalRefTx
	}
	if deps.GetMandateByID == nil {
		deps.GetMandateByID = postgres.FuncGetMandateByIDPG
	}
	if deps.ListUserActiveMandates == nil {
		deps.ListUserActiveMandates = postgres.FuncListUserActiveMandatesPG
	}
	if deps.CreateOrUpdateSubscriptionTx == nil {
		deps.CreateOrUpdateSubscriptionTx = postgres.FuncCreateOrUpdateSubscriptionTx
	}
	if deps.GetSubscriptionByID == nil {
		deps.GetSubscriptionByID = postgres.FuncGetSubscriptionByIDPG
	}
	if deps.GetUserSubscription == nil {
		deps.GetUserSubscription = postgres.FuncGetUserSubscriptionPG
	}
	if deps.GetSubscriptionByExternalRefTx == nil {
		deps.GetSubscriptionByExternalRefTx = postgres.FuncGetSubscriptionByExternalRefTx
	}
	if deps.UpsertPaymentTx == nil {
		deps.UpsertPaymentTx = postgres.FuncUpsertPaymentTx
	}
	if deps.GetPaymentByExternalRefTx == nil {
		deps.GetPaymentByExternalRefTx = postgres.FuncGetPaymentByExternalRefTx
	}
	if deps.GetPaymentByID == nil {
		deps.GetPaymentByID = postgres.FuncGetPaymentByIDPG
	}
	if deps.GetPaymentByIDForUpdateTx == nil {
		deps.GetPaymentByIDForUpdateTx = postgres.FuncGetPaymentByIDForUpdateTx
	}
	if deps.GetRefundByIdempotencyTx == nil {
		deps.GetRefundByIdempotencyTx = postgres.FuncGetRefundByIdempotencyTx
	}
	if deps.GetRefundByExternalRefTx == nil {
		deps.GetRefundByExternalRefTx = postgres.FuncGetRefundByExternalRefTx
	}
	if deps.SumActiveRefundedAmountTx == nil {
		deps.SumActiveRefundedAmountTx = postgres.FuncSumActiveRefundedAmountTx
	}
	if deps.SumSucceededRefundedAmountTx == nil {
		deps.SumSucceededRefundedAmountTx = postgres.FuncSumSucceededRefundedAmountTx
	}
	if deps.InsertRefundTx == nil {
		deps.InsertRefundTx = postgres.FuncInsertRefundTx
	}
	if deps.UpdateRefundStatus == nil {
		deps.UpdateRefundStatus = postgres.FuncUpdateRefundStatusPG
	}
	if deps.UpdateRefundStatusTx == nil {
		deps.UpdateRefundStatusTx = postgres.FuncUpdateRefundStatusTx
	}
	if deps.ListPendingOrAmbiguousRefunds == nil {
		deps.ListPendingOrAmbiguousRefunds = postgres.FuncListPendingOrAmbiguousRefundsPG
	}

	// Invoicing & accounting export defaults.
	if deps.AllocateDocumentNumberTx == nil {
		deps.AllocateDocumentNumberTx = postgres.FuncAllocateDocumentNumberTx
	}
	if deps.InsertInvoiceTx == nil {
		deps.InsertInvoiceTx = postgres.FuncInsertInvoiceTx
	}
	if deps.GetInvoiceByPaymentIDTx == nil {
		deps.GetInvoiceByPaymentIDTx = postgres.FuncGetInvoiceByPaymentIDTx
	}
	if deps.GetInvoiceByID == nil {
		deps.GetInvoiceByID = postgres.FuncGetInvoiceByIDPG
	}
	if deps.ListUserInvoices == nil {
		deps.ListUserInvoices = postgres.FuncListUserInvoicesPG
	}
	if deps.UpdateInvoiceArchive == nil {
		deps.UpdateInvoiceArchive = postgres.FuncUpdateInvoiceArchivePG
	}
	if deps.ListPendingArchiveInvoices == nil {
		deps.ListPendingArchiveInvoices = postgres.FuncListPendingArchiveInvoicesPG
	}
	if deps.InsertCreditNoteTx == nil {
		deps.InsertCreditNoteTx = postgres.FuncInsertCreditNoteTx
	}
	if deps.GetCreditNoteByID == nil {
		deps.GetCreditNoteByID = postgres.FuncGetCreditNoteByIDPG
	}
	if deps.ReserveRecurringPaymentTx == nil {
		deps.ReserveRecurringPaymentTx = postgres.FuncReserveRecurringPaymentTx
	}
	if deps.FinalizeRecurringPaymentTx == nil {
		deps.FinalizeRecurringPaymentTx = postgres.FuncFinalizeRecurringPaymentTx
	}
	if deps.ListUserPayments == nil {
		deps.ListUserPayments = postgres.FuncListUserPaymentsPG
	}
	if deps.GetCreditNoteByOriginalInvoiceIDTx == nil {
		deps.GetCreditNoteByOriginalInvoiceIDTx = postgres.FuncGetCreditNoteByOriginalInvoiceIDTx
	}
	if deps.SumCreditedAmountByInvoiceTx == nil {
		deps.SumCreditedAmountByInvoiceTx = postgres.FuncSumCreditedAmountByInvoiceTx
	}
	if deps.UpdateCreditNoteArchive == nil {
		deps.UpdateCreditNoteArchive = postgres.FuncUpdateCreditNoteArchivePG
	}
	if deps.ListPendingArchiveCreditNotes == nil {
		deps.ListPendingArchiveCreditNotes = postgres.FuncListPendingArchiveCreditNotesPG
	}
	if deps.ListAccountingExport == nil {
		deps.ListAccountingExport = postgres.FuncListAccountingExportPG
	}

	// Blacklist, fiscal rates, and rolling turnover defaults.
	if deps.IsIBANBlacklisted == nil {
		deps.IsIBANBlacklisted = postgres.FuncIsIBANBlacklistedPG
	}
	if deps.HasUserChargebackHistory == nil {
		deps.HasUserChargebackHistory = postgres.FuncHasUserChargebackHistoryPG
	}
	if deps.BlacklistIBANTx == nil {
		deps.BlacklistIBANTx = postgres.FuncBlacklistIBANTx
	}
	if deps.GetActiveVATRate == nil {
		deps.GetActiveVATRate = postgres.FuncGetActiveVATRatePG
	}
	if deps.VATRates == nil {
		deps.VATRates = funcVATRateProvider{fn: deps.GetActiveVATRate}
	}
	if deps.UpsertVATRate == nil {
		deps.UpsertVATRate = postgres.FuncUpsertVATRatePG
	}
	if deps.GetLatestFXRate == nil {
		deps.GetLatestFXRate = postgres.FuncGetLatestFXRatePG
		if deps.GetLatestFXRateByProvider == nil {
			deps.GetLatestFXRateByProvider = postgres.FuncGetLatestFXRateByProviderPG
		}
	}
	if deps.UpsertFXRate == nil {
		deps.UpsertFXRate = postgres.FuncUpsertFXRatePG
	}
	if deps.FXCacheGet == nil {
		deps.FXCacheGet = cache_service.GetCachedFXRate
	}
	if deps.FXCacheSet == nil {
		deps.FXCacheSet = cache_service.SetCachedFXRate
	}
	if deps.FXProvider == nil {
		deps.FXProvider = &RepositoryFXProvider{
			GetLatest:           deps.GetLatestFXRate,
			GetLatestByProvider: deps.GetLatestFXRateByProvider,
			Upsert:              deps.UpsertFXRate,
			CacheGet:            deps.FXCacheGet,
			CacheSet:            deps.FXCacheSet,
			Upstream:            getDefaultFXUpstream(),
			NowFn:               deps.NowFn,
			StrictDate:          true,
		}
	}
	if deps.GetRollingEUCrossBorderNet == nil {
		deps.GetRollingEUCrossBorderNet = postgres.FuncGetRollingEUCrossBorderNetPG
	}
	if deps.GetRollingCHTurnover == nil {
		deps.GetRollingCHTurnover = postgres.FuncGetRollingCHTurnoverPG
	}

	// Active reconciliation listing defaults.
	if deps.ListStalePendingPayments == nil {
		deps.ListStalePendingPayments = postgres.FuncListStalePendingPaymentsPG
	}
	if deps.ListStalePendingMandates == nil {
		deps.ListStalePendingMandates = postgres.FuncListStalePendingMandatesPG
	}
	if deps.ListExpiredGraceSubscriptions == nil {
		deps.ListExpiredGraceSubscriptions = postgres.FuncListExpiredGraceSubscriptionsPG
	}
	if deps.ListRetryDueSubscriptions == nil {
		deps.ListRetryDueSubscriptions = postgres.FuncListRetryDueSubscriptionsPG
	}
	if deps.ListExpiredSubscriptions == nil {
		deps.ListExpiredSubscriptions = postgres.FuncListExpiredSubscriptionsPG
	}
	if deps.ListAnnualRenewalReminderDue == nil {
		deps.ListAnnualRenewalReminderDue = postgres.FuncListAnnualRenewalReminderDuePG
	}
	if deps.ListSEPAPrenotificationDue == nil {
		deps.ListSEPAPrenotificationDue = postgres.FuncListSEPAPrenotificationDuePG
	}
	if deps.ListSubscriptionsDueForRenewal == nil {
		deps.ListSubscriptionsDueForRenewal = postgres.FuncListSubscriptionsDueForRenewalPG
	}
	if deps.ListExpiryReminderDue == nil {
		deps.ListExpiryReminderDue = postgres.FuncListExpiryReminderDuePG
	}
	if deps.MarkExpiryReminderSent == nil {
		deps.MarkExpiryReminderSent = postgres.FuncMarkExpiryReminderSentPG
	}
	if deps.UpsertProductTx == nil {
		deps.UpsertProductTx = postgres.FuncUpsertProductTx
	}
	if deps.ListProducts == nil {
		deps.ListProducts = postgres.FuncListProductsPG
	}
	if deps.CreateOrderTx == nil {
		deps.CreateOrderTx = postgres.FuncCreateOrderTx
	}
	if deps.UpdateOrderStatusByCheckoutTx == nil {
		deps.UpdateOrderStatusByCheckoutTx = postgres.FuncUpdateOrderStatusByCheckoutTx
	}
	if deps.UpdateOrderStatusByPaymentTx == nil {
		deps.UpdateOrderStatusByPaymentTx = postgres.FuncUpdateOrderStatusByPaymentTx
	}
	if deps.ListOrders == nil {
		deps.ListOrders = postgres.FuncListOrdersPG
	}
	if deps.HardBanUserOnChargeback == nil {
		deps.HardBanUserOnChargeback = getDefaultChargebackHardBanHook()
	}

	// Price catalog repository, cache & authorization defaults.
	if deps.AuthorizePriceCatalogAdmin == nil {
		deps.AuthorizePriceCatalogAdmin = security_service.LeftAdmin
	}
	if deps.InsertPriceTx == nil {
		deps.InsertPriceTx = postgres.FuncInsertPriceTx
	}
	if deps.GetPriceByID == nil {
		deps.GetPriceByID = postgres.FuncGetPriceByIDPG
	}
	if deps.GetPriceByIDForUpdateTx == nil {
		deps.GetPriceByIDForUpdateTx = postgres.FuncGetPriceByIDForUpdateTx
	}
	if deps.UpdatePriceTx == nil {
		deps.UpdatePriceTx = postgres.FuncUpdatePriceTx
	}
	if deps.DeactivatePriceTx == nil {
		deps.DeactivatePriceTx = postgres.FuncDeactivatePriceTx
	}
	if deps.ListPrices == nil {
		deps.ListPrices = postgres.FuncListPricesPG
	}
	if deps.InsertPriceAuditTx == nil {
		deps.InsertPriceAuditTx = postgres.FuncInsertPriceAuditTx
	}
	if deps.InsertPriceCacheOutboxTx == nil {
		deps.InsertPriceCacheOutboxTx = postgres.FuncInsertPriceCacheOutboxTx
	}
	if deps.ListPendingPriceCacheOutbox == nil {
		deps.ListPendingPriceCacheOutbox = postgres.FuncListPendingPriceCacheOutboxPG
	}
	if deps.MarkPriceCacheOutboxProcessed == nil {
		deps.MarkPriceCacheOutboxProcessed = postgres.FuncMarkPriceCacheOutboxProcessedPG
	}
	if deps.RecordPriceCacheOutboxFailure == nil {
		deps.RecordPriceCacheOutboxFailure = postgres.FuncRecordPriceCacheOutboxFailurePG
	}
	if deps.PriceCacheGet == nil {
		deps.PriceCacheGet = cache_service.GetCachedPrice
	}
	if deps.PriceCacheSetCAS == nil {
		deps.PriceCacheSetCAS = cache_service.CachePriceIfVersionCurrent
	}
	if deps.PriceCacheInvalidate == nil {
		deps.PriceCacheInvalidate = cache_service.InvalidateAndBroadcastPrice
	}
	if deps.ResolvedPriceCacheKey == nil {
		deps.ResolvedPriceCacheKey = cache_service.BuildResolvedPriceCacheKey
	}
	if deps.ResolvedPriceCacheGet == nil {
		deps.ResolvedPriceCacheGet = cache_service.GetCachedResolvedPrice
	}
	if deps.ResolvedPriceCacheSet == nil {
		deps.ResolvedPriceCacheSet = cache_service.SetCachedResolvedPrice
	}

	// Cache / realtime / email / notification defaults.
	if deps.GetEntitlementCache == nil {
		deps.GetEntitlementCache = cache_service.GetUserEntitlement
	}
	if deps.PublishEntitlementUpdate == nil {
		deps.PublishEntitlementUpdate = cache_service.PublishEntitlementUpdate
	}
	if deps.InvalidateEntitlement == nil {
		deps.InvalidateEntitlement = cache_service.InvalidateUserEntitlement
	}
	if deps.PublishRealtimeEvent == nil {
		deps.PublishRealtimeEvent = realtime_service.DistributeToUsers
	}
	if deps.SendEmail == nil {
		deps.SendEmail = email_service.DispatchSecurityEmail
	}
	if deps.SendNotification == nil {
		deps.SendNotification = notification_service.DispatchNotification
	}
	if deps.LookupUserEmail == nil {
		deps.LookupUserEmail = func(ctx context.Context, userID int64) (string, error) {
			u, err := cache_service.GetUserAuthCascade(ctx, userID)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(u.Email), nil
		}
	}

	invoices := NewInvoiceService(InvoiceServiceDeps{
		Vault:                         deps.VaultStore,
		LegalEntity:                   deps.LegalEntity,
		AllocateDocumentNumberTx:      deps.AllocateDocumentNumberTx,
		InsertInvoiceTx:               deps.InsertInvoiceTx,
		GetInvoiceByID:                deps.GetInvoiceByID,
		UpdateInvoiceArchive:          deps.UpdateInvoiceArchive,
		ListPendingArchiveInvoices:    deps.ListPendingArchiveInvoices,
		InsertCreditNoteTx:            deps.InsertCreditNoteTx,
		UpdateCreditNoteArchive:       deps.UpdateCreditNoteArchive,
		ListPendingArchiveCreditNotes: deps.ListPendingArchiveCreditNotes,
	})
	exports := NewExportService(ExportServiceDeps{
		ListAccountingExport: deps.ListAccountingExport,
		NowFn:                deps.NowFn,
	})

	return &Service{
		deps:     deps,
		invoices: invoices,
		exports:  exports,
	}
}

// ============================================================================
// 1. QUOTING & CHECKOUT ORCHESTRATION
// ============================================================================

// GetQuote computes a transparent, integer-exact tax quote and country-proof decision prior to checkout.
func (s *Service) GetQuote(
	ctx context.Context,
	userID int64,
	ipCountry string,
	req billing_models.QuoteRequest,
) (billing_models.QuoteResponse, error) {
	if userID <= 0 {
		return billing_models.QuoteResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	quote, _, _, _, err := s.computeQuoteAndProof(ctx, ipCountry, req)
	if err != nil {
		return billing_models.QuoteResponse{}, err
	}
	return quote, nil
}

func (s *Service) computeQuoteAndProof(
	ctx context.Context,
	ipCountry string,
	req billing_models.QuoteRequest,
) (billing_models.QuoteResponse, billing_models.PlanCatalogEntry, CountryProofResolution, TaxResult, error) {
	if err := req.Validate(); err != nil {
		return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, err
	}

	plan, err := LookupPlan(req.PlanCode)
	if err != nil {
		return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, err
	}
	flags := variables.GetBillingFeatureFlags()
	if plan.Mode == billing_models.ModeOneOff && !flags.AllowOneOffPasses {
		return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"One-off passes are currently disabled.",
			nil,
		)
	}

	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	grossMinor, err := PlanGrossAmountMinor(plan, currency)
	if err != nil {
		return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, err
	}

	proof, err := ResolveTaxCountry(ipCountry, req.BankCountryCode, req.ThirdProofType, req.ThirdProofCountryCode)
	if err != nil {
		return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, err
	}

	nowUTC := s.deps.NowFn().UTC()
	nowMs := nowUTC.UnixMilli()
	year := nowUTC.Year()
	taxCfg := variables.GetBillingTaxConfig()

	// Tax/VAT/OSS conversions strictly require official non-blended ECB reference rates (FXUseCaseTaxAccounting),
	// never commercial blended rates (EU VAT Directive Art. 91 / French CGI Art. 266-1 bis).
	fxRateMicros := FXRateMicrosScale
	if currency != billing_models.CurrencyEUR {
		fxQuote, errFX := s.deps.FXProvider.GetRate(ctx, currency, billing_models.CurrencyEUR, nowUTC, FXUseCaseTaxAccounting)
		if errFX != nil {
			return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, errFX
		}
		if fxQuote.RateMicros <= 0 {
			return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeBillingFXRateUnavailable,
				"Valid FX rate not available.",
				nil,
			)
		}
		fxRateMicros = fxQuote.RateMicros
	}

	euCurYear, euPrevYear, errEU := s.deps.GetRollingEUCrossBorderNet(ctx, year)
	if errEU != nil {
		return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, errEU
	}
	if euCurYear < 0 {
		euCurYear = 0
	}
	if euPrevYear < 0 {
		euPrevYear = 0
	}
	var chCurYear int64
	if proof.ResolvedCountryCode == "CH" && taxCfg.CHSalesEnabled {
		// Ensure an authoritative non-blended ECB EUR/CHF rate is persisted in billing.fx_rates
		// before PostgreSQL evaluates rolling Swiss CHF 100,000 turnover.
		if _, errCHFX := s.deps.FXProvider.GetRate(ctx, billing_models.CurrencyEUR, billing_models.CurrencyCHF, nowUTC, FXUseCaseSwissTurnover); errCHFX != nil {
			return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, errCHFX
		}
		var errCH error
		chCurYear, errCH = s.deps.GetRollingCHTurnover(ctx, year)
		if errCH != nil {
			return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, errCH
		}
		if chCurYear < 0 {
			chCurYear = 0
		}
	}

	taxRes, errTax := CalculateTax(ctx, TaxContext{
		CountryCode:                    proof.ResolvedCountryCode,
		Currency:                       currency,
		GrossMinor:                     grossMinor,
		FXRateMicros:                   fxRateMicros,
		EURCrossBorderCurrentYearMinor: euCurYear,
		EURCrossBorderPrevYearMinor:    euPrevYear,
		CHTurnoverCurrentYearCHFMinor:  chCurYear,
		VATRateProvider:                s.deps.VATRates,
		NowMs:                          nowMs,
	})
	if errTax != nil {
		return billing_models.QuoteResponse{}, billing_models.PlanCatalogEntry{}, CountryProofResolution{}, TaxResult{}, errTax
	}

	if taxRes.ThresholdCrossed {
		metrics.RecordBillingOSSAlert("eu_oss", "threshold_crossed")
	} else if taxRes.AlertTriggered {
		metrics.RecordBillingOSSAlert("eu_oss", "pre_threshold_warning")
	}
	if proof.ResolvedCountryCode == "CH" && !taxRes.CHExemptApplied {
		metrics.RecordBillingOSSAlert("ch_vat", "threshold_crossed")
	}

	quote := billing_models.QuoteResponse{
		PlanCode:           plan.PlanCode,
		Tier:               plan.Tier,
		Mode:               plan.Mode,
		Currency:           taxRes.Currency,
		NetAmountMinor:     taxRes.NetMinor,
		VATAmountMinor:     taxRes.VATMinor,
		GrossAmountMinor:   taxRes.GrossMinor,
		VATRateBps:         taxRes.VATRateBps,
		FXRateMicros:       taxRes.FXRateMicros,
		EURNetAmountMinor:  taxRes.EURNetMinor,
		TaxCountryCode:     taxRes.CountryCode,
		OSSApplied:         taxRes.OSSApplied,
		FranchiseApplied:   taxRes.FranchiseApplied,
		LegalMention:       taxRes.LegalMention,
		DecisionPolicy:     proof.DecisionPolicy,
		RequiresThirdProof: proof.RequiresThirdProof,
	}
	return quote, plan, proof, taxRes, nil
}

// CreateCheckout enforces idempotency replay, strict redirect allowlisting, mandatory EU/French consumer
// consent evidence persistence, Direction-1 RPC checkout creation on serverless/payment, and durable-medium email dispatch.
func (s *Service) CreateCheckout(
	ctx context.Context,
	userID int64,
	ipCountry, ipHash, uaHash, userEmail string,
	req billing_models.CreateCheckoutRequest,
) (billing_models.CreateCheckoutResponse, error) {
	if userID <= 0 {
		return billing_models.CreateCheckoutResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	if err := req.Validate(); err != nil {
		return billing_models.CreateCheckoutResponse{}, err
	}

	// NL-6 Gate #1 obligatoire : aucun checkout ne peut être créé tant que EvaluateSignupRisk
	// n'est pas explicitement à l'état `approved` (1).
	//   - `pending` (0) / `failed` (3) / manquant / erreur technique -> 503 temporairement indisponible.
	//   - `rejected` (2) -> 403 interdit définitivement.
	riskStatus, errRisk := s.deps.GetSignupRiskStatus(ctx, userID)
	if errRisk != nil {
		return billing_models.CreateCheckoutResponse{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Vérification de sécurité du compte en cours. Veuillez réessayer dans quelques instants.",
			errRisk,
		)
	}
	switch riskStatus {
	case variables.SignupRiskStatusApproved:
		// Autorisé à poursuivre la création du checkout.
	case variables.SignupRiskStatusRejected:
		return billing_models.CreateCheckoutResponse{}, numan_error.NewForbidden(
			numan_error.CodeUserBanned,
			"Le paiement n'est pas autorisé pour ce compte.",
			nil,
		)
	default:
		// pending (0), failed (3), ou absent (-1) : fail-closed temporaire, jamais interprété comme validé.
		return billing_models.CreateCheckoutResponse{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Vérification de sécurité du compte en cours. Veuillez réessayer dans quelques instants.",
			nil,
		)
	}

	plan, err := LookupPlan(req.PlanCode)
	if err != nil {
		return billing_models.CreateCheckoutResponse{}, err
	}

	flags := variables.GetBillingFeatureFlags()
	if plan.Mode == billing_models.ModeOneOff && !flags.AllowOneOffPasses {
		return billing_models.CreateCheckoutResponse{}, numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"One-off passes are currently disabled.",
			nil,
		)
	}

	// Optional hot-swappable auto-renew opt-out for recurring plans.
	disableAutoRenew := false
	if req.AutoRenew != nil && !*req.AutoRenew && plan.Mode == billing_models.ModeRecurring {
		if !flags.AllowAutoRenewToggle {
			return billing_models.CreateCheckoutResponse{}, numan_error.NewForbidden(
				numan_error.CodeForbidden,
				"Disabling automatic renewal at checkout is currently disabled.",
				nil,
			)
		}
		disableAutoRenew = true
	}

	// Block any new checkout from users with a prior SEPA/card chargeback when enabled (hot-swappable).
	if flags.ChargebackBlockUserCheckout && s.deps.HasUserChargebackHistory != nil {
		hasCB, errCB := s.deps.HasUserChargebackHistory(ctx, userID)
		if errCB != nil {
			return billing_models.CreateCheckoutResponse{}, errCB
		}
		if hasCB {
			return billing_models.CreateCheckoutResponse{}, numan_error.NewForbidden(
				numan_error.CodeBillingIBANBlacklisted,
				"Account is restricted from billing due to a prior payment chargeback.",
				nil,
			)
		}
	}

	// Enforce mandatory consumer-law consent & withdrawal waiver before any external call.
	// When the user explicitly opts out of auto-renewal (disableAutoRenew=true), auto_renewal_accepted is not required.
	consentMode := plan.Mode
	if disableAutoRenew {
		consentMode = billing_models.ModeOneOff
	}
	if err := req.Consent.Validate(consentMode); err != nil {
		return billing_models.CreateCheckoutResponse{}, err
	}

	// Strict HTTPS redirect allowlist against dynamic configuration (thread-safe copy).
	allowedHosts := variables.GetBillingAllowedRedirectHosts()
	if err := ValidateRedirectURL(req.SuccessURL, allowedHosts); err != nil {
		return billing_models.CreateCheckoutResponse{}, err
	}
	if err := ValidateRedirectURL(req.CancelURL, allowedHosts); err != nil {
		return billing_models.CreateCheckoutResponse{}, err
	}

	// Idempotency key replay check: return existing checkout without re-invoking PSP.
	existing, errLookup := s.deps.GetCheckoutByIdempotency(ctx, userID, req.IdempotencyKey)
	if errLookup == nil && existing != nil {
		reqCurrency := strings.ToUpper(strings.TrimSpace(req.Currency))
		if existing.PlanCode != plan.PlanCode || existing.Currency != reqCurrency {
			return billing_models.CreateCheckoutResponse{}, numan_error.NewConflict(
				numan_error.CodeConflict,
				"Idempotency key already used for a different plan or currency.",
				nil,
			)
		}
		if existing.Status == "creating" {
			return billing_models.CreateCheckoutResponse{}, numan_error.NewConflict(
				numan_error.CodeConflict,
				"A checkout with this idempotency key is already in progress.",
				nil,
			)
		}
		if existing.Status == "failed" {
			return billing_models.CreateCheckoutResponse{}, numan_error.NewConflict(
				numan_error.CodeConflict,
				"Previous checkout attempt with this idempotency key failed; use a new key.",
				nil,
			)
		}
		metrics.RecordBillingCheckout(existing.Provider, existing.Mode, "idempotent_replay")
		return buildCheckoutResponseFromRecord(*existing, plan), nil
	}
	if errLookup != nil && !isNotFoundAppError(errLookup) {
		return billing_models.CreateCheckoutResponse{}, errLookup
	}

	// Compute authoritative quote and tax jurisdiction proof.
	quote, plan, proof, taxRes, err := s.computeQuoteAndProof(ctx, ipCountry, billing_models.QuoteRequest{
		PlanCode:              req.PlanCode,
		Currency:              req.Currency,
		BankCountryCode:       req.BankCountryCode,
		ThirdProofType:        req.ThirdProofType,
		ThirdProofCountryCode: req.ThirdProofCountryCode,
	})
	if err != nil {
		return billing_models.CreateCheckoutResponse{}, err
	}
	if proof.RequiresThirdProof {
		return billing_models.CreateCheckoutResponse{}, numan_error.NewBadRequest(
			numan_error.CodeBillingCountryProofRequired,
			"Conflicting country signals detected; a third country proof is required.",
			nil,
		)
	}

	if s.deps.PaymentClient == nil {
		return billing_models.CreateCheckoutResponse{}, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Payment gateway client is not configured.",
			nil,
		)
	}

	nowUTC := s.deps.NowFn().UTC()
	nowMs := nowUTC.UnixMilli()
	retentionUntilMs := variables.BillingStatutoryRetentionUntilMs(nowUTC)

	commandCheckoutRef := s.deps.GenerateIDFn()
	if commandCheckoutRef <= 0 {
		commandCheckoutRef = nowMs
	}

	uid := userID
	var (
		persistedCheckout billing_models.CheckoutRecord
		persistedConsent  billing_models.ConsumerConsentRecord
	)

	// Tx 1 (Reserve-Before-Call): Durably reserve (user_id, idempotency_key) along with consumer
	// consent and VAT proof BEFORE issuing any external PSP CreateCheckout RPC so concurrent
	// requests sharing the same idempotency key never create duplicate PSP checkout sessions.
	errReserve := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		checkoutRec := billing_models.CheckoutRecord{
			ID:               commandCheckoutRef,
			UserID:           &uid,
			IdempotencyKey:   strings.TrimSpace(req.IdempotencyKey),
			Provider:         "pending",
			Mode:             plan.Mode,
			PlanCode:         plan.PlanCode,
			Status:           "creating",
			Currency:         taxRes.Currency,
			NetAmountMinor:   taxRes.NetMinor,
			VATAmountMinor:   taxRes.VATMinor,
			GrossAmountMinor: taxRes.GrossMinor,
			VATRateBps:       taxRes.VATRateBps,
			TaxCountryCode:   taxRes.CountryCode,
			OSSApplied:       taxRes.OSSApplied,
			FXRateMicros:     taxRes.FXRateMicros,
			DisableAutoRenew: disableAutoRenew,
		}

		insertedCheckout, errIns := s.deps.InsertCheckoutTx(ctx, tx, checkoutRec)
		if errIns != nil {
			return errIns
		}

		consentRec := billing_models.ConsumerConsentRecord{
			UserID:                   &uid,
			CheckoutID:               insertedCheckout.ID,
			TermsVersion:             strings.TrimSpace(req.Consent.TermsVersion),
			TermsAccepted:            req.Consent.TermsAccepted,
			AutoRenewalAccepted:      req.Consent.AutoRenewalAccepted,
			WithdrawalWaiverAccepted: req.Consent.WithdrawalWaiverAccepted,
			WaiverTextHash:           strings.ToLower(strings.TrimSpace(req.Consent.WaiverTextHash)),
			IPHash:                   strings.TrimSpace(ipHash),
			UAHash:                   strings.TrimSpace(uaHash),
			ConsentedAtMs:            nowMs,
			DurableMediumSentAtMs:    0,
			RetentionUntilMs:         retentionUntilMs,
		}
		insertedConsent, errCons := s.deps.InsertConsentTx(ctx, tx, consentRec)
		if errCons != nil {
			return errCons
		}

		consentID := insertedConsent.ID
		if errUpd := s.deps.UpdateCheckoutExternalTx(
			ctx,
			tx,
			insertedCheckout.ID,
			"",
			"creating",
			"",
			"",
			"",
			0,
			&consentID,
		); errUpd != nil {
			return errUpd
		}
		insertedCheckout.ConsentID = &consentID

		checkoutID := insertedCheckout.ID
		if _, errProof := s.deps.InsertVATProofTx(ctx, tx, billing_models.VATCountryProofRecord{
			UserID:                &uid,
			CheckoutID:            &checkoutID,
			IPCountryCode:         proof.IPCountryCode,
			BankCountryCode:       proof.BankCountryCode,
			ThirdProofType:        proof.ThirdProofType,
			ThirdProofCountryCode: proof.ThirdProofCountryCode,
			ResolvedCountryCode:   proof.ResolvedCountryCode,
			DecisionPolicy:        proof.DecisionPolicy,
			EvidenceHash:          proof.EvidenceHash,
			RetentionUntilMs:      retentionUntilMs,
		}); errProof != nil {
			return errProof
		}

		persistedCheckout = insertedCheckout
		persistedConsent = insertedConsent

		// Record unified generic commerce order + order_item linked to this checkout.
		if s.deps.CreateOrderTx != nil {
			orderNum := fmt.Sprintf("ORD-%d-%d", nowUTC.Year(), insertedCheckout.ID)
			if _, errOrd := s.deps.CreateOrderTx(ctx, tx, billing_models.OrderRecord{
				OrderNumber:      orderNum,
				UserID:           &uid,
				CheckoutID:       &checkoutID,
				Status:           billing_models.OrderStatusPending,
				Currency:         taxRes.Currency,
				NetAmountMinor:   taxRes.NetMinor,
				VATAmountMinor:   taxRes.VATMinor,
				GrossAmountMinor: taxRes.GrossMinor,
				TaxCountryCode:   taxRes.CountryCode,
				MetadataJSON:     "{}",
			}, []billing_models.OrderItemRecord{
				{
					PriceID:          insertedCheckout.PriceID,
					SKU:              plan.PlanCode,
					Title:            plan.Description,
					Quantity:         1,
					UnitGrossMinor:   taxRes.GrossMinor,
					NetAmountMinor:   taxRes.NetMinor,
					VATAmountMinor:   taxRes.VATMinor,
					GrossAmountMinor: taxRes.GrossMinor,
					VATRateBps:       taxRes.VATRateBps,
					MetadataJSON:     "{}",
				},
			}); errOrd != nil {
				return errOrd
			}
		}
		return nil
	})
	if errReserve != nil {
		// Concurrent reservation race: check if a sibling request won the unique idempotency constraint.
		if replay, errReplay := s.deps.GetCheckoutByIdempotency(ctx, userID, req.IdempotencyKey); errReplay == nil && replay != nil {
			reqCurrency := strings.ToUpper(strings.TrimSpace(req.Currency))
			if replay.PlanCode != plan.PlanCode || replay.Currency != reqCurrency {
				return billing_models.CreateCheckoutResponse{}, numan_error.NewConflict(
					numan_error.CodeConflict,
					"Idempotency key already used for a different plan or currency.",
					nil,
				)
			}
			if replay.Status == "creating" {
				return billing_models.CreateCheckoutResponse{}, numan_error.NewConflict(
					numan_error.CodeConflict,
					"A checkout with this idempotency key is already in progress.",
					nil,
				)
			}
			if replay.Status != "failed" && strings.TrimSpace(replay.RedirectURL) != "" {
				metrics.RecordBillingCheckout(replay.Provider, replay.Mode, "idempotent_replay")
				return buildCheckoutResponseFromRecord(*replay, plan), nil
			}
		}
		return billing_models.CreateCheckoutResponse{}, errReserve
	}

	// Resolve customer email BEFORE calling serverless/payment so PSPs (e.g. Novalnet/Mollie)
	// always receive a valid customer_email even when JWT middleware does not populate userEmail in context.
	targetEmail := strings.TrimSpace(userEmail)
	if targetEmail == "" {
		if lookedUp, errEmailLookup := s.deps.LookupUserEmail(ctx, userID); errEmailLookup == nil {
			targetEmail = strings.TrimSpace(lookedUp)
		} else {
			numan_log.Warn(ctx).
				Err(errEmailLookup).
				Dep(numan_log.DepPostgres).
				TargetUserID(userID).
				Int64("checkout_id", persistedCheckout.ID).
				Msg("billing_checkout_email_lookup_failed")
		}
	}

	effectivePSPMode := plan.Mode
	if disableAutoRenew {
		effectivePSPMode = billing_models.ModeOneOff
	}

	session, errSess := s.deps.PaymentClient.CreateCheckout(ctx, billing_models.CheckoutCommand{
		Version:        billing_models.ContractVersionV1,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		CheckoutID:     persistedCheckout.ID,
		UserID:         userID,
		Mode:           effectivePSPMode,
		PlanCode:       plan.PlanCode,
		AmountMinor:    taxRes.GrossMinor,
		Currency:       taxRes.Currency,
		CountryCode:    taxRes.CountryCode,
		CustomerEmail:  targetEmail,
		Description:    plan.Description,
		SuccessURL:     req.SuccessURL,
		CancelURL:      req.CancelURL,
		Metadata: map[string]string{
			"plan_code":        plan.PlanCode,
			"tax_country_code": taxRes.CountryCode,
			"terms_version":    strings.TrimSpace(req.Consent.TermsVersion),
		},
	})
	if errSess != nil {
		if errMarkFail := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
			return s.deps.UpdateCheckoutExternalTx(ctx, tx, persistedCheckout.ID, "", "failed", "", "", "", 0, persistedCheckout.ConsentID)
		}); errMarkFail != nil {
			numan_log.Warn(ctx).
				Err(errMarkFail).
				Dep(numan_log.DepPostgres).
				TargetUserID(userID).
				Int64("checkout_id", persistedCheckout.ID).
				Msg("billing_checkout_mark_failed_error")
		}
		metrics.RecordBillingCheckout("unknown", plan.Mode, "gateway_error")
		return billing_models.CreateCheckoutResponse{}, errSess
	}

	// Tx 2 (Finalize): Attach authoritative provider session metadata and optional pending mandate.
	providerName := strings.ToLower(strings.TrimSpace(session.Provider))
	errFinalize := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		if errUpd := s.deps.UpdateCheckoutExternalTx(
			ctx,
			tx,
			persistedCheckout.ID,
			providerName,
			"pending",
			strings.TrimSpace(session.ExternalSessionID),
			strings.TrimSpace(session.ExternalRefID),
			strings.TrimSpace(session.RedirectURL),
			session.ExpiresAtMs,
			persistedCheckout.ConsentID,
		); errUpd != nil {
			return errUpd
		}
		persistedCheckout.Provider = providerName
		persistedCheckout.Status = "pending"
		persistedCheckout.ExternalSessionID = strings.TrimSpace(session.ExternalSessionID)
		persistedCheckout.ExternalRefID = strings.TrimSpace(session.ExternalRefID)
		persistedCheckout.RedirectURL = strings.TrimSpace(session.RedirectURL)
		persistedCheckout.ExpiresAtMs = session.ExpiresAtMs

		// If the provider already returned a mandate reference, seed pending mandate record.
		if strings.TrimSpace(session.MandateID) != "" {
			if _, errMnd := s.deps.UpsertMandateTx(ctx, tx, billing_models.MandateRecord{
				UserID:              &uid,
				Provider:            providerName,
				ExternalMandateRef:  strings.TrimSpace(session.MandateID),
				ExternalCustomerRef: strings.TrimSpace(session.CustomerRefID),
				MandateRUM:          strings.TrimSpace(session.MandateRUM),
				Status:              billing_models.MandateStatusPending,
				BankCountryCode:     strings.ToUpper(strings.TrimSpace(req.BankCountryCode)),
			}); errMnd != nil {
				return errMnd
			}
		}
		return nil
	})
	if errFinalize != nil {
		// Best-effort transition out of "creating" so the idempotency key does not remain permanently wedged.
		if errMarkFail := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
			return s.deps.UpdateCheckoutExternalTx(ctx, tx, persistedCheckout.ID, providerName, "failed", strings.TrimSpace(session.ExternalSessionID), strings.TrimSpace(session.ExternalRefID), "", session.ExpiresAtMs, persistedCheckout.ConsentID)
		}); errMarkFail != nil {
			numan_log.Warn(ctx).
				Err(errMarkFail).
				Dep(numan_log.DepPostgres).
				TargetUserID(userID).
				Int64("checkout_id", persistedCheckout.ID).
				Msg("billing_checkout_finalize_fallback_mark_failed_error")
		}
		metrics.RecordBillingCheckout(providerName, plan.Mode, "error")
		return billing_models.CreateCheckoutResponse{}, errFinalize
	}

	// Post-commit: dispatch consumer-law durable-medium confirmation email (best-effort).
	if targetEmail != "" {
		if errMail := s.deps.SendEmail(
			ctx,
			targetEmail,
			billingEmailTemplateDurableMed,
			"Confirmation de commande et conditions Numan",
			map[string]any{
				"CheckoutID":               persistedCheckout.ID,
				"PlanCode":                 plan.PlanCode,
				"Description":              plan.Description,
				"Mode":                     plan.Mode,
				"ModeLabel":                humanizeBillingMode(plan.Mode),
				"Currency":                 taxRes.Currency,
				"NetAmountFormatted":       formatMinorUnits(taxRes.NetMinor, taxRes.Currency),
				"VATAmountFormatted":       formatMinorUnits(taxRes.VATMinor, taxRes.Currency),
				"GrossAmountFormatted":     formatMinorUnits(taxRes.GrossMinor, taxRes.Currency),
				"VATRateFormatted":         formatBpsRate(taxRes.VATRateBps),
				"LegalMention":             taxRes.LegalMention,
				"TermsVersion":             persistedConsent.TermsVersion,
				"WaiverTextHash":           persistedConsent.WaiverTextHash,
				"AutoRenewalAccepted":      persistedConsent.AutoRenewalAccepted,
				"AutoRenewalLabel":         humanizeFrenchBool(persistedConsent.AutoRenewalAccepted),
				"WithdrawalWaiverAccepted": persistedConsent.WithdrawalWaiverAccepted,
				"WithdrawalWaiverLabel":    humanizeFrenchBool(persistedConsent.WithdrawalWaiverAccepted),
				"ConsentedAtUTC":           time.UnixMilli(persistedConsent.ConsentedAtMs).UTC().Format(time.RFC3339),
				"SellerName":               s.deps.LegalEntity.Name,
				"SellerAddress":            s.deps.LegalEntity.Address,
				"SellerSIRET":              s.deps.LegalEntity.SIRET,
				"SellerVATNumber":          s.deps.LegalEntity.VATOrOSSID,
			},
		); errMail != nil {
			numan_log.Warn(ctx).
				Err(errMail).
				Dep(numan_log.DepSMTP).
				TargetUserID(userID).
				Int64("checkout_id", persistedCheckout.ID).
				Msg("billing_durable_medium_email_failed")
		} else if persistedConsent.ID > 0 {
			if errMark := s.deps.MarkConsentDurableMediumSent(ctx, persistedConsent.ID, s.deps.NowFn().UTC().UnixMilli()); errMark != nil {
				numan_log.Warn(ctx).
					Err(errMark).
					Dep(numan_log.DepPostgres).
					TargetUserID(userID).
					Int64("consent_id", persistedConsent.ID).
					Msg("billing_mark_durable_medium_sent_failed")
			}
		}
	}

	metrics.RecordBillingCheckout(persistedCheckout.Provider, plan.Mode, "created")
	return billing_models.CreateCheckoutResponse{
		CheckoutID:  persistedCheckout.ID,
		Provider:    persistedCheckout.Provider,
		RedirectURL: persistedCheckout.RedirectURL,
		ExpiresAtMs: persistedCheckout.ExpiresAtMs,
		Quote:       quote,
	}, nil
}

func buildCheckoutResponseFromRecord(rec billing_models.CheckoutRecord, plan billing_models.PlanCatalogEntry) billing_models.CreateCheckoutResponse {
	eurNet, errConv := ConvertToEURMinor(rec.NetAmountMinor, rec.FXRateMicros)
	if errConv != nil {
		eurNet = rec.NetAmountMinor
	}
	return billing_models.CreateCheckoutResponse{
		CheckoutID:  rec.ID,
		Provider:    rec.Provider,
		RedirectURL: rec.RedirectURL,
		ExpiresAtMs: rec.ExpiresAtMs,
		Quote: billing_models.QuoteResponse{
			PlanCode:          rec.PlanCode,
			Tier:              plan.Tier,
			Mode:              rec.Mode,
			Currency:          rec.Currency,
			NetAmountMinor:    rec.NetAmountMinor,
			VATAmountMinor:    rec.VATAmountMinor,
			GrossAmountMinor:  rec.GrossAmountMinor,
			VATRateBps:        rec.VATRateBps,
			FXRateMicros:      rec.FXRateMicros,
			EURNetAmountMinor: eurNet,
			TaxCountryCode:    rec.TaxCountryCode,
			OSSApplied:        rec.OSSApplied,
			FranchiseApplied:  rec.VATRateBps == 0 && rec.TaxCountryCode == "FR",
			LegalMention:      deriveLegalMentionForTax(rec.OSSApplied, rec.VATRateBps == 0 && rec.TaxCountryCode == "FR", rec.TaxCountryCode, rec.VATRateBps),
		},
	}
}

// ============================================================================
// 2. CANONICAL WEBHOOK INGESTION (ACID STATE MACHINE + POST-COMMIT PROJECTIONS)
// ============================================================================

type queuedBillingEmail struct {
	userID   int64
	template string
	subject  string
	data     map[string]any
}

type queuedBillingNotification struct {
	userID     int64
	eventType  string
	resourceID int64
}

type queuedChargebackBan struct {
	userID    int64
	paymentID int64
	reason    string
}

type webhookPostCommitActions struct {
	ackStatus           string
	entitlementToPush   *billing_models.EntitlementView
	entitlementReason   string
	invoiceToArchive    *billing_models.InvoiceRecord
	invoicePDFBytes     []byte
	creditNoteToArchive *billing_models.CreditNoteRecord
	creditNotePDFBytes  []byte
	emails              []queuedBillingEmail
	notifications       []queuedBillingNotification
	chargebackBan       *queuedChargebackBan
}

// ProcessCanonicalWebhook ingests a Direction-2 HMAC-authenticated canonical webhook event inside a strict
// PostgreSQL ACID transaction. Cache updates, WebSocket broadcasts, PDF vault archiving, and user notifications
// execute strictly AFTER commit succeeds. Transient DB failures return HTTP 503 CodeServiceUnavailable so the PSP retries.
func (s *Service) ProcessCanonicalWebhook(
	ctx context.Context,
	evt billing_models.CanonicalWebhookEvent,
) (billing_models.WebhookIngestAck, error) {
	if err := evt.Validate(); err != nil {
		return billing_models.WebhookIngestAck{}, err
	}

	nowMs := s.deps.NowFn().UTC().UnixMilli()
	payloadSHA := computeCanonicalWebhookSHA256(evt)

	// Pre-check IBAN blacklist outside tx (read-only) when IBANHash is present on activation events.
	ibanBlacklisted := false
	if strings.TrimSpace(evt.IBANHash) != "" &&
		(evt.EventType == billing_models.EventMandateCreated ||
			evt.EventType == billing_models.EventMandateActive ||
			evt.EventType == billing_models.EventPaymentSettled) {
		bl, errBL := s.deps.IsIBANBlacklisted(ctx, evt.IBANHash)
		if errBL != nil {
			metrics.RecordBillingWebhook(evt.Provider, evt.EventType, "error")
			return billing_models.WebhookIngestAck{}, mapWebhookTransientError(errBL)
		}
		ibanBlacklisted = bl
	}

	actions := webhookPostCommitActions{ackStatus: "processed"}

	errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		claimed, errClaim := s.deps.ClaimWebhookEventTx(
			ctx,
			tx,
			evt.Provider,
			evt.EventID,
			evt.ExternalRefID,
			evt.EventType,
			payloadSHA,
			evt.OccurredAtMs,
		)
		if errClaim != nil {
			return errClaim
		}
		if !claimed {
			actions.ackStatus = "duplicate"
			return nil
		}

		var errProcess error
		if strings.HasPrefix(evt.EventType, "mandate.") {
			errProcess = s.applyMandateEventTx(ctx, tx, evt, nowMs, ibanBlacklisted, &actions)
		} else {
			errProcess = s.applyPaymentEventTx(ctx, tx, evt, nowMs, ibanBlacklisted, &actions)
		}
		if errProcess != nil {
			return errProcess
		}

		return s.deps.MarkWebhookProcessedTx(ctx, tx, evt.Provider, evt.EventID, actions.ackStatus, nowMs)
	})
	if errTx != nil {
		metrics.RecordBillingWebhook(evt.Provider, evt.EventType, "error")
		numan_log.Error(ctx).
			Err(errTx).
			Dep(numan_log.DepPostgres).
			Str("provider", evt.Provider).
			Str("event_id", evt.EventID).
			Str("event_type", evt.EventType).
			Msg("billing_webhook_tx_failed")
		return billing_models.WebhookIngestAck{}, mapWebhookTransientError(errTx)
	}

	// ── POST-COMMIT SIDE EFFECTS ONLY (DB ACID TRANSACTION ALREADY COMMITTED) ──
	metrics.RecordBillingWebhook(evt.Provider, evt.EventType, actions.ackStatus)
	s.executePostCommitActions(ctx, nowMs, actions)

	return billing_models.WebhookIngestAck{
		Version:   billing_models.ContractVersionV1,
		EventID:   evt.EventID,
		Provider:  evt.Provider,
		Status:    actions.ackStatus,
		AppliedAt: nowMs,
	}, nil
}

func (s *Service) applyMandateEventTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	nowMs int64,
	ibanBlacklisted bool,
	actions *webhookPostCommitActions,
) error {
	targetMandateStatus, ok := targetMandateStatusForEvent(evt.EventType)
	if !ok {
		actions.ackStatus = "ignored"
		return nil
	}

	existingMandate, errM := s.lookupMandateTx(ctx, tx, evt.Provider, firstNonEmpty(evt.MandateRefID, evt.ExternalRefID))
	if errM != nil {
		return errM
	}
	existingSub, errS := s.lookupSubscriptionByCandidatesTx(ctx, tx, evt.Provider, evt.ExternalRefID, evt.MandateRefID, evt.ParentRefID)
	if errS != nil {
		return errS
	}
	checkout, errC := s.lookupCheckoutByCandidatesTx(ctx, tx, evt.Provider, evt.CheckoutRefID, evt.ExternalRefID, evt.MandateRefID)
	if errC != nil {
		return errC
	}

	// Hard invariant: never activate a blacklisted IBAN or a revoked_chargeback subscription.
	if ibanBlacklisted && (evt.EventType == billing_models.EventMandateCreated || evt.EventType == billing_models.EventMandateActive) {
		numan_log.Warn(ctx).
			Str("provider", evt.Provider).
			Str("event_id", evt.EventID).
			Str("event_type", evt.EventType).
			Msg("billing_webhook_iban_blacklisted_rejected")
		actions.ackStatus = "ignored"
		return nil
	}

	if existingSub != nil && existingSub.Status == billing_models.SubStatusRevokedChargeback &&
		(evt.EventType == billing_models.EventMandateActive || evt.EventType == billing_models.EventMandateCreated) {
		numan_log.Warn(ctx).
			Str("provider", evt.Provider).
			Str("event_id", evt.EventID).
			Int64("subscription_id", existingSub.ID).
			Msg("billing_mandate_event_blocked_revoked_chargeback")
		actions.ackStatus = "ignored"
		return nil
	}

	mandateChanged := true
	if existingMandate != nil {
		outcome, transErr := CanTransitionMandate(existingMandate.Status, targetMandateStatus)
		if transErr != nil || outcome == TransitionNoOp {
			mandateChanged = false
		}
	}

	userID := resolveUserID(
		mandateUserID(existingMandate),
		subUserID(existingSub),
		checkoutUserID(checkout),
	)

	mandateRef := firstNonEmpty(evt.MandateRefID, evt.ExternalRefID)
	mandateRec := billing_models.MandateRecord{
		UserID:              userID,
		Provider:            evt.Provider,
		ExternalMandateRef:  mandateRef,
		ExternalCustomerRef: strings.TrimSpace(evt.CustomerRefID),
		MandateRUM:          strings.TrimSpace(evt.MandateRUM),
		Status:              targetMandateStatus,
		IBANHash:            strings.TrimSpace(evt.IBANHash),
		BankCountryCode:     strings.ToUpper(strings.TrimSpace(evt.BankCountryCode)),
	}
	if existingMandate != nil {
		mandateRec.SignedAtMs = existingMandate.SignedAtMs
		mandateRec.CancelledAtMs = existingMandate.CancelledAtMs
		if !mandateChanged {
			mandateRec.Status = existingMandate.Status
		}
	}
	if targetMandateStatus == billing_models.MandateStatusActive && mandateRec.SignedAtMs == 0 {
		mandateRec.SignedAtMs = evt.OccurredAtMs
	}
	if targetMandateStatus == billing_models.MandateStatusCancelled && mandateRec.CancelledAtMs == 0 {
		mandateRec.CancelledAtMs = evt.OccurredAtMs
	}

	var savedMandate billing_models.MandateRecord
	if mandateChanged || existingMandate == nil {
		var errUpd error
		savedMandate, errUpd = s.deps.UpsertMandateTx(ctx, tx, mandateRec)
		if errUpd != nil {
			return errUpd
		}
	} else {
		savedMandate = *existingMandate
	}

	// Ensure subscription exists if checkout is known and mandate is created/active.
	sub := existingSub
	if sub == nil && checkout != nil && (evt.EventType == billing_models.EventMandateCreated || evt.EventType == billing_models.EventMandateActive) {
		newSub, errNew := s.createSubscriptionFromCheckoutTx(ctx, tx, *checkout, &savedMandate.ID, billing_models.SubStatusPendingMandate, nowMs)
		if errNew != nil {
			return errNew
		}
		sub = &newSub
	}

	subChanged := false
	if sub != nil {
		// On mandate.active, link the activated mandate to the subscription without activating
		// entitlement before payment.settled confirms actual settlement (prevents unpaid access & double periods).
		if evt.EventType == billing_models.EventMandateActive && sub.MandateID == nil && savedMandate.ID > 0 {
			sub.MandateID = &savedMandate.ID
			if _, errLink := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, *sub); errLink != nil {
				return errLink
			}
			subChanged = true
		}

		// User-initiated end-of-period cancellation cancels the PSP mandate while preserving paid access
		// until current_period_end_ms; the resulting mandate.cancelled webhook MUST NOT suspend access early.
		if evt.EventType == billing_models.EventMandateCancelled && sub.Status == billing_models.SubStatusCancelledAtPeriodEnd {
			numan_log.Info(ctx).
				Str("provider", evt.Provider).
				Str("event_id", evt.EventID).
				Int64("subscription_id", sub.ID).
				Msg("billing_mandate_cancelled_preserved_cancel_at_period_end")
			return nil
		}

		targetSubStatus, hasTarget := TargetSubscriptionStatusForEvent(evt.EventType)
		if hasTarget {
			subOutcome, subErr := CanTransitionSubscription(sub.Status, targetSubStatus)
			if subErr != nil {
				// Terminal or illegal transition (e.g. revoked_chargeback -> active): safely ignore!
				numan_log.Warn(ctx).
					Str("provider", evt.Provider).
					Str("event_id", evt.EventID).
					Int64("subscription_id", sub.ID).
					Str("from_status", sub.Status).
					Str("to_status", targetSubStatus).
					Msg("billing_subscription_transition_ignored")
				if !mandateChanged {
					actions.ackStatus = "ignored"
				}
				return nil
			}
			if subOutcome == TransitionAllowed {
				sub.Status = targetSubStatus
				sub.MandateID = &savedMandate.ID
				switch targetSubStatus {
				case billing_models.SubStatusActive:
					if sub.CurrentPeriodStartMs == 0 || sub.CurrentPeriodEndMs <= nowMs {
						periodMs := resolvePlanPeriodMs(sub.PlanCode)
						sub.CurrentPeriodStartMs = nowMs
						sub.CurrentPeriodEndMs = nowMs + periodMs
					}
					sub.GraceUntilMs = 0
					sub.NextRetryAtMs = 0
					sub.RetryCount = 0
				case billing_models.SubStatusSuspended, billing_models.SubStatusExpired:
					sub.GraceUntilMs = 0
					sub.NextRetryAtMs = 0
				}
				updatedSub, errUpdSub := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, *sub)
				if errUpdSub != nil {
					return errUpdSub
				}
				subChanged = true
				s.queueEntitlementUpdate(updatedSub, evt.EventType, nowMs, actions)

				if evt.EventType == billing_models.EventMandateFailed && updatedSub.UserID != nil && *updatedSub.UserID > 0 {
					actions.notifications = append(actions.notifications, queuedBillingNotification{
						userID:     *updatedSub.UserID,
						eventType:  billingNotifTypeMandateFailed,
						resourceID: updatedSub.ID,
					})
					actions.emails = append(actions.emails, queuedBillingEmail{
						userID:   *updatedSub.UserID,
						template: billingEmailTemplateSuspended,
						subject:  "Ton abonnement Numan a été suspendu",
						data: map[string]any{
							"SubscriptionID": updatedSub.ID,
							"Reason":         firstNonEmpty(evt.FailureReason, "mandate_failed"),
						},
					})
				}
			}
		}
	}

	if !mandateChanged && !subChanged {
		actions.ackStatus = "ignored"
	}
	return nil
}

func (s *Service) applyPaymentEventTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	nowMs int64,
	ibanBlacklisted bool,
	actions *webhookPostCommitActions,
) error {
	targetPayStatus, ok := TargetPaymentStatusForEvent(evt.EventType)
	if !ok {
		actions.ackStatus = "ignored"
		return nil
	}

	existingPay, errP := s.lookupPaymentByRefTx(ctx, tx, evt.Provider, evt.ExternalRefID)
	if errP != nil {
		return errP
	}
	existingSub, errS := s.lookupSubscriptionByCandidatesTx(ctx, tx, evt.Provider, evt.ExternalRefID, evt.MandateRefID, evt.ParentRefID)
	if errS != nil {
		return errS
	}
	checkout, errC := s.lookupCheckoutByCandidatesTx(ctx, tx, evt.Provider, evt.CheckoutRefID, evt.ExternalRefID)
	if errC != nil {
		return errC
	}

	// Hard invariant: late payment.settled MUST NEVER reactivate a revoked_chargeback subscription.
	if evt.EventType == billing_models.EventPaymentSettled {
		if existingSub != nil && existingSub.Status == billing_models.SubStatusRevokedChargeback {
			numan_log.Warn(ctx).
				Str("provider", evt.Provider).
				Str("event_id", evt.EventID).
				Int64("subscription_id", existingSub.ID).
				Msg("billing_late_settlement_blocked_revoked_chargeback")
			actions.ackStatus = "ignored"
			return nil
		}
		if ibanBlacklisted {
			numan_log.Warn(ctx).
				Str("provider", evt.Provider).
				Str("event_id", evt.EventID).
				Msg("billing_webhook_iban_blacklisted_rejected")
			actions.ackStatus = "ignored"
			return nil
		}
	}

	// For payment.refunded webhooks, reconcile billing.refunds and derive whether the payment
	// transitions to partially_refunded vs refunded based on cumulative succeeded refund totals.
	var totalSucceededRefunds int64
	if evt.EventType == billing_models.EventPaymentRefunded && existingPay != nil {
		refundTarget, totSucc, errRefStatus := s.reconcileWebhookRefundTx(ctx, tx, evt, *existingPay)
		if errRefStatus != nil {
			return errRefStatus
		}
		targetPayStatus = refundTarget
		totalSucceededRefunds = totSucc
	}

	// Validate payment state machine transition if payment already exists.
	if existingPay != nil {
		payOutcome, payErr := CanTransitionPayment(existingPay.Status, targetPayStatus)
		if payErr != nil || payOutcome == TransitionNoOp {
			numan_log.Info(ctx).
				Str("provider", evt.Provider).
				Str("event_id", evt.EventID).
				Str("from_status", existingPay.Status).
				Str("to_status", targetPayStatus).
				Msg("billing_payment_transition_ignored")
			actions.ackStatus = "ignored"
			return nil
		}
	}

	payRec, errBuild := s.buildPaymentRecordForEvent(ctx, evt, existingPay, existingSub, checkout, targetPayStatus, nowMs)
	if errBuild != nil {
		return errBuild
	}
	savedPay, errUpdPay := s.deps.UpsertPaymentTx(ctx, tx, payRec)
	if errUpdPay != nil {
		return errUpdPay
	}

	switch evt.EventType {
	case billing_models.EventPaymentPending:
		// Pending settlement recorded; entitlement is NOT granted until settled.
		return nil

	case billing_models.EventPaymentSettled:
		return s.handlePaymentSettledTx(ctx, tx, evt, savedPay, existingSub, checkout, nowMs, actions)

	case billing_models.EventPaymentFailedRecover:
		return s.handlePaymentFailedRecoverableTx(ctx, tx, evt, savedPay, existingSub, nowMs, actions)

	case billing_models.EventPaymentFailedPermanent:
		return s.handlePaymentFailedPermanentTx(ctx, tx, evt, savedPay, existingSub, nowMs, actions)

	case billing_models.EventPaymentRefunded:
		return s.handlePaymentRefundedTx(ctx, tx, evt, savedPay, existingSub, totalSucceededRefunds, nowMs, actions)

	case billing_models.EventPaymentChargeback:
		return s.handlePaymentChargebackTx(ctx, tx, evt, savedPay, existingSub, nowMs, actions)

	default:
		actions.ackStatus = "ignored"
		return nil
	}
}

func (s *Service) handlePaymentSettledTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	savedPay billing_models.PaymentRecord,
	existingSub *billing_models.SubscriptionRecord,
	checkout *billing_models.CheckoutRecord,
	nowMs int64,
	actions *webhookPostCommitActions,
) error {
	settledAtMs := savedPay.SettledAtMs
	if settledAtMs <= 0 {
		settledAtMs = nowMs
	}

	// NL-6 Gate #2 obligatoire (verrou FOR UPDATE dans la transaction PostgreSQL) :
	// Même si Gate #1 a été passé lors du checkout, un webhook ne doit JAMAIS activer
	// un abonnement/entitlement si l'évaluation anti-ban-evasion du compte n'est pas `approved` (1).
	targetUserIDPtr := resolveUserID(savedPay.UserID, subUserID(existingSub), checkoutUserID(checkout))
	if targetUserIDPtr != nil && *targetUserIDPtr > 0 && s.deps.GetSignupRiskStatusForUpdateTx != nil {
		targetUserID := *targetUserIDPtr
		riskStatus, errRisk := s.deps.GetSignupRiskStatusForUpdateTx(ctx, tx, targetUserID)
		if errRisk != nil {
			return errRisk
		}
		if riskStatus != variables.SignupRiskStatusApproved {
			numan_log.Warn(ctx).
				Str("provider", evt.Provider).
				Str("event_id", evt.EventID).
				TargetUserID(targetUserID).
				Int("signup_risk_status", riskStatus).
				Msg("billing_webhook_entitlement_blocked_signup_risk_not_approved")
			actions.ackStatus = "blocked_signup_risk"
			return nil
		}
	}

	// If the settled webhook carries a MandateRefID (e.g. Mollie customerId:mandateId),
	// upsert the active mandate so future recurring renewals and cancellations correlate cleanly.
	var settledMandateID *int64
	if strings.TrimSpace(evt.MandateRefID) != "" {
		mndRec, errMnd := s.deps.UpsertMandateTx(ctx, tx, billing_models.MandateRecord{
			UserID:              resolveUserID(savedPay.UserID, subUserID(existingSub), checkoutUserID(checkout)),
			Provider:            evt.Provider,
			ExternalMandateRef:  strings.TrimSpace(evt.MandateRefID),
			ExternalCustomerRef: strings.TrimSpace(evt.CustomerRefID),
			MandateRUM:          strings.TrimSpace(evt.MandateRUM),
			Status:              billing_models.MandateStatusActive,
			IBANHash:            strings.TrimSpace(evt.IBANHash),
			BankCountryCode:     strings.ToUpper(strings.TrimSpace(evt.BankCountryCode)),
			SignedAtMs:          settledAtMs,
		})
		if errMnd != nil {
			return errMnd
		}
		mid := mndRec.ID
		settledMandateID = &mid
	}

	sub := existingSub
	if sub == nil && checkout != nil {
		newSub, errNew := s.createSubscriptionFromCheckoutTx(ctx, tx, *checkout, settledMandateID, billing_models.SubStatusPendingMandate, nowMs)
		if errNew != nil {
			return errNew
		}
		sub = &newSub
	}
	if sub != nil && sub.MandateID == nil && settledMandateID != nil {
		sub.MandateID = settledMandateID
	}

	var (
		updatedSub        *billing_models.SubscriptionRecord
		isInitialCheckout = checkout != nil && checkout.Status != "completed"
	)
	if sub != nil {
		subOutcome, subErr := CanTransitionSubscription(sub.Status, billing_models.SubStatusActive)
		if subErr != nil {
			// Terminal subscription (revoked_chargeback / expired): MUST NEVER reactivate!
			numan_log.Warn(ctx).
				Str("provider", evt.Provider).
				Str("event_id", evt.EventID).
				Int64("subscription_id", sub.ID).
				Str("status", sub.Status).
				Msg("billing_settlement_blocked_terminal_subscription")
			actions.ackStatus = "ignored"
			return nil
		}

		// Transition allowed OR renewal keep-active on already-active subscription.
		if subOutcome == TransitionAllowed || sub.Status == billing_models.SubStatusActive {
			periodMs := resolvePlanPeriodMs(sub.PlanCode)
			if !isInitialCheckout && sub.Status == billing_models.SubStatusActive && sub.CurrentPeriodEndMs > settledAtMs {
				// Recurring renewal settled slightly ahead of period end: extend seamlessly from current period end.
				sub.CurrentPeriodStartMs = sub.CurrentPeriodEndMs
				sub.CurrentPeriodEndMs = sub.CurrentPeriodEndMs + periodMs
			} else {
				sub.CurrentPeriodStartMs = settledAtMs
				sub.CurrentPeriodEndMs = settledAtMs + periodMs
			}
			// If the user explicitly opted out of automatic renewal at checkout (BILLING_ALLOW_AUTO_RENEW_TOGGLE=true),
			// activate paid access for the paid period while immediately marking cancel_at_period_end=true.
			if isInitialCheckout && checkout != nil && checkout.DisableAutoRenew {
				sub.Status = billing_models.SubStatusCancelledAtPeriodEnd
				sub.CancelAtPeriodEnd = true
				sub.CancelledAtMs = nowMs
			} else {
				sub.Status = billing_models.SubStatusActive
			}
			sub.GraceUntilMs = 0
			sub.NextRetryAtMs = 0
			sub.RetryCount = 0

			persistedSub, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, *sub)
			if errUpd != nil {
				return errUpd
			}
			updatedSub = &persistedSub

			// Ensure payment is linked to subscription_id if created in this tx.
			if savedPay.SubscriptionID == nil {
				sid := persistedSub.ID
				savedPay.SubscriptionID = &sid
				if _, errLink := s.deps.UpsertPaymentTx(ctx, tx, savedPay); errLink != nil {
					return errLink
				}
			}

			s.queueEntitlementUpdate(persistedSub, evt.EventType, nowMs, actions)
		}
	}

	// Record authoritative settlement bank-country evidence (EU Reg 282/2011 Art. 24b audit trail)
	// and flag any jurisdiction discrepancy between checkout tax country and settled bank country.
	settledBankCountry := strings.ToUpper(strings.TrimSpace(evt.BankCountryCode))
	if settledBankCountry != "" && savedPay.ID > 0 {
		if checkout != nil && checkout.TaxCountryCode != "" && !strings.EqualFold(checkout.TaxCountryCode, settledBankCountry) {
			numan_log.Warn(ctx).
				Str("provider", evt.Provider).
				Str("event_id", evt.EventID).
				Int64("payment_id", savedPay.ID).
				Str("checkout_tax_country", checkout.TaxCountryCode).
				Str("settled_bank_country", settledBankCountry).
				Msg("billing_vat_country_bank_mismatch_at_settlement")
		}
		payID := savedPay.ID
		var chkID *int64
		if checkout != nil {
			cid := checkout.ID
			chkID = &cid
		}
		settlementProof := billing_models.VATCountryProofRecord{
			UserID:              savedPay.UserID,
			CheckoutID:          chkID,
			PaymentID:           &payID,
			IPCountryCode:       firstNonEmpty(savedPay.TaxCountryCode, settledBankCountry),
			BankCountryCode:     settledBankCountry,
			ResolvedCountryCode: firstNonEmpty(savedPay.TaxCountryCode, settledBankCountry),
			DecisionPolicy:      "settlement_bank_country_recorded",
			EvidenceHash:        computeEvidenceHash(firstNonEmpty(savedPay.TaxCountryCode, settledBankCountry), settledBankCountry, "settlement_bank", settledBankCountry),
			RetentionUntilMs:    variables.BillingStatutoryRetentionUntilMs(time.UnixMilli(nowMs).UTC()),
		}
		if _, errProof := s.deps.InsertVATProofTx(ctx, tx, settlementProof); errProof != nil {
			return errProof
		}
	}

	// Mark checkout completed and fulfill linked commerce order if present.
	if checkout != nil {
		if errUpdChk := s.deps.UpdateCheckoutExternalTx(
			ctx,
			tx,
			checkout.ID,
			checkout.Provider,
			"completed",
			checkout.ExternalSessionID,
			checkout.ExternalRefID,
			checkout.RedirectURL,
			checkout.ExpiresAtMs,
			checkout.ConsentID,
		); errUpdChk != nil {
			return errUpdChk
		}
		if s.deps.UpdateOrderStatusByCheckoutTx != nil {
			payID := savedPay.ID
			if errOrd := s.deps.UpdateOrderStatusByCheckoutTx(ctx, tx, checkout.ID, &payID, billing_models.OrderStatusFulfilled, settledAtMs); errOrd != nil {
				return errOrd
			}
		}
	}

	// Issue gap-free immutable invoice (FAC-YYYY-XXXXXX) if not already issued for this payment.
	existingInv, errInvLookup := s.deps.GetInvoiceByPaymentIDTx(ctx, tx, savedPay.ID)
	if errInvLookup != nil && !isNotFoundAppError(errInvLookup) {
		return errInvLookup
	}
	if existingInv == nil {
		var (
			subID         *int64
			periodStartMs int64
			periodEndMs   int64
			lineDesc      = defaultInvoiceLineDescription
			ossApplied    bool
			franchiseApp  bool
		)
		if updatedSub != nil {
			sid := updatedSub.ID
			subID = &sid
			periodStartMs = updatedSub.CurrentPeriodStartMs
			periodEndMs = updatedSub.CurrentPeriodEndMs
			if plan, errPlan := LookupPlan(updatedSub.PlanCode); errPlan == nil {
				lineDesc = plan.Description
			}
		} else if existingSub != nil {
			sid := existingSub.ID
			subID = &sid
			periodStartMs = existingSub.CurrentPeriodStartMs
			periodEndMs = existingSub.CurrentPeriodEndMs
			if plan, errPlan := LookupPlan(existingSub.PlanCode); errPlan == nil {
				lineDesc = plan.Description
			}
		}
		if checkout != nil {
			ossApplied = checkout.OSSApplied
			if plan, errPlan := LookupPlan(checkout.PlanCode); errPlan == nil && lineDesc == defaultInvoiceLineDescription {
				lineDesc = plan.Description
			}
		} else if updatedSub != nil {
			ossApplied = updatedSub.OSSApplied
		} else if existingSub != nil {
			ossApplied = existingSub.OSSApplied
		}
		// Fallback inference for legacy subscriptions created before oss_applied was persisted on billing.subscriptions:
		// any non-FR EU destination-VAT payment with positive VAT rate is an EU OSS supply.
		if !ossApplied && savedPay.VATRateBps > 0 && savedPay.TaxCountryCode != "" && savedPay.TaxCountryCode != "FR" && IsEUMemberState(savedPay.TaxCountryCode) {
			ossApplied = true
		}
		if !ossApplied && savedPay.VATRateBps == 0 && (savedPay.TaxCountryCode == "FR" || IsEUMemberState(savedPay.TaxCountryCode)) {
			franchiseApp = true
		}

		inv, pdfBytes, errIssue := s.invoices.IssueInvoiceTx(ctx, tx, IssueInvoiceParams{
			UserID:               savedPay.UserID,
			PaymentID:            savedPay.ID,
			SubscriptionID:       subID,
			Provider:             savedPay.Provider,
			ExternalRefID:        savedPay.ExternalPaymentRef,
			LineDescription:      lineDesc,
			Currency:             savedPay.Currency,
			NetAmountMinor:       savedPay.NetAmountMinor,
			VATAmountMinor:       savedPay.VATAmountMinor,
			GrossAmountMinor:     savedPay.GrossAmountMinor,
			VATRateBps:           savedPay.VATRateBps,
			FXRateMicros:         savedPay.FXRateMicros,
			EURNetAmountMinor:    savedPay.EURNetAmountMinor,
			CustomerCountryCode:  firstNonEmpty(savedPay.TaxCountryCode, "FR"),
			OSSApplied:           ossApplied,
			FranchiseApplied:     franchiseApp,
			LegalMention:         deriveLegalMentionForTax(ossApplied, franchiseApp, firstNonEmpty(savedPay.TaxCountryCode, "FR"), savedPay.VATRateBps),
			ServicePeriodStartMs: periodStartMs,
			ServicePeriodEndMs:   periodEndMs,
			IssuedAtMs:           nowMs,
			SettledAtMs:          settledAtMs,
		})
		if errIssue != nil {
			return errIssue
		}
		invCopy := inv
		actions.invoiceToArchive = &invCopy
		actions.invoicePDFBytes = pdfBytes

		// Queue hot-swappable activation / renewal confirmation email with invoice reference & link.
		if savedPay.UserID != nil && *savedPay.UserID > 0 {
			flags := variables.GetBillingFeatureFlags()
			invoiceURL := buildInvoiceURL(flags.AppBaseURL, inv.ID)
			settingsURL := buildBillingSettingsURL(flags.AppBaseURL)
			planLabel := lineDesc
			autoRenew := false
			if updatedSub != nil {
				planLabel = humanizePlanCodeFR(updatedSub.PlanCode)
				autoRenew = updatedSub.Mode == billing_models.ModeRecurring && !updatedSub.CancelAtPeriodEnd
			}
			emailData := map[string]any{
				"PlanLabel":      planLabel,
				"InvoiceNumber":  inv.InvoiceNumber,
				"InvoiceID":      inv.ID,
				"InvoiceURL":     invoiceURL,
				"SettingsURL":    settingsURL,
				"GrossFormatted": formatMinorForEmail(inv.GrossAmountMinor, inv.Currency),
				"PeriodEndUTC":   time.UnixMilli(periodEndMs).UTC().Format("02/01/2006"),
				"AutoRenew":      autoRenew,
			}
			if isInitialCheckout && flags.EmailSubscriptionActivated {
				actions.emails = append(actions.emails, queuedBillingEmail{
					userID:   *savedPay.UserID,
					template: billingEmailTemplateActivated,
					subject:  "Ton abonnement Numan est actif — Facture " + inv.InvoiceNumber,
					data:     emailData,
				})
			} else if !isInitialCheckout && flags.EmailRenewalSucceeded {
				actions.emails = append(actions.emails, queuedBillingEmail{
					userID:   *savedPay.UserID,
					template: billingEmailTemplateRenewed,
					subject:  "Ton abonnement Numan a été renouvelé — Facture " + inv.InvoiceNumber,
					data:     emailData,
				})
			}
		}
	}

	return nil
}

func (s *Service) handlePaymentFailedRecoverableTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	savedPay billing_models.PaymentRecord,
	existingSub *billing_models.SubscriptionRecord,
	nowMs int64,
	actions *webhookPostCommitActions,
) error {
	if existingSub == nil {
		return nil
	}

	subOutcome, subErr := CanTransitionSubscription(existingSub.Status, billing_models.SubStatusGracePeriod)
	if subErr != nil {
		return nil
	}
	if subOutcome != TransitionAllowed && subOutcome != TransitionNoOp {
		return nil
	}

	graceHours, _, retryHours := variables.GetBillingRetryPolicy()
	if graceHours <= 0 {
		graceHours = 72
	}
	if retryHours <= 0 {
		retryHours = 24
	}

	existingSub.Status = billing_models.SubStatusGracePeriod
	if existingSub.GraceUntilMs <= nowMs {
		existingSub.GraceUntilMs = nowMs + (time.Duration(graceHours) * time.Hour).Milliseconds()
	}
	existingSub.NextRetryAtMs = nowMs + (time.Duration(retryHours) * time.Hour).Milliseconds()

	updatedSub, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, *existingSub)
	if errUpd != nil {
		return errUpd
	}

	s.queueEntitlementUpdate(updatedSub, evt.EventType, nowMs, actions)

	if updatedSub.UserID != nil && *updatedSub.UserID > 0 {
		actions.notifications = append(actions.notifications, queuedBillingNotification{
			userID:     *updatedSub.UserID,
			eventType:  billingNotifTypeGracePeriod,
			resourceID: updatedSub.ID,
		})
		actions.emails = append(actions.emails, queuedBillingEmail{
			userID:   *updatedSub.UserID,
			template: billingEmailTemplateGracePeriod,
			subject:  "Action requise : échec temporaire de ton paiement Numan",
			data: map[string]any{
				"SubscriptionID": updatedSub.ID,
				"PaymentID":      savedPay.ID,
				"GraceUntilUTC":  time.UnixMilli(updatedSub.GraceUntilMs).UTC().Format(time.RFC3339),
				"NextRetryUTC":   time.UnixMilli(updatedSub.NextRetryAtMs).UTC().Format(time.RFC3339),
				"FailureReason":  firstNonEmpty(evt.FailureReason, "insufficient_funds"),
			},
		})
	}
	return nil
}

func (s *Service) handlePaymentFailedPermanentTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	savedPay billing_models.PaymentRecord,
	existingSub *billing_models.SubscriptionRecord,
	nowMs int64,
	actions *webhookPostCommitActions,
) error {
	if existingSub == nil {
		return nil
	}

	subOutcome, subErr := CanTransitionSubscription(existingSub.Status, billing_models.SubStatusSuspended)
	if subErr != nil || subOutcome != TransitionAllowed {
		return nil
	}

	existingSub.Status = billing_models.SubStatusSuspended
	existingSub.GraceUntilMs = 0
	existingSub.NextRetryAtMs = 0

	updatedSub, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, *existingSub)
	if errUpd != nil {
		return errUpd
	}

	s.queueEntitlementUpdate(updatedSub, evt.EventType, nowMs, actions)

	if updatedSub.UserID != nil && *updatedSub.UserID > 0 {
		actions.notifications = append(actions.notifications, queuedBillingNotification{
			userID:     *updatedSub.UserID,
			eventType:  billingNotifTypeSuspended,
			resourceID: updatedSub.ID,
		})
		actions.emails = append(actions.emails, queuedBillingEmail{
			userID:   *updatedSub.UserID,
			template: billingEmailTemplateSuspended,
			subject:  "Ton abonnement Numan a été suspendu",
			data: map[string]any{
				"SubscriptionID": updatedSub.ID,
				"PaymentID":      savedPay.ID,
				"Reason":         firstNonEmpty(evt.FailureReason, "payment_failed_permanent"),
			},
		})
	}
	return nil
}

func (s *Service) handlePaymentRefundedTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	savedPay billing_models.PaymentRecord,
	existingSub *billing_models.SubscriptionRecord,
	totalSucceededRefunds int64,
	nowMs int64,
	actions *webhookPostCommitActions,
) error {
	// If the payment is now fully refunded, immediately revoke the active subscription entitlement
	// so the refunded user does not retain paid access or remain on auto-renewal.
	if savedPay.Status == billing_models.PayStatusRefunded && existingSub != nil && !IsSubscriptionTerminal(existingSub.Status) {
		outcome, errTrans := CanTransitionSubscription(existingSub.Status, billing_models.SubStatusExpired)
		if errTrans == nil && outcome == TransitionAllowed {
			existingSub.Status = billing_models.SubStatusExpired
			existingSub.CancelAtPeriodEnd = false
			existingSub.CancelledAtMs = nowMs
			existingSub.CurrentPeriodEndMs = nowMs
			existingSub.GraceUntilMs = 0
			existingSub.NextRetryAtMs = 0
			updatedSub, errUpdSub := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, *existingSub)
			if errUpdSub != nil {
				return errUpdSub
			}
			s.queueEntitlementUpdate(updatedSub, evt.EventType, nowMs, actions)
		}
	}

	// Sync linked commerce order status with partial or full refund state.
	if s.deps.UpdateOrderStatusByPaymentTx != nil {
		orderStatus := billing_models.OrderStatusPartiallyRefunded
		if savedPay.Status == billing_models.PayStatusRefunded {
			orderStatus = billing_models.OrderStatusRefunded
		}
		if errOrd := s.deps.UpdateOrderStatusByPaymentTx(ctx, tx, savedPay.ID, orderStatus); errOrd != nil {
			return errOrd
		}
	}

	inv, errInv := s.deps.GetInvoiceByPaymentIDTx(ctx, tx, savedPay.ID)
	if errInv != nil {
		if isNotFoundAppError(errInv) {
			return nil
		}
		return errInv
	}
	if inv == nil {
		return nil
	}

	alreadyCredited, errCred := s.deps.SumCreditedAmountByInvoiceTx(ctx, tx, inv.ID)
	if errCred != nil {
		return errCred
	}
	remainingCreditable, errSub := SafeSubInt64(inv.GrossAmountMinor, alreadyCredited)
	if errSub != nil {
		return errSub
	}
	if remainingCreditable <= 0 {
		numan_log.Info(ctx).
			Int64("original_invoice_id", inv.ID).
			Str("event_id", evt.EventID).
			Msg("billing_invoice_already_fully_credited")
		return nil
	}

	// Derive credit note delta idempotently from authoritative cumulative succeeded refunds
	// so replayed or reconciled partial-refund webhooks NEVER emit duplicate immutable credit notes.
	var creditGross int64
	if totalSucceededRefunds > 0 {
		delta, errDelta := SafeSubInt64(totalSucceededRefunds, alreadyCredited)
		if errDelta != nil {
			return errDelta
		}
		if delta <= 0 {
			numan_log.Info(ctx).
				Int64("original_invoice_id", inv.ID).
				Str("event_id", evt.EventID).
				Int64("total_succeeded_refunds", totalSucceededRefunds).
				Int64("already_credited", alreadyCredited).
				Msg("billing_refund_credit_note_already_matches_succeeded_total")
			return nil
		}
		creditGross = delta
	} else {
		creditGross = evt.AmountMinor
		if creditGross <= 0 {
			creditGross = remainingCreditable
		}
	}
	if creditGross > remainingCreditable {
		creditGross = remainingCreditable
	}

	reason := firstNonEmpty(evt.FailureReason, "Payment refunded")
	payID := savedPay.ID
	cn, cnPDF, errCN := s.invoices.IssuePartialCreditNoteTx(ctx, tx, *inv, &payID, creditGross, reason, nowMs)
	if errCN != nil {
		return errCN
	}
	cnCopy := cn
	actions.creditNoteToArchive = &cnCopy
	actions.creditNotePDFBytes = cnPDF
	return nil
}

func (s *Service) handlePaymentChargebackTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	savedPay billing_models.PaymentRecord,
	existingSub *billing_models.SubscriptionRecord,
	nowMs int64,
	actions *webhookPostCommitActions,
) error {
	retentionUntilMs, errRet := SafeAddInt64(nowMs, variables.BillingStatutoryRetentionDuration.Milliseconds())
	if errRet != nil {
		return errRet
	}

	// 1. Blacklist salted IBAN hash if available on event, payment, or linked mandate.
	ibanHash := firstNonEmpty(evt.IBANHash, savedPay.IBANHash)
	if ibanHash == "" && existingSub != nil && existingSub.MandateID != nil && *existingSub.MandateID > 0 {
		if mnd, errMnd := s.deps.GetMandateByID(ctx, *existingSub.MandateID); errMnd == nil && mnd != nil {
			ibanHash = strings.TrimSpace(mnd.IBANHash)
		}
	}
	if ibanHash != "" {
		payID := savedPay.ID
		userID := resolveUserID(savedPay.UserID, subUserID(existingSub))
		if errBL := s.deps.BlacklistIBANTx(
			ctx,
			tx,
			ibanHash,
			firstNonEmpty(evt.FailureReason, "payment_chargeback"),
			&payID,
			userID,
			retentionUntilMs,
		); errBL != nil {
			return errBL
		}
	}

	// 2. Immediately revoke entitlement (terminal revoked_chargeback).
	if existingSub != nil {
		subOutcome, subErr := CanTransitionSubscription(existingSub.Status, billing_models.SubStatusRevokedChargeback)
		if subErr == nil && subOutcome == TransitionAllowed {
			existingSub.Status = billing_models.SubStatusRevokedChargeback
			existingSub.GraceUntilMs = 0
			existingSub.NextRetryAtMs = 0
			existingSub.CancelAtPeriodEnd = false
			existingSub.CancelledAtMs = nowMs

			updatedSub, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, *existingSub)
			if errUpd != nil {
				return errUpd
			}

			s.queueEntitlementUpdate(updatedSub, evt.EventType, nowMs, actions)

			if updatedSub.UserID != nil && *updatedSub.UserID > 0 {
				actions.notifications = append(actions.notifications, queuedBillingNotification{
					userID:     *updatedSub.UserID,
					eventType:  billingNotifTypeChargeback,
					resourceID: updatedSub.ID,
				})
				actions.emails = append(actions.emails, queuedBillingEmail{
					userID:   *updatedSub.UserID,
					template: billingEmailTemplateChargeback,
					subject:  "Accès Numan révoqué suite à un rejet bancaire (chargeback)",
					data: map[string]any{
						"SubscriptionID": updatedSub.ID,
						"PaymentID":      savedPay.ID,
						"Reason":         firstNonEmpty(evt.FailureReason, "chargeback"),
					},
				})
			}
		}
	}

	// 3. Issue linked immutable credit note (AVO-YYYY-XXXXXX) for any remaining uncredited balance.
	inv, errInv := s.deps.GetInvoiceByPaymentIDTx(ctx, tx, savedPay.ID)
	if errInv != nil && !isNotFoundAppError(errInv) {
		return errInv
	}
	if inv != nil {
		alreadyCredited, errCred := s.deps.SumCreditedAmountByInvoiceTx(ctx, tx, inv.ID)
		if errCred != nil {
			return errCred
		}
		remainingCreditable, errSub := SafeSubInt64(inv.GrossAmountMinor, alreadyCredited)
		if errSub != nil {
			return errSub
		}
		if remainingCreditable <= 0 {
			numan_log.Info(ctx).
				Int64("original_invoice_id", inv.ID).
				Str("event_id", evt.EventID).
				Msg("billing_credit_note_already_issued")
		} else {
			payID := savedPay.ID
			reason := firstNonEmpty(evt.FailureReason, "Chargeback reversal")
			cn, cnPDF, errCN := s.invoices.IssuePartialCreditNoteTx(ctx, tx, *inv, &payID, remainingCreditable, reason, nowMs)
			if errCN != nil {
				return errCN
			}
			cnCopy := cn
			actions.creditNoteToArchive = &cnCopy
			actions.creditNotePDFBytes = cnPDF
		}
	}

	if s.deps.UpdateOrderStatusByPaymentTx != nil {
		if errOrd := s.deps.UpdateOrderStatusByPaymentTx(ctx, tx, savedPay.ID, billing_models.OrderStatusRefunded); errOrd != nil {
			return errOrd
		}
	}

	// Queue post-commit permanent account hard-ban when BILLING_CHARGEBACK_AUTO_BAN_ENABLED=true.
	if flags := variables.GetBillingFeatureFlags(); flags.ChargebackAutoBanEnabled {
		if targetUID := resolveUserID(savedPay.UserID, subUserID(existingSub)); targetUID != nil && *targetUID > 0 {
			actions.chargebackBan = &queuedChargebackBan{
				userID:    *targetUID,
				paymentID: savedPay.ID,
				reason:    firstNonEmpty(evt.FailureReason, "SEPA/card payment chargeback abuse"),
			}
		}
	}

	return nil
}

func (s *Service) executePostCommitActions(ctx context.Context, nowMs int64, actions webhookPostCommitActions) {
	if actions.entitlementToPush != nil && actions.entitlementToPush.UserID > 0 {
		s.publishEntitlementAndWS(ctx, *actions.entitlementToPush, actions.entitlementReason, nowMs)
	}
	if actions.chargebackBan != nil && actions.chargebackBan.userID > 0 && s.deps.HardBanUserOnChargeback != nil {
		if errBan := s.deps.HardBanUserOnChargeback(ctx, actions.chargebackBan.userID, actions.chargebackBan.reason, actions.chargebackBan.paymentID); errBan != nil {
			numan_log.Error(ctx).
				Err(errBan).
				TargetUserID(actions.chargebackBan.userID).
				Int64("payment_id", actions.chargebackBan.paymentID).
				Msg("billing_chargeback_auto_hard_ban_failed")
		} else {
			numan_log.Warn(ctx).
				TargetUserID(actions.chargebackBan.userID).
				Int64("payment_id", actions.chargebackBan.paymentID).
				Str("reason", actions.chargebackBan.reason).
				Msg("billing_chargeback_auto_hard_ban_executed")
		}
	}
	if actions.invoiceToArchive != nil && len(actions.invoicePDFBytes) > 0 {
		if errArch := s.invoices.ArchiveInvoicePDF(ctx, *actions.invoiceToArchive, actions.invoicePDFBytes); errArch != nil {
			numan_log.Warn(ctx).
				Err(errArch).
				Dep(numan_log.DepMinIO).
				Str("invoice_number", actions.invoiceToArchive.InvoiceNumber).
				Msg("billing_post_commit_invoice_archive_deferred")
		}
	}
	if actions.creditNoteToArchive != nil && len(actions.creditNotePDFBytes) > 0 {
		if errArch := s.invoices.ArchiveCreditNotePDF(ctx, *actions.creditNoteToArchive, actions.creditNotePDFBytes); errArch != nil {
			numan_log.Warn(ctx).
				Err(errArch).
				Dep(numan_log.DepMinIO).
				Str("credit_note_number", actions.creditNoteToArchive.CreditNoteNumber).
				Msg("billing_post_commit_credit_note_archive_deferred")
		}
	}
	for _, n := range actions.notifications {
		if n.userID <= 0 {
			continue
		}
		if errNotif := s.deps.SendNotification(ctx, n.userID, billingSystemActorUserID, n.eventType, n.resourceID); errNotif != nil {
			numan_log.Warn(ctx).
				Err(errNotif).
				TargetUserID(n.userID).
				Str("event_type", n.eventType).
				Msg("billing_post_commit_notification_failed")
		}
	}
	for _, m := range actions.emails {
		if m.userID <= 0 {
			continue
		}
		addr, errLookup := s.deps.LookupUserEmail(ctx, m.userID)
		if errLookup != nil || strings.TrimSpace(addr) == "" {
			continue
		}
		if errMail := s.deps.SendEmail(ctx, addr, m.template, m.subject, m.data); errMail != nil {
			numan_log.Warn(ctx).
				Err(errMail).
				Dep(numan_log.DepSMTP).
				TargetUserID(m.userID).
				Str("template", m.template).
				Msg("billing_post_commit_email_failed")
		}
	}
}

func (s *Service) queueEntitlementUpdate(sub billing_models.SubscriptionRecord, reason string, nowMs int64, actions *webhookPostCommitActions) {
	if sub.UserID == nil || *sub.UserID <= 0 {
		return
	}
	view := DeriveEntitlement(sub, nowMs)
	actions.entitlementToPush = &view
	actions.entitlementReason = reason
}

func (s *Service) publishEntitlementAndWS(ctx context.Context, view billing_models.EntitlementView, reason string, nowMs int64) {
	if view.UserID <= 0 {
		return
	}
	newVer, errCache := s.deps.PublishEntitlementUpdate(ctx, view)
	if errCache != nil {
		numan_log.Warn(ctx).
			Err(errCache).
			Dep(numan_log.DepRedis).
			TargetUserID(view.UserID).
			Msg("billing_entitlement_cache_publish_failed")
	} else if newVer > 0 {
		view.CacheVersion = newVer
	}

	wsPayload := billing_models.EntitlementEventPayload{
		UserID:       view.UserID,
		Tier:         view.Tier,
		Status:       view.Status,
		ValidUntilMs: view.ValidUntilMs,
		CacheVersion: view.CacheVersion,
		Reason:       reason,
		OccurredAtMs: nowMs,
	}
	if errWS := s.deps.PublishRealtimeEvent(ctx, variables.NotificationBillingEntitlementUpdated, wsPayload, []int64{view.UserID}); errWS != nil {
		numan_log.Warn(ctx).
			Err(errWS).
			Dep(numan_log.DepWebSocket).
			TargetUserID(view.UserID).
			Msg("billing_entitlement_ws_broadcast_failed")
	}
}

// ============================================================================
// 3. USER READS, CANCELLATION & INVOICE DOWNLOADS
// ============================================================================

// GetEntitlement resolves a user's entitlement via L1 Redis -> L2 Mongo -> L3 PostgreSQL.
func (s *Service) GetEntitlement(ctx context.Context, userID int64) (billing_models.EntitlementView, error) {
	if userID <= 0 {
		return billing_models.EntitlementView{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	return s.deps.GetEntitlementCache(ctx, userID)
}

// GetSubscription returns the authenticated user's latest authoritative subscription record.
func (s *Service) GetSubscription(ctx context.Context, userID int64) (billing_models.SubscriptionRecord, error) {
	if userID <= 0 {
		return billing_models.SubscriptionRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	sub, err := s.deps.GetUserSubscription(ctx, userID)
	if err != nil {
		return billing_models.SubscriptionRecord{}, err
	}
	if sub == nil {
		return billing_models.SubscriptionRecord{}, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "Subscription not found.", nil)
	}
	return *sub, nil
}

// CancelSubscription cancels a user's subscription by routing the mandate cancellation strictly to the
// subscription's ORIGINAL provider. When Immediate is false, access is preserved until current_period_end_ms.
func (s *Service) CancelSubscription(
	ctx context.Context,
	userID int64,
	userEmail string,
	req billing_models.CancelSubscriptionRequest,
) (billing_models.CancelSubscriptionResponse, error) {
	if userID <= 0 {
		return billing_models.CancelSubscriptionResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	if err := req.Validate(); err != nil {
		return billing_models.CancelSubscriptionResponse{}, err
	}

	sub, err := s.deps.GetSubscriptionByID(ctx, req.SubscriptionID)
	if err != nil {
		return billing_models.CancelSubscriptionResponse{}, err
	}
	if sub == nil {
		return billing_models.CancelSubscriptionResponse{}, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "Subscription not found.", nil)
	}
	if sub.UserID == nil || *sub.UserID != userID {
		return billing_models.CancelSubscriptionResponse{}, numan_error.NewForbidden(numan_error.CodeForbidden, "You do not own this subscription.", nil)
	}

	if IsSubscriptionTerminal(sub.Status) {
		return billing_models.CancelSubscriptionResponse{}, numan_error.NewConflict(
			numan_error.CodeBillingInvalidTransition,
			"Subscription is already in a terminal state.",
			nil,
		)
	}

	targetStatus := billing_models.SubStatusCancelledAtPeriodEnd
	if req.Immediate {
		targetStatus = billing_models.SubStatusExpired
	}

	outcome, errTrans := CanTransitionSubscription(sub.Status, targetStatus)
	if errTrans != nil {
		return billing_models.CancelSubscriptionResponse{}, errTrans
	}
	if outcome == TransitionNoOp && !req.Immediate {
		return billing_models.CancelSubscriptionResponse{
			SubscriptionID:     sub.ID,
			Status:             sub.Status,
			CancelAtPeriodEnd:  sub.CancelAtPeriodEnd,
			CurrentPeriodEndMs: sub.CurrentPeriodEndMs,
			CancelledAtMs:      sub.CancelledAtMs,
		}, nil
	}

	// Route mandate cancellation to the subscription's ORIGINAL provider (never the currently active provider!).
	var cancelledMandate *billing_models.MandateRecord
	if sub.MandateID != nil && *sub.MandateID > 0 {
		mnd, errMnd := s.deps.GetMandateByID(ctx, *sub.MandateID)
		if errMnd != nil && !isNotFoundAppError(errMnd) {
			return billing_models.CancelSubscriptionResponse{}, errMnd
		}
		if mnd != nil && strings.TrimSpace(mnd.ExternalMandateRef) != "" && mnd.Status != billing_models.MandateStatusCancelled {
			if s.deps.PaymentClient == nil {
				return billing_models.CancelSubscriptionResponse{}, numan_error.NewAppError(
					http.StatusBadGateway,
					numan_error.CodeBillingPaymentGatewayError,
					"Payment gateway client is not configured.",
					nil,
				)
			}
			_, errCancel := s.deps.PaymentClient.CancelMandate(ctx, billing_models.CancelMandateCommand{
				Version:            billing_models.ContractVersionV1,
				IdempotencyKey:     fmt.Sprintf("cancel-sub-%d-v%d", sub.ID, sub.Version),
				Provider:           sub.Provider,
				ExternalMandateRef: mnd.ExternalMandateRef,
				Reason:             strings.TrimSpace(req.Reason),
			})
			if errCancel != nil {
				return billing_models.CancelSubscriptionResponse{}, errCancel
			}
			cp := *mnd
			cancelledMandate = &cp
		}
	}

	nowMs := s.deps.NowFn().UTC().UnixMilli()
	var updatedSub billing_models.SubscriptionRecord
	applyCancelTx := func(targetSub billing_models.SubscriptionRecord) error {
		return s.deps.WithTx(ctx, func(tx *sql.Tx) error {
			targetSub.Status = targetStatus
			targetSub.CancelledAtMs = nowMs
			targetSub.GraceUntilMs = 0
			targetSub.NextRetryAtMs = 0
			if req.Immediate {
				targetSub.CancelAtPeriodEnd = false
				targetSub.CurrentPeriodEndMs = nowMs
			} else {
				targetSub.CancelAtPeriodEnd = true
			}

			saved, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, targetSub)
			if errUpd != nil {
				return errUpd
			}
			updatedSub = saved

			if cancelledMandate != nil {
				cancelledMandate.Status = billing_models.MandateStatusCancelled
				cancelledMandate.CancelledAtMs = nowMs
				if _, errUpdMnd := s.deps.UpsertMandateTx(ctx, tx, *cancelledMandate); errUpdMnd != nil {
					return errUpdMnd
				}
			}
			return nil
		})
	}
	errTx := applyCancelTx(*sub)
	if errTx != nil {
		// If a concurrent webhook bumped sub.Version while CancelMandate was in flight at the PSP,
		// reload the latest authoritative row and retry once so PSP and DB do not split-brain.
		if appErr, ok := numan_error.AsAppError(errTx); ok && appErr.Code == numan_error.CodeConflict {
			if reloaded, errReload := s.deps.GetSubscriptionByID(ctx, sub.ID); errReload == nil && reloaded != nil && !IsSubscriptionTerminal(reloaded.Status) {
				errTx = applyCancelTx(*reloaded)
			}
		}
	}
	if errTx != nil {
		return billing_models.CancelSubscriptionResponse{}, errTx
	}

	// Post-commit: update entitlement projection + WS broadcast.
	view := DeriveEntitlement(updatedSub, nowMs)
	s.publishEntitlementAndWS(ctx, view, "subscription_cancelled", nowMs)

	// Immediate cancellation confirmation email (Loi pouvoir d'achat 3-click cancellation duty).
	targetEmail := strings.TrimSpace(userEmail)
	if targetEmail == "" {
		if lookedUp, errEmail := s.deps.LookupUserEmail(ctx, userID); errEmail == nil {
			targetEmail = lookedUp
		}
	}
	if targetEmail != "" {
		if errMail := s.deps.SendEmail(
			ctx,
			targetEmail,
			billingEmailTemplateCancelled,
			"Confirmation de résiliation de ton abonnement Numan",
			map[string]any{
				"SubscriptionID":     updatedSub.ID,
				"Status":             updatedSub.Status,
				"StatusLabel":        humanizeSubscriptionStatus(updatedSub.Status),
				"Immediate":          req.Immediate,
				"CancelAtPeriodEnd":  updatedSub.CancelAtPeriodEnd,
				"CurrentPeriodEndMs": updatedSub.CurrentPeriodEndMs,
				"AccessUntilUTC":     time.UnixMilli(updatedSub.CurrentPeriodEndMs).UTC().Format(time.RFC3339),
				"CancelledAtUTC":     time.UnixMilli(updatedSub.CancelledAtMs).UTC().Format(time.RFC3339),
			},
		); errMail != nil {
			numan_log.Warn(ctx).
				Err(errMail).
				Dep(numan_log.DepSMTP).
				TargetUserID(userID).
				Int64("subscription_id", updatedSub.ID).
				Msg("billing_cancellation_confirmation_email_failed")
		}
	}

	return billing_models.CancelSubscriptionResponse{
		SubscriptionID:     updatedSub.ID,
		Status:             updatedSub.Status,
		CancelAtPeriodEnd:  updatedSub.CancelAtPeriodEnd,
		CurrentPeriodEndMs: updatedSub.CurrentPeriodEndMs,
		CancelledAtMs:      updatedSub.CancelledAtMs,
	}, nil
}

// CancelActiveMandatesForGDPR cancels all active or pending recurring mandates owned by userID
// at their originating PSPs BEFORE GDPR account erasure anonymizes billing records.
// Prevents deleted users from being debited indefinitely after losing account access.
func (s *Service) CancelActiveMandatesForGDPR(ctx context.Context, userID int64) (int, error) {
	if userID <= 0 {
		return 0, nil
	}
	mandates, err := s.deps.ListUserActiveMandates(ctx, userID)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) || isNotFoundAppError(err) {
			return 0, nil
		}
		return 0, err
	}
	if len(mandates) == 0 {
		return 0, nil
	}
	if s.deps.PaymentClient == nil {
		return 0, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Payment gateway client is not configured; cannot cancel active mandates prior to GDPR erasure.",
			nil,
		)
	}

	cancelled := 0
	for _, m := range mandates {
		extRef := strings.TrimSpace(m.ExternalMandateRef)
		if extRef == "" {
			continue
		}
		_, errCancel := s.deps.PaymentClient.CancelMandate(ctx, billing_models.CancelMandateCommand{
			Version:            billing_models.ContractVersionV1,
			IdempotencyKey:     fmt.Sprintf("gdpr-erasure-mnd-%d-u%d", m.ID, userID),
			Provider:           m.Provider,
			ExternalMandateRef: extRef,
			Reason:             "gdpr_account_erasure",
		})
		if errCancel != nil && !isNotFoundAppError(errCancel) {
			return cancelled, errCancel
		}
		cancelled++
	}
	return cancelled, nil
}

// ListInvoices returns a paginated list of immutable invoices belonging to userID.
func (s *Service) ListInvoices(
	ctx context.Context,
	userID int64,
	req billing_models.ListInvoicesRequest,
) ([]billing_models.InvoiceRecord, error) {
	if userID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.deps.ListUserInvoices(ctx, userID, req.Limit, req.Offset)
}

// DownloadInvoicePDF verifies ownership and SHA-256 integrity and streams the invoice PDF from the Billing Vault.
func (s *Service) DownloadInvoicePDF(
	ctx context.Context,
	userID int64,
	invoiceID int64,
) (billing_models.InvoiceRecord, []byte, error) {
	return s.invoices.DownloadInvoicePDF(ctx, userID, invoiceID)
}

// ============================================================================
// 4. ADMIN OPERATIONS (EXPORTS, REFUNDS, VERSIONED VAT RATES)
// ============================================================================

// AdminExportOSS generates the quarterly EU One-Stop-Shop declaration export.
func (s *Service) AdminExportOSS(
	ctx context.Context,
	req billing_models.AdminExportRequest,
) (billing_models.AdminExportResponse, error) {
	return s.exports.GenerateQuarterlyOSSExport(ctx, req)
}

// AdminExportEReporting generates the quarterly French e-reporting / full ledger export.
func (s *Service) AdminExportEReporting(
	ctx context.Context,
	req billing_models.AdminExportRequest,
) (billing_models.AdminExportResponse, error) {
	return s.exports.GenerateQuarterlyEReportingExport(ctx, req)
}

// AdminRefundPayment initiates a manually authorized full or partial refund routed strictly to the
// payment's ORIGINAL provider. It requires a positive admin actor ID, durably locks the payment row
// inside an ACID transaction, binds idempotency_key to the canonical request hash (payment_id,
// requested_full, amount_minor, reason), enforces cumulative partial refund limits across
// pending/succeeded/ambiguous rows, and records an explicit ambiguous state on uncertain PSP outcomes.
func (s *Service) AdminRefundPayment(
	ctx context.Context,
	authorizedByUserID int64,
	req billing_models.AdminRefundRequest,
) (billing_models.RefundResult, error) {
	if authorizedByUserID <= 0 {
		return billing_models.RefundResult{}, numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"Manual administrator authorization is required to initiate a refund.",
			nil,
		)
	}
	if err := req.Validate(); err != nil {
		return billing_models.RefundResult{}, err
	}

	if s.deps.PaymentClient == nil {
		return billing_models.RefundResult{}, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Payment gateway client is not configured.",
			nil,
		)
	}

	idemKey := strings.TrimSpace(req.IdempotencyKey)
	reason := strings.TrimSpace(req.Reason)
	requestedFull := req.AmountMinor == 0
	reqHash := computeRefundRequestHash(req.PaymentID, req.AmountMinor, reason)

	var (
		pay          billing_models.PaymentRecord
		reserved     billing_models.RefundRecord
		replayResult *billing_models.RefundResult
	)

	errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		lockedPay, errLock := s.deps.GetPaymentByIDForUpdateTx(ctx, tx, req.PaymentID)
		if errLock != nil {
			return errLock
		}
		if lockedPay == nil {
			return numan_error.NewNotFound(numan_error.CodeNotFound, "Billing payment not found.", nil)
		}
		pay = *lockedPay

		// Durable idempotency check inside the locked transaction (survives restarts and concurrent retries).
		// Binds idempotency_key strictly to payment_id, requested_full, amount_minor, and canonical request_hash.
		existingRef, errRef := s.deps.GetRefundByIdempotencyTx(ctx, tx, idemKey)
		if errRef != nil && !isNotFoundAppError(errRef) {
			return errRef
		}
		if existingRef != nil {
			hashMismatch := existingRef.RequestHash != "" && existingRef.RequestHash != reqHash
			amountMismatch := existingRef.RequestedFull != requestedFull || (!requestedFull && existingRef.AmountMinor != req.AmountMinor)
			if existingRef.PaymentID != pay.ID || hashMismatch || amountMismatch {
				return numan_error.NewConflict(
					numan_error.CodeConflict,
					"Refund idempotency key already used for a different payment, amount, or reason.",
					nil,
				)
			}
			switch existingRef.Status {
			case billing_models.RefundStatusSucceeded:
				res := billing_models.RefundResult{
					Version:           billing_models.ContractVersionV1,
					Provider:          existingRef.Provider,
					ExternalRefundRef: existingRef.ExternalRefundRef,
					Status:            billing_models.StatusRefundSucceeded,
					RefundedAtMs:      existingRef.UpdatedAtMs,
				}
				replayResult = &res
				return nil
			case billing_models.RefundStatusPending:
				return numan_error.NewConflict(
					numan_error.CodeConflict,
					"A refund with this idempotency key is already in progress.",
					nil,
				)
			case billing_models.RefundStatusAmbiguous:
				return numan_error.NewAppError(
					http.StatusBadGateway,
					numan_error.CodeBillingRefundAmbiguous,
					"Previous refund attempt had an ambiguous PSP outcome; reservation remains locked pending reconciliation.",
					nil,
				)
			default:
				return numan_error.NewConflict(
					numan_error.CodeConflict,
					"Refund idempotency key belongs to a previously failed refund; use a new key.",
					nil,
				)
			}
		}

		outcome, errTrans := CanTransitionPayment(pay.Status, billing_models.PayStatusRefunded)
		if errTrans != nil {
			return errTrans
		}
		if outcome == TransitionNoOp {
			return numan_error.NewConflict(numan_error.CodeBillingInvalidTransition, "Payment has already been refunded.", nil)
		}

		alreadyRefunded, errSum := s.deps.SumActiveRefundedAmountTx(ctx, tx, pay.ID)
		if errSum != nil {
			return errSum
		}
		remaining, errSub := SafeSubInt64(pay.GrossAmountMinor, alreadyRefunded)
		if errSub != nil {
			return errSub
		}
		if remaining <= 0 {
			return numan_error.NewConflict(
				numan_error.CodeBillingInvalidTransition,
				"Payment has no remaining refundable balance.",
				nil,
			)
		}

		amountMinor := req.AmountMinor
		if amountMinor == 0 {
			amountMinor = remaining
		}
		if amountMinor <= 0 || amountMinor > remaining {
			return numan_error.NewBadRequest(
				numan_error.CodeInvalidPayload,
				"Refund amount exceeds remaining refundable balance.",
				nil,
			)
		}

		ins, errIns := s.deps.InsertRefundTx(ctx, tx, billing_models.RefundRecord{
			PaymentID:          pay.ID,
			IdempotencyKey:     idemKey,
			Provider:           pay.Provider,
			AuthorizedByUserID: authorizedByUserID,
			RequestedFull:      requestedFull,
			RequestHash:        reqHash,
			AmountMinor:        amountMinor,
			Currency:           pay.Currency,
			Reason:             reason,
			Status:             billing_models.RefundStatusPending,
		})
		if errIns != nil {
			return errIns
		}
		reserved = ins
		return nil
	})
	if errTx != nil {
		return billing_models.RefundResult{}, errTx
	}
	if replayResult != nil {
		return *replayResult, nil
	}

	// Route refund strictly to the payment's ORIGINAL provider outside the DB lock.
	res, errRefund := s.deps.PaymentClient.CreateRefund(ctx, billing_models.RefundCommand{
		Version:            billing_models.ContractVersionV1,
		IdempotencyKey:     idemKey,
		Provider:           pay.Provider,
		ExternalPaymentRef: pay.ExternalPaymentRef,
		AmountMinor:        reserved.AmountMinor,
		Currency:           pay.Currency,
		Reason:             reason,
	})
	if errRefund != nil {
		// Release reserved balance ONLY on definitive non-transient 4xx rejection (400/404/422).
		// On timeouts, network failures, 408/409/429, or 5xx, transition to explicit "ambiguous"
		// so the balance remains locked and ReconcilePendingRefunds resolves the truth safely.
		if isDefinitiveRefundRejection(errRefund) {
			if _, errFail := s.deps.UpdateRefundStatus(ctx, reserved.ID, billing_models.RefundStatusFailed, ""); errFail != nil {
				numan_log.Warn(ctx).
					Err(errFail).
					Dep(numan_log.DepPostgres).
					Int64("refund_id", reserved.ID).
					Int64("payment_id", pay.ID).
					Msg("billing_refund_mark_failed_error")
			}
			return billing_models.RefundResult{}, errRefund
		}

		if _, errAmb := s.deps.UpdateRefundStatus(ctx, reserved.ID, billing_models.RefundStatusAmbiguous, ""); errAmb != nil {
			numan_log.Error(ctx).
				Err(errAmb).
				Dep(numan_log.DepPostgres).
				Int64("refund_id", reserved.ID).
				Int64("payment_id", pay.ID).
				Msg("billing_refund_mark_ambiguous_error")
		}
		numan_log.Warn(ctx).
			Err(errRefund).
			Int64("refund_id", reserved.ID).
			Int64("payment_id", pay.ID).
			Int64("authorized_by_user_id", authorizedByUserID).
			Msg("billing_refund_outcome_ambiguous")
		return billing_models.RefundResult{}, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingRefundAmbiguous,
			"Refund PSP call had an ambiguous outcome; reservation remains locked pending reconciliation.",
			errRefund,
		)
	}

	if _, errDone := s.deps.UpdateRefundStatus(ctx, reserved.ID, billing_models.RefundStatusSucceeded, res.ExternalRefundRef); errDone != nil {
		if appErr, ok := numan_error.AsAppError(errDone); ok && appErr.Code == numan_error.CodeBillingInvalidTransition {
			numan_log.Info(ctx).
				Int64("refund_id", reserved.ID).
				Int64("payment_id", pay.ID).
				Str("external_refund_ref", res.ExternalRefundRef).
				Msg("billing_refund_already_finalized_concurrently")
		} else {
			numan_log.Warn(ctx).
				Err(errDone).
				Dep(numan_log.DepPostgres).
				Int64("refund_id", reserved.ID).
				Int64("payment_id", pay.ID).
				Str("external_refund_ref", res.ExternalRefundRef).
				Msg("billing_refund_mark_succeeded_error")
		}
	}
	numan_log.Info(ctx).
		Int64("refund_id", reserved.ID).
		Int64("payment_id", pay.ID).
		Int64("authorized_by_user_id", authorizedByUserID).
		Int64("amount_minor", reserved.AmountMinor).
		Str("external_refund_ref", res.ExternalRefundRef).
		Msg("billing_admin_refund_initiated")
	return res, nil
}

// AdminUpsertVATRate persists a versioned VAT rate with effective timestamps and legislation reference.
func (s *Service) AdminUpsertVATRate(
	ctx context.Context,
	req billing_models.AdminUpsertVATRateRequest,
) (billing_models.VATRateRecord, error) {
	if err := req.Validate(); err != nil {
		return billing_models.VATRateRecord{}, err
	}
	return s.deps.UpsertVATRate(ctx, billing_models.VATRateRecord{
		CountryCode:     strings.ToUpper(strings.TrimSpace(req.CountryCode)),
		RateBps:         req.RateBps,
		RateType:        strings.ToLower(strings.TrimSpace(req.RateType)),
		EffectiveFromMs: req.EffectiveFromMs,
		EffectiveToMs:   req.EffectiveToMs,
		LegislationRef:  strings.TrimSpace(req.LegislationRef),
	})
}

// ============================================================================
// 5. ACTIVE RECONCILIATION & SCHEDULED COMPLIANCE JOBS
// ============================================================================

// ReconcilePendingSettlements polls serverless/payment for stale initiated/pending_settlement payments
// and feeds converged canonical events idempotently into ProcessCanonicalWebhook.
func (s *Service) ReconcilePendingSettlements(ctx context.Context) (int, error) {
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	cutoffMs := nowMs - defaultStaleReconciliationAge.Milliseconds()

	stale, err := s.deps.ListStalePendingPayments(ctx, cutoffMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("pending_settlements", "error")
		return 0, err
	}
	if len(stale) == 0 {
		metrics.RecordBillingReconciliation("pending_settlements", "ok")
		return 0, nil
	}
	if s.deps.PaymentClient == nil {
		metrics.RecordBillingReconciliation("pending_settlements", "error")
		return 0, numan_error.NewAppError(http.StatusBadGateway, numan_error.CodeBillingPaymentGatewayError, "Payment gateway client is not configured.", nil)
	}

	processed := 0
	var errs []error
	for _, p := range stale {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		res, errQ := s.deps.PaymentClient.QueryStatus(ctx, billing_models.StatusQuery{
			Version:       billing_models.ContractVersionV1,
			Provider:      p.Provider,
			ResourceType:  billing_models.ResourcePayment,
			ExternalRefID: p.ExternalPaymentRef,
		})
		if errQ != nil {
			errs = append(errs, errQ)
			continue
		}
		evtType, ok := mapPaymentStatusToWebhookEvent(res.CanonicalStatus)
		if !ok {
			continue
		}

		occurredAt := res.UpdatedAtMs
		if occurredAt <= 0 {
			occurredAt = nowMs
		}
		synthEvt := billing_models.CanonicalWebhookEvent{
			Version:         billing_models.ContractVersionV1,
			EventID:         fmt.Sprintf("recon:pay:%s:%s:%s", p.Provider, p.ExternalPaymentRef, evtType),
			Provider:        p.Provider,
			ExternalRefID:   p.ExternalPaymentRef,
			EventType:       evtType,
			AmountMinor:     res.AmountMinor,
			Currency:        res.Currency,
			BankCountryCode: res.BankCountryCode,
			IBANHash:        res.IBANHash,
			FailureReason:   res.FailureReason,
			OccurredAtMs:    occurredAt,
		}
		ack, errProc := s.ProcessCanonicalWebhook(ctx, synthEvt)
		if errProc != nil {
			errs = append(errs, errProc)
			continue
		}
		if ack.Status == "processed" {
			processed++
		}
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("pending_settlements", "error")
	} else {
		metrics.RecordBillingReconciliation("pending_settlements", "ok")
	}
	return processed, joinedErr
}

// ReconcilePendingMandates polls serverless/payment for stale pending mandates
// and feeds converged canonical events idempotently into ProcessCanonicalWebhook.
func (s *Service) ReconcilePendingMandates(ctx context.Context) (int, error) {
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	cutoffMs := nowMs - defaultStaleReconciliationAge.Milliseconds()

	stale, err := s.deps.ListStalePendingMandates(ctx, cutoffMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("pending_mandates", "error")
		return 0, err
	}
	if len(stale) == 0 {
		metrics.RecordBillingReconciliation("pending_mandates", "ok")
		return 0, nil
	}
	if s.deps.PaymentClient == nil {
		metrics.RecordBillingReconciliation("pending_mandates", "error")
		return 0, numan_error.NewAppError(http.StatusBadGateway, numan_error.CodeBillingPaymentGatewayError, "Payment gateway client is not configured.", nil)
	}

	processed := 0
	var errs []error
	for _, m := range stale {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		res, errQ := s.deps.PaymentClient.QueryStatus(ctx, billing_models.StatusQuery{
			Version:       billing_models.ContractVersionV1,
			Provider:      m.Provider,
			ResourceType:  billing_models.ResourceMandate,
			ExternalRefID: m.ExternalMandateRef,
		})
		if errQ != nil {
			errs = append(errs, errQ)
			continue
		}
		evtType, ok := mapMandateStatusToWebhookEvent(res.CanonicalStatus)
		if !ok {
			continue
		}

		occurredAt := res.UpdatedAtMs
		if occurredAt <= 0 {
			occurredAt = nowMs
		}
		synthEvt := billing_models.CanonicalWebhookEvent{
			Version:         billing_models.ContractVersionV1,
			EventID:         fmt.Sprintf("recon:mnd:%s:%s:%s", m.Provider, m.ExternalMandateRef, evtType),
			Provider:        m.Provider,
			ExternalRefID:   m.ExternalMandateRef,
			EventType:       evtType,
			BankCountryCode: res.BankCountryCode,
			IBANHash:        res.IBANHash,
			MandateRUM:      res.MandateRUM,
			FailureReason:   res.FailureReason,
			OccurredAtMs:    occurredAt,
		}
		ack, errProc := s.ProcessCanonicalWebhook(ctx, synthEvt)
		if errProc != nil {
			errs = append(errs, errProc)
			continue
		}
		if ack.Status == "processed" {
			processed++
		}
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("pending_mandates", "error")
	} else {
		metrics.RecordBillingReconciliation("pending_mandates", "ok")
	}
	return processed, joinedErr
}

// ProcessGracePeriodAndRetries suspends subscriptions whose grace period has elapsed and advances
// retry scheduling for active grace-period subscriptions due for automatic payment retry.
func (s *Service) ProcessGracePeriodAndRetries(ctx context.Context) (int, error) {
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	processed := 0
	var errs []error

	// Phase A: Suspend elapsed grace periods.
	expiredGrace, errExp := s.deps.ListExpiredGraceSubscriptions(ctx, nowMs, defaultReconciliationBatchLimit)
	if errExp != nil {
		metrics.RecordBillingReconciliation("grace_and_retries", "error")
		return 0, errExp
	}
	for _, sub := range expiredGrace {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		outcome, errTrans := CanTransitionSubscription(sub.Status, billing_models.SubStatusSuspended)
		if errTrans != nil || outcome != TransitionAllowed {
			continue
		}

		var updated billing_models.SubscriptionRecord
		errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
			sub.Status = billing_models.SubStatusSuspended
			sub.NextRetryAtMs = 0
			saved, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, sub)
			if errUpd != nil {
				return errUpd
			}
			updated = saved
			return nil
		})
		if errTx != nil {
			errs = append(errs, errTx)
			continue
		}

		view := DeriveEntitlement(updated, nowMs)
		s.publishEntitlementAndWS(ctx, view, "grace_period_expired", nowMs)
		if updated.UserID != nil && *updated.UserID > 0 {
			if errNotif := s.deps.SendNotification(ctx, *updated.UserID, billingSystemActorUserID, billingNotifTypeSuspended, updated.ID); errNotif != nil {
				numan_log.Warn(ctx).
					Err(errNotif).
					TargetUserID(*updated.UserID).
					Int64("subscription_id", updated.ID).
					Msg("billing_grace_suspended_notification_failed")
			}
			if addr, errLookup := s.deps.LookupUserEmail(ctx, *updated.UserID); errLookup == nil && addr != "" {
				if errMail := s.deps.SendEmail(ctx, addr, billingEmailTemplateSuspended, "Ton abonnement Numan a été suspendu", map[string]any{
					"SubscriptionID": updated.ID,
					"Reason":         "grace_period_expired",
				}); errMail != nil {
					numan_log.Warn(ctx).
						Err(errMail).
						Dep(numan_log.DepSMTP).
						TargetUserID(*updated.UserID).
						Int64("subscription_id", updated.ID).
						Msg("billing_grace_suspended_email_failed")
				}
			}
		}
		processed++
	}

	// Phase B: Advance retry schedule for grace-period subscriptions due for PSP-managed retry reminder.
	_, maxRetries, retryHours := variables.GetBillingRetryPolicy()
	if maxRetries <= 0 {
		maxRetries = 3
	}
	if retryHours <= 0 {
		retryHours = 24
	}
	retryDue, errRetry := s.deps.ListRetryDueSubscriptions(ctx, nowMs, maxRetries, defaultReconciliationBatchLimit)
	if errRetry != nil {
		errs = append(errs, errRetry)
	} else {
		for _, sub := range retryDue {
			if ctxErr := ctx.Err(); ctxErr != nil {
				errs = append(errs, ctxErr)
				break
			}
			if sub.GraceUntilMs > 0 && sub.GraceUntilMs <= nowMs {
				continue
			}

			var updated billing_models.SubscriptionRecord
			errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
				sub.RetryCount++
				if sub.RetryCount >= maxRetries {
					sub.NextRetryAtMs = 0
				} else {
					sub.NextRetryAtMs = nowMs + (time.Duration(retryHours) * time.Hour).Milliseconds()
				}
				saved, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, sub)
				if errUpd != nil {
					return errUpd
				}
				updated = saved
				return nil
			})
			if errTx != nil {
				errs = append(errs, errTx)
				continue
			}

			if updated.UserID != nil && *updated.UserID > 0 {
				// Trigger an active off-session retry debit via serverless/payment when an active mandate exists.
				if updated.MandateID != nil && *updated.MandateID > 0 && s.deps.PaymentClient != nil && s.deps.GetMandateByID != nil && s.deps.ReserveRecurringPaymentTx != nil {
					retryIdem := fmt.Sprintf("retry:%d:%d:%d", updated.ID, updated.CurrentPeriodEndMs, updated.RetryCount)
					if errRetryCharge := s.initiateMandateDebit(ctx, updated, retryIdem, "Numan Subscription Retry"); errRetryCharge != nil {
						numan_log.Warn(ctx).
							Err(errRetryCharge).
							TargetUserID(*updated.UserID).
							Int64("subscription_id", updated.ID).
							Int("retry_count", updated.RetryCount).
							Msg("billing_grace_active_retry_charge_failed")
					}
				}
				if errNotif := s.deps.SendNotification(ctx, *updated.UserID, billingSystemActorUserID, billingNotifTypeRetryScheduled, updated.ID); errNotif != nil {
					numan_log.Warn(ctx).
						Err(errNotif).
						TargetUserID(*updated.UserID).
						Int64("subscription_id", updated.ID).
						Msg("billing_retry_notification_failed")
				}
			}
			processed++
		}
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("grace_and_retries", "error")
	} else {
		metrics.RecordBillingReconciliation("grace_and_retries", "ok")
	}
	return processed, joinedErr
}

// ExpireEndedSubscriptions transitions cancelled_at_period_end and one_off subscriptions past
// (current_period_end_ms + BILLING_SUBSCRIPTION_GRACE_PERIOD) to expired and updates L1/L2 entitlement caches + WebSocket clients.
func (s *Service) ExpireEndedSubscriptions(ctx context.Context) (int, error) {
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	graceMs := billing_models.SubscriptionGracePeriod().Milliseconds()
	cutoffMs := nowMs
	if graceMs > 0 && cutoffMs > graceMs {
		cutoffMs -= graceMs
	}
	ended, err := s.deps.ListExpiredSubscriptions(ctx, cutoffMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("expire_subscriptions", "error")
		return 0, err
	}

	processed := 0
	var errs []error
	for _, sub := range ended {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		outcome, errTrans := CanTransitionSubscription(sub.Status, billing_models.SubStatusExpired)
		if errTrans != nil || outcome != TransitionAllowed {
			continue
		}

		var updated billing_models.SubscriptionRecord
		errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
			sub.Status = billing_models.SubStatusExpired
			sub.GraceUntilMs = 0
			sub.NextRetryAtMs = 0
			saved, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, sub)
			if errUpd != nil {
				return errUpd
			}
			updated = saved
			return nil
		})
		if errTx != nil {
			errs = append(errs, errTx)
			continue
		}

		view := DeriveEntitlement(updated, nowMs)
		s.publishEntitlementAndWS(ctx, view, "subscription_expired", nowMs)
		if updated.UserID != nil && *updated.UserID > 0 {
			if errNotif := s.deps.SendNotification(ctx, *updated.UserID, billingSystemActorUserID, billingNotifTypeSubExpired, updated.ID); errNotif != nil {
				numan_log.Warn(ctx).
					Err(errNotif).
					TargetUserID(*updated.UserID).
					Int64("subscription_id", updated.ID).
					Msg("billing_subscription_expired_notification_failed")
			}
			if flags := variables.GetBillingFeatureFlags(); flags.EmailSubscriptionExpired {
				if addr, errLookup := s.deps.LookupUserEmail(ctx, *updated.UserID); errLookup == nil && strings.TrimSpace(addr) != "" {
					if errMail := s.deps.SendEmail(ctx, addr, billingEmailTemplateExpired, "Ton abonnement Numan a expiré", map[string]any{
						"PlanLabel":   humanizePlanCodeFR(updated.PlanCode),
						"ExpiredUTC":  time.UnixMilli(nowMs).UTC().Format("02/01/2006"),
						"SettingsURL": buildBillingSettingsURL(flags.AppBaseURL),
					}); errMail != nil {
						numan_log.Warn(ctx).
							Err(errMail).
							Dep(numan_log.DepSMTP).
							TargetUserID(*updated.UserID).
							Int64("subscription_id", updated.ID).
							Msg("billing_subscription_expired_email_failed")
					}
				}
			}
		}
		processed++
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("expire_subscriptions", "error")
	} else {
		metrics.RecordBillingReconciliation("expire_subscriptions", "ok")
	}
	return processed, joinedErr
}

// SendLoiChatelAnnualReminders dispatches statutory French Loi Chatel (Art. L215-1 Code de la consommation)
// renewal reminders 1 to 3 months before annual subscription auto-renewal and records the notification timestamp.
func (s *Service) SendLoiChatelAnnualReminders(ctx context.Context) (int, error) {
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	windowStartMs := nowMs + (time.Duration(defaultLoiChatelWindowStartDays) * 24 * time.Hour).Milliseconds()
	windowEndMs := nowMs + (time.Duration(defaultLoiChatelWindowEndDays) * 24 * time.Hour).Milliseconds()

	due, err := s.deps.ListAnnualRenewalReminderDue(ctx, windowStartMs, windowEndMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("loi_chatel_reminders", "error")
		return 0, err
	}

	processed := 0
	var errs []error
	for _, sub := range due {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		if sub.UserID == nil || *sub.UserID <= 0 {
			continue
		}
		if !isAnnualSubscription(sub) {
			continue
		}

		emailAddr, errLookup := s.deps.LookupUserEmail(ctx, *sub.UserID)
		if errLookup != nil || strings.TrimSpace(emailAddr) == "" {
			if errLookup != nil {
				errs = append(errs, errLookup)
			}
			continue
		}

		// Persist notification claim BEFORE sending email so concurrent retries or DB conflicts never send duplicate reminders.
		errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
			sub.AnnualRenewalNotifiedMs = nowMs
			_, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, sub)
			return errUpd
		})
		if errTx != nil {
			errs = append(errs, errTx)
			continue
		}

		cancelDeadline := time.UnixMilli(sub.CurrentPeriodEndMs).UTC().AddDate(0, 0, -1).Format("2006-01-02")
		if errMail := s.deps.SendEmail(
			ctx,
			emailAddr,
			billingEmailTemplateLoiChatel,
			"Rappel de renouvellement annuel de ton abonnement Numan (Loi Chatel)",
			map[string]any{
				"SubscriptionID":       sub.ID,
				"PlanCode":             sub.PlanCode,
				"RenewalDateUTC":       time.UnixMilli(sub.CurrentPeriodEndMs).UTC().Format("2006-01-02"),
				"CancelDeadlineUTC":    cancelDeadline,
				"GrossAmountFormatted": formatMinorUnits(sub.GrossAmountMinor, sub.Currency),
				"Currency":             sub.Currency,
				"SellerName":           s.deps.LegalEntity.Name,
			},
		); errMail != nil {
			errs = append(errs, errMail)
			continue
		}
		processed++
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("loi_chatel_reminders", "error")
	} else {
		metrics.RecordBillingReconciliation("loi_chatel_reminders", "ok")
	}
	return processed, joinedErr
}

// SendSEPAPrenotifications dispatches SEPA Direct Debit Core pre-debit notifications (amount, date, RUM)
// before upcoming recurring debits and marks sepa_prenotified_at_ms idempotently.
func (s *Service) SendSEPAPrenotifications(ctx context.Context) (int, error) {
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	windowEndMs := nowMs + (time.Duration(defaultSEPAPrenotificationDays) * 24 * time.Hour).Milliseconds()

	due, err := s.deps.ListSEPAPrenotificationDue(ctx, nowMs, windowEndMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("sepa_prenotifications", "error")
		return 0, err
	}

	processed := 0
	var errs []error
	for _, sub := range due {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		if sub.UserID == nil || *sub.UserID <= 0 {
			continue
		}

		emailAddr, errLookup := s.deps.LookupUserEmail(ctx, *sub.UserID)
		if errLookup != nil || strings.TrimSpace(emailAddr) == "" {
			if errLookup != nil {
				errs = append(errs, errLookup)
			}
			continue
		}

		var mandateRUM string
		if sub.MandateID != nil && *sub.MandateID > 0 {
			if mnd, errMnd := s.deps.GetMandateByID(ctx, *sub.MandateID); errMnd == nil && mnd != nil {
				mandateRUM = strings.TrimSpace(mnd.MandateRUM)
			}
		}
		if mandateRUM == "" {
			mandateRUM = "Non communiqué (voir espace client)"
		}

		// Persist pre-notification claim BEFORE sending email to prevent duplicate SEPA notices on DB conflict.
		errTx := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
			sub.SEPAPrenotifiedAtMs = nowMs
			_, errUpd := s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, sub)
			return errUpd
		})
		if errTx != nil {
			errs = append(errs, errTx)
			continue
		}

		if errMail := s.deps.SendEmail(
			ctx,
			emailAddr,
			billingEmailTemplateSEPAPrenotif,
			"Pré-notification de prélèvement SEPA Numan",
			map[string]any{
				"SubscriptionID":       sub.ID,
				"PlanCode":             sub.PlanCode,
				"DebitDateUTC":         time.UnixMilli(sub.CurrentPeriodEndMs).UTC().Format("2006-01-02"),
				"GrossAmountFormatted": formatMinorUnits(sub.GrossAmountMinor, sub.Currency),
				"Currency":             sub.Currency,
				"MandateRUM":           mandateRUM,
				"CreditorName":         s.deps.LegalEntity.Name,
				"CreditorICS":          s.deps.LegalEntity.SEPACreditorID,
			},
		); errMail != nil {
			errs = append(errs, errMail)
			continue
		}
		processed++
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("sepa_prenotifications", "error")
	} else {
		metrics.RecordBillingReconciliation("sepa_prenotifications", "ok")
	}
	return processed, joinedErr
}

// RetryPendingPDFArchives retries uploading pending/failed invoice PDFs to the MinIO Billing Vault.
func (s *Service) RetryPendingPDFArchives(ctx context.Context) (int, error) {
	archived, err := s.invoices.RetryPendingPDFArchives(ctx)
	if err != nil {
		metrics.RecordBillingReconciliation("pdf_archive_retry", "error")
	} else {
		metrics.RecordBillingReconciliation("pdf_archive_retry", "ok")
	}
	return archived, err
}

// ReconcilePendingRefunds safely polls serverless/payment for pending or ambiguous refund reservations
// older than defaultRefundReconciliationAge without ever re-issuing a PSP refund call.
// Confirmed succeeded refunds converge payment status and partial credit notes idempotently;
// confirmed failed refunds release the locked balance; unresolved ambiguous rows remain locked.
func (s *Service) ReconcilePendingRefunds(ctx context.Context) (int, error) {
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	cutoffMs := nowMs - defaultRefundReconciliationAge.Milliseconds()

	pending, err := s.deps.ListPendingOrAmbiguousRefunds(ctx, cutoffMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("pending_refunds", "error")
		return 0, err
	}
	if len(pending) == 0 {
		metrics.RecordBillingReconciliation("pending_refunds", "ok")
		return 0, nil
	}
	if s.deps.PaymentClient == nil {
		metrics.RecordBillingReconciliation("pending_refunds", "error")
		return 0, numan_error.NewAppError(http.StatusBadGateway, numan_error.CodeBillingPaymentGatewayError, "Payment gateway client is not configured.", nil)
	}

	processed := 0
	var errs []error
	for _, ref := range pending {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}

		pay, errPay := s.deps.GetPaymentByID(ctx, ref.PaymentID)
		if errPay != nil || pay == nil {
			if errPay != nil {
				errs = append(errs, errPay)
			}
			continue
		}

		extRef := strings.TrimSpace(ref.ExternalRefundRef)
		if extRef != "" {
			st, errQ := s.deps.PaymentClient.QueryStatus(ctx, billing_models.StatusQuery{
				Version:       billing_models.ContractVersionV1,
				Provider:      ref.Provider,
				ResourceType:  billing_models.ResourceRefund,
				ExternalRefID: extRef,
				ParentRefID:   pay.ExternalPaymentRef,
			})
			if errQ != nil {
				errs = append(errs, errQ)
				continue
			}

			switch strings.ToLower(strings.TrimSpace(st.CanonicalStatus)) {
			case billing_models.StatusRefundSucceeded:
				if _, errUpd := s.deps.UpdateRefundStatus(ctx, ref.ID, billing_models.RefundStatusSucceeded, extRef); errUpd != nil {
					errs = append(errs, errUpd)
					continue
				}
				occurredAt := st.UpdatedAtMs
				if occurredAt <= 0 {
					occurredAt = nowMs
				}
				synthEvt := billing_models.CanonicalWebhookEvent{
					Version:           billing_models.ContractVersionV1,
					EventID:           fmt.Sprintf("recon:ref:%s:%s", ref.Provider, extRef),
					Provider:          ref.Provider,
					ExternalRefID:     pay.ExternalPaymentRef,
					ExternalRefundRef: extRef,
					EventType:         billing_models.EventPaymentRefunded,
					AmountMinor:       ref.AmountMinor,
					Currency:          ref.Currency,
					FailureReason:     ref.Reason,
					OccurredAtMs:      occurredAt,
				}
				if _, errProc := s.ProcessCanonicalWebhook(ctx, synthEvt); errProc != nil {
					errs = append(errs, errProc)
					continue
				}
				processed++
			case billing_models.StatusRefundFailed:
				if _, errUpd := s.deps.UpdateRefundStatus(ctx, ref.ID, billing_models.RefundStatusFailed, extRef); errUpd != nil {
					errs = append(errs, errUpd)
					continue
				}
				processed++
			default:
				// Still pending on PSP; keep locked for next cycle.
			}
			continue
		}

		// No ExternalRefundRef yet (e.g. CreateRefund timed out before response). Query parent payment
		// read-only; if full refund is definitively reflected on PSP, converge; otherwise keep locked.
		stPay, errQ := s.deps.PaymentClient.QueryStatus(ctx, billing_models.StatusQuery{
			Version:       billing_models.ContractVersionV1,
			Provider:      ref.Provider,
			ResourceType:  billing_models.ResourcePayment,
			ExternalRefID: pay.ExternalPaymentRef,
		})
		if errQ != nil {
			errs = append(errs, errQ)
			continue
		}
		if strings.EqualFold(strings.TrimSpace(stPay.CanonicalStatus), billing_models.StatusPaymentRefunded) &&
			ref.AmountMinor == pay.GrossAmountMinor {
			if _, errUpd := s.deps.UpdateRefundStatus(ctx, ref.ID, billing_models.RefundStatusSucceeded, ""); errUpd != nil {
				errs = append(errs, errUpd)
				continue
			}
			occurredAt := stPay.UpdatedAtMs
			if occurredAt <= 0 {
				occurredAt = nowMs
			}
			synthEvt := billing_models.CanonicalWebhookEvent{
				Version:       billing_models.ContractVersionV1,
				EventID:       fmt.Sprintf("recon:ref:%s:%d", ref.Provider, ref.ID),
				Provider:      ref.Provider,
				ExternalRefID: pay.ExternalPaymentRef,
				EventType:     billing_models.EventPaymentRefunded,
				AmountMinor:   ref.AmountMinor,
				Currency:      ref.Currency,
				FailureReason: ref.Reason,
				OccurredAtMs:  occurredAt,
			}
			if _, errProc := s.ProcessCanonicalWebhook(ctx, synthEvt); errProc != nil {
				errs = append(errs, errProc)
				continue
			}
			processed++
		} else {
			numan_log.Warn(ctx).
				Int64("refund_id", ref.ID).
				Int64("payment_id", ref.PaymentID).
				Str("provider", ref.Provider).
				Str("payment_status", stPay.CanonicalStatus).
				Msg("billing_refund_ambiguous_requires_manual_check")
		}
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("pending_refunds", "error")
	} else {
		metrics.RecordBillingReconciliation("pending_refunds", "ok")
	}
	return processed, joinedErr
}

// ============================================================================
// INTERNAL HELPERS
// ============================================================================

func (s *Service) createSubscriptionFromCheckoutTx(
	ctx context.Context,
	tx *sql.Tx,
	checkout billing_models.CheckoutRecord,
	mandateID *int64,
	initialStatus string,
	nowMs int64,
) (billing_models.SubscriptionRecord, error) {
	tier := billing_models.TierPlus
	periodDays := defaultFallbackPeriodDays
	if plan, errPlan := LookupPlan(checkout.PlanCode); errPlan == nil {
		tier = plan.Tier
		if plan.PeriodDays > 0 {
			periodDays = plan.PeriodDays
		}
	}

	periodStart := int64(0)
	periodEnd := int64(0)
	if initialStatus == billing_models.SubStatusActive {
		periodStart = nowMs
		periodEnd = nowMs + (time.Duration(periodDays) * 24 * time.Hour).Milliseconds()
	}

	return s.deps.CreateOrUpdateSubscriptionTx(ctx, tx, billing_models.SubscriptionRecord{
		UserID:               checkout.UserID,
		Provider:             checkout.Provider,
		PlanCode:             checkout.PlanCode,
		PriceID:              checkout.PriceID,
		PriceSnapshotJSON:    checkout.PriceSnapshotJSON,
		Tier:                 tier,
		Mode:                 checkout.Mode,
		Status:               initialStatus,
		MandateID:            mandateID,
		Currency:             checkout.Currency,
		NetAmountMinor:       checkout.NetAmountMinor,
		VATAmountMinor:       checkout.VATAmountMinor,
		GrossAmountMinor:     checkout.GrossAmountMinor,
		VATRateBps:           checkout.VATRateBps,
		TaxCountryCode:       checkout.TaxCountryCode,
		OSSApplied:           checkout.OSSApplied,
		CurrentPeriodStartMs: periodStart,
		CurrentPeriodEndMs:   periodEnd,
	})
}

func (s *Service) buildPaymentRecordForEvent(
	ctx context.Context,
	evt billing_models.CanonicalWebhookEvent,
	existingPay *billing_models.PaymentRecord,
	existingSub *billing_models.SubscriptionRecord,
	checkout *billing_models.CheckoutRecord,
	targetStatus string,
	nowMs int64,
) (billing_models.PaymentRecord, error) {
	var rec billing_models.PaymentRecord
	if existingPay != nil {
		rec = *existingPay
	} else {
		rec.Provider = evt.Provider
		rec.ExternalPaymentRef = evt.ExternalRefID
	}

	rec.Status = targetStatus
	if rec.UserID == nil {
		rec.UserID = resolveUserID(subUserID(existingSub), checkoutUserID(checkout))
	}
	if rec.SubscriptionID == nil && existingSub != nil {
		sid := existingSub.ID
		rec.SubscriptionID = &sid
	}
	if rec.CheckoutID == nil && checkout != nil {
		cid := checkout.ID
		rec.CheckoutID = &cid
	}

	if rec.Currency == "" {
		rec.Currency = firstNonEmpty(evt.Currency, checkoutCurrency(checkout), subCurrency(existingSub), billing_models.CurrencyEUR)
	}
	if rec.TaxCountryCode == "" {
		rec.TaxCountryCode = firstNonEmpty(checkoutCountry(checkout), subCountry(existingSub), evt.BankCountryCode, "FR")
	}
	if strings.TrimSpace(evt.BankCountryCode) != "" {
		rec.BankCountryCode = strings.ToUpper(strings.TrimSpace(evt.BankCountryCode))
	}
	if strings.TrimSpace(evt.IBANHash) != "" {
		rec.IBANHash = strings.TrimSpace(evt.IBANHash)
	}

	if rec.GrossAmountMinor == 0 {
		switch {
		case checkout != nil && checkout.GrossAmountMinor > 0:
			rec.NetAmountMinor = checkout.NetAmountMinor
			rec.VATAmountMinor = checkout.VATAmountMinor
			rec.GrossAmountMinor = checkout.GrossAmountMinor
			rec.VATRateBps = checkout.VATRateBps
			rec.FXRateMicros = checkout.FXRateMicros
		case existingSub != nil && existingSub.GrossAmountMinor > 0:
			rec.NetAmountMinor = existingSub.NetAmountMinor
			rec.VATAmountMinor = existingSub.VATAmountMinor
			rec.GrossAmountMinor = existingSub.GrossAmountMinor
			rec.VATRateBps = existingSub.VATRateBps
			// Recurring non-EUR renewal: MUST fetch authoritative FX rate (never silently hardcode 1:1).
			if rec.Currency == billing_models.CurrencyEUR {
				rec.FXRateMicros = FXRateMicrosScale
			} else {
				asOf := time.UnixMilli(nowMs).UTC()
				if evt.OccurredAtMs > 0 {
					asOf = time.UnixMilli(evt.OccurredAtMs).UTC()
				}
				fxQuote, errFX := s.deps.FXProvider.GetRate(ctx, rec.Currency, billing_models.CurrencyEUR, asOf, FXUseCaseTaxAccounting)
				if errFX != nil {
					return billing_models.PaymentRecord{}, errFX
				}
				rec.FXRateMicros = fxQuote.RateMicros
			}
		case evt.AmountMinor > 0:
			rec.GrossAmountMinor = evt.AmountMinor
			rec.NetAmountMinor = evt.AmountMinor
			rec.VATAmountMinor = 0
			rec.VATRateBps = 0
			if rec.Currency == billing_models.CurrencyEUR {
				rec.FXRateMicros = FXRateMicrosScale
			} else {
				asOf := time.UnixMilli(nowMs).UTC()
				if evt.OccurredAtMs > 0 {
					asOf = time.UnixMilli(evt.OccurredAtMs).UTC()
				}
				fxQuote, errFX := s.deps.FXProvider.GetRate(ctx, rec.Currency, billing_models.CurrencyEUR, asOf, FXUseCaseTaxAccounting)
				if errFX != nil {
					return billing_models.PaymentRecord{}, errFX
				}
				rec.FXRateMicros = fxQuote.RateMicros
			}
		}
	}
	if rec.FXRateMicros <= 0 {
		if rec.Currency == billing_models.CurrencyEUR {
			rec.FXRateMicros = FXRateMicrosScale
		} else {
			return billing_models.PaymentRecord{}, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeBillingFXRateUnavailable,
				"Positive FX rate micros is required for non-EUR payment.",
				nil,
			)
		}
	}
	if rec.EURNetAmountMinor == 0 && rec.NetAmountMinor > 0 {
		eurNet, errConv := ConvertToEURMinor(rec.NetAmountMinor, rec.FXRateMicros)
		if errConv != nil {
			return billing_models.PaymentRecord{}, errConv
		}
		rec.EURNetAmountMinor = eurNet
	}

	switch evt.EventType {
	case billing_models.EventPaymentSettled:
		if rec.SettledAtMs == 0 {
			rec.SettledAtMs = evt.OccurredAtMs
		}
		rec.FailureReason = ""
		rec.FailureRecoverable = false
	case billing_models.EventPaymentFailedRecover:
		rec.FailureReason = strings.TrimSpace(evt.FailureReason)
		rec.FailureRecoverable = true
	case billing_models.EventPaymentFailedPermanent, billing_models.EventPaymentChargeback:
		rec.FailureReason = strings.TrimSpace(evt.FailureReason)
		rec.FailureRecoverable = false
	}

	return rec, nil
}

func (s *Service) lookupMandateTx(ctx context.Context, tx *sql.Tx, provider, ref string) (*billing_models.MandateRecord, error) {
	m, err := s.deps.GetMandateByExternalRefTx(ctx, tx, provider, ref)
	if err != nil {
		if isNotFoundAppError(err) {
			return nil, nil
		}
		return nil, err
	}
	return m, nil
}

func (s *Service) lookupPaymentByRefTx(ctx context.Context, tx *sql.Tx, provider, ref string) (*billing_models.PaymentRecord, error) {
	p, err := s.deps.GetPaymentByExternalRefTx(ctx, tx, provider, ref)
	if err != nil {
		if isNotFoundAppError(err) {
			return nil, nil
		}
		return nil, err
	}
	return p, nil
}

func (s *Service) lookupSubscriptionByRefTx(ctx context.Context, tx *sql.Tx, provider, ref string) (*billing_models.SubscriptionRecord, error) {
	sub, err := s.deps.GetSubscriptionByExternalRefTx(ctx, tx, provider, ref)
	if err != nil {
		if isNotFoundAppError(err) {
			return nil, nil
		}
		return nil, err
	}
	return sub, nil
}

func (s *Service) lookupCheckoutByRefTx(ctx context.Context, tx *sql.Tx, provider, ref string) (*billing_models.CheckoutRecord, error) {
	chk, err := s.deps.GetCheckoutByExternalRefTx(ctx, tx, provider, ref)
	if err != nil {
		if isNotFoundAppError(err) {
			return nil, nil
		}
		return nil, err
	}
	return chk, nil
}

func targetMandateStatusForEvent(eventType string) (string, bool) {
	switch strings.TrimSpace(eventType) {
	case billing_models.EventMandateCreated:
		return billing_models.MandateStatusPending, true
	case billing_models.EventMandateActive:
		return billing_models.MandateStatusActive, true
	case billing_models.EventMandateCancelled:
		return billing_models.MandateStatusCancelled, true
	case billing_models.EventMandateFailed:
		return billing_models.MandateStatusFailed, true
	case billing_models.EventMandateExpired:
		return billing_models.MandateStatusExpired, true
	default:
		return "", false
	}
}

func (s *Service) reconcileWebhookRefundTx(
	ctx context.Context,
	tx *sql.Tx,
	evt billing_models.CanonicalWebhookEvent,
	existingPay billing_models.PaymentRecord,
) (string, int64, error) {
	extRef := strings.TrimSpace(evt.ExternalRefundRef)
	var matched *billing_models.RefundRecord
	if extRef != "" {
		found, errF := s.deps.GetRefundByExternalRefTx(ctx, tx, evt.Provider, extRef)
		if errF != nil && !isNotFoundAppError(errF) {
			return "", 0, errF
		}
		matched = found
	}

	if matched != nil {
		if matched.Status != billing_models.RefundStatusSucceeded {
			if _, errUpd := s.deps.UpdateRefundStatusTx(ctx, tx, matched.ID, billing_models.RefundStatusSucceeded, extRef); errUpd != nil {
				return "", 0, errUpd
			}
		}
	} else {
		// Check if webhook corresponds to an externally initiated refund (e.g. PSP dashboard)
		// or a sequential partial refund.
		currentSucceeded, errSum0 := s.deps.SumSucceededRefundedAmountTx(ctx, tx, existingPay.ID)
		if errSum0 != nil {
			return "", 0, errSum0
		}
		evtAmt := evt.AmountMinor
		if evtAmt <= 0 {
			evtAmt = existingPay.GrossAmountMinor - currentSucceeded
		}
		if evtAmt > 0 && currentSucceeded < existingPay.GrossAmountMinor {
			remaining := existingPay.GrossAmountMinor - currentSucceeded
			if evtAmt > remaining {
				evtAmt = remaining
			}
			if evtAmt > 0 {
				_, errIns := s.deps.InsertRefundTx(ctx, tx, billing_models.RefundRecord{
					PaymentID:         existingPay.ID,
					IdempotencyKey:    "webhook:" + strings.TrimSpace(evt.EventID),
					Provider:          evt.Provider,
					ExternalRefundRef: extRef,
					RequestedFull:     evtAmt == existingPay.GrossAmountMinor,
					RequestHash:       computeRefundRequestHash(existingPay.ID, evtAmt, firstNonEmpty(evt.FailureReason, "webhook_refund")),
					AmountMinor:       evtAmt,
					Currency:          existingPay.Currency,
					Reason:            firstNonEmpty(evt.FailureReason, "Webhook refund"),
					Status:            billing_models.RefundStatusSucceeded,
				})
				if errIns != nil {
					return "", 0, errIns
				}
			}
		}
	}

	totalSucceeded, errSum := s.deps.SumSucceededRefundedAmountTx(ctx, tx, existingPay.ID)
	if errSum != nil {
		return "", 0, errSum
	}
	if totalSucceeded > 0 && totalSucceeded < existingPay.GrossAmountMinor {
		return billing_models.PayStatusPartiallyRefunded, totalSucceeded, nil
	}
	if totalSucceeded == 0 && evt.AmountMinor > 0 && evt.AmountMinor < existingPay.GrossAmountMinor {
		return billing_models.PayStatusPartiallyRefunded, evt.AmountMinor, nil
	}
	return billing_models.PayStatusRefunded, totalSucceeded, nil
}

func (s *Service) lookupSubscriptionByCandidatesTx(ctx context.Context, tx *sql.Tx, provider string, refs ...string) (*billing_models.SubscriptionRecord, error) {
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		trimmed := strings.TrimSpace(ref)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		sub, err := s.lookupSubscriptionByRefTx(ctx, tx, provider, trimmed)
		if err != nil {
			return nil, err
		}
		if sub != nil {
			return sub, nil
		}
	}
	return nil, nil
}

func (s *Service) lookupCheckoutByCandidatesTx(ctx context.Context, tx *sql.Tx, provider string, refs ...string) (*billing_models.CheckoutRecord, error) {
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		trimmed := strings.TrimSpace(ref)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		chk, err := s.lookupCheckoutByRefTx(ctx, tx, provider, trimmed)
		if err != nil {
			return nil, err
		}
		if chk != nil {
			return chk, nil
		}
	}
	return nil, nil
}

func computeRefundRequestHash(paymentID, amountMinor int64, reason string) string {
	raw := fmt.Sprintf("refund:v1|%d|%d|%s", paymentID, amountMinor, strings.TrimSpace(reason))
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func isDefinitiveRefundRejection(err error) bool {
	appErr, ok := numan_error.AsAppError(err)
	if !ok {
		return false
	}
	switch appErr.HTTPStatus {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

func mapPaymentStatusToWebhookEvent(status string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case billing_models.StatusPaymentSettled, billing_models.EventPaymentSettled:
		return billing_models.EventPaymentSettled, true
	case billing_models.StatusPaymentFailedRecover, billing_models.EventPaymentFailedRecover:
		return billing_models.EventPaymentFailedRecover, true
	case billing_models.PayStatusFailed, billing_models.StatusPaymentFailedPermanent, billing_models.EventPaymentFailedPermanent:
		return billing_models.EventPaymentFailedPermanent, true
	case billing_models.StatusPaymentPartiallyRefunded, billing_models.StatusPaymentRefunded, billing_models.EventPaymentRefunded:
		return billing_models.EventPaymentRefunded, true
	case billing_models.StatusPaymentChargeback, billing_models.EventPaymentChargeback:
		return billing_models.EventPaymentChargeback, true
	default:
		return "", false
	}
}

func mapMandateStatusToWebhookEvent(status string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case billing_models.StatusMandateActive, billing_models.EventMandateActive:
		return billing_models.EventMandateActive, true
	case billing_models.StatusMandateCancelled, billing_models.EventMandateCancelled:
		return billing_models.EventMandateCancelled, true
	case billing_models.StatusMandateFailed, billing_models.EventMandateFailed:
		return billing_models.EventMandateFailed, true
	case billing_models.StatusMandateExpired, billing_models.EventMandateExpired:
		return billing_models.EventMandateExpired, true
	default:
		return "", false
	}
}

func mapWebhookTransientError(err error) error {
	if err == nil {
		return nil
	}
	if appErr, ok := numan_error.AsAppError(err); ok {
		// Preserve deterministic 4xx payload errors; wrap DB/5xx errors as 503 so PSP retries.
		if appErr.HTTPStatus >= 400 && appErr.HTTPStatus < 500 {
			return appErr
		}
	}
	return numan_error.NewAppError(
		http.StatusServiceUnavailable,
		numan_error.CodeServiceUnavailable,
		"Billing persistence temporarily unavailable; retry webhook delivery.",
		err,
	)
}

func isNotFoundAppError(err error) bool {
	if err == nil {
		return false
	}
	appErr, ok := numan_error.AsAppError(err)
	if !ok {
		return false
	}
	return appErr.HTTPStatus == http.StatusNotFound ||
		appErr.Code == numan_error.CodeNotFound ||
		appErr.Code == numan_error.CodeBillingInvoiceNotFound ||
		appErr.Code == numan_error.CodeBillingSubscriptionNotFound
}

func resolvePlanPeriodMs(planCode string) int64 {
	days := defaultFallbackPeriodDays
	if plan, err := LookupPlan(planCode); err == nil && plan.PeriodDays > 0 {
		days = plan.PeriodDays
	}
	return (time.Duration(days) * 24 * time.Hour).Milliseconds()
}

func computeCanonicalWebhookSHA256(evt billing_models.CanonicalWebhookEvent) string {
	canonical := fmt.Sprintf(
		"%s|%s|%s|%s|%s|%d|%s|%s|%s|%s|%s|%d",
		evt.Version,
		strings.TrimSpace(evt.EventID),
		strings.ToLower(strings.TrimSpace(evt.Provider)),
		strings.TrimSpace(evt.ExternalRefID),
		strings.TrimSpace(evt.EventType),
		evt.AmountMinor,
		strings.ToUpper(strings.TrimSpace(evt.Currency)),
		strings.ToUpper(strings.TrimSpace(evt.BankCountryCode)),
		strings.TrimSpace(evt.IBANHash),
		strings.TrimSpace(evt.MandateRUM),
		strings.TrimSpace(evt.FailureReason),
		evt.OccurredAtMs,
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func resolveUserID(ptrs ...*int64) *int64 {
	for _, p := range ptrs {
		if p != nil && *p > 0 {
			v := *p
			return &v
		}
	}
	return nil
}

func mandateUserID(m *billing_models.MandateRecord) *int64 {
	if m == nil {
		return nil
	}
	return m.UserID
}

func subUserID(sub *billing_models.SubscriptionRecord) *int64 {
	if sub == nil {
		return nil
	}
	return sub.UserID
}

func checkoutUserID(c *billing_models.CheckoutRecord) *int64 {
	if c == nil {
		return nil
	}
	return c.UserID
}

func checkoutCurrency(c *billing_models.CheckoutRecord) string {
	if c == nil {
		return ""
	}
	return c.Currency
}

func subCurrency(sub *billing_models.SubscriptionRecord) string {
	if sub == nil {
		return ""
	}
	return sub.Currency
}

func checkoutCountry(c *billing_models.CheckoutRecord) string {
	if c == nil {
		return ""
	}
	return c.TaxCountryCode
}

func subCountry(sub *billing_models.SubscriptionRecord) string {
	if sub == nil {
		return ""
	}
	return sub.TaxCountryCode
}

func isAnnualSubscription(sub billing_models.SubscriptionRecord) bool {
	if plan, err := LookupPlan(sub.PlanCode); err == nil {
		return plan.PeriodDays >= 365
	}
	if sub.CurrentPeriodStartMs > 0 && sub.CurrentPeriodEndMs > sub.CurrentPeriodStartMs {
		const annualThresholdMs = int64(300) * 24 * int64(time.Hour/time.Millisecond)
		return (sub.CurrentPeriodEndMs - sub.CurrentPeriodStartMs) >= annualThresholdMs
	}
	return false
}

func computeEvidenceHash(ipCountry, bankCountry, thirdType, thirdCountry string) string {
	return computeCountryProofHash(CountryProofResolution{
		IPCountryCode:         strings.ToUpper(strings.TrimSpace(ipCountry)),
		BankCountryCode:       strings.ToUpper(strings.TrimSpace(bankCountry)),
		ThirdProofType:        strings.TrimSpace(thirdType),
		ThirdProofCountryCode: strings.ToUpper(strings.TrimSpace(thirdCountry)),
		ResolvedCountryCode:   strings.ToUpper(strings.TrimSpace(ipCountry)),
		DecisionPolicy:        "settlement_bank_country_recorded",
	})
}

func humanizeBillingMode(mode string) string {
	switch strings.TrimSpace(mode) {
	case billing_models.ModeRecurring:
		return "Abonnement à reconduction automatique"
	case billing_models.ModeOneOff:
		return "Paiement unique"
	default:
		return mode
	}
}

func humanizeFrenchBool(v bool) string {
	if v {
		return "Oui"
	}
	return "Non"
}

func humanizeSubscriptionStatus(status string) string {
	switch strings.TrimSpace(status) {
	case billing_models.SubStatusCancelledAtPeriodEnd:
		return "Résilié à la fin de la période en cours"
	case billing_models.SubStatusExpired:
		return "Résilié immédiatement"
	case billing_models.SubStatusSuspended:
		return "Suspendu"
	case billing_models.SubStatusRevokedChargeback:
		return "Révoqué suite à un rejet bancaire"
	default:
		return status
	}
}
