package security

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
)

const (
	totpPeriod = 30
	totpSkew   = 1 // Tolérance ±1 pas de 30s contre la dérive d'horloge NTP
)

// GenerateTOTPSecret génère une clé secrète de 160 bits (20 octets) encodée en Base32 sans padding.
func GenerateTOTPSecret() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b), nil
}

// BuildTOTPURI construit l'URI otpauth:// conforme pour l'affichage du QR Code côté client.
func BuildTOTPURI(issuer, username, base32Secret string) string {
	v := url.Values{}
	v.Set("secret", base32Secret)
	v.Set("issuer", issuer)
	v.Set("algorithm", "SHA1")
	v.Set("digits", "6")
	v.Set("period", "30")
	return fmt.Sprintf("otpauth://totp/%s:%s?%s", url.PathEscape(issuer), url.PathEscape(username), v.Encode())
}

var totpSkewOrder = [3]int{0, -totpSkew, totpSkew}

// VerifyTOTP valide un code à 6 chiffres en temps constant selon la RFC 6238.
func VerifyTOTP(base32Secret, userCode string, now time.Time) bool {
	trimmedCode := strings.TrimSpace(userCode)
	if len(trimmedCode) != 6 {
		return false
	}

	cleanSecret := strings.TrimSpace(base32Secret)
	if len(cleanSecret) == 0 {
		return false
	}

	var secretStack [64]byte
	var secretSrc []byte
	if len(cleanSecret) <= len(secretStack) {
		secretSrc = secretStack[:len(cleanSecret)]
	} else {
		secretSrc = make([]byte, len(cleanSecret))
	}
	for i := 0; i < len(cleanSecret); i++ {
		c := cleanSecret[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		secretSrc[i] = c
	}

	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	decLen := enc.DecodedLen(len(secretSrc))
	var keyStack [64]byte
	var keyBuf []byte
	if decLen <= len(keyStack) {
		keyBuf = keyStack[:decLen]
	} else {
		keyBuf = make([]byte, decLen)
	}
	n, err := enc.Decode(keyBuf, secretSrc)
	if err != nil || n == 0 {
		return false
	}
	key := keyBuf[:n]

	var codeBuf [6]byte
	copy(codeBuf[:], trimmedCode)

	mac := hmac.New(sha1.New, key)
	var counterBuf [8]byte
	var sumBuf [sha1.Size]byte
	var expectedBuf [6]byte

	baseCounter := uint64(domain.TimeToSeconds(now.UTC()) / totpPeriod)
	for _, offset := range totpSkewOrder {
		counter := uint64(int64(baseCounter) + int64(offset))
		binary.BigEndian.PutUint64(counterBuf[:], counter)
		mac.Reset()
		mac.Write(counterBuf[:])
		sum := mac.Sum(sumBuf[:0])

		off := sum[len(sum)-1] & 0x0f
		binCode := (int(sum[off])&0x7f)<<24 |
			(int(sum[off+1])&0xff)<<16 |
			(int(sum[off+2])&0xff)<<8 |
			(int(sum[off+3]) & 0xff)
		v := binCode % 1000000
		for i := 5; i >= 0; i-- {
			expectedBuf[i] = byte('0' + v%10)
			v /= 10
		}
		if hmac.Equal(expectedBuf[:], codeBuf[:]) {
			return true
		}
	}
	return false
}

func computeHOTP(key []byte, counter uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)

	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	var sumBuf [sha1.Size]byte
	sum := mac.Sum(sumBuf[:0])

	off := sum[len(sum)-1] & 0x0f
	binCode := (int(sum[off])&0x7f)<<24 |
		(int(sum[off+1])&0xff)<<16 |
		(int(sum[off+2])&0xff)<<8 |
		(int(sum[off+3]) & 0xff)

	var out [6]byte
	v := binCode % 1000000
	for i := 5; i >= 0; i-- {
		out[i] = byte('0' + v%10)
		v /= 10
	}
	return string(out[:])
}

// GenerateEmailOTP génère un code aléatoire à 6 chiffres et son empreinte HMAC-SHA256.
func GenerateEmailOTP() (rawCode string, codeHash string, err error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", "", err
	}
	rawCode = fmt.Sprintf("%06d", n.Int64())
	return rawCode, HashEmailOTP(rawCode), nil
}

const emailOTPPrefix = "NUMAN_2FA_OTP:"

// HashEmailOTP hache le code OTP avec le secret serveur pour ne jamais le stocker en clair en RAM.
func HashEmailOTP(rawCode string) string {
	secret := os.Getenv("JWT_SECRET")
	trimmed := strings.TrimSpace(rawCode)
	var stack [64]byte
	var msg []byte
	if len(emailOTPPrefix)+len(trimmed) <= len(stack) {
		msg = stack[:len(emailOTPPrefix)+len(trimmed)]
	} else {
		msg = make([]byte, len(emailOTPPrefix)+len(trimmed))
	}
	copy(msg, emailOTPPrefix)
	copy(msg[len(emailOTPPrefix):], trimmed)

	h := hmac.New(sha256.New, []byte(secret))
	h.Write(msg)
	var sumBuf [sha256.Size]byte
	return hex.EncodeToString(h.Sum(sumBuf[:0]))
}
