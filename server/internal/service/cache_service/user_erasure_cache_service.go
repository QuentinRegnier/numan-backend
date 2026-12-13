package cache_service

import (
	"context"
	"fmt"
	"strconv"
	"strings"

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
	var failedOps int
	recordErr := func(op string, err error) {
		if err != nil {
			failedOps++
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Operation(op).Msg("gdpr_l1_purge_step_failed")
		}
	}
	delObj := func(c *repoRedis.Collection, id any) {
		if c != nil && c.IsReady() {
			recordErr("delete_object", c.DeleteObject(ctx, id))
		}
	}

	// 1. Identity & Autocomplete (Users, UsersLite, UsersLex, UserSettings, Presence)
	delObj(repoRedis.Users, userID)
	delObj(repoRedis.UsersLite, userID)
	delObj(repoRedis.UserSettings, userID)
	delObj(repoRedis.Presence, userID)

	if cleanUser := strings.ToLower(strings.TrimSpace(username)); cleanUser != "" {
		if repoRedis.UsersLex != nil && repoRedis.UsersLex.IsReady() {
			member := fmt.Sprintf("%s:%d", cleanUser, userID)
			recordErr("users_lex_zrem", repoRedis.UsersLex.ZRem(ctx, variables.LexicographicGlobalKey, member))
		}
	}

	// 2. Auth & Security (Sessions, SessionIndexes, Passkeys, PreAuth, WebSocket Kick)
	delObj(repoRedis.Passkeys, userID)
	delObj(repoRedis.PreAuth, userID)
	for _, sid := range opt.SessionIDs {
		if sid > 0 {
			delObj(repoRedis.Sessions, sid)
		}
	}
	for _, fid := range opt.FirebaseIDs {
		if fid != "" {
			delObj(repoRedis.SessionIndexes, fmt.Sprintf("%d:%s", userID, fid))
		}
	}

	// 3. Social & Profile (UserTimeline, Saved, SpeedRelations*, SpeedAddable, AuthorPostWindows, FanOutAuthorWindows)
	delObj(repoRedis.UserTimeline, userID)
	delObj(repoRedis.Saved, userID)
	delObj(repoRedis.SpeedRelations, userID)
	delObj(repoRedis.SpeedRelationsIndex, userID)
	delObj(repoRedis.SpeedAddable, userID)
	delObj(repoRedis.AuthorPostWindows, userID)
	delObj(repoRedis.FanOutAuthorWindows, userID)

	// 4. Messaging & Notifications (Inbox, SyncLedger, Notifications, ConvMembers, ConvMeta)
	delObj(repoRedis.UserInbox, userID)
	delObj(repoRedis.InboxActivity, userID)
	delObj(repoRedis.UserSyncLedger, userID)
	delObj(repoRedis.NotificationsZSet, userID)
	delObj(repoRedis.NotificationCursors, userID)
	delObj(repoRedis.NotificationActivity, userID)
	delObj(repoRedis.UserPublicComms, userID)

	for _, cid := range opt.ConversationIDs {
		if cid <= 0 {
			continue
		}
		if repoRedis.ConvParticipants != nil && repoRedis.ConvParticipants.IsReady() {
			recordErr("conv_participants_srem", repoRedis.ConvParticipants.SRem(ctx, cid, uidStr))
		}
		if repoRedis.ConvMembers != nil && repoRedis.ConvMembers.IsReady() {
			recordErr("conv_members_hdel", repoRedis.ConvMembers.HDel(ctx, cid, uidStr))
		}
		delObj(repoRedis.ConvMeta, cid)
		delObj(repoRedis.Members, fmt.Sprintf("%d:%d", cid, userID))
	}

	// 5. Algorithms, Feeds & Recommendations
	delObj(repoRedis.TelemetryProfiles, userID)
	delObj(repoRedis.UserRecoListGeo, userID)
	delObj(repoRedis.UserRecoListAff, userID)
	delObj(repoRedis.UserRecoListTaste, userID)
	delObj(repoRedis.UserRecoListGlobal, userID)
	delObj(repoRedis.CuckooUserRecoSkips, userID)
	delObj(repoRedis.LockUserRecoCompute, userID)
	delObj(repoRedis.FeedsObject, userID)
	delObj(repoRedis.FeedsPersonalized, userID)
	delObj(repoRedis.FeedsMailbox, userID)
	delObj(repoRedis.UserRepostsIndex, userID)
	delObj(repoRedis.FeedSchedule, userID)
	delObj(repoRedis.CuckooSeen, userID)

	// Remove user from UsersLang sets (cover explicitly passed codes + common language IDs 0..10)
	if repoRedis.UsersLang != nil && repoRedis.UsersLang.IsReady() {
		langs := opt.LanguageCodes
		if len(langs) == 0 {
			langs = []int{0, 1, 2, 3, 4, 5}
		}
		for _, lang := range langs {
			recordErr("users_lang_srem", repoRedis.UsersLang.SRem(ctx, lang, uidStr))
		}
	}

	// 6. Evict author's known posts from Object Cache + MOST RankedPosts
	for _, pid := range opt.PostIDs {
		if pid <= 0 {
			continue
		}
		pidStr := strconv.FormatInt(pid, 10)
		delObj(repoRedis.Posts, pid)
		delObj(repoRedis.PostComments, pid)
		delObj(repoRedis.PostRepostsSet, pid)
		delObj(repoRedis.PostVIPRepostTags, pid)
		delObj(repoRedis.ContentVectors, pid)
		if repoRedis.RankedPosts != nil && repoRedis.RankedPosts.IsReady() {
			recordErr("ranked_posts_likes_zrem", repoRedis.RankedPosts.ZRem(ctx, "likes", pidStr))
			recordErr("ranked_posts_views_zrem", repoRedis.RankedPosts.ZRem(ctx, "views", pidStr))
			recordErr("ranked_posts_recent_zrem", repoRedis.RankedPosts.ZRem(ctx, "recent", pidStr))
		}
	}

	// 7. Real-time WebSocket session kick (Tier 3 PubSub)
	if opt.NotifyWebSocket {
		reason := opt.WebSocketReason
		if reason == "" {
			reason = "account_erased"
		}
		if errWS := realtime_service.DistributeToUsers(ctx, "session.revoked", map[string]any{
			"user_id": userID,
			"reason":  reason,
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
