package cache_service

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// LeaveConversationL1Context regroupe toutes les données L1 chargées en 1 RTT (Single-Tier)
// ou 2 RTT isolés (Multi-Tier) au début de LeaveConversation.
type LeaveConversationL1Context struct {
	Member                     member_models.MemberPayload
	MemberOK                   bool
	Conversation               conversation_models.ConversationPayload
	ConvOK                     bool
	ConvErr                    error
	ActiveParticipantCount     int64
	ParticipantCountErr        error
	ShouldUpdateSpeedCommunity bool
	UpdatedSpeedCommunity      lite_models.CommunityLiteRequest
}

// LoadLeaveConversationL1Context charge en un seul batch pipeline le membre, la conversation,
// le nombre de participants actifs et (si communauté publique) l'état SpeedCommunity à décrémenter.
func LoadLeaveConversationL1Context(ctx context.Context, convID, userID int64) LeaveConversationL1Context {
	var out LeaveConversationL1Context

	raw, err := redis.BatchReadLeaveConversationL1(ctx, convID, userID)
	if err != nil {
		out.ConvErr = numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer la conversation depuis l'Object Cache.", err)
		out.ParticipantCountErr = err
		return out
	}

	if raw.MemberFound {
		var m member_models.MemberPayload
		if errUnmarshal := redis.UnmarshalMsgPackString(raw.MemberRaw, &m); errUnmarshal == nil && m.ID != 0 {
			out.Member = m
			out.MemberOK = true
		}
	}

	if raw.ConvFound {
		var c conversation_models.ConversationPayload
		if errUnmarshal := redis.UnmarshalMsgPackString(raw.ConvRaw, &c); errUnmarshal == nil && c.ID != 0 {
			out.Conversation = c
			out.ConvOK = true
		}
	} else if raw.ConvErr != nil {
		out.ConvErr = numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer la conversation depuis l'Object Cache.", raw.ConvErr)
	}

	out.ActiveParticipantCount = raw.ActiveParticipants
	out.ParticipantCountErr = raw.ParticipantCountErr

	// Préservation stricte de la sémantique RemoveMemberFromSpeedCacheWithTimestampForType :
	// on ne décrémente SpeedCommunity.MemberCount que si ConvMembers existait avec Role >= 0
	// et si SpeedCommunity existe déjà en L1 avec ID != 0.
	if out.ConvOK && out.Conversation.Type == variables.ConversationTypeCommunityPub {
		if raw.ConvMemberFound {
			var oldMember lite_models.MemberLiteRequest
			if errUnmarshal := redis.UnmarshalMsgPackString(raw.ConvMemberRaw, &oldMember); errUnmarshal == nil && oldMember.Role >= 0 {
				if raw.SpeedCommunityErr != nil {
					numan_log.Warn(ctx).Err(raw.SpeedCommunityErr).Dep(numan_log.DepRedis).ConversationID(convID).Msg("speed_community_l1_read_failed")
				} else if raw.SpeedCommunityFound {
					var comm lite_models.CommunityLiteRequest
					if errComm := redis.UnmarshalMsgPackString(raw.SpeedCommunityRaw, &comm); errComm == nil && comm.ID != 0 {
						comm.MemberCount--
						if comm.MemberCount < 0 {
							comm.MemberCount = 0
						}
						out.UpdatedSpeedCommunity = comm
						out.ShouldUpdateSpeedCommunity = true
					}
				}
			}
		}
	}

	return out
}

// LeaveConversationWriteInput décrit le batch d'écritures L1 + Write-Behind de LeaveConversation.
type LeaveConversationWriteInput struct {
	ConvID                int64
	UserID                int64
	NowMs                 int64
	MemberPayload         member_models.MemberPayload
	HasNewOwner           bool
	NewOwnerPayload       member_models.MemberPayload
	IsPublicCommunity     bool
	UpdateSpeedCommunity  bool
	SpeedCommunityPayload lite_models.CommunityLiteRequest
	IsExtinction          bool
	ExtinctionConvPayload conversation_models.ConversationPayload
	ExtinctionLang        string
	ExtinctionOldPinSlot  int
	EnqueueItems          []redis.EnqueueItem
}

