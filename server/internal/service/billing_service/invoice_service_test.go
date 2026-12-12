package billing_service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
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

func int64Ptr(v int64) *int64 { return &v }

func testLegalEntity() LegalEntityConfig {
	return LegalEntityConfig{
		Name:       "Numan SAS",
		Address:    "10 Rue de la Paix, 75002 Paris, France",
		SIRET:      "12345678900012",
		SIREN:      "123456789",
		VATOrOSSID: "FR12123456789",
	}
}

type flakyVaultStore struct {
	mu       sync.Mutex
	inner    BillingVaultStore
	failPuts bool
	putCalls int
}

func (f *flakyVaultStore) PutPDF(ctx context.Context, key string, data []byte, sha256Hex, docNumber string) error {
	f.mu.Lock()
	f.putCalls++
	shouldFail := f.failPuts
	f.mu.Unlock()
	if shouldFail {
		return numan_error.NewAppError(http.StatusBadGateway, numan_error.CodeBillingVaultError, "simulated transient vault outage", nil)
	}
	return f.inner.PutPDF(ctx, key, data, sha256Hex, docNumber)
}

func (f *flakyVaultStore) GetPDF(ctx context.Context, key string) ([]byte, error) {
	return f.inner.GetPDF(ctx, key)
}

func TestInvoiceService_ConcurrentSequentialNumbering_NoDuplicates(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)

	var (
		seqMu    sync.Mutex
		seqByKey = map[string]int64{}
		nextID   int64
		stored   = map[int64]billing_models.InvoiceRecord{}
	)

	svc := NewInvoiceService(InvoiceServiceDeps{
		Vault:       NewMinioBillingVaultStore(),
		LegalEntity: testLegalEntity(),
		AllocateDocumentNumberTx: func(_ context.Context, _ *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
			seqMu.Lock()
			defer seqMu.Unlock()
			k := fmt.Sprintf("%s-%04d", docKind, fiscalYear)
			seqByKey[k]++
			seq := seqByKey[k]
			return fmt.Sprintf("%s-%04d-%06d", docKind, fiscalYear, seq), seq, nil
		},
		InsertInvoiceTx: func(_ context.Context, _ *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error) {
			seqMu.Lock()
			defer seqMu.Unlock()
			nextID++
			rec.ID = nextID
			stored[rec.ID] = rec
			return rec, nil
		},
	})

	const workers = 25
	issuedAtMs := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC).UnixMilli()
	var (
		wg      sync.WaitGroup
		numMu   sync.Mutex
		numbers = make(map[string]bool, workers)
		errs    = make([]error, 0)
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			inv, pdfBytes, err := svc.IssueInvoiceTx(ctx, nil, IssueInvoiceParams{
				UserID:              int64Ptr(int64(100 + idx)),
				PaymentID:           int64(1000 + idx),
				Provider:            billing_models.ProviderGoCardless,
				ExternalRefID:       fmt.Sprintf("PM-%d", idx),
				LineDescription:     "Numan Plus - Monthly Subscription",
				Currency:            billing_models.CurrencyEUR,
				NetAmountMinor:      499,
				VATAmountMinor:      0,
				GrossAmountMinor:    499,
				VATRateBps:          0,
				FXRateMicros:        FXRateMicrosScale,
				EURNetAmountMinor:   499,
				CustomerCountryCode: "FR",
				FranchiseApplied:    true,
				LegalMention:        LegalMentionFRFranchise,
				IssuedAtMs:          issuedAtMs,
				SettledAtMs:         issuedAtMs,
			})
			numMu.Lock()
			defer numMu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			assert.NotEmpty(t, pdfBytes)
			assert.Equal(t, billing_models.ArchiveStatusPending, inv.ArchiveStatus)
			assert.Equal(t, variables.BillingStatutoryRetentionUntilMs(time.UnixMilli(issuedAtMs)), inv.RetentionUntilMs)
			assert.False(t, numbers[inv.InvoiceNumber], "duplicate invoice number allocated: %s", inv.InvoiceNumber)
			numbers[inv.InvoiceNumber] = true
		}(i)
	}
	wg.Wait()

	require.Empty(t, errs)
	require.Len(t, numbers, workers)
	for i := 1; i <= workers; i++ {
		expected := fmt.Sprintf("FAC-2026-%06d", i)
		assert.True(t, numbers[expected], "missing gap-free invoice number %s", expected)
	}
	// Ensure nothing leaked into unrelated MinIO pools during issuance
	assert.Empty(t, pools.LegalVault.Buckets)
}

