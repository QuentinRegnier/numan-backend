package billing_service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	miniogo "github.com/minio/minio-go/v7"
)

const (
	// maxBillingPDFDownloadBytes bounds PDF reads from the Billing Vault to prevent memory exhaustion.
	maxBillingPDFDownloadBytes int64 = 16 * 1024 * 1024

	// Document number sequence kinds matching billing.func_allocate_document_number.
	docKindInvoice    = "FAC"
	docKindCreditNote = "AVO"

	defaultInvoiceLineDescription = "Numan Digital Subscription Service"
	defaultPendingArchiveBatch    = 100
)

// BillingVaultStore abstracts the dedicated 10-year immutable financial PDF vault.
type BillingVaultStore interface {
	PutPDF(ctx context.Context, key string, data []byte, sha256Hex, docNumber string) error
	GetPDF(ctx context.Context, key string) ([]byte, error)
}

// MinioBillingVaultStore is the production BillingVaultStore backed EXCLUSIVELY by
// infraMinio.MinioBillingVaultClient and infraMinio.BillingVaultBucketName().
// It NEVER shares or touches the judicial legal vault pool.
type MinioBillingVaultStore struct {
	bucketOverride string
}

// NewMinioBillingVaultStore constructs a MinioBillingVaultStore using the isolated Billing Vault pool.
func NewMinioBillingVaultStore() *MinioBillingVaultStore {
	return &MinioBillingVaultStore{}
}

func (s *MinioBillingVaultStore) bucketName() string {
	if s != nil && strings.TrimSpace(s.bucketOverride) != "" {
		return strings.TrimSpace(s.bucketOverride)
	}
	return infraMinio.BillingVaultBucketName()
}

// PutPDF writes an immutable PDF document into the dedicated MinIO Billing Vault pool.
func (s *MinioBillingVaultStore) PutPDF(ctx context.Context, key string, data []byte, sha256Hex, docNumber string) error {
	cleanKey := strings.TrimLeft(strings.TrimSpace(key), "/")
	if cleanKey == "" || len(data) == 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid storage key and non-empty PDF payload are required.", nil)
	}
	client := infraMinio.MinioBillingVaultClient
	if client == nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingVaultError,
			"Billing PDF archive vault is not configured.",
			numan_error.New("minio billing vault client is nil"),
		)
	}

	bucket := s.bucketName()
	putOpts := miniogo.PutObjectOptions{
		ContentType:    "application/pdf",
		SendContentMd5: true,
		UserMetadata: map[string]string{
			"x-numan-sha256":     strings.ToLower(strings.TrimSpace(sha256Hex)),
			"x-numan-doc-number": strings.TrimSpace(docNumber),
		},
	}
	retentionMode := strings.ToUpper(strings.TrimSpace(os.Getenv("MINIO_BILLING_VAULT_RETENTION_MODE")))
	if retentionMode == "COMPLIANCE" || retentionMode == "GOVERNANCE" {
		mode := miniogo.Governance
		if retentionMode == "COMPLIANCE" {
			mode = miniogo.Compliance
		}
		retainUntil := time.UnixMilli(variables.BillingStatutoryRetentionUntilMs(time.Now().UTC())).UTC()
		putOpts.Mode = mode
		putOpts.RetainUntilDate = retainUntil
	}
	_, err := client.PutObject(
		ctx,
		bucket,
		cleanKey,
		bytes.NewReader(data),
		int64(len(data)),
		putOpts,
	)
	if err != nil {
		numan_log.Error(ctx).
			Err(err).
			Dep(numan_log.DepMinIO).
			Bucket(bucket).
			Str("storage_key", cleanKey).
			Str("doc_number", docNumber).
			Msg("billing_vault_put_pdf_failed")
		return numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingVaultError,
			"Failed to archive billing PDF in dedicated billing vault.",
			err,
		)
	}
	return nil
}

// GetPDF retrieves an archived PDF document from the dedicated MinIO Billing Vault pool.
func (s *MinioBillingVaultStore) GetPDF(ctx context.Context, key string) ([]byte, error) {
	cleanKey := strings.TrimLeft(strings.TrimSpace(key), "/")
	if cleanKey == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid storage key is required.", nil)
	}
	client := infraMinio.MinioBillingVaultClient
	if client == nil {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingVaultError,
			"Billing PDF archive vault is not configured.",
			numan_error.New("minio billing vault client is nil"),
		)
	}

	bucket := s.bucketName()
	obj, err := client.GetObject(ctx, bucket, cleanKey, miniogo.GetObjectOptions{})
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingVaultError,
			"Failed to open billing PDF from vault.",
			err,
		)
	}
	defer func() {
		_ = obj.Close()
	}()

	limited := io.LimitReader(obj, maxBillingPDFDownloadBytes+1)
	data, errRead := io.ReadAll(limited)
	if errRead != nil {
		if isBillingVaultNotFoundErr(errRead) {
			return nil, numan_error.NewNotFound(
				numan_error.CodeBillingInvoiceNotFound,
				"Archived billing PDF was not found in vault.",
				errRead,
			)
		}
		numan_log.Error(ctx).
			Err(errRead).
			Dep(numan_log.DepMinIO).
			Bucket(bucket).
			Str("storage_key", cleanKey).
			Msg("billing_vault_get_pdf_failed")
		return nil, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingVaultError,
			"Failed to read billing PDF from vault.",
			errRead,
		)
	}
	if int64(len(data)) > maxBillingPDFDownloadBytes {
		return nil, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingVaultError,
			"Archived billing PDF exceeded maximum allowed size.",
			nil,
		)
	}
	return data, nil
}

func isBillingVaultNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	resp := miniogo.ToErrorResponse(err)
	if resp.Code == "NoSuchKey" || resp.Code == "NoSuchBucket" || resp.StatusCode == http.StatusNotFound {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "nosuchkey") || strings.Contains(lower, "not found")
}

// LegalEntityConfig holds the seller identification block rendered onto statutory PDFs & emails.
type LegalEntityConfig struct {
	Name           string
	Address        string
	SIRET          string
	SIREN          string
	VATOrOSSID     string
	SEPACreditorID string
}

// DefaultLegalEntityConfig loads seller legal entity metadata from environment variables.
// Emits a warning in production if statutory seller identification (SIRET/SIREN) is missing.
func DefaultLegalEntityConfig() LegalEntityConfig {
	name := strings.TrimSpace(os.Getenv("BILLING_LEGAL_ENTITY_NAME"))
	if name == "" {
		name = "Numan SAS"
	}
	addr := strings.TrimSpace(os.Getenv("BILLING_LEGAL_ENTITY_ADDRESS"))
	if addr == "" {
		addr = "Paris, France"
	}
	siret := strings.TrimSpace(os.Getenv("BILLING_LEGAL_SIRET"))
	siren := strings.TrimSpace(os.Getenv("BILLING_LEGAL_SIREN"))
	if siret == "" && siren == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "production") {
			numan_log.Error(context.Background()).
				Msg("billing_legal_entity_siret_missing_in_production")
		}
		siret = "00000000000000"
		siren = "000000000"
	}
	vatID := strings.TrimSpace(os.Getenv("BILLING_LEGAL_VAT_OR_OSS_ID"))
	sepaICS := strings.TrimSpace(os.Getenv("BILLING_LEGAL_SEPA_CREDITOR_ID"))
	return LegalEntityConfig{
		Name:           name,
		Address:        addr,
		SIRET:          siret,
		SIREN:          siren,
		VATOrOSSID:     vatID,
		SEPACreditorID: sepaICS,
	}
}

// IssueInvoiceParams carries all authoritative inputs needed to issue an immutable FAC-YYYY-XXXXXX invoice.
type IssueInvoiceParams struct {
	UserID               *int64
	CustomerRefHash      string
	CustomerSnapshotJSON string
	PaymentID            int64
	SubscriptionID       *int64
	Provider             string
	ExternalRefID        string
	LineDescription      string
	Currency             string
	NetAmountMinor       int64
	VATAmountMinor       int64
	GrossAmountMinor     int64
	VATRateBps           int64
	FXRateMicros         int64
	EURNetAmountMinor    int64
	CustomerCountryCode  string
	OSSApplied           bool
	FranchiseApplied     bool
	LegalMention         string
	ServicePeriodStartMs int64
	ServicePeriodEndMs   int64
	IssuedAtMs           int64
	SettledAtMs          int64
}

// InvoiceServiceDeps defines injectable persistence and vault dependencies for InvoiceService.
type InvoiceServiceDeps struct {
	Vault                         BillingVaultStore
	LegalEntity                   LegalEntityConfig
	AllocateDocumentNumberTx      func(ctx context.Context, tx *sql.Tx, docKind string, fiscalYear int) (string, int64, error)
	InsertInvoiceTx               func(ctx context.Context, tx *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error)
	GetInvoiceByID                func(ctx context.Context, invoiceID int64) (*billing_models.InvoiceRecord, error)
	UpdateInvoiceArchive          func(ctx context.Context, invoiceID int64, storageKey, sha256Hex, archiveStatus string) error
	ListPendingArchiveInvoices    func(ctx context.Context, limit int) ([]billing_models.InvoiceRecord, error)
	InsertCreditNoteTx            func(ctx context.Context, tx *sql.Tx, rec billing_models.CreditNoteRecord) (billing_models.CreditNoteRecord, error)
	UpdateCreditNoteArchive       func(ctx context.Context, creditNoteID int64, storageKey, sha256Hex, archiveStatus string) error
	ListPendingArchiveCreditNotes func(ctx context.Context, limit int) ([]billing_models.CreditNoteRecord, error)
}

// InvoiceService manages gap-free invoice/credit-note issuance and MinIO Billing Vault archiving.
type InvoiceService struct {
	deps InvoiceServiceDeps
}

