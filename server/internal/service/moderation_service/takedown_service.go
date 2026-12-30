package moderation_service

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

type loadedTargetSnapshot struct {
	AuthorUserID int64
	MediaIDs     []int64
	Post         *post_models.PostPayload
	Comment      *comment_models.CommentPayload
	Message      *message_models.MessagePayload
	Media        *media_models.MediaPayload
	POI          *map_models.POIPayload
	POIReview    *map_models.POIReviewPayload
	SnapshotJSON json.RawMessage
}

// ReportTargetToLegalHoldTarget converts moderation ReportTarget* constants into moderation.legal_holds.target_type values.
func ReportTargetToLegalHoldTarget(reportTarget int) int16 {
	switch reportTarget {
	case variables.ReportTargetPost:
		return compliance_models.LegalHoldTargetPost
	case variables.ReportTargetUser:
		return compliance_models.LegalHoldTargetUser
	case variables.ReportTargetComment:
		return compliance_models.LegalHoldTargetComment
	case variables.ReportTargetMessage:
		return compliance_models.LegalHoldTargetMessage
	case variables.ReportTargetMedia:
		return compliance_models.LegalHoldTargetMedia
	case variables.ReportTargetConversation:
		return compliance_models.LegalHoldTargetConversation
	case variables.ReportTargetPOI:
		return compliance_models.LegalHoldTargetPOI
	case variables.ReportTargetPOIReview:
		return compliance_models.LegalHoldTargetPOIReview
	default:
		return compliance_models.LegalHoldTargetPost
	}
}

// ReportTargetToLCENEntity converts moderation ReportTarget* constants into compliance.lcen_activity_logs.entity_type values.
func ReportTargetToLCENEntity(reportTarget int) int16 {
	switch reportTarget {
	case variables.ReportTargetPost:
		return compliance_models.LCENEntityPost
	case variables.ReportTargetComment:
		return compliance_models.LCENEntityComment
	case variables.ReportTargetMessage:
		return compliance_models.LCENEntityMessage
	case variables.ReportTargetMedia:
		return compliance_models.LCENEntityMedia
	case variables.ReportTargetConversation:
		return compliance_models.LCENEntityConversation
	case variables.ReportTargetUser:
		return compliance_models.LCENEntityUser
	case variables.ReportTargetPOI:
		return compliance_models.LCENEntityPOI
	case variables.ReportTargetPOIReview:
		return compliance_models.LCENEntityPOIReview
	default:
		return compliance_models.LCENEntityReport
	}
}

