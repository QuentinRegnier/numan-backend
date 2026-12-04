package media_service

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	miniogo "github.com/minio/minio-go/v7"
	"github.com/vmihailenco/msgpack/v5"
	"go.mongodb.org/mongo-driver/bson"
)

// ############################################################################
// # UTILITAIRES : BUCKET ROUTING & URLS PUBLIQUES S3 (ARTICLES / MAPS)
// ############################################################################

// resolveBucketForStoragePath détermine le bucket S3/MinIO cible selon le préfixe du chemin de stockage.
// Les assets publics d'articles (`articles/`) sont stockés dans `MINIO_PUBLIC_BUCKET_NAME` (défaut: `numan-public`).
// Tous les autres médias utilisateurs restent dans `MINIO_BUCKET_NAME` (défaut: `numan-bucket`).
func resolveBucketForStoragePath(storagePath string) string {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(storagePath), "/")
	if strings.HasPrefix(cleanPath, variables.ArticleMediaStoragePrefix) {
		pubBucket := strings.TrimSpace(os.Getenv("MINIO_PUBLIC_BUCKET_NAME"))
		if pubBucket == "" {
			return variables.DefaultPublicBucketName
		}
		return pubBucket
	}

	privBucket := strings.TrimSpace(os.Getenv("MINIO_BUCKET_NAME"))
	if privBucket == "" {
		return variables.DefaultPrivateBucketName
	}
	return privBucket
}

// GeneratePublicMediaURL génère une URL publique directe (sans signature HMAC ni filigrane)
// à partir de `PUBLIC_MEDIA_BASE_URL` et d'un `storagePath` relatif sûr.
func GeneratePublicMediaURL(storagePath string) string {
	trimmed := strings.TrimSpace(storagePath)
	if trimmed == "" {
		return ""
	}
	// Rejet strict des URLs externes, schémas injectés, traversées de répertoires ou caractères de contrôle
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "://") ||
		strings.HasPrefix(lower, "//") ||
		strings.Contains(trimmed, "..") ||
		strings.Contains(trimmed, "\\") ||
		strings.ContainsAny(trimmed, " \t\r\n\x00?#") {
		return ""
	}

	cleanPath := strings.TrimPrefix(trimmed, "/")
	if cleanPath == "" {
		return ""
	}

	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_MEDIA_BASE_URL")), "/")
	if baseURL == "" {
		baseURL = "/public"
	}

	return fmt.Sprintf("%s/%s", baseURL, cleanPath)
}

// ResolvePublicMediaMapCascade résout en lot (MGET L1 puis cascade L1 -> L2 -> L3 pour les misses)
// une liste d'identifiants de médias d'articles publics (`Visibility == MediaVisibilityPublic` et préfixe `articles/`).
func ResolvePublicMediaMapCascade(ctx context.Context, mediaIDs []int64) map[int64]article_models.ArticleAssetView {
	result := make(map[int64]article_models.ArticleAssetView)
	if len(mediaIDs) == 0 {
		return result
	}

	// Déduplication des IDs strictement positifs
	seen := make(map[int64]struct{}, len(mediaIDs))
	uniqueIDs := make([]int64, 0, len(mediaIDs))
	for _, id := range mediaIDs {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			uniqueIDs = append(uniqueIDs, id)
		}
	}
	if len(uniqueIDs) == 0 {
		return result
	}

	isEligibleArticleAsset := func(mp media_models.MediaPayload) (article_models.ArticleAssetView, bool) {
		cleanPath := strings.TrimPrefix(strings.TrimSpace(mp.StoragePath), "/")
		if mp.ID <= 0 || mp.Visibility != variables.MediaVisibilityPublic {
			return article_models.ArticleAssetView{}, false
		}
		if !strings.HasPrefix(cleanPath, variables.ArticleMediaStoragePrefix) {
			return article_models.ArticleAssetView{}, false
		}
		pubURL := GeneratePublicMediaURL(cleanPath)
		if pubURL == "" {
			return article_models.ArticleAssetView{}, false
		}
		return article_models.ArticleAssetView{
			MediaID:     mp.ID,
			StoragePath: cleanPath,
			URL:         pubURL,
		}, true
	}

	// 1. Batch L1 MGET
	missedIDs := make([]int64, 0)
	if len(uniqueIDs) > 1 && redis.IsReady() && redis.Media != nil {
		if res, errMany := redis.Media.GetMany(ctx, uniqueIDs); errMany == nil && res != nil {
			for _, id := range uniqueIDs {
				raw, found := res.Found[id]
				if !found {
					missedIDs = append(missedIDs, id)
					continue
				}
				var mp media_models.MediaPayload
				if errUn := msgpack.Unmarshal(raw, &mp); errUn != nil {
					missedIDs = append(missedIDs, id)
					continue
				}
				if view, ok := isEligibleArticleAsset(mp); ok {
					result[id] = view
				}
			}
		} else {
			missedIDs = uniqueIDs
		}
	} else {
		missedIDs = uniqueIDs
	}

	// 2. Fallback cascade L1 -> L2 -> L3 pour les misses uniquement
	for _, id := range missedIDs {
		mp, errCascade := getMediaCascade(ctx, id)
		if errCascade != nil {
			continue
		}
		if view, ok := isEligibleArticleAsset(mp); ok {
			result[id] = view
		}
	}

	return result
}

