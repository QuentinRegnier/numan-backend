package post_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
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

	// 1. Chargement batch L1 (MGET) + fallback L2/L3 avec réhydratation L1 recouverte par la vague 1
	resolvedPostsMap, toHealL1 := fetchPostsCascadeDeferredHeal(ctx, uniquePostIDs)
	return hydratePostsFromMap(ctx, callerID, uniquePostIDs, resolvedPostsMap, toHealL1)
}

// HydratePostsOptions permet à un appelant composite (ex: profile_service.GetProfile)
// de réutiliser des données L1 déjà préchargées en 1 RTT (auteurs, avatars, flags repost,
// listes d'IDs commentaires L1 et payloads commentaires L1) sans aucun aller-retour redondant.
type HydratePostsOptions struct {
	PreloadedAuthors       map[int64]lite_models.UserLiteRequest
	PreloadedAuthorsReady  func() map[int64]lite_models.UserLiteRequest
	PreloadedAvatars       map[int64]media_models.MediaView
	PreloadedAvatarReady   func() map[int64]media_models.MediaView
	PreloadedReposted      map[int64]bool
	HasPreloadedReposted   bool
	PreloadedCommentRawIDs map[int64][]string
	PreloadedRawComments   map[int64]string
}

// GetPostsWithPreloaded réutilise les PostPayload déjà décodés par l'appelant (ex: GetRankedPosts, GetTagPosts)
// pour éviter une seconde lecture Redis MGET et un second décodage MsgPack.
func GetPostsWithPreloaded(ctx context.Context, callerID int64, posts []post_models.PostPayload) ([]post_models.GetPostOutput, error) {
	return GetPostsWithPreloadedOptions(ctx, callerID, posts, nil)
}

// GetPostsWithPreloadedOptions hydrate des PostPayload déjà chargés en réutilisant optionnellement
// des auteurs, avatars, reposts et commentaires L1 déjà résolus par l'appelant.
func GetPostsWithPreloadedOptions(ctx context.Context, callerID int64, posts []post_models.PostPayload, opts *HydratePostsOptions) ([]post_models.GetPostOutput, error) {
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
	return hydratePostsFromMapWithOpts(ctx, callerID, uniquePostIDs, preloaded, nil, opts)
}

// GetPostsWithOptions est la variante de GetPosts réutilisant des données déjà résolues par l'appelant.
func GetPostsWithOptions(ctx context.Context, callerID int64, input post_models.GetPostInput, opts *HydratePostsOptions) ([]post_models.GetPostOutput, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	uniquePostIDs := pkg.SliceUniqueInt64(input.PostIDs)
	if len(uniquePostIDs) == 0 {
		return make([]post_models.GetPostOutput, 0), nil
	}
	ctx = media_service.WithRequestMediaCache(ctx)
	resolvedPostsMap, toHealL1 := fetchPostsCascadeDeferredHeal(ctx, uniquePostIDs)
	return hydratePostsFromMapWithOpts(ctx, callerID, uniquePostIDs, resolvedPostsMap, toHealL1, opts)
}

func hydratePostsFromMap(
	ctx context.Context,
	callerID int64,
	uniquePostIDs []int64,
	resolvedPostsMap map[int64]post_models.PostPayload,
	toHealL1 []post_models.PostPayload,
) ([]post_models.GetPostOutput, error) {
	return hydratePostsFromMapWithOpts(ctx, callerID, uniquePostIDs, resolvedPostsMap, toHealL1, nil)
}

