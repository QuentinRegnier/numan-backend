package auth_models

import (
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

type SignUpInput struct {
	Username               string                                         `json:"username" binding:"required,min=3,max=30,alphanum" example:"johndoe"`
	Email                  string                                         `json:"email" binding:"required,email,max=100" example:"john@numan.com"`
	Phone                  string                                         `json:"phone" binding:"required,e164" example:"+33612345678"`
	PasswordHash           string                                         `json:"password_hash" binding:"required,min=8" example:"secretPass123"`
	FirstName              string                                         `json:"first_name" binding:"max=50" example:"John"`
	LastName               string                                         `json:"last_name" binding:"max=50" example:"Doe"`
	Birthdate              string                                         `json:"birthdate" binding:"required,len=8,numeric" example:"25121990"`
	Gender                 int                                            `json:"gender" binding:"oneof=0 1 2" example:"1"`
	Bio                    string                                         `json:"bio" binding:"max=500" example:"J'aime la tech"`
	Location               string                                         `json:"location" binding:"max=100" example:"Paris"`
	School                 string                                         `json:"school" binding:"max=100" example:"42"`
	Work                   string                                         `json:"work" binding:"max=100" example:"Developer"`
	DeviceInfo             map[string]interface{}                         `json:"device_info" swaggertype:"object"`
	FirebaseInstallationID string                                         `json:"firebase_installation_id" binding:"required" example:"eyJhbGciOiJIUzI1Ni..."`
	DisplayAndContent      user_settings_models.DisplayAndContentSettings `json:"display_and_content" binding:"omitempty"`
	Privacy                user_settings_models.PrivacySettings           `json:"privacy" binding:"omitempty"`
	Notifications          user_settings_models.NotificationSettings      `json:"notifications" binding:"omitempty"`
	ProfilePictureID       int64                                          `json:"profile_picture_id" binding:"omitempty"`
	TwoFactorMethod        int                                            `json:"two_factor_method" binding:"oneof=0 1 2 3"` // 0: Aucun, 1: Email, 2: TOTP, 3: Passkey
	Platform               string                                         `json:"platform,omitempty" binding:"omitempty,oneof=ios android web" example:"ios"`
	DeviceAttestationToken string                                         `json:"device_attestation_token,omitempty" example:"eyJhbGciOiJSUzI1NiIs..."`
	DeviceAttestationKeyID string                                         `json:"device_attestation_key_id,omitempty" example:"app-attest-key-id-base64"`
	DeviceCheckToken       string                                         `json:"device_check_token,omitempty" example:"apple-devicecheck-ephemeral-token"`
	HardwareIDHash         string                                         `json:"hardware_id_hash,omitempty" example:"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"`
}

// Validate vérifie l'ensemble des invariants d'inscription utilisateur.
func (p *SignUpInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload d'inscription est nul.", nil)
	}
	if !isValidUsername(p.Username) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nom d'utilisateur doit contenir entre 3 et 30 caractères alphanumériques ASCII.", nil)
	}
	if !isValidEmail(p.Email) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'adresse email est invalide.", nil)
	}
	if domain.IsDisposableEmailDomain(p.Email) {
		return numan_error.NewBadRequest(numan_error.CodeDisposableEmailBlocked, "Les adresses email jetables ou temporaires ne sont pas autorisées.", nil)
	}
	if !isValidE164(p.Phone) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le numéro de téléphone doit respecter le format E.164.", nil)
	}
	if strings.TrimSpace(p.PasswordHash) == "" || len(p.PasswordHash) < 8 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le mot de passe doit contenir au moins 8 caractères.", nil)
	}
	if utf8.RuneCountInString(p.FirstName) > 50 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le prénom ne peut pas dépasser 50 caractères.", nil)
	}
	if utf8.RuneCountInString(p.LastName) > 50 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nom ne peut pas dépasser 50 caractères.", nil)
	}
	if !isEightDigits(p.Birthdate) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format de date de naissance invalide (attendu: JJMMAAAA).", nil)
	}
	parsedBirthdate, okBirthdate := ParseBirthdateDDMMYYYY(p.Birthdate)
	if !okBirthdate {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Date de naissance invalide (attendu: JJMMAAAA).", nil)
	}
	age := int(domain.NowTime().Sub(parsedBirthdate).Hours() / 24 / 365)
	if age < 13 || age > 120 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'âge doit être compris entre 13 et 120 ans.", nil)
	}
	if p.Gender < 0 || p.Gender > 2 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le genre sélectionné est invalide.", nil)
	}
	if utf8.RuneCountInString(p.Bio) > 500 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La biographie ne peut pas dépasser 500 caractères.", nil)
	}
	if utf8.RuneCountInString(p.Location) > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La localisation ne peut pas dépasser 100 caractères.", nil)
	}
	if utf8.RuneCountInString(p.School) > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'établissement scolaire ne peut pas dépasser 100 caractères.", nil)
	}
	if utf8.RuneCountInString(p.Work) > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le poste/entreprise ne peut pas dépasser 100 caractères.", nil)
	}
	if strings.TrimSpace(p.FirebaseInstallationID) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant d'installation Firebase est obligatoire.", nil)
	}
	if err := p.DisplayAndContent.Validate(); err != nil {
		return err
	}
	if err := p.Privacy.Validate(); err != nil {
		return err
	}
	if err := p.Notifications.Validate(); err != nil {
		return err
	}
	if p.ProfilePictureID < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la photo de profil ne peut pas être négatif.", nil)
	}
	if p.Platform != "" {
		switch strings.ToLower(strings.TrimSpace(p.Platform)) {
		case variables.PlatformIOS, variables.PlatformAndroid, variables.PlatformWeb:
		default:
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La plateforme client est invalide (attendu: ios, android ou web).", nil)
		}
	}
	if len(p.DeviceAttestationToken) > 16384 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le jeton d'attestation matérielle dépasse la taille maximale autorisée.", nil)
	}
	if len(p.DeviceAttestationKeyID) > 512 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de clé d'attestation dépasse la taille maximale autorisée.", nil)
	}
	if len(p.DeviceCheckToken) > 8192 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le jeton DeviceCheck dépasse la taille maximale autorisée.", nil)
	}
	if len(p.HardwareIDHash) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'empreinte matérielle dépasse la taille maximale autorisée.", nil)
	}
	switch p.TwoFactorMethod {
	case variables.TwoFactorMethodNone, variables.TwoFactorMethodEmail, variables.TwoFactorMethodTOTP, variables.TwoFactorMethodPasskey:
		return nil
	default:
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La méthode 2FA sélectionnée est invalide.", nil)
	}
}

