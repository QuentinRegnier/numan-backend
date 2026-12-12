package billing_service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/google/uuid"
)

// ChargebackHardBanHook decouples billing_service from admin_service to execute permanent account
// bans upon SEPA/card chargeback without introducing import cycles.
type ChargebackHardBanHook func(ctx context.Context, userID int64, reason string, paymentID int64) error

var (
	defaultChargebackBanMu   sync.RWMutex
	defaultChargebackBanHook ChargebackHardBanHook
)

// SetDefaultChargebackHardBanHook registers the production hard-ban callback invoked on chargebacks.
func SetDefaultChargebackHardBanHook(fn ChargebackHardBanHook) {
	defaultChargebackBanMu.Lock()
	defaultChargebackBanHook = fn
	defaultChargebackBanMu.Unlock()
}

func getDefaultChargebackHardBanHook() ChargebackHardBanHook {
	defaultChargebackBanMu.RLock()
	defer defaultChargebackBanMu.RUnlock()
	return defaultChargebackBanHook
}

func buildInvoiceURL(appBaseURL string, invoiceID int64) string {
	base := strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	if base == "" {
		base = "https://numan.app"
	}
	return fmt.Sprintf("%s/settings/billing/invoices/%d", base, invoiceID)
}

func buildBillingSettingsURL(appBaseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	if base == "" {
		base = "https://numan.app"
	}
	return base + "/settings/billing"
}

func humanizePlanCodeFR(planCode string) string {
	switch strings.ToLower(strings.TrimSpace(planCode)) {
	case PlanCodePlusMonthly:
		return "Numan Plus — Mensuel"
	case PlanCodePlusAnnual:
		return "Numan Plus — Annuel"
	case PlanCodePremiumMonthly:
		return "Numan Premium — Mensuel"
	case PlanCodePremiumAnnual:
		return "Numan Premium — Annuel"
	case PlanCodePlusPass30D:
		return "Numan Plus — Pass 30 jours"
	case PlanCodePremiumPass30D:
		return "Numan Premium — Pass 30 jours"
	default:
		if plan, err := LookupPlan(planCode); err == nil && strings.TrimSpace(plan.Description) != "" {
			return plan.Description
		}
		return strings.TrimSpace(planCode)
	}
}

func formatMinorForEmail(minor int64, currency string) string {
	return formatMinorUnits(minor, currency)
}

// ============================================================================
// 1. REAL RECURRING RENEWALS (M+1 OFF-SESSION MANDATE DEBIT ENGINE)
// ============================================================================

// ProcessRecurringRenewals finds active recurring subscriptions whose current period has ended,
// reserves a deterministic payment row (Reserve-Before-Call), and initiates an off-session charge
// through serverless/payment (POST /internal/payment/v1/charges).
func (s *Service) ProcessRecurringRenewals(ctx context.Context) (int, error) {
	if s.deps.ListSubscriptionsDueForRenewal == nil || s.deps.PaymentClient == nil {
		return 0, nil
	}
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	due, err := s.deps.ListSubscriptionsDueForRenewal(ctx, nowMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("recurring_renewals", "error")
		return 0, err
	}

	processed := 0
	var errs []error
	for _, sub := range due {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		if sub.CancelAtPeriodEnd || sub.Mode != billing_models.ModeRecurring || sub.MandateID == nil || *sub.MandateID <= 0 {
			continue
		}
		idemKey := fmt.Sprintf("renewal:%d:%d", sub.ID, sub.CurrentPeriodEndMs)
		desc := "Numan Subscription Renewal"
		if plan, errPlan := LookupPlan(sub.PlanCode); errPlan == nil {
			desc = plan.Description + " (Renewal)"
		}
		if errDebit := s.initiateMandateDebit(ctx, sub, idemKey, desc); errDebit != nil {
			errs = append(errs, errDebit)
			continue
		}
		processed++
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("recurring_renewals", "error")
	} else {
		metrics.RecordBillingReconciliation("recurring_renewals", "ok")
	}
	return processed, joinedErr
}

