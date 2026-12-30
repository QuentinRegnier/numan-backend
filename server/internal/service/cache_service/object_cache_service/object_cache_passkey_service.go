package object_cache_service

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/vmihailenco/msgpack/v5"
)

const (
	passkeyUsersSetKey       = "global"
	passkeyUsersReadinessKey = "passkey_users"
)

var (
	passkeyBatchBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 4096))
		},
	}
)

func passkeyUserKey(userID int64) string {
	var buf [32]byte
	copy(buf[:5], "user:")
	b := strconv.AppendInt(buf[:5], userID, 10)
	return string(b)
}

func passkeyCredKey(credentialID string) string {
	return "cred:" + credentialID
}

// IsPasskeyUsersSetReady indique si le SET global Tier 1 Core passkey:users_with_passkeys
// a été intégralement reconstruit depuis PostgreSQL et peut servir de filtre d'absence autoritaire.
func IsPasskeyUsersSetReady(ctx context.Context) bool {
	if redis.SystemReadiness == nil || !redis.SystemReadiness.IsReady() || redis.PasskeyUsersSet == nil || !redis.PasskeyUsersSet.IsReady() {
		return false
	}
	v, err := redis.SystemReadiness.GetInt64(ctx, passkeyUsersReadinessKey)
	return err == nil && v == 1
}

// MarkPasskeyUsersSetReady pose le marqueur autoritaire de complétude après reconstruction complète.
func MarkPasskeyUsersSetReady(ctx context.Context) error {
	if redis.SystemReadiness == nil || !redis.SystemReadiness.IsReady() {
		return redis.ErrNotInitialized
	}
	return redis.SystemReadiness.SetPrimitive(ctx, passkeyUsersReadinessKey, "1")
}

// AddUserToPasskeyUsersSet enregistre un utilisateur possédant au moins une Passkey dans le SET global Tier 1 Core.
func AddUserToPasskeyUsersSet(ctx context.Context, userID int64) {
	if userID <= 0 || redis.PasskeyUsersSet == nil || !redis.PasskeyUsersSet.IsReady() {
		return
	}
	if err := redis.PasskeyUsersSet.SAdd(ctx, passkeyUsersSetKey, userID); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("passkey_users_set_add_failed")
	}
}

// RemoveUserFromPasskeyUsersSet retire un utilisateur du SET global Tier 1 Core
// (à n'appeler que lorsque l'utilisateur ne possède plus aucune Passkey ou lors d'un effacement RGPD).
func RemoveUserFromPasskeyUsersSet(ctx context.Context, userID int64) {
	if userID <= 0 || redis.PasskeyUsersSet == nil || !redis.PasskeyUsersSet.IsReady() {
		return
	}
	if err := redis.PasskeyUsersSet.SRem(ctx, passkeyUsersSetKey, userID); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("passkey_users_set_rem_failed")
	}
}

// hydrateUserPasskeysL1 réhydrate en 1 seul aller-retour Redis synchrone la liste agrégée user:<id>
// ainsi que les index par credentialID cred:<p.CredentialID> (sans clé morte write-only <p.ID>, sans unsafe).
func hydrateUserPasskeysL1(ctx context.Context, userID int64, list []two_factor_models.PasskeyPayload, source string) {
	if len(list) == 0 {
		return
	}

	buf := passkeyBatchBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1<<20 {
			passkeyBatchBufPool.Put(buf)
		}
	}()

	enc := msgpack.GetEncoder()
	enc.Reset(buf)

	if err := enc.Encode(list); err != nil {
		msgpack.PutEncoder(enc)
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("passkeys_list_l1_rehydration_from_" + source + "_failed")
		return
	}
	listEnd := buf.Len()

	offsets := make([]int, len(list))
	ends := make([]int, len(list))
	for i := range list {
		offsets[i] = buf.Len()
		if err := enc.Encode(&list[i]); err != nil {
			msgpack.PutEncoder(enc)
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Entity("passkey", list[i].ID).Action(numan_log.ActionHydrate).Msg("passkey_by_cred_l1_rehydration_from_" + source + "_failed")
			return
		}
		ends[i] = buf.Len()
	}
	msgpack.PutEncoder(enc)

	allBytes := buf.Bytes()
	items := make([]redis.EncodedStringItem, 1+len(list))
	items[0] = redis.EncodedStringItem{
		Key:  passkeyUserKey(userID),
		Data: allBytes[:listEnd],
	}
	for i := range list {
		items[1+i] = redis.EncodedStringItem{
			Key:  passkeyCredKey(list[i].CredentialID),
			Data: allBytes[offsets[i]:ends[i]],
		}
	}

	if errSet := redis.Passkeys.SetManyRawStrings(ctx, items); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("passkeys_list_l1_rehydration_from_" + source + "_failed")
	}
	AddUserToPasskeyUsersSet(ctx, userID)
}

