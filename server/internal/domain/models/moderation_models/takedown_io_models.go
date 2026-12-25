package moderation_models

import (
	json "github.com/goccy/go-json"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// Severe illicit DSA / LCEN art. 6 VI categories triggering automatic Legal Vault preservation
// before active database removal (Décret 2022-1567 / DSA Art. 18).
const (
	DSACatTerrorism        = "terrorism"
	DSACatCSAM             = "csam"
	DSACatHateSpeech       = "hate_speech"
	DSACatSevereHarassment = "severe_harassment"
	DSACatThreatToLife     = "threat_to_life"
)

// IsSevereIllicitCategory returns true when a DSA category requires mandatory legal vault preservation.
func IsSevereIllicitCategory(cat string) bool {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case DSACatTerrorism, DSACatCSAM, DSACatHateSpeech, DSACatSevereHarassment, DSACatThreatToLife:
		return true
	default:
		return false
	}
}

// TakedownContentInput is the payload for POST /moderation/content/takedown.
type TakedownContentInput struct {
	TargetType    int    `json:"target_type"`
	TargetID      int64  `json:"target_id" binding:"required"`
	Reason        string `json:"reason" binding:"required"`
	DSACategory   string `json:"dsa_category,omitempty"`
	SevereIllicit bool   `json:"severe_illicit,omitempty"`
	CaseRef       string `json:"case_ref,omitempty"`
	BlockAuthor   bool   `json:"block_author,omitempty"`
}

// Validate validates TakedownContentInput fields and allowed target types.
func (in *TakedownContentInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload de retrait manquant.", nil)
	}
	switch in.TargetType {
	case variables.ReportTargetPost,
		variables.ReportTargetComment,
		variables.ReportTargetMessage,
		variables.ReportTargetMedia,
		variables.ReportTargetPOI,
		variables.ReportTargetPOIReview:
	default:
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de cible non supporté pour le retrait de contenu.", nil)
	}
	if in.TargetID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la cible est invalide.", nil)
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" || len(in.Reason) > 1000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le motif DSA est obligatoire (1 à 1000 caractères).", nil)
	}
	in.DSACategory = strings.ToLower(strings.TrimSpace(in.DSACategory))
	in.CaseRef = strings.TrimSpace(in.CaseRef)
	if len(in.CaseRef) > 200 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La référence dossier dépasse 200 caractères.", nil)
	}
	return nil
}

// TakedownContentOutput is returned by POST /moderation/content/takedown.
type TakedownContentOutput struct {
	TargetType       int      `json:"target_type"`
	TargetID         int64    `json:"target_id"`
	AuthorUserID     int64    `json:"author_user_id,omitempty"`
	PreservedInVault bool     `json:"preserved_in_vault"`
	LegalHoldID      int64    `json:"legal_hold_id,omitempty"`
	VaultMediaPaths  []string `json:"vault_media_paths,omitempty"`
	AuthorBlocked    bool     `json:"author_blocked"`
	TakenDownAt      int64    `json:"taken_down_at"`
}

// PHAROSPackageInput is the payload for POST /admin/moderation/pharos-package (DSA Art. 18).
type PHAROSPackageInput struct {
	TargetType    int16  `json:"target_type"`
	TargetID      int64  `json:"target_id" binding:"required"`
	AuthorUserID  int64  `json:"author_user_id,omitempty"`
	LegalBasisRef string `json:"legal_basis_ref" binding:"required"`
	LogsLimit     int    `json:"logs_limit,omitempty"`
}

// Validate validates PHAROSPackageInput invariants.
func (in *PHAROSPackageInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload PHAROS manquant.", nil)
	}
	if in.TargetType < compliance_models.LegalHoldTargetPost || in.TargetType > compliance_models.LegalHoldTargetPOIReview {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de cible PHAROS invalide.", nil)
	}
	if in.TargetID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiant de cible PHAROS invalide.", nil)
	}
	in.LegalBasisRef = strings.TrimSpace(in.LegalBasisRef)
	if in.LegalBasisRef == "" || len(in.LegalBasisRef) > 256 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La référence légale (PHAROS / DSA Art. 18) est obligatoire.", nil)
	}
	if in.LogsLimit < 0 || in.LogsLimit > 5000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite de logs LCEN doit être comprise entre 0 et 5000.", nil)
	}
	return nil
}