// TakedownIllicitContentService performs a full multi-tier takedown (L1 + L2 + L3) for any supported
// content entity (Post, Comment, Message, Media, POI, POIReview).
// When the content is classified as severely illicit (LCEN art. 6 VI / Décret 2022-1567 / DSA Art. 18),
// it snapshots the JSON payload into PostgreSQL `moderation.legal_holds` (NEVER MinIO) and seals
// associated binary media files into `minio-legal-vault` BEFORE removing the content from active storage.
func TakedownIllicitContentService(
	ctx context.Context,
	moderatorID int64,
	input moderation_models.TakedownContentInput,
) (moderation_models.TakedownContentOutput, error) {
	if moderatorID <= 0 {
		return moderation_models.TakedownContentOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification modérateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return moderation_models.TakedownContentOutput{}, errVal
	}

	nowMs := domain.NowMillis()
	isSevere := input.SevereIllicit || moderation_models.IsSevereIllicitCategory(input.DSACategory)
	snap := loadTargetForTakedown(ctx, input.TargetType, input.TargetID, isSevere)

	out := moderation_models.TakedownContentOutput{
		TargetType:   input.TargetType,
		TargetID:     input.TargetID,
		AuthorUserID: snap.AuthorUserID,
		TakenDownAt:  nowMs,
	}

	// 1. Severe illicit content preservation (LCEN art. 6 VI / Décret 2022-1567) BEFORE active removal.
	// STRICT COST & CNIL RULE: JSON snapshot goes ONLY into PostgreSQL moderation.legal_holds.snapshot_json;
	// minio-legal-vault stores ONLY binary media files.
	if isSevere {
		holdID := pkg.SafeGenerateID()
		vaultPaths := sealMediaListToLegalVault(ctx, snap.MediaIDs, snap.Media, "illicit", holdID)

		var expiresAt int64
		retention := variables.IllicitContentVaultRetention
		if retention > 0 {
			expiresAt = nowMs + retention.Milliseconds()
		} else {
			// Dynamic retention == 0s -> immediately eligible on next compliance purge cron
			expiresAt = nowMs
		}

		legalHoldTarget := ReportTargetToLegalHoldTarget(input.TargetType)
		var postID int64
		if input.TargetType == variables.ReportTargetPost {
			postID = input.TargetID
		}
		caseRef := input.CaseRef
		if caseRef == "" && input.DSACategory != "" {
			caseRef = fmt.Sprintf("DSA-ILLICIT-%s-%d", strings.ToUpper(input.DSACategory), holdID)
		}

		holdRec := compliance_models.LegalHoldRecord{
			ID:              holdID,
			TargetType:      legalHoldTarget,
			TargetID:        input.TargetID,
			PostID:          postID,
			Reason:          input.Reason,
			CaseRef:         caseRef,
			CreatedBy:       moderatorID,
			SnapshotJSON:    snap.SnapshotJSON,
			VaultMediaPaths: vaultPaths,
			ExpiresAt:       expiresAt,
			CreatedAt:       nowMs,
		}
		if errHold := postgres.FuncCreateLegalHold(ctx, holdRec); errHold != nil {
			return moderation_models.TakedownContentOutput{}, errHold
		}
		out.PreservedInVault = true
		out.LegalHoldID = holdID
		out.VaultMediaPaths = vaultPaths
	}

	// 2. Full multi-tier removal (L1 + L2 + L3 via Write-Behind)
	if errRemove := executeMultiEntityRemoval(ctx, input.TargetType, input.TargetID, snap, nowMs); errRemove != nil {
		return moderation_models.TakedownContentOutput{}, errRemove
	}

	// 3. Asynchronous LCEN technical activity log (PostgreSQL ONLY)
	compliance_service.RecordLCENEvent(
		ctx,
		moderatorID,
		0,
		compliance_models.LCENActionModerationTakedown,
		ReportTargetToLCENEntity(input.TargetType),
		input.TargetID,
	)

	// 4. Optional immediate author suspension/hard-ban (L1 TrustScore=0 + session revocation + L3 Write-Behind)
	if input.BlockAuthor && snap.AuthorUserID > 0 {
		if errBan := blockAuthorOnTakedown(ctx, snap.AuthorUserID, input.TargetID, input.Reason, nowMs); errBan != nil {
			numan_log.Warn(ctx).
				Err(errBan).
				TargetUserID(snap.AuthorUserID).
				Msg("takedown_author_block_failed")
		} else {
			out.AuthorBlocked = true
		}
	}

	numan_log.Info(ctx).
		Int("target_type", input.TargetType).
		Int64("target_id", input.TargetID).
		Bool("preserved_in_vault", out.PreservedInVault).
		Bool("author_blocked", out.AuthorBlocked).
		Action(numan_log.ActionSoftDelete).
		Msg("moderation_content_takedown_executed")

	return out, nil
}

// applyMultiEntityContentTakedown replaces the legacy L1-only Post soft-delete in ticket closure
// so sanctioning a ticket cleanly removes Posts, Comments, Messages, Media, POIs, and POIReviews across L1/L2/L3.
func applyMultiEntityContentTakedown(ctx context.Context, actorID int64, targetType int, targetID int64) {
	if targetID <= 0 {
		return
	}
	nowMs := domain.NowMillis()
	snap := loadTargetForTakedown(ctx, targetType, targetID, false)
	if err := executeMultiEntityRemoval(ctx, targetType, targetID, snap, nowMs); err != nil {
		numan_log.Warn(ctx).
			Err(err).
			Int("target_type", targetType).
			Int64("target_id", targetID).
			Msg("ticket_closure_takedown_failed")
	}
	if actorID > 0 {
		compliance_service.RecordLCENEvent(
			ctx,
			actorID,
			0,
			compliance_models.LCENActionModerationTakedown,
			ReportTargetToLCENEntity(targetType),
			targetID,
		)
	}
}

