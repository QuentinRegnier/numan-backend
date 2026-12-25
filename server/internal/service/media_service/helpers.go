package media_service

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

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
				if object_cache_service.IsMediaNegativeCacheBytes(raw) {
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

var (
	watermarkAPIURLOnce   sync.Once
	watermarkAPIURLCached string
)

func getWatermarkAPIURL() string {
	if !testing.Testing() {
		watermarkAPIURLOnce.Do(func() {
			watermarkAPIURLCached = strings.TrimRight(strings.TrimSpace(os.Getenv("WATERMARK_API_URL")), "/")
		})
		return watermarkAPIURLCached
	}
	return strings.TrimRight(strings.TrimSpace(os.Getenv("WATERMARK_API_URL")), "/")
}

// deriveMediaVersionOrETag produit un marqueur de version canonique stable pour un média.
// Dès que le média est remplacé ou mis à jour (`UpdatedAt`), la version change et un nouveau
// watermark canonique sera résolu par le worker local.
func deriveMediaVersionOrETag(mp media_models.MediaPayload) string {
	v := mp.UpdatedAt
	if v <= 0 {
		v = mp.CreatedAt
	}
	var stack [32]byte
	b := append(stack[:0], "v1:"...)
	b = strconv.AppendInt(b, v, 10)
	return string(b)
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
	baseURL := getWatermarkAPIURL()
	signerCfg, err := security.GetCachedWatermarkSignerConfig()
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

// AvatarMediaRequest décrit un avatar à résoudre en lot (mediaID + authorID associé).
type AvatarMediaRequest struct {
	MediaID  int64
	AuthorID int64
}

type requestMediaCacheKey struct{}

type requestMediaEntry struct {
	payload media_models.MediaPayload
	err     error
}

// WithRequestMediaCache attache un cache de déduplication strictement limité à la durée
// de la requête HTTP courante (jamais partagé entre requêtes) afin d'éviter des cascades
// L1->L2->L3 redondantes sur un même mediaID (ex: avatar de l'utilisateur dans /profile/get).
func WithRequestMediaCache(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if _, ok := ctx.Value(requestMediaCacheKey{}).(*sync.Map); ok {
		return ctx
	}
	return context.WithValue(ctx, requestMediaCacheKey{}, &sync.Map{})
}

func getRequestMediaCache(ctx context.Context) *sync.Map {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(requestMediaCacheKey{}).(*sync.Map)
	return m
}

var mediaBatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 2048))
	},
}

func setMediaManyRaw(ctx context.Context, items []media_models.MediaPayload) error {
	if len(items) == 0 || !redis.IsReady() || redis.Media == nil {
		return nil
	}
	if len(items) == 1 {
		return object_cache_service.SetMediaInObjectCache(ctx, items[0])
	}
	buf := mediaBatchBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1<<20 {
			mediaBatchBufPool.Put(buf)
		}
	}()
	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	offsets := make([]int, len(items))
	for i := range items {
		offsets[i] = buf.Len()
		if err := enc.Encode(&items[i]); err != nil {
			msgpack.PutEncoder(enc)
			return err
		}
	}
	msgpack.PutEncoder(enc)
	allBytes := buf.Bytes()
	encoded := make([]redis.EncodedInt64Item, len(items))
	for i := range items {
		end := len(allBytes)
		if i+1 < len(items) {
			end = offsets[i+1]
		}
		encoded[i] = redis.EncodedInt64Item{ID: items[i].ID, Data: allBytes[offsets[i]:end]}
	}
	return redis.Media.SetManyRaw(ctx, encoded)
}

var errAvatarMediaNotFound = numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou expiré.", nil)

