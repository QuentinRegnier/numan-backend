package object_cache_service

import (
	"context"
	"math"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

const maxPooledNotifBatchCap = 128 * 1024

var notifBatchSlabPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

func appendMsgPackInt64(buf []byte, v int64) []byte {
	if v >= 0 {
		switch {
		case v <= 0x7f:
			return append(buf, byte(v))
		case v <= 0xff:
			return append(buf, 0xcc, byte(v))
		case v <= 0xffff:
			return append(buf, 0xcd, byte(v>>8), byte(v))
		case v <= 0xffffffff:
			return append(buf, 0xce, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
		default:
			u := uint64(v)
			return append(buf, 0xd3,
				byte(u>>56), byte(u>>48), byte(u>>40), byte(u>>32),
				byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
		}
	}
	switch {
	case v >= -32:
		return append(buf, byte(v))
	case v >= math.MinInt8:
		return append(buf, 0xd0, byte(v))
	case v >= math.MinInt16:
		u := uint16(v)
		return append(buf, 0xd1, byte(u>>8), byte(u))
	case v >= math.MinInt32:
		u := uint32(v)
		return append(buf, 0xd2, byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
	default:
		u := uint64(v)
		return append(buf, 0xd3,
			byte(u>>56), byte(u>>48), byte(u>>40), byte(u>>32),
			byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
	}
}

func appendMsgPackString(buf []byte, s string) []byte {
	n := len(s)
	switch {
	case n <= 31:
		buf = append(buf, byte(0xa0|n))
	case n <= 0xff:
		buf = append(buf, 0xd9, byte(n))
	case n <= 0xffff:
		buf = append(buf, 0xda, byte(n>>8), byte(n))
	default:
		buf = append(buf, 0xdb, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	return append(buf, s...)
}

// appendNotificationPayloadMsgPack encode un NotificationPayload en MsgPack standard (fixmap 7)
// sans réflexion, 100% compatible avec vmihailenco/msgpack/v5.
func appendNotificationPayloadMsgPack(buf []byte, p notification_models.NotificationPayload) []byte {
	buf = append(buf, 0x87)
	buf = append(buf, 0xa2, 'I', 'D')
	buf = appendMsgPackInt64(buf, p.ID)
	buf = append(buf, 0xa6, 'U', 's', 'e', 'r', 'I', 'D')
	buf = appendMsgPackInt64(buf, p.UserID)
	buf = append(buf, 0xa7, 'A', 'c', 't', 'o', 'r', 'I', 'D')
	buf = appendMsgPackInt64(buf, p.ActorID)
	buf = append(buf, 0xa4, 'T', 'y', 'p', 'e')
	buf = appendMsgPackString(buf, p.Type)
	buf = append(buf, 0xa8, 'T', 'a', 'r', 'g', 'e', 't', 'I', 'D')
	buf = appendMsgPackInt64(buf, p.TargetID)
	buf = append(buf, 0xa6, 'I', 's', 'R', 'e', 'a', 'd')
	if p.IsRead {
		buf = append(buf, 0xc3)
	} else {
		buf = append(buf, 0xc2)
	}
	buf = append(buf, 0xa9, 'C', 'r', 'e', 'a', 't', 'e', 'd', 'A', 't')
	buf = appendMsgPackInt64(buf, p.CreatedAt)
	return buf
}

func internNotifType(s string) string {
	switch s {
	case "post_like":
		return "post_like"
	case "new_follower":
		return "new_follower"
	case "new_message":
		return "new_message"
	case "new_comment":
		return "new_comment"
	case "repost":
		return "repost"
	case "like":
		return "like"
	case "follow":
		return "follow"
	case "":
		return ""
	default:
		return s
	}
}

func readMsgPackStr(s string, pos int) (string, int, bool) {
	if pos >= len(s) {
		return "", pos, false
	}
	b := s[pos]
	var n int
	var start int
	switch {
	case b >= 0xa0 && b <= 0xbf:
		n = int(b & 0x1f)
		start = pos + 1
	case b == 0xd9:
		if pos+2 > len(s) {
			return "", pos, false
		}
		n = int(s[pos+1])
		start = pos + 2
	case b == 0xda:
		if pos+3 > len(s) {
			return "", pos, false
		}
		n = int(uint16(s[pos+1])<<8 | uint16(s[pos+2]))
		start = pos + 3
	case b == 0xdb:
		if pos+5 > len(s) {
			return "", pos, false
		}
		u := uint32(s[pos+1])<<24 | uint32(s[pos+2])<<16 | uint32(s[pos+3])<<8 | uint32(s[pos+4])
		if u > uint32(len(s)-(pos+5)) {
			return "", pos, false
		}
		n = int(u)
		start = pos + 5
	case b == 0xc0:
		return "", pos + 1, true
	default:
		return "", pos, false
	}
	end := start + n
	if end < start || end > len(s) {
		return "", pos, false
	}
	return s[start:end], end, true
}

func readMsgPackInt64(s string, pos int) (int64, int, bool) {
	if pos >= len(s) {
		return 0, pos, false
	}
	b := s[pos]
	switch {
	case b <= 0x7f:
		return int64(b), pos + 1, true
	case b >= 0xe0:
		return int64(int8(b)), pos + 1, true
	case b == 0xc0:
		return 0, pos + 1, true
	case b == 0xcc:
		if pos+2 > len(s) {
			return 0, pos, false
		}
		return int64(s[pos+1]), pos + 2, true
	case b == 0xcd:
		if pos+3 > len(s) {
			return 0, pos, false
		}
		return int64(uint16(s[pos+1])<<8 | uint16(s[pos+2])), pos + 3, true
	case b == 0xce:
		if pos+5 > len(s) {
			return 0, pos, false
		}
		return int64(uint32(s[pos+1])<<24 | uint32(s[pos+2])<<16 | uint32(s[pos+3])<<8 | uint32(s[pos+4])), pos + 5, true
	case b == 0xcf:
		if pos+9 > len(s) {
			return 0, pos, false
		}
		u := uint64(s[pos+1])<<56 | uint64(s[pos+2])<<48 | uint64(s[pos+3])<<40 | uint64(s[pos+4])<<32 |
			uint64(s[pos+5])<<24 | uint64(s[pos+6])<<16 | uint64(s[pos+7])<<8 | uint64(s[pos+8])
		if u > math.MaxInt64 {
			return 0, pos, false
		}
		return int64(u), pos + 9, true
	case b == 0xd0:
		if pos+2 > len(s) {
			return 0, pos, false
		}
		return int64(int8(s[pos+1])), pos + 2, true
	case b == 0xd1:
		if pos+3 > len(s) {
			return 0, pos, false
		}
		return int64(int16(uint16(s[pos+1])<<8 | uint16(s[pos+2]))), pos + 3, true
	case b == 0xd2:
		if pos+5 > len(s) {
			return 0, pos, false
		}
		return int64(int32(uint32(s[pos+1])<<24 | uint32(s[pos+2])<<16 | uint32(s[pos+3])<<8 | uint32(s[pos+4]))), pos + 5, true
	case b == 0xd3:
		if pos+9 > len(s) {
			return 0, pos, false
		}
		u := uint64(s[pos+1])<<56 | uint64(s[pos+2])<<48 | uint64(s[pos+3])<<40 | uint64(s[pos+4])<<32 |
			uint64(s[pos+5])<<24 | uint64(s[pos+6])<<16 | uint64(s[pos+7])<<8 | uint64(s[pos+8])
		return int64(u), pos + 9, true
	default:
		return 0, pos, false
	}
}

func readMsgPackBool(s string, pos int) (bool, int, bool) {
	if pos >= len(s) {
		return false, pos, false
	}
	switch s[pos] {
	case 0xc2, 0xc0:
		return false, pos + 1, true
	case 0xc3:
		return true, pos + 1, true
	default:
		return false, pos, false
	}
}

// decodeNotificationPayloadMsgPackFast décode un NotificationPayload MsgPack sans réflexion ni allocation,
// avec repli automatique sur redis.UnmarshalMsgPackString pour tout format inattendu.
func decodeNotificationPayloadMsgPackFast(raw string, out *notification_models.NotificationPayload) error {
	if decodeNotificationPayloadMsgPackInline(raw, out) {
		return nil
	}
	*out = notification_models.NotificationPayload{}
	return redis.UnmarshalMsgPackString(raw, out)
}

func decodeNotificationPayloadMsgPackInline(raw string, out *notification_models.NotificationPayload) bool {
	if len(raw) == 0 {
		return false
	}
	var mapLen int
	var pos int
	b := raw[0]
	switch {
	case b >= 0x80 && b <= 0x8f:
		mapLen = int(b & 0x0f)
		pos = 1
	case b == 0xde:
		if len(raw) < 3 {
			return false
		}
		mapLen = int(uint16(raw[1])<<8 | uint16(raw[2]))
		pos = 3
	case b == 0xdf:
		if len(raw) < 5 {
			return false
		}
		u := uint32(raw[1])<<24 | uint32(raw[2])<<16 | uint32(raw[3])<<8 | uint32(raw[4])
		if u > uint32(len(raw)) {
			return false
		}
		mapLen = int(u)
		pos = 5
	default:
		return false
	}

	*out = notification_models.NotificationPayload{}
	for i := 0; i < mapLen; i++ {
		key, next, ok := readMsgPackStr(raw, pos)
		if !ok {
			return false
		}
		pos = next
		switch key {
		case "ID", "id":
			v, next, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return false
			}
			out.ID = v
			pos = next
		case "UserID", "user_id":
			v, next, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return false
			}
			out.UserID = v
			pos = next
		case "ActorID", "actor_id":
			v, next, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return false
			}
			out.ActorID = v
			pos = next
		case "Type", "type":
			v, next, ok := readMsgPackStr(raw, pos)
			if !ok {
				return false
			}
			out.Type = internNotifType(v)
			pos = next
		case "TargetID", "target_id":
			v, next, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return false
			}
			out.TargetID = v
			pos = next
		case "IsRead", "is_read":
			v, next, ok := readMsgPackBool(raw, pos)
			if !ok {
				return false
			}
			out.IsRead = v
			pos = next
		case "CreatedAt", "created_at":
			v, next, ok := readMsgPackInt64(raw, pos)
			if !ok {
				return false
			}
			out.CreatedAt = v
			pos = next
		default:
			return false
		}
	}
	return pos == len(raw)
}

// ############################################################################
// # SERVICE : OBJECT CACHE (NOTIFICATIONS LFU & PIPELINE D'HYDRATATION)
// ############################################################################

// SetNotificationInObjectCache sauvegarde une notification dans le cache LFU.
func SetNotificationInObjectCache(ctx context.Context, notificationPayload notification_models.NotificationPayload) error {
	errRedis := redis.NotificationsObj.SetObjectInt64(ctx, notificationPayload.ID, notificationPayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder la notification dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// SetNotificationsInObjectCacheBatch sauvegarde un lot de notifications dans l'Object Cache L1 en 1 RTT (Pipeline)
// en encodant tous les payloads dans un unique buffer poolé sans réflexion ni allocation par élément.
func SetNotificationsInObjectCacheBatch(ctx context.Context, payloads []notification_models.NotificationPayload) error {
	if len(payloads) == 0 {
		return nil
	}
	type sliceSpan struct {
		id    int64
		start int
		end   int
	}
	slabPtr := notifBatchSlabPool.Get().(*[]byte)
	rawSlab := (*slabPtr)[:0]
	defer func() {
		if cap(rawSlab) <= maxPooledNotifBatchCap {
			*slabPtr = rawSlab[:0]
			notifBatchSlabPool.Put(slabPtr)
		}
	}()

	spans := make([]sliceSpan, len(payloads))
	for i, p := range payloads {
		start := len(rawSlab)
		rawSlab = appendNotificationPayloadMsgPack(rawSlab, p)
		spans[i] = sliceSpan{id: p.ID, start: start, end: len(rawSlab)}
	}

	items := make([]redis.EncodedInt64Item, len(spans))
	for i, sp := range spans {
		items[i] = redis.EncodedInt64Item{ID: sp.id, Data: rawSlab[sp.start:sp.end]}
	}
	if errRedis := redis.NotificationsObj.SetManyRaw(ctx, items); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le lot de notifications dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// GetNotificationsView est le Pipeline d'Hydratation L1 -> L2 pour les notifications.
// Renvoie strictement les Payloads bruts (La couche haute s'occupera de forger la View).
func GetNotificationsView(ctx context.Context, targetNotificationIDs []int64) ([]notification_models.NotificationPayload, error) {
	if len(targetNotificationIDs) == 0 {
		return []notification_models.NotificationPayload{}, nil
	}

	// ── ÉTAPE 1 : TENTATIVE L1 (MGET SANS MAP INTERMÉDIAIRE) ────────────────
	raws, found, errMGet := redis.NotificationsObj.MGetInt64Strings(ctx, targetNotificationIDs)
	orderedPayloads := make([]notification_models.NotificationPayload, len(targetNotificationIDs))
	validFlags := make([]bool, len(targetNotificationIDs))
	var missingIDs []int64

	if errMGet != nil {
		numan_log.Warn(ctx).Err(errMGet).Dep(numan_log.DepRedis).Msg("notifications_l1_mget_failed")
		missingIDs = targetNotificationIDs
	} else {
		for i, targetID := range targetNotificationIDs {
			if !found[i] {
				missingIDs = append(missingIDs, targetID)
				continue
			}
			if errDecode := decodeNotificationPayloadMsgPackFast(raws[i], &orderedPayloads[i]); errDecode == nil {
				validFlags[i] = true
			} else {
				numan_log.Warn(ctx).Err(errDecode).Dep(numan_log.DepRedis).Entity("notification", targetID).Msg("notification_l1_unmarshal_failed")
				missingIDs = append(missingIDs, targetID)
			}
		}
	}

	// Fast-path 100% cache hit : aucune allocation de map, aucun fallback L2.
	if len(missingIDs) == 0 {
		return orderedPayloads, nil
	}

	// ── ÉTAPE 2 : FALLBACK L2 (MONGO WARM STORAGE) ──────────────────────────
	mongoNotificationsList, errMongo := mongo.MongoLoadNotificationsByIDs(ctx, missingIDs)
	if errMongo == nil && len(mongoNotificationsList) > 0 {
		mongoByID := make(map[int64]notification_models.NotificationPayload, len(mongoNotificationsList))
		for _, mongoNotification := range mongoNotificationsList {
			mongoByID[mongoNotification.ID] = mongoNotification
		}
		for i, targetID := range targetNotificationIDs {
			if !validFlags[i] {
				if mp, ok := mongoByID[targetID]; ok {
					orderedPayloads[i] = mp
					validFlags[i] = true
				}
			}
		}

		// PROMOTION L2 -> L1 (Auto-guérison asynchrone batchée en 1 goroutine / 1 RTT)
		go func(batch []notification_models.NotificationPayload) {
			backgroundCtx := numan_log.DetachContext(ctx)
			if err := SetNotificationsInObjectCacheBatch(backgroundCtx, batch); err != nil {
				numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).Count(len(batch)).Action(numan_log.ActionHydrate).Msg("notification_l1_rehydration_from_l2_failed")
			}
		}(mongoNotificationsList)
	} else if errMongo != nil {
		numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Count(len(missingIDs)).Msg("notifications_l2_fallback_failed")
	}

	// ── ÉTAPE 3 : ASSEMBLAGE FINAL (CONSERVE L'ORDRE ET EXCLUT LES ABSENTS) ──
	finalHydratedNotificationsList := make([]notification_models.NotificationPayload, 0, len(targetNotificationIDs))
	for i := range targetNotificationIDs {
		if validFlags[i] {
			finalHydratedNotificationsList = append(finalHydratedNotificationsList, orderedPayloads[i])
		}
	}

	return finalHydratedNotificationsList, nil
}
