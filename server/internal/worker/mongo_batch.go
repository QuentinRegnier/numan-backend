package worker

import (
	"context"
	json "github.com/goccy/go-json"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_recommendation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
	libMongo "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// ############################################################################
// # WORKER BATCH : MONGODB (WARM STORAGE L2)
// ############################################################################

// flushMongo groupe les événements par entité, applique le TTL glissant et
// exécute les opérations d'écriture en masse (BulkWrite) sur MongoDB.
func flushMongo(ctx context.Context, events []redis.AsyncEvent) {
	// ── ÉTAPE 1 : GROUPEMENT DES ÉVÉNEMENTS PAR TYPE D'ENTITÉ ───────────────
	grouped := make(map[redis.EntityType][]redis.AsyncEvent)
	for _, e := range events {
		grouped[e.Type] = append(grouped[e.Type], e)
	}

	// Référence temporelle universelle pour rafraîchir le Sliding TTL (Éviction L2)
	now := domain.NowTime()

	// ── ÉTAPE 2 : TRAITEMENT DE CHAQUE COLLECTION BDD ───────────────────────
	for entity, evts := range grouped {
		if entity == redis.EntityUserRecoSkip {
			skips := make([]user_recommendation_models.UserRecoSkipPayload, 0, len(evts))
			for _, e := range evts {
				if e.Action != redis.ActionCreate && e.Action != redis.ActionUpdate {
					continue
				}
				var skip user_recommendation_models.UserRecoSkipPayload
				jsonBytes, err := json.Marshal(e.Payload)
				if err != nil {
					continue
				}
				if err := json.Unmarshal(jsonBytes, &skip); err != nil {
					continue
				}
				skips = append(skips, skip)
			}
			if len(skips) > 0 {
				if err := mongo.BulkUpsertUserRecoSkips(ctx, skips); err != nil {
					numan_log.Error(ctx).Err(err).Worker("mongo_batch").Dep(numan_log.DepMongo).Count(len(skips)).Msg("mongo_user_reco_skips_upsert_failed")
				}
			}
			continue
		}

		var c *mongo.Collection

		switch entity {
		case redis.EntityUser:
			c = mongo.Users
		case redis.EntityUserSettings:
			c = mongo.UserSettings
		case redis.EntitySession:
			c = mongo.Sessions
		case redis.EntityRelation:
			c = mongo.Relations
		case redis.EntityPost:
			c = mongo.Posts
		case redis.EntityComment:
			c = mongo.Comments
		case redis.EntityLike:
			c = mongo.Likes
		case redis.EntityMedia:
			c = mongo.Media
		case redis.EntityMediaBlob:
			c = mongo.MediaBlobs
		case redis.EntityConversation:
			c = mongo.Conversations
		case redis.EntityMembers:
			c = mongo.Members
		case redis.EntityMessage:
			c = mongo.Messages
		case redis.EntityMessageReaction:
			c = mongo.MessageReactions
		case redis.EntitySaved:
			c = mongo.Saved
		case redis.EntityRepost:
			c = mongo.Reposts
		case redis.EntityNotification:
			c = mongo.Notifications
		case redis.EntityPasskey:
			c = mongo.Passkeys
		case redis.EntityArticle:
			c = mongo.Articles
		case redis.EntityInteractionEvent:
			c = mongo.InteractionEvents
		case redis.EntityLCENLog, redis.EntityLegalHold, redis.EntityErasureRequest, redis.EntityWatermarkDelivery:
			// PostgreSQL-authoritative entities (Compliance + WatermarkDeliveries) are never replicated to MongoDB L2.
			continue
		default:
			numan_log.Error(ctx).Worker("mongo_batch").Dep(numan_log.DepMongo).Interface("entity", entity).Msg("mongo_unknown_entity_skipped")
			continue
		}

		if c == nil || c.DB == nil {
			numan_log.Error(ctx).Worker("mongo_batch").Dep(numan_log.DepMongo).Interface("entity", entity).Msg("mongo_target_collection_nil")
			continue
		}

		coll := c.DB.Collection(c.Name)
		var models []libMongo.WriteModel
		hardDeleteCount := uint64(0)

		if entity == redis.EntityArticle {
			models = buildArticleMongoWriteModels(evts, now)
			if len(models) > 0 {
				opts := options.BulkWrite().SetOrdered(variables.MongoBulkWriteOrdered)
				if _, err := coll.BulkWrite(ctx, models, opts); err != nil {
					numan_log.Error(ctx).Err(err).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(c.Name).Count(len(models)).Msg("mongo_articles_bulk_write_failed")
				}
			}
			continue
		}

		// ── ÉTAPE 3 : CONSTRUCTION DES REQUÊTES (WRITE MODELS) ──────────────
		for _, e := range evts {
			switch e.Action {

			// --- INSERTION ---
			case redis.ActionCreate:
				dataBytes, errMarshal := bson.Marshal(e.Payload)
				if errMarshal != nil {
					numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionCreate).Msg("mongo_bson_marshal_failed")
					continue
				}
				var doc bson.M
				if errUnmarshal := bson.Unmarshal(dataBytes, &doc); errUnmarshal != nil {
					numan_log.Error(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionCreate).Msg("mongo_bson_unmarshal_failed")
					continue
				}
				if doc == nil {
					doc = bson.M{}
				}

				// Injection automatique du rafraîchissement TTL
				doc["last_use"] = now

				if entity == redis.EntityMessageReaction {
					// UPSERT spécifique pour les réactions (Clé composite)
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{
							"message_id": doc["message_id"],
							"user_id":    doc["user_id"],
						}).
						SetUpdate(bson.M{"$set": doc}).
						SetUpsert(true))
				} else if entity == redis.EntityMediaBlob {
					// UPSERT idempotent par sha256 pour les blobs physiques dédupliqués
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{"sha256": doc["sha256"]}).
						SetUpdate(bson.M{"$set": doc}).
						SetUpsert(true))
				} else if entity == redis.EntityInteractionEvent {
					// NL-7 : UPSERT strictement idempotent par (user_id, rev)
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{
							"user_id": doc["user_id"],
							"rev":     doc["rev"],
						}).
						SetUpdate(bson.M{"$setOnInsert": doc}).
						SetUpsert(true))
				} else if entity == redis.EntityLike {
					// NL-7 : UPSERT idempotent par (user_id, target_type, target_id)
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{
							"user_id":     doc["user_id"],
							"target_type": doc["target_type"],
							"target_id":   doc["target_id"],
						}).
						SetUpdate(bson.M{"$set": doc}).
						SetUpsert(true))
				} else if entity == redis.EntitySaved {
					// NL-7 : UPSERT idempotent par (user_id, post_id)
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{
							"user_id": doc["user_id"],
							"post_id": doc["post_id"],
						}).
						SetUpdate(bson.M{"$set": doc}).
						SetUpsert(true))
				} else {
					models = append(models, libMongo.NewInsertOneModel().SetDocument(doc))
				}

			// --- MISE À JOUR ---
			case redis.ActionUpdate:
				if entity == redis.EntityRelation {
					// Relation Sociale (Clé composite)
					jsonBytes, errMarshal := json.Marshal(e.Payload)
					if errMarshal != nil {
						numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionUpdate).Msg("mongo_relation_json_marshal_failed")
						continue
					}
					var rel relation_models.RelationPayload
					if errUnmarshal := json.Unmarshal(jsonBytes, &rel); errUnmarshal != nil {
						numan_log.Error(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionUpdate).Msg("mongo_relation_json_unmarshal_failed")
						continue
					}

					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{"primary_id": rel.PrimaryID, "secondary_id": rel.SecondaryID}).
						SetUpdate(bson.M{"$set": bson.M{
							"state":      rel.State,
							"updated_at": rel.UpdatedAt,
							"last_use":   now,
						}}))
				} else {
					// Entité Standard (Par ID Snowflake)
					dataBytes, errMarshal := bson.Marshal(e.Payload)
					if errMarshal != nil {
						numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionUpdate).Msg("mongo_bson_marshal_failed")
						continue
					}
					var doc bson.M
					if errUnmarshal := bson.Unmarshal(dataBytes, &doc); errUnmarshal != nil {
						numan_log.Error(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionUpdate).Msg("mongo_bson_unmarshal_failed")
						continue
					}
					if doc == nil {
						doc = bson.M{}
					}
					doc["last_use"] = now

					// NL-11 : garde anti-écrasement monotone — un événement Write-Behind tardif
					// (revision ou updated_at inférieur) ne peut JAMAIS écraser une copie L2 plus récente.
					// NL-7 : SetUpsert(true) activé afin qu'un update arrivé après éviction TTL L2 soit recréé proprement.
					filter := buildMonotonicMongoUpdateFilter(bson.M{"id": e.ID}, doc)
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(filter).
						SetUpdate(bson.M{"$set": doc}).
						SetUpsert(true))
				}

			// --- SUPPRESSION ---
			case redis.ActionDelete:
				if entity == redis.EntityPost {
					var post post_models.PostPayload
					if e.Payload != nil {
						jsonBytes, errMarshal := json.Marshal(e.Payload)
						if errMarshal != nil {
							numan_log.Warn(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_post_json_marshal_failed")
						} else if errUnmarshal := json.Unmarshal(jsonBytes, &post); errUnmarshal != nil {
							numan_log.Warn(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_post_json_unmarshal_failed")
						}
					}

					// A. Soft Delete du Post
					nowMs := domain.TimeToMillis(now)
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{"id": e.ID}).
						SetUpdate(bson.M{"$set": bson.M{"visibility": -1, "updated_at": nowMs, "last_use": now}}))

					// B. Cascades Asynchrones NoSQL (Hard Deletes des enfants)
					if mongo.Comments != nil && mongo.Comments.DB != nil {
						if _, errDel := mongo.Comments.DB.Collection(mongo.Comments.Name).DeleteMany(ctx, bson.M{"post_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Comments.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_cascade_delete_comments_failed")
						}
					}
					if mongo.Likes != nil && mongo.Likes.DB != nil {
						if _, errDel := mongo.Likes.DB.Collection(mongo.Likes.Name).DeleteMany(ctx, bson.M{"target_id": e.ID, "target_type": 0}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Likes.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_cascade_delete_likes_failed")
						}
					}
					if mongo.Saved != nil && mongo.Saved.DB != nil {
						if _, errDel := mongo.Saved.DB.Collection(mongo.Saved.Name).DeleteMany(ctx, bson.M{"post_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Saved.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_cascade_delete_saved_failed")
						}
					}
					if mongo.Reposts != nil && mongo.Reposts.DB != nil {
						if _, errDel := mongo.Reposts.DB.Collection(mongo.Reposts.Name).DeleteMany(ctx, bson.M{"original_post_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Reposts.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_cascade_delete_reposts_failed")
						}
					}
					if mongo.Media != nil && mongo.Media.DB != nil && len(post.MediaIDs) > 0 {
						if _, errDel := mongo.Media.DB.Collection(mongo.Media.Name).DeleteMany(ctx, bson.M{"id": bson.M{"$in": post.MediaIDs}}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Media.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_cascade_delete_media_failed")
						}
					}

				} else if entity == redis.EntityMessage {
					// Soft Delete du Message
					nowMs := domain.TimeToMillis(now)
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{"id": e.ID}).
						SetUpdate(bson.M{"$set": bson.M{"visibility": false, "updated_at": nowMs, "last_use": now}}))

					// Cascade Asynchrone (Réactions)
					if mongo.MessageReactions != nil && mongo.MessageReactions.DB != nil {
						if _, errDel := mongo.MessageReactions.DB.Collection(mongo.MessageReactions.Name).DeleteMany(ctx, bson.M{"message_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.MessageReactions.Name).MessageID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_cascade_delete_reactions_failed")
						}
					}

				} else if entity == redis.EntityComment {
					// Soft Delete du Commentaire
					models = append(models, libMongo.NewUpdateOneModel().
						SetFilter(bson.M{"id": e.ID}).
						SetUpdate(bson.M{"$set": bson.M{"visibility": -1, "updated_at": now, "last_use": now}}))

				} else if entity == redis.EntityRelation {
					// Hard Delete (Relation)
					jsonBytes, errMarshal := json.Marshal(e.Payload)
					if errMarshal != nil {
						numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_relation_json_marshal_failed")
						continue
					}
					var rel relation_models.RelationPayload
					if errUnmarshal := json.Unmarshal(jsonBytes, &rel); errUnmarshal != nil {
						numan_log.Error(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_relation_json_unmarshal_failed")
						continue
					}

					models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"primary_id": rel.PrimaryID, "secondary_id": rel.SecondaryID}))

				} else if entity == redis.EntityMessageReaction {
					// Hard Delete (Réaction)
					dataBytes, errMarshal := bson.Marshal(e.Payload)
					if errMarshal != nil {
						numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_reaction_bson_marshal_failed")
						continue
					}
					var doc bson.M
					if errUnmarshal := bson.Unmarshal(dataBytes, &doc); errUnmarshal != nil {
						numan_log.Error(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_reaction_bson_unmarshal_failed")
						continue
					}

					models = append(models, libMongo.NewDeleteOneModel().
						SetFilter(bson.M{
							"message_id": doc["message_id"],
							"user_id":    doc["user_id"],
						}))

				} else if entity == redis.EntityLike {
					// NL-7 : Hard Delete par clé métier composite (user_id, target_type, target_id)
					// car TogglePostLike génère un nouvel ID Snowflake lors du unlike.
					if dataBytes, errMarshal := bson.Marshal(e.Payload); errMarshal == nil {
						var doc bson.M
						if errUnmarshal := bson.Unmarshal(dataBytes, &doc); errUnmarshal == nil {
							models = append(models, libMongo.NewDeleteOneModel().
								SetFilter(bson.M{
									"user_id":     doc["user_id"],
									"target_type": doc["target_type"],
									"target_id":   doc["target_id"],
								}))
						}
					} else {
						numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_like_bson_marshal_failed")
					}

				} else if entity == redis.EntitySaved {
					// Hard Delete (Favoris)
					jsonBytes, errMarshal := json.Marshal(e.Payload)
					if errMarshal != nil {
						numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_saved_json_marshal_failed")
						continue
					}
					var sav saved_models.SavedPayload
					if errUnmarshal := json.Unmarshal(jsonBytes, &sav); errUnmarshal != nil {
						numan_log.Error(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_saved_json_unmarshal_failed")
						continue
					}

					models = append(models, libMongo.NewDeleteOneModel().
						SetFilter(bson.M{"user_id": sav.UserID, "post_id": sav.PostID}))

				} else if entity == redis.EntityRepost {
					jsonBytes, errMarshal := json.Marshal(e.Payload)
					if errMarshal != nil {
						numan_log.Error(ctx).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_repost_json_marshal_failed")
						continue
					}
					var rep repost_models.RepostPayload
					if errUnmarshal := json.Unmarshal(jsonBytes, &rep); errUnmarshal != nil {
						numan_log.Error(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(entity), e.ID).Action(numan_log.ActionDelete).Msg("mongo_repost_json_unmarshal_failed")
						continue
					}

					models = append(models, libMongo.NewDeleteOneModel().
						SetFilter(bson.M{"user_id": rep.UserID, "original_post_id": rep.OriginalPostID}))

				} else {
					// Hard Delete Standard
					models = append(models, libMongo.NewDeleteOneModel().
						SetFilter(bson.M{"id": e.ID}))
				}

			// --- SUPPRESSION PHYSIQUE IRRÉVERSIBLE (HARD DELETE L2) ---
			case redis.ActionHardDelete:
				hardDeleteCount++
				if entity == redis.EntityPost {
					var post post_models.PostPayload
					if e.Payload != nil {
						if jsonBytes, errMarshal := json.Marshal(e.Payload); errMarshal == nil {
							if errUnmarshal := json.Unmarshal(jsonBytes, &post); errUnmarshal != nil {
								numan_log.Warn(ctx).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_post_hard_delete_unmarshal_failed")
							}
						}
					}
					models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"id": e.ID}))

					if mongo.Comments != nil && mongo.Comments.DB != nil {
						if _, errDel := mongo.Comments.DB.Collection(mongo.Comments.Name).DeleteMany(ctx, bson.M{"post_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Comments.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_hard_delete_cascade_comments_failed")
						}
					}
					if mongo.Likes != nil && mongo.Likes.DB != nil {
						if _, errDel := mongo.Likes.DB.Collection(mongo.Likes.Name).DeleteMany(ctx, bson.M{"target_id": e.ID, "target_type": 0}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Likes.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_hard_delete_cascade_likes_failed")
						}
					}
					if mongo.Saved != nil && mongo.Saved.DB != nil {
						if _, errDel := mongo.Saved.DB.Collection(mongo.Saved.Name).DeleteMany(ctx, bson.M{"post_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Saved.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_hard_delete_cascade_saved_failed")
						}
					}
					if mongo.Reposts != nil && mongo.Reposts.DB != nil {
						if _, errDel := mongo.Reposts.DB.Collection(mongo.Reposts.Name).DeleteMany(ctx, bson.M{"original_post_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Reposts.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_hard_delete_cascade_reposts_failed")
						}
					}
					if mongo.Media != nil && mongo.Media.DB != nil && len(post.MediaIDs) > 0 {
						if _, errDel := mongo.Media.DB.Collection(mongo.Media.Name).DeleteMany(ctx, bson.M{"id": bson.M{"$in": post.MediaIDs}}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Media.Name).PostID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_hard_delete_cascade_media_failed")
						}
					}

				} else if entity == redis.EntityMessage {
					models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"id": e.ID}))
					if mongo.MessageReactions != nil && mongo.MessageReactions.DB != nil {
						if _, errDel := mongo.MessageReactions.DB.Collection(mongo.MessageReactions.Name).DeleteMany(ctx, bson.M{"message_id": e.ID}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.MessageReactions.Name).MessageID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_hard_delete_cascade_reactions_failed")
						}
					}

				} else if entity == redis.EntityComment {
					models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"id": e.ID}))
					if mongo.Likes != nil && mongo.Likes.DB != nil {
						if _, errDel := mongo.Likes.DB.Collection(mongo.Likes.Name).DeleteMany(ctx, bson.M{"target_id": e.ID, "target_type": 1}); errDel != nil {
							numan_log.Error(ctx).Err(errDel).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Likes.Name).CommentID(e.ID).Action(numan_log.ActionDelete).Msg("mongo_hard_delete_cascade_comment_likes_failed")
						}
					}

				} else if entity == redis.EntityRelation {
					if jsonBytes, errMarshal := json.Marshal(e.Payload); errMarshal == nil {
						var rel relation_models.RelationPayload
						if errUnmarshal := json.Unmarshal(jsonBytes, &rel); errUnmarshal == nil {
							models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"primary_id": rel.PrimaryID, "secondary_id": rel.SecondaryID}))
						}
					}

				} else if entity == redis.EntityMessageReaction {
					if dataBytes, errMarshal := bson.Marshal(e.Payload); errMarshal == nil {
						var doc bson.M
						if errUnmarshal := bson.Unmarshal(dataBytes, &doc); errUnmarshal == nil {
							models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"message_id": doc["message_id"], "user_id": doc["user_id"]}))
						}
					}

				} else if entity == redis.EntityLike {
					if dataBytes, errMarshal := bson.Marshal(e.Payload); errMarshal == nil {
						var doc bson.M
						if errUnmarshal := bson.Unmarshal(dataBytes, &doc); errUnmarshal == nil {
							models = append(models, libMongo.NewDeleteOneModel().
								SetFilter(bson.M{
									"user_id":     doc["user_id"],
									"target_type": doc["target_type"],
									"target_id":   doc["target_id"],
								}))
						}
					}

				} else if entity == redis.EntitySaved {
					if jsonBytes, errMarshal := json.Marshal(e.Payload); errMarshal == nil {
						var sav saved_models.SavedPayload
						if errUnmarshal := json.Unmarshal(jsonBytes, &sav); errUnmarshal == nil {
							models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"user_id": sav.UserID, "post_id": sav.PostID}))
						}
					}

				} else if entity == redis.EntityRepost {
					if jsonBytes, errMarshal := json.Marshal(e.Payload); errMarshal == nil {
						var rep repost_models.RepostPayload
						if errUnmarshal := json.Unmarshal(jsonBytes, &rep); errUnmarshal == nil {
							models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"user_id": rep.UserID, "original_post_id": rep.OriginalPostID}))
						}
					}

				} else {
					models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"id": e.ID}))
				}
			}
		}

		// ── ÉTAPE 4 : EXÉCUTION DU BULK ─────────────────────────────────────────
		if len(models) > 0 {
			opts := options.BulkWrite().SetOrdered(variables.MongoBulkWriteOrdered)
			_, err := coll.BulkWrite(ctx, models, opts)
			if err != nil {
				numan_log.Error(ctx).Err(err).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(c.Name).Count(len(models)).Msg("mongo_bulk_write_failed")
				if hardDeleteCount > 0 {
					metrics.Default().RecordHardDelete(string(entity), "l2", "error", hardDeleteCount)
				}
			} else if hardDeleteCount > 0 {
				metrics.Default().RecordHardDelete(string(entity), "l2", "ok", hardDeleteCount)
			}
		}
	}

	// ── ÉTAPE 5 : EXÉCUTION DES INCÉRMENTATIONS DE COMPTEURS ────────────────
	updateCountersMongo(ctx, events)
}

