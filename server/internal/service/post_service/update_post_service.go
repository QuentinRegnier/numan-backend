package post_service

import (
	"context"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MISE À JOUR D'UNE PUBLICATION (POST)
// ############################################################################

// UpdatePost gère la modification des métadonnées et du contenu d'un post en récupérant l'objet complet pour nourrir le Bulk Update des workers.
func UpdatePost(ctx context.Context, callerID int64, input post_models.UpdatePostInput) error {
	// ── ÉTAPE 0 : VÉRIFICATION DU PAYLOAD ───────────────────────────────────
	if err := input.Validate(); err != nil {
		// Error already wrapped by post_models.UpdatePostInput.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST ET RÉCUPÉRATION DE L'OBJET ────
	postPayload, errSecurity := security_service.LeftPost(ctx, input.PostID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftPost; propagate it without wrapping again.
		return errSecurity
	}

	oldPostSnapshot := postPayload

	// ── ÉTAPE 2 : APPLICATION DES MODIFICATIONS MÉTIER ──────────────────────
	postPayload.Content = pkg.CleanStr(input.Content)

	// Préservation obligatoire de l'auto-tag auteur (user_{authorID}) lors de la mise à jour des hashtags
	updatedHashtags := pkg.SliceUniqueStr(input.Hashtags)
	authorHashtag := variables.AuthorTagPrefix + strconv.FormatInt(postPayload.UserID, 10)
	hasAuthorTag := false
	for _, h := range updatedHashtags {
		if h == authorHashtag {
			hasAuthorTag = true
			break
		}
	}
	if !hasAuthorTag && postPayload.UserID > 0 {
		updatedHashtags = append(updatedHashtags, authorHashtag)
	}
	postPayload.Hashtags = updatedHashtags

	postPayload.Identifiers = pkg.SliceUniqueInt64(input.Identifiers)
	postPayload.Location = pkg.CleanStr(input.Location)
	postPayload.Visibility = input.Visibility
	postPayload.UpdatedAt = domain.NowMillis()

	// Gestion de la langue lors d'une mise à jour :
	// - Si input.Lang ou input.LangISO est fourni, on valide et on applique la nouvelle langue.
	// - Sinon, on préserve la langue existante du post (ne jamais écraser silencieusement).
	if input.Lang != variables.LangLegacyUnknown || strings.TrimSpace(input.LangISO) != "" {
		resolvedLang, errLang := variables.ResolveContentLanguage(input.Lang, input.LangISO, postPayload.Lang)
		if errLang != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La langue de publication spécifiée n'est pas supportée.", errLang)
		}
		postPayload.Lang = resolvedLang
	}

	// L'IA locale (Edge Computing) saura qu'il faut recalculer ses affinités grâce à l'incrémentation.
	postPayload.VectorVersion += 1

	// ── ÉTAPE 3 : RE-VECTORISATION SYNCHRONE DU CONTENU ─────────────────────
	// On met à jour le vecteur avec les nouvelles données textuelles/thématiques.
	postPayload.Vector = algorithm_service.ComputeContentVectorFull(ctx, postPayload, nil)

	if err := postPayload.Validate(); err != nil {
		// Error already wrapped by post_models.PostPayload.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 4 : INVALIDATION SYNCHRONE DES TENDANCES PUBLIQUES ────────────
	// Si le post était public (0) et devient restreint (1, 2, 3, <0), change de langue ou change de tags,
	// on l'évince immédiatement des anciens ZSETs publics de tendances/classements.
	if oldPostSnapshot.Visibility == variables.PostVisibilityAll {
		if postPayload.Visibility != variables.PostVisibilityAll || oldPostSnapshot.Lang != postPayload.Lang || !equalStringSlices(oldPostSnapshot.Hashtags, postPayload.Hashtags) {
			cache_service.EvictPostFromPublicTrends(ctx, oldPostSnapshot)
		}
		if postPayload.Visibility != variables.PostVisibilityAll {
			cache_service.PurgeVIPRepostTagsForPost(ctx, oldPostSnapshot)
		}
	}

	// ── ÉTAPE 5 : SAUVEGARDE ET DÉLÉGATION AUX WORKERS BATCH ────────────────

	// 1. Écrasement LFU immédiat en RAM
	errCache := object_cache_service.SetPostInObjectCache(ctx, postPayload)
	if errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("post_update_cache_set_failed")
	}

	// 2. Envoi de l'objet COMPLET dans la file asynchrone pour que les workers BulkUpdate fonctionnent
	if errQueue := enqueuePostWithLCEN(ctx, callerID, postPayload.ID, redis.ActionUpdate, compliance_models.LCENActionUpdate, postPayload); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).PostID(postPayload.ID).Action(numan_log.ActionUpdate).Msg("post_update_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return errQueue
	}

	if errWS := realtime_service.DistributeToUser(ctx, variables.NotificationPostUpdated, postPayload, callerID); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).PostID(postPayload.ID).Msg("post_update_ws_distribute_failed")
	}

	return nil
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
