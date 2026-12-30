package member_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ResolveActiveCallerAndTargetMembersForMutation charge en 1 RTT L1 (ObjectClient MGET) callerID, targetUserID
// et la conversation associée, puis en cas de miss L1 bascule en lot vers L2 Mongo ($in avec NoRecount pour caller
// et Smart Recount uniquement pour target) puis L3 PostgreSQL (FuncLoadMembersByIDsBatch), sans réhydrater target
// avant sa mutation imminente.
func ResolveActiveCallerAndTargetMembersForMutation(
	ctx context.Context,
	conversationID int64,
	callerID int64,
	targetUserID int64,
) (
	callerMember member_models.MemberPayload,
	errCaller error,
	targetMember member_models.MemberPayload,
	errTarget error,
	convPayload conversation_models.ConversationPayload,
	convFound bool,
) {
	callerRaw, cRawFound, targetRaw, tRawFound, convRaw, cvRawFound, _ := redis.BatchGetTwoMembersAndConversation(ctx, conversationID, callerID, targetUserID)

	var callerCached, targetCached bool
	if cRawFound {
		var m member_models.MemberPayload
		if errUn := redis.UnmarshalMsgPackString(callerRaw, &m); errUn == nil && m.ID != 0 {
			callerCached = true
			if m.Role < variables.MemberRoleNormal {
				return member_models.MemberPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil), member_models.MemberPayload{}, nil, conversation_models.ConversationPayload{}, false
			}
			callerMember = m
		}
	}
	if tRawFound {
		var m member_models.MemberPayload
		if errUn := redis.UnmarshalMsgPackString(targetRaw, &m); errUn == nil && m.ID != 0 {
			targetCached = true
			if m.Role < variables.MemberRoleNormal {
				errTarget = numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
			} else {
				targetMember = m
			}
		}
	}
	if cvRawFound {
		var c conversation_models.ConversationPayload
		if errUn := redis.UnmarshalMsgPackString(convRaw, &c); errUn == nil && c.ID != 0 {
			convPayload = c
			convFound = true
		}
	}

	if callerCached && targetCached {
		return callerMember, nil, targetMember, errTarget, convPayload, convFound
	}

	if !callerCached && !targetCached {
		// Double miss L1 : tentative L2 MongoDB en 1 requête $in + réhydratation L1 systématique (NL-9).
		var callerFoundL2, targetFoundL2 bool
		if mCaller, cOK, mTarget, tOK, errMongo := mongo.MongoLoadMembersByIDsForMutation(ctx, conversationID, callerID, targetUserID); errMongo == nil {
			if cOK && mCaller.ID != 0 {
				callerMember = mCaller
				callerFoundL2 = true
				security_service.HealMemberCaches(ctx, callerMember, false)
			}
			if tOK && mTarget.ID != 0 {
				targetMember = mTarget
				targetFoundL2 = true
				security_service.HealMemberCaches(ctx, targetMember, false)
			}
		}

		// Fallback L3 PostgreSQL en lot pour tout membre manquant après L2.
		if !callerFoundL2 || !targetFoundL2 {
			var missingIDs [2]int64
			nMiss := 0
			if !callerFoundL2 {
				missingIDs[nMiss] = callerID
				nMiss++
			}
			if !targetFoundL2 {
				missingIDs[nMiss] = targetUserID
				nMiss++
			}
			pgMap, errPg := postgres.FuncLoadMembersByIDsBatch(ctx, conversationID, missingIDs[:nMiss])
			if errPg != nil {
				return member_models.MemberPayload{}, errPg, member_models.MemberPayload{}, nil, convPayload, convFound
			}
			if !callerFoundL2 {
				if pgC, ok := pgMap[callerID]; ok && pgC.ID != 0 {
					callerMember = pgC
					callerFoundL2 = true
					// Auto-guérison L1 + L2 pour caller (qui n'est pas muté)
					if errSet := object_cache_service.SetMemberInObjectCache(ctx, callerMember); errSet != nil {
						numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_member_l1_heal_from_l3_failed")
					}
					go func(mem member_models.MemberPayload) {
						bgCtx := numan_log.DetachContext(ctx)
						if errQ := redis.EnqueueDB(bgCtx, mem.ID, mem.ConversationID, redis.EntityMembers, redis.ActionUpdate, mem, redis.TargetMongo); errQ != nil {
							numan_log.Warn(bgCtx).Err(errQ).Dep(numan_log.DepRedis).ConversationID(mem.ConversationID).Action(numan_log.ActionHydrate).Msg("left_member_l2_heal_enqueue_failed")
						}
					}(callerMember)
				}
			}
			if !targetFoundL2 {
				if pgT, ok := pgMap[targetUserID]; ok && pgT.ID != 0 {
					targetMember = pgT
					targetFoundL2 = true
				}
			}
		}

		if !callerFoundL2 {
			return member_models.MemberPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Membre introuvable.", nil), member_models.MemberPayload{}, nil, convPayload, convFound
		}
		if callerMember.Role < variables.MemberRoleNormal {
			return member_models.MemberPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil), member_models.MemberPayload{}, nil, convPayload, convFound
		}
		if !targetFoundL2 {
			errTarget = numan_error.NewNotFound(numan_error.CodeNotFound, "Membre introuvable.", nil)
		} else if targetMember.Role < variables.MemberRoleNormal {
			errTarget = numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
		}
		return callerMember, nil, targetMember, errTarget, convPayload, convFound
	}

	if !callerCached {
		callerMember, errCaller = security_service.LeftMemberRoleCheck(ctx, conversationID, callerID)
		if errCaller != nil {
			return callerMember, errCaller, targetMember, nil, convPayload, convFound
		}
	}
	if !targetCached {
		targetMember, errTarget = security_service.LeftMemberSkipL1(ctx, conversationID, targetUserID)
	}
	return callerMember, nil, targetMember, errTarget, convPayload, convFound
}

