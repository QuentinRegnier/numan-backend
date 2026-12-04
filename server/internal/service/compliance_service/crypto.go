package compliance_service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
)

const (
	// DefaultVaultKeyVersion is the initial AES-256-GCM key version stored alongside ciphertext.
	DefaultVaultKeyVersion int16 = 1

	devFallbackVaultKeyHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	devFallbackHashPepper  = "numan-dev-only-compliance-hash-pepper"
)

// VaultCrypto performs authenticated AES-256-GCM encryption/decryption for CNIL intermediate
// archiving (`compliance.lcen_identity_vault`) and deterministic HMAC-SHA256 email/identifier hashing.
//
// SECURITY INVARIANT: VaultCrypto MUST NEVER log keys, peppers, or decrypted payloads.
type VaultCrypto struct {
	key        []byte
	pepper     []byte
	keyVersion int16
}

// NewVaultCrypto constructs a VaultCrypto from a raw 32-byte key (64-char hex or base64) and HMAC pepper.
func NewVaultCrypto(rawKey, pepper string, keyVersion int16) (*VaultCrypto, error) {
	key, err := decodeAES256Key(rawKey)
	if err != nil {
		return nil, numan_error.NewInternal(err)
	}
	trimmedPepper := strings.TrimSpace(pepper)
	if trimmedPepper == "" {
		return nil, numan_error.NewInternal(numan_error.New("COMPLIANCE_HASH_PEPPER est manquant"))
	}
	if keyVersion <= 0 {
		keyVersion = DefaultVaultKeyVersion
	}
	return &VaultCrypto{
		key:        key,
		pepper:     []byte(trimmedPepper),
		keyVersion: keyVersion,
	}, nil
}

// LoadVaultCryptoFromEnv initializes VaultCrypto from COMPLIANCE_VAULT_ENCRYPTION_KEY and COMPLIANCE_HASH_PEPPER.
// In production (`GIN_MODE=release`), missing keys fail closed with an error.
// In non-release environments, a deterministic dev fallback is used with a warning log (never logging key material).
func LoadVaultCryptoFromEnv(ctx context.Context) (*VaultCrypto, error) {
	rawKey := strings.TrimSpace(os.Getenv("COMPLIANCE_VAULT_ENCRYPTION_KEY"))
	pepper := strings.TrimSpace(os.Getenv("COMPLIANCE_HASH_PEPPER"))
	isRelease := strings.EqualFold(strings.TrimSpace(os.Getenv("GIN_MODE")), "release")

	if rawKey == "" || pepper == "" {
		if isRelease {
			return nil, numan_error.NewAppError(
				500,
				numan_error.CodeVaultCryptoError,
				"Configuration cryptographique du coffre de conformité indisponible",
				numan_error.New("COMPLIANCE_VAULT_ENCRYPTION_KEY et COMPLIANCE_HASH_PEPPER obligatoires en mode release"),
			)
		}
		numan_log.Warn(ctx).Msg("Compliance VaultCrypto: clés d'environnement absentes hors-production, utilisation du fallback dev uniquement")
		if rawKey == "" {
			rawKey = devFallbackVaultKeyHex
		}
		if pepper == "" {
			pepper = devFallbackHashPepper
		}
	}

	return NewVaultCrypto(rawKey, pepper, DefaultVaultKeyVersion)
}

func decodeAES256Key(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, numan_error.New("COMPLIANCE_VAULT_ENCRYPTION_KEY est vide")
	}
	if len(trimmed) == 64 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) == 32 {
			return decoded, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if decoded, err := enc.DecodeString(trimmed); err == nil && len(decoded) == 32 {
			return decoded, nil
		}
	}
	return nil, numan_error.New("COMPLIANCE_VAULT_ENCRYPTION_KEY doit être une clé AES-256 de 32 octets (hex ou base64)")
}

// KeyVersion returns the active key version tag persisted alongside encrypted records.
func (v *VaultCrypto) KeyVersion() int16 {
	if v == nil {
		return 0
	}
	return v.keyVersion
}

// EncryptBytes encrypts plaintext using AES-256-GCM with a cryptographically random 12-byte nonce.
// Output layout: nonce (12 bytes) || ciphertext+tag.
func (v *VaultCrypto) EncryptBytes(plaintext []byte) ([]byte, int16, error) {
	if v == nil || len(v.key) != 32 {
		return nil, 0, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Chiffrement coffre indisponible", nil)
	}
	block, err := aes.NewCipher(v.key)
	if err != nil {
		return nil, 0, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec initialisation AES-256", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, 0, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec initialisation GCM", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, 0, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec génération nonce AES-GCM", err)
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, nil)
	return sealed, v.keyVersion, nil
}

// DecryptBytes authenticates and decrypts an AES-256-GCM payload produced by EncryptBytes.
func (v *VaultCrypto) DecryptBytes(sealed []byte) ([]byte, error) {
	if v == nil || len(v.key) != 32 {
		return nil, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Déchiffrement coffre indisponible", nil)
	}
	block, err := aes.NewCipher(v.key)
	if err != nil {
		return nil, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec initialisation AES-256", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec initialisation GCM", err)
	}
	nonceSize := gcm.NonceSize()
	if len(sealed) < nonceSize {
		return nil, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Charge chiffrée invalide ou tronquée", nil)
	}
	nonce, ciphertext := sealed[:nonceSize], sealed[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec d'authentification/déchiffrement AES-256-GCM", err)
	}
	return plaintext, nil
}

// EncryptJSON marshals payload to JSON and encrypts it with AES-256-GCM.
func (v *VaultCrypto) EncryptJSON(payload any) ([]byte, int16, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec sérialisation JSON pour coffre", err)
	}
	return v.EncryptBytes(raw)
}

// DecryptJSON decrypts an AES-256-GCM payload and unmarshals it into out.
func (v *VaultCrypto) DecryptJSON(sealed []byte, out any) error {
	raw, err := v.DecryptBytes(sealed)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return numan_error.NewAppError(500, numan_error.CodeVaultCryptoError, "Échec désérialisation JSON déchiffré", err)
	}
	return nil
}

// HashEmailDeterministic returns a deterministic HMAC-SHA256 hex digest of the normalized email address
// using COMPLIANCE_HASH_PEPPER, allowing lookup in compliance tables without storing plaintext PII.
func (v *VaultCrypto) HashEmailDeterministic(email string) string {
	normalized := strings.ToLower(strings.TrimSpace(email))
	if normalized == "" || v == nil {
		return ""
	}
	mac := hmac.New(sha256.New, v.pepper)
	_, _ = mac.Write([]byte("email:"))
	_, _ = mac.Write([]byte(normalized))
	return hex.EncodeToString(mac.Sum(nil))
}

// HashPhoneDeterministic returns a deterministic HMAC-SHA256 hex digest of a normalized phone number.
func (v *VaultCrypto) HashPhoneDeterministic(phone string) string {
	normalized := strings.TrimSpace(phone)
	if normalized == "" || v == nil {
		return ""
	}
	mac := hmac.New(sha256.New, v.pepper)
	_, _ = mac.Write([]byte("phone:"))
	_, _ = mac.Write([]byte(normalized))
	return hex.EncodeToString(mac.Sum(nil))
}
