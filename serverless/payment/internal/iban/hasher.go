// Package iban provides privacy-preserving IBAN normalization, ISO 7064 mod-97
// validation, versioned keyed HMAC-SHA256 hashing, bank country extraction, and
// log/error redaction.
//
// # Normalization Rules
//
// Before hashing, every raw IBAN undergoes canonical normalization:
//  1. Strip all ASCII whitespace (' ', '\t', '\r', '\n') and hyphens ('-').
//  2. Convert all ASCII letters to uppercase.
//  3. Validate length is within ISO 13616 bounds (15..34 characters).
//  4. Validate format matches ^[A-Z]{2}[0-9]{2}[A-Z0-9]+$.
//  5. Verify the ISO 7064 MOD-97-10 checksum equals 1.
//
// # Pepper Rotation & Versioned Hash Migration
//
// Every hash is emitted with a version prefix ("v1:<64-char-lowercase-hex>").
// Raw IBANs are NEVER stored or forwarded across the service boundary.
// When rotating BILLING_IBAN_HASH_PEPPER:
//  1. Bump BILLING_IBAN_HASH_VERSION (e.g. "v1" -> "v2") alongside the new pepper.
//  2. Downstream blacklist / deduplication tables store the versioned string so
//     "v1:..." and "v2:..." entries never collide while transitioning.
//  3. Because raw IBANs are not persisted, legacy "v1:..." records remain valid
//     as historical audit entries, and dual-version verification can be enabled
//     during overlap windows if needed.
package iban

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// DefaultHashVersion is the initial version tag prefixed to IBAN hashes.
	DefaultHashVersion = "v1"
	// MinPepperBytes enforces sufficient entropy for keyed IBAN hashing.
	MinPepperBytes = 16
	// RedactedPlaceholder replaces IBAN-like patterns during log/error scrubbing.
	RedactedPlaceholder = "[REDACTED_IBAN]"
)

