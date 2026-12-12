package billing_service

import (
	"context"
	"encoding/csv"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuarterBoundsUTC(t *testing.T) {
	cases := []struct {
		year      int
		quarter   int
		wantStart time.Time
		wantEnd   time.Time
	}{
		{2026, 1, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
		{2026, 2, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)},
		{2026, 3, time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)},
		{2026, 4, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	}

	for _, tc := range cases {
		startMs, endMs, err := QuarterBoundsUTC(tc.year, tc.quarter)
		require.NoError(t, err)
		assert.Equal(t, tc.wantStart.UnixMilli(), startMs)
		assert.Equal(t, tc.wantEnd.UnixMilli(), endMs)
	}

	_, _, errBadQ := QuarterBoundsUTC(2026, 5)
	require.Error(t, errBadQ)
	_, _, errBadY := QuarterBoundsUTC(1999, 1)
	require.Error(t, errBadY)
}

func TestExportService_OSSAndEReporting_SumsAndCSV(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 4, 2, 8, 0, 0, 0, time.UTC)

	var (
		capturedStart int64
		capturedEnd   int64
		capturedOSS   bool
	)

	sampleRows := []billing_models.AccountingExportRow{
		{
			DocumentType:        "invoice",
			DocumentNumber:      "FAC-2026-000001",
			SettledAtMs:         time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC).UnixMilli(),
			IssuedAtMs:          time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC).UnixMilli(),
			Currency:            billing_models.CurrencyEUR,
			NetAmountMinor:      839,
			VATAmountMinor:      160,
			VATRateBps:          1900,
			GrossAmountMinor:    999,
			FXRateMicros:        FXRateMicrosScale,
			EURNetAmountMinor:   839,
			CustomerCountryCode: "DE",
			OSSApplied:          true,
			FranchiseApplied:    false,
			Provider:            billing_models.ProviderGoCardless,
			ExternalRefID:       "PM-001",
		},
		{
			DocumentType:        "invoice",
			DocumentNumber:      "FAC-2026-000002",
			SettledAtMs:         time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC).UnixMilli(),
			IssuedAtMs:          time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC).UnixMilli(),
			Currency:            billing_models.CurrencyEUR,
			NetAmountMinor:      412,
			VATAmountMinor:      87,
			VATRateBps:          2100,
			GrossAmountMinor:    499,
			FXRateMicros:        FXRateMicrosScale,
			EURNetAmountMinor:   412,
			CustomerCountryCode: "BE",
			OSSApplied:          true,
			FranchiseApplied:    false,
			Provider:            billing_models.ProviderMollie,
			ExternalRefID:       "tr_002",
		},
		{
			DocumentType:        "credit_note",
			DocumentNumber:      "AVO-2026-000001",
			OriginalInvoiceRef:  "FAC-2026-000002",
			SettledAtMs:         time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC).UnixMilli(),
			IssuedAtMs:          time.Date(2026, 2, 12, 9, 0, 0, 0, time.UTC).UnixMilli(),
			Currency:            billing_models.CurrencyEUR,
			NetAmountMinor:      -412,
			VATAmountMinor:      -87,
			VATRateBps:          2100,
			GrossAmountMinor:    -499,
			FXRateMicros:        FXRateMicrosScale,
			EURNetAmountMinor:   -412,
			CustomerCountryCode: "BE",
			OSSApplied:          true,
			FranchiseApplied:    false,
			Provider:            billing_models.ProviderMollie,
			ExternalRefID:       "=tr_002_formula_attempt",
		},
	}

	svc := NewExportService(ExportServiceDeps{
		NowFn: func() time.Time { return fixedNow },
		ListAccountingExport: func(_ context.Context, startMs, endMs int64, ossOnly bool) ([]billing_models.AccountingExportRow, error) {
			capturedStart = startMs
			capturedEnd = endMs
			capturedOSS = ossOnly
			return sampleRows, nil
		},
	})

	ossResp, err := svc.GenerateQuarterlyOSSExport(ctx, billing_models.AdminExportRequest{
		Year:    2026,
		Quarter: 1,
		Format:  "csv",
	})
	require.NoError(t, err)
	assert.True(t, capturedOSS)
	assert.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), capturedStart)
	assert.Equal(t, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), capturedEnd)
	assert.Equal(t, ExportTypeOSS, ossResp.ExportType)
	assert.Equal(t, fixedNow.UnixMilli(), ossResp.GeneratedAtMs)
	assert.Equal(t, 3, ossResp.RowCount)
	// Exact integer sums (invoice1 + invoice2 - credit_note1 == invoice1)
	assert.Equal(t, int64(839), ossResp.TotalEURNetMinor)
	assert.Equal(t, int64(160), ossResp.TotalVATMinor)
	assert.Equal(t, int64(999), ossResp.TotalGrossMinor)

	// Verify CSV structure, integer fields, and formula-injection sanitization
	records, errParse := csv.NewReader(strings.NewReader(ossResp.CSVPayload)).ReadAll()
	require.NoError(t, errParse)
	require.Len(t, records, 4) // 1 header + 3 data rows
	assert.Equal(t, "document_type", records[0][0])
	assert.Equal(t, "FAC-2026-000001", records[1][1])
	assert.Equal(t, "-499", records[3][9])
	assert.Equal(t, "'=tr_002_formula_attempt", records[3][16], "formula-prefixed text must be sanitized")

	// E-reporting export passes ossOnly = false and omits CSV when format is json
	erResp, err := svc.GenerateQuarterlyEReportingExport(ctx, billing_models.AdminExportRequest{
		Year:    2026,
		Quarter: 2,
		Format:  "json",
	})
	require.NoError(t, err)
	assert.False(t, capturedOSS)
	assert.Equal(t, ExportTypeEReporting, erResp.ExportType)
	assert.Empty(t, erResp.CSVPayload)
}

func TestExportService_IntegerOverflowFailsClosed(t *testing.T) {
	ctx := context.Background()
	svc := NewExportService(ExportServiceDeps{
		ListAccountingExport: func(_ context.Context, _, _ int64, _ bool) ([]billing_models.AccountingExportRow, error) {
			return []billing_models.AccountingExportRow{
				{EURNetAmountMinor: math.MaxInt64 - 10, VATAmountMinor: 100, GrossAmountMinor: 100},
				{EURNetAmountMinor: 50, VATAmountMinor: 100, GrossAmountMinor: 100},
			}, nil
		},
	})

	_, err := svc.GenerateQuarterlyOSSExport(ctx, billing_models.AdminExportRequest{
		Year:    2026,
		Quarter: 1,
		Format:  "json",
	})
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, numan_error.CodeBillingArithmeticOverflow, appErr.Code)
}
