package security_service

import (
	"context"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const convParticipantsReadinessKey = "conv_participants"

func isConvParticipantsReady(ctx context.Context) bool {
	if redis.SystemReadiness == nil || !redis.SystemReadiness.IsReady() || redis.ConvParticipants == nil || !redis.ConvParticipants.IsReady() {
		return false
	}
	v, err := redis.SystemReadiness.GetInt64(ctx, convParticipantsReadinessKey)
	return err == nil && v == 1
}

func memberLiteFromPayload(m member_models.MemberPayload) lite_models.MemberLiteRequest {
	return lite_models.MemberLiteRequest{
		ConversationID:    m.ConversationID,
		UserID:            m.UserID,
		Role:              m.Role,
		Settings:          service.ToMemberSettingsLite(m.Settings),
		UnreadCount:       m.UnreadCount,
		FrozenMessageID:   m.FrozenMessageID,
		LastReadMessageID: m.LastReadMessageID,
		JoinedAt:          m.JoinedAt,
	}
}

func healCoreMemberSpeedCache(ctx context.Context, m member_models.MemberPayload) {
	if m.ConversationID <= 0 || m.UserID <= 0 {
		return
	}
	if redis.ConvMembers != nil && redis.ConvMembers.IsReady() {
		key := strconv.FormatInt(m.ConversationID, 10) + ":" + strconv.FormatInt(m.UserID, 10)
		if errSet := redis.ConvMembers.SetObject(ctx, key, memberLiteFromPayload(m)); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(m.ConversationID).Action(numan_log.ActionHydrate).Msg("left_member_conv_members_heal_failed")
		}
	}
	if redis.ConvParticipants != nil && redis.ConvParticipants.IsReady() {
		if m.Role >= variables.MemberRoleNormal {
			if errSAdd := redis.ConvParticipants.SAdd(ctx, m.ConversationID, m.UserID); errSAdd != nil {
				numan_log.Warn(ctx).Err(errSAdd).Dep(numan_log.DepRedis).ConversationID(m.ConversationID).Action(numan_log.ActionHydrate).Msg("left_member_conv_participants_heal_failed")
			}
		} else {
			_ = redis.ConvParticipants.SRem(ctx, m.ConversationID, m.UserID)
		}
	}
}

// ############################################################################
// # SERVICE DE SÉCURITÉ : DROITS DE PARTICIPATION DU MEMBRE (NL-9)
// ############################################################################

// LeftMember vérifie que l'utilisateur fait partie de la conversation (role >= 0)
// et retourne son profil de membre complet (ConvParticipants -> Members L1 -> L2 Mongo -> L3 PG).
func LeftMember(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	m, _, err := leftMemberInternal(ctx, conversationID, userID, false, false, true)
	return m, err
}

// LeftMemberSkipL1 est identique à LeftMember mais saute la lecture L1 initiale lorsque
// l'appelant vient déjà de constater un cache miss L1 via MGET.
func LeftMemberSkipL1(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	m, _, err := leftMemberInternal(ctx, conversationID, userID, true, false, true)
	return m, err
}

// LeftMemberRoleCheck vérifie l'appartenance active et le rôle en suivant strictement la hiérarchie :
// ConvParticipants L1 Core -> ConvMembers L1 Core -> Members L1 -> Mongo L2 -> Postgres L3,
// avec réhydratation systématique de L1 (ConvMembers + ConvParticipants + Members) après fallback L2/L3.
func LeftMemberRoleCheck(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	m, _, err := leftMemberInternal(ctx, conversationID, userID, false, true, true)
	return m, err
}

// LeftMemberRoleCheckSkipL1 est identique à LeftMemberRoleCheck mais saute la lecture L1 initiale.
func LeftMemberRoleCheckSkipL1(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	m, _, err := leftMemberInternal(ctx, conversationID, userID, true, true, true)
	return m, err
}

// LeftMemberSkipL1NoHeal saute la lecture L1 déjà effectuée et diffère l'auto-guérison L1/L2
// (utile lorsque l'appelant va immédiatement muter et réécrire le membre).
func LeftMemberSkipL1NoHeal(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, bool, error) {
	return leftMemberInternal(ctx, conversationID, userID, true, false, false)
}

// GetMemberAnyRoleCascade charge un membre quel que soit son rôle (y compris Banni -2, Quitté -1, En attente -3)
// via Members L1 -> Mongo L2 -> Postgres L3, avec réhydratation L1. Indispensable pour les opérations
// comme le débannissement qui ne doivent jamais passer par LeftMember (qui rejette role < 0).
func GetMemberAnyRoleCascade(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	if cached, err := object_cache_service.GetMemberFromObjectCache(ctx, conversationID, userID); err == nil && cached.ID != 0 {
		return cached, nil
	}
	if mongoMem, errM := mongo.MongoGetMember(ctx, conversationID, userID); errM == nil && mongoMem.ID != 0 {
		HealMemberCaches(ctx, mongoMem, false)
		return mongoMem, nil
	}
	pgMem, errPg := postgres.FuncGetMember(ctx, conversationID, userID)
	if errPg != nil {
		return member_models.MemberPayload{}, errPg
	}
	if pgMem.ID == 0 {
		return member_models.MemberPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Membre introuvable.", nil)
	}
	HealMemberCaches(ctx, pgMem, true)
	return pgMem, nil
}

