package ws_handlers

import (
	"context"
	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
)

// =========================================================================
// CAS A : VIEWPORT SYNC (INBOX / LISTE)
// =========================================================================

// HandleSyncPresence traite la demande de synchronisation de présence (Cas A)
func HandleSyncPresence(ctx context.Context, rawPayload []byte) (any, error) {
	var input sync_models.SyncPresenceInput

	if err := json.Unmarshal(rawPayload, &input); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", err)
	}

	if err := input.Validate(); err != nil {
		// Error already wrapped by SyncPresenceInput.Validate; propagate it without wrapping again.
		return nil, err
	}

	presenceMap, err := cache_service.AreUsersOnline(ctx, input)
	if err != nil {
		// Error already wrapped by cache_service.AreUsersOnline; propagate it without wrapping again.
		return nil, err
	}

	return presenceMap, nil
}

// =========================================================================
// CAS B : FOCUS CONVERSATION (INSTANTANÉITÉ EN DM / GROUPE ACTIF)
// =========================================================================

// HandleFocusConversation gère l'arrivée/départ d'un utilisateur sur un écran de chat actif (Cas B).
// Diffuse instantanément "user.presence" aux seuls participants de cette conversation.
func HandleFocusConversation(ctx context.Context, callerID int64, rawPayload []byte) error {
	var input sync_models.FocusConversationInput

	if err := json.Unmarshal(rawPayload, &input); err != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", err)
	}

	if err := input.Validate(); err != nil {
		// Error already wrapped by FocusConversationInput.Validate; propagate it without wrapping again.
		return err
	}

	// 1. SÉCURITÉ ZERO-TRUST : On vérifie que l'utilisateur est bien membre de la conversation
	mem, err := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if err != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return err
	}
	if mem.Role < 0 {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé.", nil)
	}

	// 2. Événement diffusé en direct aux membres de la conversation
	// Si input.Active == true, on prévient User A que User B vient d'ouvrir le chat (online immédiat)
	// Si input.Active == false, on prévient User A que User B n'a plus les yeux sur la discussion
	broadcastPayload := map[string]any{
		"conversation_id": input.ConversationID,
		"user_id":         callerID,
		"is_online":       input.Active,
	}

	// Error already wrapped by realtime_service.BroadcastToConversation; propagate it without wrapping again.
	return realtime_service.BroadcastToConversation(ctx, input.ConversationID, "user.presence", broadcastPayload)
}
