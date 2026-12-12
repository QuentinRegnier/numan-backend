package billing_service

import (
	"bytes"
	"context"
	"encoding/csv"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
)

const (
	ExportTypeOSS        = "oss"
	ExportTypeEReporting = "e_reporting"
)

// ExportServiceDeps defines injectable dependencies for ExportService.
type ExportServiceDeps struct {
	ListAccountingExport func(ctx context.Context, startMs, endMs int64, ossOnly bool) ([]billing_models.AccountingExportRow, error)
	NowFn                func() time.Time
}

// ExportService produces auditable quarterly EU OSS and French e-reporting ledger exports
// using strictly integer minor-unit arithmetic (zero floating-point operations).
type ExportService struct {
	deps ExportServiceDeps
}

// NewExportService constructs an ExportService with production PostgreSQL defaults.
func NewExportService(deps ExportServiceDeps) *ExportService {
	if deps.ListAccountingExport == nil {
		deps.ListAccountingExport = postgres.FuncListAccountingExportPG
	}
	if deps.NowFn == nil {
		deps.NowFn = time.Now
	}
	return &ExportService{deps: deps}
}

// QuarterBoundsUTC computes exact UTC half-open [QStart, QEnd) Unix millisecond bounds for (year, quarter).
func QuarterBoundsUTC(year, quarter int) (startMs int64, endMs int64, err error) {
	if year < 2020 || year > 2100 {
		return 0, 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Year must be between 2020 and 2100.", nil)
	}
	if quarter < 1 || quarter > 4 {
		return 0, 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Quarter must be between 1 and 4.", nil)
	}
	startMonth := time.Month((quarter-1)*3 + 1)
	start := time.Date(year, startMonth, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 3, 0)
	return start.UnixMilli(), end.UnixMilli(), nil
}

// GenerateQuarterlyOSSExport builds the EU One-Stop-Shop quarterly VAT declaration export (ossOnly = true).
func (s *ExportService) GenerateQuarterlyOSSExport(
	ctx context.Context,
	req billing_models.AdminExportRequest,
) (billing_models.AdminExportResponse, error) {
	return s.generateQuarterlyExport(ctx, req, true, ExportTypeOSS)
}

// GenerateQuarterlyEReportingExport builds the French e-reporting / full ledger quarterly export (ossOnly = false).
func (s *ExportService) GenerateQuarterlyEReportingExport(
	ctx context.Context,
	req billing_models.AdminExportRequest,
) (billing_models.AdminExportResponse, error) {
	return s.generateQuarterlyExport(ctx, req, false, ExportTypeEReporting)
}

