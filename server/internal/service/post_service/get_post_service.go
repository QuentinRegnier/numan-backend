package post_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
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

	if len(uniquePostIDs) == 0 {
		return make([]post_models.GetPostOutput, 0), nil
	}

	ctx = media_service.WithRequestMediaCache(ctx)

	// 1. Chargement batch L1 (MGET) + fallback L2/L3
	resolvedPostsMap := fetchPostsCascade(ctx, uniquePostIDs)
	return hydratePostsFromMap(ctx, callerID, uniquePostIDs, resolvedPostsMap)
}

// GetPostsWithPreloaded réutilise les PostPayload déjà décodés par l'appelant (ex: GetRankedPosts, GetTagPosts)
// pour éviter une seconde lecture Redis MGET et un second décodage MsgPack.
func GetPostsWithPreloaded(ctx context.Context, callerID int64, posts []post_models.PostPayload) ([]post_models.GetPostOutput, error) {
	if len(posts) == 0 {
		return make([]post_models.GetPostOutput, 0), nil
	}
	ctx = media_service.WithRequestMediaCache(ctx)
	rawIDs := make([]int64, len(posts))
	preloaded := make(map[int64]post_models.PostPayload, len(posts))
	for i, p := range posts {
		rawIDs[i] = p.ID
		preloaded[p.ID] = p
	}
	uniquePostIDs := pkg.SliceUniqueInt64(rawIDs)
	return hydratePostsFromMap(ctx, callerID, uniquePostIDs, preloaded)
}