// NewInvoiceService builds an InvoiceService with production PostgreSQL & Billing Vault defaults.
func NewInvoiceService(deps InvoiceServiceDeps) *InvoiceService {
	if deps.Vault == nil {
		deps.Vault = NewMinioBillingVaultStore()
	}
	if strings.TrimSpace(deps.LegalEntity.Name) == "" {
		deps.LegalEntity = DefaultLegalEntityConfig()
	}
	if deps.AllocateDocumentNumberTx == nil {
		deps.AllocateDocumentNumberTx = postgres.FuncAllocateDocumentNumberTx
	}
	if deps.InsertInvoiceTx == nil {
		deps.InsertInvoiceTx = postgres.FuncInsertInvoiceTx
	}
	if deps.GetInvoiceByID == nil {
		deps.GetInvoiceByID = postgres.FuncGetInvoiceByIDPG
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
	if deps.UpdateCreditNoteArchive == nil {
		deps.UpdateCreditNoteArchive = postgres.FuncUpdateCreditNoteArchivePG
	}
	if deps.ListPendingArchiveCreditNotes == nil {
		deps.ListPendingArchiveCreditNotes = postgres.FuncListPendingArchiveCreditNotesPG
	}
	return &InvoiceService{deps: deps}
}

type invoiceCustomerSnapshot struct {
	CustomerRef     string `json:"customer_ref"`
	CountryCode     string `json:"country_code"`
	LineDescription string `json:"line_description,omitempty"`
}

// IssueInvoiceTx allocates a gap-free FAC-YYYY-XXXXXX document number, renders a deterministic PDF 1.4
// with SHA-256 digest, computes 10-year statutory retention, and inserts an immutable billing.invoices row
// inside the caller's ACID PostgreSQL transaction (archive_status = "pending").
func (s *InvoiceService) IssueInvoiceTx(
	ctx context.Context,
	tx *sql.Tx,
	params IssueInvoiceParams,
) (billing_models.InvoiceRecord, []byte, error) {
	if params.PaymentID <= 0 {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid payment_id is required to issue invoice.", nil)
	}
	if params.IssuedAtMs <= 0 {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Positive issued_at_ms is required to issue invoice.", nil)
	}
	currency := strings.ToUpper(strings.TrimSpace(params.Currency))
	if !billing_models.IsSupportedCurrency(currency) {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Unsupported invoice currency.", nil)
	}
	countryCode := strings.ToUpper(strings.TrimSpace(params.CustomerCountryCode))
	if !billing_models.IsValidISO2Country(countryCode) {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid customer_country_code is required for invoice.", nil)
	}
	if params.NetAmountMinor < 0 || params.VATAmountMinor < 0 || params.GrossAmountMinor < 0 {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invoice monetary amounts must be non-negative.", nil)
	}
	if params.FXRateMicros <= 0 {
		if currency == billing_models.CurrencyEUR {
			params.FXRateMicros = FXRateMicrosScale
		} else {
			return billing_models.InvoiceRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Positive fx_rate_micros is required for invoice.", nil)
		}
	}

	legalMention := strings.TrimSpace(params.LegalMention)
	if legalMention == "" {
		legalMention = deriveLegalMentionForTax(params.OSSApplied, params.FranchiseApplied, countryCode, params.VATRateBps)
	}
	lineDesc := strings.TrimSpace(params.LineDescription)
	if lineDesc == "" {
		lineDesc = defaultInvoiceLineDescription
	}

	customerRef := strings.TrimSpace(params.CustomerRefHash)
	if customerRef == "" {
		customerRef = deriveMinimizedCustomerRef(params.UserID, params.PaymentID)
	}

	snapshotJSON := strings.TrimSpace(params.CustomerSnapshotJSON)
	if snapshotJSON == "" {
		snapBytes, errSnap := json.Marshal(invoiceCustomerSnapshot{
			CustomerRef:     customerRef,
			CountryCode:     countryCode,
			LineDescription: lineDesc,
		})
		if errSnap != nil {
			return billing_models.InvoiceRecord{}, nil, numan_error.NewInternal(errSnap)
		}
		snapshotJSON = string(snapBytes)
	}

	fiscalYear := time.UnixMilli(params.IssuedAtMs).UTC().Year()
	docNumber, _, err := s.deps.AllocateDocumentNumberTx(ctx, tx, docKindInvoice, fiscalYear)
	if err != nil {
		return billing_models.InvoiceRecord{}, nil, err
	}

	storageKey := buildInvoiceStorageKey(fiscalYear, docNumber)
	pdfData := InvoicePDFData{
		LegalEntityName:      s.deps.LegalEntity.Name,
		LegalEntityAddress:   s.deps.LegalEntity.Address,
		SIRET:                s.deps.LegalEntity.SIRET,
		SIREN:                s.deps.LegalEntity.SIREN,
		VATOrOSSID:           s.deps.LegalEntity.VATOrOSSID,
		InvoiceNumber:        docNumber,
		IssuedAtMs:           params.IssuedAtMs,
		CustomerRef:          customerRef,
		CustomerCountryCode:  countryCode,
		ServicePeriodStartMs: params.ServicePeriodStartMs,
		ServicePeriodEndMs:   params.ServicePeriodEndMs,
		LineDescription:      lineDesc,
		Currency:             currency,
		NetAmountMinor:       params.NetAmountMinor,
		VATRateBps:           params.VATRateBps,
		VATAmountMinor:       params.VATAmountMinor,
		GrossAmountMinor:     params.GrossAmountMinor,
		LegalMention:         legalMention,
		Provider:             strings.ToLower(strings.TrimSpace(params.Provider)),
		ExternalRefID:        strings.TrimSpace(params.ExternalRefID),
	}

	pdfBytes, pdfSHA256, errPDF := GenerateInvoicePDF(pdfData)
	if errPDF != nil {
		return billing_models.InvoiceRecord{}, nil, errPDF
	}

	retentionUntilMs := variables.BillingStatutoryRetentionUntilMs(time.UnixMilli(params.IssuedAtMs).UTC())

	settledAtMs := params.SettledAtMs
	if settledAtMs <= 0 {
		settledAtMs = params.IssuedAtMs
	}

	rec := billing_models.InvoiceRecord{
		InvoiceNumber:        docNumber,
		FiscalYear:           fiscalYear,
		UserID:               params.UserID,
		CustomerRefHash:      customerRef,
		CustomerSnapshotJSON: snapshotJSON,
		PaymentID:            params.PaymentID,
		SubscriptionID:       params.SubscriptionID,
		Provider:             strings.ToLower(strings.TrimSpace(params.Provider)),
		ExternalRefID:        strings.TrimSpace(params.ExternalRefID),
		Currency:             currency,
		NetAmountMinor:       params.NetAmountMinor,
		VATAmountMinor:       params.VATAmountMinor,
		GrossAmountMinor:     params.GrossAmountMinor,
		VATRateBps:           params.VATRateBps,
		FXRateMicros:         params.FXRateMicros,
		EURNetAmountMinor:    params.EURNetAmountMinor,
		CustomerCountryCode:  countryCode,
		OSSApplied:           params.OSSApplied,
		FranchiseApplied:     params.FranchiseApplied,
		LegalMention:         legalMention,
		ServicePeriodStartMs: params.ServicePeriodStartMs,
		ServicePeriodEndMs:   params.ServicePeriodEndMs,
		IssuedAtMs:           params.IssuedAtMs,
		SettledAtMs:          settledAtMs,
		PDFStorageKey:        storageKey,
		PDFSHA256:            pdfSHA256,
		ArchiveStatus:        billing_models.ArchiveStatusPending,
		RetentionUntilMs:     retentionUntilMs,
	}

	inserted, errIns := s.deps.InsertInvoiceTx(ctx, tx, rec)
	if errIns != nil {
		return billing_models.InvoiceRecord{}, nil, errIns
	}

	metrics.RecordBillingInvoice("invoice", billing_models.ArchiveStatusPending)
	numan_log.Info(ctx).
		Str("invoice_number", inserted.InvoiceNumber).
		Int64("payment_id", inserted.PaymentID).
		Str("currency", inserted.Currency).
		Int64("gross_amount_minor", inserted.GrossAmountMinor).
		Msg("billing_invoice_issued")

	return inserted, pdfBytes, nil
}

// ArchiveInvoicePDF uploads an issued invoice's PDF bytes to the dedicated MinIO Billing Vault
// and transitions archive_status to "archived". On transient upload failure it marks archive_status
// as "failed" without mutating or deleting the issued invoice, allowing scheduler retries.
func (s *InvoiceService) ArchiveInvoicePDF(
	ctx context.Context,
	inv billing_models.InvoiceRecord,
	pdfBytes []byte,
) error {
	if inv.ID <= 0 || strings.TrimSpace(inv.InvoiceNumber) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid issued invoice record is required for archiving.", nil)
	}
	if len(pdfBytes) == 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Non-empty PDF bytes are required for archiving.", nil)
	}

	computedSHA := computeSHA256Hex(pdfBytes)
	expectedSHA := strings.ToLower(strings.TrimSpace(inv.PDFSHA256))
	if expectedSHA != "" && !constantTimeHexEqual(expectedSHA, computedSHA) {
		numan_log.Error(ctx).
			Str("invoice_number", inv.InvoiceNumber).
			Int64("invoice_id", inv.ID).
			Msg("billing_invoice_archive_sha256_mismatch")
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeBillingVaultError,
			"Invoice PDF digest does not match immutable invoice record.",
			nil,
		)
	}

	storageKey := strings.TrimSpace(inv.PDFStorageKey)
	if storageKey == "" {
		storageKey = buildInvoiceStorageKey(inv.FiscalYear, inv.InvoiceNumber)
	}

	if errPut := s.deps.Vault.PutPDF(ctx, storageKey, pdfBytes, computedSHA, inv.InvoiceNumber); errPut != nil {
		if errMark := s.deps.UpdateInvoiceArchive(ctx, inv.ID, storageKey, computedSHA, billing_models.ArchiveStatusFailed); errMark != nil {
			numan_log.Warn(ctx).
				Err(errMark).
				Dep(numan_log.DepPostgres).
				Int64("invoice_id", inv.ID).
				Str("invoice_number", inv.InvoiceNumber).
				Msg("billing_invoice_mark_archive_failed_error")
		}
		metrics.RecordBillingInvoice("invoice", billing_models.ArchiveStatusFailed)
		return errPut
	}

	if errUpd := s.deps.UpdateInvoiceArchive(ctx, inv.ID, storageKey, computedSHA, billing_models.ArchiveStatusArchived); errUpd != nil {
		return errUpd
	}

	metrics.RecordBillingInvoice("invoice", billing_models.ArchiveStatusArchived)
	numan_log.Info(ctx).
		Dep(numan_log.DepMinIO).
		Int64("invoice_id", inv.ID).
		Str("invoice_number", inv.InvoiceNumber).
		Str("storage_key", storageKey).
		Msg("billing_invoice_archived")
	return nil
}

