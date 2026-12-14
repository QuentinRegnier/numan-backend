package post_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/comment_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION ET FORMATAGE D'UN LOT DE POSTS
// ############################################################################

// GetPosts orchestre la récupération d'une liste de posts, applique le filtrage de
// visibilité et hydrate massivement les relations (Commentaires, Médias, Auteur).
func GetPosts(ctx context.Context, callerID int64, input post_models.GetPostInput) ([]post_models.GetPostOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by post_models.GetPostInput.Validate; propagate it without wrapping again.
		return nil, err
	}
	uniquePostIDs := pkg.SliceUniqueInt64(input.PostIDs)

	hydratedPostsResults := make([]post_models.GetPostOutput, len(uniquePostIDs))

	// Utilisation de l'assistant de cascade (Helpers) pour le chargement brut des payloads
	resolvedPostsMap := fetchPostsCascade(ctx, uniquePostIDs)

	hydrateOne := func(requestedPostID int64) (post_models.GetPostOutput, error) {
		postPayload, isFound := resolvedPostsMap[requestedPostID]

		if !isFound {
			return post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou a été supprimée.",
			}, nil
		}

		// L'auteur a toujours accès inconditionnel à son propre post
		isCallerAuthor := postPayload.UserID == callerID

		// ── ÉTAPE 1 : MATRICE DE VISIBILITÉ ET RELATIONNELLE ────────────────

		// State: 0 = Rien, 1 = Abonné, 2 = Ami, -1 = Banni
		relationState := 0
		if !isCallerAuthor {
			relationState = cache_service.RelationValue(ctx, postPayload.UserID, callerID)
		}

		// Règle Z : Bannissement Croisé
		if relationState == variables.RelationStateBlocked {
			return post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou a été supprimée.", // Mode furtif
			}, nil
		}

		// Règle A : Soft Delete (-1) ou Suppression par Modération (-2)
		if postPayload.Visibility == variables.PostVisibilityDeleted || postPayload.Visibility == variables.PostVisibilityModerated {
			return post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou a été supprimée.",
			}, nil
		}

		// Règle B : Réservé aux Abonnés
		if postPayload.Visibility == variables.PostVisibilitySubcriber && !isCallerAuthor {
			if relationState < variables.RelationStateFollow {
				return post_models.GetPostOutput{
					PostID: requestedPostID,
					Error:  "🔒 Ce post est strictement réservé aux abonnés de l'auteur.",
				}, nil
			}
		}

		// Règle C : Réservé aux Amis
		if postPayload.Visibility == variables.PostVisibilityFriend && !isCallerAuthor {
			if relationState != variables.RelationStateFriend {
				return post_models.GetPostOutput{
					PostID: requestedPostID,
					Error:  "🤝 Ce post est confidentiel et réservé au cercle d'amis de l'auteur.",
				}, nil
			}
		}

		// Règle D : Sécurité - Visibilité non supportée (ancien mode privé ou invalide)
		if (postPayload.Visibility < variables.PostVisibilityAll || postPayload.Visibility > variables.PostVisibilityFriend) && !isCallerAuthor {
			return post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou n'est plus accessible.",
			}, nil
		}

		// ── ÉTAPE 2 : HYDRATATION DU DTO (AUTEUR, MÉDIAS, COMMENTAIRES) ─────

		var resolvedAuthorUsername string
		var resolvedAuthorAvatar media_models.MediaView

		if authorUserLite, errLite := cache_service.GetUserLite(ctx, postPayload.UserID); errLite == nil {
			resolvedAuthorUsername = authorUserLite.Username

			if authorUserLite.ProfilePictureID > 0 {
				if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, authorUserLite.ProfilePictureID, postPayload.UserID, postPayload.ID, callerID); errMedia == nil {
					resolvedAuthorAvatar = avatarView
				}
			}
		}

		// Signature HMAC des médias via le domaine dédié
		signedMediaViews := media_service.FormatMediaViewsCascade(ctx, postPayload.MediaIDs, postPayload.UserID, postPayload.ID, callerID)

		// Chargement direct des Top Commentaires
		commentRequestInput := comment_models.GetCommentsInput{
			PostID: requestedPostID,
			Limit:  int64(variables.MaxZsetPostComment), // Aligné sur le Cap L1 ZSET
			Offset: 0,
		}

		topCommentsList, errComments := comment_service.GetComments(ctx, callerID, commentRequestInput)
		if errComments != nil {
			// Error already wrapped by comment_service.GetComments; propagate it without wrapping again.
			return post_models.GetPostOutput{}, errComments
		}

		// ── ÉTAPE 3 : ASSEMBLAGE FINAL DE LA VUE ────────────────────────────

		return post_models.GetPostOutput{
			PostID:         requestedPostID,
			Data:           postPayload,
			AuthorUsername: resolvedAuthorUsername,
			AuthorAvatar:   resolvedAuthorAvatar,
			Media:          signedMediaViews,
			Comments:       topCommentsList,
			IsReposted:     cache_service.HasUserReposted(ctx, requestedPostID, callerID),
		}, nil
	}

	// Hydratation parallèle bornée (8 workers max) préservant strictement l'ordre original de uniquePostIDs
	if len(uniquePostIDs) <= 2 {
		for idx, pid := range uniquePostIDs {
			out, errHydrate := hydrateOne(pid)
			if errHydrate != nil {
				return nil, errHydrate
			}
			hydratedPostsResults[idx] = out
		}
		return hydratedPostsResults, nil
	}

	const maxHydrationWorkers = 8
	workerCount := maxHydrationWorkers
	if len(uniquePostIDs) < workerCount {
		workerCount = len(uniquePostIDs)
	}

	jobs := make(chan int, len(uniquePostIDs))
	for idx := range uniquePostIDs {
		jobs <- idx
	}
	close(jobs)

	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup

	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				errMu.Lock()
				hasErr := firstErr != nil
				errMu.Unlock()
				if hasErr {
					return
				}
				out, errHydrate := hydrateOne(uniquePostIDs[idx])
				if errHydrate != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = errHydrate
					}
					errMu.Unlock()
					return
				}
				hydratedPostsResults[idx] = out
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}

	return hydratedPostsResults, nil
}