// GenerateAvatarViewsBatch résout et signe en lot les avatars L1 en 1 RTT (MGetInt64Strings + UnmarshalMsgPackString)
// avec fallback cascade individuel L1 -> L2 -> L3 sur les entrées absentes ou invalides.
// Retourne deux slices alignées 1:1 avec `reqs` (views[i], errs[i]).
func GenerateAvatarViewsBatch(ctx context.Context, reqs []AvatarMediaRequest, readerID int64) ([]media_models.MediaView, []error) {
	n := len(reqs)
	if n == 0 {
		return nil, nil
	}
	views := make([]media_models.MediaView, n)
	errs := make([]error, n)

	if n == 1 {
		views[0], errs[0] = GenerateMediaViewCascade(ctx, reqs[0].MediaID, reqs[0].AuthorID, 0, readerID)
		return views, errs
	}

	reqCache := getRequestMediaCache(ctx)
	signAvatarPayload := func(idx int, req AvatarMediaRequest, mp media_models.MediaPayload) {
		if mp.Visibility == variables.MediaVisibilityQuarantine {
			errs[idx] = numan_error.NewForbidden(
				numan_error.CodeMediaUnderReview,
				"Ce média est en attente de validation par un modérateur et ne peut pas être chargé.",
				nil,
			)
			return
		}
		if mp.Visibility == variables.MediaVisibilityRejected {
			errs[idx] = numan_error.NewForbidden(
				numan_error.CodeMediaRejected,
				"Ce média a été retiré par la modération.",
				nil,
			)
			return
		}
		if mp.Visibility != variables.MediaVisibilityPublic {
			errs[idx] = numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou supprimé.", nil)
			return
		}
		effectiveAuthorID := req.AuthorID
		if effectiveAuthorID <= 0 {
			effectiveAuthorID = mp.OwnerID
		}
		signedURL, errSign := generateWatermarkedURL(
			req.MediaID,
			mp.StoragePath,
			deriveMediaVersionOrETag(mp),
			effectiveAuthorID,
			watermark_models.ContextTypeAvatar,
			0,
			readerID,
		)
		if errSign != nil {
			errs[idx] = errSign
			return
		}
		views[idx] = media_models.MediaView{
			MediaID: req.MediaID,
			URL:     signedURL,
		}
	}

	// Déduplication + filtrage par cache intra-requête si présent
	pendingIndices := make([]int, 0, n)
	mediaIDs := make([]int64, 0, n)
	for i, r := range reqs {
		if reqCache != nil {
			if v, ok := reqCache.Load(r.MediaID); ok {
				entry := v.(requestMediaEntry)
				if entry.err != nil {
					errs[i] = entry.err
				} else {
					signAvatarPayload(i, r, entry.payload)
				}
				continue
			}
		}
		pendingIndices = append(pendingIndices, i)
		mediaIDs = append(mediaIDs, r.MediaID)
	}
	if len(pendingIndices) == 0 {
		return views, errs
	}

	var raws []string
	var found []bool
	if redis.IsReady() && redis.Media != nil {
		if r, f, errMany := redis.Media.MGetInt64Strings(ctx, mediaIDs); errMany == nil {
			raws, found = r, f
		}
	}

	var missingMediaIDs []int64
	var missingIndices []int
	for j, i := range pendingIndices {
		req := reqs[i]
		if len(found) > j && found[j] {
			if object_cache_service.IsMediaNegativeCacheRaw(raws[j]) {
				errs[i] = errAvatarMediaNotFound
				if reqCache != nil {
					reqCache.Store(req.MediaID, requestMediaEntry{err: errAvatarMediaNotFound})
				}
				continue
			}
			var mp media_models.MediaPayload
			if errUn := redis.UnmarshalMsgPackString(raws[j], &mp); errUn == nil {
				if reqCache != nil {
					reqCache.Store(req.MediaID, requestMediaEntry{payload: mp})
				}
				signAvatarPayload(i, req, mp)
				continue
			}
		}
		missingMediaIDs = append(missingMediaIDs, req.MediaID)
		missingIndices = append(missingIndices, i)
	}

	if len(missingIndices) > 0 {
		// Déduplication des MediaIDs manquants pour éviter des requêtes L2/L3 redondantes.
		uniqueMissingIDs := missingMediaIDs
		if len(missingMediaIDs) > 1 {
			seenMissing := make(map[int64]struct{}, len(missingMediaIDs))
			dedup := make([]int64, 0, len(missingMediaIDs))
			for _, mid := range missingMediaIDs {
				if _, ok := seenMissing[mid]; !ok {
					seenMissing[mid] = struct{}{}
					dedup = append(dedup, mid)
				}
			}
			uniqueMissingIDs = dedup
		}

		var mongoByID map[int64]media_models.MediaPayload
		mongoBatchChecked := false
		if len(uniqueMissingIDs) > 1 {
			if mongoMedia, errMongo := mongo.MongoLoadMedia(uniqueMissingIDs); errMongo == nil {
				mongoBatchChecked = true
				if len(mongoMedia) > 0 {
					mongoByID = make(map[int64]media_models.MediaPayload, len(mongoMedia))
					for _, mp := range mongoMedia {
						mongoByID[mp.ID] = mp
					}
					if errHeal := setMediaManyRaw(ctx, mongoMedia); errHeal != nil {
						numan_log.Warn(ctx).Err(errHeal).Dep(numan_log.DepRedis).Msg("avatar_media_batch_l1_heal_failed")
					}
				}
			}
		}

		// Signe ceux trouvés en L2 MongoDB et collecte les seuls IDs restants pour L3 PostgreSQL.
		var pgIndices []int
		for _, i := range missingIndices {
			req := reqs[i]
			if mp, ok := mongoByID[req.MediaID]; ok && mp.Visibility == variables.MediaVisibilityPublic {
				effectiveAuthorID := req.AuthorID
				if effectiveAuthorID <= 0 {
					effectiveAuthorID = mp.OwnerID
				}
				signedURL, errSign := generateWatermarkedURL(
					req.MediaID,
					mp.StoragePath,
					deriveMediaVersionOrETag(mp),
					effectiveAuthorID,
					watermark_models.ContextTypeAvatar,
					0,
					readerID,
				)
				if errSign != nil {
					errs[i] = errSign
					continue
				}
				views[i] = media_models.MediaView{
					MediaID: req.MediaID,
					URL:     signedURL,
				}
				continue
			}
			if mongoBatchChecked {
				// Déjà vérifié en L1 Redis ET en L2 MongoDB : on interroge directement L3 PostgreSQL (sans refaire Redis+Mongo).
				pgIndices = append(pgIndices, i)
			} else {
				views[i], errs[i] = GenerateMediaViewCascade(ctx, req.MediaID, req.AuthorID, 0, readerID)
			}
		}

		if len(pgIndices) > 0 {
			seenPG := make(map[int64]struct{}, len(pgIndices))
			pgMediaIDs := make([]int64, 0, len(pgIndices))
			for _, idx := range pgIndices {
				mid := reqs[idx].MediaID
				if _, dup := seenPG[mid]; !dup {
					seenPG[mid] = struct{}{}
					pgMediaIDs = append(pgMediaIDs, mid)
				}
			}
			pgByID, errPg := postgres.FuncLoadMediaBatch(ctx, pgMediaIDs)
			if errPg != nil {
				for _, idx := range pgIndices {
					errs[idx] = errPg
				}
			} else {
				healList := make([]media_models.MediaPayload, 0, len(pgByID))
				seenHeal := make(map[int64]struct{}, len(pgByID))
				var negCacheIDs []int64
				var seenNeg map[int64]struct{}
				for _, idx := range pgIndices {
					req := reqs[idx]
					mp, ok := pgByID[req.MediaID]
					if !ok || mp.ID == 0 {
						errs[idx] = errAvatarMediaNotFound
						if reqCache != nil {
							reqCache.Store(req.MediaID, requestMediaEntry{err: errAvatarMediaNotFound})
						}
						if seenNeg == nil {
							seenNeg = make(map[int64]struct{}, len(pgMediaIDs))
						}
						if _, dup := seenNeg[req.MediaID]; !dup {
							seenNeg[req.MediaID] = struct{}{}
							negCacheIDs = append(negCacheIDs, req.MediaID)
						}
						continue
					}
					if reqCache != nil {
						reqCache.Store(req.MediaID, requestMediaEntry{payload: mp})
					}
					if _, dup := seenHeal[mp.ID]; !dup {
						seenHeal[mp.ID] = struct{}{}
						healList = append(healList, mp)
					}
					if mp.Visibility == variables.MediaVisibilityQuarantine {
						errs[idx] = numan_error.NewForbidden(
							numan_error.CodeMediaUnderReview,
							"Ce média est en attente de validation par un modérateur et ne peut pas être chargé.",
							nil,
						)
						continue
					}
					if mp.Visibility == variables.MediaVisibilityRejected {
						errs[idx] = numan_error.NewForbidden(
							numan_error.CodeMediaRejected,
							"Ce média a été retiré par la modération.",
							nil,
						)
						continue
					}
					if mp.Visibility != variables.MediaVisibilityPublic {
						errs[idx] = numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou supprimé.", nil)
						continue
					}
					effectiveAuthorID := req.AuthorID
					if effectiveAuthorID <= 0 {
						effectiveAuthorID = mp.OwnerID
					}
					signedURL, errSign := generateWatermarkedURL(
						req.MediaID,
						mp.StoragePath,
						deriveMediaVersionOrETag(mp),
						effectiveAuthorID,
						watermark_models.ContextTypeAvatar,
						0,
						readerID,
					)
					if errSign != nil {
						errs[idx] = errSign
						continue
					}
					views[idx] = media_models.MediaView{
						MediaID: req.MediaID,
						URL:     signedURL,
					}
				}
				if len(healList) > 0 {
					if errHeal := setMediaManyRaw(ctx, healList); errHeal != nil {
						numan_log.Warn(ctx).Err(errHeal).Dep(numan_log.DepRedis).Msg("media_batch_l1_heal_from_postgres_failed")
					}
				}
				if len(negCacheIDs) > 0 {
					if errNeg := object_cache_service.SetMediaNegativeCacheBatch(ctx, negCacheIDs); errNeg != nil {
						numan_log.Warn(ctx).Err(errNeg).Dep(numan_log.DepRedis).Msg("media_batch_negative_cache_set_failed")
					}
				}
			}
		}
	}

	return views, errs
}

