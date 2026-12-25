package member_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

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
