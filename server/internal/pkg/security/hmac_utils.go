package security

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
)

// writeStringToSign écrit Method|Path|Ts|Body directement dans w sans passer par io.WriteString
// (évite les conversions string -> []byte sur le heap quand w n'implémente pas io.StringWriter).
func writeStringToSign(w io.Writer, method, path, timestamp string, body []byte) {
	prefixLen := len(method) + len(path) + len(timestamp) + 3
	var stackBuf [256]byte
	if prefixLen <= len(stackBuf) {
		n := copy(stackBuf[:], method)
		stackBuf[n] = '|'
		n++
		n += copy(stackBuf[n:], path)
		stackBuf[n] = '|'
		n++
		n += copy(stackBuf[n:], timestamp)
		stackBuf[n] = '|'
		n++
		_, _ = w.Write(stackBuf[:n])
	} else {
		buf := make([]byte, prefixLen)
		n := copy(buf, method)
		buf[n] = '|'
		n++
		n += copy(buf[n:], path)
		buf[n] = '|'
		n++
		n += copy(buf[n:], timestamp)
		buf[n] = '|'
		n++
		_, _ = w.Write(buf[:n])
	}
	if len(body) > 0 {
		_, _ = w.Write(body)
	}
}

func writeStringNoAlloc(w io.Writer, s string) {
	var stackBuf [256]byte
	if len(s) <= len(stackBuf) {
		n := copy(stackBuf[:], s)
		_, _ = w.Write(stackBuf[:n])
		return
	}
	_, _ = w.Write([]byte(s))
}

// CheckHMAC vérifie la signature (utilisable par Middleware et Handler)
func CheckHMAC(stringToSign string, secret string, signatureToCheck string) bool {
	matched := false
	if len(signatureToCheck) == sha256.Size*2 {
		h := hmac.New(sha256.New, []byte(secret))
		writeStringNoAlloc(h, stringToSign)

		var sumBuf [sha256.Size]byte
		var computedHex [sha256.Size * 2]byte
		var providedHex [sha256.Size * 2]byte
		hex.Encode(computedHex[:], h.Sum(sumBuf[:0]))
		copy(providedHex[:], signatureToCheck)
		matched = hmac.Equal(computedHex[:], providedHex[:])
	}
	numan_log.Debug(context.Background()).
		Bool("matched", matched).
		Msg("hmac_signature_checked")

	return matched
}

// CheckHMACParts vérifie la signature HMAC-SHA256 sur Method|Path|Ts|Body sans allouer la chaîne concaténée.
func CheckHMACParts(method, path, timestamp string, body []byte, secret, signatureToCheck string) bool {
	matched := false
	if len(signatureToCheck) == sha256.Size*2 {
		h := hmac.New(sha256.New, []byte(secret))
		writeStringToSign(h, method, path, timestamp, body)

		var sumBuf [sha256.Size]byte
		var computedHex [sha256.Size * 2]byte
		var providedHex [sha256.Size * 2]byte
		hex.Encode(computedHex[:], h.Sum(sumBuf[:0]))
		copy(providedHex[:], signatureToCheck)
		matched = hmac.Equal(computedHex[:], providedHex[:])
	}
	numan_log.Debug(context.Background()).
		Bool("matched", matched).
		Msg("hmac_signature_checked")

	return matched
}

// SignPartsHex calcule la signature HMAC-SHA256 hexadécimale en minuscules sur Method|Path|Ts|Body
// sans allocation de la chaîne concaténée.
func SignPartsHex(method, path, timestamp string, body []byte, secret string) string {
	h := hmac.New(sha256.New, []byte(secret))
	writeStringToSign(h, method, path, timestamp, body)

	var sumBuf [sha256.Size]byte
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], h.Sum(sumBuf[:0]))
	return string(hexBuf[:])
}

// BuildStringToSign standardise la création de la chaîne (Method|Path|Ts|Body)
func BuildStringToSign(method, path, timestamp, body string) string {
	var b strings.Builder
	b.Grow(len(method) + len(path) + len(timestamp) + len(body) + 3)
	b.WriteString(method)
	b.WriteByte('|')
	b.WriteString(path)
	b.WriteByte('|')
	b.WriteString(timestamp)
	b.WriteByte('|')
	b.WriteString(body)
	return b.String()
}

// GetBodyToSign extrait le contenu "utile" à signer selon le Content-Type
func GetBodyToSign(req *http.Request, bodyBytes []byte) string {
	contentType := req.Header.Get("Content-Type")

	// Si c'est du Multipart, on extrait le champ "data"
	if strings.HasPrefix(contentType, "multipart/form-data") {
		// 1. Récupérer le "boundary" depuis le header
		_, params, err := mime.ParseMediaType(contentType)
		if err != nil || params["boundary"] == "" {
			return string(bodyBytes) // Fallback si malformé
		}

		// 2. Créer un lecteur multipart sur les bytes (pour ne pas consommer le vrai body)
		reader := multipart.NewReader(bytes.NewReader(bodyBytes), params["boundary"])

		// 3. Parcourir les parts pour trouver "data"
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				break
			}

			// Si on trouve le champ "data", on lit son contenu et on le retourne
			if part.FormName() == "data" {
				buf := new(bytes.Buffer)
				if _, err := buf.ReadFrom(part); err != nil {
					return ""
				}
				return buf.String()
			}
		}
		// Si pas de champ data trouvé, on retourne vide (ou tout le body selon ta politique)
		return ""
	}

	// Sinon (JSON raw), on retourne tout le body
	return string(bodyBytes)
}

// =========================================================================
// ⚠️ ATTENTION : FONCTION DE SIGNATURE INTERNE (MICRO-SERVICES / URLS)
// =========================================================================
// Cette fonction sert EXCLUSIVEMENT à générer des signatures statiques
// pour des communications internes (ex: URL signée S3 vers le micro-service
// de tatouage/Watermark).
//
// Elle NE DOIT PAS être confondue ou utilisée avec la logique de sécurité
// dynamique (Ratchet / Sessions / WebSockets) de l'API publique qui est
// gérée spécifiquement dans "api/middleware/hmac.go".
// =========================================================================

// GetBodyToSignBytes extrait le contenu "utile" à signer selon le Content-Type sans copier JSON en string.
func GetBodyToSignBytes(req *http.Request, bodyBytes []byte) []byte {
	contentType := req.Header.Get("Content-Type")

	if strings.HasPrefix(contentType, "multipart/form-data") {
		_, params, err := mime.ParseMediaType(contentType)
		if err != nil || params["boundary"] == "" {
			return bodyBytes
		}

		reader := multipart.NewReader(bytes.NewReader(bodyBytes), params["boundary"])
		for {
			part, err := reader.NextPart()
			if err == io.EOF || err != nil {
				break
			}
			if part.FormName() == "data" {
				buf := new(bytes.Buffer)
				if _, err := buf.ReadFrom(part); err != nil {
					return nil
				}
				return buf.Bytes()
			}
		}
		return nil
	}

	return bodyBytes
}

// GenerateHMAC crée une signature SHA256 standardisée pour un payload donné.
func GenerateHMAC(payload string, secret string) string {
	h := hmac.New(sha256.New, []byte(secret))
	writeStringNoAlloc(h, payload)
	var sumBuf [sha256.Size]byte
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], h.Sum(sumBuf[:0]))
	return string(hexBuf[:])
}
