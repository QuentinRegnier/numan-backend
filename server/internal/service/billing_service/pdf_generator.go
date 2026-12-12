package billing_service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// InvoicePDFData holds all statutory fields rendered into an immutable PDF 1.4 invoice (FAC-YYYY-XXXXXX).
type InvoicePDFData struct {
	LegalEntityName      string
	LegalEntityAddress   string
	SIRET                string
	SIREN                string
	VATOrOSSID           string
	InvoiceNumber        string
	IssuedAtMs           int64
	CustomerRef          string
	CustomerCountryCode  string
	ServicePeriodStartMs int64
	ServicePeriodEndMs   int64
	LineDescription      string
	Currency             string
	NetAmountMinor       int64
	VATRateBps           int64
	VATAmountMinor       int64
	GrossAmountMinor     int64
	LegalMention         string
	Provider             string
	ExternalRefID        string
}

// CreditNotePDFData holds all statutory fields rendered into an immutable PDF 1.4 credit note (AVO-YYYY-XXXXXX).
type CreditNotePDFData struct {
	LegalEntityName       string
	LegalEntityAddress    string
	SIRET                 string
	SIREN                 string
	VATOrOSSID            string
	CreditNoteNumber      string
	OriginalInvoiceNumber string
	IssuedAtMs            int64
	CustomerRef           string
	CustomerCountryCode   string
	Reason                string
	LineDescription       string
	Currency              string
	NetAmountMinor        int64
	VATRateBps            int64
	VATAmountMinor        int64
	GrossAmountMinor      int64
	LegalMention          string
}

