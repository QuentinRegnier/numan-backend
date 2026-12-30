package pkg

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"html"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-playground/validator/v10"
	"go.mongodb.org/mongo-driver/bson"
)

// Ce fichier contient les fonctions utilitaires pures (sans état, helpers)

// ValidateStruct permet de valider manuellement une structure
// en utilisant le moteur de Gin (et les tags `binding`).
func ValidateStruct(obj any) error {
	if v, ok := binding.Validator.Engine().(*validator.Validate); ok {
		return v.Struct(obj)
	}

	// On encapsule la véritable erreur système sans la faire fuiter côté client.
	return numan_error.NewAppError(
		http.StatusInternalServerError,
		numan_error.CodeInternalError,
		"Le moteur de validation est momentanément indisponible.",
		numan_error.New("binding.Validator.Engine is not a *validator.Validate"),
	)
}

// CleanStr : Nettoyage anti-XSS et suppression des espaces superflus.
// NOTE : La protection contre les injections SQL est déléguée aux requêtes préparées (Postgres/database/sql).
func CleanStr(input string) string {
	cleaned := strings.TrimSpace(input)
	return html.EscapeString(cleaned)
}

type cachedJWTSecret struct {
	raw   string
	bytes []byte
}

var jwtSecretCache atomic.Pointer[cachedJWTSecret]

func getJWTSecretBytes() []byte {
	raw := os.Getenv("JWT_SECRET")
	if raw == "" {
		return nil
	}
	if cached := jwtSecretCache.Load(); cached != nil && cached.raw == raw {
		return cached.bytes
	}
	b := []byte(raw)
	jwtSecretCache.Store(&cachedJWTSecret{raw: raw, bytes: b})
	return b
}

// hs256JWTHeaderB64 est l'encodage Base64URL RFC 7519 constant de {"alg":"HS256","typ":"JWT"}.
const hs256JWTHeaderB64 = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"

func appendJSONString(dst []byte, s string) []byte {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		dst = append(dst, '"')
		dst = append(dst, s...)
		dst = append(dst, '"')
		return dst
	}
	if encoded, err := json.Marshal(s); err == nil {
		return append(dst, encoded...)
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	dst = append(dst, '"')
	return dst
}

// GenerateToken : Création JWT HS256 conforme RFC 7519 (strictement identique à golang-jwt/jwt/v5)
// sans réflexion ni allocation de map.
func GenerateToken(userID int64, firebaseInstallationID string, expirationSeconds int) (string, error) {
	secretBytes := getJWTSecretBytes()
	if len(secretBytes) == 0 {
		return "", numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeInternalError,
			"Impossible de générer le jeton de sécurité.",
			numan_error.New("variable d'environnement JWT_SECRET manquante lors de la génération"),
		)
	}

	iat := domain.TimeToSeconds(domain.NowTime())
	exp := iat + int64(expirationSeconds)

	// Construction du payload JSON : {"sub":"<userID>","dev":"<firebaseID>","exp":<exp>,"iat":<iat>}
	var payloadStack [256]byte
	payload := payloadStack[:0]
	payload = append(payload, `{"sub":"`...)
	payload = strconv.AppendInt(payload, userID, 10)
	payload = append(payload, `","dev":`...)
	payload = appendJSONString(payload, firebaseInstallationID)
	payload = append(payload, `,"exp":`...)
	payload = strconv.AppendInt(payload, exp, 10)
	payload = append(payload, `,"iat":`...)
	payload = strconv.AppendInt(payload, iat, 10)
	payload = append(payload, '}')

	payloadB64Len := base64.RawURLEncoding.EncodedLen(len(payload))
	sigB64Len := base64.RawURLEncoding.EncodedLen(sha256.Size) // 43
	signingLen := len(hs256JWTHeaderB64) + 1 + payloadB64Len
	totalLen := signingLen + 1 + sigB64Len

	var tokenStack [512]byte
	var tokenBuf []byte
	if totalLen <= len(tokenStack) {
		tokenBuf = tokenStack[:totalLen]
	} else {
		tokenBuf = make([]byte, totalLen)
	}

	copy(tokenBuf, hs256JWTHeaderB64)
	tokenBuf[len(hs256JWTHeaderB64)] = '.'
	base64.RawURLEncoding.Encode(tokenBuf[len(hs256JWTHeaderB64)+1:signingLen], payload)

	mac := hmac.New(sha256.New, secretBytes)
	mac.Write(tokenBuf[:signingLen])
	var sig [sha256.Size]byte
	mac.Sum(sig[:0])

	tokenBuf[signingLen] = '.'
	base64.RawURLEncoding.Encode(tokenBuf[signingLen+1:], sig[:])

	return string(tokenBuf), nil
}

