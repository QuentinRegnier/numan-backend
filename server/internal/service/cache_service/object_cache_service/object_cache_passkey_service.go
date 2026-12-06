package object_cache_service

import (
	"context"
	"fmt"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

func passkeyUserKey(userID int64) string {
	return fmt.Sprintf("user:%d", userID)
}

func passkeyCredKey(credentialID string) string {
	return fmt.Sprintf("cred:%s", credentialID)
}

// SetPasskeyInObjectCache met en cache une Passkey en L1 et invalide la liste agrégée de l'utilisateur pour forcer son rafraîchissement propre.
func SetPasskeyInObjectCache(ctx context.Context, passkey two_factor_models.PasskeyPayload) error {
	if err := redis.Passkeys.SetObject(ctx, passkey.ID, passkey); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder la Passkey dans l'Object Cache.", err)
	}
	if err := redis.Passkeys.SetObject(ctx, passkeyCredKey(passkey.CredentialID), passkey); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder la Passkey dans l'Object Cache.", err)
	}
	if err := redis.Passkeys.DeleteObject(ctx, passkeyUserKey(passkey.UserID)); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder la Passkey dans l'Object Cache.", err)
	}
	return nil
}

// DeletePasskeyFromObjectCache évince une Passkey de toutes ses clés d'indexation L1.
func DeletePasskeyFromObjectCache(ctx context.Context, userID int64, passkeyID int64, credentialID string) error {
	if err := redis.Passkeys.DeleteObject(ctx, passkeyID); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de supprimer la Passkey de l'Object Cache.", err)
	}
	if credentialID != "" {
		if err := redis.Passkeys.DeleteObject(ctx, passkeyCredKey(credentialID)); err != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de supprimer la Passkey de l'Object Cache.", err)
		}
	}
	if err := redis.Passkeys.DeleteObject(ctx, passkeyUserKey(userID)); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de supprimer la Passkey de l'Object Cache.", err)
	}
	return nil
}

// GetUserPasskeysCascade récupère les Passkeys d'un utilisateur via la cascade L1 -> L2 -> L3 avec auto-guérison.
func GetUserPasskeysCascade(ctx context.Context, userID int64) ([]two_factor_models.PasskeyPayload, error) {
	// 1. TENTATIVE L1 (Redis Object Cache)
	var cachedList []two_factor_models.PasskeyPayload
	if errL1 := redis.Passkeys.GetObject(ctx, passkeyUserKey(userID), &cachedList); errL1 == nil && len(cachedList) > 0 {
		return cachedList, nil
	} else if errL1 != nil && !numan_error.Is(errL1, redis.ErrNotFound) {
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("passkeys_l1_read_failed")
	}

	// 2. TENTATIVE L2 (MongoDB Warm Storage)
	if listL2, errL2 := mongo.MongoLoadUserPasskeys(ctx, userID); errL2 != nil {
		numan_log.Warn(ctx).Err(errL2).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("passkeys_l2_read_failed")
	} else if len(listL2) > 0 {
		if errSet := redis.Passkeys.SetObject(ctx, passkeyUserKey(userID), listL2); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("passkeys_list_l1_rehydration_from_l2_failed")
		}
		for _, p := range listL2 {
			if errSet := redis.Passkeys.SetObject(ctx, p.ID, p); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", p.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_id_l1_rehydration_from_l2_failed")
			}
			if errSet := redis.Passkeys.SetObject(ctx, passkeyCredKey(p.CredentialID), p); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", p.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_cred_l1_rehydration_from_l2_failed")
			}
		}
		return listL2, nil
	}

	// 3. FALLBACK L3 (PostgreSQL Cold Storage)
	listL3, errL3 := postgres.FuncGetUserPasskeys(ctx, userID)
	if errL3 != nil {
		// Error already wrapped by FuncGetUserPasskeys; propagate it without wrapping again.
		return nil, errL3
	}

	if len(listL3) > 0 {
		// Auto-guérison L3 -> L1 (Synchrone)
		if errSet := redis.Passkeys.SetObject(ctx, passkeyUserKey(userID), listL3); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("passkeys_list_l1_rehydration_from_l3_failed")
		}
		for _, p := range listL3 {
			if errSet := redis.Passkeys.SetObject(ctx, p.ID, p); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", p.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_id_l1_rehydration_from_l3_failed")
			}
			if errSet := redis.Passkeys.SetObject(ctx, passkeyCredKey(p.CredentialID), p); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", p.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_cred_l1_rehydration_from_l3_failed")
			}

			// Auto-guérison L3 -> L2 (Asynchrone via EnqueueDB)
			go func(pk two_factor_models.PasskeyPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if err := redis.EnqueueDB(bgCtx, pk.ID, pk.UserID, redis.EntityPasskey, redis.ActionUpdate, pk, redis.TargetMongo); err != nil {
					numan_log.Error(bgCtx).Err(err).Dep(numan_log.DepRedis).Entity("passkey", pk.ID).Action(numan_log.ActionSync).Msg("passkey_l2_enqueue_failed")
				}
			}(p)
		}
	}

	return listL3, nil
}