// IssueCreditNoteTx allocates a gap-free AVO-YYYY-XXXXXX full credit note linked to originalInvoice.ID
// (NEVER mutating or deleting originalInvoice), generates its PDF + SHA-256, and inserts the
// immutable billing.credit_notes row inside the caller's ACID transaction.
func (s *InvoiceService) IssueCreditNoteTx(
	ctx context.Context,
	tx *sql.Tx,
	originalInvoice billing_models.InvoiceRecord,
	paymentID *int64,
	reason string,
	nowMs int64,
) (billing_models.CreditNoteRecord, []byte, error) {
	return s.IssuePartialCreditNoteTx(ctx, tx, originalInvoice, paymentID, originalInvoice.GrossAmountMinor, reason, nowMs)
}

// IssuePartialCreditNoteTx allocates a gap-free AVO-YYYY-XXXXXX full or proportional partial credit note
// for creditGrossMinor (1..originalInvoice.GrossAmountMinor) using exact integer VAT splitting and
// the original invoice's locked VATRateBps and FXRateMicros.
func (s *InvoiceService) IssuePartialCreditNoteTx(
	ctx context.Context,
	tx *sql.Tx,
	originalInvoice billing_models.InvoiceRecord,
	paymentID *int64,
	creditGrossMinor int64,
	reason string,
	nowMs int64,
) (billing_models.CreditNoteRecord, []byte, error) {
	if originalInvoice.ID <= 0 || strings.TrimSpace(originalInvoice.InvoiceNumber) == "" {
		return billing_models.CreditNoteRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeBillingInvoiceNotFound, "Valid original invoice is required to issue credit note.", nil)
	}
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		return billing_models.CreditNoteRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Credit note reason is required.", nil)
	}
	if nowMs <= 0 {
		return billing_models.CreditNoteRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Positive timestamp is required to issue credit note.", nil)
	}
	if creditGrossMinor <= 0 || creditGrossMinor > originalInvoice.GrossAmountMinor {
		return billing_models.CreditNoteRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Credit note amount must be between 1 minor unit and the original invoice gross amount.", nil)
	}

	fiscalYear := time.UnixMilli(nowMs).UTC().Year()
	cnNumber, _, err := s.deps.AllocateDocumentNumberTx(ctx, tx, docKindCreditNote, fiscalYear)
	if err != nil {
		return billing_models.CreditNoteRecord{}, nil, err
	}

	var posNet, posVAT, posGross, posEURNet int64
	if creditGrossMinor == originalInvoice.GrossAmountMinor {
		posNet = originalInvoice.NetAmountMinor
		posVAT = originalInvoice.VATAmountMinor
		posGross = originalInvoice.GrossAmountMinor
		posEURNet = originalInvoice.EURNetAmountMinor
	} else {
		var errSplit error
		posNet, posVAT, errSplit = SplitGrossToNetAndVAT(creditGrossMinor, originalInvoice.VATRateBps)
		if errSplit != nil {
			return billing_models.CreditNoteRecord{}, nil, errSplit
		}
		posGross = creditGrossMinor
		fxRate := originalInvoice.FXRateMicros
		if fxRate <= 0 {
			fxRate = FXRateMicrosScale
		}
		var errConv error
		posEURNet, errConv = ConvertToEURMinor(posNet, fxRate)
		if errConv != nil {
			return billing_models.CreditNoteRecord{}, nil, errConv
		}
	}

	negNet, err := negatePositiveMinor(posNet)
	if err != nil {
		return billing_models.CreditNoteRecord{}, nil, err
	}
	negVAT, err := negatePositiveMinor(posVAT)
	if err != nil {
		return billing_models.CreditNoteRecord{}, nil, err
	}
	negGross, err := negatePositiveMinor(posGross)
	if err != nil {
		return billing_models.CreditNoteRecord{}, nil, err
	}
	negEURNet, err := negatePositiveMinor(posEURNet)
	if err != nil {
		return billing_models.CreditNoteRecord{}, nil, err
	}

	customerRef := strings.TrimSpace(originalInvoice.CustomerRefHash)
	if customerRef == "" {
		customerRef = deriveMinimizedCustomerRef(originalInvoice.UserID, originalInvoice.PaymentID)
	}

	legalMention := strings.TrimSpace(originalInvoice.LegalMention)
	if legalMention == "" {
		legalMention = deriveLegalMentionForTax(originalInvoice.OSSApplied, originalInvoice.FranchiseApplied, originalInvoice.CustomerCountryCode, originalInvoice.VATRateBps)
	}

	lineDesc := extractLineDescription(originalInvoice.CustomerSnapshotJSON) + " (Credit)"
	storageKey := buildCreditNoteStorageKey(fiscalYear, cnNumber)

	pdfData := CreditNotePDFData{
		LegalEntityName:       s.deps.LegalEntity.Name,
		LegalEntityAddress:    s.deps.LegalEntity.Address,
		SIRET:                 s.deps.LegalEntity.SIRET,
		SIREN:                 s.deps.LegalEntity.SIREN,
		VATOrOSSID:            s.deps.LegalEntity.VATOrOSSID,
		CreditNoteNumber:      cnNumber,
		OriginalInvoiceNumber: originalInvoice.InvoiceNumber,
		IssuedAtMs:            nowMs,
		CustomerRef:           customerRef,
		CustomerCountryCode:   originalInvoice.CustomerCountryCode,
		Reason:                trimmedReason,
		LineDescription:       lineDesc,
		Currency:              originalInvoice.Currency,
		NetAmountMinor:        negNet,
		VATRateBps:            originalInvoice.VATRateBps,
		VATAmountMinor:        negVAT,
		GrossAmountMinor:      negGross,
		LegalMention:          legalMention,
	}

	pdfBytes, pdfSHA256, errPDF := GenerateCreditNotePDF(pdfData)
	if errPDF != nil {
		return billing_models.CreditNoteRecord{}, nil, errPDF
	}

	retentionUntilMs := variables.BillingStatutoryRetentionUntilMs(time.UnixMilli(nowMs).UTC())

	linkedPayID := paymentID
	if linkedPayID == nil && originalInvoice.PaymentID > 0 {
		pid := originalInvoice.PaymentID
		linkedPayID = &pid
	}

	rec := billing_models.CreditNoteRecord{
		CreditNoteNumber:    cnNumber,
		FiscalYear:          fiscalYear,
		OriginalInvoiceID:   originalInvoice.ID,
		UserID:              originalInvoice.UserID,
		PaymentID:           linkedPayID,
		Reason:              trimmedReason,
		Currency:            originalInvoice.Currency,
		NetAmountMinor:      negNet,
		VATAmountMinor:      negVAT,
		GrossAmountMinor:    negGross,
		VATRateBps:          originalInvoice.VATRateBps,
		FXRateMicros:        originalInvoice.FXRateMicros,
		EURNetAmountMinor:   negEURNet,
		CustomerCountryCode: originalInvoice.CustomerCountryCode,
		IssuedAtMs:          nowMs,
		PDFStorageKey:       storageKey,
		PDFSHA256:           pdfSHA256,
		ArchiveStatus:       billing_models.ArchiveStatusPending,
		RetentionUntilMs:    retentionUntilMs,
	}

	inserted, errIns := s.deps.InsertCreditNoteTx(ctx, tx, rec)
	if errIns != nil {
		return billing_models.CreditNoteRecord{}, nil, errIns
	}

	metrics.RecordBillingInvoice("credit_note", billing_models.ArchiveStatusPending)
	numan_log.Info(ctx).
		Str("credit_note_number", inserted.CreditNoteNumber).
		Int64("original_invoice_id", inserted.OriginalInvoiceID).
		Str("original_invoice_number", originalInvoice.InvoiceNumber).
		Str("currency", inserted.Currency).
		Int64("gross_amount_minor", inserted.GrossAmountMinor).
		Msg("billing_credit_note_issued")

	return inserted, pdfBytes, nil
}

