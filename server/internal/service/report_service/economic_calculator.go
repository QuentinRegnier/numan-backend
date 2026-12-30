package report_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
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

func fillPostBaseMetadata(meta *targetMetadata, p post_models.PostPayload) {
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
		}
	}
}

func applyUserGradeAndTrust(meta *targetMetadata, grade int, trustScore float64) {
	switch grade {
	case 1: // Certifié
		meta.economicValue += variables.ReportScoreCertifiedBonus
	case 2: // Partenaire (Monétisé)
		meta.economicValue += variables.ReportScorePartnerBonus
	case 3, 4: // Staff / Admin
		meta.economicValue += variables.ReportScoreStaffBonus
	}
	if trustScore > 0 {
		meta.authorTrust = trustScore
		meta.hasTrust = true
	}
}

func fillMetadataFromPost(ctx context.Context, meta *targetMetadata, p post_models.PostPayload) {
	fillPostBaseMetadata(meta, p)
	if p.ID != 0 && p.IAScoreMax <= 0 && len(p.MediaIDs) > 0 {
		if len(p.MediaIDs) == 1 {
			if scores := object_cache_service.GetMediaIAScoresFromObjectCacheBatch(ctx, p.MediaIDs); len(scores) > 0 {
				if s := scores[p.MediaIDs[0]]; s > meta.iaScore {
					meta.iaScore = s
				}
			}
		} else {
			if scores := object_cache_service.GetMediaIAScoresFromObjectCacheBatch(ctx, p.MediaIDs); len(scores) > 0 {
				for _, mID := range p.MediaIDs {
					if s := scores[mID]; s > meta.iaScore {
						meta.iaScore = s
					}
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

		users, okFlags := cache_service.GetUsersTrustAndGradeSlice(ctx, []int64{targetID})
		if len(okFlags) > 0 && okFlags[0] {
			applyUserGradeAndTrust(&meta, users[0].Grade, users[0].TrustScore)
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
						if scores := object_cache_service.GetMediaIAScoresFromObjectCacheBatch(ctx, []int64{mediaID}); len(scores) > 0 {
							meta.iaScore = scores[mediaID]
						}
					}
				}
			}
		}
	}

	return meta
}