func hydratePostsFromMap(ctx context.Context, callerID int64, uniquePostIDs []int64, resolvedPostsMap map[int64]post_models.PostPayload) ([]post_models.GetPostOutput, error) {
	hydratedPostsResults := make([]post_models.GetPostOutput, len(uniquePostIDs))
	if len(uniquePostIDs) == 0 {
		return hydratedPostsResults, nil
	}

	// Fast-path unitaire (len == 1) : évite les maps de déduplication d'auteurs et de relations
	if len(uniquePostIDs) == 1 {
		return getSinglePostOutput(ctx, callerID, uniquePostIDs[0], resolvedPostsMap)
	}

	// 2. Collecte préliminaire + vague parallèle 1 (relations + auteurs + reposts + médias en 1 seule vague RTT)
	otherAuthorIDs := make([]int64, 0, len(resolvedPostsMap))
	seenAuthors := make(map[int64]struct{}, len(resolvedPostsMap))
	candidateAuthorIDs := make([]int64, 0, len(resolvedPostsMap))
	seenCandidateAuthors := make(map[int64]struct{}, len(resolvedPostsMap))
	candidatePostIDs := make([]int64, 0, len(resolvedPostsMap))
	var candidateMediaIDs []int64
	var seenCandidateMediaIDs map[int64]struct{}

	for _, pid := range uniquePostIDs {
		p, ok := resolvedPostsMap[pid]
		if !ok {
			continue
		}
		if p.Visibility != variables.PostVisibilityDeleted && p.Visibility != variables.PostVisibilityModerated {
			candidatePostIDs = append(candidatePostIDs, pid)
			if _, dup := seenCandidateAuthors[p.UserID]; !dup {
				seenCandidateAuthors[p.UserID] = struct{}{}
				candidateAuthorIDs = append(candidateAuthorIDs, p.UserID)
			}
			if len(p.MediaIDs) > 0 {
				if seenCandidateMediaIDs == nil {
					seenCandidateMediaIDs = make(map[int64]struct{}, len(resolvedPostsMap)*2)
				}
				for _, mid := range p.MediaIDs {
					if mid <= 0 {
						continue
					}
					if _, dup := seenCandidateMediaIDs[mid]; !dup {
						seenCandidateMediaIDs[mid] = struct{}{}
						candidateMediaIDs = append(candidateMediaIDs, mid)
					}
				}
			}
		}
		if p.UserID == callerID {
			continue
		}
		if _, dup := seenAuthors[p.UserID]; !dup {
			seenAuthors[p.UserID] = struct{}{}
			otherAuthorIDs = append(otherAuthorIDs, p.UserID)
		}
	}

	var (
		relValues        []int
		authorsIdent     []cache_service.UserIdentity
		authorsOK        []bool
		repostedMap      map[int64]bool
		preloadedMediaL1 map[int64]media_models.MediaPayload
		wg1              sync.WaitGroup
	)
	if len(otherAuthorIDs) > 0 {
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			relValues = cache_service.RelationValuesBatch(ctx, otherAuthorIDs, callerID)
		}()
	}
	if len(candidateAuthorIDs) > 0 {
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			authorsIdent, authorsOK = cache_service.GetUsersIdentitySlice(ctx, candidateAuthorIDs)
		}()
	}
	if len(candidatePostIDs) > 0 {
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			repostedMap = cache_service.HasUserRepostedBatch(ctx, candidatePostIDs, callerID)
		}()
	}
	if len(candidateMediaIDs) > 0 {
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			preloadedMediaL1 = media_service.PreloadMediaPayloadsL1(ctx, candidateMediaIDs)
		}()
	}
	wg1.Wait()

	relationByAuthor := make(map[int64]int, len(otherAuthorIDs))
	for i, aid := range otherAuthorIDs {
		relationByAuthor[aid] = relValues[i]
	}
	authorsMap := make(map[int64]lite_models.UserLiteRequest, len(candidateAuthorIDs))
	for i, aid := range candidateAuthorIDs {
		if i < len(authorsOK) && authorsOK[i] {
			authorsMap[aid] = lite_models.UserLiteRequest{
				ID:               authorsIdent[i].ID,
				Username:         authorsIdent[i].Username,
				ProfilePictureID: authorsIdent[i].ProfilePictureID,
			}
		}
	}

	// 3. Filtrage de visibilité + collecte des posts et auteurs visibles
	visibleIndices := make([]int, 0, len(uniquePostIDs))
	visiblePostIDs := make([]int64, 0, len(uniquePostIDs))
	visibleAuthorIDs := make([]int64, 0, len(uniquePostIDs))
	seenVisibleAuthors := make(map[int64]struct{}, len(uniquePostIDs))

	for idx, requestedPostID := range uniquePostIDs {
		postPayload, isFound := resolvedPostsMap[requestedPostID]
		if !isFound {
			hydratedPostsResults[idx] = post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou a été supprimée.",
			}
			continue
		}

		isCallerAuthor := postPayload.UserID == callerID
		relationState := 0
		if !isCallerAuthor {
			relationState = relationByAuthor[postPayload.UserID]
		}

		if relationState == variables.RelationStateBlocked {
			hydratedPostsResults[idx] = post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou a été supprimée.",
			}
			continue
		}
		if postPayload.Visibility == variables.PostVisibilityDeleted || postPayload.Visibility == variables.PostVisibilityModerated {
			hydratedPostsResults[idx] = post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou a été supprimée.",
			}
			continue
		}
		if postPayload.Visibility == variables.PostVisibilitySubcriber && !isCallerAuthor && relationState < variables.RelationStateFollow {
			hydratedPostsResults[idx] = post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "🔒 Ce post est strictement réservé aux abonnés de l'auteur.",
			}
			continue
		}
		if postPayload.Visibility == variables.PostVisibilityFriend && !isCallerAuthor && relationState != variables.RelationStateFriend {
			hydratedPostsResults[idx] = post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "🤝 Ce post est confidentiel et réservé au cercle d'amis de l'auteur.",
			}
			continue
		}
		if (postPayload.Visibility < variables.PostVisibilityAll || postPayload.Visibility > variables.PostVisibilityFriend) && !isCallerAuthor {
			hydratedPostsResults[idx] = post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou n'est plus accessible.",
			}
			continue
		}

		visibleIndices = append(visibleIndices, idx)
		visiblePostIDs = append(visiblePostIDs, requestedPostID)
		if _, dup := seenVisibleAuthors[postPayload.UserID]; !dup {
			seenVisibleAuthors[postPayload.UserID] = struct{}{}
			visibleAuthorIDs = append(visibleAuthorIDs, postPayload.UserID)
		}
	}

	if len(visiblePostIDs) == 0 {
		return hydratedPostsResults, nil
	}

	// 4. Prépare les requêtes avatars à partir de authorsMap (déjà résolu en cascade L1->L2->L3 en vague 1)
	avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(visibleAuthorIDs))
	avatarAuthorIndex := make(map[int64]int, len(visibleAuthorIDs))
	for _, aid := range visibleAuthorIDs {
		if authorUserLite, hasAuthor := authorsMap[aid]; hasAuthor && authorUserLite.ProfilePictureID > 0 {
			avatarAuthorIndex[aid] = len(avatarReqs)
			avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
				MediaID:  authorUserLite.ProfilePictureID,
				AuthorID: aid,
			})
		}
	}

	// Vague parallèle 2 : avatars d'auteurs et commentaires L1 (indépendants)
	var (
		commentsByPost map[int64][]comment_models.GetCommentOutput
		avatarViews    []media_models.MediaView
		avatarErrs     []error
		wg2            sync.WaitGroup
	)
	wg2.Add(1)
	go func() {
		defer wg2.Done()
		commentsByPost = comment_service.GetCommentsBatchForVisiblePostsWithAuthors(ctx, callerID, visiblePostIDs, int64(variables.MaxPreviewPostComments), authorsMap)
	}()
	if len(avatarReqs) > 0 {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		}()
	}
	wg2.Wait()

	// 4b. Fallback batch L2/L3 pour les posts visibles avec CommentCount > 0 dont le ZSET L1 est absent
	var missingCommentPostIDs []int64
	for _, idx := range visibleIndices {
		pid := uniquePostIDs[idx]
		if _, hasComments := commentsByPost[pid]; !hasComments && resolvedPostsMap[pid].CommentCount > 0 {
			missingCommentPostIDs = append(missingCommentPostIDs, pid)
		}
	}
	if len(missingCommentPostIDs) > 0 {
		var preloadedAvatars map[int64]media_models.MediaView
		if len(avatarAuthorIndex) > 0 {
			preloadedAvatars = make(map[int64]media_models.MediaView, len(avatarAuthorIndex))
			for aid, avatarIdx := range avatarAuthorIndex {
				if avatarIdx < len(avatarErrs) && avatarErrs[avatarIdx] == nil {
					preloadedAvatars[aid] = avatarViews[avatarIdx]
				} else {
					preloadedAvatars[aid] = media_models.MediaView{}
				}
			}
		}
		fallbackComments, errFallback := comment_service.GetCommentsBatchFallbackForVisiblePostsWithAuthors(
			ctx, callerID, missingCommentPostIDs, int64(variables.MaxPreviewPostComments), authorsMap, preloadedAvatars,
		)
		if errFallback != nil {
			return nil, errFallback
		}
		if commentsByPost == nil {
			commentsByPost = fallbackComments
		} else {
			for pid, list := range fallbackComments {
				commentsByPost[pid] = list
			}
		}
	}

	// 5. Assemblage final des DTOs visibles
	for _, idx := range visibleIndices {
		requestedPostID := uniquePostIDs[idx]
		postPayload := resolvedPostsMap[requestedPostID]

		var resolvedAuthorUsername string
		var resolvedAuthorAvatar media_models.MediaView

		if authorUserLite, hasAuthor := authorsMap[postPayload.UserID]; hasAuthor {
			resolvedAuthorUsername = authorUserLite.Username
			if avatarIdx, ok := avatarAuthorIndex[postPayload.UserID]; ok && avatarErrs[avatarIdx] == nil {
				resolvedAuthorAvatar = avatarViews[avatarIdx]
			}
		}

		var signedMediaViews []media_models.MediaView
		if len(postPayload.MediaIDs) > 0 {
			signedMediaViews = media_service.FormatMediaViewsFromPreloaded(ctx, postPayload.MediaIDs, postPayload.UserID, postPayload.ID, callerID, preloadedMediaL1)
		} else {
			signedMediaViews = []media_models.MediaView{}
		}

		topCommentsList, hasComments := commentsByPost[requestedPostID]
		if !hasComments {
			topCommentsList = []comment_models.GetCommentOutput{}
		}

		hydratedPostsResults[idx] = post_models.GetPostOutput{
			PostID:         requestedPostID,
			Data:           postPayload,
			AuthorUsername: resolvedAuthorUsername,
			AuthorAvatar:   resolvedAuthorAvatar,
			Media:          signedMediaViews,
			Comments:       topCommentsList,
			IsReposted:     repostedMap[requestedPostID],
		}
	}

	return hydratedPostsResults, nil
}