// PreloadMediaPayloadsL1 charge en 1 seul MGET Redis un lot de MediaPayload présents en cache L1,
// puis complète en 1 seule requête MongoDB batch (MongoLoadMedia) et 1 seule requête PostgreSQL batch
// (FuncLoadMediaBatch) pour les IDs absents en L1. Les IDs confirmés absents dans L1+L2+L3 sont
// marqués par un MediaPayload vide (ID == 0) et mis en cache négatif Redis (TTL 60s) afin d'éviter
// tout N+1 ou cascade L2/L3 redondante.
func PreloadMediaPayloadsL1(ctx context.Context, mediaIDs []int64) map[int64]media_models.MediaPayload {
	if len(mediaIDs) == 0 {
		return nil
	}
	batch := make(map[int64]media_models.MediaPayload, len(mediaIDs))
	var missing []int64

	if redis.IsReady() && redis.Media != nil {
		if raws, found, errMany := redis.Media.MGetInt64Strings(ctx, mediaIDs); errMany == nil {
			for i, id := range mediaIDs {
				if found[i] {
					if object_cache_service.IsMediaNegativeCacheRaw(raws[i]) {
						batch[id] = media_models.MediaPayload{}
						continue
					}
					var mp media_models.MediaPayload
					if errUn := redis.UnmarshalMsgPackString(raws[i], &mp); errUn == nil && mp.ID != 0 {
						batch[id] = mp
						continue
					}
				}
				missing = append(missing, id)
			}
		} else {
			missing = mediaIDs
		}
	} else {
		missing = mediaIDs
	}

	if len(missing) > 0 {
		var missingFromMongo []int64
		mongoBatchChecked := false
		if mongoMedia, errMongo := mongo.MongoLoadMedia(missing); errMongo == nil {
			mongoBatchChecked = true
			for _, mp := range mongoMedia {
				batch[mp.ID] = mp
			}
			if len(mongoMedia) > 0 {
				if errHeal := setMediaManyRaw(ctx, mongoMedia); errHeal != nil {
					numan_log.Warn(ctx).Err(errHeal).Dep(numan_log.DepRedis).Msg("media_batch_l1_heal_failed")
				}
			}
		}
		for _, id := range missing {
			if _, ok := batch[id]; !ok {
				missingFromMongo = append(missingFromMongo, id)
			}
		}
		if len(missingFromMongo) > 0 {
			if pgByID, errPg := postgres.FuncLoadMediaBatch(ctx, missingFromMongo); errPg == nil {
				healList := make([]media_models.MediaPayload, 0, len(pgByID))
				var negCacheIDs []int64
				for _, id := range missingFromMongo {
					if mp, ok := pgByID[id]; ok && mp.ID != 0 {
						batch[id] = mp
						healList = append(healList, mp)
					} else {
						// Confirmé absent en L1, L2 et L3 : marqueur zéro en mémoire pour éviter tout N+1 redondant
						// dans FormatMediaViewsFromPreloaded durant cette même requête HTTP.
						batch[id] = media_models.MediaPayload{}
						if mongoBatchChecked {
							negCacheIDs = append(negCacheIDs, id)
						}
					}
				}
				if len(healList) > 0 {
					if errHeal := setMediaManyRaw(ctx, healList); errHeal != nil {
						numan_log.Warn(ctx).Err(errHeal).Dep(numan_log.DepRedis).Msg("media_batch_l1_heal_from_postgres_failed")
					}
				}
				if len(negCacheIDs) > 0 {
					if errNeg := object_cache_service.SetMediaNegativeCacheBatch(ctx, negCacheIDs); errNeg != nil {
						numan_log.Warn(ctx).Err(errNeg).Dep(numan_log.DepRedis).Msg("media_batch_negative_cache_set_failed")
					}
				}
			}
		}
	}

	if len(batch) == 0 {
		return nil
	}
	return batch
}

