package gdpr_models

import (
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

const (
	// RedactModeContent remplace le texte du message par "[Message supprimé — RGPD]" tout en préservant la chronologie de la conversation.
	RedactModeContent = "REDACT_CONTENT"
	// RedactModeHardDelete supprime physiquement la ligne du message across L1/L2/L3 (ActionHardDelete).
	RedactModeHardDelete = "HARD_DELETE_MESSAGE"
)

// AdminRedactMessageInput est le payload de POST /admin/gdpr/redact-message (Admin Grade 4 + WireGuard).
type AdminRedactMessageInput struct {
	ConversationID   int64  `json:"conversation_id" binding:"required"`
	MessageID        int64  `json:"message_id" binding:"required"`
	LegalBasisRef    string `json:"legal_basis_ref" binding:"required"`
	RedactMode       string `json:"redact_mode" binding:"required"`
	PurgeAttachments bool   `json:"purge_attachments"`
}

// Validate vérifie la validité stricte d'une demande DPO de caviardage / suppression ciblée d'un message (RGPD Art. 17).
func (in *AdminRedactMessageInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload de caviardage DPO manquant.", nil)
	}
	if in.ConversationID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "conversation_id doit être strictement positif.", nil)
	}
	if in.MessageID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "message_id doit être strictement positif.", nil)
	}
	in.LegalBasisRef = strings.TrimSpace(in.LegalBasisRef)
	if in.LegalBasisRef == "" || len(in.LegalBasisRef) > 256 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Référence légale obligatoire (max 256 caractères).", nil)
	}
	in.RedactMode = strings.ToUpper(strings.TrimSpace(in.RedactMode))
	if in.RedactMode != RedactModeContent && in.RedactMode != RedactModeHardDelete {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "redact_mode doit valoir REDACT_CONTENT ou HARD_DELETE_MESSAGE.", nil)
	}
	return nil
}

// AdminRedactMessageOutput est la réponse renvoyée par POST /admin/gdpr/redact-message.
type AdminRedactMessageOutput struct {
	ConversationID    int64  `json:"conversation_id"`
	MessageID         int64  `json:"message_id"`
	RedactMode        string `json:"redact_mode"`
	AttachmentsPurged int    `json:"attachments_purged"`
	RedactedAt        int64  `json:"redacted_at"`
}
