package community_recommendation_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/community_recommendation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// GetCommunityRecommendations retourne une liste paginée, personnalisée par affinité
// amis de degré 1 et enrichie des slots épinglés administrativement pour la langue cible.
//
// Contrat strict : aucun champ is_joined n'est calculé ni retourné côté backend.
func GetCommunityRecommendations(
	ctx context.Context,
	callerID int64,
	input community_recommendation_models.GetCommunityRecommendationsInput,
) (community_recommendation_models.GetCommunityRecommendationsOutput, error) {
	if callerID <= 0 {
		return community_recommendation_models.GetCommunityRecommendationsOutput{}, numan_error.NewUnauthorized(
			numan_error.CodeUserIsNotIdentified,
			"Utilisateur non identifié.",
			nil,
		)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by community_recommendation_models.GetCommunityRecommendationsInput.Validate; propagate it without wrapping again.
		return community_recommendation_models.GetCommunityRecommendationsOutput{}, err
	}

	// 1. Résolution de la langue cible (paramètre explicite -> UserSettings -> défaut "fr")
	resolvedLang := resolveTargetCommunityLang(ctx, callerID, input.Lang)

	// 2. Phase 1 L1 Redis en 1 seul Pipeline (1 RTT) : classement global + pins + amis directs
	phase1, errPhase1 := cache_service.GetCommunityRecoPhase1(ctx, resolvedLang, callerID, variables.CommunityRecoFriendEvalCap)
	if errPhase1 != nil {
		// Error already wrapped by cache_service.GetCommunityRecoPhase1; propagate it without wrapping again.
		return community_recommendation_models.GetCommunityRecommendationsOutput{}, errPhase1
	}

	if phase1.FriendsErr != nil {
		numan_log.Warn(ctx).Err(phase1.FriendsErr).Dep(numan_log.DepRedis).Msg("community_reco_friends_read_failed")
	}
	if phase1.PinsErr != nil {
		numan_log.Warn(ctx).Err(phase1.PinsErr).Dep(numan_log.DepRedis).Lang(resolvedLang).Msg("community_reco_pins_read_failed")
	}

	// 3. Agrégation des communautés publiques des amis directs (1 RTT Pipeline uniquement si amis > 0)
	var friendCounts map[int64]int
	if phase1.FriendsErr == nil && len(phase1.FriendIDs) > 0 {
		fc, errComms := cache_service.GetFriendsPublicCommunities(ctx, phase1.FriendIDs)
		if errComms != nil {
			numan_log.Warn(ctx).Err(errComms).Dep(numan_log.DepRedis).Msg("community_reco_friends_comms_read_failed")
		} else {
			friendCounts = fc
		}
	}

	// 4. Transformation directe en PersonalizedCandidate (1 seule tranche) & boost amis en place
	rankedEntries := phase1.Ranked
	pins := phase1.Pins
	personalized := make([]community_recommendation_models.PersonalizedCandidate, len(rankedEntries))
	// Détection O(len(pins)) mémoire des pins absents du ZSET (évite une map de taille len(rankedEntries))
	var pendingPins map[int64]struct{}
	if len(pins) > 0 {
		pendingPins = make(map[int64]struct{}, len(pins))
		for _, convID := range pins {
			if convID > 0 {
				pendingPins[convID] = struct{}{}
			}
		}
	}
	for i, entry := range rankedEntries {
		personalized[i] = community_recommendation_models.PersonalizedCandidate{
			ConversationID: entry.ConversationID,
			GlobalScore:    entry.Score,
		}
		if len(pendingPins) > 0 {
			delete(pendingPins, entry.ConversationID)
		}
	}

	ApplyFriendBoostInPlace(personalized, friendCounts, variables.CommunityRecoFriendBoostGamma)

	// 5. Injection des épinglages administratifs aux slots exacts (court-circuit zéro-copie si aucun pin)
	var assembled []community_recommendation_models.PersonalizedCandidate
	if len(pins) == 0 {
		assembled = personalized
	} else {
		// Support des communautés fraîchement épinglées pas encore présentes dans le ZSET
		var extraPinned map[int64]community_recommendation_models.PersonalizedCandidate
		if len(pendingPins) > 0 {
			missingPinnedIDs := make([]int64, 0, len(pendingPins))
			for convID := range pendingPins {
				missingPinnedIDs = append(missingPinnedIDs, convID)
			}
			extraMetas := loadConvMetasWithFallback(ctx, missingPinnedIDs)
			for _, convID := range missingPinnedIDs {
				meta, ok := extraMetas[convID]
				if !ok || meta.Type != variables.ConversationTypeCommunityPub {
					continue
				}
				if meta.Lang != "" && meta.Lang != resolvedLang {
					continue
				}
				if extraPinned == nil {
					extraPinned = make(map[int64]community_recommendation_models.PersonalizedCandidate, len(missingPinnedIDs))
				}
				fc := 0
				if friendCounts != nil {
					fc = friendCounts[convID]
				}
				extraPinned[convID] = community_recommendation_models.PersonalizedCandidate{
					ConversationID: convID,
					FriendCount:    fc,
				}
			}
		}
		assembled = InjectPinnedSlots(personalized, pins, extraPinned)
	}
	total := len(assembled)

	// 6. Pagination APRÈS assemblage complet (sous-slice lecture seule sans copie)
	offset := input.EffectiveOffset()
	limit := input.EffectiveLimit()
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || offset >= total {
		return community_recommendation_models.GetCommunityRecommendationsOutput{
			Lang:        resolvedLang,
			Total:       total,
			HasMore:     limit <= 0 && offset < total,
			Communities: []community_recommendation_models.CommunityRecommendationItem{},
		}, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	hasMore := end < total
	page := assembled[offset:end]

	// 7. Hydratation batch L1 en 1 seul Pipeline Redis Core (ConvMeta + SpeedCommunity + SCARD ConvParticipants)
	pageIDs := make([]int64, len(page))
	for i, c := range page {
		pageIDs[i] = c.ConversationID
	}

	hydration, errHyd := cache_service.GetCommunityRecoPageHydration(ctx, pageIDs)
	if errHyd != nil {
		numan_log.Warn(ctx).Err(errHyd).Dep(numan_log.DepRedis).Msg("community_conv_meta_mget_failed")
	} else {
		if hydration.MetaErr != nil {
			numan_log.Warn(ctx).Err(hydration.MetaErr).Dep(numan_log.DepRedis).Msg("community_conv_meta_mget_failed")
		}
		if hydration.MemberCountsErr != nil {
			numan_log.Warn(ctx).Err(hydration.MemberCountsErr).Dep(numan_log.DepRedis).Msg("community_reco_member_counts_read_failed")
		}
	}

	metas := hydration.Metas
	if len(hydration.MissingMetaIDs) > 0 {
		healMissingConvMetas(ctx, metas, hydration.MissingMetaIDs)
	}
	memberCounts := hydration.MemberCounts

	items := make([]community_recommendation_models.CommunityRecommendationItem, 0, len(page))
	for _, cand := range page {
		meta, ok := metas[cand.ConversationID]
		if !ok || meta.ID == 0 || meta.Type != variables.ConversationTypeCommunityPub {
			continue
		}

		langValue := meta.Lang
		if langValue == "" {
			langValue = resolvedLang
		}

		items = append(items, community_recommendation_models.CommunityRecommendationItem{
			ID:            meta.ID,
			Name:          meta.Title,
			Description:   meta.Description,
			AvatarMediaID: meta.AvatarID,
			Lang:          langValue,
			Mode:          string(lite_models.ResolveCommunityMode(meta)),
			MemberCount:   memberCounts[meta.ID],
			IsPartner:     meta.IsPartner,
			IsPinned:      cand.IsPinned,
			PinSlot:       cand.PinSlot,
			FriendsCount:  cand.FriendCount,
		})
	}

	return community_recommendation_models.GetCommunityRecommendationsOutput{
		Lang:        resolvedLang,
		Total:       total,
		HasMore:     hasMore,
		Communities: items,
	}, nil
}