// FormatMediaViewsCascade prend une liste d'IDs, résout la cascade d'auto-guérison en privilégiant
// un MGET groupé en mémoire L1 pour éviter le problème N+1, et retourne un tableau de MediaViews sécurisées.
func FormatMediaViewsCascade(ctx context.Context, mediaIDs []int64, authorID, contextID, readerID int64) []media_models.MediaView {
	if len(mediaIDs) == 0 {
		return make([]media_models.MediaView, 0)
	}
	var batchL1 map[int64]media_models.MediaPayload
	if len(mediaIDs) > 1 {
		batchL1 = PreloadMediaPayloadsL1(ctx, mediaIDs)
	}
	return FormatMediaViewsFromPreloaded(ctx, mediaIDs, authorID, contextID, readerID, batchL1)
}

// FormatMediaViewsFromPreloaded formate une liste de MediaViews en réutilisant une map L1 déjà préchargée
// (avec fallback cascade individuel L1 -> L2 -> L3 pour les entrées absentes).
func FormatMediaViewsFromPreloaded(ctx context.Context, mediaIDs []int64, authorID, contextID, readerID int64, batchL1 map[int64]media_models.MediaPayload) []media_models.MediaView {
	if len(mediaIDs) == 0 {
		return make([]media_models.MediaView, 0)
	}

	contextType := watermark_models.ContextTypeAvatar
	if contextID > 0 {
		contextType = watermark_models.ContextTypePost
	}

	hydratedViews := make([]media_models.MediaView, 0, len(mediaIDs))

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
					numan_log.Warn(ctx).Err(errSign).Dep(numan_log.DepWatermark).MediaID(id).Msg("watermark_capability_sign_failed")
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
	reqCache := getRequestMediaCache(ctx)
	if reqCache != nil {
		if v, ok := reqCache.Load(mediaID); ok {
			entry := v.(requestMediaEntry)
			return entry.payload, entry.err
		}
	}

	storeReqCache := func(mp media_models.MediaPayload, err error) (media_models.MediaPayload, error) {
		if reqCache != nil {
			reqCache.Store(mediaID, requestMediaEntry{payload: mp, err: err})
		}
		return mp, err
	}

	// ── TENTATIVE L1 (RAM OBJECT CACHE + CACHE NÉGATIF 60s) ──────────────────
	if mediaPayload, negHit, errCache := object_cache_service.GetMediaFromObjectCacheWithNeg(ctx, mediaID); errCache == nil {
		return storeReqCache(mediaPayload, nil)
	} else if negHit {
		return storeReqCache(media_models.MediaPayload{}, errCache)
	}

	// ── TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────────────────────
	mediaFromMongo, errMongo := mongo.MongoGetMediaByID(ctx, mediaID)
	if errMongo == nil && mediaFromMongo.ID != 0 {
		if errCache := object_cache_service.SetMediaInObjectCache(ctx, mediaFromMongo); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).MediaID(mediaID).Msg("media_cache_rehydrate_from_mongo_failed")
		}
		return storeReqCache(mediaFromMongo, nil)
	}
	mongoConfirmedAbsent := (errMongo == nil && mediaFromMongo.ID == 0)
	if !mongoConfirmedAbsent && errMongo != nil {
		if appErr, ok := numan_error.AsAppError(errMongo); ok && appErr.Code == numan_error.CodeNotFound {
			mongoConfirmedAbsent = true
		}
	}

	// ── TENTATIVE L3 (POSTGRESQL COLD STORAGE) ────────────────────────────────
	mediaFromPostgres, errPg := postgres.FuncGetMedia(ctx, mediaID)
	if errPg != nil {
		if mongoConfirmedAbsent && mediaFromPostgres.ID == 0 {
			if appErr, ok := numan_error.AsAppError(errPg); ok && appErr.Code == numan_error.CodeNotFound {
				if errNeg := object_cache_service.SetMediaNegativeCache(ctx, mediaID); errNeg != nil {
					numan_log.Warn(ctx).Err(errNeg).Dep(numan_log.DepRedis).MediaID(mediaID).Msg("media_negative_cache_set_failed")
				}
				return storeReqCache(media_models.MediaPayload{}, errPg)
			}
		}
		// Error already wrapped by postgres.FuncGetMedia; propagate it without wrapping again.
		return media_models.MediaPayload{}, errPg
	}

	if mediaFromPostgres.ID != 0 {
		// AUTO-GUÉRISON L1 (Synchrone en RAM)
		if errCache := object_cache_service.SetMediaInObjectCache(ctx, mediaFromPostgres); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).MediaID(mediaFromPostgres.ID).Msg("media_cache_rehydrate_from_postgres_failed")
		}

		// AUTO-GUÉRISON L2 (Asynchrone vers Mongo via Worker)
		go func(m media_models.MediaPayload) {
			bgCtx := numan_log.DetachContext(ctx)
			// La clé de partition est OwnerID pour grouper les médias d'un même utilisateur
			if errQ := redis.EnqueueDB(bgCtx, m.ID, m.OwnerID, redis.EntityMedia, redis.ActionUpdate, m, redis.TargetMongo); errQ != nil {
				numan_log.Warn(bgCtx).Err(errQ).Dep(numan_log.DepRedis).MediaID(m.ID).Msg("media_mongo_rehydrate_enqueue_failed")
			}
		}(mediaFromPostgres)

		return storeReqCache(mediaFromPostgres, nil)
	}

	if mongoConfirmedAbsent {
		if errNeg := object_cache_service.SetMediaNegativeCache(ctx, mediaID); errNeg != nil {
			numan_log.Warn(ctx).Err(errNeg).Dep(numan_log.DepRedis).MediaID(mediaID).Msg("media_negative_cache_set_failed")
		}
	}

	return storeReqCache(media_models.MediaPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou expiré.", nil))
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