func getSinglePostOutput(ctx context.Context, callerID int64, requestedPostID int64, resolvedPostsMap map[int64]post_models.PostPayload) ([]post_models.GetPostOutput, error) {
	out := make([]post_models.GetPostOutput, 1)
	postPayload, isFound := resolvedPostsMap[requestedPostID]
	if !isFound {
		out[0] = post_models.GetPostOutput{
			PostID: requestedPostID,
			Error:  "Cette publication est introuvable ou a été supprimée.",
		}
		return out, nil
	}

	isCallerAuthor := postPayload.UserID == callerID
	if postPayload.Visibility == variables.PostVisibilityDeleted ||
		postPayload.Visibility == variables.PostVisibilityModerated ||
		((postPayload.Visibility < variables.PostVisibilityAll || postPayload.Visibility > variables.PostVisibilityFriend) && !isCallerAuthor) {
		out[0] = post_models.GetPostOutput{
			PostID: requestedPostID,
			Error:  "Cette publication est introuvable ou a été supprimée.",
		}
		return out, nil
	}

	// Vague parallèle 1 : relation, auteur, repost, commentaires et médias (évite 4 RTT séquentiels).
	var (
		relationState    int
		authorUserLite   lite_models.UserLiteRequest
		errLite          error
		isReposted       bool
		commentsByPost   map[int64][]comment_models.GetCommentOutput
		signedMediaViews []media_models.MediaView
		wg               sync.WaitGroup
	)
	wg.Add(3)
	if !isCallerAuthor {
		wg.Add(1)
		go func() {
			defer wg.Done()
			relationState = cache_service.RelationValue(ctx, postPayload.UserID, callerID)
		}()
	}
	go func() {
		defer wg.Done()
		authorUserLite, errLite = cache_service.GetUserLite(ctx, postPayload.UserID)
	}()
	go func() {
		defer wg.Done()
		isReposted = cache_service.HasUserReposted(ctx, requestedPostID, callerID)
	}()
	go func() {
		defer wg.Done()
		singleID := [1]int64{requestedPostID}
		commentsByPost = comment_service.GetCommentsBatchForVisiblePostsWithAuthors(ctx, callerID, singleID[:], int64(variables.MaxPreviewPostComments), nil)
	}()
	if len(postPayload.MediaIDs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			signedMediaViews = media_service.FormatMediaViewsCascade(ctx, postPayload.MediaIDs, postPayload.UserID, postPayload.ID, callerID)
		}()
	} else {
		signedMediaViews = []media_models.MediaView{}
	}
	wg.Wait()

	if relationState == variables.RelationStateBlocked {
		out[0] = post_models.GetPostOutput{
			PostID: requestedPostID,
			Error:  "Cette publication est introuvable ou a été supprimée.",
		}
		return out, nil
	}
	if postPayload.Visibility == variables.PostVisibilitySubcriber && !isCallerAuthor && relationState < variables.RelationStateFollow {
		out[0] = post_models.GetPostOutput{
			PostID: requestedPostID,
			Error:  "🔒 Ce post est strictement réservé aux abonnés de l'auteur.",
		}
		return out, nil
	}
	if postPayload.Visibility == variables.PostVisibilityFriend && !isCallerAuthor && relationState != variables.RelationStateFriend {
		out[0] = post_models.GetPostOutput{
			PostID: requestedPostID,
			Error:  "🤝 Ce post est confidentiel et réservé au cercle d'amis de l'auteur.",
		}
		return out, nil
	}

	var resolvedAuthorUsername string
	var resolvedAuthorAvatar media_models.MediaView
	if errLite == nil {
		resolvedAuthorUsername = authorUserLite.Username
		if authorUserLite.ProfilePictureID > 0 {
			if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, authorUserLite.ProfilePictureID, postPayload.UserID, postPayload.ID, callerID); errMedia == nil {
				resolvedAuthorAvatar = avatarView
			}
		}
	}

	topCommentsList, hasComments := commentsByPost[requestedPostID]
	if !hasComments {
		if postPayload.CommentCount > 0 {
			var errComments error
			topCommentsList, errComments = comment_service.GetComments(ctx, callerID, comment_models.GetCommentsInput{
				PostID: requestedPostID,
				Limit:  int64(variables.MaxPreviewPostComments),
				Offset: 0,
			})
			if errComments != nil {
				return nil, errComments
			}
		} else {
			topCommentsList = []comment_models.GetCommentOutput{}
		}
	}

	out[0] = post_models.GetPostOutput{
		PostID:         requestedPostID,
		Data:           postPayload,
		AuthorUsername: resolvedAuthorUsername,
		AuthorAvatar:   resolvedAuthorAvatar,
		Media:          signedMediaViews,
		Comments:       topCommentsList,
		IsReposted:     isReposted,
	}
	return out, nil
}
