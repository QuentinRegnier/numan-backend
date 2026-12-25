package media_service

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : GÉNÉRATION D'URL SIGNÉE POUR LE CLIENT
// ############################################################################

// GetSignedURLForClient vérifie les droits d'accès en temps réel (Zero-Trust)
// et génère l'URL de capacité opaque signée pour le client mobile ou web.
func GetSignedURLForClient(ctx context.Context, readerID int64, input media_models.SignMediaInput) (media_models.SignMediaOutput, error) {

	// ── ÉTAPE 0 : VALIDATION DU PAYLOAD & ANTI-AMBIGUÏTÉ DU CONTEXTE ────────
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return media_models.SignMediaOutput{}, err
	}

	// ── ÉTAPE 1 : RÉCUPÉRATION DU MÉDIA (CASCADE L1 -> L2 -> L3) ────────────
	mediaPayload, errCascade := getMediaCascade(ctx, input.MediaID)
	if errCascade != nil {
		// Error already wrapped by getMediaCascade; propagate it without wrapping again.
		return media_models.SignMediaOutput{}, errCascade
	}

	// BOUCLIER QUARANTAINE : Même avec une autorisation sur le Post/Conversation,
	// un média en quarantaine (Visibility = 2) ne peut jamais être chargé par les clients.
	if mediaPayload.Visibility == variables.MediaVisibilityQuarantine {
		return media_models.SignMediaOutput{}, numan_error.NewForbidden(
			numan_error.CodeMediaUnderReview,
			"Cette image est actuellement en cours de vérification par un modérateur et ne peut pas être chargée.",
			nil,
		)
	}
	if mediaPayload.Visibility == variables.MediaVisibilityRejected {
		return media_models.SignMediaOutput{}, numan_error.NewForbidden(
			numan_error.CodeMediaRejected,
			"Cette image a été retirée suite à une décision de modération.",
			nil,
		)
	}
	if mediaPayload.Visibility != variables.MediaVisibilityPublic {
		return media_models.SignMediaOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou supprimé.", nil)
	}

	// ── ÉTAPE 2 : MATRICE DE SÉCURITÉ CONTEXTUELLE (ANTI-IDOR STRICT) ───────
	var validatedContextID int64
	validatedContextType := watermark_models.ContextTypeAvatar

	if input.PostID > 0 {
		// A. Cas d'une image attachée à une Publication (Post)
		postPayload, errSecurity := security_service.LeftPost(ctx, input.PostID, readerID)
		if errSecurity != nil {
			// Error already wrapped by security_service.LeftPost; propagate it without wrapping again.
			return media_models.SignMediaOutput{}, errSecurity
		}

		// Anti-Usurpation : Vérifier que le média demandé appartient réellement à ce post validé
		if !pkg.Exists(postPayload.MediaIDs, input.MediaID) {
			return media_models.SignMediaOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Ce média n'appartient pas à cette publication.", nil)
		}
		validatedContextType = watermark_models.ContextTypePost
		validatedContextID = input.PostID

	} else if input.ConversationID > 0 {
		// B. Cas d'une image échangée dans une Messagerie Privée (Conversation)
		memberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, readerID)
		if errSecurity != nil {
			// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
			return media_models.SignMediaOutput{}, errSecurity
		}
		if memberPayload.Role < 0 {
			return media_models.SignMediaOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'avez pas accès à cette conversation.", nil)
		}

		// Anti-IDOR : Vérifier que le média appartient bien à cette conversation (avatar ou message visible).
		belongs, errBelongs := verifyMediaBelongsToConversation(ctx, input.ConversationID, input.MessageID, input.MediaID, memberPayload.FrozenMessageID)
		if errBelongs != nil {
			return media_models.SignMediaOutput{}, errBelongs
		}
		if !belongs {
			return media_models.SignMediaOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Ce média n'appartient pas à cette conversation.", nil)
		}
		validatedContextType = watermark_models.ContextTypeConversation
		validatedContextID = input.ConversationID

	} else {
		// C. Cas d'un Avatar public (Ni Post, Ni Conversation)
		// Anti-IDOR : Vérifier que le média demandé est bien l'avatar de profil actif de son propriétaire.
		// Sans cette vérification, un attaquant pourrait signer n'importe quel média privé en omettant post_id/conversation_id.
		ownerLite, errOwner := cache_service.GetUserLite(ctx, mediaPayload.OwnerID)
		if errOwner != nil || ownerLite.ProfilePictureID != input.MediaID {
			return media_models.SignMediaOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Ce média n'est pas un avatar public autorisé.", nil)
		}
		validatedContextType = watermark_models.ContextTypeAvatar
		validatedContextID = 0
	}

	// ── ÉTAPE 3 : GÉNÉRATION DE LA CAPACITÉ CRYPTOGRAPHIQUE OPAQUE ──────────
	signedURL, errSign := generateWatermarkedURL(
		input.MediaID,
		mediaPayload.StoragePath,
		deriveMediaVersionOrETag(mediaPayload),
		mediaPayload.OwnerID,
		validatedContextType,
		validatedContextID,
		readerID,
	)
	if errSign != nil {
		return media_models.SignMediaOutput{}, errSign
	}

	return media_models.SignMediaOutput{
		MediaID: input.MediaID,
		URL:     signedURL,
	}, nil
}