// updateCountersMongo consolide en mémoire les compteurs (Deltas) avant d'appliquer
// les modifications (via $inc) en un seul lot BulkWrite par collection.
func updateCountersMongo(ctx context.Context, events []redis.AsyncEvent) {
	postLikeDeltas := make(map[int64]int)
	commentLikeDeltas := make(map[int64]int)
	commentDeltas := make(map[int64]int)
	viewDeltas := make(map[int64]int)
	repostDeltas := make(map[int64]int)

	// ISOLATION DES MÉTRIQUES DE MODÉRATION
	postReportDeltas := make(map[int64]int)
	commentReportDeltas := make(map[int64]int)

	messageReactionDeltas := make(map[int64]map[string]int)

	telemetryDwellSum := make(map[int64]float64)
	telemetryDwellSq := make(map[int64]float64)
	telemetryClicks := make(map[int64]int)

	for _, e := range events {
		delta := 0
		if e.Action == redis.ActionCreate {
			delta = 1
		} else if e.Action == redis.ActionDelete {
			delta = -1
		}
		if e.Action == redis.ActionHardDelete {
			continue
		}

		jsonBytes, err := json.Marshal(e.Payload)
		if err != nil {
			numan_log.Error(ctx).Err(err).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity(string(e.Type), e.ID).Msg("mongo_counters_payload_marshal_failed")
			continue
		}

		if e.Type == redis.EntityLike {
			var p struct {
				TargetType int   `json:"target_type"`
				TargetID   int64 `json:"target_id"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.TargetID != 0 {
				if p.TargetType == 0 {
					postLikeDeltas[p.TargetID] += delta
				} else if p.TargetType == 1 {
					commentLikeDeltas[p.TargetID] += delta
				}
			}
		} else if e.Type == redis.EntityRepost {
			var p struct {
				OriginalPostID int64 `json:"original_post_id"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.OriginalPostID != 0 {
				repostDeltas[p.OriginalPostID] += delta
			}
		} else if e.Type == redis.EntityComment {
			var p struct {
				PostID int64 `json:"post_id"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.PostID != 0 {
				commentDeltas[p.PostID] += delta
			}
		} else if e.Type == redis.EntityView {
			var p struct {
				TargetID int64 `json:"target_id"`
				Count    int   `json:"count"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.TargetID != 0 {
				if p.Count != 0 {
					delta = p.Count
				}
				viewDeltas[p.TargetID] += delta
			}
		} else if e.Type == redis.EntityReport {
			var r struct {
				TargetType int     `json:"target_type"`
				TargetIDs  []int64 `json:"target_ids"`
			}
			if err := json.Unmarshal(jsonBytes, &r); err == nil {
				for _, id := range r.TargetIDs {
					// ROUTAGE SÉMANTIQUE STRICT
					switch r.TargetType {
					case variables.ReportTargetPost:
						postReportDeltas[id] += delta
					case variables.ReportTargetComment:
						commentReportDeltas[id] += delta
					case variables.ReportTargetMessage, variables.ReportTargetConversation, variables.ReportTargetUser:
						// Évolution future : Prêt pour incrémenter les métriques sur les autres entités
					default:
						numan_log.Warn(ctx).Worker("mongo_batch").Dep(numan_log.DepMongo).Int("target_type", r.TargetType).Msg("mongo_counters_unhandled_report_target_type")
					}
				}
			}
		} else if e.Type == redis.EntityTelemetry {
			var t telemetry_models.TelemetryEvent
			if err := json.Unmarshal(jsonBytes, &t); err == nil && t.Validate() == nil {
				viewDeltas[t.PostID] += 1 // Une télémétrie correspond toujours à une vue

				dwellVal := float64(t.DwellTimeMs)
				telemetryDwellSum[t.PostID] += dwellVal
				telemetryDwellSq[t.PostID] += dwellVal * dwellVal

				clicks := 0
				if t.IsClicked {
					clicks++
				}
				if t.DeepScroll {
					clicks++
				}
				if t.ProfileVisit {
					clicks++
				}
				telemetryClicks[t.PostID] += clicks
			}
		} else if e.Type == redis.EntityMessage && e.Action == redis.ActionBuild {
			var p struct {
				MessageID int64          `json:"message_id"`
				Deltas    map[string]int `json:"deltas"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.MessageID != 0 {
				if messageReactionDeltas[p.MessageID] == nil {
					messageReactionDeltas[p.MessageID] = make(map[string]int)
				}
				for emoji, d := range p.Deltas {
					messageReactionDeltas[p.MessageID][emoji] += d
				}
			}
		}
	}

	var postModels []libMongo.WriteModel
	var commentModels []libMongo.WriteModel
	var messageModels []libMongo.WriteModel

	now := domain.NowTime()

	// Application des deltas aggrégés (clamp >= 0 côté MongoDB sur décrémentation, symétrique de GREATEST(0, ...) PostgreSQL)
	buildClampedCounterUpdate := func(field string, delta int) any {
		if delta >= 0 {
			return bson.M{"$inc": bson.M{field: delta}, "$set": bson.M{"last_use": now}}
		}
		return bson.A{
			bson.M{"$set": bson.M{
				field: bson.M{"$max": bson.A{
					0,
					bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$" + field, 0}}, delta}},
				}},
				"last_use": now,
			}},
		}
	}
	for id, delta := range postLikeDeltas {
		if delta != 0 {
			postModels = append(postModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(buildClampedCounterUpdate("like_count", delta)))
		}
	}
	for id, delta := range commentLikeDeltas {
		if delta != 0 {
			if delta > 0 {
				commentModels = append(commentModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(bson.M{"$inc": bson.M{"like_count": delta, "score": delta}, "$set": bson.M{"last_use": now}}))
			} else {
				commentModels = append(commentModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(bson.A{
					bson.M{"$set": bson.M{
						"like_count": bson.M{"$max": bson.A{0, bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$like_count", 0}}, delta}}}},
						"score":      bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$score", 0}}, delta}},
						"last_use":   now,
					}},
				}))
			}
		}
	}
	for id, delta := range commentDeltas {
		if delta != 0 {
			postModels = append(postModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(buildClampedCounterUpdate("comment_count", delta)))
		}
	}
	for id, delta := range viewDeltas {
		if delta != 0 {
			postModels = append(postModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(buildClampedCounterUpdate("view_count", delta)))
		}
	}
	for id, delta := range repostDeltas {
		if delta != 0 {
			postModels = append(postModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(buildClampedCounterUpdate("repost_count", delta)))
		}
	}

	// APPLICATION SÉPARÉE DES COMPTEURS DE SIGNALEMENT (L2)
	for id, delta := range postReportDeltas {
		if delta != 0 {
			postModels = append(postModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(bson.M{"$inc": bson.M{"report_count": delta}, "$set": bson.M{"last_use": now}}))
		}
	}
	for id, delta := range commentReportDeltas {
		if delta != 0 {
			commentModels = append(commentModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(bson.M{"$inc": bson.M{"report_count": delta}, "$set": bson.M{"last_use": now}}))
		}
	}

	for id, sum := range telemetryDwellSum {
		postModels = append(postModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": id}).SetUpdate(bson.M{
			"$inc": bson.M{
				"telemetry_dwell_sum": sum,
				"telemetry_dwell_sq":  telemetryDwellSq[id],
				"telemetry_clicks":    telemetryClicks[id],
			},
			"$set": bson.M{"last_use": now},
		}))
	}
	for msgID, deltas := range messageReactionDeltas {
		incMap := bson.M{}
		for emoji, d := range deltas {
			if d != 0 {
				incMap["attachments.reaction_counts."+emoji] = d
			}
		}
		if len(incMap) > 0 {
			messageModels = append(messageModels, libMongo.NewUpdateOneModel().SetFilter(bson.M{"id": msgID}).SetUpdate(bson.M{"$inc": incMap, "$set": bson.M{"last_use": now}}))
		}
	}

	// Exécution des BulkWrite (Moteur L2)
	opts := options.BulkWrite().SetOrdered(variables.MongoBulkWriteOrdered)
	if len(postModels) > 0 && mongo.Posts != nil {
		if _, err := mongo.Posts.DB.Collection(mongo.Posts.Name).BulkWrite(ctx, postModels, opts); err != nil {
			numan_log.Error(ctx).Err(err).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Posts.Name).Count(len(postModels)).Msg("mongo_counters_bulk_write_failed")
		}
	}
	if len(commentModels) > 0 && mongo.Comments != nil {
		if _, err := mongo.Comments.DB.Collection(mongo.Comments.Name).BulkWrite(ctx, commentModels, opts); err != nil {
			numan_log.Error(ctx).Err(err).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Comments.Name).Count(len(commentModels)).Msg("mongo_counters_bulk_write_failed")
		}
	}
	if len(messageModels) > 0 && mongo.Messages != nil {
		if _, err := mongo.Messages.DB.Collection(mongo.Messages.Name).BulkWrite(ctx, messageModels, opts); err != nil {
			numan_log.Error(ctx).Err(err).Worker("mongo_batch").Dep(numan_log.DepMongo).Collection(mongo.Messages.Name).Count(len(messageModels)).Msg("mongo_counters_bulk_write_failed")
		}
	}
}

// shouldReplaceArticleState détermine si le candidat (candidate, candidateDelete) doit supplanter l'état courant
// (existing, existingDelete) selon l'ordre monotone de updated_at et la règle d'irréversibilité du soft-delete.
func shouldReplaceArticleState(existing article_models.ArticlePayload, existingDelete bool, candidate article_models.ArticlePayload, candidateDelete bool) bool {
	// Un soft-delete ne peut jamais être écrasé par une création ou mise à jour active ultérieure/hors-ordre
	if existingDelete || existing.Visibility < 0 {
		if !candidateDelete && candidate.Visibility >= 0 {
			return false
		}
	}
	// Une suppression (soft-delete) l'emporte toujours sur un état actif de timestamp inférieur ou égal, ou même supérieur
	if candidateDelete || candidate.Visibility < 0 {
		return true
	}
	return candidate.UpdatedAt >= existing.UpdatedAt
}

// buildArticleMongoWriteModels consolide un lot d'événements d'articles par ID (idempotence + ordre monotone updated_at)
// et génère les opérations BulkWrite MongoDB L2.
func buildArticleMongoWriteModels(evts []redis.AsyncEvent, now time.Time) []libMongo.WriteModel {
	type consolidatedArticle struct {
		payload      article_models.ArticlePayload
		isDelete     bool
		isHardDelete bool
	}

	dedup := make(map[int64]consolidatedArticle, len(evts))
	order := make([]int64, 0, len(evts))

	for _, e := range evts {
		isHard := e.Action == redis.ActionHardDelete
		var art article_models.ArticlePayload
		if e.Payload != nil {
			jsonBytes, errMarshal := json.Marshal(e.Payload)
			if errMarshal != nil {
				numan_log.Warn(context.Background()).Err(errMarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity("article", e.ID).Msg("mongo_batch_article_marshal_failed")
				if e.Action != redis.ActionDelete && !isHard {
					continue
				}
			} else if errUnmarshal := json.Unmarshal(jsonBytes, &art); errUnmarshal != nil {
				numan_log.Warn(context.Background()).Err(errUnmarshal).Worker("mongo_batch").Dep(numan_log.DepMongo).Entity("article", e.ID).Msg("mongo_batch_article_unmarshal_failed")
				if e.Action != redis.ActionDelete && !isHard {
					continue
				}
			}
		}
		if art.ID <= 0 {
			art.ID = e.ID
		}
		if art.ID <= 0 {
			continue
		}
		isDel := e.Action == redis.ActionDelete || isHard || art.Visibility < 0
		if isDel {
			art.Visibility = variables.ArticleVisibilitySoftDeleted
			if art.UpdatedAt <= 0 {
				art.UpdatedAt = e.Timestamp
			}
		}
		art.Normalize()

		cur, exists := dedup[art.ID]
		if !exists {
			order = append(order, art.ID)
			dedup[art.ID] = consolidatedArticle{payload: art, isDelete: isDel, isHardDelete: isHard}
			continue
		}
		// Un HARD_DELETE est irréversible et l'emporte sur tout autre état
		if cur.isHardDelete {
			continue
		}
		if isHard || shouldReplaceArticleState(cur.payload, cur.isDelete, art, isDel) {
			dedup[art.ID] = consolidatedArticle{payload: art, isDelete: isDel, isHardDelete: isHard}
		}
	}

	models := make([]libMongo.WriteModel, 0, len(order))
	for _, id := range order {
		c := dedup[id]
		if c.isHardDelete {
			models = append(models, libMongo.NewDeleteOneModel().SetFilter(bson.M{"id": id}))
			continue
		}
		if c.isDelete {
			models = append(models, libMongo.NewUpdateOneModel().
				SetFilter(bson.M{"id": id}).
				SetUpdate(bson.M{"$set": bson.M{
					"visibility": variables.ArticleVisibilitySoftDeleted,
					"updated_at": c.payload.UpdatedAt,
					"last_use":   now,
				}}).
				SetUpsert(true))
			continue
		}

		var doc bson.M
		dataBytes, err := bson.Marshal(c.payload)
		if err != nil {
			continue
		}
		if err := bson.Unmarshal(dataBytes, &doc); err != nil {
			continue
		}
		doc["last_use"] = now

		models = append(models, libMongo.NewUpdateOneModel().
			SetFilter(bson.M{"id": id}).
			SetUpdate(bson.M{"$set": doc}).
			SetUpsert(true))
	}
	return models
}
