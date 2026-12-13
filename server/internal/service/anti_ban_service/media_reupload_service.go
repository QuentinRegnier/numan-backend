package anti_ban_service

import (
	"context"
	"fmt"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// MediaReuploadMatch décrit une correspondance perceptuelle entre un média nouvellement uploadé
// et un média associé à un compte précédemment hard-banni.
type MediaReuploadMatch struct {
	Matched             bool
	MatchedBannedUserID int64
	MatchedBlobID       int64
	ExactSHA256         bool
	PDQHammingDistance  int
	AlertReportID       int64
}

// CheckMediaAgainstBannedUsers compare l'empreinte visuelle (SHA-256 + PDQ pHash dans content.media_visual_index)
// d'un média d'un nouveau compte aux médias associés à des comptes hard-bannis.
// En cas de correspondance, place silencieusement le compte en quarantaine et ouvre une alerte modération.
func CheckMediaAgainstBannedUsers(ctx context.Context, userID, mediaID int64) (MediaReuploadMatch, error) {
	if userID <= 0 || mediaID <= 0 || pgInfra.ReadDB() == nil {
		return MediaReuploadMatch{PDQHammingDistance: -1}, nil
	}

	mediaRec, errMedia := postgres.FuncGetMedia(ctx, mediaID)
	if errMedia != nil || mediaRec.BlobID <= 0 {
		return MediaReuploadMatch{PDQHammingDistance: -1}, nil
	}

	visIdx, errIdx := postgres.FuncGetMediaVisualIndexByBlob(ctx, mediaRec.BlobID)
	if errIdx != nil || (len(visIdx.PDQHash) != 32 && strings.TrimSpace(visIdx.SHA256) == "") {
		return MediaReuploadMatch{PDQHammingDistance: -1}, nil
	}

	threshold := variables.BannedMediaPDQHammingThreshold
	if threshold <= 0 {
		threshold = 31
	}
	maxPages := variables.BannedMediaPDQScanMaxPages
	if maxPages <= 0 {
		maxPages = 20
	}
	pageSize := variables.BannedMediaPDQScanPageSize
	if pageSize <= 0 {
		pageSize = 500
	}

	var afterBlobID int64
	for page := 0; page < maxPages; page++ {
		candidates, errList := postgres.FuncListBannedUserMediaPDQ(ctx, afterBlobID, pageSize)
		if errList != nil {
			numan_log.Warn(ctx).Err(errList).Dep(numan_log.DepPostgres).Int64(numan_log.LogKeyUserID, userID).MediaID(mediaID).Msg("ban_evasion_media_pdq_scan_failed")
			return MediaReuploadMatch{PDQHammingDistance: -1}, errList
		}
		if len(candidates) == 0 {
			break
		}
		for _, cand := range candidates {
			afterBlobID = cand.BlobID
			if cand.OwnerID == userID {
				continue
			}

			exactSHA := visIdx.SHA256 != "" && strings.EqualFold(visIdx.SHA256, cand.SHA256)
			dist := vision_service.PDQHammingDistance(visIdx.PDQHash, cand.PDQHash)

			if exactSHA || (dist >= 0 && dist <= threshold) {
				match := MediaReuploadMatch{
					Matched:             true,
					MatchedBannedUserID: cand.OwnerID,
					MatchedBlobID:       cand.BlobID,
					ExactSHA256:         exactSHA,
					PDQHammingDistance:  dist,
				}
				applySilentQuarantineForMediaMatch(ctx, userID, mediaID, &match)
				return match, nil
			}
		}
		if len(candidates) < pageSize {
			break
		}
	}

	return MediaReuploadMatch{PDQHammingDistance: -1}, nil
}

func applySilentQuarantineForMediaMatch(ctx context.Context, userID, mediaID int64, match *MediaReuploadMatch) {
	// 1. Abaisse silencieusement le TrustScore L1 en zone de quarantaine (< TrustThresholdStandard)
	if userLite, errLite := cache_service.GetUserLite(ctx, userID); errLite == nil && userLite.ID > 0 {
		if userLite.TrustScore > variables.TrustScoreSilentQuarantine {
			userLite.TrustScore = variables.TrustScoreSilentQuarantine
			if redis.UsersLite != nil && redis.UsersLite.IsReady() {
				if errSet := redis.UsersLite.SetObject(ctx, userID, userLite); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("ban_evasion_media_quarantine_cache_failed")
				}
			}
		}
	}

	// 2. Génère une alerte prioritaire dans la file de modération Admin
	signals := []string{"banned_media_phash_match"}
	if match.ExactSHA256 {
		signals = append(signals, "exact_sha256_match")
	}
	detail := fmt.Sprintf("media_id=%d matched banned_user_id=%d blob_id=%d hamming=%d",
		mediaID, match.MatchedBannedUserID, match.MatchedBlobID, match.PDQHammingDistance)
	match.AlertReportID = RaiseModerationEvasionAlert(ctx, userID, 90, signals, detail)

	numan_log.Warn(ctx).
		Int64(numan_log.LogKeyUserID, userID).
		MediaID(mediaID).
		Int64("matched_banned_user_id", match.MatchedBannedUserID).
		Int("hamming_distance", match.PDQHammingDistance).
		Bool("exact_sha256", match.ExactSHA256).
		Msg("ban_evasion_media_reupload_detected")
}