// ArchiveCreditNotePDF uploads an issued credit note PDF to the dedicated MinIO Billing Vault
// and transitions archive_status to "archived" (or "failed" on transient vault error).
func (s *InvoiceService) ArchiveCreditNotePDF(
	ctx context.Context,
	cn billing_models.CreditNoteRecord,
	pdfBytes []byte,
) error {
	if cn.ID <= 0 || strings.TrimSpace(cn.CreditNoteNumber) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid credit note record is required for archiving.", nil)
	}
	if len(pdfBytes) == 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Non-empty PDF bytes are required for archiving.", nil)
	}

	computedSHA := computeSHA256Hex(pdfBytes)
	expectedSHA := strings.ToLower(strings.TrimSpace(cn.PDFSHA256))
	if expectedSHA != "" && !constantTimeHexEqual(expectedSHA, computedSHA) {
		numan_log.Error(ctx).
			Str("credit_note_number", cn.CreditNoteNumber).
			Int64("credit_note_id", cn.ID).
			Msg("billing_credit_note_archive_sha256_mismatch")
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeBillingVaultError,
			"Credit note PDF digest does not match immutable credit note record.",
			nil,
		)
	}

	storageKey := strings.TrimSpace(cn.PDFStorageKey)
	if storageKey == "" {
		storageKey = buildCreditNoteStorageKey(cn.FiscalYear, cn.CreditNoteNumber)
	}

	if errPut := s.deps.Vault.PutPDF(ctx, storageKey, pdfBytes, computedSHA, cn.CreditNoteNumber); errPut != nil {
		if errMark := s.deps.UpdateCreditNoteArchive(ctx, cn.ID, storageKey, computedSHA, billing_models.ArchiveStatusFailed); errMark != nil {
			numan_log.Warn(ctx).
				Err(errMark).
				Dep(numan_log.DepPostgres).
				Int64("credit_note_id", cn.ID).
				Str("credit_note_number", cn.CreditNoteNumber).
				Msg("billing_credit_note_mark_archive_failed_error")
		}
		metrics.RecordBillingInvoice("credit_note", billing_models.ArchiveStatusFailed)
		return errPut
	}

	if errUpd := s.deps.UpdateCreditNoteArchive(ctx, cn.ID, storageKey, computedSHA, billing_models.ArchiveStatusArchived); errUpd != nil {
		return errUpd
	}

	metrics.RecordBillingInvoice("credit_note", billing_models.ArchiveStatusArchived)
	numan_log.Info(ctx).
		Dep(numan_log.DepMinIO).
		Int64("credit_note_id", cn.ID).
		Str("credit_note_number", cn.CreditNoteNumber).
		Str("storage_key", storageKey).
		Msg("billing_credit_note_archived")
	return nil
}

