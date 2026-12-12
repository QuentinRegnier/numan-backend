package billing_service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/stretchr/testify/require"
)

func assertValidPDF14Structure(t *testing.T, pdf []byte) {
	t.Helper()
	require.True(t, bytes.HasPrefix(pdf, []byte("%PDF-1.4\n")), "PDF must start with %%PDF-1.4 header")
	require.True(t, bytes.HasSuffix(pdf, []byte("%%EOF\n")), "PDF must end with %%%%EOF footer")

	// Parse startxref offset and verify xref table starts at exact byte offset.
	text := string(pdf)
	startXrefIdx := strings.LastIndex(text, "startxref\n")
	require.Greater(t, startXrefIdx, 0, "startxref marker missing")

	afterStartXref := text[startXrefIdx+len("startxref\n"):]
	lines := strings.Split(afterStartXref, "\n")
	require.GreaterOrEqual(t, len(lines), 2)

	xrefOffset, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	require.NoError(t, err)
	require.Greater(t, xrefOffset, 0)
	require.Less(t, xrefOffset, len(pdf))
	require.True(t, bytes.HasPrefix(pdf[xrefOffset:], []byte("xref\n")), "xref table must start at exact startxref byte offset")

	// Parse xref entries and verify every object offset points to exact `<objNum> 0 obj\n`.
	xrefSection := text[xrefOffset:]
	trailerIdx := strings.Index(xrefSection, "trailer\n")
	require.Greater(t, trailerIdx, 0, "trailer missing after xref")

	xrefLines := strings.Split(strings.TrimSpace(xrefSection[:trailerIdx]), "\n")
	require.GreaterOrEqual(t, len(xrefLines), 3)
	require.Equal(t, "xref", xrefLines[0])
	headerParts := strings.Fields(xrefLines[1])
	require.Len(t, headerParts, 2)
	objCount, err := strconv.Atoi(headerParts[1])
	require.NoError(t, err)
	require.Equal(t, objCount, len(xrefLines)-2)

	// Entry 0 must be free head.
	require.Equal(t, "0000000000 65535 f", strings.TrimSpace(xrefLines[2]))

	for objNum := 1; objNum < objCount; objNum++ {
		entry := xrefLines[2+objNum]
		fields := strings.Fields(entry)
		require.Len(t, fields, 3)
		require.Equal(t, "00000", fields[1])
		require.Equal(t, "n", fields[2])

		off, parseErr := strconv.Atoi(fields[0])
		require.NoError(t, parseErr)
		expectedPrefix := []byte(strconv.Itoa(objNum) + " 0 obj\n")
		require.True(t, bytes.HasPrefix(pdf[off:], expectedPrefix),
			"object %d offset %d did not point to %q", objNum, off, string(expectedPrefix))
	}
}

func TestGenerateInvoicePDF_SpecIntegrityDeterminismAndFields(t *testing.T) {
	issuedMs := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC).UnixMilli()
	startMs := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC).UnixMilli()
	endMs := time.Date(2026, 4, 14, 0, 0, 0, 0, time.UTC).UnixMilli()

	doc := InvoicePDFData{
		LegalEntityName:      "Numan SAS",
		LegalEntityAddress:   "10 Rue de la Paix, 75002 Paris, France",
		SIRET:                "12345678900012",
		SIREN:                "123456789",
		VATOrOSSID:           "FR12123456789",
		InvoiceNumber:        "FAC-2026-000042",
		IssuedAtMs:           issuedMs,
		CustomerRef:          "CUST-9F8A7B6C",
		CustomerCountryCode:  "DE",
		ServicePeriodStartMs: startMs,
		ServicePeriodEndMs:   endMs,
		LineDescription:      "Numan Premium - Monthly Subscription",
		Currency:             billing_models.CurrencyEUR,
		NetAmountMinor:       839,
		VATRateBps:           1900,
		VATAmountMinor:       160,
		GrossAmountMinor:     999,
		LegalMention:         LegalMentionEUOSS,
		Provider:             billing_models.ProviderMollie,
		ExternalRefID:        "tr_abc123",
	}

	pdf1, sha1, err := GenerateInvoicePDF(doc)
	require.NoError(t, err)
	assertValidPDF14Structure(t, pdf1)

	// Verify returned SHA-256 matches actual bytes and is deterministic across identical runs.
	expectedSum := sha256.Sum256(pdf1)
	require.Equal(t, hex.EncodeToString(expectedSum[:]), sha1)

	pdf2, sha2, err := GenerateInvoicePDF(doc)
	require.NoError(t, err)
	require.Equal(t, sha1, sha2)
	require.Equal(t, pdf1, pdf2)

	// Verify all mandatory fields appear in rendered content stream.
	content := string(pdf1)
	for _, needle := range []string{
		"Numan SAS",
		"10 Rue de la Paix, 75002 Paris, France",
		"SIRET: 12345678900012",
		"SIREN: 123456789",
		"VAT / OSS ID: FR12123456789",
		"FAC-2026-000042",
		"2026-03-15T10:30:00Z",
		"CUST-9F8A7B6C",
		"2026-03-15 to 2026-04-14",
		"Numan Premium - Monthly Subscription",
		"8.39 EUR",
		"19.00%",
		"1.60 EUR",
		"9.99 EUR",
		`TVA UE - Guichet unique OSS \(art. 298 sexdecies F CGI\)`,
	} {
		require.Contains(t, content, needle)
	}
}