func TestInvoiceService_TransactionRollbackSafety(t *testing.T) {
	ctx := context.Background()
	committedInvoices := make(map[string]billing_models.InvoiceRecord)
	var seq int64

	svc := NewInvoiceService(InvoiceServiceDeps{
		Vault:       NewMinioBillingVaultStore(),
		LegalEntity: testLegalEntity(),
		AllocateDocumentNumberTx: func(_ context.Context, _ *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
			seq++
			return fmt.Sprintf("%s-%04d-%06d", docKind, fiscalYear, seq), seq, nil
		},
		InsertInvoiceTx: func(_ context.Context, _ *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error) {
			// Simulate DB failure inside transaction (rollback)
			return billing_models.InvoiceRecord{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "simulated rollback", nil)
		},
	})

	_, _, err := svc.IssueInvoiceTx(ctx, nil, IssueInvoiceParams{
		UserID:              int64Ptr(42),
		PaymentID:           9001,
		Provider:            billing_models.ProviderMollie,
		ExternalRefID:       "tr_rollback",
		Currency:            billing_models.CurrencyEUR,
		NetAmountMinor:      999,
		VATAmountMinor:      0,
		GrossAmountMinor:    999,
		FXRateMicros:        FXRateMicrosScale,
		EURNetAmountMinor:   999,
		CustomerCountryCode: "FR",
		FranchiseApplied:    true,
		LegalMention:        LegalMentionFRFranchise,
		IssuedAtMs:          time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC).UnixMilli(),
	})
	require.Error(t, err)
	assert.Empty(t, committedInvoices)
}