// GetPasskeyByCredentialIDCascade récupère une Passkey par son CredentialID via la cascade L1 -> L2 -> L3.
func GetPasskeyByCredentialIDCascade(ctx context.Context, credentialID string) (two_factor_models.PasskeyPayload, error) {
	// 1. TENTATIVE L1 (Redis Object Cache)
	var cached two_factor_models.PasskeyPayload
	if errL1 := redis.Passkeys.GetObject(ctx, passkeyCredKey(credentialID), &cached); errL1 == nil && cached.ID != 0 {
		return cached, nil
	} else if errL1 != nil && !numan_error.Is(errL1, redis.ErrNotFound) {
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).Msg("passkey_by_cred_l1_read_failed")
	}

	// 2. TENTATIVE L2 (MongoDB Warm Storage)
	if pL2, errL2 := mongo.MongoGetPasskeyByCredentialID(ctx, credentialID); errL2 != nil {
		numan_log.Warn(ctx).Err(errL2).Dep(numan_log.DepMongo).Msg("passkey_by_cred_l2_read_failed")
	} else if pL2.ID != 0 {
		if errSet := redis.Passkeys.SetObject(ctx, pL2.ID, pL2); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", pL2.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_id_l1_rehydration_from_l2_failed")
		}
		if errSet := redis.Passkeys.SetObject(ctx, passkeyCredKey(pL2.CredentialID), pL2); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", pL2.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_cred_l1_rehydration_from_l2_failed")
		}
		return pL2, nil
	}

	// 3. FALLBACK L3 (PostgreSQL Cold Storage)
	pL3, errL3 := postgres.FuncGetPasskeyByCredentialID(ctx, credentialID)
	if errL3 != nil {
		// Error already wrapped by FuncGetPasskeyByCredentialID; propagate it without wrapping again.
		return two_factor_models.PasskeyPayload{}, errL3
	}
	if pL3.ID == 0 {
		return two_factor_models.PasskeyPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Passkey introuvable.", nil)
	}

	// Auto-guérison L3 -> L1
	if errSet := redis.Passkeys.SetObject(ctx, pL3.ID, pL3); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", pL3.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_id_l1_rehydration_from_l3_failed")
	}
	if errSet := redis.Passkeys.SetObject(ctx, passkeyCredKey(pL3.CredentialID), pL3); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", pL3.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_cred_l1_rehydration_from_l3_failed")
	}

	// Auto-guérison L3 -> L2
	go func(pk two_factor_models.PasskeyPayload) {
		bgCtx := numan_log.DetachContext(ctx)
		if err := redis.EnqueueDB(bgCtx, pk.ID, pk.UserID, redis.EntityPasskey, redis.ActionUpdate, pk, redis.TargetMongo); err != nil {
			numan_log.Error(bgCtx).Err(err).Dep(numan_log.DepRedis).Entity("passkey", pk.ID).Action(numan_log.ActionSync).Msg("passkey_l2_enqueue_failed")
		}
	}(pL3)

	return pL3, nil
}
