package redis

import (
	"context"
	"strconv"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// ZSetScoreMember décrit un couple (score, member) pour une insertion ZADD batchée.
type ZSetScoreMember struct {
	Score  float64
	Member string
}

// prefetchPOIAndReviewsScript charge en 1 RTT atomique (Standalone/Sentinel) :
//   - KEYS[1] : object_cache:poi:{poiID}
//   - KEYS[2] : object_cache:poi_reviews:zset:{poiID}
//   - ARGV[1] : offset, ARGV[2] : stop (offset+limit-1), ARGV[3] : prefix object_cache:poi_review
//
// Retourne un tableau plat {poiFoundStr('0'|'1'), poiRaw, id1, raw1, id2, raw2, ...} sans nil/false ni sous-tableaux.
var prefetchPOIAndReviewsScript = goredis.NewScript(`
local poiRaw = redis.call('GET', KEYS[1])
local poiFound = '1'
if not poiRaw then
	poiFound = '0'
	poiRaw = ''
end
local out = {poiFound, poiRaw}
local ids = redis.call('ZREVRANGE', KEYS[2], tonumber(ARGV[1]), tonumber(ARGV[2]))
if #ids == 0 then
	return out
end
local prefix = ARGV[3]
local rKeys = {}
for i = 1, #ids do
	rKeys[i] = prefix .. ':' .. ids[i]
end
local raws = redis.call('MGET', unpack(rKeys))
local n = 2
for i = 1, #ids do
	n = n + 1
	out[n] = ids[i]
	n = n + 1
	local rv = raws[i]
	if not rv then
		out[n] = ''
	else
		out[n] = rv
	end
end
return out
`)

// rehydratePOIAndReviewsScript écrit en 1 commande atomique (Standalone/Sentinel) :
//   - POI optionnel (+ GEOADD optionnel si même client)
//   - Lot d'avis MsgPack (SET avec PX optionnel)
//   - ZSET multi-membres (ZADD + ZREMRANGEBYRANK + EXPIRE)
var rehydratePOIAndReviewsScript = goredis.NewScript(`
if ARGV[1] == '1' then
	local poiTtl = tonumber(ARGV[4])
	if poiTtl > 0 then
		redis.call('SET', ARGV[2], ARGV[3], 'PX', poiTtl)
	else
		redis.call('SET', ARGV[2], ARGV[3])
	end
end
if ARGV[5] == '1' then
	redis.call('GEOADD', ARGV[6], ARGV[7], ARGV[8], ARGV[9])
end
local revPrefix = ARGV[10]
local revTtl = tonumber(ARGV[11])
local revCount = tonumber(ARGV[12])
local idx = 13
if revTtl > 0 then
	for i = 1, revCount do
		redis.call('SET', revPrefix .. ':' .. ARGV[idx], ARGV[idx+1], 'PX', revTtl)
		idx = idx + 2
	end
else
	for i = 1, revCount do
		redis.call('SET', revPrefix .. ':' .. ARGV[idx], ARGV[idx+1])
		idx = idx + 2
	end
end
local zKey = ARGV[idx]
local zMax = tonumber(ARGV[idx+1])
local zTtlSec = tonumber(ARGV[idx+2])
local zCount = tonumber(ARGV[idx+3])
idx = idx + 4
if zCount > 0 then
	local zArgs = {}
	for i = 1, zCount * 2 do
		zArgs[i] = ARGV[idx]
		idx = idx + 1
	end
	redis.call('ZADD', zKey, unpack(zArgs))
	if zMax > 0 then
		redis.call('ZREMRANGEBYRANK', zKey, 0, -zMax - 1)
	end
	if zTtlSec > 0 then
		redis.call('EXPIRE', zKey, zTtlSec)
	end
end
return 1
`)

func userPOIReviewIndexCompositeKey(poiID, userID int64) string {
	var stack [48]byte
	buf := strconv.AppendInt(stack[:0], poiID, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

// PrefetchPOIAndUserReviewID récupère un POI et l'ID de l'avis d'un utilisateur en un seul pipeline Redis (1 RTT).
func PrefetchPOIAndUserReviewID(ctx context.Context, poiID, userID int64, poiDest any) (poiFound bool, reviewID int64, idxFound bool, err error) {
	if err = POIs.checkReady(); err != nil {
		return false, 0, false, err
	}
	if err = POIReviewUserIndex.checkReady(); err != nil {
		return false, 0, false, err
	}

	pipe := POIs.client.Pipeline()
	poiCmd := pipe.Get(ctx, POIs.KeyInt64(poiID))
	idxCmd := pipe.Get(ctx, POIReviewUserIndex.Key(userPOIReviewIndexCompositeKey(poiID, userID)))
	_, _ = pipe.Exec(ctx)

	poiRaw, poiErr := poiCmd.Result()
	if poiErr == nil {
		if errDec := UnmarshalMsgPackString(poiRaw, poiDest); errDec != nil {
			return false, 0, false, errDec
		}
		poiFound = true
	} else if !numan_error.Is(poiErr, ErrNotFound) {
		return false, 0, false, poiErr
	}

	idxVal, idxErr := idxCmd.Int64()
	if idxErr == nil {
		reviewID = idxVal
		idxFound = true
	} else if !numan_error.Is(idxErr, ErrNotFound) {
		return poiFound, 0, false, idxErr
	}

	return poiFound, reviewID, idxFound, nil
}

// PrefetchPOIAndReviewZSET récupère un POI et les IDs paginés du ZSET d'avis textuels en un seul pipeline Redis (1 RTT).
func PrefetchPOIAndReviewZSET(ctx context.Context, poiID int64, offset, limit int, poiDest any) (poiFound bool, idStrings []string, zsetErr error, err error) {
	if err = POIs.checkReady(); err != nil {
		return false, nil, nil, err
	}
	if err = POIReviewsByPOI.checkReady(); err != nil {
		return false, nil, nil, err
	}

	pipe := POIs.client.Pipeline()
	poiCmd := pipe.Get(ctx, POIs.KeyInt64(poiID))
	var zCmd *goredis.StringSliceCmd
	if limit > 0 {
		zCmd = pipe.ZRevRange(ctx, POIReviewsByPOI.KeyInt64(poiID), int64(offset), int64(offset+limit-1))
	}
	_, _ = pipe.Exec(ctx)

	poiRaw, poiErr := poiCmd.Result()
	if poiErr == nil {
		if errDec := UnmarshalMsgPackString(poiRaw, poiDest); errDec != nil {
			return false, nil, nil, errDec
		}
		poiFound = true
	} else if !numan_error.Is(poiErr, ErrNotFound) {
		return false, nil, nil, poiErr
	}

	if zCmd != nil {
		idStrings, zsetErr = zCmd.Result()
	}
	return poiFound, idStrings, zsetErr, nil
}

// SavePOIReviewL1Pipeline écrit l'avis, l'index utilisateur, le POI mis à jour et met à jour le ZSET en un seul pipeline (1 RTT).
func SavePOIReviewL1Pipeline(
	ctx context.Context,
	poiID, userID, reviewID int64,
	reviewData, poiData any,
	addZSETScore *float64,
	removeZSET bool,
	zsetMax int,
) error {
	if err := POIReviews.checkReady(); err != nil {
		return err
	}
	if err := POIReviewUserIndex.checkReady(); err != nil {
		return err
	}
	if err := POIs.checkReady(); err != nil {
		return err
	}

	reviewBuf, err := marshalMsgPackToBuf(reviewData)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(reviewBuf)

	poiBuf, err := marshalMsgPackToBuf(poiData)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(poiBuf)

	pipe := POIs.client.Pipeline()
	reviewCmd := pipe.Set(ctx, POIReviews.KeyInt64(reviewID), reviewBuf.Bytes(), POIReviews.DefaultTTL)
	idxCmd := pipe.Set(ctx, POIReviewUserIndex.Key(userPOIReviewIndexCompositeKey(poiID, userID)), reviewID, POIReviewUserIndex.DefaultTTL)
	poiCmd := pipe.Set(ctx, POIs.KeyInt64(poiID), poiBuf.Bytes(), POIs.DefaultTTL)

	if addZSETScore != nil && POIReviewsByPOI.IsReady() {
		zKey := POIReviewsByPOI.KeyInt64(poiID)
		member := strconv.FormatInt(reviewID, 10)
		pipe.ZAdd(ctx, zKey, goredis.Z{Score: *addZSETScore, Member: member})
		if zsetMax > 0 {
			pipe.ZRemRangeByRank(ctx, zKey, 0, -int64(zsetMax)-1)
		}
		if POIReviewsByPOI.DefaultTTL > 0 {
			pipe.Expire(ctx, zKey, POIReviewsByPOI.DefaultTTL)
		}
	} else if removeZSET && POIReviewsByPOI.IsReady() {
		member := strconv.FormatInt(reviewID, 10)
		pipe.ZRem(ctx, POIReviewsByPOI.KeyInt64(poiID), member)
	}

	if _, errExec := pipe.Exec(ctx); errExec != nil {
		return errExec
	}
	if err := reviewCmd.Err(); err != nil {
		return err
	}
	if err := idxCmd.Err(); err != nil {
		return err
	}
	if err := poiCmd.Err(); err != nil {
		return err
	}
	return nil
}

// DeletePOIReviewL1Pipeline supprime l'avis, son index utilisateur, son entrée ZSET et met à jour le POI en un seul pipeline (1 RTT).
func DeletePOIReviewL1Pipeline(
	ctx context.Context,
	poiID, userID, reviewID int64,
	poiData any,
) error {
	if err := POIReviews.checkReady(); err != nil {
		return err
	}
	if err := POIReviewUserIndex.checkReady(); err != nil {
		return err
	}
	if err := POIs.checkReady(); err != nil {
		return err
	}

	poiBuf, err := marshalMsgPackToBuf(poiData)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(poiBuf)

	pipe := POIs.client.Pipeline()
	delRevCmd := pipe.Unlink(ctx, POIReviews.KeyInt64(reviewID))
	delIdxCmd := pipe.Unlink(ctx, POIReviewUserIndex.Key(userPOIReviewIndexCompositeKey(poiID, userID)))
	if POIReviewsByPOI.IsReady() {
		pipe.ZRem(ctx, POIReviewsByPOI.KeyInt64(poiID), strconv.FormatInt(reviewID, 10))
	}
	poiCmd := pipe.Set(ctx, POIs.KeyInt64(poiID), poiBuf.Bytes(), POIs.DefaultTTL)

	if _, errExec := pipe.Exec(ctx); errExec != nil {
		return errExec
	}
	if err := delRevCmd.Err(); err != nil {
		return err
	}
	if err := delIdxCmd.Err(); err != nil {
		return err
	}
	if err := poiCmd.Err(); err != nil {
		return err
	}
	return nil
}

// PrefetchPOIAndReviewsL1 récupère en 1 seul RTT atomique (Standalone/Sentinel via Lua EVALSHA)
// le POI parent, les IDs paginés du ZSET d'avis textuels et les payloads MsgPack correspondants.
// Bascule automatiquement sur un fallback Cluster-safe (2 RTT) en mode Redis Cluster.
func PrefetchPOIAndReviewsL1(
	ctx context.Context,
	poiID int64,
	offset, limit int,
	poiDest any,
) (poiFound bool, reviewIDs []int64, rawReviews []string, foundReviews []bool, err error) {
	if err = POIs.checkReady(); err != nil {
		return false, nil, nil, nil, err
	}
	if err = POIReviewsByPOI.checkReady(); err != nil {
		return false, nil, nil, nil, err
	}
	if err = POIReviews.checkReady(); err != nil {
		return false, nil, nil, nil, err
	}

	if limit <= 0 {
		errGet := POIs.GetObjectInt64(ctx, poiID, poiDest)
		if errGet == nil {
			return true, nil, nil, nil, nil
		}
		if errGet == ErrNotFound {
			return false, nil, nil, nil, nil
		}
		return false, nil, nil, nil, errGet
	}

	client := POIs.client
	if client == POIReviewsByPOI.client && client == POIReviews.client && !redisgo.IsClusterClient(client) {
		keys := []string{
			POIs.KeyInt64(poiID),
			POIReviewsByPOI.KeyInt64(poiID),
		}
		res, errLua := prefetchPOIAndReviewsScript.Run(ctx, client, keys, offset, offset+limit-1, POIReviews.Prefix).StringSlice()
		if errLua == nil {
			if len(res) >= 2 && res[0] == "1" && len(res[1]) > 0 {
				if errDec := UnmarshalMsgPackString(res[1], poiDest); errDec != nil {
					return false, nil, nil, nil, errDec
				}
				poiFound = true
			}
			if len(res) < 4 {
				return poiFound, nil, nil, nil, nil
			}
			pairCount := (len(res) - 2) / 2
			reviewIDs = make([]int64, 0, pairCount)
			rawReviews = make([]string, 0, pairCount)
			foundReviews = make([]bool, 0, pairCount)
			for i := 2; i+1 < len(res); i += 2 {
				parsed, errParse := strconv.ParseInt(res[i], 10, 64)
				if errParse != nil {
					continue
				}
				reviewIDs = append(reviewIDs, parsed)
				rv := res[i+1]
				rawReviews = append(rawReviews, rv)
				foundReviews = append(foundReviews, len(rv) > 0)
			}
			return poiFound, reviewIDs, rawReviews, foundReviews, nil
		}
		if errLua != ErrNotFound {
			return false, nil, nil, nil, errLua
		}
	}

	// Fallback Cluster-safe (2 RTT)
	var idStrings []string
	var zsetErr error
	poiFound, idStrings, zsetErr, err = PrefetchPOIAndReviewZSET(ctx, poiID, offset, limit, poiDest)
	if err != nil {
		return false, nil, nil, nil, err
	}
	if zsetErr != nil || len(idStrings) == 0 {
		return poiFound, nil, nil, nil, nil
	}
	reviewIDs = make([]int64, 0, len(idStrings))
	for _, s := range idStrings {
		if parsed, errParse := strconv.ParseInt(s, 10, 64); errParse == nil {
			reviewIDs = append(reviewIDs, parsed)
		}
	}
	if len(reviewIDs) == 0 {
		return poiFound, nil, nil, nil, nil
	}
	rawReviews, foundReviews, errMGet := POIReviews.MGetInt64Strings(ctx, reviewIDs)
	if errMGet != nil {
		// En cas d'erreur MGET, on laisse l'appelant traiter tous les IDs comme manquants (auto-guérison L3)
		return poiFound, reviewIDs, nil, nil, nil
	}
	return poiFound, reviewIDs, rawReviews, foundReviews, nil
}

// RehydratePOIAndReviewsL1Pipeline réhydrate en 1 seule passe Redis L1 :
//   - le POI parent (optionnel) et son index spatial GEO
//   - le lot d'avis MsgPack (Object Cache)
//   - le ZSET des avis textuels (ZADD multi-membres + ZREMRANGEBYRANK + EXPIRE)
func RehydratePOIAndReviewsL1Pipeline(
	ctx context.Context,
	poiID int64,
	poiData any,
	poiLon, poiLat float64,
	hasPOI bool,
	geoIndexKey string,
	reviews []EncodedInt64Item,
	zsetMembers []ZSetScoreMember,
	zsetMax int,
) error {
	if !hasPOI && len(reviews) == 0 && len(zsetMembers) == 0 {
		return nil
	}
	if hasPOI {
		if err := POIs.checkReady(); err != nil {
			return err
		}
	}
	if len(reviews) > 0 {
		if err := POIReviews.checkReady(); err != nil {
			return err
		}
	}
	if len(zsetMembers) > 0 {
		if err := POIReviewsByPOI.checkReady(); err != nil {
			return err
		}
	}

	var client goredis.UniversalClient
	switch {
	case len(reviews) > 0:
		client = POIReviews.client
	case len(zsetMembers) > 0:
		client = POIReviewsByPOI.client
	default:
		client = POIs.client
	}

	sameObjClient := (!hasPOI || POIs.client == client) &&
		(len(reviews) == 0 || POIReviews.client == client) &&
		(len(zsetMembers) == 0 || POIReviewsByPOI.client == client)

	if sameObjClient && !redisgo.IsClusterClient(client) && len(reviews) <= 250 && len(zsetMembers) <= 250 {
		var poiRaw string
		var poiKey string
		var poiTtlMs int64
		hasPOIStr := "0"
		if hasPOI {
			poiBuf, errMarshal := marshalMsgPackToBuf(poiData)
			if errMarshal != nil {
				return errMarshal
			}
			defer releaseMsgPackBuf(poiBuf)
			rawBytes := poiBuf.Bytes()
			poiRaw = unsafe.String(unsafe.SliceData(rawBytes), len(rawBytes))
			poiKey = POIs.KeyInt64(poiID)
			poiTtlMs = POIs.DefaultTTL.Milliseconds()
			hasPOIStr = "1"
		}

		geoSameClient := hasPOI && geoIndexKey != "" && POIsGeo.IsReady() && POIsGeo.client == client
		hasGeoStr := "0"
		var geoKey, poiIDStr string
		if geoSameClient {
			hasGeoStr = "1"
			geoKey = POIsGeo.Key(geoIndexKey)
			poiIDStr = strconv.FormatInt(poiID, 10)
		}

		args := make([]any, 16+len(reviews)*2+len(zsetMembers)*2)
		args[0] = hasPOIStr
		args[1] = poiKey
		args[2] = poiRaw
		args[3] = poiTtlMs
		args[4] = hasGeoStr
		args[5] = geoKey
		args[6] = poiLon
		args[7] = poiLat
		args[8] = poiIDStr
		args[9] = POIReviews.Prefix
		args[10] = POIReviews.DefaultTTL.Milliseconds()
		args[11] = len(reviews)

		idx := 12
		for _, item := range reviews {
			args[idx] = item.ID
			args[idx+1] = unsafe.String(unsafe.SliceData(item.Data), len(item.Data))
			idx += 2
		}

		if len(zsetMembers) > 0 {
			args[idx] = POIReviewsByPOI.KeyInt64(poiID)
			args[idx+1] = zsetMax
			args[idx+2] = int64(POIReviewsByPOI.DefaultTTL.Seconds())
			args[idx+3] = len(zsetMembers)
			idx += 4
			for _, zm := range zsetMembers {
				args[idx] = zm.Score
				args[idx+1] = zm.Member
				idx += 2
			}
		} else {
			args[idx] = ""
			args[idx+1] = 0
			args[idx+2] = 0
			args[idx+3] = 0
		}

		errLua := rehydratePOIAndReviewsScript.Run(ctx, client, nil, args...).Err()
		if errLua == nil {
			if hasPOI && geoIndexKey != "" && !geoSameClient && POIsGeo.IsReady() {
				if errGeo := POIsGeo.GeoAdd(ctx, geoIndexKey, poiLon, poiLat, poiID); errGeo != nil {
					return errGeo
				}
			}
			return nil
		}
		if errLua != goredis.Nil {
			return errLua
		}
	}

	// Fallback Cluster-safe / multi-clients / gros lots
	if hasPOI {
		if err := POIs.SetObjectInt64(ctx, poiID, poiData); err != nil {
			return err
		}
		if geoIndexKey != "" && POIsGeo.IsReady() {
			if err := POIsGeo.GeoAdd(ctx, geoIndexKey, poiLon, poiLat, poiID); err != nil {
				return err
			}
		}
	}
	if len(reviews) > 0 {
		if err := POIReviews.SetManyRaw(ctx, reviews); err != nil {
			return err
		}
	}
	if len(zsetMembers) > 0 {
		zKey := POIReviewsByPOI.KeyInt64(poiID)
		zArgs := make([]goredis.Z, len(zsetMembers))
		for i, zm := range zsetMembers {
			zArgs[i] = goredis.Z{Score: zm.Score, Member: zm.Member}
		}
		pipe := POIReviewsByPOI.client.Pipeline()
		pipe.ZAdd(ctx, zKey, zArgs...)
		if zsetMax > 0 {
			pipe.ZRemRangeByRank(ctx, zKey, 0, -int64(zsetMax)-1)
		}
		if POIReviewsByPOI.DefaultTTL > 0 {
			pipe.Expire(ctx, zKey, POIReviewsByPOI.DefaultTTL)
		}
		if _, errExec := pipe.Exec(ctx); errExec != nil {
			return errExec
		}
	}
	return nil
}