func (s *ExportService) generateQuarterlyExport(
	ctx context.Context,
	req billing_models.AdminExportRequest,
	ossOnly bool,
	exportType string,
) (billing_models.AdminExportResponse, error) {
	if err := req.Validate(); err != nil {
		return billing_models.AdminExportResponse{}, err
	}

	startMs, endMs, err := QuarterBoundsUTC(req.Year, req.Quarter)
	if err != nil {
		return billing_models.AdminExportResponse{}, err
	}

	rows, err := s.deps.ListAccountingExport(ctx, startMs, endMs, ossOnly)
	if err != nil {
		return billing_models.AdminExportResponse{}, err
	}
	if rows == nil {
		rows = make([]billing_models.AccountingExportRow, 0)
	}

	var (
		totalEURNet   int64
		totalEURVAT   int64
		totalEURGross int64
	)
	totalsByCurrency := make(map[string]billing_models.CurrencyExportTotals)
	for _, row := range rows {
		totalEURNet, err = SafeAddInt64(totalEURNet, row.EURNetAmountMinor)
		if err != nil {
			return billing_models.AdminExportResponse{}, err
		}

		ccy := strings.ToUpper(strings.TrimSpace(row.Currency))
		if ccy == "" {
			ccy = billing_models.CurrencyEUR
		}
		fxRate := row.FXRateMicros
		if fxRate <= 0 {
			if ccy == billing_models.CurrencyEUR {
				fxRate = FXRateMicrosScale
			} else {
				return billing_models.AdminExportResponse{}, numan_error.NewAppError(
					500,
					numan_error.CodeBillingFXRateUnavailable,
					"Accounting export row is missing positive fx_rate_micros for non-EUR currency.",
					nil,
				)
			}
		}

		rowEURGross, errGross := ConvertToEURMinor(row.GrossAmountMinor, fxRate)
		if errGross != nil {
			return billing_models.AdminExportResponse{}, errGross
		}
		// Derive rowEURVAT as (rowEURGross - row.EURNetAmountMinor) so EUR totals strictly preserve
		// the HT + TVA == TTC accounting identity across multi-currency half-up conversions.
		rowEURVAT, errVAT := SafeSubInt64(rowEURGross, row.EURNetAmountMinor)
		if errVAT != nil {
			return billing_models.AdminExportResponse{}, errVAT
		}

		totalEURVAT, err = SafeAddInt64(totalEURVAT, rowEURVAT)
		if err != nil {
			return billing_models.AdminExportResponse{}, err
		}
		totalEURGross, err = SafeAddInt64(totalEURGross, rowEURGross)
		if err != nil {
			return billing_models.AdminExportResponse{}, err
		}

		bucket := totalsByCurrency[ccy]
		bucket.Currency = ccy
		bucket.NetAmountMinor, err = SafeAddInt64(bucket.NetAmountMinor, row.NetAmountMinor)
		if err != nil {
			return billing_models.AdminExportResponse{}, err
		}
		bucket.VATAmountMinor, err = SafeAddInt64(bucket.VATAmountMinor, row.VATAmountMinor)
		if err != nil {
			return billing_models.AdminExportResponse{}, err
		}
		bucket.GrossAmountMinor, err = SafeAddInt64(bucket.GrossAmountMinor, row.GrossAmountMinor)
		if err != nil {
			return billing_models.AdminExportResponse{}, err
		}
		bucket.RowCount++
		totalsByCurrency[ccy] = bucket
	}

	var csvPayload string
	if strings.EqualFold(strings.TrimSpace(req.Format), "csv") {
		encoded, errCSV := encodeAccountingExportCSV(rows)
		if errCSV != nil {
			return billing_models.AdminExportResponse{}, errCSV
		}
		csvPayload = encoded
	}

	return billing_models.AdminExportResponse{
		ExportType:       exportType,
		Year:             req.Year,
		Quarter:          req.Quarter,
		GeneratedAtMs:    s.deps.NowFn().UTC().UnixMilli(),
		TotalEURNetMinor: totalEURNet,
		TotalVATMinor:    totalEURVAT,
		TotalGrossMinor:  totalEURGross,
		TotalsByCurrency: totalsByCurrency,
		RowCount:         len(rows),
		Rows:             rows,
		CSVPayload:       csvPayload,
	}, nil
}

func encodeAccountingExportCSV(rows []billing_models.AccountingExportRow) (string, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)

	header := []string{
		"document_type",
		"document_number",
		"original_invoice_ref",
		"settled_at_ms",
		"issued_at_ms",
		"currency",
		"net_amount_minor",
		"vat_amount_minor",
		"vat_rate_bps",
		"gross_amount_minor",
		"fx_rate_micros",
		"eur_net_amount_minor",
		"customer_country_code",
		"oss_applied",
		"franchise_applied",
		"provider",
		"external_ref_id",
	}
	if err := w.Write(header); err != nil {
		return "", numan_error.NewInternal(err)
	}

	for _, r := range rows {
		record := []string{
			sanitizeCSVText(r.DocumentType),
			sanitizeCSVText(r.DocumentNumber),
			sanitizeCSVText(r.OriginalInvoiceRef),
			strconv.FormatInt(r.SettledAtMs, 10),
			strconv.FormatInt(r.IssuedAtMs, 10),
			sanitizeCSVText(r.Currency),
			strconv.FormatInt(r.NetAmountMinor, 10),
			strconv.FormatInt(r.VATAmountMinor, 10),
			strconv.FormatInt(r.VATRateBps, 10),
			strconv.FormatInt(r.GrossAmountMinor, 10),
			strconv.FormatInt(r.FXRateMicros, 10),
			strconv.FormatInt(r.EURNetAmountMinor, 10),
			sanitizeCSVText(r.CustomerCountryCode),
			strconv.FormatBool(r.OSSApplied),
			strconv.FormatBool(r.FranchiseApplied),
			sanitizeCSVText(r.Provider),
			sanitizeCSVText(r.ExternalRefID),
		}
		if err := w.Write(record); err != nil {
			return "", numan_error.NewInternal(err)
		}
	}

	w.Flush()
	if err := w.Error(); err != nil {
		return "", numan_error.NewInternal(err)
	}
	return buf.String(), nil
}

// sanitizeCSVText prevents CSV spreadsheet formula injection on untrusted text columns,
// including payloads padded with leading spaces or tabs (e.g. " =1+1").
func sanitizeCSVText(s string) string {
	if s == "" {
		return ""
	}
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if trimmed != "" {
		switch trimmed[0] {
		case '=', '+', '-', '@':
			return "'" + s
		}
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	default:
		return s
	}
}
