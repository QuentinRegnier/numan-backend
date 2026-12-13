package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"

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

// resolveIdentityHMACSecret retourne la clé secrète HMAC-SHA256 dédiée au hashage
// des identités bannies (email, téléphone, appareil, certification).
func resolveIdentityHMACSecret() string {
	if s := strings.TrimSpace(os.Getenv("NUMAN_IDENTITY_HMAC_SECRET")); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("JWT_SECRET")); s != "" {
		return s
	}
	return "numan-dev-identity-hmac-fallback"
}

// HashIdentityHMAC calcule un digest HMAC-SHA256 hexadécimal cloisonné par namespace.
// Retourne une chaîne vide si la valeur canonique est vide.
func HashIdentityHMAC(namespace, canonicalValue string) string {
	val := strings.TrimSpace(canonicalValue)
	if val == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(resolveIdentityHMACSecret()))
	mac.Write([]byte(namespace))
	mac.Write([]byte(":"))
	mac.Write([]byte(val))
	return hex.EncodeToString(mac.Sum(nil))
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