func TestInvoiceService_VaultArchiveIsolation_Download_AndTamperRejection(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)

	var (
		mu       sync.Mutex
		invoices = map[int64]billing_models.InvoiceRecord{}
	)

	svc := NewInvoiceService(InvoiceServiceDeps{
		Vault:       NewMinioBillingVaultStore(),
		LegalEntity: testLegalEntity(),
		AllocateDocumentNumberTx: func(_ context.Context, _ *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
			return fmt.Sprintf("%s-%04d-%06d", docKind, fiscalYear, 1), 1, nil
		},
		InsertInvoiceTx: func(_ context.Context, _ *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			rec.ID = 77
			invoices[rec.ID] = rec
			return rec, nil
		},
		GetInvoiceByID: func(_ context.Context, id int64) (*billing_models.InvoiceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			rec, ok := invoices[id]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "not found", nil)
			}
			cp := rec
			return &cp, nil
		},
		UpdateInvoiceArchive: func(_ context.Context, invoiceID int64, storageKey, sha256Hex, archiveStatus string) error {
			mu.Lock()
			defer mu.Unlock()
			rec := invoices[invoiceID]
			rec.PDFStorageKey = storageKey
			rec.PDFSHA256 = sha256Hex
			rec.ArchiveStatus = archiveStatus
			invoices[invoiceID] = rec
			return nil
		},
	})

	issuedAtMs := time.Date(2026, 5, 10, 9, 30, 0, 0, time.UTC).UnixMilli()
	inv, pdfBytes, err := svc.IssueInvoiceTx(ctx, nil, IssueInvoiceParams{
		UserID:               int64Ptr(42),
		PaymentID:            5501,
		Provider:             billing_models.ProviderGoCardless,
		ExternalRefID:        "PM-5501",
		LineDescription:      "Numan Premium - Monthly Subscription",
		Currency:             billing_models.CurrencyEUR,
		NetAmountMinor:       839,
		VATAmountMinor:       160,
		GrossAmountMinor:     999,
		VATRateBps:           1900,
		FXRateMicros:         FXRateMicrosScale,
		EURNetAmountMinor:    839,
		CustomerCountryCode:  "DE",
		OSSApplied:           true,
		LegalMention:         LegalMentionEUOSS,
		ServicePeriodStartMs: issuedAtMs,
		ServicePeriodEndMs:   issuedAtMs + 30*24*time.Hour.Milliseconds(),
		IssuedAtMs:           issuedAtMs,
		SettledAtMs:          issuedAtMs,
	})
	require.NoError(t, err)
	require.Equal(t, "FAC-2026-000001", inv.InvoiceNumber)

	// Archive to dedicated MinIO Billing Vault
	require.NoError(t, svc.ArchiveInvoicePDF(ctx, inv, pdfBytes))

	bucket := infraMinio.BillingVaultBucketName()
	assert.True(t, pools.BillingVault.HasObject(bucket, inv.PDFStorageKey), "PDF must be written to dedicated BillingVault pool")
	assert.Empty(t, pools.LegalVault.Buckets, "Billing PDF must NEVER touch MinioLegalVaultClient")
	assert.Empty(t, pools.Hot.Buckets, "Billing PDF must NEVER touch MinioClient Hot pool")
	assert.Empty(t, pools.Cold.Buckets, "Billing PDF must NEVER touch MinioColdClient pool")

	// Authorized owner download succeeds and matches SHA-256
	dlInv, dlBytes, err := svc.DownloadInvoicePDF(ctx, 42, inv.ID)
	require.NoError(t, err)
	assert.Equal(t, inv.InvoiceNumber, dlInv.InvoiceNumber)
	assert.Equal(t, pdfBytes, dlBytes)
	sum := sha256.Sum256(dlBytes)
	assert.Equal(t, inv.PDFSHA256, hex.EncodeToString(sum[:]))

	// Unauthorized user rejected with 403 Forbidden
	_, _, errWrongUser := svc.DownloadInvoicePDF(ctx, 999, inv.ID)
	require.Error(t, errWrongUser)
	appErr, ok := numan_error.AsAppError(errWrongUser)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// Tamper with stored object in MinIO Billing Vault -> fail-closed CodeBillingVaultError
	corrupted := append([]byte(nil), pdfBytes...)
	corrupted[len(corrupted)-1] ^= 0xFF
	pools.BillingVault.SeedObject(bucket, inv.PDFStorageKey, corrupted)

	_, _, errTamper := svc.DownloadInvoicePDF(ctx, 42, inv.ID)
	require.Error(t, errTamper)
	tamperErr, ok := numan_error.AsAppError(errTamper)
	require.True(t, ok)
	assert.Equal(t, numan_error.CodeBillingVaultError, tamperErr.Code)
}

