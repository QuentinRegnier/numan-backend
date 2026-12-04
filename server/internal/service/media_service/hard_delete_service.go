package media_service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	miniogo "github.com/minio/minio-go/v7"
)

const (
	s3BatchDeleteMaxKeys   = 1000
	legalVaultMaxMediaSize = 256 * 1024 * 1024 // 256 MiB safety cap for single-PUT media vaulting
)

// IsProtectedStoragePath retourne vrai si le chemin cible un asset statique opérateur
// qui ne doit JAMAIS être supprimé par les purges utilisateurs ou médias (`maps/`, `static/`).
func IsProtectedStoragePath(storagePath string) bool {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(storagePath), "/")
	if cleanPath == "" {
		return false
	}
	return strings.HasPrefix(cleanPath, variables.MapsStoragePrefix) ||
		strings.HasPrefix(cleanPath, variables.StaticStoragePrefix)
}

func isS3NoSuchKeyError(err error) bool {
	if err == nil {
		return false
	}
	resp := miniogo.ToErrorResponse(err)
	if resp.Code == "NoSuchKey" || resp.Code == "NoSuchObject" || resp.StatusCode == http.StatusNotFound {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "NoSuchKey") || strings.Contains(msg, "The specified key does not exist")
}

// RemovePhysicalMediaBatch supprime physiquement un lot de fichiers sur MinIO Hot via l'API S3
// multi-objets `RemoveObjects` (jusqu'à 1 000 clés par requête API pour minimiser les coûts Scaleway S3).
// - Protège strictement les préfixes `maps/` et `static/` (ignorés sans erreur ni appel S3).
// - N'exécute JAMAIS de `StatObject`/`HeadObject` préalable.
// - Traite `NoSuchKey` comme un succès idempotent.
// Retourne la liste des chemins confirmés supprimés (ou protégés/vides) et la map des chemins en échec.
func RemovePhysicalMediaBatch(ctx context.Context, storagePaths []string) ([]string, map[string]error) {
	if len(storagePaths) == 0 {
		return nil, nil
	}

	succeeded := make([]string, 0, len(storagePaths))
	failed := make(map[string]error)

	if minio.MinioClient == nil {
		initErr := numan_error.NewInternal(numan_error.New("minio hot client is not initialized"))
		for _, p := range storagePaths {
			clean := strings.TrimPrefix(strings.TrimSpace(p), "/")
			if clean == "" || IsProtectedStoragePath(clean) {
				continue
			}
			failed[p] = initErr
		}
		if len(failed) > 0 {
			metrics.Default().RecordS3PurgeFailure("hot", uint64(len(failed)))
			metrics.Default().RecordHardDelete("media", "s3_hot", "error", uint64(len(failed)))
		}
		return succeeded, failed
	}

	// Regroupement par bucket cible en conservant la correspondance cleanPath -> originalPaths
	bucketKeys := make(map[string][]string)
	originalsByClean := make(map[string][]string, len(storagePaths))
	seenClean := make(map[string]struct{}, len(storagePaths))

	for _, orig := range storagePaths {
		clean := strings.TrimPrefix(strings.TrimSpace(orig), "/")
		if clean == "" {
			succeeded = append(succeeded, orig)
			continue
		}
		if IsProtectedStoragePath(clean) {
			numan_log.Warn(ctx).Str("path", clean).Msg("Protection statique active : suppression physique bloquée sur préfixe protégé")
			continue
		}
		originalsByClean[clean] = append(originalsByClean[clean], orig)
		if _, exists := seenClean[clean]; !exists {
			seenClean[clean] = struct{}{}
			bucket := resolveBucketForStoragePath(clean)
			bucketKeys[bucket] = append(bucketKeys[bucket], clean)
		}
	}

	for bucket, keys := range bucketKeys {
		batchDeleteFromClient(ctx, minio.MinioClient, "hot", bucket, keys, originalsByClean, &succeeded, failed)
	}

	return succeeded, failed
}