func hydratePostsFromMapWithOpts(
	ctx context.Context,
	callerID int64,
	uniquePostIDs []int64,
	resolvedPostsMap map[int64]post_models.PostPayload,
	toHealL1 []post_models.PostPayload,
	opts *HydratePostsOptions,
) ([]post_models.GetPostOutput, error) {
	hydratedPostsResults := make([]post_models.GetPostOutput, len(uniquePostIDs))
	if len(uniquePostIDs) == 0 {
		return hydratedPostsResults, nil
	}

	var wgHeal sync.WaitGroup
	if len(toHealL1) > 0 {
		wgHeal.Add(1)
		go func(items []post_models.PostPayload) {
			defer wgHeal.Done()
			if errSet := object_cache_service.SetPostsInObjectCacheBatch(ctx, items); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Count(len(items)).Action(numan_log.ActionHydrate).Msg("posts_l1_heal_failed")
			}
		}(toHealL1)
		defer wgHeal.Wait()
	}

	// Fast-path unitaire (len == 1) : évite les maps de déduplication d'auteurs et de relations
	if len(uniquePostIDs) == 1 {
		return getSinglePostOutput(ctx, callerID, uniquePostIDs[0], resolvedPostsMap, opts)
	}

	// 2. Collecte préliminaire (fast-path mono-auteur sans maps de déduplication) + vague parallèle 1
	var (
		otherAuthorIDs        []int64
		seenOtherAuthors      map[int64]struct{}
		firstOtherAuthor      int64
		candidateAuthorIDs    []int64
		seenCandidateAuthors  map[int64]struct{}
		firstCandidateAuthor  int64
		candidateMediaIDs     []int64
		seenCandidateMediaIDs map[int64]struct{}
	)
	candidatePostIDs := make([]int64, 0, len(resolvedPostsMap))

	for _, pid := range uniquePostIDs {
		p, ok := resolvedPostsMap[pid]
		if !ok {
			continue
		}
		if p.Visibility != variables.PostVisibilityDeleted && p.Visibility != variables.PostVisibilityModerated {
			candidatePostIDs = append(candidatePostIDs, pid)
			if firstCandidateAuthor == 0 {
				firstCandidateAuthor = p.UserID
				candidateAuthorIDs = append(candidateAuthorIDs, p.UserID)
			} else if p.UserID != firstCandidateAuthor {
				if seenCandidateAuthors == nil {
					seenCandidateAuthors = make(map[int64]struct{}, len(resolvedPostsMap))
					seenCandidateAuthors[firstCandidateAuthor] = struct{}{}
				}
				if _, dup := seenCandidateAuthors[p.UserID]; !dup {
					seenCandidateAuthors[p.UserID] = struct{}{}
					candidateAuthorIDs = append(candidateAuthorIDs, p.UserID)
				}
			}
			if len(p.MediaIDs) > 0 {
				if len(candidateMediaIDs) == 0 && len(p.MediaIDs) == 1 && p.MediaIDs[0] > 0 {
					candidateMediaIDs = make([]int64, 1, len(resolvedPostsMap))
					candidateMediaIDs[0] = p.MediaIDs[0]
				} else {
					if seenCandidateMediaIDs == nil {
						seenCandidateMediaIDs = make(map[int64]struct{}, len(resolvedPostsMap))
						for _, existing := range candidateMediaIDs {
							seenCandidateMediaIDs[existing] = struct{}{}
						}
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
		}
		if p.UserID == callerID {
			continue
		}
		if firstOtherAuthor == 0 {
			firstOtherAuthor = p.UserID
			otherAuthorIDs = append(otherAuthorIDs, p.UserID)
		} else if p.UserID != firstOtherAuthor {
			if seenOtherAuthors == nil {
				seenOtherAuthors = make(map[int64]struct{}, len(resolvedPostsMap))
				seenOtherAuthors[firstOtherAuthor] = struct{}{}
			}
			if _, dup := seenOtherAuthors[p.UserID]; !dup {
				seenOtherAuthors[p.UserID] = struct{}{}
				otherAuthorIDs = append(otherAuthorIDs, p.UserID)
			}
		}
	}

	previewLimit := variables.GetMaxPreviewPostComments()
	candidateCommentPostIDs := make([]int64, 0, len(candidatePostIDs))
	if previewLimit > 0 {
		for _, pid := range candidatePostIDs {
			if p, ok := resolvedPostsMap[pid]; ok && p.CommentCount > 0 {
				candidateCommentPostIDs = append(candidateCommentPostIDs, pid)
			}
		}
	}

	var (
		relValues            []int
		authorsIdent         []cache_service.UserIdentity
		authorsOK            []bool
		missingAuthorIDs     []int64
		repostedMap          map[int64]bool
		preloadedMediaL1     map[int64]media_models.MediaPayload
		rawCommentListsByPID map[int64][]string
		wg1                  sync.WaitGroup
	)
	var preloadedAuthors map[int64]lite_models.UserLiteRequest
	if opts != nil {
		if len(opts.PreloadedAuthors) > 0 {
			preloadedAuthors = opts.PreloadedAuthors
		} else if opts.PreloadedAuthorsReady != nil {
			preloadedAuthors = opts.PreloadedAuthorsReady()
		}
	}
	if len(candidateAuthorIDs) > 0 {
		if len(preloadedAuthors) > 0 {
			for _, aid := range candidateAuthorIDs {
				if _, ok := preloadedAuthors[aid]; !ok {
					missingAuthorIDs = append(missingAuthorIDs, aid)
				}
			}
		} else {
			missingAuthorIDs = candidateAuthorIDs
		}
	}
	if len(otherAuthorIDs) > 0 {
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			relValues = cache_service.RelationValuesBatch(ctx, otherAuthorIDs, callerID)
		}()
	}
	if len(missingAuthorIDs) > 0 {
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			authorsIdent, authorsOK = cache_service.GetUsersIdentitySlice(ctx, missingAuthorIDs)
		}()
	}
	if len(candidatePostIDs) > 0 {
		if opts != nil && opts.HasPreloadedReposted {
			repostedMap = opts.PreloadedReposted
		} else {
			wg1.Add(1)
			go func() {
				defer wg1.Done()
				repostedMap = cache_service.HasUserRepostedBatch(ctx, candidatePostIDs, callerID)
			}()
		}
		if len(candidateCommentPostIDs) > 0 {
			if opts != nil && opts.PreloadedCommentRawIDs != nil {
				rawCommentListsByPID = opts.PreloadedCommentRawIDs
			} else {
				wg1.Add(1)
				go func() {
					defer wg1.Done()
					lists := comment_service.PreloadTopCommentRawIDsBatch(ctx, candidateCommentPostIDs, int64(previewLimit))
					if len(lists) == len(candidateCommentPostIDs) {
						rawCommentListsByPID = make(map[int64][]string, len(candidateCommentPostIDs))
						for i, pid := range candidateCommentPostIDs {
							rawCommentListsByPID[pid] = lists[i]
						}
					}
				}()
			}
		}
	}
	if len(candidateMediaIDs) > 0 {
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			preloadedMediaL1 = media_service.PreloadMediaPayloadsL1(ctx, candidateMediaIDs)
		}()
	}
	wg1.Wait()

	var relationByAuthor map[int64]int
	if len(otherAuthorIDs) > 1 {
		relationByAuthor = make(map[int64]int, len(otherAuthorIDs))
		for i, aid := range otherAuthorIDs {
			relationByAuthor[aid] = relValues[i]
		}
	}
	authorsMap := make(map[int64]lite_models.UserLiteRequest, len(candidateAuthorIDs))
	if len(preloadedAuthors) > 0 {
		for _, aid := range candidateAuthorIDs {
			if u, ok := preloadedAuthors[aid]; ok {
				authorsMap[aid] = u
			}
		}
	}
	for i, aid := range missingAuthorIDs {
		if i < len(authorsOK) && authorsOK[i] {
			authorsMap[aid] = lite_models.UserLiteRequest{
				ID:               authorsIdent[i].ID,
				Username:         authorsIdent[i].Username,
				ProfilePictureID: authorsIdent[i].ProfilePictureID,
			}
		}
	}

	// 3. Filtrage de visibilité + partitionnement direct des commentaires L1 hit vs fallback L2/L3
	visibleIndices := make([]int, 0, len(uniquePostIDs))
	visibleAuthorIDs := make([]int64, 0, len(candidateAuthorIDs))
	var seenVisibleAuthors map[int64]struct{}
	var firstVisibleAuthor int64

	var l1CommentPostIDs []int64
	var l1CommentRawLists [][]string
	var missingCommentPostIDs []int64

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
			if len(otherAuthorIDs) == 1 && postPayload.UserID == otherAuthorIDs[0] && len(relValues) > 0 {
				relationState = relValues[0]
			} else if relationByAuthor != nil {
				relationState = relationByAuthor[postPayload.UserID]
			}
		}

		if postPayload.Visibility == variables.PostVisibilityDeleted || postPayload.Visibility == variables.PostVisibilityModerated {
			hydratedPostsResults[idx] = post_models.GetPostOutput{
				PostID: requestedPostID,
				Error:  "Cette publication est introuvable ou a été supprimée.",
			}
			continue
		}

		if relationState == variables.RelationStateBlocked {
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
		if firstVisibleAuthor == 0 {
			firstVisibleAuthor = postPayload.UserID
			visibleAuthorIDs = append(visibleAuthorIDs, postPayload.UserID)
		} else if postPayload.UserID != firstVisibleAuthor {
			if seenVisibleAuthors == nil {
				seenVisibleAuthors = make(map[int64]struct{}, len(candidateAuthorIDs))
				seenVisibleAuthors[firstVisibleAuthor] = struct{}{}
			}
			if _, dup := seenVisibleAuthors[postPayload.UserID]; !dup {
				seenVisibleAuthors[postPayload.UserID] = struct{}{}
				visibleAuthorIDs = append(visibleAuthorIDs, postPayload.UserID)
			}
		}

		if previewLimit > 0 && postPayload.CommentCount > 0 {
			rawIDs := rawCommentListsByPID[requestedPostID]
			if len(rawIDs) > previewLimit {
				rawIDs = rawIDs[:previewLimit]
			}
			if len(rawIDs) > 0 {
				if l1CommentPostIDs == nil {
					l1CommentPostIDs = make([]int64, 0, len(uniquePostIDs))
					l1CommentRawLists = make([][]string, 0, len(uniquePostIDs))
				}
				l1CommentPostIDs = append(l1CommentPostIDs, requestedPostID)
				l1CommentRawLists = append(l1CommentRawLists, rawIDs)
			} else {
				if missingCommentPostIDs == nil {
					missingCommentPostIDs = make([]int64, 0, len(uniquePostIDs))
				}
				missingCommentPostIDs = append(missingCommentPostIDs, requestedPostID)
			}
		}
	}

	if len(visibleIndices) == 0 {
		return hydratedPostsResults, nil
	}

	// 4. Prépare les requêtes avatars à partir de authorsMap (déjà résolu en cascade L1->L2->L3 en vague 1)
	var preloadedAvatarsMap map[int64]media_models.MediaView
	if opts != nil {
		if opts.PreloadedAvatarReady != nil {
			preloadedAvatarsMap = opts.PreloadedAvatarReady()
		} else if len(opts.PreloadedAvatars) > 0 {
			preloadedAvatarsMap = opts.PreloadedAvatars
		}
	}
	avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(visibleAuthorIDs))
	avatarAuthorIndex := make(map[int64]int, len(visibleAuthorIDs))
	for _, aid := range visibleAuthorIDs {
		if preloadedAvatarsMap != nil {
			if _, ok := preloadedAvatarsMap[aid]; ok {
				continue
			}
		}
		if authorUserLite, hasAuthor := authorsMap[aid]; hasAuthor && authorUserLite.ProfilePictureID > 0 {
			avatarAuthorIndex[aid] = len(avatarReqs)
			avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
				MediaID:  authorUserLite.ProfilePictureID,
				AuthorID: aid,
			})
		}
	}

	// Vague parallèle 2 : avatars d'auteurs, hydratation commentaires L1 ET fallback batch L2/L3 EN PARALLÈLE !
	var (
		commentsByPost   map[int64][]comment_models.GetCommentOutput
		fallbackComments map[int64][]comment_models.GetCommentOutput
		errFallback      error
		avatarViews      []media_models.MediaView
		avatarErrs       []error
		preloadedAvatars map[int64]media_models.MediaView
		wgAvatars        sync.WaitGroup
		wg2              sync.WaitGroup
	)
	if len(avatarReqs) > 0 {
		wgAvatars.Add(1)
		go func() {
			defer wgAvatars.Done()
			avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
			preloadedAvatars = make(map[int64]media_models.MediaView, len(avatarAuthorIndex)+len(preloadedAvatarsMap))
			for aid, av := range preloadedAvatarsMap {
				preloadedAvatars[aid] = av
			}
			for aid, avatarIdx := range avatarAuthorIndex {
				if avatarIdx < len(avatarErrs) && avatarErrs[avatarIdx] == nil {
					preloadedAvatars[aid] = avatarViews[avatarIdx]
				} else {
					preloadedAvatars[aid] = media_models.MediaView{}
				}
			}
		}()
	} else if len(preloadedAvatarsMap) > 0 {
		preloadedAvatars = preloadedAvatarsMap
	}
	avatarReady := func() map[int64]media_models.MediaView {
		wgAvatars.Wait()
		return preloadedAvatars
	}

	var preloadedRawComments map[int64]string
	if opts != nil {
		preloadedRawComments = opts.PreloadedRawComments
	}
	if len(l1CommentPostIDs) > 0 {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			commentsByPost = comment_service.HydrateCommentsFromRawIDsWithPreloadedL1(
				ctx, callerID, l1CommentPostIDs, l1CommentRawLists, preloadedRawComments, authorsMap, avatarReady,
			)
		}()
	}
	if len(missingCommentPostIDs) > 0 && previewLimit > 0 {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			fallbackComments, errFallback = comment_service.GetCommentsBatchFallbackForVisiblePostsWithAvatarReady(
				ctx, callerID, missingCommentPostIDs, int64(previewLimit), authorsMap, avatarReady,
			)
		}()
	}
	wgAvatars.Wait()
	wg2.Wait()

	if errFallback != nil {
		return nil, errFallback
	}
	if len(fallbackComments) > 0 {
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
			if av, okPre := preloadedAvatarsMap[postPayload.UserID]; okPre {
				resolvedAuthorAvatar = av
			} else if avatarIdx, ok := avatarAuthorIndex[postPayload.UserID]; ok && avatarIdx < len(avatarErrs) && avatarErrs[avatarIdx] == nil {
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

func getSinglePostOutput(ctx context.Context, callerID int64, requestedPostID int64, resolvedPostsMap map[int64]post_models.PostPayload, opts *HydratePostsOptions) ([]post_models.GetPostOutput, error) {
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

	// Vague parallèle 1 : relation, identité légère auteur (réutilisée si préchargée),
	// repost, IDs commentaires L1 et médias.
	var (
		relationState    int
		authorIdentity   cache_service.UserIdentity
		authorOK         bool
		isReposted       bool
		rawCommentLists  [][]string
		signedMediaViews []media_models.MediaView
		wg               sync.WaitGroup
	)
	singlePostID := [1]int64{requestedPostID}
	singleAuthorID := [1]int64{postPayload.UserID}

	if opts != nil {
		preMap := opts.PreloadedAuthors
		if len(preMap) == 0 && opts.PreloadedAuthorsReady != nil {
			preMap = opts.PreloadedAuthorsReady()
		}
		if preAuthor, ok := preMap[postPayload.UserID]; ok {
			authorIdentity = cache_service.UserIdentity{
				ID:               preAuthor.ID,
				Username:         preAuthor.Username,
				ProfilePictureID: preAuthor.ProfilePictureID,
			}
			authorOK = true
		}
	}

	if !isCallerAuthor {
		wg.Add(1)
		go func() {
			defer wg.Done()
			relationState = cache_service.RelationValue(ctx, postPayload.UserID, callerID)
		}()
	}
	if !authorOK {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idents, okFlags := cache_service.GetUsersIdentitySlice(ctx, singleAuthorID[:])
			if len(okFlags) > 0 && okFlags[0] {
				authorIdentity = idents[0]
				authorOK = true
			}
		}()
	}
	if opts != nil && opts.HasPreloadedReposted {
		isReposted = opts.PreloadedReposted[requestedPostID]
	} else {
		wg.Add(1)
		go func() {
			defer wg.Done()
			isReposted = cache_service.HasUserReposted(ctx, requestedPostID, callerID)
		}()
	}
	previewLimit := variables.GetMaxPreviewPostComments()
	if previewLimit > 0 && postPayload.CommentCount > 0 {
		if opts != nil && opts.PreloadedCommentRawIDs != nil {
			raw := opts.PreloadedCommentRawIDs[requestedPostID]
			if len(raw) > previewLimit {
				raw = raw[:previewLimit]
			}
			rawCommentLists = [][]string{raw}
		} else {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rawCommentLists = comment_service.PreloadTopCommentRawIDsBatch(ctx, singlePostID[:], int64(previewLimit))
			}()
		}
	}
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

	var (
		resolvedAuthorUsername string
		resolvedAuthorAvatar   media_models.MediaView
		authorsMap             map[int64]lite_models.UserLiteRequest
		preloadedAvatars       map[int64]media_models.MediaView
		commentsByPost         map[int64][]comment_models.GetCommentOutput
		errComments            error
		wgAvatars              sync.WaitGroup
		wgComments             sync.WaitGroup
	)
	if authorOK {
		resolvedAuthorUsername = authorIdentity.Username
		authorsMap = map[int64]lite_models.UserLiteRequest{
			postPayload.UserID: {
				ID:               authorIdentity.ID,
				Username:         authorIdentity.Username,
				ProfilePictureID: authorIdentity.ProfilePictureID,
			},
		}
		var hasPreloadedAv bool
		if opts != nil {
			if opts.PreloadedAvatarReady != nil {
				if m := opts.PreloadedAvatarReady(); m != nil {
					if av, ok := m[postPayload.UserID]; ok {
						resolvedAuthorAvatar = av
						preloadedAvatars = m
						hasPreloadedAv = true
					}
				}
			} else if opts.PreloadedAvatars != nil {
				if av, ok := opts.PreloadedAvatars[postPayload.UserID]; ok {
					resolvedAuthorAvatar = av
					preloadedAvatars = opts.PreloadedAvatars
					hasPreloadedAv = true
				}
			}
		}
		if !hasPreloadedAv && authorIdentity.ProfilePictureID > 0 {
			wgAvatars.Add(1)
			go func() {
				defer wgAvatars.Done()
				if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, authorIdentity.ProfilePictureID, postPayload.UserID, 0, callerID); errMedia == nil {
					resolvedAuthorAvatar = avatarView
				}
				preloadedAvatars = map[int64]media_models.MediaView{
					postPayload.UserID: resolvedAuthorAvatar,
				}
			}()
		}
	}
	avatarReady := func() map[int64]media_models.MediaView {
		wgAvatars.Wait()
		return preloadedAvatars
	}

	var preloadedRawComments map[int64]string
	if opts != nil {
		preloadedRawComments = opts.PreloadedRawComments
	}
	if previewLimit > 0 && postPayload.CommentCount > 0 {
		hasL1Comments := len(rawCommentLists) == 1 && len(rawCommentLists[0]) > 0
		if hasL1Comments {
			wgComments.Add(1)
			go func() {
				defer wgComments.Done()
				commentsByPost = comment_service.HydrateCommentsFromRawIDsWithPreloadedL1(
					ctx, callerID, singlePostID[:], rawCommentLists, preloadedRawComments, authorsMap, avatarReady,
				)
			}()
		} else {
			wgComments.Add(1)
			go func() {
				defer wgComments.Done()
				commentsByPost, errComments = comment_service.GetCommentsBatchFallbackForVisiblePostsWithAvatarReady(
					ctx, callerID, singlePostID[:], int64(previewLimit), authorsMap, avatarReady,
				)
			}()
		}
	}

	wgAvatars.Wait()
	wgComments.Wait()

	if errComments != nil {
		return nil, errComments
	}

	topCommentsList, hasComments := commentsByPost[requestedPostID]
	if !hasComments {
		topCommentsList = []comment_models.GetCommentOutput{}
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
