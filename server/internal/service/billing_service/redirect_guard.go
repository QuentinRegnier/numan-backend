package billing_service

import (
	"net/url"
	"strings"
	"unicode"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

const maxRedirectURLLength = 2048

// ValidateRedirectURL strictly validates a checkout success/cancel redirect URL against an explicit
// hostname allowlist.
//
// Security invariants enforced:
//   - Non-empty, <= 2048 chars, no leading/trailing whitespace
//   - Zero ASCII control characters (prevents CRLF/tab/null parser differentials)
//   - Zero backslashes `\` (prevents WHATWG vs RFC 3986 authority confusion)
//   - Rejects protocol-relative `//...` and opaque URLs
//   - Strict `https` scheme ONLY (rejects http, javascript, data, file, etc.)
//   - Non-empty ASCII hostname, no userinfo (`@`), no trailing dot, no non-443 explicit port
//   - Exact case-insensitive match against `allowedHosts` (rejects subdomain spoofing and suffix tricks)
func ValidateRedirectURL(rawURL string, allowedHosts []string) error {
	if rawURL == "" || len(rawURL) > maxRedirectURLLength {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL must be non-empty and within length limits.",
			nil,
		)
	}

	// Reject leading/trailing whitespace smuggling.
	if strings.TrimSpace(rawURL) != rawURL {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL must not contain leading or trailing whitespace.",
			nil,
		)
	}

	// Reject any control character or backslash anywhere in the URL.
	for _, r := range rawURL {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return numan_error.NewBadRequest(
				numan_error.CodeBillingInvalidRedirectURL,
				"Redirect URL must not contain control characters.",
				nil,
			)
		}
		if r == '\\' {
			return numan_error.NewBadRequest(
				numan_error.CodeBillingInvalidRedirectURL,
				"Redirect URL must not contain backslashes.",
				nil,
			)
		}
	}

	// Reject protocol-relative bypasses (`//evil.com/...`).
	if strings.HasPrefix(rawURL, "//") {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Protocol-relative redirect URLs are forbidden.",
			nil,
		)
	}

	// Enforce explicit https:// prefix before parsing to prevent opaque/triple-slash tricks (`https:///numan.app`).
	if len(rawURL) < 8 || !strings.EqualFold(rawURL[:8], "https://") {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL must use the https scheme.",
			nil,
		)
	}
	if strings.HasPrefix(rawURL[8:], "/") {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Malformed redirect URL authority.",
			nil,
		)
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Malformed redirect URL.",
			nil,
		)
	}

	if u.Scheme != "https" || u.Opaque != "" {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL must use lowercase https scheme.",
			nil,
		)
	}

	if u.User != nil || strings.Contains(u.Host, "@") {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL must not include userinfo.",
			nil,
		)
	}

	// Double-check the raw authority substring before first '/', '?', or '#' contains no '@'.
	authority := rawURL[8:]
	if idx := strings.IndexAny(authority, "/?#"); idx >= 0 {
		authority = authority[:idx]
	}
	if authority == "" || strings.Contains(authority, "@") {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL authority is invalid.",
			nil,
		)
	}

	if u.Host == "" {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL must specify a host.",
			nil,
		)
	}

	// Disallow non-standard ports (only implicit or explicit :443 allowed).
	if port := u.Port(); port != "" && port != "443" {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL port is not permitted.",
			nil,
		)
	}

	hostname := strings.ToLower(u.Hostname())
	if hostname == "" || strings.HasSuffix(hostname, ".") || strings.HasPrefix(hostname, ".") {
		return numan_error.NewBadRequest(
			numan_error.CodeBillingInvalidRedirectURL,
			"Redirect URL hostname is invalid.",
			nil,
		)
	}

	// Require strict ASCII hostnames to prevent homoglyph/IDN confusion.
	for _, r := range hostname {
		if r > unicode.MaxASCII {
			return numan_error.NewBadRequest(
				numan_error.CodeBillingInvalidRedirectURL,
				"Redirect URL hostname must be ASCII.",
				nil,
			)
		}
	}

	// Exact case-insensitive match against configured allowlist (fail closed when allowlist is empty).
	for _, allowed := range allowedHosts {
		candidate := strings.ToLower(strings.TrimSpace(allowed))
		if candidate != "" && hostname == candidate {
			return nil
		}
	}

	return numan_error.NewBadRequest(
		numan_error.CodeBillingInvalidRedirectURL,
		"Redirect URL host is not in the allowed hosts list.",
		nil,
	)
}
