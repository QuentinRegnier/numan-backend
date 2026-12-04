package gdpr_models

import (
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// DeleteAccountRequestInput is the payload for POST /users/me/delete-request (RGPD Art. 17).
type DeleteAccountRequestInput struct {
	PasswordHash           string `json:"password_hash,omitempty"`
	TwoFactorCode          string `json:"two_factor_code,omitempty"`
	AcknowledgeDMRetention bool   `json:"acknowledge_dm_retention"`
	Reason                 string `json:"reason,omitempty"`
}

// Validate enforces re-authentication proof and mandatory third-party DM transparency acknowledgement.
func (in *DeleteAccountRequestInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload de demande de suppression manquant.", nil)
	}
	in.PasswordHash = strings.TrimSpace(in.PasswordHash)
	in.TwoFactorCode = strings.TrimSpace(in.TwoFactorCode)
	in.Reason = strings.TrimSpace(in.Reason)

	if in.PasswordHash == "" && in.TwoFactorCode == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Ré-authentification obligatoire (mot de passe ou code 2FA).", nil)
	}
	if !in.AcknowledgeDMRetention {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Vous devez confirmer avoir pris connaissance des conditions de conservation des messages privés tiers et du coffre légal LCEN.", nil)
	}
	if len(in.Reason) > 500 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le motif ne peut pas dépasser 500 caractères.", nil)
	}
	return nil
}

// DeleteAccountRequestOutput is returned by POST /users/me/delete-request.
type DeleteAccountRequestOutput struct {
	RequestID       int64  `json:"request_id"`
	State           string `json:"state"`
	GraceUntilMs    int64  `json:"grace_until_ms"`
	Immediate       bool   `json:"immediate"`
	RequestedAt     int64  `json:"requested_at"`
	SessionsRevoked int    `json:"sessions_revoked"`
}

// CancelDeletionInput is the optional payload for POST /users/me/cancel-deletion.
type CancelDeletionInput struct {
	Reason string `json:"reason,omitempty"`
}

// Validate validates CancelDeletionInput.
func (in *CancelDeletionInput) Validate() error {
	if in == nil {
		return nil
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if len(in.Reason) > 500 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le motif d'annulation ne peut pas dépasser 500 caractères.", nil)
	}
	return nil
}

// CancelDeletionOutput is returned by POST /users/me/cancel-deletion.
type CancelDeletionOutput struct {
	RequestID  int64  `json:"request_id"`
	State      string `json:"state"`
	CanceledAt int64  `json:"canceled_at"`
}

// DeletionStatusOutput is returned by GET /users/me/deletion-status.
type DeletionStatusOutput struct {
	HasRequest   bool   `json:"has_request"`
	RequestID    int64  `json:"request_id,omitempty"`
	State        string `json:"state,omitempty"`
	RequestType  int16  `json:"request_type,omitempty"`
	GraceUntilMs int64  `json:"grace_until_ms,omitempty"`
	CreatedAt    int64  `json:"created_at,omitempty"`
	CompletedAt  int64  `json:"completed_at,omitempty"`
	CanCancel    bool   `json:"can_cancel"`
}

// AdminForceErasureInput is the payload for POST /admin/gdpr/erasure (Art. 17 immediate erasure).
type AdminForceErasureInput struct {
	UserID        int64  `json:"user_id" binding:"required"`
	LegalBasisRef string `json:"legal_basis_ref" binding:"required"`
	Reason        string `json:"reason,omitempty"`
}

// Validate validates AdminForceErasureInput.
func (in *AdminForceErasureInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload d'effacement administrateur manquant.", nil)
	}
	if in.UserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiant utilisateur invalide.", nil)
	}
	in.LegalBasisRef = strings.TrimSpace(in.LegalBasisRef)
	if in.LegalBasisRef == "" || len(in.LegalBasisRef) > 256 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Référence légale obligatoire pour un effacement forcé.", nil)
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if len(in.Reason) > 1000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Motif limité à 1000 caractères.", nil)
	}
	return nil
}

// AdminForceErasureOutput is returned by POST /admin/gdpr/erasure.
type AdminForceErasureOutput struct {
	RequestID    int64  `json:"request_id"`
	UserID       int64  `json:"user_id"`
	State        string `json:"state"`
	GraceUntilMs int64  `json:"grace_until_ms"`
	CreatedAt    int64  `json:"created_at"`
}