func batchDeleteFromClient(
	ctx context.Context,
	client *miniogo.Client,
	pool string,
	bucket string,
	keys []string,
	originalsByClean map[string][]string,
	succeeded *[]string,
	failed map[string]error,
) {
	for start := 0; start < len(keys); start += s3BatchDeleteMaxKeys {
		end := start + s3BatchDeleteMaxKeys
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[start:end]

		objectsCh := make(chan miniogo.ObjectInfo, len(chunk))
		for _, k := range chunk {
			objectsCh <- miniogo.ObjectInfo{Key: k}
		}
		close(objectsCh)

		chunkErrors := make(map[string]error)
		for rmErr := range client.RemoveObjects(ctx, bucket, objectsCh, miniogo.RemoveObjectsOptions{}) {
			if rmErr.Err == nil || isS3NoSuchKeyError(rmErr.Err) {
				continue
			}
			if rmErr.ObjectName != "" {
				chunkErrors[rmErr.ObjectName] = rmErr.Err
			} else {
				// Erreur globale de transport/requête : marquer tout le chunk en échec
				for _, k := range chunk {
					if _, already := chunkErrors[k]; !already {
						chunkErrors[k] = rmErr.Err
					}
				}
			}
		}

		for _, k := range chunk {
			origs := originalsByClean[k]
			if len(origs) == 0 {
				origs = []string{k}
			}
			if errObj, hasErr := chunkErrors[k]; hasErr {
				numan_log.Error(ctx).Err(errObj).Str("bucket", bucket).Str("path", k).Msg("Échec de la suppression physique S3 en lot (RemoveObjects)")
				wrapped := numan_error.NewInternal(errObj)
				for _, orig := range origs {
					failed[orig] = wrapped
				}
				metrics.Default().RecordS3PurgeFailure(pool, uint64(len(origs)))
				metrics.Default().RecordHardDelete("media", "s3_"+pool, "error", uint64(len(origs)))
			} else {
				*succeeded = append(*succeeded, origs...)
				metrics.Default().RecordHardDelete("media", "s3_"+pool, "ok", uint64(len(origs)))
			}
		}
	}
}

// CopyToLegalVault copie EXCLUSIVEMENT un fichier binaire média depuis MinIO Hot (`MinioClient`)
// vers le pool isolé `minio-legal-vault` (`MinioLegalVaultClient`) avec calcul et scellement SHA-256.
// - Ne jamais utiliser pour des logs techniques ou snapshots JSON (exclusivement PostgreSQL).
// - Cross-endpoint safe (GET stream Hot -> calcul SHA-256 -> PUT unique sur Legal Vault, zéro StatObject).
// - prefix doit être "holds" ou "illicit" (défaut "holds").
func CopyToLegalVault(ctx context.Context, srcPath string, prefix string, refID int64, mediaID int64) (string, string, error) {
	cleanSrc := strings.TrimPrefix(strings.TrimSpace(srcPath), "/")
	if cleanSrc == "" {
		return "", "", numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Chemin source média manquant pour archivage Legal Vault.", nil)
	}
	if refID <= 0 || mediaID <= 0 {
		return "", "", numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiants de référence ou média invalides pour archivage Legal Vault.", nil)
	}
	if minio.MinioClient == nil {
		return "", "", numan_error.NewInternal(numan_error.New("minio hot client is not initialized"))
	}
	if minio.MinioLegalVaultClient == nil {
		return "", "", numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Le coffre-fort médias Legal Vault n'est pas configuré.",
			nil,
		)
	}

	safePrefix := strings.Trim(strings.TrimSpace(prefix), "/")
	if safePrefix != "holds" && safePrefix != "illicit" {
		safePrefix = "holds"
	}

	ext := strings.ToLower(path.Ext(cleanSrc))
	if ext == "" || len(ext) > 10 {
		ext = ".avif"
	}
	vaultPath := fmt.Sprintf("%s/%d/%d%s", safePrefix, refID, mediaID, ext)

	srcBucket := resolveBucketForStoragePath(cleanSrc)
	obj, err := minio.MinioClient.GetObject(ctx, srcBucket, cleanSrc, miniogo.GetObjectOptions{})
	if err != nil {
		numan_log.Error(ctx).Err(err).Str("src_bucket", srcBucket).Str("src_path", cleanSrc).Int64("media_id", mediaID).Msg("Legal Vault : échec ouverture flux source sur MinIO Hot")
		return "", "", numan_error.NewInternal(err)
	}
	defer func() {
		_ = obj.Close()
	}()

	var buf bytes.Buffer
	hasher := sha256.New()
	limited := io.LimitReader(obj, legalVaultMaxMediaSize+1)
	written, errCopy := io.Copy(&buf, io.TeeReader(limited, hasher))
	if errCopy != nil {
		if isS3NoSuchKeyError(errCopy) {
			return "", "", numan_error.NewNotFound(numan_error.CodeNotFound, "Média source introuvable sur le stockage actif.", errCopy)
		}
		numan_log.Error(ctx).Err(errCopy).Str("src_bucket", srcBucket).Str("src_path", cleanSrc).Int64("media_id", mediaID).Msg("Legal Vault : échec lecture flux binaire depuis MinIO Hot")
		return "", "", numan_error.NewInternal(errCopy)
	}
	if written > legalVaultMaxMediaSize {
		return "", "", numan_error.NewAppError(http.StatusRequestEntityTooLarge, numan_error.CodeInvalidPayload, "Média trop volumineux pour copie Legal Vault.", nil)
	}

	sha256Hex := hex.EncodeToString(hasher.Sum(nil))
	vaultBucket := minio.LegalVaultBucketName()

	_, errPut := minio.MinioLegalVaultClient.PutObject(
		ctx,
		vaultBucket,
		vaultPath,
		bytes.NewReader(buf.Bytes()),
		int64(buf.Len()),
		miniogo.PutObjectOptions{
			ContentType: "application/octet-stream",
			UserMetadata: map[string]string{
				"x-numan-sha256":      sha256Hex,
				"x-numan-source-path": cleanSrc,
				"x-numan-media-id":    fmt.Sprintf("%d", mediaID),
			},
		},
	)
	if errPut != nil {
		numan_log.Error(ctx).Err(errPut).Str("vault_bucket", vaultBucket).Str("vault_path", vaultPath).Int64("media_id", mediaID).Msg("Legal Vault : échec écriture binaire sur minio-legal-vault")
		return "", "", numan_error.NewInternal(errPut)
	}

	numan_log.Info(ctx).
		Str("vault_bucket", vaultBucket).
		Str("vault_path", vaultPath).
		Int64("ref_id", refID).
		Int64("media_id", mediaID).
		Int64("bytes", written).
		Msg("Legal Vault : média binaire scellé avec intégrité SHA-256")

	return vaultPath, sha256Hex, nil
}