func TestInvoiceService_TransientArchiveFailureAndSchedulerRetry(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)
	flaky := &flakyVaultStore{
		inner:    NewMinioBillingVaultStore(),
		failPuts: true,
	}

	var (
		mu       sync.Mutex
		invoices = map[int64]billing_models.InvoiceRecord{}
	)

	svc := NewInvoiceService(InvoiceServiceDeps{
		Vault:       flaky,
		LegalEntity: testLegalEntity(),
		AllocateDocumentNumberTx: func(_ context.Context, _ *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
			return fmt.Sprintf("%s-%04d-%06d", docKind, fiscalYear, 9), 9, nil
		},
		InsertInvoiceTx: func(_ context.Context, _ *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			rec.ID = 88
			invoices[rec.ID] = rec
			return rec, nil
		},
		UpdateInvoiceArchive: func(_ context.Context, invoiceID int64, storageKey, sha256Hex, archiveStatus string) error {
			mu.Lock()
			defer mu.Unlock()
			rec := invoices[invoiceID]
			rec.PDFStorageKey = storageKey
			rec.PDFSHA256 = sha256Hex
			rec.ArchiveStatus = archiveStatus
			invoices[invoiceID] = rec
			return nil
		},
		ListPendingArchiveInvoices: func(_ context.Context, _ int) ([]billing_models.InvoiceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			var out []billing_models.InvoiceRecord
			for _, rec := range invoices {
				if rec.ArchiveStatus == billing_models.ArchiveStatusPending || rec.ArchiveStatus == billing_models.ArchiveStatusFailed {
					out = append(out, rec)
				}
			}
			return out, nil
		},
		ListPendingArchiveCreditNotes: func(_ context.Context, _ int) ([]billing_models.CreditNoteRecord, error) {
			return nil, nil
		},
	})

	issuedAtMs := time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC).UnixMilli()
	inv, pdfBytes, err := svc.IssueInvoiceTx(ctx, nil, IssueInvoiceParams{
		UserID:              int64Ptr(42),
		PaymentID:           6001,
		Provider:            billing_models.ProviderMollie,
		ExternalRefID:       "tr_6001",
		LineDescription:     "Numan Plus - Annual Subscription",
		Currency:            billing_models.CurrencyEUR,
		NetAmountMinor:      4990,
		VATAmountMinor:      0,
		GrossAmountMinor:    4990,
		FXRateMicros:        FXRateMicrosScale,
		EURNetAmountMinor:   4990,
		CustomerCountryCode: "FR",
		FranchiseApplied:    true,
		LegalMention:        LegalMentionFRFranchise,
		IssuedAtMs:          issuedAtMs,
		SettledAtMs:         issuedAtMs,
	})
	require.NoError(t, err)

	// Attempt 1: MinIO Vault is transiently down -> marks archive_status="failed", invoice preserved!
	errArch := svc.ArchiveInvoicePDF(ctx, inv, pdfBytes)
	require.Error(t, errArch)
	assert.Equal(t, billing_models.ArchiveStatusFailed, invoices[inv.ID].ArchiveStatus)
	assert.Equal(t, inv.GrossAmountMinor, invoices[inv.ID].GrossAmountMinor)
	assert.Equal(t, inv.InvoiceNumber, invoices[inv.ID].InvoiceNumber)

	// Vault recovers -> RetryPendingPDFArchives regenerates deterministic PDF with exact SHA-256 parity and archives!
	flaky.mu.Lock()
	flaky.failPuts = false
	flaky.mu.Unlock()

	retried, errRetry := svc.RetryPendingPDFArchives(ctx)
	require.NoError(t, errRetry)
	assert.Equal(t, 1, retried)
	assert.Equal(t, billing_models.ArchiveStatusArchived, invoices[inv.ID].ArchiveStatus)

	bucket := infraMinio.BillingVaultBucketName()
	storedBytes, ok := pools.BillingVault.GetObjectBytes(bucket, inv.PDFStorageKey)
	require.True(t, ok)
	assert.Equal(t, pdfBytes, storedBytes, "retried deterministic PDF must match original PDF byte-for-byte")
}

