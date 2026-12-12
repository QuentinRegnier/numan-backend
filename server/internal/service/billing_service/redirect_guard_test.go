package billing_service

import (
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/require"
)

func TestValidateRedirectURL_AllowedAndBypassAttempts(t *testing.T) {
	allowed := []string{"numan.app", "www.numan.app"}

	validURLs := []string{
		"https://numan.app/billing/success",
		"https://www.numan.app/billing/cancel?checkout=123",
		"https://NUMAN.APP/billing/success#done",
		"https://numan.app:443/billing/success",
		"https://numan.app",
	}
	for _, u := range validURLs {
		require.NoError(t, ValidateRedirectURL(u, allowed), "expected valid redirect URL: %q", u)
	}

	bypassAttempts := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace_only", "   "},
		{"leading_space", " https://numan.app/ok"},
		{"trailing_space", "https://numan.app/ok "},
		{"http_scheme", "http://numan.app/billing/success"},
		{"javascript_scheme", "javascript:alert(1)"},
		{"data_scheme", "data:text/html,<script>alert(1)</script>"},
		{"file_scheme", "file:///etc/passwd"},
		{"protocol_relative", "//numan.app/billing/success"},
		{"protocol_relative_evil", "//evil.com/billing/success"},
		{"triple_slash", "https:///numan.app/billing/success"},
		{"opaque_https", "https:numan.app/billing/success"},
		{"userinfo_spoof", "https://numan.app@evil.com/billing/success"},
		{"userinfo_with_pass", "https://user:pass@numan.app/billing/success"},
		{"backslash_before_at", `https://numan.app\@evil.com/ok`},
		{"backslash_after_host", `https://evil.com\numan.app/ok`},
		{"backslash_in_path", `https://numan.app/ok\..\evil`},
		{"crlf_injection", "https://numan.app/ok\r\nLocation: https://evil.com"},
		{"tab_injection", "https://numan.app\t@evil.com/ok"},
		{"null_byte", "https://numan.app/ok\x00evil"},
		{"subdomain_spoof_suffix", "https://numan.app.evil.com/billing/success"},
		{"prefix_suffix_trick", "https://evilnuman.app/billing/success"},
		{"unlisted_subdomain", "https://admin.numan.app/billing/success"},
		{"trailing_dot_fqdn", "https://numan.app./billing/success"},
		{"non_standard_port", "https://numan.app:8443/billing/success"},
		{"http_port_on_https", "https://numan.app:80/billing/success"},
		{"ip_literal", "https://127.0.0.1/billing/success"},
		{"unicode_homoglyph", "https://num\u0430n.app/billing/success"},
		{"too_long", "https://numan.app/" + strings.Repeat("a", 2050)},
	}

	for _, tc := range bypassAttempts {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRedirectURL(tc.raw, allowed)
			require.Error(t, err, "bypass attempt MUST be rejected: %q", tc.raw)
			appErr, ok := numan_error.AsAppError(err)
			require.True(t, ok)
			require.Equal(t, numan_error.CodeBillingInvalidRedirectURL, appErr.Code)
		})
	}

	// Empty allowlist must fail closed.
	err := ValidateRedirectURL("https://numan.app/billing/success", nil)
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	require.Equal(t, numan_error.CodeBillingInvalidRedirectURL, appErr.Code)
}
