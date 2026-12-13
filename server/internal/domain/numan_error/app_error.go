package numan_error

import (
	"errors"
	"fmt"
	"net/http"
)

// AppError est notre erreur structurée de niveau GAFAM.
type AppError struct {
	HTTPStatus int    // Le code HTTP à renvoyer (ex: 404, 500)
	Code       string // Le code métier interne standardisé (ex: "USER_BANNED")
	Message    string // Le message public, "safe" pour l'utilisateur
	Err        error  // L'erreur originelle (interne) pour la stack trace et les logs
}

type Error *AppError

// Error implémente l'interface native 'error' de Go.
func (e *AppError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s -> %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

// Unwrap permet au moteur Go (Is/As/Unwrap) et à numan_log de remonter la chaîne d'erreurs.
func (e *AppError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// GetCode retourne le code métier standardisé de l'erreur (utilisé par numan_log.LogBuilder.Err).
func (e *AppError) GetCode() string {
	if e == nil {
		return ""
	}
	return e.Code
}

// GetHTTPStatus retourne le statut HTTP associé à l'erreur (utilisé par numan_log.LogBuilder.Err).
func (e *AppError) GetHTTPStatus() int {
	if e == nil {
		return 0
	}
	return e.HTTPStatus
}

// ############################################################################
// # PRIMITIVES D'ERREURS NUMAN (ENCAPSULATION EXCLUSIVE DE STDLIB errors/fmt)
// # Aucun autre package de internal/ ou cmd/ ne doit importer "errors" ou appeler fmt.Errorf.
// ############################################################################

// New crée une erreur technique/sentinelle bas niveau encapsulant errors.New.
func New(text string) error {
	return errors.New(text)
}

// Errorf formate et/ou encapsule (%w) une erreur bas niveau via fmt.Errorf.
// Ne doit jamais être utilisé pour re-wrapper un *AppError déjà construit.
func Errorf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

// Is rapporte si une erreur de la chaîne correspond à target (encapsule errors.Is).
func Is(err, target error) bool {
	return errors.Is(err, target)
}

// As recherche la première erreur de la chaîne assignable à target (encapsule errors.As).
func As(err error, target any) bool {
	return errors.As(err, target)
}

// Join combine plusieurs erreurs non-nil en une seule chaîne (encapsule errors.Join).
func Join(errs ...error) error {
	return errors.Join(errs...)
}

// Unwrap retourne le résultat de l'appel à la méthode Unwrap d'une erreur si présente (encapsule errors.Unwrap).
func Unwrap(err error) error {
	return errors.Unwrap(err)
}

// AsAppError vérifie si err (ou une erreur de sa chaîne) est déjà un *AppError et le retourne.
func AsAppError(err error) (*AppError, bool) {
	if err == nil {
		return nil, false
	}
	var appErr *AppError
	if errors.As(err, &appErr) && appErr != nil {
		return appErr, true
	}
	return nil, false
}

// ############################################################################
// # DICTIONNAIRE UNIQUE DES CODES MÉTIERS (STRICTEMENT RÉSERVÉ)
// # Tout nouveau code doit être ajouté ici. Interdiction de "hardcoder" un string.
// ############################################################################
const (
	CodeInternalError           = "INTERNAL_SERVER_ERROR"
	CodeDatabaseError           = "DATABASE_ERROR"
	CodeCacheError              = "CACHE_ERROR"
	CodeNotFound                = "RESOURCE_NOT_FOUND"
	CodeForbidden               = "FORBIDDEN_ACCESS"
	CodeUnauthorized            = "UNAUTHORIZED"
	CodeInvalidPayload          = "INVALID_PAYLOAD"
	CodeConflict                = "RESOURCE_CONFLICT"
	CodeAlreadyReposted         = "ALREADY_REPOSTED"
	CodeTooManyRequests         = "TOO_MANY_REQUESTS"
	CodePayloadTooLarge         = "PAYLOAD_TOO_LARGE"
	CodeServiceUnavailable      = "SERVICE_UNAVAILABLE"
	CodeTelemetrySyncRequired   = "TELEMETRY_SYNC_REQUIRED"
	CodeMissingFile             = "MISSING_FILE"
	CodeFileReadError           = "FILE_READ_ERROR"
	CodeUserIsNotIdentified     = "USER_NOT_IDENTIFIED"
	CodeTwoFactorInvalid        = "TWO_FACTOR_INVALID_PROOF"
	CodeTwoFactorExpired        = "TWO_FACTOR_SESSION_EXPIRED"
	CodePasskeyCloneAlert       = "PASSKEY_CLONE_DETECTED"
	CodeUserBanned              = "USER_BANNED"
	CodeMediaUnderReview        = "MEDIA_UNDER_REVIEW"
	CodeMediaRejected           = "MEDIA_REJECTED"
	CodeSteganoBanned           = "STEGANO_IDENTITY_BANNED"
	CodeDisposableEmailBlocked  = "DISPOSABLE_EMAIL_BLOCKED"
	CodeDeviceAttestationFailed = "DEVICE_ATTESTATION_FAILED"

	// Codes publics contractuels (Auth JWT, Ratchet HMAC, WebSocket, Media Signing — documentés dans Swagger)
	CodeMissingToken            = "MISSING_TOKEN"
	CodeInvalidSigningAlgorithm = "INVALID_SIGNING_ALGORITHM"
	CodeInvalidToken            = "INVALID_TOKEN"
	CodeInvalidClaims           = "INVALID_CLAIMS"
	CodeExpiredToken            = "EXPIRED_TOKEN"
	CodeObsoleteToken           = "OBSOLETE_TOKEN"
	CodeMissingHeaders          = "MISSING_HEADERS"
	CodeMissingContext          = "MISSING_CONTEXT"
	CodeMissingDeviceID         = "MISSING_DEVICE_ID"
	CodeInvalidSession          = "INVALID_SESSION"
	CodeInvalidTimestamp        = "INVALID_TIMESTAMP"
	CodeRequestExpired          = "REQUEST_EXPIRED"
	CodeReadBodyError           = "READ_BODY_ERROR"
	CodeInvalidHMAC             = "INVALID_HMAC"
	CodeAmbiguousContext        = "AMBIGUOUS_CONTEXT"

	// Codes RGPD / LCEN / DSA / Coffre-Fort
	CodeErasureAlreadyPending = "ERASURE_ALREADY_PENDING"
	CodeErasureNotCancelable  = "ERASURE_NOT_CANCELABLE"
	CodeVaultCryptoError      = "VAULT_CRYPTO_ERROR"

	// Codes Watermark & Worker-Ingest (61-bit BCH5, HiLo, multi-DC locality)
	CodeDatacenterMismatch       = "DATACENTER_MISMATCH"
	CodeUnsupportedSchemaVersion = "UNSUPPORTED_SCHEMA_VERSION"
	CodeReplayDetected           = "REPLAY_DETECTED"
	CodeWatermarkLeaseExhausted  = "WATERMARK_LEASE_EXHAUSTED"
	CodeInvalidWatermarkFormat   = "INVALID_WATERMARK_FORMAT"
	CodeWatermarkConfigError     = "WATERMARK_CONFIG_ERROR"

	// Codes Billing / Payment Platform (European PSP, VAT/OSS, Invoicing, Consumer Law)
	CodeBillingInvalidProvider      = "BILLING_INVALID_PROVIDER"
	CodeBillingInvalidTransition    = "BILLING_INVALID_TRANSITION"
	CodeBillingIBANBlacklisted      = "BILLING_IBAN_BLACKLISTED"
	CodeBillingCountryNotSupported  = "BILLING_COUNTRY_NOT_SUPPORTED"
	CodeBillingCountryProofRequired = "BILLING_COUNTRY_PROOF_REQUIRED"
	CodeBillingInvalidRedirectURL   = "BILLING_INVALID_REDIRECT_URL"
	CodeBillingMissingIdempotency   = "BILLING_MISSING_IDEMPOTENCY_KEY"
	CodeBillingConsentRequired      = "BILLING_CONSENT_REQUIRED"
	CodeBillingInvoiceImmutable     = "BILLING_INVOICE_IMMUTABLE"
	CodeBillingInvoiceNotFound      = "BILLING_INVOICE_NOT_FOUND"
	CodeBillingSubscriptionNotFound = "BILLING_SUBSCRIPTION_NOT_FOUND"
	CodeBillingPaymentGatewayError  = "BILLING_PAYMENT_GATEWAY_ERROR"
	CodeBillingVaultError           = "BILLING_VAULT_ERROR"
	CodeBillingArithmeticOverflow   = "BILLING_ARITHMETIC_OVERFLOW"
	CodeBillingWebhookAuthFailed    = "BILLING_WEBHOOK_AUTH_FAILED"
	CodeBillingEntitlementRequired  = "BILLING_ENTITLEMENT_REQUIRED"
	CodeBillingRefundAmbiguous      = "BILLING_REFUND_AMBIGUOUS"
	CodeBillingFXRateUnavailable    = "BILLING_FX_RATE_UNAVAILABLE"
)

// ############################################################################
// # CONSTRUCTEURS SÉMANTIQUES
// # Ces fonctions wrap l'erreur originelle pour ne jamais la fuiter au client.
// ############################################################################

// NewInternal s'utilise quand la base de données (Postgres, Mongo) ou Redis crashe.
// Le message public est volontairement générique. L'erreur brute est logguée.
func NewInternal(errs ...error) *AppError {
	var err error
	if len(errs) > 0 {
		err = errs[0]
	}
	return &AppError{
		HTTPStatus: http.StatusInternalServerError,
		Code:       CodeInternalError,
		Message:    "Une erreur interne est survenue. Nos équipes ont été alertées.",
		Err:        err,
	}
}

// NewNotFound s'utilise quand une entité (Post, Utilisateur) n'existe pas ou plus.
func NewNotFound(code, message string, err error) *AppError {
	if code == "" {
		code = CodeNotFound
	}
	return &AppError{HTTPStatus: http.StatusNotFound, Code: code, Message: message, Err: err}
}

// NewForbidden s'utilise pour les règles métier (banni, manque de droits).
func NewForbidden(code, message string, err error) *AppError {
	if code == "" {
		code = CodeForbidden
	}
	return &AppError{HTTPStatus: http.StatusForbidden, Code: code, Message: message, Err: err}
}

// NewBadRequest s'utilise pour les JSON mal formés, tailles dépassées, requêtes impossibles.
func NewBadRequest(code, message string, err error) *AppError {
	if code == "" {
		code = CodeInvalidPayload
	}
	return &AppError{HTTPStatus: http.StatusBadRequest, Code: code, Message: message, Err: err}
}

// NewConflict s'utilise quand une ressource existe déjà (doublon email, pseudo, etc.).
func NewConflict(code, message string, err error) *AppError {
	if code == "" {
		code = CodeConflict
	}
	return &AppError{HTTPStatus: http.StatusConflict, Code: code, Message: message, Err: err}
}

// NewUnauthorized s'utilise pour les problèmes d'authentification (Token invalide, manquant, expiré).
func NewUnauthorized(code, message string, err error) *AppError {
	if code == "" {
		code = CodeUnauthorized
	}
	return &AppError{HTTPStatus: http.StatusUnauthorized, Code: code, Message: message, Err: err}
}

// NewTooManyRequests s'utilise pour les Rate Limiters (Anti-Spam).
func NewTooManyRequests(message string, err error) *AppError {
	return &AppError{HTTPStatus: http.StatusTooManyRequests, Code: CodeTooManyRequests, Message: message, Err: err}
}

// NewAppError permet de construire une erreur avec un code HTTP sur-mesure pour les Middlewares.
func NewAppError(httpStatus int, code, message string, err error) *AppError {
	return &AppError{
		HTTPStatus: httpStatus,
		Code:       code,
		Message:    message,
		Err:        err,
	}
}

// Combine fusionne deux AppError. Si les codes HTTP diffèrent, le plus critique (élevé) est conservé.
func Combine(err1, err2 *AppError) *AppError {
	// 1. Gestion des valeurs nulles
	if err1 == nil {
		return err2
	}
	if err2 == nil {
		return err1
	}

	// 2. Fusion des messages publics
	combinedMessage := fmt.Sprintf("%s | %s", err1.Message, err2.Message)

	// 3. Fusion des erreurs internes brutes (stack trace/logs)
	combinedErr := errors.Join(err1.Err, err2.Err)

	// 4. Détermination du code HTTP le plus restrictif/critique (ex: 500 l'emporte sur 400)
	status := err1.HTTPStatus
	if err2.HTTPStatus > err1.HTTPStatus {
		status = err2.HTTPStatus
	}

	// 5. Création d'un code métier composite
	combinedCode := fmt.Sprintf("%s_AND_%s", err1.Code, err2.Code)

	return &AppError{
		HTTPStatus: status,
		Code:       combinedCode,
		Message:    combinedMessage,
		Err:        combinedErr,
	}
}