// RemoveFromLegalVaultBatch détruit en lot (`RemoveObjects`) les médias binaires expirés
// du coffre-fort `minio-legal-vault`, piloté EXCLUSIVEMENT par les chemins retournés par PostgreSQL
// (`moderation.legal_holds.vault_media_paths`). ZÉRO requête `ListObjects` sur `minio-legal-vault`.
func RemoveFromLegalVaultBatch(ctx context.Context, vaultPaths []string) ([]string, map[string]error) {
	if len(vaultPaths) == 0 {
		return nil, nil
	}

	succeeded := make([]string, 0, len(vaultPaths))
	failed := make(map[string]error)

	if minio.MinioLegalVaultClient == nil {
		initErr := numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Client MinIO Legal Vault non initialisé.", nil)
		for _, p := range vaultPaths {
			if strings.TrimSpace(p) != "" {
				failed[p] = initErr
			}
		}
		if len(failed) > 0 {
			metrics.Default().RecordS3PurgeFailure("legal_vault", uint64(len(failed)))
			metrics.Default().RecordHardDelete("media", "s3_legal_vault", "error", uint64(len(failed)))
		}
		return succeeded, failed
	}

	keys := make([]string, 0, len(vaultPaths))
	originalsByClean := make(map[string][]string, len(vaultPaths))
	seen := make(map[string]struct{}, len(vaultPaths))

	for _, orig := range vaultPaths {
		clean := strings.TrimPrefix(strings.TrimSpace(orig), "/")
		if clean == "" {
			succeeded = append(succeeded, orig)
			continue
		}
		originalsByClean[clean] = append(originalsByClean[clean], orig)
		if _, ok := seen[clean]; !ok {
			seen[clean] = struct{}{}
			keys = append(keys, clean)
		}
	}

	if len(keys) == 0 {
		return succeeded, failed
	}

	vaultBucket := minio.LegalVaultBucketName()
	batchDeleteFromClient(ctx, minio.MinioLegalVaultClient, "legal_vault", vaultBucket, keys, originalsByClean, &succeeded, failed)
	return succeeded, failed
}

// PurgeUserMediaPrefix est un filet de sécurité optionnel qui balaie `users/<userID>/` sur MinIO Hot.
// IMPORTANT (Coûts Scaleway S3) : STRICTEMENT désactivé par défaut (`S3EnablePrefixSweepOnAccountDelete = false`)
// pour éviter toute requête `ListObjects` facturée. La suppression standard s'appuie sur `content.media` en PostgreSQL.
func PurgeUserMediaPrefix(ctx context.Context, userID int64) (int, error) {
	if !variables.S3EnablePrefixSweepOnAccountDelete {
		return 0, nil
	}
	if userID <= 0 {
		return 0, nil
	}
	if minio.MinioClient == nil {
		return 0, numan_error.NewInternal(numan_error.New("minio hot client is not initialized"))
	}

	bucket := resolveBucketForStoragePath(fmt.Sprintf("users/%d/", userID))
	prefix := fmt.Sprintf("users/%d/", userID)

	var keys []string
	for obj := range minio.MinioClient.ListObjects(ctx, bucket, miniogo.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	}) {
		if obj.Err != nil {
			numan_log.Error(ctx).Err(obj.Err).Int64("user_id", userID).Str("prefix", prefix).Msg("PurgeUserMediaPrefix : échec ListObjects")
			return 0, numan_error.NewInternal(obj.Err)
		}
		if obj.Key != "" && !IsProtectedStoragePath(obj.Key) {
			keys = append(keys, obj.Key)
		}
	}

	if len(keys) == 0 {
		return 0, nil
	}

	succeeded, failed := RemovePhysicalMediaBatch(ctx, keys)
	if len(failed) > 0 {
		return len(succeeded), numan_error.NewInternal(numan_error.Errorf("échec suppression de %d objet(s) sous %s", len(failed), prefix))
	}
	return len(succeeded), nil
}
