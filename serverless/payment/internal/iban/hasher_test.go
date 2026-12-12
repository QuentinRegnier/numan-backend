package iban

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeAndHash(t *testing.T) {
	h, err := NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	if err != nil {
		t.Fatalf("NewHasher unexpected error: %v", err)
	}

	validIBANs := []struct {
		raw     string
		country string
	}{
		{"FR76 3000 6000 0112 3456 7890 189", "FR"},
		{"fr76-3000-6000-0112-3456-7890-189", "FR"},
		{"DE89 3704 0044 0532 0130 00", "DE"},
		{"GB29 NWBK 6016 1331 9268 19", "GB"},
		{"CH93 0076 2011 6238 5295 7", "CH"},
		{"NL91 ABNA 0417 1643 00", "NL"},
		{"BE68 5390 0754 7034", "BE"},
	}

	frHashes := make(map[string]struct{})
	for _, tc := range validIBANs {
		hash, country, err := h.Hash(tc.raw)
		if err != nil {
			t.Fatalf("Hash(%q) failed: %v", tc.raw, err)
		}
		if country != tc.country {
			t.Fatalf("Hash(%q) country = %q, want %q", tc.raw, country, tc.country)
		}
		if !strings.HasPrefix(hash, "v1:") || len(hash) != 3+64 {
			t.Fatalf("Hash(%q) = %q, expected v1:<64 hex chars>", tc.raw, hash)
		}
		if country == "FR" {
			frHashes[hash] = struct{}{}
		}
	}
	if len(frHashes) != 1 {
		t.Fatalf("formatted/lowercased FR IBANs must hash identically, got %d distinct hashes", len(frHashes))
	}

	// Pepper rotation produces distinct versioned hash.
	h2, err := NewHasher("rotated-pepper-at-least-16-bytes!", "v2")
	if err != nil {
		t.Fatalf("NewHasher v2 failed: %v", err)
	}
	h1Val, _, _ := h.Hash("FR7630006000011234567890189")
	h2Val, _, _ := h2.Hash("FR7630006000011234567890189")
	if h1Val == h2Val || !strings.HasPrefix(h2Val, "v2:") {
		t.Fatalf("expected rotated versioned hash to differ: v1=%q v2=%q", h1Val, h2Val)
	}
}

func TestNormalizeRejectsInvalidIBANs(t *testing.T) {
	invalid := []string{
		"",
		"FR76",                               // too short
		"FR7630006000011234567890188",        // bad mod-97 checksum
		"127630006000011234567890189",        // non-alpha country
		"FRXX30006000011234567890189",        // non-digit check digits
		"FR76 3000 6000 0112 3456 7890 189!", // invalid char
		"FR76" + strings.Repeat("0", 35),     // too long (>34)
	}
	for _, raw := range invalid {
		if _, err := Normalize(raw); !errors.Is(err, ErrInvalidIBAN) {
			t.Errorf("Normalize(%q) error = %v, want ErrInvalidIBAN", raw, err)
		}
	}
}

func TestNewHasherValidation(t *testing.T) {
	if _, err := NewHasher("short", "v1"); !errors.Is(err, ErrInvalidPepper) {
		t.Fatalf("expected ErrInvalidPepper, got %v", err)
	}
	if _, err := NewHasher("0123456789abcdef", "bad"); !errors.Is(err, ErrInvalidVersion) {
		t.Fatalf("expected ErrInvalidVersion, got %v", err)
	}
	h, err := NewHasher("0123456789abcdef", "")
	if err != nil || h.Version() != DefaultHashVersion {
		t.Fatalf("expected default version %q, got %q (err=%v)", DefaultHashVersion, h.Version(), err)
	}
}

func TestRedact(t *testing.T) {
	raw := "customer account FR76 3000 6000 0112 3456 7890 189 and DE89370400440532013000 failed"
	redacted := Redact(raw)
	if strings.Contains(redacted, "FR76") || strings.Contains(redacted, "3000") || strings.Contains(redacted, "DE89") {
		t.Fatalf("Redact leaked raw IBAN: %q", redacted)
	}
	if strings.Count(redacted, RedactedPlaceholder) != 2 {
		t.Fatalf("expected 2 redacted placeholders, got %q", redacted)
	}

	safe := "order_id=ORD-2026-0001 status=settled amount=1999"
	if got := Redact(safe); got != safe {
		t.Fatalf("Redact altered non-IBAN string: got %q, want %q", got, safe)
	}

	// Adjacent prose words MUST NOT be eaten, spaced country/check digits and underscore prefixes MUST be redacted.
	if got := Redact(raw); got != "customer account [REDACTED_IBAN] and [REDACTED_IBAN] failed" {
		t.Fatalf("Redact mangled surrounding prose: got %q", got)
	}
	spaced := "acct=DE 89 3704 0044 0532 0130 00 user_FR7630006000011234567890189 ok"
	if got := Redact(spaced); got != "acct=[REDACTED_IBAN] user_[REDACTED_IBAN] ok" {
		t.Fatalf("Redact failed on spaced check digits or underscore boundary: got %q", got)
	}

	// 24-char lowercase hex trace_id and GoCardless object IDs MUST NOT be falsely redacted.
	traceIDs := "trace_id=ab1234567890abcdef123456 trace2=de1234567890abcdef123456 ev=EV00012345678901 md=MD00012345678901"
	if got := Redact(traceIDs); got != traceIDs {
		t.Fatalf("Redact falsely scrubbed trace ID or PSP ID: got %q", got)
	}
}