// resolvePostMetadataWave1 charge en 1 seul MGET (sans slab Vector 224D) tous les posts L1
// et retourne également la liste dédupliquée des MediaIDs à résoudre en Wave 2 (pour les posts avec IAScoreMax <= 0).
func resolvePostMetadataWave1(ctx context.Context, targetIDs []int64) ([]targetMetadata, float64, []int64) {
	n := len(targetIDs)
	metas := make([]targetMetadata, n)
	totalEco := 0.0

	if n == 1 {
		m := targetMetadata{targetID: targetIDs[0]}
		var pendingMedia []int64
		if p, errCache := object_cache_service.GetPostFromObjectCache(ctx, targetIDs[0]); errCache == nil && p.ID != 0 {
			fillPostBaseMetadata(&m, p)
		} else if l2Posts, errM := mongo.MongoLoadPosts(ctx, targetIDs); errM == nil && len(l2Posts) > 0 && l2Posts[0].ID != 0 {
			// NL-10 : Fallback L2 Mongo pour éviter les faux positifs shadowban sur miss L1
			fillPostBaseMetadata(&m, l2Posts[0])
		} else if l3Posts, errPg := postgres.FuncLoadPosts(ctx, targetIDs, len(targetIDs), 0); errPg == nil && len(l3Posts) > 0 && l3Posts[0].ID != 0 {
			// NL-10 : Fallback L3 PostgreSQL pour éviter les faux positifs shadowban sur miss L1/L2
			fillPostBaseMetadata(&m, l3Posts[0])
		}
		totalEco = m.economicValue
		if m.hasPost && m.post.ID != 0 && m.post.IAScoreMax <= 0 && len(m.post.MediaIDs) > 0 {
			pendingMedia = m.post.MediaIDs
		}
		metas[0] = m
		return metas, totalEco, pendingMedia
	}

	posts, foundFlags, errBatch := object_cache_service.GetPostsSliceFromObjectCache(ctx, targetIDs)
	var missedIdxs []int
	var missedIDs []int64
	if errBatch != nil {
		for i, id := range targetIDs {
			m := targetMetadata{targetID: id}
			if p, errCache := object_cache_service.GetPostFromObjectCache(ctx, id); errCache == nil && p.ID != 0 {
				fillPostBaseMetadata(&m, p)
			} else {
				missedIdxs = append(missedIdxs, i)
				missedIDs = append(missedIDs, id)
			}
			metas[i] = m
		}
	} else {
		for i, id := range targetIDs {
			m := targetMetadata{targetID: id}
			if foundFlags[i] && posts[i].ID != 0 {
				fillPostBaseMetadata(&m, posts[i])
			} else {
				missedIdxs = append(missedIdxs, i)
				missedIDs = append(missedIDs, id)
			}
			metas[i] = m
		}
	}

	// NL-10 : Résolution L2 Mongo -> L3 PG des posts absents de L1 (élimine les faux positifs shadowban)
	if len(missedIDs) > 0 {
		foundByID := make(map[int64]post_models.PostPayload, len(missedIDs))
		if l2Posts, errM := mongo.MongoLoadPosts(ctx, missedIDs); errM == nil {
			for _, p := range l2Posts {
				if p.ID != 0 {
					foundByID[p.ID] = p
				}
			}
		}
		var pgMissed []int64
		for _, id := range missedIDs {
			if _, ok := foundByID[id]; !ok {
				pgMissed = append(pgMissed, id)
			}
		}
		if len(pgMissed) > 0 {
			if l3Posts, errPg := postgres.FuncLoadPosts(ctx, pgMissed, len(pgMissed), 0); errPg == nil {
				for _, p := range l3Posts {
					if p.ID != 0 {
						foundByID[p.ID] = p
					}
				}
			}
		}
		for _, idx := range missedIdxs {
			if p, ok := foundByID[metas[idx].targetID]; ok {
				fillPostBaseMetadata(&metas[idx], p)
			}
		}
	}

	for i := range metas {
		totalEco += metas[i].economicValue
	}

	var pendingMedia []int64
	var seenMedia map[int64]struct{}
	for i := range metas {
		if !metas[i].hasPost || metas[i].post.IAScoreMax > 0 || len(metas[i].post.MediaIDs) == 0 {
			continue
		}
		for _, mID := range metas[i].post.MediaIDs {
			if mID <= 0 {
				continue
			}
			if seenMedia == nil {
				seenMedia = make(map[int64]struct{}, n)
				pendingMedia = make([]int64, 0, n)
			}
			if _, dup := seenMedia[mID]; !dup {
				seenMedia[mID] = struct{}{}
				pendingMedia = append(pendingMedia, mID)
			}
		}
	}

	return metas, totalEco, pendingMedia
}

// resolveTargetMetadataBatch charge en lot les métadonnées cibles pour les types non-Post ou fallback direct.
func resolveTargetMetadataBatch(ctx context.Context, targetType int, targetIDs []int64) ([]targetMetadata, float64) {
	if targetType == variables.ReportTargetPost {
		metas, totalEco, pendingMedia := resolvePostMetadataWave1(ctx, targetIDs)
		if len(pendingMedia) > 0 {
			if scores := object_cache_service.GetMediaIAScoresFromObjectCacheBatch(ctx, pendingMedia); len(scores) > 0 {
				for i := range metas {
					if !metas[i].hasPost || metas[i].post.IAScoreMax > 0 {
						continue
					}
					for _, mID := range metas[i].post.MediaIDs {
						if s := scores[mID]; s > metas[i].iaScore {
							metas[i].iaScore = s
						}
					}
				}
			}
		}
		return metas, totalEco
	}

	metas := make([]targetMetadata, len(targetIDs))
	totalEco := 0.0
	for i, id := range targetIDs {
		m := resolveTargetMetadata(ctx, targetType, id)
		metas[i] = m
		totalEco += m.economicValue
	}
	return metas, totalEco
}