// AdminRequisitionExportInput is the payload for POST /admin/gdpr/requisition/export.
type AdminRequisitionExportInput struct {
	UserID        int64  `json:"user_id,omitempty"`
	Email         string `json:"email,omitempty"`
	LegalBasisRef string `json:"legal_basis_ref" binding:"required"`
	FromMs        int64  `json:"from_ms,omitempty"`
	ToMs          int64  `json:"to_ms,omitempty"`
	LogsLimit     int    `json:"logs_limit,omitempty"`
}

// Validate validates AdminRequisitionExportInput.
func (in *AdminRequisitionExportInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload d'export judiciaire manquant.", nil)
	}
	in.Email = strings.TrimSpace(in.Email)
	if in.UserID <= 0 && in.Email == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "user_id ou email obligatoire pour la recherche coffre LCEN.", nil)
	}
	in.LegalBasisRef = strings.TrimSpace(in.LegalBasisRef)
	if in.LegalBasisRef == "" || len(in.LegalBasisRef) > 256 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Référence de réquisition judiciaire obligatoire.", nil)
	}
	if in.FromMs < 0 || in.ToMs < 0 || (in.ToMs > 0 && in.FromMs > in.ToMs) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Fenêtre temporelle invalide.", nil)
	}
	if in.LogsLimit < 0 || in.LogsLimit > 10000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite de logs doit être comprise entre 0 et 10000.", nil)
	}
	return nil
}

// AdminRequisitionExportOutput is the decrypted judicial requisition bundle (NEVER logged!).
type AdminRequisitionExportOutput struct {
	ExportID         int64                                        `json:"export_id"`
	GeneratedAt      int64                                        `json:"generated_at"`
	LegalBasisRef    string                                       `json:"legal_basis_ref"`
	UserID           int64                                        `json:"user_id"`
	CivilIdentity    *compliance_models.CivilIdentityVaultPayload `json:"civil_identity,omitempty"`
	AccountMeta      *compliance_models.AccountMetaVaultPayload   `json:"account_meta,omitempty"`
	VaultMetadata    *compliance_models.LCENIdentityVaultRecord   `json:"vault_metadata,omitempty"`
	LCENActivityLogs []compliance_models.LCENActivityLogPayload   `json:"lcen_activity_logs"`
	ActiveLegalHolds []compliance_models.LegalHoldRecord          `json:"active_legal_holds"`
}

// AdminReplayErasuresInput is the payload for POST /admin/gdpr/replay-erasures (post-backup DR non-resurrection).
type AdminReplayErasuresInput struct {
	SinceMs       int64  `json:"since_ms" binding:"required"`
	LegalBasisRef string `json:"legal_basis_ref" binding:"required"`
	DryRun        bool   `json:"dry_run,omitempty"`
}

// Validate validates AdminReplayErasuresInput.
func (in *AdminReplayErasuresInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload de rejeu post-backup manquant.", nil)
	}
	if in.SinceMs <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "since_ms doit être strictement positif.", nil)
	}
	in.LegalBasisRef = strings.TrimSpace(in.LegalBasisRef)
	if in.LegalBasisRef == "" || len(in.LegalBasisRef) > 256 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Référence légale/incident obligatoire pour le rejeu post-backup.", nil)
	}
	return nil
}

// AdminReplayErasuresOutput summarizes post-backup erasure replay results.
type AdminReplayErasuresOutput struct {
	SinceMs            int64   `json:"since_ms"`
	FoundCompleted     int     `json:"found_completed"`
	RequeuedCount      int     `json:"requeued_count"`
	AlreadyPurgedCount int     `json:"already_purged_count"`
	RequeuedUserIDs    []int64 `json:"requeued_user_ids"`
	DryRun             bool    `json:"dry_run"`
}

// ErasureSagaProgress tracks resumable, idempotent per-stage progress in compliance.erasure_requests.progress_json.
type ErasureSagaProgress struct {
	Username              string   `json:"username,omitempty"`
	Email                 string   `json:"email,omitempty"`
	MediaPurged           int64    `json:"media_purged"`
	OwnershipsTransferred int64    `json:"ownerships_transferred"`
	MessagesDissociated   int64    `json:"messages_dissociated"`
	MembersDeleted        int64    `json:"members_deleted"`
	L3RowsDeleted         int64    `json:"l3_rows_deleted"`
	L2DocsDeleted         int64    `json:"l2_docs_deleted"`
	AffectedConvIDs       []int64  `json:"affected_conv_ids,omitempty"`
	PostIDs               []int64  `json:"post_ids,omitempty"`
	SessionIDs            []int64  `json:"session_ids,omitempty"`
	FirebaseIDs           []string `json:"firebase_ids,omitempty"`
}
