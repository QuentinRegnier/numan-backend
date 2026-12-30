package cache_service

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// ############################################################################
// # SERVICE : CACHE DES NOTIFICATIONS (ZSET)
// ############################################################################

// AddNotificationToZSET plafonne le ZSET à 100 éléments via script Lua (qui applique aussi le TTL).
func AddNotificationToZSET(ctx context.Context, userID int64, notificationID int64, timestampMs int64) error {
	notificationIDStr := strconv.FormatInt(notificationID, 10)
	errRedis := redis.NotificationsZSet.ZAddWithCap(ctx, userID, float64(timestampMs), notificationIDStr, 100)

	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter la notification au ZSET dans le cache.",
			errRedis,
		)
	}
	return nil
}

// AddUserNotificationsToZSETBatch insère un lot de notifications pour un unique utilisateur
// dans son ZSET (plafonné à 100) en 1 RTT sans boxing ni regroupement par map.
func AddUserNotificationsToZSETBatch(ctx context.Context, userID int64, notifications []notification_models.NotificationPayload) error {
	if len(notifications) == 0 {
		return nil
	}
	entries := make([]redis.ZInt64Entry, len(notifications))
	for i, n := range notifications {
		entries[i] = redis.ZInt64Entry{
			Score:  float64(n.CreatedAt),
			Member: n.ID,
		}
	}
	if err := redis.NotificationsZSet.ZAddInt64WithCapPacked(ctx, userID, entries, 100); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter le lot de notifications au ZSET dans le cache.",
			err,
		)
	}
	return nil
}

// AddNotificationsToZSETBatch insère un lot de notifications dans le ZSET (plafonné à 100) en 1 RTT.
// Utilise le fast-path mono-utilisateur sans boxing lorsque toutes les notifications ciblent le même utilisateur.
func AddNotificationsToZSETBatch(ctx context.Context, notifications []notification_models.NotificationPayload) error {
	if len(notifications) == 0 {
		return nil
	}
	firstUserID := notifications[0].UserID
	sameUser := true
	for i := 1; i < len(notifications); i++ {
		if notifications[i].UserID != firstUserID {
			sameUser = false
			break
		}
	}
	if sameUser {
		return AddUserNotificationsToZSETBatch(ctx, firstUserID, notifications)
	}

	items := make([]redis.ZAddWithCapBatchItem, len(notifications))
	for i, n := range notifications {
		items[i] = redis.ZAddWithCapBatchItem{
			Collection: redis.NotificationsZSet,
			ID:         n.UserID,
			Score:      float64(n.CreatedAt),
			Member:     strconv.FormatInt(n.ID, 10),
			MaxSize:    100,
		}
	}
	if err := redis.ZAddWithCapBatch(ctx, items); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter le lot de notifications au ZSET dans le cache.",
			err,
		)
	}
	return nil
}

// GetLatestNotificationCursorFromZSET lit en O(1) le curseur (id, createdAtMs) de la notification
// la plus récente stockée dans le ZSET utilisateur, sans hydrater les objets ni les profils acteurs.
func GetLatestNotificationCursorFromZSET(ctx context.Context, userID int64) (int64, int64, bool, error) {
	member, score, found, errRedis := redis.NotificationsZSet.ZRevRangeTopWithScoreInt64(ctx, userID)
	if errRedis != nil {
		return 0, 0, false, errRedis
	}
	if !found {
		return 0, 0, false, nil
	}
	var id int64
	switch v := member.(type) {
	case string:
		parsed, errParse := strconv.ParseInt(v, 10, 64)
		if errParse != nil || parsed <= 0 {
			return 0, 0, false, nil
		}
		id = parsed
	case int64:
		id = v
	default:
		return 0, 0, false, nil
	}
	return id, int64(score), id > 0, nil
}

// GetNotificationIDsFromZSET récupère un batch d'IDs paginés depuis le ZSET de l'utilisateur
// et rafraîchit le TTL en un seul aller-retour (EVALSHA CSV packé sur Standalone / Pipeline sur Cluster).
func GetNotificationIDsFromZSET(ctx context.Context, userID int64, offset int64, limit int64) ([]int64, error) {
	parsedNotificationIDs, errTTL, errRedis := redis.NotificationsZSet.ZRevRangeInt64IDsWithRefreshTTL(ctx, userID, offset, offset+limit-1)
	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les identifiants de notifications depuis le cache.",
			errRedis,
		)
	}

	if len(parsedNotificationIDs) > 0 && errTTL != nil {
		numan_log.Warn(ctx).Err(errTTL).Dep(numan_log.DepRedis).Msg("notifications_zset_ttl_refresh_failed")
	}

	return parsedNotificationIDs, nil
}

// PurgeNotificationsZSET détruit l'intégralité du cache des notifications de l'utilisateur.
func PurgeNotificationsZSET(ctx context.Context, userID int64) error {
	errRedis := redis.NotificationsZSet.DeleteObject(ctx, userID)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de purger les notifications du cache.",
			errRedis,
		)
	}
	return nil
}

// TouchActivityTimestamp signale une modification d'état (ex: marquage comme lu)
// et retourne le timestamp exact généré par le serveur.
func TouchActivityTimestamp(ctx context.Context, userID int64) int64 {
	currentTimestampMs := domain.NowMillis()

	errRedis := redis.NotificationActivity.SetPrimitive(ctx, userID, currentTimestampMs)
	if errRedis != nil {
		numan_log.Warn(ctx).Err(errRedis).Dep(numan_log.DepRedis).Msg("notification_activity_timestamp_update_failed")
	}

	return currentTimestampMs
}
