package mongo

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
)

// FuncPurgeUserFromAllL2Collections executes targeted GDPR Art. 17 erasure across all user-scoped
// MongoDB L2 warm cache collections, while dissociating sender_id -> 0 on retained third-party DMs.
func FuncPurgeUserFromAllL2Collections(ctx context.Context, userID int64) (int64, error) {
	if userID <= 0 {
		return 0, nil
	}

	var totalModified int64
	deleteFrom := func(coll *Collection, filter bson.M, label string) {
		if coll == nil || coll.DB == nil {
			return
		}
		res, err := coll.DB.Collection(coll.Name).DeleteMany(ctx, filter)
		if err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(label).Operation("gdpr_l2_delete_many").TargetUserID(userID).Err(err).Msg("mongo_gdpr_l2_purge_failed")
			return
		}
		totalModified += res.DeletedCount
	}

	// 1. Auth & Identity collections
	deleteFrom(Users, bson.M{"_id": userID}, "auth.users")
	deleteFrom(UserSettings, bson.M{"$or": bson.A{bson.M{"_id": userID}, bson.M{"user_id": userID}}}, "auth.user_settings")
	deleteFrom(Sessions, bson.M{"user_id": userID}, "auth.sessions")
	deleteFrom(Relations, bson.M{"$or": bson.A{bson.M{"primary_id": userID}, bson.M{"secondary_id": userID}}}, "auth.relations")
	deleteFrom(Passkeys, bson.M{"user_id": userID}, "auth.user_passkeys")

	// 2. Content collections
	deleteFrom(Posts, bson.M{"user_id": userID}, "content.posts")
	deleteFrom(Comments, bson.M{"user_id": userID}, "content.comments")
	deleteFrom(Likes, bson.M{"user_id": userID}, "content.likes")
	deleteFrom(Media, bson.M{"owner_id": userID}, "content.media")
	deleteFrom(Saved, bson.M{"user_id": userID}, "content.saved")
	deleteFrom(Reposts, bson.M{"user_id": userID}, "content.reposts")

	// 3. Messaging memberships & reactions (dissociate kept messages instead of destroying third-party chats)
	deleteFrom(Members, bson.M{"user_id": userID}, "messaging.members")
	deleteFrom(MessageReactions, bson.M{"user_id": userID}, "messaging.message_reactions")

	if Messages != nil && Messages.DB != nil {
		resUpd, errUpd := Messages.DB.Collection(Messages.Name).UpdateMany(
			ctx,
			bson.M{"sender_id": userID},
			bson.M{"$set": bson.M{"sender_id": int64(0)}},
		)
		if errUpd != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Messages.Name).Operation("gdpr_l2_dissociate_sender").TargetUserID(userID).Err(errUpd).Msg("mongo_gdpr_l2_sender_dissociation_failed")
		} else {
			totalModified += resUpd.ModifiedCount
		}
	}

	// 4. Notifications & Recommendation Skips
	deleteFrom(Notifications, bson.M{"$or": bson.A{bson.M{"user_id": userID}, bson.M{"actor_id": userID}}}, "activity.notifications")
	deleteFrom(UserRecoSkips, bson.M{"$or": bson.A{bson.M{"user_id": userID}, bson.M{"skipped_user_id": userID}}}, "user_reco_skips")

	// 5. Billing L2 Entitlement projection (non-authoritative cache; statutory ledger stays in PostgreSQL)
	deleteFrom(BillingEntitlements, bson.M{"id": userID}, "billing.entitlements")

	return totalModified, nil
}

// FuncRedactMessageContentL2 updates a redacted message document in MongoDB L2 warm cache.
func FuncRedactMessageContentL2(ctx context.Context, messageID int64, redactedText string, purgeAttachments bool, nowMs int64) error {
	if messageID <= 0 || Messages == nil || Messages.DB == nil {
		return nil
	}
	setDoc := bson.M{
		"content":    redactedText,
		"updated_at": nowMs,
	}
	if purgeAttachments {
		setDoc["attachments"] = bson.M{
			"media_unavailable": true,
			"placeholder":       "[media_unavailable]",
		}
	}
	_, err := Messages.DB.Collection(Messages.Name).UpdateOne(
		ctx,
		bson.M{"_id": messageID},
		bson.M{"$set": setDoc},
	)
	if err != nil {
		numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Messages.Name).Operation("gdpr_l2_redact_message").MessageID(messageID).Err(err).Msg("mongo_gdpr_l2_message_redact_failed")
	}
	return nil
}