var (
	// ErrInvalidIBAN indicates the input failed structural or ISO 7064 mod-97 validation.
	ErrInvalidIBAN = errors.New("invalid IBAN")
	// ErrInvalidPepper indicates the configured IBAN hash pepper does not meet minimum length.
	ErrInvalidPepper = errors.New("IBAN hash pepper must be at least 16 bytes")
	// ErrInvalidVersion indicates the hash version prefix is invalid.
	ErrInvalidVersion = errors.New("IBAN hash version must match v<digits>")

	versionPattern = regexp.MustCompile(`^v[0-9]+$`)
	// Matches potential IBAN strings (including formatted with spaces/hyphens, e.g. "DE 89 ...")
	// delimited by non-alphanumeric boundaries (so "_FR76..." is also caught unlike \b).
	ibanRedactPattern = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])([A-Z]{2}[\s-]?[0-9]{2}(?:[\s-]?[A-Z0-9]){11,30})(?:$|[^A-Z0-9])`)

	// ISO 13616 IBAN lengths by country code used to eliminate false-positive redaction
	// of random hex trace IDs and provider object IDs while still catching real IBANs and typos.
	ibanCountryLengths = map[string]int{
		"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16,
		"BG": 22, "BH": 22, "BI": 27, "BR": 29, "BY": 28, "CH": 21, "CR": 22,
		"CY": 28, "CZ": 24, "DE": 22, "DJ": 27, "DK": 18, "DO": 28, "EE": 20,
		"EG": 29, "ES": 24, "FI": 18, "FK": 18, "FO": 18, "FR": 27, "GB": 22,
		"GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28, "HR": 21, "HU": 28,
		"IE": 22, "IL": 23, "IQ": 23, "IS": 26, "IT": 27, "JO": 30, "KW": 30,
		"KZ": 20, "LB": 28, "LC": 32, "LI": 21, "LT": 20, "LU": 20, "LV": 21,
		"LY": 25, "MC": 27, "MD": 24, "ME": 22, "MK": 19, "MN": 20, "MR": 27,
		"MT": 31, "MU": 30, "NI": 28, "NL": 18, "NO": 15, "OM": 23, "PK": 24,
		"PL": 28, "PS": 29, "PT": 25, "QA": 29, "RO": 24, "RS": 22, "RU": 33,
		"SA": 24, "SC": 31, "SD": 18, "SE": 24, "SI": 19, "SK": 24, "SM": 27,
		"SO": 23, "ST": 25, "SV": 28, "TL": 23, "TN": 24, "TR": 26, "UA": 29,
		"VA": 22, "VG": 24, "XK": 20, "YE": 30,
	}
)

// Hasher computes versioned HMAC-SHA256 digests of normalized IBANs.
type Hasher struct {
	pepper  []byte
	version string
}

// NewHasher builds a Hasher with a validated pepper and version prefix.
func NewHasher(pepper string, version string) (*Hasher, error) {
	if len(pepper) < MinPepperBytes {
		return nil, ErrInvalidPepper
	}
	v := strings.TrimSpace(version)
	if v == "" {
		v = DefaultHashVersion
	}
	if !versionPattern.MatchString(v) {
		return nil, ErrInvalidVersion
	}
	pepperCopy := make([]byte, len(pepper))
	copy(pepperCopy, pepper)
	return &Hasher{
		pepper:  pepperCopy,
		version: v,
	}, nil
}

// Version returns the active hash version prefix (e.g. "v1").
func (h *Hasher) Version() string {
	if h == nil {
		return ""
	}
	return h.version
}

// Normalize cleans whitespace/hyphens, uppercases ASCII, and validates ISO 13616
// structure and ISO 7064 MOD-97-10 checksum.
func Normalize(raw string) (string, error) {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch c {
		case ' ', '\t', '\r', '\n', '-':
			continue
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b.WriteByte(c)
	}
	norm := b.String()
	if len(norm) < 15 || len(norm) > 34 {
		return "", ErrInvalidIBAN
	}
	// First 2 chars: country code [A-Z]{2}
	if !isUpperAlpha(norm[0]) || !isUpperAlpha(norm[1]) {
		return "", ErrInvalidIBAN
	}
	// Next 2 chars: check digits [0-9]{2}
	if !isDigit(norm[2]) || !isDigit(norm[3]) {
		return "", ErrInvalidIBAN
	}
	// Remainder: BBAN [A-Z0-9]+
	for i := 4; i < len(norm); i++ {
		if !isUpperAlpha(norm[i]) && !isDigit(norm[i]) {
			return "", ErrInvalidIBAN
		}
	}
	if !validMod97(norm) {
		return "", ErrInvalidIBAN
	}
	return norm, nil
}

// Hash normalizes rawIBAN, validates ISO 7064 mod-97, and returns the versioned
// keyed hash ("v1:<hex>") and ISO-3166-1 alpha-2 bank country code.
func (h *Hasher) Hash(rawIBAN string) (hash string, bankCountry string, err error) {
	if h == nil || len(h.pepper) < MinPepperBytes {
		return "", "", ErrInvalidPepper
	}
	norm, err := Normalize(rawIBAN)
	if err != nil {
		return "", "", err
	}
	mac := hmac.New(sha256.New, h.pepper)
	_, _ = mac.Write([]byte(norm))
	digest := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s:%s", h.version, digest), norm[:2], nil
}

// Redact scrubs raw IBAN-like sequences from arbitrary text so raw IBANs never
// appear in structured logs or error messages, without corrupting lowercase hex
// trace IDs, provider object references, or adjacent English words.
func Redact(input string) string {
	if input == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(input))
	cursor := 0
	for cursor < len(input) {
		loc := ibanRedactPattern.FindStringSubmatchIndex(input[cursor:])
		if loc == nil {
			out.WriteString(input[cursor:])
			break
		}
		candStart := cursor + loc[2]
		candEnd := cursor + loc[3]
		candidate := input[candStart:candEnd]
		out.WriteString(input[cursor:candStart])
		if redactEnd := findRedactablePrefixEnd(candidate); redactEnd > 0 {
			out.WriteString(RedactedPlaceholder)
			cursor = candStart + redactEnd
		} else {
			out.WriteString(candidate[:2])
			cursor = candStart + 2
		}
	}
	return out.String()
}

// findRedactablePrefixEnd trims trailing space/hyphen-separated tokens (such as adjacent
// prose words like "and" or "failed" consumed by the greedy regex) from the right until
// the longest redactable IBAN prefix is found.
func findRedactablePrefixEnd(candidate string) int {
	end := len(candidate)
	for end >= 15 {
		prefix := candidate[:end]
		if shouldRedactCandidate(prefix) {
			return end
		}
		// Step back to the start of the last separator-delimited token.
		sepIdx := strings.LastIndexAny(prefix, " \t\r\n-")
		if sepIdx < 0 {
			break
		}
		for sepIdx > 0 && isFormatChar(prefix[sepIdx-1]) {
			sepIdx--
		}
		end = sepIdx
	}
	return 0
}

func isFormatChar(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '-'
}

func shouldRedactCandidate(candidate string) bool {
	stripped := stripFormatChars(candidate)
	if len(stripped) < 15 || len(stripped) > 34 {
		return false
	}
	hasFormatting := len(stripped) != len(candidate)
	// Pure unformatted lowercase hex with hex letters in the BBAN position is almost
	// certainly a trace_id / digest rather than an IBAN (which uses digits in BBAN for
	// hex-letter countries like DE/BE/EE/BA).
	if !hasFormatting && isLowercaseHex(stripped) && hasLowerHexLetter(stripped[4:]) {
		return false
	}
	upper := strings.ToUpper(stripped)
	expectedLen, knownCountry := ibanCountryLengths[upper[:2]]
	if _, err := Normalize(candidate); err == nil {
		if knownCountry && len(upper) == expectedLen {
			return true
		}
		// Still redact syntactically valid mod-97 IBANs unless they look like random hex.
		return !isLowercaseHex(stripped)
	}
	// Typo fallback: only scrub checksum-failing strings if they match a real ISO 13616
	// country + exact country IBAN length (and are formatted or not pure lowercase hex).
	if knownCountry && len(upper) == expectedLen && hasAtLeastFourDigits(upper[4:]) {
		return hasFormatting || !isLowercaseHex(stripped)
	}
	return false
}

func isLowercaseHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func hasLowerHexLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'f' {
			return true
		}
	}
	return false
}

func stripFormatChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n', '-':
			continue
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func hasAtLeastFourDigits(s string) bool {
	count := 0
	for i := 0; i < len(s); i++ {
		if isDigit(s[i]) {
			count++
			if count >= 4 {
				return true
			}
		}
	}
	return false
}

// validMod97 computes ISO 7064 MOD-97-10 on a structurally validated uppercase IBAN.
func validMod97(norm string) bool {
	rearranged := norm[4:] + norm[:4]
	rem := 0
	for i := 0; i < len(rearranged); i++ {
		c := rearranged[i]
		if isDigit(c) {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			val := int(c-'A') + 10
			rem = (rem*100 + val) % 97
		}
	}
	return rem == 1
}

func isUpperAlpha(b byte) bool {
	return b >= 'A' && b <= 'Z'
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}
