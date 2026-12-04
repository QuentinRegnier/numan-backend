package media_service

import (
	"context"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
)

// CleanupAbortedMultipartUploads purge les uploads multipart S3/MinIO abandonnés depuis plus de maxAge.
func CleanupAbortedMultipartUploads(ctx context.Context, maxAge time.Duration, maxItems int) (aborted int64, err error) {
	if infraMinio.MinioClient == nil {
		return 0, nil
	}
	cfg := infraMinio.ResolveMinioConfig()
	bucket := strings.TrimSpace(cfg.BucketName)
	if bucket == "" {
		return 0, nil
	}
	if maxAge < 0 {
		maxAge = 0
	}
	if maxItems <= 0 {
		maxItems = 200
	}

	cutoff := time.Now().Add(-maxAge)
	for upload := range infraMinio.MinioClient.ListIncompleteUploads(ctx, bucket, "", true) {
		if ctx.Err() != nil {
			return aborted, numan_error.NewInternal(ctx.Err())
		}
		if upload.Err != nil {
			numan_log.Warn(ctx).Err(upload.Err).Str("bucket", bucket).Msg("Erreur lors du listage des uploads multipart incomplets sur MinIO")
			break
		}
		if !upload.Initiated.After(cutoff) {
			if errRm := infraMinio.MinioClient.RemoveIncompleteUpload(ctx, bucket, upload.Key); errRm != nil {
				numan_log.Warn(ctx).Err(errRm).Str("bucket", bucket).Str("key", upload.Key).Msg("Échec de la suppression d'un upload multipart abandonné sur MinIO")
			} else {
				aborted++
			}
			if int(aborted) >= maxItems {
				break
			}
		}
	}
	return aborted, nil
}