// initiateMandateDebit executes a Reserve-Before-Call off-session mandate debit for a renewal or retry.
func (s *Service) initiateMandateDebit(ctx context.Context, sub billing_models.SubscriptionRecord, idempotencyKey, description string) error {
	if sub.MandateID == nil || *sub.MandateID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Subscription has no linked mandate.", nil)
	}
	mandate, errMnd := s.deps.GetMandateByID(ctx, *sub.MandateID)
	if errMnd != nil {
		return errMnd
	}
	if mandate == nil || mandate.Status != billing_models.MandateStatusActive {
		return numan_error.NewConflict(numan_error.CodeBillingInvalidTransition, "Linked mandate is not active.", nil)
	}

	nowUTC := s.deps.NowFn().UTC()
	fxRateMicros := FXRateMicrosScale
	if !strings.EqualFold(sub.Currency, billing_models.CurrencyEUR) && s.deps.FXProvider != nil {
		fxQuote, errFX := s.deps.FXProvider.GetRate(ctx, sub.Currency, billing_models.CurrencyEUR, nowUTC, FXUseCaseTaxAccounting)
		if errFX != nil {
			return errFX
		}
		fxRateMicros = fxQuote.RateMicros
	}
	eurNet, errConv := ConvertToEURMinor(sub.NetAmountMinor, fxRateMicros)
	if errConv != nil {
		return errConv
	}

	subID := sub.ID
	var (
		reserved billing_models.PaymentRecord
		created  bool
	)
	if errRes := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		reserved, created, err = s.deps.ReserveRecurringPaymentTx(ctx, tx, billing_models.PaymentRecord{
			UserID:            sub.UserID,
			SubscriptionID:    &subID,
			Provider:          sub.Provider,
			IdempotencyKey:    idempotencyKey,
			Status:            billing_models.PayStatusInitiated,
			Currency:          sub.Currency,
			NetAmountMinor:    sub.NetAmountMinor,
			VATAmountMinor:    sub.VATAmountMinor,
			GrossAmountMinor:  sub.GrossAmountMinor,
			VATRateBps:        sub.VATRateBps,
			FXRateMicros:      fxRateMicros,
			EURNetAmountMinor: eurNet,
			TaxCountryCode:    sub.TaxCountryCode,
			BankCountryCode:   mandate.BankCountryCode,
			IBANHash:          mandate.IBANHash,
		})
		return err
	}); errRes != nil {
		return errRes
	}
	if !created {
		// Another worker/cycle already reserved this deterministic renewal/retry key.
		return nil
	}

	var uid int64
	if sub.UserID != nil {
		uid = *sub.UserID
	}
	chargeRes, errCharge := s.deps.PaymentClient.ChargeMandate(ctx, billing_models.RecurringChargeCommand{
		Version:             billing_models.ContractVersionV1,
		IdempotencyKey:      idempotencyKey,
		Provider:            sub.Provider,
		ExternalMandateRef:  mandate.ExternalMandateRef,
		ExternalCustomerRef: mandate.ExternalCustomerRef,
		SubscriptionID:      sub.ID,
		UserID:              uid,
		AmountMinor:         sub.GrossAmountMinor,
		Currency:            sub.Currency,
		Description:         description,
		Metadata: map[string]string{
			"plan_code":       sub.PlanCode,
			"subscription_id": strconv.FormatInt(sub.ID, 10),
		},
	})
	if errCharge != nil {
		// Mark failed ONLY on definitive 4xx provider rejection; keep initiated/pending on 5xx/timeout for reconciliation.
		if appErr, ok := numan_error.AsAppError(errCharge); ok && appErr.HTTPStatus >= 400 && appErr.HTTPStatus < 500 {
			if errFin := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
				_, e := s.deps.FinalizeRecurringPaymentTx(ctx, tx, reserved.ID, "", billing_models.PayStatusFailed, appErr.Message, false)
				return e
			}); errFin != nil {
				numan_log.Warn(ctx).Err(errFin).Int64("payment_id", reserved.ID).Msg("billing_recurring_charge_mark_failed_error")
			}
		}
		return errCharge
	}

	targetStatus := billing_models.PayStatusPendingSettlement
	if chargeRes.Status == billing_models.PayStatusFailed {
		targetStatus = billing_models.PayStatusFailed
	}
	if errFin := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		_, e := s.deps.FinalizeRecurringPaymentTx(ctx, tx, reserved.ID, chargeRes.ExternalPaymentRef, targetStatus, "", false)
		return e
	}); errFin != nil {
		return errFin
	}

	// If the PSP settled synchronously (e.g. instant card/mock), immediately drive the canonical settlement flow.
	if chargeRes.Status == billing_models.PayStatusSettled {
		_, errProc := s.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version:         billing_models.ContractVersionV1,
			EventID:         "sync-charge:" + chargeRes.ExternalPaymentRef,
			Provider:        sub.Provider,
			ExternalRefID:   chargeRes.ExternalPaymentRef,
			MandateRefID:    mandate.ExternalMandateRef,
			CustomerRefID:   mandate.ExternalCustomerRef,
			EventType:       billing_models.EventPaymentSettled,
			AmountMinor:     sub.GrossAmountMinor,
			Currency:        sub.Currency,
			BankCountryCode: mandate.BankCountryCode,
			IBANHash:        mandate.IBANHash,
			OccurredAtMs:    chargeRes.CreatedAtMs,
		})
		return errProc
	}
	return nil
}