// ToMap convertit une structure en map[string]any en préservant les types Go exacts (int, time.Time, etc.)
// Cela corrige les erreurs de validation "attendu struct, reçu int64".
func ToMap(in any) (map[string]any, error) {
	out := make(map[string]any)
	v := reflect.ValueOf(in)

	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeInternalError,
			"Erreur de traitement des données internes.",
			numan_error.Errorf("ToMap attend une struct en paramètre, type reçu : %s", v.Kind().String()),
		)
	}

	t := v.Type()
	for i := 0; i < v.NumField(); i++ {
		field := t.Field(i)

		// Récupération de la clé via le tag bson ou json
		tag := field.Tag.Get("bson")
		if tag == "" {
			tag = field.Tag.Get("json")
		}

		// Nettoyage des options comme "name,omitempty"
		key := strings.Split(tag, ",")[0]

		// On ignore les champs sans tag ou ignorés
		if key == "" || key == "-" {
			continue
		}

		out[key] = v.Field(i).Interface()
	}
	return out, nil
}

// ToStruct convertit une map[string]any en structure (comme User)
// en respectant les tags `bson:"..."` pour que la validation du schéma fonctionne.
func ToStruct(m map[string]any, out any) error {
	// 1. On convertit la map en bytes BSON
	data, err := bson.Marshal(m)
	if err != nil {
		return err // L'erreur standard sera interceptée et wrappée plus haut si nécessaire
	}

	// 2. On reconvertit les bytes en struct cible
	err = bson.Unmarshal(data, out)
	if err != nil {
		return err
	}

	return nil
}

// Exists vérifie si une valeur existe dans une slice
func Exists[T comparable](slice []T, value T) bool {
	return slices.Contains(slice, value)
}

func SliceUniqueInt64(slice []int64) []int64 {
	n := len(slice)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return []int64{slice[0]}
	}
	if n <= 8 {
		list := make([]int64, 0, n)
		for _, entry := range slice {
			if !slices.Contains(list, entry) {
				list = append(list, entry)
			}
		}
		return list
	}
	keys := make(map[int64]struct{}, n)
	list := make([]int64, 0, n)
	for _, entry := range slice {
		if _, exists := keys[entry]; !exists {
			keys[entry] = struct{}{}
			list = append(list, entry)
		}
	}
	return list
}

func SliceUniqueStr(slice []string) []string {
	n := len(slice)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return []string{slice[0]}
	}
	if n <= 8 {
		list := make([]string, 0, n)
		for _, entry := range slice {
			if !slices.Contains(list, entry) {
				list = append(list, entry)
			}
		}
		return list
	}
	keys := make(map[string]struct{}, n)
	list := make([]string, 0, n)
	for _, entry := range slice {
		if _, exists := keys[entry]; !exists {
			keys[entry] = struct{}{}
			list = append(list, entry)
		}
	}
	return list
}