// resolveActiveCallerAndTargetMembersForMutation est un alias interne vers ResolveActiveCallerAndTargetMembersForMutation.
func resolveActiveCallerAndTargetMembersForMutation(
	ctx context.Context,
	conversationID int64,
	callerID int64,
	targetUserID int64,
) (member_models.MemberPayload, error, member_models.MemberPayload, error, conversation_models.ConversationPayload, bool) {
	return ResolveActiveCallerAndTargetMembersForMutation(ctx, conversationID, callerID, targetUserID)
}

// ResolveActorAndTargetIdentities charge (ID, Username, ProfilePictureID) pour l'acteur et la cible
// en 1 appel GetUsersIdentitySlice afin de précharger l'identité expéditeur du message système.
func ResolveActorAndTargetIdentities(ctx context.Context, actorID, targetID int64) (cache_service.UserIdentity, cache_service.UserIdentity) {
	var ids [2]int64
	ids[0] = actorID
	ids[1] = targetID
	idents, flags := cache_service.GetUsersIdentitySlice(ctx, ids[:])

	actorIdent := cache_service.UserIdentity{ID: actorID, Username: "Unknown User"}
	if len(flags) == 2 && flags[0] {
		actorIdent = idents[0]
		if actorIdent.Username == "" {
			actorIdent.Username = "Unknown User"
		}
	}
	targetIdent := cache_service.UserIdentity{ID: targetID, Username: "Unknown User"}
	if len(flags) == 2 && flags[1] {
		targetIdent = idents[1]
		if targetIdent.Username == "" {
			targetIdent.Username = "Unknown User"
		}
	}
	return actorIdent, targetIdent
}

func resolveActorAndTargetIdentities(ctx context.Context, actorID, targetID int64) (cache_service.UserIdentity, cache_service.UserIdentity) {
	return ResolveActorAndTargetIdentities(ctx, actorID, targetID)
}