func TestGenerateCreditNotePDF_FieldsAndIntegrity(t *testing.T) {
	issuedMs := time.Date(2026, 3, 20, 14, 0, 0, 0, time.UTC).UnixMilli()
	doc := CreditNotePDFData{
		LegalEntityName:       "Numan SAS",
		LegalEntityAddress:    "10 Rue de la Paix, 75002 Paris, France",
		SIRET:                 "12345678900012",
		CreditNoteNumber:      "AVO-2026-000007",
		OriginalInvoiceNumber: "FAC-2026-000042",
		IssuedAtMs:            issuedMs,
		CustomerRef:           "CUST-9F8A7B6C",
		CustomerCountryCode:   "FR",
		Reason:                "Commercial goodwill full refund",
		LineDescription:       "Numan Premium - Monthly Subscription (Credit)",
		Currency:              billing_models.CurrencyEUR,
		NetAmountMinor:        -999,
		VATRateBps:            0,
		VATAmountMinor:        0,
		GrossAmountMinor:      -999,
		LegalMention:          LegalMentionFRFranchise,
	}

	pdf, sumHex, err := GenerateCreditNotePDF(doc)
	require.NoError(t, err)
	assertValidPDF14Structure(t, pdf)
	require.Len(t, sumHex, 64)

	content := string(pdf)
	for _, needle := range []string{
		"AVO-2026-000007",
		"FAC-2026-000042",
		"Commercial goodwill full refund",
		"-9.99 EUR",
		"0.00%",
		"TVA non applicable, art. 293 B du CGI",
	} {
		require.Contains(t, content, needle)
	}
}

func TestPDFGenerator_EscapesInjectionPayloads(t *testing.T) {
	issuedMs := time.Date(2026, 3, 20, 14, 0, 0, 0, time.UTC).UnixMilli()
	malicious := "Normal) Tj\n/JavaScript (evil\\payload\r\n\x00) ("
	doc := InvoicePDFData{
		LegalEntityName:     "Numan SAS",
		LegalEntityAddress:  "10 Rue de la Paix, Paris",
		SIRET:               "12345678900012",
		InvoiceNumber:       "FAC-2026-000099",
		IssuedAtMs:          issuedMs,
		CustomerRef:         malicious,
		CustomerCountryCode: "FR",
		LineDescription:     "Plan (Special \\ Edition) é€",
		Currency:            billing_models.CurrencyEUR,
		NetAmountMinor:      499,
		VATRateBps:          0,
		VATAmountMinor:      0,
		GrossAmountMinor:    499,
		LegalMention:        LegalMentionFRFranchise,
	}

	pdf, _, err := GenerateInvoicePDF(doc)
	require.NoError(t, err)
	assertValidPDF14Structure(t, pdf)

	content := string(pdf)
	// Raw unescaped injection must NEVER appear as standalone PDF operator.
	require.NotContains(t, content, "Normal) Tj\n/JavaScript")
	// Escaped literal string MUST contain escaped parens and backslashes and zero raw NUL.
	require.Contains(t, content, `Normal\) Tj /JavaScript \(evil\\payload  \) \(`)
	require.Contains(t, content, `Plan \(Special \\ Edition\) \351\200`)
	require.False(t, bytes.Contains(pdf, []byte{0x00}), "PDF must not contain injected NUL bytes")
}

func TestPDFGenerator_ValidationRejectsMissingFields(t *testing.T) {
	_, _, err := GenerateInvoicePDF(InvoicePDFData{})
	require.Error(t, err)

	_, _, err = GenerateCreditNotePDF(CreditNotePDFData{
		LegalEntityName:    "Numan SAS",
		LegalEntityAddress: "Paris",
		SIRET:              "123",
		CreditNoteNumber:   "AVO-2026-000001",
		// Missing OriginalInvoiceNumber
	})
	require.Error(t, err)
}