// GetUserIDFromContext extrait de manière sécurisée l'ID utilisateur du contexte Gin.
// Elle gère les conversions de types string (JWT sub), float64 (JSON) et int64.
func GetUserIDFromContext(c *gin.Context) (int64, error) {
	val, exists := c.Get("userID")
	if !exists {
		// Remplacement d'une erreur 403 mal castée par une vraie erreur 401 logique
		return 0, numan_error.NewUnauthorized(
			numan_error.CodeUserIsNotIdentified,
			"Utilisateur non identifié dans le contexte.",
			numan_error.New("clé 'userID' introuvable dans le contexte Gin"),
		)
	}

	switch v := val.(type) {
	case int64:
		return v, nil
	case string:
		id, err := ParseInt64Strict(v)
		if err != nil {
			return 0, numan_error.NewBadRequest(
				numan_error.CodeInvalidPayload,
				"Le format de l'ID utilisateur est invalide.",
				err,
			)
		}
		return id, nil
	case float64:
		return int64(v), nil
	case int:
		return int64(v), nil
	default:
		return 0, numan_error.NewUnauthorized(
			numan_error.CodeUnauthorized,
			"Session invalide ou corrompue.",
			numan_error.Errorf("type inattendu pour le userID extrait du contexte : %T", val),
		)
	}
}

// =========================================================================
// UTILITAIRES DE TEXTE ET MENTIONS
// =========================================================================

// Compilation globale de la regex pour des performances optimales (O(N) sans recompilation).
// On cherche le motif @{id}, ex: @{123456}
var mentionRegex = regexp.MustCompile(`@{([0-9]+)}`)

// ExtractMentions parse une chaîne de caractères et retourne une liste
// dédupliquée des IDs d'utilisateurs mentionnés.
func ExtractMentions(content string) []int64 {
	if !strings.Contains(content, "@{") {
		return nil
	}
	matches := mentionRegex.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return nil
	}

	var ids []int64
	for _, match := range matches {
		if len(match) == 2 {
			if id, err := ParseInt64Strict(match[1]); err == nil {
				ids = append(ids, id)
			}
		}
	}

	// Déduplication via l'utilitaire existant dans ce même package
	return SliceUniqueInt64(ids)
}

// ParseInt64List silently converts a slice of strings to a slice of int64.
// Malformed values are ignored. Ideal for parsing Redis ZSET/SET returns.
func ParseInt64List(stringList []string) []int64 {
	if len(stringList) == 0 {
		return nil
	}

	intList := make([]int64, 0, len(stringList))

	for _, str := range stringList {
		if parsed, err := strconv.ParseInt(str, 10, 64); err == nil {
			intList = append(intList, parsed)
		}
	}

	return intList
}

// ParseInt64 is a shortcut to parse a single string to int64, defaulting to 0 on error.
func ParseInt64(str string) int64 {
	parsed, err := strconv.ParseInt(str, 10, 64)
	if err != nil {
		// Log interne supprimé pour respecter la pureté de la fonction utilitaire
		return 0
	}
	return parsed
}

const maxPooledJSONBufCap = 64 * 1024

var jsonReadBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

// BindJSONPooled lit le corps JSON de la requête dans un buffer poolé et le désérialise dans dest
// sans allouer un json.Decoder ni déclencher la validation par réflexion validator/v10
// (la validation métier est assurée par input.Validate()).
func BindJSONPooled(c *gin.Context, dest any) error {
	if c == nil || c.Request == nil || c.Request.Body == nil {
		return numan_error.New("request body is nil")
	}
	buf := jsonReadBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	if cl := c.Request.ContentLength; cl > 0 && cl <= maxPooledJSONBufCap {
		buf.Grow(int(cl))
	}
	_, err := buf.ReadFrom(c.Request.Body)
	if err == nil {
		err = json.Unmarshal(buf.Bytes(), dest)
	}
	if buf.Cap() <= maxPooledJSONBufCap {
		jsonReadBufPool.Put(buf)
	}
	return err
}

// ParseInt64Strict converts a string to int64 and returns the error for strict validation.
// It acts as a unified wrapper for strconv.ParseInt(str, 10, 64).
func ParseInt64Strict(str string) (int64, error) {
	return strconv.ParseInt(str, 10, 64)
}
