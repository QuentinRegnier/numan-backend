package redis

import (
	"context"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	goredis "github.com/redis/go-redis/v9"
)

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