func loadTargetForTakedown(ctx context.Context, targetType int, targetID int64, needSnapshot bool) loadedTargetSnapshot {
	var snap loadedTargetSnapshot

	switch targetType {
	case variables.ReportTargetPost:
		post, err := object_cache_service.GetPostFromObjectCache(ctx, targetID)
		if err != nil || post.ID == 0 {
			if postsPg, errPg := postgres.FuncLoadPosts(ctx, []int64{targetID}, 1, 0); errPg == nil && len(postsPg) > 0 {
				post = postsPg[0]
			}
		}
		if post.ID > 0 {
			snap.Post = &post
			snap.AuthorUserID = post.UserID
			snap.MediaIDs = append([]int64(nil), post.MediaIDs...)
			if needSnapshot {
				if raw, errM := json.Marshal(post); errM == nil {
					snap.SnapshotJSON = raw
				}
			}
		}

	case variables.ReportTargetComment:
		comment, err := object_cache_service.GetCommentFromObjectCache(ctx, targetID)
		if err != nil || comment.ID == 0 {
			// Fallback L3 PostgreSQL en cas d'éviction L1 afin de toujours résoudre PostID et
			// garantir la décrémentation exacte de comment_count en L1/L2/L3 lors du takedown.
			if pgComment, errPg := postgres.FuncGetComment(ctx, targetID); errPg == nil && pgComment.ID > 0 {
				comment = pgComment
				err = nil
			}
		}
		if err == nil && comment.ID > 0 {
			snap.Comment = &comment
			snap.AuthorUserID = comment.UserID
			if needSnapshot {
				if raw, errM := json.Marshal(comment); errM == nil {
					snap.SnapshotJSON = raw
				}
			}
		}

	case variables.ReportTargetMessage:
		msg, err := object_cache_service.GetMessageFromObjectCache(ctx, targetID)
		if err == nil && msg.ID > 0 {
			snap.Message = &msg
			snap.AuthorUserID = msg.SenderID
			snap.MediaIDs = extractMediaIDsFromAttachments(msg.Attachments)
			if needSnapshot {
				if raw, errM := json.Marshal(msg); errM == nil {
					snap.SnapshotJSON = raw
				}
			}
		}

	case variables.ReportTargetMedia:
		med, err := object_cache_service.GetMediaFromObjectCache(ctx, targetID)
		if err != nil || med.ID == 0 {
			if medPg, errPg := postgres.FuncGetMedia(ctx, targetID); errPg == nil && medPg.ID > 0 {
				med = medPg
			}
		}
		if med.ID > 0 {
			snap.Media = &med
			snap.AuthorUserID = med.OwnerID
			snap.MediaIDs = []int64{med.ID}
			if needSnapshot {
				if raw, errM := json.Marshal(med); errM == nil {
					snap.SnapshotJSON = raw
				}
			}
		}

	case variables.ReportTargetPOI:
		poi, err := object_cache_service.GetPOIFromObjectCache(ctx, targetID)
		if err == nil && poi.ID > 0 {
			snap.POI = &poi
			snap.MediaIDs = append([]int64(nil), poi.MediaIDs...)
			if needSnapshot {
				if raw, errM := json.Marshal(poi); errM == nil {
					snap.SnapshotJSON = raw
				}
			}
		}

	case variables.ReportTargetPOIReview:
		rev, err := object_cache_service.GetPOIReviewFromObjectCache(ctx, targetID)
		if err == nil && rev.ID > 0 {
			snap.POIReview = &rev
			snap.AuthorUserID = rev.UserID
			if needSnapshot {
				if raw, errM := json.Marshal(rev); errM == nil {
					snap.SnapshotJSON = raw
				}
			}
		}
	}

	if needSnapshot && len(snap.SnapshotJSON) == 0 {
		fallback, _ := json.Marshal(map[string]any{
			"target_type": targetType,
			"target_id":   targetID,
			"captured_at": domain.NowMillis(),
		})
		snap.SnapshotJSON = fallback
	}

	return snap
}