// ============================================================================
// 2. HOT-SWAPPABLE PRE-EXPIRY REMINDERS (NON-RENEWING PASSES & CANCELLED SUBS)
// ============================================================================

// SendExpiryReminders notifies users before a one-off pass or cancelled_at_period_end subscription
// expires without automatic renewal. Controlled hot-swappably via BILLING_EMAIL_EXPIRY_REMINDER_ENABLED
// and BILLING_EXPIRY_REMINDER_DAYS.
func (s *Service) SendExpiryReminders(ctx context.Context) (int, error) {
	flags := variables.GetBillingFeatureFlags()
	if !flags.EmailExpiryReminder || s.deps.ListExpiryReminderDue == nil {
		return 0, nil
	}
	days := flags.ExpiryReminderDays
	if days <= 0 {
		days = 3
	}
	nowMs := s.deps.NowFn().UTC().UnixMilli()
	windowEndMs := nowMs + (time.Duration(days) * 24 * time.Hour).Milliseconds()

	due, err := s.deps.ListExpiryReminderDue(ctx, nowMs, windowEndMs, defaultReconciliationBatchLimit)
	if err != nil {
		metrics.RecordBillingReconciliation("expiry_reminders", "error")
		return 0, err
	}

	sent := 0
	var errs []error
	for _, sub := range due {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		if sub.UserID == nil || *sub.UserID <= 0 {
			continue
		}
		addr, errLookup := s.deps.LookupUserEmail(ctx, *sub.UserID)
		if errLookup != nil || strings.TrimSpace(addr) == "" {
			continue
		}
		// Persist claim BEFORE dispatching email so retries cannot spam duplicate alerts.
		if s.deps.MarkExpiryReminderSent != nil {
			if errMark := s.deps.MarkExpiryReminderSent(ctx, sub.ID, nowMs); errMark != nil {
				errs = append(errs, errMark)
				continue
			}
		}
		reasonText := "le renouvellement automatique n'est pas activé sur cette formule"
		if sub.Status == billing_models.SubStatusCancelledAtPeriodEnd {
			reasonText = "tu as désactivé le renouvellement automatique de ton abonnement"
		}
		if errMail := s.deps.SendEmail(ctx, addr, billingEmailTemplateExpiryRem, "Ton accès Numan arrive bientôt à expiration", map[string]any{
			"PlanLabel":     humanizePlanCodeFR(sub.PlanCode),
			"PeriodEndUTC":  time.UnixMilli(sub.CurrentPeriodEndMs).UTC().Format("02/01/2006"),
			"ReasonSummary": reasonText,
			"SettingsURL":   buildBillingSettingsURL(flags.AppBaseURL),
		}); errMail != nil {
			errs = append(errs, errMail)
			continue
		}
		sent++
	}

	joinedErr := numan_error.Join(errs...)
	if joinedErr != nil {
		metrics.RecordBillingReconciliation("expiry_reminders", "error")
	} else {
		metrics.RecordBillingReconciliation("expiry_reminders", "ok")
	}
	return sent, joinedErr
}

// ============================================================================
// 3. PUBLIC PAYWALL PRICE CATALOG, PAYMENT HISTORY & CREDIT NOTE DOWNLOAD
// ============================================================================