// PHAROSPackageOutput is the structured evidentiary bundle for PHAROS / DSA Art. 18 reporting.
type PHAROSPackageOutput struct {
	PackageID        int64                                      `json:"package_id"`
	GeneratedAt      int64                                      `json:"generated_at"`
	LegalBasisRef    string                                     `json:"legal_basis_ref"`
	TargetType       int16                                      `json:"target_type"`
	TargetID         int64                                      `json:"target_id"`
	AuthorUserID     int64                                      `json:"author_user_id,omitempty"`
	ContentSnapshot  json.RawMessage                            `json:"content_snapshot,omitempty"`
	ActiveLegalHolds []compliance_models.LegalHoldRecord        `json:"active_legal_holds"`
	VaultMediaPaths  []string                                   `json:"vault_media_paths"`
	LCENActivityLogs []compliance_models.LCENActivityLogPayload `json:"lcen_activity_logs"`
}

// CreateLegalHoldInput is the payload for POST /admin/gdpr/legal-hold.
type CreateLegalHoldInput struct {
	TargetType      int16           `json:"target_type"`
	TargetID        int64           `json:"target_id" binding:"required"`
	Reason          string          `json:"reason" binding:"required"`
	CaseRef         string          `json:"case_ref" binding:"required"`
	ExpiresAt       int64           `json:"expires_at,omitempty"`
	CaptureMediaIDs []int64         `json:"capture_media_ids,omitempty"`
	SnapshotJSON    json.RawMessage `json:"snapshot_json,omitempty"`
}

// Validate validates CreateLegalHoldInput invariants.
func (in *CreateLegalHoldInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload de gel judiciaire manquant.", nil)
	}
	if in.TargetType < compliance_models.LegalHoldTargetPost || in.TargetType > compliance_models.LegalHoldTargetPOIReview {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de cible de gel judiciaire invalide.", nil)
	}
	if in.TargetID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiant de cible invalide.", nil)
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" || len(in.Reason) > 1000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le motif du gel judiciaire est obligatoire.", nil)
	}
	in.CaseRef = strings.TrimSpace(in.CaseRef)
	if in.CaseRef == "" || len(in.CaseRef) > 256 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La référence judiciaire (case_ref) est obligatoire.", nil)
	}
	if in.ExpiresAt < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La date d'expiration du gel judiciaire ne peut pas être négative.", nil)
	}
	return nil
}

// CreateLegalHoldOutput is returned by POST /admin/gdpr/legal-hold.
type CreateLegalHoldOutput struct {
	HoldID          int64    `json:"hold_id"`
	TargetType      int16    `json:"target_type"`
	TargetID        int64    `json:"target_id"`
	CaseRef         string   `json:"case_ref"`
	VaultMediaPaths []string `json:"vault_media_paths,omitempty"`
	ExpiresAt       int64    `json:"expires_at,omitempty"`
	CreatedAt       int64    `json:"created_at"`
}

// ReleaseLegalHoldInput is the payload for POST /admin/gdpr/legal-hold/release.
type ReleaseLegalHoldInput struct {
	HoldID          int64  `json:"hold_id" binding:"required"`
	LegalBasisRef   string `json:"legal_basis_ref" binding:"required"`
	PurgeVaultMedia bool   `json:"purge_vault_media,omitempty"`
}

// Validate validates ReleaseLegalHoldInput invariants.
func (in *ReleaseLegalHoldInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload de levée de gel manquant.", nil)
	}
	if in.HoldID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiant de gel judiciaire invalide.", nil)
	}
	in.LegalBasisRef = strings.TrimSpace(in.LegalBasisRef)
	if in.LegalBasisRef == "" || len(in.LegalBasisRef) > 256 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La référence légale de levée de gel est obligatoire.", nil)
	}
	return nil
}

// ReleaseLegalHoldOutput is returned by POST /admin/gdpr/legal-hold/release.
type ReleaseLegalHoldOutput struct {
	HoldID           int64    `json:"hold_id"`
	ReleasedAt       int64    `json:"released_at"`
	PurgedVaultPaths []string `json:"purged_vault_paths,omitempty"`
}
