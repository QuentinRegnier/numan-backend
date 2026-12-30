package message_service

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/QuentinRegnier/numan-backend/server/internal/worker"
)

// ############################################################################
// # SERVICE : CRÉATION D'UN MESSAGE
// ############################################################################

// CreateSystemMessageAsync publie un message système en arrière-plan (goroutine détachée)
// sans bloquer la requête HTTP appelante. Si input.PreGeneratedMessageID > 0, cet ID est utilisé.
func CreateSystemMessageAsync(ctx context.Context, senderID int64, conversationID int64, input message_models.CreateMessageInput) {
	bgCtx := numan_log.DetachContext(ctx)
	go func() {
		if _, err := CreateMessage(bgCtx, senderID, conversationID, input, true); err != nil {
			numan_log.Warn(bgCtx).Err(err).ConversationID(conversationID).Msg("system_message_async_create_failed")
		}
	}()
}

// CreateSystemMessageAsyncPreloaded évite de relire le membre expéditeur et évite le double TouchInboxActivity
// lorsque l'appelant (ex: BanMember) l'a déjà effectué.
func CreateSystemMessageAsyncPreloaded(ctx context.Context, senderID int64, conversationID int64, input message_models.CreateMessageInput, preloadedSender member_models.MemberPayload) {
	CreateSystemMessagePreloadedWithConvType(ctx, senderID, conversationID, input, preloadedSender, nil, nil, true)
}

// CreateSystemMessagePreloadedWithConvType publie un message système en arrière-plan en réutilisant
// les données déjà chargées par l'appelant (membre expéditeur, conversation et identité expéditeur)
// afin d'éliminer toute relecture L1/L2/L3 redondante.
func CreateSystemMessagePreloadedWithConvType(
	ctx context.Context,
	senderID int64,
	conversationID int64,
	input message_models.CreateMessageInput,
	preloadedSender member_models.MemberPayload,
	preloadedConv *conversation_models.ConversationPayload,
	preloadedIdentity *cache_service.UserIdentity,
	skipTouchInboxActivity bool,
) {
	bgCtx := numan_log.DetachContext(ctx)
	var convCopy conversation_models.ConversationPayload
	var convPtr *conversation_models.ConversationPayload
	if preloadedConv != nil && preloadedConv.ID != 0 {
		convCopy = *preloadedConv
		convPtr = &convCopy
	}
	var idCopy cache_service.UserIdentity
	var idPtr *cache_service.UserIdentity
	if preloadedIdentity != nil && (preloadedIdentity.ID != 0 || preloadedIdentity.Username != "") {
		idCopy = *preloadedIdentity
		idPtr = &idCopy
	}
	go func() {
		if _, err := createMessageInternal(bgCtx, senderID, conversationID, input, true, preloadedSender, convPtr, idPtr, skipTouchInboxActivity); err != nil {
			numan_log.Warn(bgCtx).Err(err).ConversationID(conversationID).Msg("system_message_async_create_failed")
		}
	}()
}

// CreateSystemMessagesBatchAsync publie un lot de messages système dans une même conversation
// en une seule passe Speed Cache (O(1) fan-out au lieu de K×N) et un seul EnqueueDBBatch.
func CreateSystemMessagesBatchAsync(
	ctx context.Context,
	senderID int64,
	conversationID int64,
	inputs []message_models.CreateMessageInput,
	preloadedSender member_models.MemberPayload,
	preloadedConv *conversation_models.ConversationPayload,
	preloadedIdentity *cache_service.UserIdentity,
) {
	if len(inputs) == 0 {
		return
	}
	if len(inputs) == 1 {
		CreateSystemMessagePreloadedWithConvType(ctx, senderID, conversationID, inputs[0], preloadedSender, preloadedConv, preloadedIdentity, true)
		return
	}
	bgCtx := numan_log.DetachContext(ctx)
	inputsCopy := make([]message_models.CreateMessageInput, len(inputs))
	copy(inputsCopy, inputs)
	var convCopy conversation_models.ConversationPayload
	var convPtr *conversation_models.ConversationPayload
	if preloadedConv != nil && preloadedConv.ID != 0 {
		convCopy = *preloadedConv
		convPtr = &convCopy
	}
	var idCopy cache_service.UserIdentity
	var idPtr *cache_service.UserIdentity
	if preloadedIdentity != nil && (preloadedIdentity.ID != 0 || preloadedIdentity.Username != "") {
		idCopy = *preloadedIdentity
		idPtr = &idCopy
	}

	go func() {
		if err := createSystemMessagesBatchInternal(bgCtx, senderID, conversationID, inputsCopy, preloadedSender, convPtr, idPtr); err != nil {
			numan_log.Warn(bgCtx).Err(err).ConversationID(conversationID).Msg("system_messages_batch_async_create_failed")
		}
	}()
}