// SetPasskeyInObjectCache met en cache une Passkey en L1 (cred:<credID>), maintient le SET global
// passkey:users_with_passkeys et invalide la liste agrégée user:<uid> pour forcer son rafraîchissement propre.
func SetPasskeyInObjectCache(ctx context.Context, passkey two_factor_models.PasskeyPayload) error {
	if err := redis.Passkeys.SetObject(ctx, passkeyCredKey(passkey.CredentialID), passkey); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder la Passkey dans l'Object Cache.", err)
	}
	if err := redis.Passkeys.DeleteObject(ctx, passkeyUserKey(passkey.UserID)); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder la Passkey dans l'Object Cache.", err)
	}
	AddUserToPasskeyUsersSet(ctx, passkey.UserID)
	return nil
}

// DeletePasskeyFromObjectCache évince une Passkey de ses clés d'indexation L1 (cred:<credID> et user:<uid>).
func DeletePasskeyFromObjectCache(ctx context.Context, userID int64, _ int64, credentialID string) error {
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
// Lorsque le SET global Tier 1 Core passkey:users_with_passkeys est marqué complet (ready == "1"),
// l'absence dans ce SET court-circuite immédiatement L2/L3 en O(1) sans faux négatif.
func GetUserPasskeysCascade(ctx context.Context, userID int64) ([]two_factor_models.PasskeyPayload, error) {
	// 0. COURT-CIRCUIT AUTORITAIRE L1 CORE (si et seulement si complétude prouvée)
	if IsPasskeyUsersSetReady(ctx) {
		hasPasskey, errMember := redis.PasskeyUsersSet.SIsMember(ctx, passkeyUsersSetKey, userID)
		if errMember == nil && !hasPasskey {
			return []two_factor_models.PasskeyPayload{}, nil
		}
	}

	// 1. TENTATIVE L1 (Redis Object Cache)
	var cachedList []two_factor_models.PasskeyPayload
	if errL1 := redis.Passkeys.GetObjectString(ctx, passkeyUserKey(userID), &cachedList); errL1 == nil && len(cachedList) > 0 {
		return cachedList, nil
	} else if errL1 != nil && !numan_error.Is(errL1, redis.ErrNotFound) {
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("passkeys_l1_read_failed")
	}

	// 2. TENTATIVE L2 (MongoDB Warm Storage)
	if listL2, errL2 := mongo.MongoLoadUserPasskeys(ctx, userID); errL2 != nil {
		numan_log.Warn(ctx).Err(errL2).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("passkeys_l2_read_failed")
	} else if len(listL2) > 0 {
		hydrateUserPasskeysL1(ctx, userID, listL2, "l2")
		return listL2, nil
	}

	// 3. FALLBACK L3 (PostgreSQL Cold Storage)
	listL3, errL3 := postgres.FuncGetUserPasskeys(ctx, userID)
	if errL3 != nil {
		// Error already wrapped by FuncGetUserPasskeys; propagate it without wrapping again.
		return nil, errL3
	}

	if len(listL3) > 0 {
		// Auto-guérison L3 -> L1 (Synchrone, 1 RTT)
		hydrateUserPasskeysL1(ctx, userID, listL3, "l3")

		// Auto-guérison L3 -> L2 (Asynchrone groupée en 1 goroutine + 1 RTT via EnqueueDBBatch)
		snapshot := make([]two_factor_models.PasskeyPayload, len(listL3))
		copy(snapshot, listL3)
		go func(pks []two_factor_models.PasskeyPayload) {
			bgCtx := numan_log.DetachContext(ctx)
			l2Items := make([]redis.EnqueueItem, len(pks))
			for i := range pks {
				l2Items[i] = redis.EnqueueItem{
					ID:           pks[i].ID,
					PartitionKey: pks[i].UserID,
					Entity:       redis.EntityPasskey,
					Action:       redis.ActionUpdate,
					Data:         pks[i],
					Target:       redis.TargetMongo,
				}
			}
			if err := redis.EnqueueDBBatch(bgCtx, l2Items); err != nil {
				numan_log.Error(bgCtx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Count(len(l2Items)).Action(numan_log.ActionSync).Msg("passkey_l2_enqueue_failed")
			}
		}(snapshot)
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
		if errSet := redis.Passkeys.SetObject(ctx, passkeyCredKey(pL2.CredentialID), pL2); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", pL2.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_cred_l1_rehydration_from_l2_failed")
		}
		AddUserToPasskeyUsersSet(ctx, pL2.UserID)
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
	if errSet := redis.Passkeys.SetObject(ctx, passkeyCredKey(pL3.CredentialID), pL3); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("passkey", pL3.ID).Action(numan_log.ActionHydrate).Msg("passkey_by_cred_l1_rehydration_from_l3_failed")
	}
	AddUserToPasskeyUsersSet(ctx, pL3.UserID)

	// Auto-guérison L3 -> L2
	go func(pk two_factor_models.PasskeyPayload) {
		bgCtx := numan_log.DetachContext(ctx)
		if err := redis.EnqueueDB(bgCtx, pk.ID, pk.UserID, redis.EntityPasskey, redis.ActionUpdate, pk, redis.TargetMongo); err != nil {
			numan_log.Error(bgCtx).Err(err).Dep(numan_log.DepRedis).Entity("passkey", pk.ID).Action(numan_log.ActionSync).Msg("passkey_l2_enqueue_failed")
		}
	}(pL3)

	return pL3, nil
}