// LeaveConversationWriteOutput retourne le timestamp écrit dans InboxActivity ainsi que les erreurs granulaires.
type LeaveConversationWriteOutput struct {
	InboxUpdateAt           int64
	MemberObjectErr         error
	NewOwnerObjectErr       error
	SpeedCacheErr           error
	SpeedCommunityErr       error
	PublicCommErr           error
	EnqueueErr              error
	ExtinctionConvObjectErr error
	ExtinctionRankErr       error
	ExtinctionPinDelErr     error
	ExtinctionPinCleanupErr error
}

// ApplyLeaveConversationCachesAndEnqueue exécute en un seul pipeline (1 RTT Single-Tier, 2 RTT Multi-Tier)
// les écritures Object Cache, Speed Cache, index communautaires, extinction et Write-Behind.
func ApplyLeaveConversationCachesAndEnqueue(ctx context.Context, in LeaveConversationWriteInput) LeaveConversationWriteOutput {
	recoReady := isCommunityRecoCacheReady()

	if in.IsExtinction && in.IsPublicCommunity && recoReady && in.ExtinctionLang != "" {
		invalidateCommunityRecoRankedLocalCache(in.ExtinctionLang)
		invalidateCommunityRecoPinsLocalCache(in.ExtinctionLang)
	}

	params := redis.LeaveConversationWriteParams{
		ConvID:               in.ConvID,
		UserID:               in.UserID,
		NowMs:                in.NowMs,
		MemberData:           in.MemberPayload,
		HasNewOwner:          in.HasNewOwner,
		NewOwnerUserID:       in.NewOwnerPayload.UserID,
		NewOwnerData:         in.NewOwnerPayload,
		IsPublicCommunity:    in.IsPublicCommunity,
		RecoCacheReady:       recoReady,
		UpdateSpeedCommunity: in.UpdateSpeedCommunity,
		SpeedCommunityData:   in.SpeedCommunityPayload,
		IsExtinction:         in.IsExtinction,
		ExtinctionConvData:   in.ExtinctionConvPayload,
		ExtinctionLang:       in.ExtinctionLang,
		ExtinctionOldPinSlot: in.ExtinctionOldPinSlot,
		EnqueueItems:         in.EnqueueItems,
	}

	res := redis.ExecLeaveConversationWritePipeline(ctx, params)

	out := LeaveConversationWriteOutput{
		InboxUpdateAt:           in.NowMs,
		MemberObjectErr:         res.MemberObjectErr,
		NewOwnerObjectErr:       res.NewOwnerObjectErr,
		SpeedCacheErr:           res.SpeedCacheErr,
		SpeedCommunityErr:       res.SpeedCommunityErr,
		PublicCommErr:           res.PublicCommErr,
		EnqueueErr:              res.EnqueueErr,
		ExtinctionConvObjectErr: res.ExtinctionConvObjectErr,
		ExtinctionRankErr:       res.ExtinctionRankErr,
		ExtinctionPinDelErr:     res.ExtinctionPinDelErr,
		ExtinctionPinCleanupErr: res.ExtinctionPinsErr,
	}

	if res.SpeedCacheErr != nil {
		out.InboxUpdateAt = -1
	}

	// Si l'extinction a lu d'autres slots pointant encore vers ConvID dans community:reco:pins:{lang}, on les supprime.
	if in.IsExtinction && in.IsPublicCommunity && recoReady && in.ExtinctionLang != "" && res.ExtinctionPinsErr == nil && len(res.ExtinctionPinsRaw) > 0 {
		var slotsToDelete []string
		for slotStr, convStr := range res.ExtinctionPinsRaw {
			slot, errSlot := strconv.Atoi(slotStr)
			cid := pkg.ParseInt64(convStr)
			if errSlot != nil || slot <= 0 || cid <= 0 {
				continue
			}
			if cid == in.ConvID {
				slotsToDelete = append(slotsToDelete, strconv.Itoa(slot))
			}
		}
		if len(slotsToDelete) > 0 {
			if errHDel := redis.CommunityRecoPins.HDel(ctx, in.ExtinctionLang, slotsToDelete...); errHDel != nil {
				out.ExtinctionPinCleanupErr = errHDel
			}
		}
	}

	return out
}
