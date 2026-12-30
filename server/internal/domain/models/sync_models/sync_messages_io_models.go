package sync_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

const (
	SyncMessagesDefaultLimit = 50
	SyncMessagesMaxLimit     = 100
)

// SyncMessageCursor représente un curseur de pagination déterministe par valeur (NL-11 : zéro pointeur manuel).
// Le couple (TimestampMs, MessageID) garantit l'absence de doublons et de sauts même lorsque
// plusieurs messages partagent la même milliseconde ou arrivent pendant la pagination.
type SyncMessageCursor struct {
	TimestampMs int64 `json:"timestamp_ms"`
	MessageID   int64 `json:"message_id"`
	Valid       bool  `json:"valid"`
}

// SyncMessagesInput valide la requête POST entrante pour la synchronisation paginée des messages.
type SyncMessagesInput struct {
	ConversationID int64             `json:"conversation_id" binding:"required"`
	SinceMs        int64             `json:"since_ms" binding:"min=0"`
	Limit          int               `json:"limit" binding:"omitempty,min=1,max=100"`
	Cursor         SyncMessageCursor `json:"cursor"`
}

// Validate vérifie la validité de l'identifiant de conversation, du timestamp, de la limite et du curseur composé.
func (p *SyncMessagesInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de synchronisation des messages est nul.", nil)
	}
	if p.ConversationID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de conversation est invalide.", nil)
	}
	if p.SinceMs < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le timestamp since_ms ne peut pas être négatif.", nil)
	}
	if p.Limit < 0 || p.Limit > SyncMessagesMaxLimit {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite de synchronisation doit être comprise entre 1 et 100.", nil)
	}
	if p.Cursor.Valid && (p.Cursor.TimestampMs < 0 || p.Cursor.MessageID <= 0) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le curseur de pagination des messages est invalide.", nil)
	}
	return nil
}

// SyncMessagesOutput structure la réponse paginée déterministe (défaut 50, max 100, has_more + next_cursor).
type SyncMessagesOutput struct {
	Messages   []message_models.MessageView `json:"messages"`
	HasMore    bool                         `json:"has_more"`
	NextCursor SyncMessageCursor            `json:"next_cursor"`
}