// GenerateInvoicePDF renders a spec-compliant PDF 1.4 invoice document using pure Go (zero CGO, zero external deps).
// Output is 100% deterministic for identical inputs and returns (pdfBytes, lowercaseSHA256Hex, err).
func GenerateInvoicePDF(doc InvoicePDFData) ([]byte, string, error) {
	if err := validateInvoicePDFData(doc); err != nil {
		return nil, "", err
	}

	var lines []pdfLine
	lines = append(lines,
		pdfLine{text: "FACTURE / INVOICE", bold: true, size: 18, y: 790},
		pdfLine{text: fmt.Sprintf("Document No: %s", doc.InvoiceNumber), bold: true, size: 11, y: 766},
		pdfLine{text: fmt.Sprintf("Issue Date (UTC): %s", formatUTCISO(doc.IssuedAtMs)), bold: false, size: 10, y: 750},
	)

	// Seller identification block.
	lines = append(lines,
		pdfLine{text: "ISSUER / EMETTEUR", bold: true, size: 10, y: 720},
		pdfLine{text: doc.LegalEntityName, bold: true, size: 10, y: 705},
		pdfLine{text: doc.LegalEntityAddress, bold: false, size: 9, y: 691},
	)

	y := 677
	if strings.TrimSpace(doc.SIRET) != "" {
		lines = append(lines, pdfLine{text: fmt.Sprintf("SIRET: %s", doc.SIRET), bold: false, size: 9, y: y})
		y -= 14
	}
	if strings.TrimSpace(doc.SIREN) != "" {
		lines = append(lines, pdfLine{text: fmt.Sprintf("SIREN: %s", doc.SIREN), bold: false, size: 9, y: y})
		y -= 14
	}
	if strings.TrimSpace(doc.VATOrOSSID) != "" {
		lines = append(lines, pdfLine{text: fmt.Sprintf("VAT / OSS ID: %s", doc.VATOrOSSID), bold: false, size: 9, y: y})
		y -= 14
	}

	// Minimized customer block (GDPR-minimized identifier + tax country).
	y -= 12
	lines = append(lines,
		pdfLine{text: "CUSTOMER / CLIENT", bold: true, size: 10, y: y},
		pdfLine{text: fmt.Sprintf("Customer Ref: %s", doc.CustomerRef), bold: false, size: 9, y: y - 14},
		pdfLine{text: fmt.Sprintf("Tax Jurisdiction: %s", strings.ToUpper(strings.TrimSpace(doc.CustomerCountryCode))), bold: false, size: 9, y: y - 28},
	)
	y -= 54

	// Service period & line item breakdown.
	periodStr := formatServicePeriod(doc.ServicePeriodStartMs, doc.ServicePeriodEndMs)
	lines = append(lines,
		pdfLine{text: "SERVICE DETAILS / PRESTATION", bold: true, size: 10, y: y},
		pdfLine{text: fmt.Sprintf("Description: %s", doc.LineDescription), bold: false, size: 10, y: y - 16},
		pdfLine{text: fmt.Sprintf("Service Period (UTC): %s", periodStr), bold: false, size: 9, y: y - 30},
	)
	if strings.TrimSpace(doc.Provider) != "" || strings.TrimSpace(doc.ExternalRefID) != "" {
		lines = append(lines, pdfLine{
			text: fmt.Sprintf("Payment Ref: %s / %s", doc.Provider, doc.ExternalRefID),
			bold: false,
			size: 9,
			y:    y - 44,
		})
		y -= 14
	}
	y -= 60

	// Monetary summary (exact integer formatting, zero float64).
	cur := strings.ToUpper(strings.TrimSpace(doc.Currency))
	lines = append(lines,
		pdfLine{text: "AMOUNTS / MONTANTS", bold: true, size: 10, y: y},
		pdfLine{text: fmt.Sprintf("Currency: %s", cur), bold: false, size: 9, y: y - 16},
		pdfLine{text: fmt.Sprintf("Net Amount (HT): %s", formatMinorUnits(doc.NetAmountMinor, cur)), bold: false, size: 10, y: y - 32},
		pdfLine{text: fmt.Sprintf("VAT Rate (%s): %s", formatBpsRate(doc.VATRateBps), formatMinorUnits(doc.VATAmountMinor, cur)), bold: false, size: 10, y: y - 48},
		pdfLine{text: fmt.Sprintf("Total Gross (TTC): %s", formatMinorUnits(doc.GrossAmountMinor, cur)), bold: true, size: 11, y: y - 66},
	)
	y -= 98

	// Mandatory fiscal legal mention (OSS or Art. 293 B CGI or domestic VAT).
	lines = append(lines,
		pdfLine{text: "LEGAL NOTICE / MENTION LEGALE", bold: true, size: 9, y: y},
		pdfLine{text: doc.LegalMention, bold: false, size: 9, y: y - 14},
	)

	pdfBytes := buildPDF14(lines)
	sum := sha256.Sum256(pdfBytes)
	return pdfBytes, hex.EncodeToString(sum[:]), nil
}