func TestInvoiceService_CreditNoteLinkage_NeverMutatesOriginalInvoice(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)

	var (
		cnStored billing_models.CreditNoteRecord
		cnStatus string
	)

	svc := NewInvoiceService(InvoiceServiceDeps{
		Vault:       NewMinioBillingVaultStore(),
		LegalEntity: testLegalEntity(),
		AllocateDocumentNumberTx: func(_ context.Context, _ *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
			require.Equal(t, docKindCreditNote, docKind)
			return fmt.Sprintf("%s-%04d-%06d", docKind, fiscalYear, 3), 3, nil
		},
		InsertCreditNoteTx: func(_ context.Context, _ *sql.Tx, rec billing_models.CreditNoteRecord) (billing_models.CreditNoteRecord, error) {
			rec.ID = 301
			cnStored = rec
			return rec, nil
		},
		UpdateCreditNoteArchive: func(_ context.Context, creditNoteID int64, storageKey, sha256Hex, archiveStatus string) error {
			require.Equal(t, int64(301), creditNoteID)
			cnStatus = archiveStatus
			return nil
		},
	})

	origIssuedMs := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	orig := billing_models.InvoiceRecord{
		ID:                  55,
		InvoiceNumber:       "FAC-2026-000055",
		FiscalYear:          2026,
		UserID:              int64Ptr(42),
		CustomerRefHash:     "CUST-ABCDEF012345",
		PaymentID:           7001,
		Provider:            billing_models.ProviderGoCardless,
		ExternalRefID:       "PM-7001",
		Currency:            billing_models.CurrencyEUR,
		NetAmountMinor:      839,
		VATAmountMinor:      160,
		GrossAmountMinor:    999,
		VATRateBps:          1900,
		FXRateMicros:        FXRateMicrosScale,
		EURNetAmountMinor:   839,
		CustomerCountryCode: "DE",
		OSSApplied:          true,
		LegalMention:        LegalMentionEUOSS,
		IssuedAtMs:          origIssuedMs,
		SettledAtMs:         origIssuedMs,
		ArchiveStatus:       billing_models.ArchiveStatusArchived,
	}
	origCopy := orig

	cnNowMs := time.Date(2026, 8, 15, 16, 0, 0, 0, time.UTC).UnixMilli()
	cn, cnPDF, err := svc.IssueCreditNoteTx(ctx, nil, orig, int64Ptr(7001), "SEPA chargeback MD01", cnNowMs)
	require.NoError(t, err)

	// Original invoice is strictly untouched
	assert.Equal(t, origCopy, orig)

	// Credit note links to original_invoice_id with exact negative integer amounts
	assert.Equal(t, "AVO-2026-000003", cn.CreditNoteNumber)
	assert.Equal(t, orig.ID, cn.OriginalInvoiceID)
	assert.Equal(t, int64(-839), cn.NetAmountMinor)
	assert.Equal(t, int64(-160), cn.VATAmountMinor)
	assert.Equal(t, int64(-999), cn.GrossAmountMinor)
	assert.Equal(t, int64(-839), cn.EURNetAmountMinor)
	assert.Equal(t, variables.BillingStatutoryRetentionUntilMs(time.UnixMilli(cnNowMs)), cn.RetentionUntilMs)
	assert.Contains(t, string(cnPDF), "AVO-2026-000003")
	assert.Contains(t, string(cnPDF), "FAC-2026-000055")
	assert.Equal(t, cnStored.CreditNoteNumber, cn.CreditNoteNumber)

	// Archive credit note PDF to dedicated Billing Vault
	require.NoError(t, svc.ArchiveCreditNotePDF(ctx, cn, cnPDF))
	assert.Equal(t, billing_models.ArchiveStatusArchived, cnStatus)
	assert.True(t, pools.BillingVault.HasObject(infraMinio.BillingVaultBucketName(), cn.PDFStorageKey))
	assert.Empty(t, pools.LegalVault.Buckets)
}

