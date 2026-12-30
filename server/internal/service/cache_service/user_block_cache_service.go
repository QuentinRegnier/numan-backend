package cache_service

import (
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

const (
	UserBlockStatePending = "pending"
	UserBlockStateBlocked = "blocked"
	UserBlockStateFailed  = "failed"

	// ChannelControlKickUser est le canal Pub/Sub global de révocation/déconnexion forcée WebSocket.
	ChannelControlKickUser = "channel:control:kick_user"
)

var (
	localWSKickHookMu sync.RWMutex
	localWSKickHook   func(userID int64) int
)

// RegisterLocalWebSocketKickHook enregistre le callback de déconnexion forcée du Hub WebSocket local
// (utilisé en mode monolith/ws_node en complément du broadcast Pub/Sub inter-instances).
func RegisterLocalWebSocketKickHook(fn func(userID int64) int) {
	localWSKickHookMu.Lock()
	localWSKickHook = fn
	localWSKickHookMu.Unlock()
}

// CheckUserBlockedFailClosed applique une politique FAIL-CLOSED stricte sur Redis Tier 1 Core (NL-10) :
//   - Si Redis Core est indisponible ou renvoie une erreur technique -> 503 Service Unavailable.
//   - Si l'utilisateur est en état pending/blocked/failed ou présent dans SteganoBanlist -> 403 Forbidden.
//   - Retourne nil uniquement si Redis Core répond explicitement que l'utilisateur n'est pas bloqué.
func CheckUserBlockedFailClosed(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Utilisateur non identifié.", nil)
	}
	if repoRedis.UserBlockState == nil || !repoRedis.UserBlockState.IsReady() {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Service de sécurité momentanément indisponible.",
			repoRedis.ErrNotInitialized,
		)
	}

	state, errState := repoRedis.UserBlockState.GetRawStringInt64(ctx, userID)
	if errState != nil && !numan_error.Is(errState, repoRedis.ErrNotFound) {
		numan_log.Error(ctx).Err(errState).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("user_block_state_check_failed_closed")
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Service de sécurité momentanément indisponible.",
			errState,
		)
	}
	if errState == nil && (state == UserBlockStatePending || state == UserBlockStateBlocked || state == UserBlockStateFailed) {
		return numan_error.NewForbidden(
			numan_error.CodeUserBanned,
			"Votre compte est bloqué et ne peut plus accéder au service.",
			nil,
		)
	}

	if repoRedis.SteganoBanlist != nil && repoRedis.SteganoBanlist.IsReady() {
		isBanned, errBan := repoRedis.SteganoBanlist.SIsMember(ctx, "global", strconv.FormatInt(userID, 10))
		if errBan != nil {
			numan_log.Error(ctx).Err(errBan).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("stegano_banlist_check_failed_closed")
			return numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeServiceUnavailable,
				"Service de sécurité momentanément indisponible.",
				errBan,
			)
		}
		if isBanned {
			return numan_error.NewForbidden(
				numan_error.CodeSteganoBanned,
				"Votre compte et votre identifiant multimédia ont été définitivement bannis.",
				nil,
			)
		}
	}

	return nil
}

// CheckSessionBlacklistedFailClosed vérifie la liste de révocation de session en fail-closed sur Redis Core.
func CheckSessionBlacklistedFailClosed(ctx context.Context, userID int64, deviceID string) error {
	if deviceID == "" {
		return nil
	}
	if repoRedis.SessionBlacklist == nil || !repoRedis.SessionBlacklist.IsReady() {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Service de sécurité momentanément indisponible.",
			repoRedis.ErrNotInitialized,
		)
	}
	idxKey := strconv.FormatInt(userID, 10) + ":" + deviceID
	exists, err := repoRedis.SessionBlacklist.Exists(ctx, idxKey)
	if err != nil {
		numan_log.Error(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("session_blacklist_check_failed_closed")
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Service de sécurité momentanément indisponible.",
			err,
		)
	}
	if exists {
		return numan_error.NewUnauthorized(numan_error.CodeInvalidSession, "Session révoquée ou invalide.", nil)
	}
	return nil
}

// IsUserBlockedForWorker vérifie depuis un worker asynchrone si un utilisateur est bloqué.
// Retourne (true, nil) si l'utilisateur est bloqué, (false, err) si Redis Core est indisponible.
func IsUserBlockedForWorker(ctx context.Context, userID int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	err := CheckUserBlockedFailClosed(ctx, userID)
	if err == nil {
		return false, nil
	}
	if appErr, ok := numan_error.AsAppError(err); ok && appErr.HTTPStatus == http.StatusForbidden {
		return true, nil
	}
	return false, err
}

// SetUserBlockState écrit l'état autoritaire (pending | blocked | failed) en Tier 1 Core (TTL=0).
func SetUserBlockState(ctx context.Context, userID int64, state string) error {
	if repoRedis.UserBlockState == nil || !repoRedis.UserBlockState.IsReady() {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Redis Core indisponible pour appliquer le blocage.",
			repoRedis.ErrNotInitialized,
		)
	}
	if err := repoRedis.UserBlockState.SetPrimitive(ctx, userID, state); err != nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Échec de la mise à jour de l'état de blocage dans Redis Core.",
			err,
		)
	}
	return nil
}

// VerifyUserBlockState relit activement Redis Tier 1 Core pour confirmer la présence de l'état attendu.
func VerifyUserBlockState(ctx context.Context, userID int64, expectedState string) error {
	if repoRedis.UserBlockState == nil || !repoRedis.UserBlockState.IsReady() {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Redis Core indisponible pour vérifier le blocage.",
			repoRedis.ErrNotInitialized,
		)
	}
	actual, err := repoRedis.UserBlockState.GetRawStringInt64(ctx, userID)
	if err != nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Impossible de confirmer l'état de blocage dans Redis Core.",
			err,
		)
	}
	if actual != expectedState {
		return numan_error.NewInternal(numan_error.Errorf("user_block_state verification mismatch for user %d: got %q, want %q", userID, actual, expectedState))
	}
	return nil
}

// PublishForceKickUser ordonne la déconnexion immédiate de toutes les connexions WebSocket d'un utilisateur
// sur l'instance locale ET sur l'ensemble du cluster via Redis Pub/Sub.
func PublishForceKickUser(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return nil
	}
	localWSKickHookMu.RLock()
	hook := localWSKickHook
	localWSKickHookMu.RUnlock()
	if hook != nil {
		hook(userID)
	}
	if err := repoRedis.PublishPubSub(ctx, ChannelControlKickUser, strconv.FormatInt(userID, 10)); err != nil {
		if numan_error.Is(err, repoRedis.ErrNotInitialized) {
			return nil
		}
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Impossible de diffuser la déconnexion forcée WebSocket.",
			err,
		)
	}
	return nil
}