// verifyMediaBelongsToConversation vérifie en cascade (L1 -> L2 -> L3) que mediaID est soit
// l'avatar d'une conversation active, soit référencé par un message visible de cette conversation
// dans la limite éventuelle de frozenMessageID.
func verifyMediaBelongsToConversation(ctx context.Context, conversationID, messageID, mediaID, frozenMessageID int64) (bool, error) {
	// 1. Vérifier si le média est l'avatar de la conversation (L1 -> L2 -> L3).
	conv, convFound := getConversationCascadeBestEffort(ctx, conversationID)
	if convFound {
		if conv.State == variables.ConversationStateArchived {
			return false, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable ou archivée.", nil)
		}
		if conv.AvatarID == mediaID {
			return true, nil
		}
	}

	// 2. Si message_id est explicitement fourni, vérification O(1) en cascade L1 -> L2 -> L3.
	if messageID > 0 {
		if frozenMessageID > 0 && messageID > frozenMessageID {
			return false, nil
		}
		msg, found := getMessageCascadeBestEffort(ctx, messageID)
		if !found || !msg.Visibility || msg.ConversationID != conversationID {
			return false, nil
		}
		return messageReferencesMedia(msg, mediaID), nil
	}

	// 3. Sans message_id : vérifier d'abord les messages récents en L1 (couvre le Write-Behind avant flush Postgres).
	if redis.IsReady() && redis.MessagesIndex != nil {
		maxScore := "+inf"
		if frozenMessageID > 0 {
			maxScore = strconv.FormatInt(frozenMessageID, 10)
		}
		if idStrs, errIdx := redis.MessagesIndex.ZRevRangeByScore(ctx, conversationID, maxScore, "-inf", 50); errIdx == nil {
			for _, msgID := range pkg.ParseInt64List(idStrs) {
				if msg, errMsg := object_cache_service.GetMessageFromObjectCache(ctx, msgID); errMsg == nil &&
					msg.Visibility && msg.ConversationID == conversationID && messageReferencesMedia(msg, mediaID) {
					return true, nil
				}
			}
		}
	}

	// 4. Fallback autoritaire L3 PostgreSQL (historique complet).
	ok, errPg := postgres.FuncConversationContainsMedia(ctx, conversationID, mediaID, frozenMessageID)
	if errPg != nil {
		return false, errPg
	}
	return ok, nil
}

func getConversationCascadeBestEffort(ctx context.Context, conversationID int64) (conversation_models.ConversationPayload, bool) {
	if conv, err := object_cache_service.GetConversationFromObjectCache(ctx, conversationID); err == nil && conv.ID != 0 {
		return conv, true
	}
	if conv, err := mongo.MongoGetConversation(ctx, conversationID); err == nil && conv.ID != 0 {
		return conv, true
	}
	if conv, err := postgres.FuncGetConversation(ctx, conversationID); err == nil && conv.ID != 0 {
		return conv, true
	}
	return conversation_models.ConversationPayload{}, false
}

func getMessageCascadeBestEffort(ctx context.Context, messageID int64) (message_models.MessagePayload, bool) {
	if msg, err := object_cache_service.GetMessageFromObjectCache(ctx, messageID); err == nil && msg.ID != 0 {
		return msg, true
	}
	if msgs, err := mongo.MongoLoadMessagesByIDs(ctx, []int64{messageID}); err == nil && len(msgs) > 0 {
		return msgs[0], true
	}
	if msgs, err := postgres.FuncLoadMessagesByIDs(ctx, []int64{messageID}); err == nil && len(msgs) > 0 {
		return msgs[0], true
	}
	return message_models.MessagePayload{}, false
}

func messageReferencesMedia(msg message_models.MessagePayload, mediaID int64) bool {
	if len(msg.Attachments) == 0 || mediaID <= 0 {
		return false
	}
	if raw, ok := msg.Attachments["media_id"]; ok {
		if id, ok := extractAttachmentInt64(raw); ok && id == mediaID {
			return true
		}
	}
	if rawVisuals, ok := msg.Attachments["visuals"]; ok {
		if visuals, ok := rawVisuals.(map[string]any); ok {
			if rawCover, ok := visuals["cover_media_id"]; ok {
				if id, ok := extractAttachmentInt64(rawCover); ok && id == mediaID {
					return true
				}
			}
		}
	}
	return false
}

func extractAttachmentInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case uint64:
		return int64(n), true
	case uint32:
		return int64(n), true
	case float64:
		return int64(n), float64(int64(n)) == n
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i, err == nil
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		i, err := strconv.ParseInt(s, 10, 64)
		return i, err == nil
	}
}