// ############################################################################
// # UTILITAIRES : SÉCURITÉ ET FILIGRANAGE DES URLS (WATERMARK)
// ############################################################################

// deriveMediaVersionOrETag produit un marqueur de version canonique stable pour un média.
// Dès que le média est remplacé ou mis à jour (`UpdatedAt`), la version change et un nouveau
// watermark canonique sera résolu par le worker local.
func deriveMediaVersionOrETag(mp media_models.MediaPayload) string {
	v := mp.UpdatedAt
	if v <= 0 {
		v = mp.CreatedAt
	}
	return fmt.Sprintf("v1:%d", v)
}

// generateWatermarkedURL crée une URL de capacité opaque (`GET /process?cap=<opaque>`)
// signée cryptographiquement (Ed25519 par défaut : l'API détient la clé privée, le service
// watermark ne détient que la clé publique de vérification).
func generateWatermarkedURL(
	mediaID int64,
	mediaStoragePath string,
	mediaVersionOrETag string,
	authorID int64,
	contextType int16,
	contextID int64,
	readerID int64,
) (string, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("WATERMARK_API_URL")), "/")
	signerCfg, err := security.LoadWatermarkSignerConfigFromEnv()
	if err != nil {
		return "", err
	}

	capToken, err := security.IssueWatermarkCapability(signerCfg, security.WatermarkCapabilityInput{
		MediaID:            mediaID,
		ObjectKey:          mediaStoragePath,
		ObjectVersionOrTag: mediaVersionOrETag,
		AuthorID:           authorID,
		RecipientID:        readerID,
		ContextType:        contextType,
		ContextID:          contextID,
	})
	if err != nil {
		return "", err
	}

	return security.BuildWatermarkCapabilityURL(baseURL, capToken), nil
}

// GenerateMediaViewCascade récupère le média (L1->L2->L3) et génère le DTO final (URL de capacité signée).
// Bloque strictement le chargement si le média est en quarantaine (Visibility = 2) ou non public.
func GenerateMediaViewCascade(ctx context.Context, targetMediaID, authorID, contextID, readerID int64) (media_models.MediaView, error) {
	contextType := watermark_models.ContextTypeAvatar
	if contextID > 0 {
		contextType = watermark_models.ContextTypePost
	}
	return GenerateMediaViewWithContextCascade(ctx, targetMediaID, authorID, contextType, contextID, readerID)
}