// resolveActiveCallerAndTargetMembers charge en 1 RTT L1 les profils membres de callerID et targetUserID,
// avec fallback exact vers security_service.LeftMember en cas de cache miss ou de rôle inactif.
func resolveActiveCallerAndTargetMembers(
	ctx context.Context,
	conversationID int64,
	callerID int64,
	targetUserID int64,
) (member_models.MemberPayload, error, member_models.MemberPayload, error) {
	batch, found, _ := object_cache_service.GetMembersFromObjectCacheBatch(ctx, conversationID, []int64{callerID, targetUserID})

	var callerMember, targetMember member_models.MemberPayload
	var errCaller, errTarget error

	callerCached := len(found) == 2 && found[0] && batch[0].ID != 0
	targetCached := len(found) == 2 && found[1] && batch[1].ID != 0

	if callerCached {
		if batch[0].Role < variables.MemberRoleNormal {
			return member_models.MemberPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil), member_models.MemberPayload{}, nil
		}
		callerMember = batch[0]
	}
	if targetCached {
		if batch[1].Role < variables.MemberRoleNormal {
			errTarget = numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
		} else {
			targetMember = batch[1]
		}
	}

	if !callerCached && !targetCached {
		// Double miss L1 (fallback L2/L3) : exécution parallèle sans relire L1 (déjà manqué via MGET).
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			callerMember, errCaller = security_service.LeftMemberSkipL1(ctx, conversationID, callerID)
		}()
		go func() {
			defer wg.Done()
			targetMember, errTarget = security_service.LeftMemberSkipL1(ctx, conversationID, targetUserID)
		}()
		wg.Wait()
		if errCaller != nil {
			return callerMember, errCaller, member_models.MemberPayload{}, nil
		}
		return callerMember, nil, targetMember, errTarget
	}

	if !callerCached {
		callerMember, errCaller = security_service.LeftMemberSkipL1(ctx, conversationID, callerID)
	}
	if errCaller != nil {
		return callerMember, errCaller, targetMember, nil
	}

	if !targetCached {
		targetMember, errTarget = security_service.LeftMemberSkipL1(ctx, conversationID, targetUserID)
	}

	return callerMember, nil, targetMember, errTarget
}

// resolveActiveCallerAndCachedTargetMembers charge en 1 RTT L1 callerID (actif) et targetUserID (quel que soit son rôle, ex: Pending).
// Retourne true en 5e valeur si targetUserID a été trouvé en L1.
func resolveActiveCallerAndCachedTargetMembers(
	ctx context.Context,
	conversationID int64,
	callerID int64,
	targetUserID int64,
) (member_models.MemberPayload, error, member_models.MemberPayload, bool) {
	batch, found, _ := object_cache_service.GetMembersFromObjectCacheBatch(ctx, conversationID, []int64{callerID, targetUserID})

	var callerMember, targetMember member_models.MemberPayload
	var errCaller error

	if len(found) == 2 && found[0] && batch[0].ID != 0 && batch[0].Role >= variables.MemberRoleNormal {
		callerMember = batch[0]
	} else {
		callerMember, errCaller = security_service.LeftMember(ctx, conversationID, callerID)
	}
	if errCaller != nil {
		return callerMember, errCaller, targetMember, false
	}

	if len(found) == 2 && found[1] && batch[1].ID != 0 {
		return callerMember, nil, batch[1], true
	}
	return callerMember, nil, targetMember, false
}

// resolveActorAndTargetUsernames charge les usernames de deux utilisateurs via le chemin léger
// GetUsernamesSlice (sans charger UserSettings ni réhydrater les index lexicographiques/linguistiques).
func resolveActorAndTargetUsernames(ctx context.Context, actorID, targetID int64) (string, string) {
	names := cache_service.GetUsernamesSlice(ctx, []int64{actorID, targetID})
	actorUsername := "Unknown User"
	if len(names) == 2 && names[0] != "" {
		actorUsername = names[0]
	}
	targetUsername := "Unknown User"
	if len(names) == 2 && names[1] != "" {
		targetUsername = names[1]
	}
	return actorUsername, targetUsername
}