func executeMultiEntityRemoval(ctx context.Context, targetType int, targetID int64, snap loadedTargetSnapshot, nowMs int64) error {
	switch targetType {
	case variables.ReportTargetPost:
		postPayload := post_models.PostPayload{
			ID:         targetID,
			Visibility: variables.PostVisibilitySoftDeleted,
			UpdatedAt:  nowMs,
		}
		if snap.Post != nil {
			postPayload = *snap.Post
			postPayload.Visibility = variables.PostVisibilitySoftDeleted
			postPayload.UpdatedAt = nowMs
		}
		// 1. Tombstone L1 + purge profile timeline + comments L1 + LSH + MOST + media L1
		if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(targetID).Msg("takedown_post_tombstone_cache_failed")
		}
		if postPayload.UserID > 0 {
			if errProf := cache_service.RemovePostFromUserProfile(ctx, postPayload.UserID, targetID); errProf != nil {
				numan_log.Warn(ctx).Err(errProf).Dep(numan_log.DepRedis).PostID(targetID).Msg("takedown_post_author_timeline_evict_failed")
			}
		}
		object_cache_service.PurgePostCommentsFromL1(ctx, targetID)
		if errVec := algorithm_service.PurgePostVectors(ctx, targetID); errVec != nil {
			numan_log.Warn(ctx).Err(errVec).Dep(numan_log.DepRedis).PostID(targetID).Msg("takedown_post_vector_purge_failed")
		}
		cache_service.EvictPostFromPublicTrends(ctx, postPayload)
		if errDel := object_cache_service.DeleteMediaBatchFromObjectCache(ctx, postPayload.MediaIDs); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).PostID(targetID).Msg("takedown_post_media_cache_evict_failed")
		}
		// 2. Write-Behind cascade to L2 Mongo + L3 Postgres
		return redis.EnqueueDB(ctx, targetID, 0, redis.EntityPost, redis.ActionDelete, postPayload, redis.TargetAll)

	case variables.ReportTargetComment:
		commentPayload := comment_models.CommentPayload{
			ID:         targetID,
			Visibility: -1,
		}
		if snap.Comment != nil {
			commentPayload = *snap.Comment
			commentPayload.Visibility = -1
		}
		if errDel := object_cache_service.DeleteCommentFromObjectCache(ctx, targetID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).CommentID(targetID).Msg("takedown_comment_cache_evict_failed")
		}
		if commentPayload.PostID > 0 {
			if errRem := object_cache_service.RemoveCommentFromZSET(ctx, commentPayload.PostID, targetID); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).CommentID(targetID).PostID(commentPayload.PostID).Msg("takedown_comment_zset_remove_failed")
			}
			if postPayload, errPost := object_cache_service.GetPostFromObjectCache(ctx, commentPayload.PostID); errPost == nil && postPayload.ID > 0 {
				if postPayload.CommentCount > 0 {
					postPayload.CommentCount--
				}
				if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("takedown_comment_post_count_cache_update_failed")
				}
				cache_service.UpdatePostRecommendationScore(ctx, postPayload)
			}
		}
		return redis.EnqueueDB(ctx, targetID, commentPayload.PostID, redis.EntityComment, redis.ActionDelete, commentPayload, redis.TargetAll)

	case variables.ReportTargetMessage:
		msgPayload := message_models.MessagePayload{
			ID:         targetID,
			Visibility: false,
			UpdatedAt:  nowMs,
		}
		if snap.Message != nil {
			msgPayload = *snap.Message
			msgPayload.Visibility = false
			msgPayload.UpdatedAt = nowMs
		}
		if errDel := object_cache_service.DeleteMessageFromObjectCache(ctx, targetID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MessageID(targetID).Msg("takedown_message_cache_evict_failed")
		}
		if msgPayload.ConversationID > 0 {
			if errRem := redis.MessagesIndex.ZRem(ctx, msgPayload.ConversationID, strconv.FormatInt(targetID, 10)); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).MessageID(targetID).ConversationID(msgPayload.ConversationID).Msg("takedown_message_index_remove_failed")
			}
		}
		if errQ := redis.EnqueueDB(ctx, targetID, msgPayload.ConversationID, redis.EntityMessage, redis.ActionDelete, msgPayload, redis.TargetAll); errQ != nil {
			return errQ
		}
		if msgPayload.ConversationID > 0 {
			bgCtx := numan_log.DetachContext(ctx)
			go func(m message_models.MessagePayload) {
				if errWS := realtime_service.BroadcastToConversation(bgCtx, m.ConversationID, "message.deleted", m); errWS != nil {
					numan_log.Warn(bgCtx).Err(errWS).Dep(numan_log.DepWebSocket).ConversationID(m.ConversationID).MessageID(m.ID).Msg("takedown_message_ws_broadcast_failed")
				}
			}(msgPayload)
		}
		return nil

	case variables.ReportTargetMedia:
		mediaPayload := media_models.MediaPayload{
			ID:         targetID,
			Visibility: variables.MediaVisibilityRejected,
			UpdatedAt:  nowMs,
		}
		if snap.Media != nil {
			mediaPayload = *snap.Media
			mediaPayload.Visibility = variables.MediaVisibilityRejected
			mediaPayload.UpdatedAt = nowMs
		}
		if errDel := object_cache_service.DeleteMediaFromObjectCache(ctx, targetID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MediaID(targetID).Msg("takedown_media_cache_evict_failed")
		}
		return redis.EnqueueDB(ctx, targetID, mediaPayload.OwnerID, redis.EntityMedia, redis.ActionUpdate, mediaPayload, redis.TargetAll)

	case variables.ReportTargetPOI:
		if errDel := object_cache_service.DeletePOIsFromObjectCache(ctx, []int64{targetID}); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Entity("poi", targetID).Msg("takedown_poi_cache_evict_failed")
		}
		object_cache_service.PurgePOIReviewsFromL1(ctx, targetID)
		delPayload := map[string]any{
			"id":         targetID,
			"visibility": variables.POIVisibilitySoftDeleted,
			"updated_at": nowMs,
		}
		return redis.EnqueueDB(ctx, targetID, targetID, redis.EntityPOI, redis.ActionDelete, delPayload, redis.TargetPostgres)

	case variables.ReportTargetPOIReview:
		if errDel := object_cache_service.DeletePOIReviewFromObjectCache(ctx, targetID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Entity("poi_review", targetID).Msg("takedown_poi_review_cache_evict_failed")
		}
		var poiID, userID int64
		if snap.POIReview != nil {
			poiID = snap.POIReview.POIID
			userID = snap.POIReview.UserID
			if poiID > 0 {
				if errRem := object_cache_service.RemoveTextReviewFromZSET(ctx, poiID, targetID); errRem != nil {
					numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).Entity("poi_review", targetID).Int64("poi_id", poiID).Msg("takedown_poi_review_zset_remove_failed")
				}
				if userID > 0 {
					if errDelIdx := object_cache_service.DeleteUserPOIReviewID(ctx, poiID, userID); errDelIdx != nil {
						numan_log.Warn(ctx).Err(errDelIdx).Dep(numan_log.DepRedis).Entity("poi_review", targetID).TargetUserID(userID).Msg("takedown_poi_review_user_index_evict_failed")
					}
				}
			}
		}
		delPayload := map[string]any{
			"id":         targetID,
			"poi_id":     poiID,
			"user_id":    userID,
			"visibility": variables.POIReviewVisibilitySoftDeleted,
			"updated_at": nowMs,
		}
		return redis.EnqueueDB(ctx, targetID, poiID, redis.EntityPOIReview, redis.ActionDelete, delPayload, redis.TargetPostgres)

	default:
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Type de cible non supporté pour le retrait.", nil)
	}
}