// GenerateMediaViewWithContextCascade génère une MediaView en précisant explicitement le context_type.
func GenerateMediaViewWithContextCascade(ctx context.Context, targetMediaID, authorID int64, contextType int16, contextID, readerID int64) (media_models.MediaView, error) {
	mediaPayload, errCascade := getMediaCascade(ctx, targetMediaID)
	if errCascade != nil {
		// Error already wrapped by getMediaCascade; propagate it without wrapping again.
		return media_models.MediaView{}, errCascade
	}

	if mediaPayload.Visibility == variables.MediaVisibilityQuarantine {
		return media_models.MediaView{}, numan_error.NewForbidden(
			numan_error.CodeMediaUnderReview,
			"Ce média est en attente de validation par un modérateur et ne peut pas être chargé.",
			nil,
		)
	}
	if mediaPayload.Visibility == variables.MediaVisibilityRejected {
		return media_models.MediaView{}, numan_error.NewForbidden(
			numan_error.CodeMediaRejected,
			"Ce média a été retiré par la modération.",
			nil,
		)
	}
	if mediaPayload.Visibility != variables.MediaVisibilityPublic {
		return media_models.MediaView{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou supprimé.", nil)
	}

	effectiveAuthorID := authorID
	if effectiveAuthorID <= 0 {
		effectiveAuthorID = mediaPayload.OwnerID
	}
	signedURL, errSign := generateWatermarkedURL(
		targetMediaID,
		mediaPayload.StoragePath,
		deriveMediaVersionOrETag(mediaPayload),
		effectiveAuthorID,
		contextType,
		contextID,
		readerID,
	)
	if errSign != nil {
		return media_models.MediaView{}, errSign
	}

	return media_models.MediaView{
		MediaID: targetMediaID,
		URL:     signedURL,
	}, nil
}

// FormatMediaViewsCascade prend une liste d'IDs, résout la cascade d'auto-guérison en privilégiant
// un MGET groupé en mémoire L1 pour éviter le problème N+1, et retourne un tableau de MediaViews sécurisées.
func FormatMediaViewsCascade(ctx context.Context, mediaIDs []int64, authorID, contextID, readerID int64) []media_models.MediaView {
	if len(mediaIDs) == 0 {
		return make([]media_models.MediaView, 0)
	}

	contextType := watermark_models.ContextTypeAvatar
	if contextID > 0 {
		contextType = watermark_models.ContextTypePost
	}

	hydratedViews := make([]media_models.MediaView, 0, len(mediaIDs))

	// Optimisation Batch L1 : un seul appel MGET Redis lorsque plusieurs médias sont demandés
	var batchL1 map[int64]media_models.MediaPayload
	if len(mediaIDs) > 1 && redis.IsReady() && redis.Media != nil {
		if res, errMany := redis.Media.GetMany(ctx, mediaIDs); errMany == nil && res != nil {
			batchL1 = make(map[int64]media_models.MediaPayload, len(res.Found))
			for id, raw := range res.Found {
				var mp media_models.MediaPayload
				if errUn := msgpack.Unmarshal(raw, &mp); errUn == nil {
					batchL1[id] = mp
				}
			}
		}
	}

	for _, id := range mediaIDs {
		if mp, ok := batchL1[id]; ok {
			if mp.Visibility == variables.MediaVisibilityPublic {
				effectiveAuthorID := authorID
				if effectiveAuthorID <= 0 {
					effectiveAuthorID = mp.OwnerID
				}
				if signedURL, errSign := generateWatermarkedURL(
					id,
					mp.StoragePath,
					deriveMediaVersionOrETag(mp),
					effectiveAuthorID,
					contextType,
					contextID,
					readerID,
				); errSign == nil {
					hydratedViews = append(hydratedViews, media_models.MediaView{
						MediaID: id,
						URL:     signedURL,
					})
				} else {
					numan_log.Warn(ctx).Err(errSign).Int64("media_id", id).Msg("Échec signature capacité watermark dans FormatMediaViewsCascade")
				}
			}
			continue
		}
		// Fallback cascade individuel L1 -> L2 -> L3 en cas de miss L1
		if view, err := GenerateMediaViewWithContextCascade(ctx, id, authorID, contextType, contextID, readerID); err == nil {
			hydratedViews = append(hydratedViews, view)
		}
	}

	return hydratedViews
}

// ############################################################################
// # UTILITAIRES : GESTION DES MÉDIAS (CASCADE ET PHYSIQUE)
// ############################################################################

// getMediaCascade récupère les informations d'un média avec une stratégie L1 -> L2 -> L3
// et réhydrate automatiquement les caches manquants.
func getMediaCascade(ctx context.Context, mediaID int64) (media_models.MediaPayload, error) {

	// ── TENTATIVE L1 (RAM OBJECT CACHE) ───────────────────────────────────────
	if mediaPayload, errCache := object_cache_service.GetMediaFromObjectCache(ctx, mediaID); errCache == nil {
		return mediaPayload, nil
	}

	// ── TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────────────────────
	mediaFromMongo, errMongo := mongo.MongoGetMediaByID(ctx, mediaID)
	if errMongo == nil && mediaFromMongo.ID != 0 {
		if errCache := object_cache_service.SetMediaInObjectCache(ctx, mediaFromMongo); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Int64("media_id", mediaID).Msg("Échec de la réhydratation L1 du média depuis L2 MongoDB")
		}
		return mediaFromMongo, nil
	}

	// ── TENTATIVE L3 (POSTGRESQL COLD STORAGE) ────────────────────────────────
	mediaFromPostgres, errPg := postgres.FuncGetMedia(ctx, mediaID)
	if errPg != nil {
		if appErr, ok := numan_error.AsAppError(errPg); !ok || appErr.HTTPStatus >= http.StatusInternalServerError {
			numan_log.Error(ctx).Err(errPg).Int64("media_id", mediaID).Msg("Erreur L3 lors de la récupération du média en cascade")
		}
		// Error already wrapped by postgres.FuncGetMedia; propagate it without wrapping again.
		return media_models.MediaPayload{}, errPg
	}

	if mediaFromPostgres.ID != 0 {
		// AUTO-GUÉRISON L1 (Synchrone en RAM)
		if errCache := object_cache_service.SetMediaInObjectCache(ctx, mediaFromPostgres); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Int64("media_id", mediaFromPostgres.ID).Msg("Échec de la réhydratation L1 du média depuis L3 PostgreSQL")
		}

		// AUTO-GUÉRISON L2 (Asynchrone vers Mongo via Worker)
		go func(m media_models.MediaPayload) {
			bgCtx := context.Background()
			// La clé de partition est OwnerID pour grouper les médias d'un même utilisateur
			if errQ := redis.EnqueueDB(bgCtx, m.ID, m.OwnerID, redis.EntityMedia, redis.ActionUpdate, m, redis.TargetMongo); errQ != nil {
				numan_log.Warn(bgCtx).Err(errQ).Int64("media_id", m.ID).Msg("Échec de la réhydratation asynchrone L2 du média vers MongoDB")
			}
		}(mediaFromPostgres)

		return mediaFromPostgres, nil
	}

	return media_models.MediaPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou expiré.", nil)
}

