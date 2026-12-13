package security

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalizeCanonicalEmail(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"lowercase_and_trim", "  Alice@Numan.APP  ", "alice@numan.app"},
		{"strip_plus_alias", "alice+promo2026@numan.app", "alice@numan.app"},
		{"gmail_strip_dots_and_alias", "A.l.i.c.e+spam@Gmail.com", "alice@gmail.com"},
		{"googlemail_canonicalized_to_gmail", "a.b.c+tag@googlemail.com", "abc@gmail.com"},
		{"non_gmail_preserves_dots", "first.last+tag@proton.me", "first.last@proton.me"},
		{"empty_input", "   ", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeCanonicalEmail(tc.in))
		})
	}
}

func TestIsDisposableEmailDomain(t *testing.T) {
	assert.True(t, IsDisposableEmailDomain("test@yopmail.com"))
	assert.True(t, IsDisposableEmailDomain("TEST@YOPMAIL.FR"))
	assert.True(t, IsDisposableEmailDomain("user+1@sub.mailinator.com"))
	assert.True(t, IsDisposableEmailDomain("burner@guerrillamail.com"))
	assert.False(t, IsDisposableEmailDomain("alice@gmail.com"))
	assert.False(t, IsDisposableEmailDomain("alice@numan.app"))
	assert.False(t, IsDisposableEmailDomain("invalid-email"))
}

func TestNormalizePhoneE164(t *testing.T) {
	assert.Equal(t, "+33612345678", NormalizePhoneE164(" +33 6 12-34.56(78) "))
	assert.Equal(t, "+14155552671", NormalizePhoneE164("+14155552671"))
	assert.Equal(t, "", NormalizePhoneE164("   "))
}

func TestHashIdentityHelpers_DeterministicAndEquivalent(t *testing.T) {
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "unit-test-hmac-secret-key")

	// Gmail dot + plus alias must collide to the exact same HMAC digest
	h1 := HashCanonicalEmail("j.o.h.n+ban1@gmail.com")
	h2 := HashCanonicalEmail("JOHN@googlemail.com")
	assert.NotEmpty(t, h1)
	assert.Len(t, h1, 64)
	assert.Equal(t, h1, h2)

	// Phone formatting variations must collide to the exact same HMAC digest
	p1 := HashPhoneE164("+33 6 12 34 56 78")
	p2 := HashPhoneE164("+33612345678")
	assert.NotEmpty(t, p1)
	assert.Equal(t, p1, p2)

	// Namespace isolation: hashing the same raw string under different namespaces must differ
	assert.NotEqual(t, HashIdentityHMAC("email", "same"), HashIdentityHMAC("phone", "same"))
	assert.NotEqual(t, HashDeviceToken("tok-1"), HashIdentityHMAC("email", "tok-1"))

	// Certification hash is case-insensitive and whitespace-trimmed
	c1 := HashCertification("Federation_Francaise", " LIC-999 ")
	c2 := HashCertification("federation_francaise", "lic-999")
	assert.NotEmpty(t, c1)
	assert.Equal(t, c1, c2)

	// Empty inputs return empty string
	assert.Empty(t, HashCanonicalEmail(""))
	assert.Empty(t, HashPhoneE164(""))
	assert.Empty(t, HashDeviceToken("  "))
	assert.Empty(t, HashCertification("", "LIC-1"))
	assert.Empty(t, HashCertification("fed", ""))
}