func isValidUsername(u string) bool {
	if len(u) < 3 || len(u) > 30 {
		return false
	}
	for i := 0; i < len(u); i++ {
		c := u[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

func isValidEmail(email string) bool {
	if email == "" || len(email) > 100 {
		return false
	}
	at := -1
	for i := 0; i < len(email); i++ {
		c := email[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '<' || c == '>' {
			return false
		}
		if c == '@' {
			if at >= 0 {
				return false
			}
			at = i
		}
	}
	if at <= 0 || at >= len(email)-1 {
		return false
	}
	local := email[:at]
	domainPart := email[at+1:]
	if domainPart[0] == '.' || domainPart[len(domainPart)-1] == '.' || strings.IndexByte(domainPart, '.') < 0 {
		return false
	}

	// Fast-path sans allocation pour les adresses ASCII standard (99.9%+ des cas).
	if isSimpleASCIIEmail(local, domainPart) {
		return true
	}

	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email
}

func isSimpleASCIIEmail(local, domainPart string) bool {
	if local[0] == '.' || local[len(local)-1] == '.' {
		return false
	}
	prevDot := false
	for i := 0; i < len(local); i++ {
		c := local[i]
		if c == '.' {
			if prevDot {
				return false
			}
			prevDot = true
			continue
		}
		prevDot = false
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '+') {
			return false
		}
	}
	prevDot = false
	for i := 0; i < len(domainPart); i++ {
		c := domainPart[i]
		if c == '.' {
			if prevDot {
				return false
			}
			prevDot = true
			continue
		}
		prevDot = false
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

// ParseBirthdateDDMMYYYY parse une date de naissance au format strict JJMMAAAA en UTC sans allocation.
func ParseBirthdateDDMMYYYY(s string) (time.Time, bool) {
	if !isEightDigits(s) {
		return time.Time{}, false
	}
	day := int(s[0]-'0')*10 + int(s[1]-'0')
	month := int(s[2]-'0')*10 + int(s[3]-'0')
	year := int(s[4]-'0')*1000 + int(s[5]-'0')*100 + int(s[6]-'0')*10 + int(s[7]-'0')
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if t.Year() != year || int(t.Month()) != month || t.Day() != day {
		return time.Time{}, false
	}
	return t, true
}

func isValidE164(phone string) bool {
	if len(phone) < 3 || len(phone) > 16 || phone[0] != '+' || phone[1] < '1' || phone[1] > '9' {
		return false
	}
	for i := 2; i < len(phone); i++ {
		if phone[i] < '0' || phone[i] > '9' {
			return false
		}
	}
	return true
}

func isEightDigits(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type SignUpResponse struct {
	RequiresTwoFactor  bool                   `json:"requires_two_factor"`
	TwoFactorMethod    int                    `json:"two_factor_method,omitempty"`
	PreAuthToken       string                 `json:"pre_auth_token,omitempty"`
	TOTPSecret         string                 `json:"totp_secret,omitempty"`
	TOTPQRCodeURI      string                 `json:"totp_qr_uri,omitempty"`
	PasskeyOptions     any                    `json:"passkey_options,omitempty"`
	UserID             int64                  `json:"user_id,omitempty" example:"42"`
	MasterToken        string                 `json:"master_token,omitempty"`
	JWT                string                 `json:"jwt,omitempty"`
	ExpiresAt          int64                  `json:"expires_at,omitempty"`
	Message            string                 `json:"message" example:"User created successfully"`
	Avatar             media_models.MediaView `json:"avatar"`
	TrustScore         float64                `json:"trust_score"`
	TelemetryVector    []float32              `json:"telemetry_vector,omitempty"`
	TelemetryTopTags   []string               `json:"telemetry_top_tags,omitempty"`
	TelemetryTimestamp int64                  `json:"telemetry_timestamp,omitempty"`
}