// ListPublicPrices returns customer-selectable plans/passes for the paywall, dynamically filtered
// by hot-swappable flags (BILLING_ALLOW_ONE_OFF_PASSES, BILLING_ALLOW_AUTO_RENEW_TOGGLE).
func (s *Service) ListPublicPrices(ctx context.Context, req billing_models.ListPublicPricesRequest) (billing_models.ListPublicPricesResponse, error) {
	if err := req.Validate(); err != nil {
		return billing_models.ListPublicPricesResponse{}, err
	}
	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currency == "" {
		currency = billing_models.CurrencyEUR
	}

	flags := variables.GetBillingFeatureFlags()
	plans := ListPlans()
	items := make([]billing_models.PublicPriceItem, 0, len(plans))
	for _, p := range plans {
		if p.Mode == billing_models.ModeOneOff && !flags.AllowOneOffPasses {
			continue
		}
		gross, errGross := PlanGrossAmountMinor(p, currency)
		if errGross != nil {
			continue
		}
		isRec := p.Mode == billing_models.ModeRecurring
		items = append(items, billing_models.PublicPriceItem{
			PlanCode:         p.PlanCode,
			Tier:             p.Tier,
			Mode:             p.Mode,
			PeriodDays:       p.PeriodDays,
			Currency:         currency,
			GrossAmountMinor: gross,
			Description:      p.Description,
			AutoRenewDefault: isRec,
			AutoRenewToggle:  isRec && flags.AllowAutoRenewToggle,
		})
	}
	return billing_models.ListPublicPricesResponse{
		Currency:             currency,
		AllowOneOffPasses:    flags.AllowOneOffPasses,
		AllowAutoRenewToggle: flags.AllowAutoRenewToggle,
		Prices:               items,
	}, nil
}