// GenerateCreditNotePDF renders a spec-compliant PDF 1.4 credit note (AVO-YYYY-XXXXXX) referencing
// its original invoice number. Output is 100% deterministic for identical inputs.
func GenerateCreditNotePDF(doc CreditNotePDFData) ([]byte, string, error) {
	if err := validateCreditNotePDFData(doc); err != nil {
		return nil, "", err
	}

	var lines []pdfLine
	lines = append(lines,
		pdfLine{text: "AVOIR / CREDIT NOTE", bold: true, size: 18, y: 790},
		pdfLine{text: fmt.Sprintf("Credit Note No: %s", doc.CreditNoteNumber), bold: true, size: 11, y: 766},
		pdfLine{text: fmt.Sprintf("Original Invoice No: %s", doc.OriginalInvoiceNumber), bold: true, size: 10, y: 750},
		pdfLine{text: fmt.Sprintf("Issue Date (UTC): %s", formatUTCISO(doc.IssuedAtMs)), bold: false, size: 10, y: 734},
	)

	// Seller identification block.
	lines = append(lines,
		pdfLine{text: "ISSUER / EMETTEUR", bold: true, size: 10, y: 704},
		pdfLine{text: doc.LegalEntityName, bold: true, size: 10, y: 689},
		pdfLine{text: doc.LegalEntityAddress, bold: false, size: 9, y: 675},
	)

	y := 661
	if strings.TrimSpace(doc.SIRET) != "" {
		lines = append(lines, pdfLine{text: fmt.Sprintf("SIRET: %s", doc.SIRET), bold: false, size: 9, y: y})
		y -= 14
	}
	if strings.TrimSpace(doc.SIREN) != "" {
		lines = append(lines, pdfLine{text: fmt.Sprintf("SIREN: %s", doc.SIREN), bold: false, size: 9, y: y})
		y -= 14
	}
	if strings.TrimSpace(doc.VATOrOSSID) != "" {
		lines = append(lines, pdfLine{text: fmt.Sprintf("VAT / OSS ID: %s", doc.VATOrOSSID), bold: false, size: 9, y: y})
		y -= 14
	}

	// Minimized customer block.
	y -= 12
	lines = append(lines,
		pdfLine{text: "CUSTOMER / CLIENT", bold: true, size: 10, y: y},
		pdfLine{text: fmt.Sprintf("Customer Ref: %s", doc.CustomerRef), bold: false, size: 9, y: y - 14},
		pdfLine{text: fmt.Sprintf("Tax Jurisdiction: %s", strings.ToUpper(strings.TrimSpace(doc.CustomerCountryCode))), bold: false, size: 9, y: y - 28},
	)
	y -= 54

	// Credit details.
	lines = append(lines,
		pdfLine{text: "CREDIT NOTE DETAILS / MOTIF", bold: true, size: 10, y: y},
		pdfLine{text: fmt.Sprintf("Description: %s", doc.LineDescription), bold: false, size: 10, y: y - 16},
		pdfLine{text: fmt.Sprintf("Reason: %s", doc.Reason), bold: false, size: 9, y: y - 30},
	)
	y -= 58

	// Monetary summary (exact integer formatting).
	cur := strings.ToUpper(strings.TrimSpace(doc.Currency))
	lines = append(lines,
		pdfLine{text: "CREDITED AMOUNTS / MONTANTS CREDITES", bold: true, size: 10, y: y},
		pdfLine{text: fmt.Sprintf("Currency: %s", cur), bold: false, size: 9, y: y - 16},
		pdfLine{text: fmt.Sprintf("Net Amount (HT): %s", formatMinorUnits(doc.NetAmountMinor, cur)), bold: false, size: 10, y: y - 32},
		pdfLine{text: fmt.Sprintf("VAT Rate (%s): %s", formatBpsRate(doc.VATRateBps), formatMinorUnits(doc.VATAmountMinor, cur)), bold: false, size: 10, y: y - 48},
		pdfLine{text: fmt.Sprintf("Total Credit (TTC): %s", formatMinorUnits(doc.GrossAmountMinor, cur)), bold: true, size: 11, y: y - 66},
	)
	y -= 98

	// Legal mention.
	lines = append(lines,
		pdfLine{text: "LEGAL NOTICE / MENTION LEGALE", bold: true, size: 9, y: y},
		pdfLine{text: doc.LegalMention, bold: false, size: 9, y: y - 14},
	)

	pdfBytes := buildPDF14(lines)
	sum := sha256.Sum256(pdfBytes)
	return pdfBytes, hex.EncodeToString(sum[:]), nil
}

func validateInvoicePDFData(doc InvoicePDFData) error {
	if strings.TrimSpace(doc.LegalEntityName) == "" || strings.TrimSpace(doc.LegalEntityAddress) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Legal entity name and address are required for invoice PDF.", nil)
	}
	if strings.TrimSpace(doc.SIRET) == "" && strings.TrimSpace(doc.SIREN) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SIRET or SIREN is required for invoice PDF.", nil)
	}
	if strings.TrimSpace(doc.InvoiceNumber) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invoice number is required for invoice PDF.", nil)
	}
	if doc.IssuedAtMs <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "IssuedAtMs must be positive for invoice PDF.", nil)
	}
	if strings.TrimSpace(doc.CustomerRef) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Minimized customer reference is required for invoice PDF.", nil)
	}
	if strings.TrimSpace(doc.LineDescription) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Line description is required for invoice PDF.", nil)
	}
	if !billing_models.IsSupportedCurrency(doc.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Unsupported currency for invoice PDF.", nil)
	}
	if strings.TrimSpace(doc.CustomerCountryCode) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Customer country code is required for invoice PDF.", nil)
	}
	if doc.NetAmountMinor < 0 || doc.VATAmountMinor < 0 || doc.GrossAmountMinor < 0 || doc.NetAmountMinor+doc.VATAmountMinor != doc.GrossAmountMinor {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invoice PDF amounts must satisfy Net + VAT == Gross.", nil)
	}
	if strings.TrimSpace(doc.LegalMention) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Legal mention is required for invoice PDF.", nil)
	}
	return nil
}

