package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"sync/atomic"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
)

// NormalizeCanonicalEmail délègue à domain.NormalizeCanonicalEmail.
func NormalizeCanonicalEmail(raw string) string {
	return domain.NormalizeCanonicalEmail(raw)
}

// IsDisposableEmailDomain délègue à domain.IsDisposableEmailDomain.
func IsDisposableEmailDomain(rawEmail string) bool {
	return domain.IsDisposableEmailDomain(rawEmail)
}

// NormalizePhoneE164 délègue à domain.NormalizePhoneE164.
func NormalizePhoneE164(raw string) string {
	return domain.NormalizePhoneE164(raw)
}

type cachedIdentityHMACSecret struct {
	raw   string
	bytes []byte
}

var (
	identityHMACSecretCache atomic.Pointer[cachedIdentityHMACSecret]
	fallbackIdentityHMACKey = []byte("numan-dev-identity-hmac-fallback")
)

// resolveIdentityHMACSecretBytes retourne la clé secrète HMAC-SHA256 dédiée au hashage
// des identités bannies (email, téléphone, appareil, certification) sans réallouer []byte à chaque appel.
func resolveIdentityHMACSecretBytes() []byte {
	raw := os.Getenv("NUMAN_IDENTITY_HMAC_SECRET")
	if raw == "" {
		raw = os.Getenv("JWT_SECRET")
	}
	if raw == "" {
		return fallbackIdentityHMACKey
	}
	if cached := identityHMACSecretCache.Load(); cached != nil && cached.raw == raw {
		return cached.bytes
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallbackIdentityHMACKey
	}
	b := []byte(trimmed)
	identityHMACSecretCache.Store(&cachedIdentityHMACSecret{raw: raw, bytes: b})
	return b
}

// HashIdentityHMAC calcule un digest HMAC-SHA256 hexadécimal cloisonné par namespace.
// Retourne une chaîne vide si la valeur canonique est vide.
func HashIdentityHMAC(namespace, canonicalValue string) string {
	val := strings.TrimSpace(canonicalValue)
	if val == "" {
		return ""
	}
	mac := hmac.New(sha256.New, resolveIdentityHMACSecretBytes())

	total := len(namespace) + 1 + len(val)
	var stackInput [256]byte
	var inputBuf []byte
	if total <= len(stackInput) {
		inputBuf = stackInput[:0]
	} else {
		inputBuf = make([]byte, 0, total)
	}
	inputBuf = append(inputBuf, namespace...)
	inputBuf = append(inputBuf, ':')
	inputBuf = append(inputBuf, val...)
	mac.Write(inputBuf)

	var sumBuf [sha256.Size]byte
	sum := mac.Sum(sumBuf[:0])
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], sum)
	return string(hexBuf[:])
}

// HashCanonicalEmail normalise l'email de manière canonique puis calcule son hash HMAC-SHA256.
func HashCanonicalEmail(email string) string {
	canonical := domain.NormalizeCanonicalEmail(email)
	if canonical == "" {
		return ""
	}
	return HashIdentityHMAC("email", canonical)
}

// HashPhoneE164 normalise le numéro E.164 puis calcule son hash HMAC-SHA256.
func HashPhoneE164(phone string) string {
	canonical := domain.NormalizePhoneE164(phone)
	if canonical == "" {
		return ""
	}
	return HashIdentityHMAC("phone", canonical)
}

// HashDeviceToken calcule le hash HMAC-SHA256 d'un identifiant d'appareil (Firebase Installation ID ou hardware ID).
func HashDeviceToken(token string) string {
	clean := strings.TrimSpace(token)
	if clean == "" {
		return ""
	}
	return HashIdentityHMAC("device", clean)
}

// HashCertification calcule le hash HMAC-SHA256 d'une paire (prestataire, certification_id).
func HashCertification(prestataire, certificationID string) string {
	p := strings.ToLower(strings.TrimSpace(prestataire))
	c := strings.ToLower(strings.TrimSpace(certificationID))
	if p == "" || c == "" {
		return ""
	}
	return HashIdentityHMAC("cert", p+"|"+c)
}