// DownloadInvoicePDF verifies ownership, fetches the archived PDF from the dedicated MinIO Billing Vault,
// and performs fail-closed SHA-256 integrity verification against billing.invoices.pdf_sha256.
func (s *InvoiceService) DownloadInvoicePDF(
	ctx context.Context,
	userID int64,
	invoiceID int64,
) (billing_models.InvoiceRecord, []byte, error) {
	if userID <= 0 || invoiceID <= 0 {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id and invoice_id are required.", nil)
	}

	inv, err := s.deps.GetInvoiceByID(ctx, invoiceID)
	if err != nil {
		return billing_models.InvoiceRecord{}, nil, err
	}
	if inv == nil {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "Invoice not found.", nil)
	}

	if inv.UserID == nil || *inv.UserID != userID {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"You are not authorized to access this invoice.",
			nil,
		)
	}

	storageKey := strings.TrimSpace(inv.PDFStorageKey)
	expectedSHA := strings.ToLower(strings.TrimSpace(inv.PDFSHA256))
	if storageKey == "" || expectedSHA == "" || inv.ArchiveStatus != billing_models.ArchiveStatusArchived {
		return billing_models.InvoiceRecord{}, nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingVaultError,
			"Invoice PDF archive is not ready yet.",
			nil,
		)
	}

	pdfBytes, errGet := s.deps.Vault.GetPDF(ctx, storageKey)
	if errGet != nil {
		return billing_models.InvoiceRecord{}, nil, errGet
	}

	actualSHA := computeSHA256Hex(pdfBytes)
	if !constantTimeHexEqual(expectedSHA, actualSHA) {
		numan_log.Error(ctx).
			Dep(numan_log.DepMinIO).
			TargetUserID(userID).
			Int64("invoice_id", inv.ID).
			Str("invoice_number", inv.InvoiceNumber).
			Msg("billing_invoice_pdf_tamper_detected")
		return billing_models.InvoiceRecord{}, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeBillingVaultError,
			"Invoice PDF integrity verification failed.",
			nil,
		)
	}

	return *inv, pdfBytes, nil
}