func validateCreditNotePDFData(doc CreditNotePDFData) error {
	if strings.TrimSpace(doc.LegalEntityName) == "" || strings.TrimSpace(doc.LegalEntityAddress) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Legal entity name and address are required for credit note PDF.", nil)
	}
	if strings.TrimSpace(doc.SIRET) == "" && strings.TrimSpace(doc.SIREN) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SIRET or SIREN is required for credit note PDF.", nil)
	}
	if strings.TrimSpace(doc.CreditNoteNumber) == "" || strings.TrimSpace(doc.OriginalInvoiceNumber) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Credit note number and original invoice number are required.", nil)
	}
	if doc.IssuedAtMs <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "IssuedAtMs must be positive for credit note PDF.", nil)
	}
	if strings.TrimSpace(doc.CustomerRef) == "" || strings.TrimSpace(doc.LineDescription) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Customer reference and line description are required for credit note PDF.", nil)
	}
	if !billing_models.IsSupportedCurrency(doc.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Unsupported currency for credit note PDF.", nil)
	}
	if strings.TrimSpace(doc.LegalMention) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Legal mention is required for credit note PDF.", nil)
	}
	return nil
}

type pdfLine struct {
	text string
	bold bool
	size int
	y    int
}

// buildPDF14 constructs a valid single-page A4 PDF 1.4 file with exact byte offsets in its xref table
// and wraps overlong lines so legal mentions and addresses never clip off the right edge of A4.
func buildPDF14(lines []pdfLine) []byte {
	var stream bytes.Buffer
	stream.WriteString("BT\n")
	for _, ln := range lines {
		fontName := "/F1"
		if ln.bold {
			fontName = "/F2"
		}
		wrapped := wrapPDFLine(ln.text, maxPDFCharsForSize(ln.size))
		lineStep := ln.size + 3
		for idx, part := range wrapped {
			yPos := ln.y - (idx * lineStep)
			if yPos < 24 {
				break
			}
			stream.WriteString(fmt.Sprintf("%s %d Tf\n", fontName, ln.size))
			stream.WriteString(fmt.Sprintf("1 0 0 1 50 %d Tm\n", yPos))
			stream.WriteString("(")
			stream.WriteString(escapePDFString(part))
			stream.WriteString(") Tj\n")
		}
	}
	stream.WriteString("ET\n")
	contentBytes := stream.Bytes()

	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 4 0 R /F2 5 0 R >> >> /Contents 6 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(contentBytes), string(contentBytes)),
	}

	var out bytes.Buffer
	// PDF 1.4 header + binary comment marker per ISO 32000-1 §7.5.2.
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")

	offsets := make([]int, len(objects)+1)
	for i, objBody := range objects {
		objNum := i + 1
		offsets[objNum] = out.Len()
		out.WriteString(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", objNum, objBody))
	}

	xrefOffset := out.Len()
	out.WriteString(fmt.Sprintf("xref\n0 %d\n", len(objects)+1))
	// Entry 0: free object head (exact 20 bytes including trailing space + LF).
	out.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objects); i++ {
		out.WriteString(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
	}

	out.WriteString(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\n", len(objects)+1))
	out.WriteString(fmt.Sprintf("startxref\n%d\n%%%%EOF\n", xrefOffset))

	return out.Bytes()
}

// escapePDFString safely escapes arbitrary user/metadata text for inclusion inside a PDF literal string `(...)`.
// Neutralizes parentheses, backslashes, CR/LF/NUL/control characters (preventing PDF operator injection),
// and maps common WinAnsi characters safely via octal escapes.
func escapePDFString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '(':
			b.WriteString(`\(`)
		case ')':
			b.WriteString(`\)`)
		case '\r', '\n', '\t':
			b.WriteByte(' ')
		default:
			if r < 0x20 || r == 0x7f {
				// Strip all remaining ASCII control characters to prevent stream/header injection.
				continue
			}
			if r >= 0x20 && r <= 0x7e {
				b.WriteByte(byte(r))
				continue
			}
			if r == '€' {
				b.WriteString(`\200`) // WinAnsi euro sign (0x80 = octal 200)
				continue
			}
			if r >= 0xa0 && r <= 0xff {
				// Latin-1 supplement maps 1:1 to WinAnsiEncoding.
				b.WriteString(fmt.Sprintf("\\%03o", byte(r)))
				continue
			}
			// Replace unsupported non-WinAnsi runes with safe ASCII placeholder.
			b.WriteByte('?')
		}
	}
	return b.String()
}