func sealMediaListToLegalVault(
	ctx context.Context,
	mediaIDs []int64,
	preloaded *media_models.MediaPayload,
	prefix string,
	refID int64,
) []string {
	if len(mediaIDs) == 0 && preloaded == nil {
		return nil
	}
	seen := make(map[int64]struct{}, len(mediaIDs)+1)
	var vaultPaths []string

	copyOne := func(med media_models.MediaPayload) {
		if med.ID <= 0 || strings.TrimSpace(med.StoragePath) == "" {
			return
		}
		if _, dup := seen[med.ID]; dup {
			return
		}
		seen[med.ID] = struct{}{}
		vPath, _, errCopy := media_service.CopyToLegalVault(ctx, med.StoragePath, prefix, refID, med.ID)
		if errCopy != nil {
			numan_log.Warn(ctx).
				Err(errCopy).
				Dep(numan_log.DepMinIO).
				MediaID(med.ID).
				Int64("ref_id", refID).
				Msg("legal_vault_media_copy_failed")
			return
		}
		vaultPaths = append(vaultPaths, vPath)
	}

	if preloaded != nil {
		copyOne(*preloaded)
	}
	for _, mid := range mediaIDs {
		if mid <= 0 {
			continue
		}
		if _, dup := seen[mid]; dup {
			continue
		}
		med, err := object_cache_service.GetMediaFromObjectCache(ctx, mid)
		if err != nil || med.ID == 0 || med.StoragePath == "" {
			medPg, errPg := postgres.FuncGetMedia(ctx, mid)
			if errPg != nil || medPg.ID == 0 {
				continue
			}
			med = medPg
		}
		copyOne(med)
	}
	return vaultPaths
}