// ListUserPayments returns the authenticated user's paginated payment history enriched with
// direct invoice and credit-note download metadata for the settings screen.
func (s *Service) ListUserPayments(ctx context.Context, userID int64, req billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error) {
	if userID <= 0 {
		return billing_models.ListPaymentsResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	if err := req.Validate(); err != nil {
		return billing_models.ListPaymentsResponse{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	payments, err := s.deps.ListUserPayments(ctx, userID, limit, req.Offset)
	if err != nil {
		return billing_models.ListPaymentsResponse{}, err
	}
	return billing_models.ListPaymentsResponse{
		Payments: payments,
		Limit:    limit,
		Offset:   req.Offset,
	}, nil
}

// DownloadUserCreditNotePDF fetches an archived credit note PDF from the MinIO Billing Vault
// after strictly enforcing owner authorization and SHA-256 content integrity.
func (s *Service) DownloadUserCreditNotePDF(ctx context.Context, userID, creditNoteID int64) ([]byte, string, error) {
	if userID <= 0 || creditNoteID <= 0 {
		return nil, "", numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id and credit_note_id are required.", nil)
	}
	cn, err := s.deps.GetCreditNoteByID(ctx, creditNoteID)
	if err != nil {
		return nil, "", err
	}
	if cn == nil || cn.UserID == nil || *cn.UserID != userID {
		return nil, "", numan_error.NewForbidden(numan_error.CodeForbidden, "You do not have access to this credit note.", nil)
	}
	if cn.ArchiveStatus != billing_models.ArchiveStatusArchived || strings.TrimSpace(cn.PDFStorageKey) == "" {
		return nil, "", numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingVaultError,
			"Credit note PDF is still being archived. Please retry shortly.",
			nil,
		)
	}
	pdfBytes, errGet := s.deps.VaultStore.GetPDF(ctx, cn.PDFStorageKey)
	if errGet != nil {
		return nil, "", errGet
	}
	if strings.TrimSpace(cn.PDFSHA256) != "" {
		sum := sha256.Sum256(pdfBytes)
		actual := hex.EncodeToString(sum[:])
		if !strings.EqualFold(actual, strings.TrimSpace(cn.PDFSHA256)) {
			return nil, "", numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeBillingVaultError,
				"Credit note integrity verification failed.",
				numan_error.Errorf("credit note %s sha256 mismatch", cn.CreditNoteNumber),
			)
		}
	}
	return pdfBytes, cn.CreditNoteNumber + ".pdf", nil
}

// ============================================================================
// 4. GENERIC COMMERCE CATALOG & ORDERS (PRODUCTS / ORDERS / ORDER ITEMS)
// ============================================================================

// AdminUpsertProduct creates or updates a product entry in billing.products.
func (s *Service) AdminUpsertProduct(ctx context.Context, actorUserID int64, req billing_models.AdminUpsertProductRequest) (billing_models.ProductRecord, error) {
	if errAuth := s.authorizePriceAdmin(ctx, actorUserID); errAuth != nil {
		return billing_models.ProductRecord{}, errAuth
	}
	if err := req.Validate(); err != nil {
		return billing_models.ProductRecord{}, err
	}
	prodID := strings.TrimSpace(req.ID)
	if prodID == "" {
		prodID = uuid.NewString()
	} else if _, errParse := uuid.Parse(prodID); errParse != nil {
		return billing_models.ProductRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid product UUID.", errParse)
	}
	active := true
	if req.Active != nil {
		active = *req.Active
	}
	var saved billing_models.ProductRecord
	if err := s.deps.WithTx(ctx, func(tx *sql.Tx) error {
		var errUp error
		saved, errUp = s.deps.UpsertProductTx(ctx, tx, billing_models.ProductRecord{
			ID:           prodID,
			SKU:          strings.TrimSpace(req.SKU),
			Kind:         strings.ToLower(strings.TrimSpace(req.Kind)),
			Name:         strings.TrimSpace(req.Name),
			Description:  strings.TrimSpace(req.Description),
			PlanCode:     strings.TrimSpace(req.PlanCode),
			PriceID:      req.PriceID,
			Active:       active,
			MetadataJSON: req.MetadataJSON,
		})
		return errUp
	}); err != nil {
		return billing_models.ProductRecord{}, err
	}
	return saved, nil
}

// ListProducts returns catalog products (filtered by activeOnly=true for customer calls and honoring BILLING_ALLOW_ONE_OFF_PASSES).
func (s *Service) ListProducts(ctx context.Context, req billing_models.ListProductsRequest, publicView bool) (billing_models.ListProductsResponse, error) {
	if err := req.Validate(); err != nil {
		return billing_models.ListProductsResponse{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	activeOnly := req.ActiveOnly
	if publicView {
		activeOnly = true
	}
	prods, err := s.deps.ListProducts(ctx, req.Kind, activeOnly, limit, req.Offset)
	if err != nil {
		return billing_models.ListProductsResponse{}, err
	}
	if publicView {
		flags := variables.GetBillingFeatureFlags()
		if !flags.AllowOneOffPasses {
			filtered := make([]billing_models.ProductRecord, 0, len(prods))
			for _, p := range prods {
				if p.Kind == billing_models.ProductKindPass {
					continue
				}
				filtered = append(filtered, p)
			}
			prods = filtered
		}
	}
	return billing_models.ListProductsResponse{
		Products: prods,
		Limit:    limit,
		Offset:   req.Offset,
	}, nil
}

// ListUserOrders returns paginated orders + order_items owned by userID.
func (s *Service) ListUserOrders(ctx context.Context, userID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	if userID <= 0 {
		return billing_models.ListOrdersResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	if err := req.Validate(); err != nil {
		return billing_models.ListOrdersResponse{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	orders, err := s.deps.ListOrders(ctx, userID, limit, req.Offset)
	if err != nil {
		return billing_models.ListOrdersResponse{}, err
	}
	return billing_models.ListOrdersResponse{
		Orders: orders,
		Limit:  limit,
		Offset: req.Offset,
	}, nil
}

// ListAdminOrders returns paginated commerce orders across all users for administrators.
func (s *Service) ListAdminOrders(ctx context.Context, actorUserID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	if errAuth := s.authorizePriceAdmin(ctx, actorUserID); errAuth != nil {
		return billing_models.ListOrdersResponse{}, errAuth
	}
	if err := req.Validate(); err != nil {
		return billing_models.ListOrdersResponse{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	orders, err := s.deps.ListOrders(ctx, 0, limit, req.Offset)
	if err != nil {
		return billing_models.ListOrdersResponse{}, err
	}
	return billing_models.ListOrdersResponse{
		Orders: orders,
		Limit:  limit,
		Offset: req.Offset,
	}, nil
}