// RetryPendingPDFArchives retries archiving invoices and credit notes stuck in "pending" or "failed" archive_status.
// Regenerates each PDF deterministically, verifies SHA-256 parity against the immutable DB digest,
// uploads to the MinIO Billing Vault, and transitions archive_status to "archived".
func (s *InvoiceService) RetryPendingPDFArchives(ctx context.Context) (int, error) {
	pending, err := s.deps.ListPendingArchiveInvoices(ctx, defaultPendingArchiveBatch)
	if err != nil {
		return 0, err
	}

	archivedCount := 0
	var errs []error
	for _, inv := range pending {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}

		pdfData := s.buildInvoicePDFDataFromRecord(inv)
		pdfBytes, computedSHA, errGen := GenerateInvoicePDF(pdfData)
		if errGen != nil {
			numan_log.Error(ctx).
				Err(errGen).
				Int64("invoice_id", inv.ID).
				Str("invoice_number", inv.InvoiceNumber).
				Msg("billing_invoice_retry_pdf_generation_failed")
			errs = append(errs, errGen)
			continue
		}

		expectedSHA := strings.ToLower(strings.TrimSpace(inv.PDFSHA256))
		if expectedSHA != "" && !constantTimeHexEqual(expectedSHA, computedSHA) {
			numan_log.Error(ctx).
				Int64("invoice_id", inv.ID).
				Str("invoice_number", inv.InvoiceNumber).
				Msg("billing_invoice_retry_sha256_parity_mismatch")
			errs = append(errs, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeBillingVaultError,
				"Regenerated invoice PDF digest diverged from immutable record.",
				nil,
			))
			continue
		}

		if inv.PDFSHA256 == "" {
			inv.PDFSHA256 = computedSHA
		}
		if inv.PDFStorageKey == "" {
			inv.PDFStorageKey = buildInvoiceStorageKey(inv.FiscalYear, inv.InvoiceNumber)
		}

		if errArch := s.ArchiveInvoicePDF(ctx, inv, pdfBytes); errArch != nil {
			errs = append(errs, errArch)
			continue
		}
		archivedCount++
	}

	pendingCNs, errCNList := s.deps.ListPendingArchiveCreditNotes(ctx, defaultPendingArchiveBatch)
	if errCNList != nil {
		errs = append(errs, errCNList)
		return archivedCount, numan_error.Join(errs...)
	}

	for _, cn := range pendingCNs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}

		origInv, errOrig := s.deps.GetInvoiceByID(ctx, cn.OriginalInvoiceID)
		if errOrig != nil || origInv == nil {
			numan_log.Error(ctx).
				Err(errOrig).
				Int64("credit_note_id", cn.ID).
				Str("credit_note_number", cn.CreditNoteNumber).
				Int64("original_invoice_id", cn.OriginalInvoiceID).
				Msg("billing_credit_note_retry_original_invoice_missing")
			if errOrig != nil {
				errs = append(errs, errOrig)
			} else {
				errs = append(errs, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "Original invoice not found for credit note archive retry.", nil))
			}
			continue
		}

		cnPDFData := s.buildCreditNotePDFDataFromRecord(cn, *origInv)
		cnPDFBytes, computedSHA, errGen := GenerateCreditNotePDF(cnPDFData)
		if errGen != nil {
			numan_log.Error(ctx).
				Err(errGen).
				Int64("credit_note_id", cn.ID).
				Str("credit_note_number", cn.CreditNoteNumber).
				Msg("billing_credit_note_retry_pdf_generation_failed")
			errs = append(errs, errGen)
			continue
		}

		expectedSHA := strings.ToLower(strings.TrimSpace(cn.PDFSHA256))
		if expectedSHA != "" && !constantTimeHexEqual(expectedSHA, computedSHA) {
			numan_log.Error(ctx).
				Int64("credit_note_id", cn.ID).
				Str("credit_note_number", cn.CreditNoteNumber).
				Msg("billing_credit_note_retry_sha256_parity_mismatch")
			errs = append(errs, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeBillingVaultError,
				"Regenerated credit note PDF digest diverged from immutable record.",
				nil,
			))
			continue
		}

		if cn.PDFSHA256 == "" {
			cn.PDFSHA256 = computedSHA
		}
		if cn.PDFStorageKey == "" {
			cn.PDFStorageKey = buildCreditNoteStorageKey(cn.FiscalYear, cn.CreditNoteNumber)
		}

		if errArch := s.ArchiveCreditNotePDF(ctx, cn, cnPDFBytes); errArch != nil {
			errs = append(errs, errArch)
			continue
		}
		archivedCount++
	}

	return archivedCount, numan_error.Join(errs...)
}