// HealMemberCaches applique l'auto-guérison L1 (Members Object Cache + ConvMembers + ConvParticipants si role >= 0)
// et L2 asynchrone si issu de PostgreSQL.
func HealMemberCaches(ctx context.Context, memberPayload member_models.MemberPayload, fromPostgres bool) {
	if memberPayload.ID == 0 {
		return
	}
	if errSet := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSet != nil {
		msg := "left_member_l1_heal_from_l2_failed"
		if fromPostgres {
			msg = "left_member_l1_heal_from_l3_failed"
		}
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(memberPayload.ConversationID).Action(numan_log.ActionHydrate).Msg(msg)
	}
	healCoreMemberSpeedCache(ctx, memberPayload)
	if fromPostgres {
		go func(mem member_models.MemberPayload) {
			backgroundCtx := numan_log.DetachContext(ctx)
			if errQueue := redis.EnqueueDB(backgroundCtx, mem.ID, mem.ConversationID, redis.EntityMembers, redis.ActionUpdate, mem, redis.TargetMongo); errQueue != nil {
				numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(mem.ConversationID).Action(numan_log.ActionHydrate).Msg("left_member_l2_heal_enqueue_failed")
			}
		}(memberPayload)
	}
}

func leftMemberInternal(ctx context.Context, conversationID int64, userID int64, skipL1 bool, roleCheckOnly bool, healCaches bool) (member_models.MemberPayload, bool, error) {
	var memberPayload member_models.MemberPayload
	var isMemberFound bool
	var fromPostgres bool

	// ── ÉTAPE 1A : CONV_PARTICIPANTS L1 CORE (uniquement si complétude prouvée) ──
	// ConvParticipants ne stocke QUE les membres actifs (role >= 0). Si son seeding est confirmé complet,
	// l'absence d'un userID prouve immédiatement qu'il n'est pas participant actif (rejet O(1) sans L2/L3).
	if !skipL1 && isConvParticipantsReady(ctx) {
		isParticipant, errPart := redis.ConvParticipants.SIsMember(ctx, conversationID, userID)
		if errPart == nil && !isParticipant {
			return member_models.MemberPayload{}, false, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
		}
	}

	// ── ÉTAPE 1B : CONV_MEMBERS L1 CORE (pour les contrôles de rôle sans besoin d'ID/CreatedAt) ──
	if !skipL1 && roleCheckOnly && redis.ConvMembers != nil && redis.ConvMembers.IsReady() {
		key := strconv.FormatInt(conversationID, 10) + ":" + strconv.FormatInt(userID, 10)
		var lite lite_models.MemberLiteRequest
		if errCM := redis.ConvMembers.GetObject(ctx, key, &lite); errCM == nil && lite.UserID == userID && lite.ConversationID == conversationID {
			if lite.Role < variables.MemberRoleNormal {
				return member_models.MemberPayload{}, false, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
			}
			return member_models.MemberPayload{
				ConversationID:    lite.ConversationID,
				UserID:            lite.UserID,
				Role:              lite.Role,
				Settings:          service.ToDomainMemberSettings(lite.Settings),
				UnreadCount:       lite.UnreadCount,
				FrozenMessageID:   lite.FrozenMessageID,
				LastReadMessageID: lite.LastReadMessageID,
				JoinedAt:          lite.JoinedAt,
			}, false, nil
		}
	}

	// ── ÉTAPE 1C : MEMBERS L1 OBJECT CACHE (payload complet avec ID/CreatedAt/UpdatedAt) ──
	if !skipL1 {
		if cachedMember, err := object_cache_service.GetMemberFromObjectCache(ctx, conversationID, userID); err == nil && cachedMember.ID != 0 {
			memberPayload = cachedMember
			isMemberFound = true
		}
	}

	// ── ÉTAPE 2 : CASCADE L2 (MONGODB WARM STORAGE) ─────────────────────────
	if !isMemberFound {
		mongoMember, err := mongo.MongoGetMember(ctx, conversationID, userID)
		if err == nil && mongoMember.ID != 0 {
			memberPayload = mongoMember
			isMemberFound = true
			if healCaches {
				// NL-9 : Réhydratation L1 systématique après fallback L2 (Members + ConvMembers + ConvParticipants si role >= 0).
				HealMemberCaches(ctx, memberPayload, false)
			}
		}
	}

	// ── ÉTAPE 3 : CASCADE ABSOLUE L3 (POSTGRESQL COLD STORAGE) ──────────────
	if !isMemberFound {
		pgMember, errPg := postgres.FuncGetMember(ctx, conversationID, userID)
		if errPg != nil {
			// Error already wrapped by FuncGetMember; propagate it without wrapping again.
			return member_models.MemberPayload{}, false, errPg
		}

		if pgMember.ID != 0 {
			memberPayload = pgMember
			isMemberFound = true
			fromPostgres = true

			if healCaches {
				// AUTO-GUÉRISON L1 (Immédiat en RAM) + L2 (Asynchrone via Worker Mongo)
				HealMemberCaches(ctx, memberPayload, true)
			}
		}
	}

	// ── ÉTAPE 4 : VÉRIFICATION DES RÈGLES DE PARTICIPATION ──────────────────
	if !isMemberFound {
		return member_models.MemberPayload{}, false, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous n'êtes pas membre de cette conversation.", nil)
	}

	// Si le rôle est négatif (ex: Banni -2, Quitté -1, En attente -3, Rejeté -4)
	if memberPayload.Role < variables.MemberRoleNormal {
		return member_models.MemberPayload{}, false, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
	}

	return memberPayload, fromPostgres, nil
}