func createSystemMessagesBatchInternal(
	ctx context.Context,
	senderID int64,
	conversationID int64,
	inputs []message_models.CreateMessageInput,
	preloadedSender member_models.MemberPayload,
	preloadedConv *conversation_models.ConversationPayload,
	preloadedIdentity *cache_service.UserIdentity,
) error {
	if senderID <= 0 || conversationID <= 0 || len(inputs) == 0 {
		return nil
	}

	senderMember := preloadedSender
	if senderMember.ID == 0 {
		var errSec error
		senderMember, errSec = security_service.LeftMember(ctx, conversationID, senderID)
		if errSec != nil {
			return errSec
		}
	}
	if senderMember.Role < variables.MemberRoleNormal {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : Vous êtes banni ou vous ne faites plus partie de cette conversation.", nil)
	}

	var conv conversation_models.ConversationPayload
	if preloadedConv != nil && preloadedConv.ID != 0 {
		conv = *preloadedConv
	} else if c, errC := object_cache_service.GetConversationFromObjectCache(ctx, conversationID); errC == nil && c.ID != 0 {
		conv = c
	} else if c, errM := mongo.MongoGetConversation(ctx, conversationID); errM == nil && c.ID != 0 {
		conv = c
		_ = object_cache_service.SetConversationInObjectCache(ctx, conv)
	} else {
		cPg, errPg := postgres.FuncGetConversation(ctx, conversationID)
		if errPg != nil {
			return errPg
		}
		if cPg.ID == 0 {
			return numan_error.NewNotFound(numan_error.CodeNotFound, "La conversation ciblée est introuvable.", nil)
		}
		conv = cPg
		_ = object_cache_service.SetConversationInObjectCache(ctx, conv)
	}

	nowMs := domain.NowMillis()
	payloads := make([]message_models.MessagePayload, 0, len(inputs))
	enqueueItems := make([]redis.EnqueueItem, 0, len(inputs))
	for i := range inputs {
		inp := inputs[i]
		if inp.ConversationID == 0 {
			inp.ConversationID = conversationID
		}
		if err := inp.Validate(); err != nil {
			return err
		}
		msgID := inp.PreGeneratedMessageID
		if msgID <= 0 {
			msgID = pkg.GenerateID()
		}
		atts := inp.Attachments
		if atts == nil {
			atts = make(map[string]any)
		}
		mp := message_models.MessagePayload{
			ID:                msgID,
			ConversationID:    conversationID,
			SenderID:          senderID,
			MessageType:       inp.MessageType,
			Visibility:        true,
			Content:           pkg.CleanStr(inp.Content),
			Attachments:       atts,
			AllowNewReactions: variables.ShouldAllowNewReactions(inp.MessageType),
			CreatedAt:         nowMs,
			UpdatedAt:         nowMs,
		}
		if err := mp.Validate(); err != nil {
			return err
		}
		payloads = append(payloads, mp)
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           msgID,
			PartitionKey: conversationID,
			Entity:       redis.EntityMessage,
			Action:       redis.ActionCreate,
			Data:         mp,
			Target:       redis.TargetAll,
		})
	}
	if errSet := object_cache_service.SetMessagesInObjectCacheBatch(ctx, payloads); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionCreate).Msg("message_object_cache_batch_set_failed")
	}

	lastMsgID := payloads[len(payloads)-1].ID
	isPublicCommSystem := conv.Type == variables.ConversationTypeCommunityPub
	if isPublicCommSystem {
		for i := range payloads {
			if payloads[i].MessageType != variables.MessageTypeSystem {
				isPublicCommSystem = false
				break
			}
		}
	}

	var recipientUserIDsList []int64
	if isPublicCommSystem {
		// NL-1 (Mode Twitch) : trace publique immédiate (L1/L2/L3 + WS salon) en O(1),
		// sans fan-out UserInbox / UnreadCount / ConvMembers sur les N membres passifs.
		msgIDs := make([]int64, len(payloads))
		for i := range payloads {
			msgIDs[i] = payloads[i].ID
		}
		_ = cache_service.UpdatePublicCommunitySystemMessageMetaO1(ctx, &conv, msgIDs, nowMs)
	} else {
		var errSpeed error
		recipientUserIDsList, errSpeed = cache_service.ProcessNewMessagesBatchInSpeedCache(ctx, lastMsgID, len(payloads), conversationID, senderID, &conv)
		if errSpeed != nil {
			numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).MessageID(lastMsgID).ConversationID(conversationID).Action(numan_log.ActionFanOut).Msg("message_speed_cache_update_failed")
		}
	}

	var senderIdent cache_service.UserIdentity
	var hasIdent bool
	if preloadedIdentity != nil && (preloadedIdentity.ID != 0 || preloadedIdentity.Username != "") {
		senderIdent = *preloadedIdentity
		hasIdent = true
	} else {
		idents, flags := cache_service.GetUsersIdentitySlice(ctx, []int64{senderID})
		if len(flags) == 1 && flags[0] {
			senderIdent = idents[0]
			hasIdent = true
		}
	}

	isCommunity := conv.Type == variables.ConversationTypeCommunityPriv || conv.Type == variables.ConversationTypeCommunityPub
	for i := range payloads {
		view := message_models.MessageView{MessagePayload: payloads[i]}
		if hasIdent {
			view.SenderUsername = senderIdent.Username
			if isCommunity {
				view.SenderAvatarCommunityID = senderIdent.ProfilePictureID
			} else if senderIdent.ProfilePictureID > 0 {
				if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, senderIdent.ProfilePictureID, senderID, 0, senderID); errMedia == nil {
					view.SenderAvatar = mediaView
				}
			}
		}
		if isCommunity {
			if errDist := realtime_service.DistributeToCommunity(ctx, variables.NotificationMessageCreated, view, conversationID); errDist != nil {
				numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).MessageID(payloads[i].ID).Msg("message_community_ws_distribute_failed")
			}
		} else {
			wsRecipients := appendSenderForLiveSync(recipientUserIDsList, senderID)
			if errDist := realtime_service.DistributeToUsers(ctx, variables.NotificationMessageCreated, view, wsRecipients); errDist != nil {
				numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).MessageID(payloads[i].ID).Msg("message_users_ws_distribute_failed")
			}
		}
		if !isPublicCommSystem {
			worker.RegisterUnreadBatch(conversationID, recipientUserIDsList)
		}
	}

	return redis.EnqueueDBBatch(ctx, enqueueItems)
}