func formatUTCISO(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func formatServicePeriod(startMs, endMs int64) string {
	if startMs <= 0 && endMs <= 0 {
		return "N/A"
	}
	startStr := "N/A"
	if startMs > 0 {
		startStr = time.UnixMilli(startMs).UTC().Format("2006-01-02")
	}
	endStr := "N/A"
	if endMs > 0 {
		endStr = time.UnixMilli(endMs).UTC().Format("2006-01-02")
	}
	return startStr + " to " + endStr
}

// formatMinorUnits formats integer minor units (e.g. 999 EUR -> "9.99 EUR", -999 EUR -> "-9.99 EUR") without floats.
func formatMinorUnits(minor int64, currency string) string {
	sign := ""
	absVal := minor
	if minor < 0 {
		sign = "-"
		absVal = -minor
	}
	major := absVal / 100
	frac := absVal % 100
	return fmt.Sprintf("%s%d.%02d %s", sign, major, frac, currency)
}

// formatBpsRate formats basis points (e.g. 2000 -> "20.00%", 810 -> "8.10%") without floats.
func formatBpsRate(bps int64) string {
	if bps < 0 {
		bps = 0
	}
	whole := bps / 100
	frac := bps % 100
	return strconv.FormatInt(whole, 10) + "." + fmt.Sprintf("%02d", frac) + "%"
}

func maxPDFCharsForSize(size int) int {
	if size <= 9 {
		return 92
	}
	if size <= 10 {
		return 82
	}
	if size <= 12 {
		return 68
	}
	return 52
}

func wrapPDFLine(text string, maxChars int) []string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || maxChars <= 0 {
		return []string{trimmed}
	}
	runes := []rune(trimmed)
	if len(runes) <= maxChars {
		return []string{trimmed}
	}
	var out []string
	words := strings.Fields(trimmed)
	var cur strings.Builder
	curLen := 0
	for _, w := range words {
		wRunes := []rune(w)
		if curLen == 0 {
			if len(wRunes) <= maxChars {
				cur.WriteString(w)
				curLen = len(wRunes)
			} else {
				for len(wRunes) > maxChars {
					out = append(out, string(wRunes[:maxChars]))
					wRunes = wRunes[maxChars:]
				}
				cur.WriteString(string(wRunes))
				curLen = len(wRunes)
			}
			continue
		}
		if curLen+1+len(wRunes) <= maxChars {
			cur.WriteByte(' ')
			cur.WriteString(w)
			curLen += 1 + len(wRunes)
		} else {
			out = append(out, cur.String())
			cur.Reset()
			if len(wRunes) <= maxChars {
				cur.WriteString(w)
				curLen = len(wRunes)
			} else {
				for len(wRunes) > maxChars {
					out = append(out, string(wRunes[:maxChars]))
					wRunes = wRunes[maxChars:]
				}
				cur.WriteString(string(wRunes))
				curLen = len(wRunes)
			}
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
