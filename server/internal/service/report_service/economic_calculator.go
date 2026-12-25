package report_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// targetMetadata regroupe en une seule passe cache toutes les métadonnées nécessaires au scoring d'une cible.
type targetMetadata struct {
	targetID      int64
	economicValue float64
	ownerID       int64
	iaScore       float64
	authorTrust   float64
	hasTrust      bool
	post          post_models.PostPayload
	hasPost       bool
}

func fillMetadataFromPost(ctx context.Context, meta *targetMetadata, p post_models.PostPayload) {
	viewsValue := float64(p.ViewCount) * variables.ReportScoreViewMultiplier
	likesValue := float64(p.LikeCount) * variables.ReportScoreLikeMultiplier
	commentsValue := float64(p.CommentCount) * variables.ReportScoreCommentMultiplier
	dwellSeconds := p.TelemetryDwellSum / 1000.0
	dwellValue := dwellSeconds * variables.ReportScoreDwellMultiplier
	meta.economicValue = viewsValue + likesValue + commentsValue + dwellValue

	if p.ID != 0 {
		meta.ownerID = p.UserID
		meta.post = p
		meta.hasPost = true
		if p.IAScoreMax > 0 {
			meta.iaScore = p.IAScoreMax
		} else {
			for _, mID := range p.MediaIDs {
				if med, errMed := object_cache_service.GetMediaFromObjectCache(ctx, mID); errMed == nil && med.IAScore > meta.iaScore {
					meta.iaScore = med.IAScore
				}
			}
		}
	}
}

// resolveTargetMetadata charge une seule fois l'entité cible depuis le cache L1 pour en extraire
// sa valeur économique, l'identifiant de son propriétaire, son score IA et (pour un User) son TrustScore.
func resolveTargetMetadata(ctx context.Context, targetType int, targetID int64) targetMetadata {
	meta := targetMetadata{targetID: targetID}

	switch targetType {
	case variables.ReportTargetUser:
		meta.ownerID = targetID
		followerCount := cache_service.GetFollowerCount(ctx, targetID)
		meta.economicValue = float64(followerCount) * variables.ReportScoreFollowerMultiplier

		if targetUserLite, errCache := cache_service.GetUserLite(ctx, targetID); errCache == nil {
			switch targetUserLite.Grade {
			case 1: // Certifié
				meta.economicValue += variables.ReportScoreCertifiedBonus
			case 2: // Partenaire (Monétisé)
				meta.economicValue += variables.ReportScorePartnerBonus
			case 3, 4: // Staff / Admin
				meta.economicValue += variables.ReportScoreStaffBonus
			}
			if targetUserLite.TrustScore > 0 {
				meta.authorTrust = targetUserLite.TrustScore
				meta.hasTrust = true
			}
		}

	case variables.ReportTargetPost:
		if p, errCache := object_cache_service.GetPostFromObjectCache(ctx, targetID); errCache == nil {
			fillMetadataFromPost(ctx, &meta, p)
		}

	case variables.ReportTargetComment:
		if c, errCache := object_cache_service.GetCommentFromObjectCache(ctx, targetID); errCache == nil {
			meta.economicValue = float64(c.LikeCount) * variables.ReportScoreCommentLikeMultiplier
			if c.ID != 0 {
				meta.ownerID = c.UserID
			}
		}

	case variables.ReportTargetMessage:
		if m, errCache := object_cache_service.GetMessageFromObjectCache(ctx, targetID); errCache == nil && m.ID != 0 {
			meta.ownerID = m.SenderID
			if m.Attachments != nil {
				if rawScore, ok := m.Attachments["ia_score"].(float64); ok && rawScore > 0 {
					meta.iaScore = rawScore
				} else {
					var mediaID int64
					switch v := m.Attachments["media_id"].(type) {
					case float64:
						mediaID = int64(v)
					case int64:
						mediaID = v
					}
					if mediaID > 0 {
						if med, errMed := object_cache_service.GetMediaFromObjectCache(ctx, mediaID); errMed == nil {
							meta.iaScore = med.IAScore
						}
					}
				}
			}
		}
	}

	return meta
}

// resolveTargetMetadataBatch charge en un seul MGET tous les posts lorsque targetType == ReportTargetPost
// et len(targetIDs) > 1, évitant N allers-retours séquentiels Redis.
func resolveTargetMetadataBatch(ctx context.Context, targetType int, targetIDs []int64) ([]targetMetadata, float64) {
	metas := make([]targetMetadata, len(targetIDs))
	totalEco := 0.0

	if targetType == variables.ReportTargetPost && len(targetIDs) > 1 {
		postsMap, errBatch := object_cache_service.GetPostsFromObjectCacheBatch(ctx, targetIDs)
		if errBatch == nil {
			for i, id := range targetIDs {
				m := targetMetadata{targetID: id}
				if p, ok := postsMap[id]; ok {
					fillMetadataFromPost(ctx, &m, p)
				}
				metas[i] = m
				totalEco += m.economicValue
			}
			return metas, totalEco
		}
	}

	for i, id := range targetIDs {
		m := resolveTargetMetadata(ctx, targetType, id)
		metas[i] = m
		totalEco += m.economicValue
	}
	return metas, totalEco
}