// CreateMessage construit le message, vérifie les droits d'écriture, active les
// médias orphelins, distribue l'événement en WebSocket et en Push FCM.
func CreateMessage(ctx context.Context, senderID int64, conversationID int64, input message_models.CreateMessageInput, isInternalCall bool) (message_models.CreateMessageOutput, error) {
	return createMessageInternal(ctx, senderID, conversationID, input, isInternalCall, member_models.MemberPayload{}, nil, nil, false)
}

func createMessageInternal(
	ctx context.Context,
	senderID int64,
	conversationID int64,
	input message_models.CreateMessageInput,
	isInternalCall bool,
	preloadedSender member_models.MemberPayload,
	preloadedConv *conversation_models.ConversationPayload,
	preloadedIdentity *cache_service.UserIdentity,
	skipTouchInboxActivity bool,
) (message_models.CreateMessageOutput, error) {
	if senderID <= 0 {
		return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'expéditeur est invalide.", nil)
	}
	if conversationID <= 0 {
		return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de conversation est invalide.", nil)
	}

	// ── ÉTAPE 1 : SÉCURITÉ SUR LES TYPES DE MESSAGES (ANTI-USURPATION) ──────

	if !isInternalCall {
		switch input.MessageType {
		case variables.MessageTypeText, variables.MessageTypeMedia, variables.MessageTypeGIF, variables.MessageTypeSurvey, variables.MessageTypeWidget:
			// Validés pour une entrée utilisateur
		case variables.MessageTypeVoice, variables.MessageTypeVideo:
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les messages vocaux et vidéos ne sont pas encore supportés par cette version.", nil)
		case variables.MessageTypePost, variables.MessageTypeInvite, variables.MessageTypeLink, variables.MessageTypeSystem:
			return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'avez pas l'autorisation d'émettre directement ce type de message système.", nil)
		default:
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de message inconnu.", nil)
		}
	} else if input.ConversationID == 0 {
		input.ConversationID = conversationID
	}

	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return message_models.CreateMessageOutput{}, err
	}

	// ── ÉTAPE 2 & 3 : PIPELINE L1 MEMBRE + CONVERSATION (1 RTT) & FALLBACKS ─

	var (
		senderMemberPayload member_models.MemberPayload
		memberOK            bool
		conversationPayload conversation_models.ConversationPayload
		convOK              bool
	)
	if preloadedSender.ID != 0 {
		senderMemberPayload = preloadedSender
		memberOK = true
		if preloadedConv != nil && preloadedConv.ID != 0 {
			conversationPayload = *preloadedConv
			convOK = true
		} else if conv, errConv := object_cache_service.GetConversationFromObjectCache(ctx, conversationID); errConv == nil && conv.ID != 0 {
			conversationPayload = conv
			convOK = true
		}
	} else if preloadedConv != nil && preloadedConv.ID != 0 {
		conversationPayload = *preloadedConv
		convOK = true
		if mem, errMem := object_cache_service.GetMemberFromObjectCache(ctx, conversationID, senderID); errMem == nil && mem.ID != 0 {
			senderMemberPayload = mem
			memberOK = true
		}
	} else {
		senderMemberPayload, memberOK, conversationPayload, convOK = object_cache_service.GetMemberAndConversationL1(ctx, conversationID, senderID)
	}

	if !memberOK {
		var errSecurity error
		senderMemberPayload, errSecurity = security_service.LeftMember(ctx, conversationID, senderID)
		if errSecurity != nil {
			// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
			return message_models.CreateMessageOutput{}, errSecurity
		}
	} else if senderMemberPayload.Role < variables.MemberRoleNormal {
		return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : Vous êtes banni ou vous ne faites plus partie de cette conversation.", nil)
	}

	// Le Videur Intraitable : Vérification des restrictions de parole (Mute)
	currentTimeMs := domain.NowMillis()
	if senderMemberPayload.Settings.RestrictedUntil > currentTimeMs {
		return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous êtes actuellement restreint et ne pouvez pas parler dans ce groupe.", nil)
	}

	// Lazy Evaluation : Si le mute est expiré mais toujours présent en BDD, on guérit le membre à la volée.
	if senderMemberPayload.Settings.RestrictedUntil > 0 && senderMemberPayload.Settings.RestrictedUntil <= currentTimeMs {
		senderMemberPayload.Settings.RestrictedUntil = 0
		senderMemberPayload.UpdatedAt = currentTimeMs

		compositeMemberID := fmt.Sprintf("%d:%d", conversationID, senderID)
		var liteMemberRequest lite_models.MemberLiteRequest
		if errMem := redis.ConvMembers.GetObject(ctx, compositeMemberID, &liteMemberRequest); errMem == nil {
			liteMemberRequest.Settings.RestrictedUntil = 0
			if errSet := redis.ConvMembers.SetObject(ctx, compositeMemberID, liteMemberRequest); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionUpdate).Msg("member_auto_unmute_cache_update_failed")
			}
		}

		if errUnmuteQueue := redis.EnqueueDB(ctx, senderMemberPayload.ID, conversationID, redis.EntityMembers, redis.ActionUpdate, senderMemberPayload, redis.TargetAll); errUnmuteQueue != nil {
			numan_log.Error(ctx).Err(errUnmuteQueue).Dep(numan_log.DepRedis).Entity(string(redis.EntityMembers), senderMemberPayload.ID).Action(numan_log.ActionUpdate).ConversationID(conversationID).Msg("member_auto_unmute_enqueue_failed")
		}
		if errUnmuteBroadcast := realtime_service.BroadcastToConversation(context.Background(), conversationID, "member.unmuted", senderMemberPayload); errUnmuteBroadcast != nil {
			numan_log.Warn(ctx).Err(errUnmuteBroadcast).Dep(numan_log.DepWebSocket).ConversationID(conversationID).Msg("member_unmuted_ws_broadcast_failed")
		}
	}

	if !convOK {
		var errMongo error
		conversationPayload, errMongo = mongo.MongoGetConversation(ctx, conversationID)

		if errMongo != nil || conversationPayload.ID == 0 {
			var errPg error
			conversationPayload, errPg = postgres.FuncGetConversation(ctx, conversationID)
			if errPg != nil {
				// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
				return message_models.CreateMessageOutput{}, errPg
			}
			if conversationPayload.ID == 0 {
				return message_models.CreateMessageOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "La conversation ciblée est introuvable.", nil)
			}

			// PROMOTION L3 -> L2 (Asynchrone via Worker)
			go func(c conversation_models.ConversationPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSync := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionSync).Msg("conversation_mongo_rehydrate_enqueue_failed")
				}
			}(conversationPayload)
		}

		// PROMOTION L3/L2 -> L1
		if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSetConv != nil {
			numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("conversation_cache_rehydrate_failed")
		}
	}

	// Application des Permissions (Groups & Communities)
	if input.MessageType == variables.MessageTypeSurvey && (conversationPayload.Type < variables.ConversationTypeGroup || !conversationPayload.Settings.SendSurveyPermission) {
		return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Les sondages sont désactivés ou non supportés dans cette conversation.", nil)
	}

	if input.MessageType == variables.MessageTypeWidget {
		// Règle A : La conversation doit être une communauté publique (Type 3)
		if conversationPayload.Type != variables.ConversationTypeCommunityPub {
			return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Les messages widgets ne sont autorisés que dans les communautés publiques.", nil)
		}

		// Règle B : L'expéditeur doit être administrateur ou propriétaire (Role >= 1)
		if senderMemberPayload.Role < variables.MemberRoleAdmin {
			return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs peuvent envoyer des messages widgets.", nil)
		}
	}

	if !isInternalCall && conversationPayload.Type > variables.ConversationTypeDirect {

		// 1 : Seuls les Admins peuvent écrire.
		if conversationPayload.Settings.WritePermission == 1 && senderMemberPayload.Role == variables.MemberRoleNormal {
			return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs peuvent envoyer des messages dans ce canal.", nil)
		}

		// 2 : Les membres ne peuvent que répondre aux Threads.
		if conversationPayload.Settings.WritePermission == 2 && senderMemberPayload.Role == variables.MemberRoleNormal {
			if input.ThreadParentID == 0 {
				return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Dans cette communauté, vous ne pouvez que répondre aux annonces existantes.", nil)
			}
		}

		if input.MessageType == variables.MessageTypeMedia && !conversationPayload.Settings.SendMediaPermission && senderMemberPayload.Role == variables.MemberRoleNormal {
			return message_models.CreateMessageOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'êtes pas autorisé à envoyer des médias dans ce groupe.", nil)
		}
	}

	// ── ÉTAPE 4 : ACTIVATION DU MÉDIA (OUT-OF-BAND) ET NETTOYAGE ────────────

	messageAttachments := input.Attachments
	if messageAttachments == nil {
		messageAttachments = make(map[string]any)
	}

	var messageMediaIAScore float64
	if input.MessageType == variables.MessageTypeWidget {
		rawWidget, hasWidget := messageAttachments["widget"]
		if !hasWidget || rawWidget == nil {
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le widget est manquant dans les pièces jointes.", nil)
		}

		widgetPayload, errParse := message_models.ParseWidgetPayload(rawWidget)
		if errParse != nil {
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload du widget est invalide.", errParse)
		}

		widgetPayload.Type = strings.TrimSpace(widgetPayload.Type)
		if !slices.Contains(variables.AllowedWidgetTypes, widgetPayload.Type) {
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de widget non supporté.", nil)
		}

		// Assainissement des chaînes fournies par l'utilisateur
		widgetPayload.Title = pkg.CleanStr(widgetPayload.Title)
		widgetPayload.Description = pkg.CleanStr(widgetPayload.Description)
		widgetPayload.Action.Label = pkg.CleanStr(widgetPayload.Action.Label)
		widgetPayload.Action.URL = pkg.CleanStr(widgetPayload.Action.URL)
		widgetPayload.Visuals.Style = pkg.CleanStr(widgetPayload.Visuals.Style)
		widgetPayload.Visuals.Icon = pkg.CleanStr(widgetPayload.Visuals.Icon)

		// Activation facultative du média de couverture
		if widgetPayload.Visuals.CoverMediaID > 0 {
			if errActivation := media_service.ActivateMediaBatch(ctx, []int64{widgetPayload.Visuals.CoverMediaID}, senderID); errActivation != nil {
				// Error already wrapped by media_service.ActivateMediaBatch; propagate it without wrapping again.
				return message_models.CreateMessageOutput{}, errActivation
			}
		}

		// Réécriture des données assainies dans les pièces jointes
		messageAttachments["widget"] = message_models.WidgetPayloadToMap(widgetPayload)

		input.Content = pkg.CleanStr(input.Content)
	} else if input.MessageType == variables.MessageTypeMedia {
		rawMediaID, hasMediaID := messageAttachments["media_id"]
		if !hasMediaID {
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant du média est manquant dans les pièces jointes.", nil)
		}

		var uploadedMediaID int64
		switch v := rawMediaID.(type) {
		case float64:
			uploadedMediaID = int64(v)
		case int64:
			uploadedMediaID = v
		}

		if uploadedMediaID > 0 {
			mediaIAScore, errActivation := media_service.ActivateMediaForMessage(ctx, uploadedMediaID, senderID)
			if errActivation != nil {
				// Error already wrapped by media_service.ActivateMediaForMessage; propagate it without wrapping again.
				return message_models.CreateMessageOutput{}, errActivation
			}
			messageMediaIAScore = mediaIAScore
		} else {
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant du média est invalide.", nil)
		}

		// Si le client Flutter a transmis directement ia_score dans attachments, on retient le max
		if rawIAScore, hasIA := messageAttachments["ia_score"].(float64); hasIA {
			messageMediaIAScore = moderation_service.AggregateMaxIAScore(messageMediaIAScore, rawIAScore)
		}
		if messageMediaIAScore > 0 {
			messageAttachments["ia_score"] = messageMediaIAScore
		}
		input.Content = pkg.CleanStr(input.Content)
	} else {
		input.Content = pkg.CleanStr(input.Content)
		if input.Content == "" && input.MessageType == variables.MessageTypeText {
			return message_models.CreateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un message texte ne peut pas être vide.", nil)
		}
	}

	// Extraction O(N) des mentions d'utilisateurs (@{ID}) validées.
	var validatedMentionUserIDs []int64
	if input.Content != "" {
		validatedMentionUserIDs = pkg.ExtractMentions(input.Content)
	}

	// ── ÉTAPE 5 : PRÉPARATION DU PAYLOAD ET CACHE IMMÉDIAT (L1) ─────────────
	var newMessageID int64
	if isInternalCall && input.PreGeneratedMessageID > 0 {
		newMessageID = input.PreGeneratedMessageID
	} else {
		newMessageID = pkg.GenerateID()
	}
	currentTimestamp := domain.NowTime()

	// Si le message comporte une image (MessageTypeMedia), évaluation combinée (P_ia, T_auteur)
	// pour émettre un signalement automatique Robot si le seuil de risque est dépassé.
	var cachedSenderLite lite_models.UserLiteRequest
	var hasSenderLite bool
	if input.MessageType == variables.MessageTypeMedia && messageMediaIAScore > 0 {
		senderTrustScore := variables.TrustScoreInitial
		if senderLite, errLite := cache_service.GetUserLite(ctx, senderID); errLite == nil {
			cachedSenderLite = senderLite
			hasSenderLite = true
			if senderLite.TrustScore > 0 {
				senderTrustScore = senderLite.TrustScore
			}
		}
		_, _, _ = moderation_service.EvaluateAndTriggerAutoReport(
			ctx, senderID, senderTrustScore, variables.ReportTargetMessage, newMessageID, messageMediaIAScore,
		)
	}

	allowNewReactions := true
	if !variables.ShouldAllowNewReactions(input.MessageType) {
		allowNewReactions = false
	}

	messagePayload := message_models.MessagePayload{
		ID:                newMessageID,
		ConversationID:    conversationID,
		SenderID:          senderID,
		MessageType:       input.MessageType,
		Visibility:        true,
		Content:           input.Content,
		Attachments:       messageAttachments,
		AllowNewReactions: allowNewReactions,
		CreatedAt:         domain.TimeToMillis(currentTimestamp),
		UpdatedAt:         domain.TimeToMillis(currentTimestamp),
	}

	if err := messagePayload.Validate(); err != nil {
		// Error already wrapped by messagePayload.Validate; propagate it without wrapping again.
		return message_models.CreateMessageOutput{}, err
	}

	if errSetMsg := object_cache_service.SetMessageInObjectCache(ctx, messagePayload); errSetMsg != nil {
		numan_log.Warn(ctx).Err(errSetMsg).Dep(numan_log.DepRedis).MessageID(newMessageID).ConversationID(conversationID).Action(numan_log.ActionCreate).Msg("message_object_cache_set_failed")
	}

	isPublicCommSystem := conversationPayload.Type == variables.ConversationTypeCommunityPub && messagePayload.MessageType == variables.MessageTypeSystem
	var recipientUserIDsList []int64
	if isPublicCommSystem {
		// NL-1 (Mode Twitch) : trace publique immédiate (L1/L2/L3 + WS salon) en O(1),
		// sans fan-out UserInbox / UnreadCount / ConvMembers sur les N membres passifs.
		singleMsgID := [1]int64{newMessageID}
		_ = cache_service.UpdatePublicCommunitySystemMessageMetaO1(ctx, &conversationPayload, singleMsgID[:], messagePayload.CreatedAt)
	} else {
		// Cette fonction met à jour les non-lus, remonte la conversation dans les Inboxes de tous les participants,
		// et retourne la liste des destinataires valides pour l'envoi WS et Push.
		var errSpeed error
		recipientUserIDsList, errSpeed = cache_service.ProcessNewMessageInSpeedCacheWithConv(ctx, newMessageID, conversationID, senderID, &conversationPayload)
		if errSpeed != nil {
			numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).MessageID(newMessageID).ConversationID(conversationID).Action(numan_log.ActionFanOut).Msg("message_speed_cache_update_failed")
		}
	}

	// ── ÉTAPE 6 : DISTRIBUTION TEMPS RÉEL (WEBSOCKETS) ──────────────────────

	messageViewDto := message_models.MessageView{
		MessagePayload: messagePayload,
	}

	var (
		senderUsername  string
		senderAvatarID  int64
		hasSenderHeader bool
	)
	if hasSenderLite {
		senderUsername = cachedSenderLite.Username
		senderAvatarID = cachedSenderLite.ProfilePictureID
		hasSenderHeader = true
	} else if preloadedIdentity != nil && (preloadedIdentity.ID != 0 || preloadedIdentity.Username != "") {
		senderUsername = preloadedIdentity.Username
		senderAvatarID = preloadedIdentity.ProfilePictureID
		hasSenderHeader = true
	} else {
		var singleID [1]int64
		singleID[0] = senderID
		if idents, okFlags := cache_service.GetUsersIdentitySlice(ctx, singleID[:]); len(okFlags) == 1 && okFlags[0] {
			senderUsername = idents[0].Username
			senderAvatarID = idents[0].ProfilePictureID
			hasSenderHeader = true
		}
	}
	if hasSenderHeader {
		messageViewDto.SenderUsername = senderUsername

		if conversationPayload.Type == variables.ConversationTypeCommunityPriv || conversationPayload.Type == variables.ConversationTypeCommunityPub {
			messageViewDto.SenderAvatarCommunityID = senderAvatarID // Mode Twitch sans signatures pour scaler
		} else if senderAvatarID > 0 {
			if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, senderAvatarID, senderID, 0, senderID); errMedia == nil {
				messageViewDto.SenderAvatar = mediaView
			}
		}
	}

	if conversationPayload.Type == variables.ConversationTypeCommunityPriv || conversationPayload.Type == variables.ConversationTypeCommunityPub {
		if errDist := realtime_service.DistributeToCommunity(ctx, variables.NotificationMessageCreated, messageViewDto, conversationID); errDist != nil {
			numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).MessageID(newMessageID).Msg("message_community_ws_distribute_failed")
		}
	} else {
		wsRecipients := appendSenderForLiveSync(recipientUserIDsList, senderID)
		if errDist := realtime_service.DistributeToUsers(ctx, variables.NotificationMessageCreated, messageViewDto, wsRecipients); errDist != nil {
			numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).MessageID(newMessageID).Msg("message_users_ws_distribute_failed")
		}
	}

	// ── ÉTAPE 7 : DÉLÉGATION FCM (PUSH NOTIFICATIONS) ET WORKERS ────────────

	if !isPublicCommSystem {
		dispatchPushNotifications(messageViewDto, recipientUserIDsList, validatedMentionUserIDs)

		// Envoi des instructions d'incrémentations au compteur asynchrone pour ne pas ralentir le serveur HTTP.
		worker.RegisterUnreadBatch(conversationID, recipientUserIDsList)
	}

	errQueue := redis.EnqueueDB(ctx, newMessageID, conversationID, redis.EntityMessage, redis.ActionCreate, messagePayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return message_models.CreateMessageOutput{}, errQueue
	}
	if !isInternalCall {
		compliance_service.RecordLCENEvent(ctx, senderID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityMessage, newMessageID)
	}

	// ── ÉTAPE 7B : TÉLÉMÉTRIE RECOMMANDATION COMMUNAUTÉS PUBLIQUES (NON-BLOQUANT)
	if !isInternalCall && conversationPayload.Type == variables.ConversationTypeCommunityPub {
		if errTelemetry := cache_service.RecordCommunityMessageActivity(ctx, conversationID, senderID); errTelemetry != nil {
			numan_log.Warn(ctx).Err(errTelemetry).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("community_message_activity_telemetry_failed")
		}
	}

	// ── ÉTAPE 8 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────

	var latestActivityTimestampMs int64
	if !skipTouchInboxActivity {
		latestActivityTimestampMs = cache_service.TouchInboxActivity(ctx, senderID)
	}

	return message_models.CreateMessageOutput{
		MessageID:     newMessageID,
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}

// appendSenderForLiveSync inclut l'expéditeur dans la liste des destinataires WebSocket
// (afin de synchroniser ses autres appareils connectés) sans modifier recipientUserIDsList
// qui reste strictement réservée aux compteurs non-lus et aux notifications push FCM.
func appendSenderForLiveSync(recipients []int64, senderID int64) []int64 {
	if senderID <= 0 {
		return recipients
	}
	for _, id := range recipients {
		if id == senderID {
			return recipients
		}
	}
	out := make([]int64, len(recipients)+1)
	copy(out, recipients)
	out[len(recipients)] = senderID
	return out
}