func extractMediaIDsFromAttachments(att map[string]any) []int64 {
	if len(att) == 0 {
		return nil
	}
	var ids []int64
	parseAnyInt64 := func(v any) int64 {
		switch val := v.(type) {
		case int64:
			return val
		case int:
			return int64(val)
		case float64:
			return int64(val)
		case string:
			if parsed, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
				return parsed
			}
		}
		return 0
	}

	if single, ok := att["media_id"]; ok {
		if id := parseAnyInt64(single); id > 0 {
			ids = append(ids, id)
		}
	}
	if list, ok := att["media_ids"]; ok {
		switch arr := list.(type) {
		case []int64:
			for _, id := range arr {
				if id > 0 {
					ids = append(ids, id)
				}
			}
		case []any:
			for _, item := range arr {
				if id := parseAnyInt64(item); id > 0 {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
}

func blockAuthorOnTakedown(ctx context.Context, targetUserID int64, sourceTargetID int64, reason string, nowMs int64) error {
	if targetUserID <= 0 {
		return nil
	}
	// 1. Force TrustScore = HardBan in L1 Speed Cache
	if userLite, errLite := cache_service.GetUserLite(ctx, targetUserID); errLite == nil && userLite.ID > 0 {
		userLite.TrustScore = variables.TrustScoreHardBan
		if errSet := redis.UsersLite.SetObject(ctx, targetUserID, userLite); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("takedown_user_lite_ban_cache_update_failed")
		}
	}
	// 2. Revoke active sessions in L1 & Write-Behind L3/L2
	if sessions, errSess := postgres.FuncLoadAllUserSessions(ctx, targetUserID); errSess == nil {
		for _, sess := range sessions {
			idxKey := fmt.Sprintf("%d:%s", targetUserID, sess.FirebaseInstallationID)
			if errDel := redis.Sessions.DeleteObject(ctx, sess.ID); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).SessionID(sess.ID).TargetUserID(targetUserID).Msg("takedown_session_cache_evict_failed")
			}
			if errIdx := redis.SessionIndexes.DeletePrimitive(ctx, idxKey); errIdx != nil {
				numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).SessionID(sess.ID).TargetUserID(targetUserID).Msg("takedown_session_index_evict_failed")
			}
			if errEnq := redis.EnqueueDB(ctx, sess.ID, targetUserID, redis.EntitySession, redis.ActionDelete, sess, redis.TargetAll); errEnq != nil {
				numan_log.Error(ctx).Err(errEnq).Dep(numan_log.DepRedis).Entity(string(redis.EntitySession), sess.ID).Action(numan_log.ActionDelete).SessionID(sess.ID).TargetUserID(targetUserID).Msg("takedown_session_revoke_enqueue_failed")
			}
		}
	}
	// 3. Invalidate L1 UsersAuth (patch partiel -> jamais de SetObject partiel) & persist banned flag via Write-Behind
	if errInv := cache_service.InvalidateUserAuthCache(ctx, targetUserID); errInv != nil {
		numan_log.Warn(ctx).Err(errInv).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("takedown_user_auth_cache_invalidate_failed")
	}
	banPatch := map[string]any{
		"id":                 targetUserID,
		"banned":             true,
		"trust_score":        variables.TrustScoreHardBan,
		"last_infraction_at": nowMs,
		"updated_at":         nowMs,
	}
	if errQ := redis.EnqueueDB(ctx, targetUserID, targetUserID, redis.EntityUser, redis.ActionUpdate, banPatch, redis.TargetAll); errQ != nil {
		return errQ
	}
	if errTrust := PublishTrustScoreEvent(ctx, targetUserID, variables.TrustTriggerMajorInfraction, sourceTargetID, reason); errTrust != nil {
		numan_log.Warn(ctx).Err(errTrust).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("takedown_trust_score_publish_failed")
	}
	return nil
}
