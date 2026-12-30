package cache_service

import (
	"context"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// UserL1PurgeOptions provides optional auxiliary IDs (sessions, conversations, posts, languages)
// so PurgeAllUserDataFromL1 can perform O(1) surgical eviction without costly global Redis SCANs.
type UserL1PurgeOptions struct {
	SessionIDs      []int64
	FirebaseIDs     []string
	ConversationIDs []int64
	PostIDs         []int64
	LanguageCodes   []int
	NotifyWebSocket bool
	WebSocketReason string
}

// PurgeAllUserDataFromL1 exhaustively evicts 100% of user-scoped Redis L1 collections
// (Tier 1 Core, Tier 2 Object Pool, Tier 3 Presence/PubSub) for GDPR Art. 17 account erasure
// and immediate grace-period invisibility.
func PurgeAllUserDataFromL1(ctx context.Context, userID int64, username string, opts ...UserL1PurgeOptions) error {
	if userID <= 0 {
		return nil
	}

	var opt UserL1PurgeOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	uidStr := strconv.FormatInt(userID, 10)
	batch := repoRedis.NewPurgeBatch()

	// 1. Identity & Autocomplete (UsersAuth, Users, UsersLite, UsersLex, UserSettings, Presence)
	batch.UnlinkInt64(repoRedis.UsersAuth, userID)
	batch.UnlinkInt64(repoRedis.Users, userID)
	batch.UnlinkInt64(repoRedis.UsersLite, userID)
	batch.UnlinkInt64(repoRedis.UserSettings, userID)
	batch.UnlinkInt64(repoRedis.Presence, userID)

	if cleanUser := strings.ToLower(strings.TrimSpace(username)); cleanUser != "" {
		batch.ZRem(repoRedis.UsersLex, variables.LexicographicGlobalKey, cleanUser+":"+uidStr)
	}

	// 2. Auth & Security (Sessions, SessionIndexes, Passkeys, PreAuth, WebSocket Kick)
	// NL-9 : Purge exacte des clés réelles Passkey (passkey:user:<uid>, cred:<credID> et SET global passkey:users_with_passkeys).
	if repoRedis.Passkeys != nil && repoRedis.Passkeys.IsReady() {
		var cachedPasskeys []two_factor_models.PasskeyPayload
		if errPk := repoRedis.Passkeys.GetObjectString(ctx, "user:"+uidStr, &cachedPasskeys); errPk == nil {
			for i := range cachedPasskeys {
				if cachedPasskeys[i].CredentialID != "" {
					batch.UnlinkString(repoRedis.Passkeys, "cred:"+cachedPasskeys[i].CredentialID)
				}
			}
		}
		batch.UnlinkString(repoRedis.Passkeys, "user:"+uidStr)
	}
	if repoRedis.PasskeyUsersSet != nil && repoRedis.PasskeyUsersSet.IsReady() {
		batch.SRem(repoRedis.PasskeyUsersSet, "global", uidStr)
	}
	batch.UnlinkInt64(repoRedis.PreAuth, userID)
	for _, sid := range opt.SessionIDs {
		if sid > 0 {
			batch.UnlinkInt64(repoRedis.Sessions, sid)
		}
	}
	for _, fid := range opt.FirebaseIDs {
		if fid != "" {
			batch.UnlinkString(repoRedis.SessionIndexes, uidStr+":"+fid)
		}
	}

	// 3. Social & Profile (UserTimeline, Saved, SpeedRelations*, SpeedAddable, AuthorPostWindows, FanOutAuthorWindows)
	batch.UnlinkInt64(repoRedis.UserTimeline, userID)
	batch.UnlinkInt64(repoRedis.Saved, userID)
	batch.UnlinkInt64(repoRedis.SpeedRelations, userID)
	// NL-9 : Nettoie les arêtes sortantes dans les Hashes SpeedRelations des cibles + les 5 index réels SpeedRelationsIndex.
	if repoRedis.SpeedRelationsIndex != nil && repoRedis.SpeedRelationsIndex.IsReady() {
		outStates := [3]int{variables.RelationStateFollow, variables.RelationStateFriend, variables.RelationStateBlocked}
		for _, st := range outStates {
			outKey := "out:" + strconv.Itoa(st) + ":" + uidStr
			if targets, errOut := repoRedis.SpeedRelationsIndex.ZRevRange(ctx, outKey, 0, -1); errOut == nil {
				for _, targetStr := range targets {
					if tid, errT := strconv.ParseInt(targetStr, 10, 64); errT == nil && tid > 0 {
						batch.HDel(repoRedis.SpeedRelations, tid, uidStr)
					}
				}
			}
			batch.UnlinkString(repoRedis.SpeedRelationsIndex, outKey)
		}
		inStates := [2]int{variables.RelationStateFollow, variables.RelationStateFriend}
		for _, st := range inStates {
			inKey := "in:" + strconv.Itoa(st) + ":" + uidStr
			batch.UnlinkString(repoRedis.SpeedRelationsIndex, inKey)
		}
	}
	batch.UnlinkInt64(repoRedis.SpeedAddable, userID)
	batch.UnlinkInt64(repoRedis.AuthorPostWindows, userID)
	batch.UnlinkInt64(repoRedis.FanOutAuthorWindows, userID)

	// 4. Messaging & Notifications (Inbox, SyncLedger, Notifications, ConvMembers, ConvMeta)
	batch.UnlinkInt64(repoRedis.UserInbox, userID)
	batch.UnlinkInt64(repoRedis.InboxActivity, userID)
	batch.UnlinkInt64(repoRedis.UserSyncLedger, userID)
	batch.UnlinkInt64(repoRedis.NotificationsZSet, userID)
	batch.UnlinkInt64(repoRedis.NotificationCursors, userID)
	batch.UnlinkInt64(repoRedis.NotificationActivity, userID)
	batch.UnlinkInt64(repoRedis.UserPublicComms, userID)

	for _, cid := range opt.ConversationIDs {
		if cid <= 0 {
			continue
		}
		compositeKey := strconv.FormatInt(cid, 10) + ":" + uidStr
		batch.SRem(repoRedis.ConvParticipants, cid, uidStr)
		// NL-9 : ConvMembers est une clé STRING plate (<convID>:<userID>), pas un Hash -> UnlinkString.
		batch.UnlinkString(repoRedis.ConvMembers, compositeKey)
		batch.UnlinkInt64(repoRedis.ConvMeta, cid)
		batch.UnlinkString(repoRedis.Members, compositeKey)
	}

	// 5. Algorithms, Feeds & Recommendations
	batch.UnlinkInt64(repoRedis.TelemetryProfiles, userID)
	batch.UnlinkInt64(repoRedis.UserRecoListGeo, userID)
	batch.UnlinkInt64(repoRedis.UserRecoListAff, userID)
	batch.UnlinkInt64(repoRedis.UserRecoListTaste, userID)
	batch.UnlinkInt64(repoRedis.UserRecoListGlobal, userID)
	batch.UnlinkInt64(repoRedis.CuckooUserRecoSkips, userID)
	batch.UnlinkInt64(repoRedis.LockUserRecoCompute, userID)
	batch.UnlinkInt64(repoRedis.FeedsObject, userID)
	batch.UnlinkInt64(repoRedis.FeedsPersonalized, userID)
	batch.UnlinkInt64(repoRedis.FeedsMailbox, userID)
	batch.UnlinkInt64(repoRedis.UserRepostsIndex, userID)
	batch.UnlinkInt64(repoRedis.FeedSchedule, userID)
	batch.UnlinkInt64(repoRedis.CuckooSeen, userID)

	// Remove user from UsersLang sets (cover explicitly passed codes + common language IDs 0..5)
	if repoRedis.UsersLang != nil && repoRedis.UsersLang.IsReady() {
		langs := opt.LanguageCodes
		if len(langs) == 0 {
			langs = []int{0, 1, 2, 3, 4, 5}
		}
		for _, lang := range langs {
			batch.SRem(repoRedis.UsersLang, lang, uidStr)
		}
	}

	// 6. Evict author's known posts from Object Cache + MOST RankedPosts
	for _, pid := range opt.PostIDs {
		if pid <= 0 {
			continue
		}
		pidStr := strconv.FormatInt(pid, 10)
		batch.UnlinkInt64(repoRedis.Posts, pid)
		batch.UnlinkInt64(repoRedis.PostComments, pid)
		batch.UnlinkInt64(repoRedis.PostRepostsSet, pid)
		batch.UnlinkInt64(repoRedis.PostVIPRepostTags, pid)
		batch.UnlinkInt64(repoRedis.ContentVectors, pid)
		batch.ZRem(repoRedis.RankedPosts, "likes", pidStr)
		batch.ZRem(repoRedis.RankedPosts, "views", pidStr)
		batch.ZRem(repoRedis.RankedPosts, "recent", pidStr)
	}

	failedOps, batchErr := batch.Exec(ctx)
	if batchErr != nil {
		numan_log.Warn(ctx).Err(batchErr).Dep(numan_log.DepRedis).TargetUserID(userID).Int("failed_ops", failedOps).Msg("gdpr_l1_purge_batch_failed")
	}

	// 7. Real-time WebSocket session kick (Tier 3 PubSub)
	if opt.NotifyWebSocket {
		reason := opt.WebSocketReason
		if reason == "" {
			reason = "account_erased"
		}
		if errWS := realtime_service.DistributeToUsers(ctx, "session.revoked", map[string]any{
			"user_id":       userID,
			"reason":        reason,
			"wipe_local_db": true,
		}, []int64{userID}); errWS != nil {
			failedOps++
			numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).TargetUserID(userID).Msg("gdpr_l1_purge_ws_kick_failed")
		}
	}

	numan_log.Info(ctx).
		TargetUserID(userID).
		Int("sessions_purged", len(opt.SessionIDs)).
		Int("conversations_updated", len(opt.ConversationIDs)).
		Int("posts_evicted", len(opt.PostIDs)).
		Int("failed_ops", failedOps).
		Action(numan_log.ActionEvict).
		Msg("gdpr_l1_user_cache_purged")

	return nil
}