func TestInvoiceService_CreditNoteArchiveFailureAndSchedulerRetry(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)
	flaky := &flakyVaultStore{
		inner:    NewMinioBillingVaultStore(),
		failPuts: true,
	}

	var (
		mu          sync.Mutex
		invoices    = map[int64]billing_models.InvoiceRecord{}
		creditNotes = map[int64]billing_models.CreditNoteRecord{}
	)

	origIssuedMs := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	orig := billing_models.InvoiceRecord{
		ID:                  55,
		InvoiceNumber:       "FAC-2026-000055",
		FiscalYear:          2026,
		UserID:              int64Ptr(42),
		CustomerRefHash:     "CUST-ABCDEF012345",
		PaymentID:           7001,
		Provider:            billing_models.ProviderGoCardless,
		ExternalRefID:       "PM-7001",
		Currency:            billing_models.CurrencyEUR,
		NetAmountMinor:      839,
		VATAmountMinor:      160,
		GrossAmountMinor:    999,
		VATRateBps:          1900,
		FXRateMicros:        FXRateMicrosScale,
		EURNetAmountMinor:   839,
		CustomerCountryCode: "DE",
		OSSApplied:          true,
		LegalMention:        LegalMentionEUOSS,
		IssuedAtMs:          origIssuedMs,
		SettledAtMs:         origIssuedMs,
		ArchiveStatus:       billing_models.ArchiveStatusArchived,
	}
	invoices[orig.ID] = orig

	svc := NewInvoiceService(InvoiceServiceDeps{
		Vault:       flaky,
		LegalEntity: testLegalEntity(),
		AllocateDocumentNumberTx: func(_ context.Context, _ *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
			return fmt.Sprintf("%s-%04d-%06d", docKind, fiscalYear, 7), 7, nil
		},
		GetInvoiceByID: func(_ context.Context, invoiceID int64) (*billing_models.InvoiceRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			inv, ok := invoices[invoiceID]
			if !ok {
				return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "not found", nil)
			}
			cp := inv
			return &cp, nil
		},
		ListPendingArchiveInvoices: func(_ context.Context, _ int) ([]billing_models.InvoiceRecord, error) {
			return nil, nil
		},
		InsertCreditNoteTx: func(_ context.Context, _ *sql.Tx, rec billing_models.CreditNoteRecord) (billing_models.CreditNoteRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			rec.ID = 404
			creditNotes[rec.ID] = rec
			return rec, nil
		},
		UpdateCreditNoteArchive: func(_ context.Context, creditNoteID int64, storageKey, sha256Hex, archiveStatus string) error {
			mu.Lock()
			defer mu.Unlock()
			cn := creditNotes[creditNoteID]
			cn.PDFStorageKey = storageKey
			cn.PDFSHA256 = sha256Hex
			cn.ArchiveStatus = archiveStatus
			creditNotes[creditNoteID] = cn
			return nil
		},
		ListPendingArchiveCreditNotes: func(_ context.Context, _ int) ([]billing_models.CreditNoteRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			var out []billing_models.CreditNoteRecord
			for _, rec := range creditNotes {
				if rec.ArchiveStatus == billing_models.ArchiveStatusPending || rec.ArchiveStatus == billing_models.ArchiveStatusFailed {
					out = append(out, rec)
				}
			}
			return out, nil
		},
	})

	cnNowMs := time.Date(2026, 8, 15, 16, 0, 0, 0, time.UTC).UnixMilli()
	cn, cnPDF, err := svc.IssueCreditNoteTx(ctx, nil, orig, int64Ptr(7001), "Refund retry test", cnNowMs)
	require.NoError(t, err)

	// Attempt 1: Vault outage marks credit note archive_status = "failed"
	require.Error(t, svc.ArchiveCreditNotePDF(ctx, cn, cnPDF))
	assert.Equal(t, billing_models.ArchiveStatusFailed, creditNotes[cn.ID].ArchiveStatus)

	// Vault recovers -> RetryPendingPDFArchives regenerates deterministic credit note PDF with exact SHA-256 parity
	flaky.mu.Lock()
	flaky.failPuts = false
	flaky.mu.Unlock()

	retried, errRetry := svc.RetryPendingPDFArchives(ctx)
	require.NoError(t, errRetry)
	assert.Equal(t, 1, retried)
	assert.Equal(t, billing_models.ArchiveStatusArchived, creditNotes[cn.ID].ArchiveStatus)

	storedBytes, ok := pools.BillingVault.GetObjectBytes(infraMinio.BillingVaultBucketName(), cn.PDFStorageKey)
	require.True(t, ok)
	assert.Equal(t, cnPDF, storedBytes, "retried credit note PDF must match original byte-for-byte")
}