func (s *InvoiceService) buildCreditNotePDFDataFromRecord(
	cn billing_models.CreditNoteRecord,
	originalInvoice billing_models.InvoiceRecord,
) CreditNotePDFData {
	customerRef := strings.TrimSpace(originalInvoice.CustomerRefHash)
	if customerRef == "" {
		customerRef = deriveMinimizedCustomerRef(originalInvoice.UserID, originalInvoice.PaymentID)
	}
	legalMention := strings.TrimSpace(originalInvoice.LegalMention)
	if legalMention == "" {
		legalMention = deriveLegalMentionForTax(originalInvoice.OSSApplied, originalInvoice.FranchiseApplied, originalInvoice.CustomerCountryCode, originalInvoice.VATRateBps)
	}
	return CreditNotePDFData{
		LegalEntityName:       s.deps.LegalEntity.Name,
		LegalEntityAddress:    s.deps.LegalEntity.Address,
		SIRET:                 s.deps.LegalEntity.SIRET,
		SIREN:                 s.deps.LegalEntity.SIREN,
		VATOrOSSID:            s.deps.LegalEntity.VATOrOSSID,
		CreditNoteNumber:      cn.CreditNoteNumber,
		OriginalInvoiceNumber: originalInvoice.InvoiceNumber,
		IssuedAtMs:            cn.IssuedAtMs,
		CustomerRef:           customerRef,
		CustomerCountryCode:   cn.CustomerCountryCode,
		Reason:                strings.TrimSpace(cn.Reason),
		LineDescription:       extractLineDescription(originalInvoice.CustomerSnapshotJSON) + " (Credit)",
		Currency:              cn.Currency,
		NetAmountMinor:        cn.NetAmountMinor,
		VATRateBps:            cn.VATRateBps,
		VATAmountMinor:        cn.VATAmountMinor,
		GrossAmountMinor:      cn.GrossAmountMinor,
		LegalMention:          legalMention,
	}
}

func (s *InvoiceService) buildInvoicePDFDataFromRecord(inv billing_models.InvoiceRecord) InvoicePDFData {
	customerRef := strings.TrimSpace(inv.CustomerRefHash)
	if customerRef == "" {
		customerRef = deriveMinimizedCustomerRef(inv.UserID, inv.PaymentID)
	}
	legalMention := strings.TrimSpace(inv.LegalMention)
	if legalMention == "" {
		legalMention = deriveDefaultLegalMention(inv.OSSApplied, inv.FranchiseApplied, inv.CustomerCountryCode)
	}
	return InvoicePDFData{
		LegalEntityName:      s.deps.LegalEntity.Name,
		LegalEntityAddress:   s.deps.LegalEntity.Address,
		SIRET:                s.deps.LegalEntity.SIRET,
		SIREN:                s.deps.LegalEntity.SIREN,
		VATOrOSSID:           s.deps.LegalEntity.VATOrOSSID,
		InvoiceNumber:        inv.InvoiceNumber,
		IssuedAtMs:           inv.IssuedAtMs,
		CustomerRef:          customerRef,
		CustomerCountryCode:  inv.CustomerCountryCode,
		ServicePeriodStartMs: inv.ServicePeriodStartMs,
		ServicePeriodEndMs:   inv.ServicePeriodEndMs,
		LineDescription:      extractLineDescription(inv.CustomerSnapshotJSON),
		Currency:             inv.Currency,
		NetAmountMinor:       inv.NetAmountMinor,
		VATRateBps:           inv.VATRateBps,
		VATAmountMinor:       inv.VATAmountMinor,
		GrossAmountMinor:     inv.GrossAmountMinor,
		LegalMention:         legalMention,
		Provider:             inv.Provider,
		ExternalRefID:        inv.ExternalRefID,
	}
}

func buildInvoiceStorageKey(fiscalYear int, invoiceNumber string) string {
	return fmt.Sprintf("invoices/%04d/%s.pdf", fiscalYear, strings.TrimSpace(invoiceNumber))
}

func buildCreditNoteStorageKey(fiscalYear int, creditNoteNumber string) string {
	return fmt.Sprintf("credit_notes/%04d/%s.pdf", fiscalYear, strings.TrimSpace(creditNoteNumber))
}

func computeSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func constantTimeHexEqual(a, b string) bool {
	na := strings.ToLower(strings.TrimSpace(a))
	nb := strings.ToLower(strings.TrimSpace(b))
	if len(na) == 0 || len(na) != len(nb) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(na), []byte(nb)) == 1
}

func deriveMinimizedCustomerRef(userID *int64, paymentID int64) string {
	var raw string
	if userID != nil && *userID > 0 {
		raw = fmt.Sprintf("numan:user:%d", *userID)
	} else {
		raw = fmt.Sprintf("numan:payment:%d", paymentID)
	}
	sum := sha256.Sum256([]byte(raw))
	return "CUST-" + strings.ToUpper(hex.EncodeToString(sum[:6]))
}

func extractLineDescription(snapshotJSON string) string {
	trimmed := strings.TrimSpace(snapshotJSON)
	if trimmed == "" || trimmed == "{}" {
		return defaultInvoiceLineDescription
	}
	var snap invoiceCustomerSnapshot
	if err := json.Unmarshal([]byte(trimmed), &snap); err == nil && strings.TrimSpace(snap.LineDescription) != "" {
		return strings.TrimSpace(snap.LineDescription)
	}
	return defaultInvoiceLineDescription
}

func deriveDefaultLegalMention(ossApplied, franchiseApplied bool, countryCode string) string {
	return deriveLegalMentionForTax(ossApplied, franchiseApplied, countryCode, -1)
}

func deriveLegalMentionForTax(ossApplied, franchiseApplied bool, countryCode string, vatRateBps int64) string {
	if ossApplied {
		return LegalMentionEUOSS
	}
	if franchiseApplied {
		return LegalMentionFRFranchise
	}
	cc := strings.ToUpper(strings.TrimSpace(countryCode))
	switch cc {
	case "GB":
		return LegalMentionUKStandard
	case "CH":
		if vatRateBps == 0 {
			return LegalMentionCHBelowThreshold
		}
		return LegalMentionCHStandard
	default:
		if cc != "" && cc != "FR" && vatRateBps > 0 && IsEUMemberState(cc) {
			return LegalMentionEUOSS
		}
		return LegalMentionFRStandard
	}
}

func negatePositiveMinor(v int64) (int64, error) {
	if v < 0 {
		return v, nil
	}
	return SafeSubInt64(0, v)
}
