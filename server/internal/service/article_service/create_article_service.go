package article_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// CreateArticleService crée un nouvel article Markdown, valide et active ses médias publics,
// met à jour l'index Redis L1 persistant et planifie la persistance Write-Behind L2/L3 avec compensation en cas d'échec.
func CreateArticleService(ctx context.Context, adminID int64, input article_models.CreateArticleInput) (article_models.CreateArticleOutput, error) {
	now := domain.NowMillis()
	if err := input.ValidateAndNormalize(now); err != nil {
		// Error already wrapped by input.ValidateAndNormalize; propagate it without wrapping again.
		return article_models.CreateArticleOutput{}, err
	}

	articleID := input.ID
	if articleID <= 0 {
		articleID = pkg.GenerateID()
	}

	// Validation sémantique et activation des médias d'article (support cross-admin pour préfixe articles/)
	resolvedMedia, errMedia := media_service.ValidateAndActivateAdminArticleMediaWithResolved(
		ctx,
		input.CoverMediaID,
		input.MarkdownMediaID,
		input.AttachmentMediaIDs,
	)
	if errMedia != nil {
		// Error already wrapped by media_service.ValidateAndActivateAdminArticleMediaWithResolved; propagate it without wrapping again.
		return article_models.CreateArticleOutput{}, errMedia
	}

	vis := variables.ArticleVisibilityPublished
	if input.Visibility != nil {
		vis = *input.Visibility
	}

	payload := article_models.ArticlePayload{
		ID:                 articleID,
		Title:              input.Title,
		Summary:            input.Summary,
		CoverMediaID:       input.CoverMediaID,
		MarkdownMediaID:    input.MarkdownMediaID,
		AttachmentMediaIDs: input.AttachmentMediaIDs,
		PartnerURL:         input.PartnerURL,
		Visibility:         vis,
		ExpiresAt:          input.ExpiresAt,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	if errVal := payload.ValidateAndNormalize(); errVal != nil {
		// Error already wrapped by payload.ValidateAndNormalize; propagate it without wrapping again.
		return article_models.CreateArticleOutput{}, errVal
	}

	// 1. Écriture synchrone dans l'index Redis L1 persistant (TTL 0)
	if errCache := object_cache_service.SetArticleInCache(ctx, payload); errCache != nil {
		// Error already wrapped by object_cache_service.SetArticleInCache; propagate it without wrapping again.
		return article_models.CreateArticleOutput{}, errCache
	}

	// 2. Enqueue Write-Behind vers MongoDB L2 et PostgreSQL L3 (avec rollback L1 si la file échoue)
	if errQ := redis.EnqueueDB(ctx, payload.ID, payload.ID, redis.EntityArticle, redis.ActionCreate, payload, redis.TargetAll); errQ != nil {
		if errRollback := object_cache_service.DeleteArticleFromCache(ctx, payload.ID); errRollback != nil {
			numan_log.Warn(ctx).Err(errRollback).Dep(numan_log.DepRedis).Entity("article", payload.ID).Msg("article_create_l1_rollback_failed")
		}
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity("article", payload.ID).Action(numan_log.ActionCreate).Msg("article_create_enqueue_failed")
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return article_models.CreateArticleOutput{}, errQ
	}
	compliance_service.RecordLCENEvent(ctx, adminID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityArticle, payload.ID)

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		Entity("article", payload.ID).
		Int("visibility", payload.Visibility).
		Msg("article_created")

	return article_models.CreateArticleOutput{
		Article: buildArticleDetailViewWithResolvedMedia(payload, resolvedMedia),
	}, nil
}