// RemovePhysicalMedia détruit physiquement le fichier sur le stockage S3/MinIO.
// Utilisé par les suppressions unitaires et le Garbage Collector asynchrone.
// Protège strictement les préfixes statiques opérateur (`maps/` et `static/`).
func RemovePhysicalMedia(ctx context.Context, storagePath string) error {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(storagePath), "/")
	if cleanPath == "" {
		return nil
	}
	if strings.HasPrefix(cleanPath, variables.MapsStoragePrefix) || strings.HasPrefix(cleanPath, variables.StaticStoragePrefix) {
		return nil
	}
	if minio.MinioClient == nil {
		return numan_error.NewInternal(numan_error.New("minio client is not initialized"))
	}

	bucketName := resolveBucketForStoragePath(cleanPath)

	err := minio.MinioClient.RemoveObject(ctx, bucketName, cleanPath, miniogo.RemoveObjectOptions{})
	if err != nil && !isS3NoSuchKeyError(err) {
		numan_log.Error(ctx).Err(err).Str("bucket", bucketName).Str("path", cleanPath).Msg("Échec de la suppression physique du fichier sur MinIO")
		return numan_error.NewInternal(err)
	}

	return nil
}

// DecodeMediaVisibilityJSON désérialise de manière rétrocompatible une visibilité JSON (booléen legacy ou entier).
func DecodeMediaVisibilityJSON(data []byte) (int, error) {
	str := string(data)
	if str == "true" {
		return variables.MediaVisibilityPublic, nil
	}
	if str == "false" {
		return variables.MediaVisibilityPending, nil
	}
	val, err := strconv.Atoi(str)
	if err != nil {
		return 0, numan_error.NewAppError(http.StatusBadRequest, numan_error.CodeInvalidPayload, "Valeur JSON invalide pour MediaVisibility", err)
	}
	return val, nil
}

// DecodeMediaVisibilityBSON désérialise de manière rétrocompatible une valeur BSON
// (booléen legacy ou entier) via l'API moderne bson.RawValue.
func DecodeMediaVisibilityBSON(raw bson.RawValue) (int, error) {
	switch raw.Type {
	case bson.TypeBoolean:
		if raw.Boolean() {
			return variables.MediaVisibilityPublic, nil
		}
		return variables.MediaVisibilityPending, nil

	case bson.TypeInt32:
		if len(raw.Value) != 4 {
			return 0, numan_error.NewAppError(
				http.StatusBadRequest,
				numan_error.CodeInvalidPayload,
				"Valeur BSON Int32 invalide pour MediaVisibility",
				nil,
			)
		}
		return int(int32(binary.LittleEndian.Uint32(raw.Value))), nil

	case bson.TypeInt64:
		if len(raw.Value) != 8 {
			return 0, numan_error.NewAppError(
				http.StatusBadRequest,
				numan_error.CodeInvalidPayload,
				"Valeur BSON Int64 invalide pour MediaVisibility",
				nil,
			)
		}
		return int(int64(binary.LittleEndian.Uint64(raw.Value))), nil

	case bson.TypeDouble:
		if len(raw.Value) != 8 {
			return 0, numan_error.NewAppError(
				http.StatusBadRequest,
				numan_error.CodeInvalidPayload,
				"Valeur BSON Double invalide pour MediaVisibility",
				nil,
			)
		}
		value := math.Float64frombits(binary.LittleEndian.Uint64(raw.Value))
		return int(value), nil

	default:
		return 0, numan_error.NewAppError(
			http.StatusBadRequest,
			numan_error.CodeInvalidPayload,
			fmt.Sprintf(
				"Type BSON non supporté %v pour MediaVisibility",
				raw.Type,
			),
			nil,
		)
	}
}
