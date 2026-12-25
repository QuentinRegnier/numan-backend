package compliance_models

import (
	json "github.com/goccy/go-json"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// Vault access audit actions (CNIL Délib. 2021-122).
const (
	AuditActionExportRequisition = "EXPORT_REQUISITION"
	AuditActionCreateLegalHold   = "CREATE_LEGAL_HOLD"
	AuditActionReleaseLegalHold  = "RELEASE_LEGAL_HOLD"
	AuditActionRedactMessage     = "REDACT_MESSAGE"
	AuditActionForceErasure      = "FORCE_ERASURE"
	AuditActionPHAROSPackage     = "PHAROS_PACKAGE"
	AuditActionReplayErasures    = "REPLAY_ERASURES"
)

// Polymorphic moderation.legal_holds target_type values (aligned with schema.sql & func_compliance.go).
const (
	LegalHoldTargetPost         int16 = 0
	LegalHoldTargetUser         int16 = 1
	LegalHoldTargetComment      int16 = 2
	LegalHoldTargetMessage      int16 = 3
	LegalHoldTargetMedia        int16 = 4
	LegalHoldTargetConversation int16 = 5
	LegalHoldTargetPOI          int16 = 6
	LegalHoldTargetPOIReview    int16 = 7
)

// Erasure request types.
const (
	ErasureTypeUserSelf           int16 = 1
	ErasureTypeGDPRArt17Immediate int16 = 2
	ErasureTypeAdminForced        int16 = 3
)

// Erasure Saga states (resumable & idempotent state machine).
const (
	ErasureStateRequested        = "REQUESTED"
	ErasureStateGracePeriod      = "GRACE_PERIOD"
	ErasureStateVaulted          = "VAULTED"
	ErasureStatePurgingMedia     = "PURGING_MEDIA"
	ErasureStatePurgingMessaging = "PURGING_MESSAGING"
	ErasureStatePurgingL3        = "PURGING_L3"
	ErasureStatePurgingL2        = "PURGING_L2"
	ErasureStatePurgingL1        = "PURGING_L1"
	ErasureStateCompleted        = "COMPLETED"
	ErasureStateCanceled         = "CANCELED"
	ErasureStateFailed           = "FAILED"
)

// CivilIdentityVaultPayload is encrypted with AES-256-GCM into compliance.lcen_identity_vault.civil_identity_enc (1-year statutory retention, Décret n° 2021-1362).
type CivilIdentityVaultPayload struct {
	UserID    int64  `json:"user_id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Email     string `json:"email"`
	Phone     string `json:"phone,omitempty"`
	Birthdate int64  `json:"birthdate,omitempty"`
}

// Validate validates CivilIdentityVaultPayload invariants.
func (p *CivilIdentityVaultPayload) Validate() error {
	if p == nil || p.UserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identité civile invalide pour le coffre LCEN", nil)
	}
	return nil
}

// AccountMetaVaultPayload is encrypted with AES-256-GCM into compliance.lcen_identity_vault.account_meta_enc (1-year statutory retention).
type AccountMetaVaultPayload struct {
	UserID          int64    `json:"user_id"`
	Username        string   `json:"username"`
	PasswordHash    string   `json:"password_hash,omitempty"`
	CreatedAt       int64    `json:"created_at"`
	TwoFactorMethod string   `json:"two_factor_method,omitempty"`
	SessionCount    int      `json:"session_count"`
	DeviceIDs       []string `json:"device_ids,omitempty"`
}

// Validate validates AccountMetaVaultPayload invariants.
func (p *AccountMetaVaultPayload) Validate() error {
	if p == nil || p.UserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Métadonnées de compte invalides pour le coffre LCEN", nil)
	}
	return nil
}

// LCENIdentityVaultRecord mirrors compliance.lcen_identity_vault.
type LCENIdentityVaultRecord struct {
	UserID           int64  `json:"user_id"`
	EmailSHA256      string `json:"email_sha256"`
	CivilIdentityEnc []byte `json:"-"`
	AccountMetaEnc   []byte `json:"-"`
	KeyVersion       int16  `json:"key_version"`
	ClosedAt         int64  `json:"closed_at"`
	AccountExpiresAt int64  `json:"account_expires_at"`
	CivilExpiresAt   int64  `json:"civil_expires_at"`
	CreatedAt        int64  `json:"created_at"`
}

// Validate validates LCENIdentityVaultRecord before database persistence.
func (r *LCENIdentityVaultRecord) Validate() error {
	if r == nil || r.UserID <= 0 || strings.TrimSpace(r.EmailSHA256) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Enregistrement coffre LCEN invalide", nil)
	}
	if r.ClosedAt <= 0 || r.KeyVersion <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Métadonnées de scellement LCEN invalides", nil)
	}
	return nil
}

// VaultAccessAuditPayload mirrors compliance.vault_access_audit (CNIL Délib. 2021-122).
type VaultAccessAuditPayload struct {
	ID            int64  `json:"id"`
	ActorUserID   int64  `json:"actor_user_id"`
	ActorIP       string `json:"actor_ip"`
	Action        string `json:"action"`
	TargetType    int16  `json:"target_type"`
	TargetID      int64  `json:"target_id"`
	LegalBasisRef string `json:"legal_basis_ref"`
	CreatedAt     int64  `json:"created_at"`
}

// Validate enforces mandatory legal basis and actor attribution on every privileged vault access.
func (p *VaultAccessAuditPayload) Validate() error {
	if p == nil || p.ID <= 0 || p.ActorUserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Audit d'accès coffre-fort invalide", nil)
	}
	p.Action = strings.TrimSpace(p.Action)
	p.LegalBasisRef = strings.TrimSpace(p.LegalBasisRef)
	if p.Action == "" || p.LegalBasisRef == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Action et référence légale obligatoires pour l'audit", nil)
	}
	p.ActorIP = NormalizeClientIP(p.ActorIP)
	return nil
}

// ErasureRequestRecord mirrors compliance.erasure_requests.
type ErasureRequestRecord struct {
	ID           int64           `json:"id"`
	UserID       int64           `json:"user_id"`
	EmailSHA256  string          `json:"email_sha256"`
	RequestType  int16           `json:"request_type"`
	State        string          `json:"state"`
	GraceUntilMs int64           `json:"grace_until_ms"`
	RequestedBy  int64           `json:"requested_by"`
	Reason       string          `json:"reason,omitempty"`
	ProgressJSON json.RawMessage `json:"progress_json,omitempty"`
	ReportJSON   json.RawMessage `json:"report_json,omitempty"`
	LastError    string          `json:"last_error,omitempty"`
	CreatedAt    int64           `json:"created_at"`
	UpdatedAt    int64           `json:"updated_at"`
	CompletedAt  int64           `json:"completed_at,omitempty"`
}

// Validate validates ErasureRequestRecord invariants.
func (r *ErasureRequestRecord) Validate() error {
	if r == nil || r.ID <= 0 || r.UserID <= 0 || strings.TrimSpace(r.EmailSHA256) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Demande d'effacement invalide", nil)
	}
	if r.RequestType < ErasureTypeUserSelf || r.RequestType > ErasureTypeAdminForced {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de demande d'effacement invalide", nil)
	}
	if strings.TrimSpace(r.State) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "État d'effacement manquant", nil)
	}
	return nil
}

// LegalHoldRecord mirrors moderation.legal_holds.
type LegalHoldRecord struct {
	ID              int64           `json:"id"`
	TargetType      int16           `json:"target_type"`
	TargetID        int64           `json:"target_id"`
	PostID          int64           `json:"post_id,omitempty"`
	Reason          string          `json:"reason"`
	CaseRef         string          `json:"case_ref,omitempty"`
	CreatedBy       int64           `json:"created_by"`
	SnapshotJSON    json.RawMessage `json:"snapshot_json,omitempty"`
	VaultMediaPaths []string        `json:"vault_media_paths,omitempty"`
	ExpiresAt       int64           `json:"expires_at,omitempty"`
	ReleasedAt      int64           `json:"released_at,omitempty"`
	CreatedAt       int64           `json:"created_at"`
}

// Validate validates LegalHoldRecord before insertion.
func (r *LegalHoldRecord) Validate() error {
	if r == nil || r.ID <= 0 || r.TargetID <= 0 || r.CreatedBy <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Gel judiciaire invalide", nil)
	}
	if strings.TrimSpace(r.Reason) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Motif obligatoire pour le gel judiciaire", nil)
	}
	return nil
}
