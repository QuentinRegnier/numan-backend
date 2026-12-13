package vision_service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	infraPostgres "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gen2brain/avif"
	miniogo "github.com/minio/minio-go/v7"
	_ "golang.org/x/image/webp"
)

const maxBackfillBlobBytes = 64 * 1024 * 1024 // 64 MiB safety cap

// BackfillBatchStats résume un lot exécuté par media.compute_sha256.
type BackfillBatchStats struct {
	LastID    int64
	Scanned   int
	Linked    int
	Failed    int
	Exhausted bool
}

// PDQBatchStats résume un lot exécuté par media.compute_pdq.
type PDQBatchStats struct {
	LastBlobID  int64
	Scanned     int
	Indexed     int
	Failed      int
	Quarantined int
	Exhausted   bool
	Skipped     bool
}

// IntegrityBatchStats résume un lot exécuté par media.verify_blob_integrity.
type IntegrityBatchStats struct {
	LastBlobID int64
	Verified   int
	Mismatches int
	Errors     int
	Exhausted  bool
}

// ORBBatchStats résume un lot exécuté par media.extract_orb.
type ORBBatchStats struct {
	LastBlobID  int64
	Scanned     int
	Indexed     int
	Failed      int
	Quarantined int
	Exhausted   bool
	Skipped     bool
}

// RebuildIndexStats résume un lot exécuté par media.rebuild_visual_index.
type RebuildIndexStats struct {
	LastBlobID   int64
	Scanned      int
	IndexedBlobs int
	SkippedBlobs int
	Exhausted    bool
	Skipped      bool
}

func resolvePrivateBucket() string {
	bucket := strings.TrimSpace(os.Getenv("MINIO_BUCKET_NAME"))
	if bucket == "" {
		return variables.DefaultPrivateBucketName
	}
	return bucket
}

// BackfillLegacyMediaSHA256Batch migre un lot borné de médias historiques sans blob_id vers content.media_blobs.
func BackfillLegacyMediaSHA256Batch(ctx context.Context, afterID int64, limit int) (BackfillBatchStats, error) {
	if limit <= 0 {
		limit = variables.VisionBackfillBatchSize
	}
	if minio.MinioClient == nil {
		return BackfillBatchStats{LastID: afterID}, numan_error.NewInternal(numan_error.New("minio client is not initialized"))
	}

	items, err := postgres.FuncListLegacyMediaWithoutBlob(ctx, afterID, limit)
	if err != nil {
		return BackfillBatchStats{LastID: afterID}, err
	}
	stats := BackfillBatchStats{
		LastID:    afterID,
		Scanned:   len(items),
		Exhausted: len(items) < limit,
	}
	if len(items) == 0 {
		return stats, nil
	}

	bucket := resolvePrivateBucket()
	nowMs := domain.NowMillis()

	for _, item := range items {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		stats.LastID = item.ID

		cleanPath := strings.TrimPrefix(strings.TrimSpace(item.StoragePath), "/")
		if cleanPath == "" {
			stats.Failed++
			continue
		}

		obj, errGet := minio.MinioClient.GetObject(ctx, bucket, cleanPath, miniogo.GetObjectOptions{})
		if errGet != nil {
			stats.Failed++
			metrics.Default().RecordVisionJobItems("compute_sha256", "error", 1)
			numan_log.Warn(ctx).Err(errGet).Dep(numan_log.DepMinIO).MediaID(item.ID).Str("path", cleanPath).Msg("vision_backfill_s3_get_failed")
			continue
		}

		var buf bytes.Buffer
		hasher := sha256.New()
		written, errCopy := io.Copy(&buf, io.TeeReader(io.LimitReader(obj, maxBackfillBlobBytes+1), hasher))
		_ = obj.Close()
		if errCopy != nil || written <= 0 || written > maxBackfillBlobBytes {
			stats.Failed++
			metrics.Default().RecordVisionJobItems("compute_sha256", "error", 1)
			numan_log.Warn(ctx).Err(errCopy).Dep(numan_log.DepMinIO).MediaID(item.ID).Str("path", cleanPath).Msg("vision_backfill_s3_read_failed")
			continue
		}

		sha256Hex := hex.EncodeToString(hasher.Sum(nil))
		ext := strings.ToLower(strings.TrimPrefix(path.Ext(cleanPath), "."))
		if ext == "" {
			ext = "avif"
		}
		blobPath, errPath := media_models.BuildBlobStoragePath(sha256Hex, ext)
		if errPath != nil {
			stats.Failed++
			metrics.Default().RecordVisionJobItems("compute_sha256", "error", 1)
			continue
		}

		w, h := probeImageDimensionsBestEffort(buf.Bytes(), ext)
		if cleanPath != blobPath {
			if _, errPut := minio.MinioClient.PutObject(ctx, bucket, blobPath, bytes.NewReader(buf.Bytes()), written, miniogo.PutObjectOptions{
				ContentType: "image/" + ext,
			}); errPut != nil {
				stats.Failed++
				metrics.Default().RecordVisionJobItems("compute_sha256", "error", 1)
				numan_log.Warn(ctx).Err(errPut).Dep(numan_log.DepMinIO).MediaID(item.ID).Str("blob_path", blobPath).Msg("vision_backfill_blob_put_failed")
				continue
			}
		}

		res, errRes := postgres.FuncResolveOrCreateMediaBlob(ctx, media_models.MediaBlobPayload{
			ID:            pkg.SafeGenerateID(),
			SHA256:        sha256Hex,
			StoragePath:   blobPath,
			SizeBytes:     written,
			Format:        ext,
			Width:         w,
			Height:        h,
			StorageStatus: variables.MediaBlobStatusActive,
			RefCount:      1,
			CreatedAt:     nowMs,
			UpdatedAt:     nowMs,
		})
		if errRes != nil {
			stats.Failed++
			metrics.Default().RecordVisionJobItems("compute_sha256", "error", 1)
			numan_log.Warn(ctx).Err(errRes).Dep(numan_log.DepPostgres).MediaID(item.ID).Msg("vision_backfill_blob_resolve_failed")
			continue
		}

		linked, errLink := postgres.FuncLinkMediaToBlob(ctx, item.ID, res.Blob.ID, res.Blob.StoragePath, nowMs)
		if errLink != nil {
			stats.Failed++
			metrics.Default().RecordVisionJobItems("compute_sha256", "error", 1)
			numan_log.Warn(ctx).Err(errLink).Dep(numan_log.DepPostgres).MediaID(item.ID).Int64("blob_id", res.Blob.ID).Msg("vision_backfill_link_failed")
			continue
		}
		if linked {
			stats.Linked++
			metrics.Default().RecordVisionJobItems("compute_sha256", "ok", 1)
			_ = object_cache_service.SetMediaBlobInObjectCache(ctx, res.Blob)
			_ = object_cache_service.DeleteMediaFromObjectCache(ctx, item.ID)
		}
	}

	return stats, nil
}

// ComputePDQBatch extrait les empreintes PDQ 256 bits pour un lot borné de blobs actifs via le worker C++ isolé.
// En cas d'échecs répétés (>= VisionIndexMaxRetries), le blob passe automatiquement en index_status = quarantined (3).
func ComputePDQBatch(ctx context.Context, afterBlobID int64, limit int) (PDQBatchStats, error) {
	if limit <= 0 {
		limit = variables.VisionPDQBatchSize
	}
	extractor := ResolvePDQExtractor()
	if extractor == nil {
		numan_log.Debug(ctx).Job("media.compute_pdq").Msg("vision_worker_unconfigured_pdq_skipped")
		return PDQBatchStats{LastBlobID: afterBlobID, Exhausted: true, Skipped: true}, nil
	}

	maxRetries := int16(variables.VisionIndexMaxRetries)
	if maxRetries <= 0 {
		maxRetries = 5
	}

	items, err := postgres.FuncListBlobsPendingPDQ(ctx, afterBlobID, maxRetries, limit)
	if err != nil {
		return PDQBatchStats{LastBlobID: afterBlobID}, err
	}
	stats := PDQBatchStats{
		LastBlobID: afterBlobID,
		Scanned:    len(items),
		Exhausted:  len(items) < limit,
	}
	if len(items) == 0 {
		return stats, nil
	}

	algoVer := strings.TrimSpace(variables.VisionAlgoVersion)
	if algoVer == "" {
		algoVer = "pdq-v1"
	}

	for _, item := range items {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		stats.LastBlobID = item.BlobID
		nowMs := domain.NowMillis()

		res, errExt := extractor.ExtractPDQ(ctx, item)
		if errExt != nil {
			newStatus, errRec := postgres.FuncRecordMediaVisualIndexFailure(ctx, item.BlobID, item.SHA256, algoVer, errExt.Error(), maxRetries, nowMs)
			if errRec != nil {
				numan_log.Warn(ctx).Err(errRec).Dep(numan_log.DepPostgres).Int64("blob_id", item.BlobID).Msg("vision_pdq_failure_record_failed")
			}
			if newStatus == variables.VisualIndexStatusQuarantined {
				stats.Quarantined++
				metrics.Default().RecordVisionJobItems("compute_pdq", "quarantined", 1)
				numan_log.Warn(ctx).Err(errExt).Int64("blob_id", item.BlobID).Msg("vision_pdq_blob_quarantined")
			} else {
				stats.Failed++
				metrics.Default().RecordVisionJobItems("compute_pdq", "error", 1)
			}
			continue
		}

		ver := res.AlgoVersion
		if ver == "" {
			ver = algoVer
		}
		if errUp := postgres.FuncUpsertMediaVisualIndexPDQ(ctx, item.BlobID, item.SHA256, res.PDQHash, res.PDQQuality, ver, nowMs); errUp != nil {
			stats.Failed++
			metrics.Default().RecordVisionJobItems("compute_pdq", "error", 1)
			numan_log.Warn(ctx).Err(errUp).Dep(numan_log.DepPostgres).Int64("blob_id", item.BlobID).Msg("vision_pdq_upsert_failed")
			continue
		}
		stats.Indexed++
		metrics.Default().RecordVisionJobItems("compute_pdq", "ok", 1)
	}

	return stats, nil
}

// ExtractORBBatch extrait les descripteurs locaux ORB (OpenCV) pour un lot borné de blobs actifs via le worker C++ isolé.
// En cas d'échecs répétés (>= VisionIndexMaxRetries), le blob passe automatiquement en index_status = quarantined (3).
func ExtractORBBatch(ctx context.Context, afterBlobID int64, limit int) (ORBBatchStats, error) {
	if limit <= 0 {
		limit = variables.VisionORBBatchSize
	}
	extractor := ResolveORBExtractor()
	if extractor == nil {
		numan_log.Debug(ctx).Job("media.extract_orb").Msg("vision_worker_unconfigured_orb_skipped")
		return ORBBatchStats{LastBlobID: afterBlobID, Exhausted: true, Skipped: true}, nil
	}

	maxRetries := int16(variables.VisionIndexMaxRetries)
	if maxRetries <= 0 {
		maxRetries = 5
	}

	items, err := postgres.FuncListBlobsPendingORB(ctx, afterBlobID, maxRetries, limit)
	if err != nil {
		return ORBBatchStats{LastBlobID: afterBlobID}, err
	}
	stats := ORBBatchStats{
		LastBlobID: afterBlobID,
		Scanned:    len(items),
		Exhausted:  len(items) < limit,
	}
	if len(items) == 0 {
		return stats, nil
	}

	algoVer := strings.TrimSpace(variables.VisionAlgoVersion)
	if algoVer == "" {
		algoVer = "orb-v1"
	}

	for _, item := range items {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		stats.LastBlobID = item.BlobID
		nowMs := domain.NowMillis()

		res, errExt := extractor.ExtractORB(ctx, item)
		if errExt != nil {
			newStatus, errRec := postgres.FuncRecordMediaVisualIndexFailure(ctx, item.BlobID, item.SHA256, algoVer, errExt.Error(), maxRetries, nowMs)
			if errRec != nil {
				numan_log.Warn(ctx).Err(errRec).Dep(numan_log.DepPostgres).Int64("blob_id", item.BlobID).Msg("vision_orb_failure_record_failed")
			}
			if newStatus == variables.VisualIndexStatusQuarantined {
				stats.Quarantined++
				metrics.Default().RecordVisionJobItems("extract_orb", "quarantined", 1)
				numan_log.Warn(ctx).Err(errExt).Int64("blob_id", item.BlobID).Msg("vision_orb_blob_quarantined")
			} else {
				stats.Failed++
				metrics.Default().RecordVisionJobItems("extract_orb", "error", 1)
			}
			continue
		}

		ver := res.AlgoVersion
		if ver == "" {
			ver = algoVer
		}
		if errUp := postgres.FuncUpsertMediaVisualIndexORB(ctx, item.BlobID, item.SHA256, res.KeypointsCount, res.FeaturePath, ver, nowMs); errUp != nil {
			stats.Failed++
			metrics.Default().RecordVisionJobItems("extract_orb", "error", 1)
			numan_log.Warn(ctx).Err(errUp).Dep(numan_log.DepPostgres).Int64("blob_id", item.BlobID).Msg("vision_orb_upsert_failed")
			continue
		}
		stats.Indexed++
		metrics.Default().RecordVisionJobItems("extract_orb", "ok", 1)
	}

	return stats, nil
}

// RebuildVisualIndexBatch envoie un lot borné de blobs actifs au worker C++ pour reconstruire/compacter l'index NVMe
// (depuis l'archive S3 des descripteurs ORB ou par ré-extraction depuis les originaux S3).
func RebuildVisualIndexBatch(ctx context.Context, afterBlobID int64, limit int) (RebuildIndexStats, error) {
	if limit <= 0 {
		limit = variables.VisionRebuildBatchSize
	}
	rebuilder := ResolveVisualIndexRebuilder()
	if rebuilder == nil {
		numan_log.Debug(ctx).Job("media.rebuild_visual_index").Msg("vision_worker_unconfigured_rebuild_skipped")
		return RebuildIndexStats{LastBlobID: afterBlobID, Exhausted: true, Skipped: true}, nil
	}

	items, err := postgres.FuncListBlobsForVisualIndexRebuild(ctx, afterBlobID, limit)
	if err != nil {
		return RebuildIndexStats{LastBlobID: afterBlobID}, err
	}
	exhausted := len(items) < limit
	stats := RebuildIndexStats{
		LastBlobID: afterBlobID,
		Scanned:    len(items),
		Exhausted:  exhausted,
	}
	if len(items) == 0 {
		return stats, nil
	}
	stats.LastBlobID = items[len(items)-1].BlobID

	res, errReb := rebuilder.RebuildIndexChunk(ctx, items, exhausted)
	if errReb != nil {
		metrics.Default().RecordVisionJobItems("rebuild_visual_index", "error", uint64(len(items)))
		return stats, errReb
	}
	stats.IndexedBlobs = res.IndexedBlobs
	stats.SkippedBlobs = res.SkippedBlobs
	if res.IndexedBlobs > 0 {
		metrics.Default().RecordVisionJobItems("rebuild_visual_index", "ok", uint64(res.IndexedBlobs))
	}
	return stats, nil
}

// IngestProcessor traite les callbacks asynchrones envoyés par serverless/vision/ sur :8081.
type IngestProcessor struct{}

// NewIngestProcessor construit le processeur d'ingestion des empreintes du worker C++.
func NewIngestProcessor() *IngestProcessor {
	return &IngestProcessor{}
}

// ProcessVisionIngestResult persiste les empreintes PDQ/ORB ou enregistre l'échec/quarantaine en L3 PostgreSQL.
func (p *IngestProcessor) ProcessVisionIngestResult(ctx context.Context, in vision_models.VisionIngestResultInput) (vision_models.VisionIngestResultAck, error) {
	if err := in.Validate(); err != nil {
		return vision_models.VisionIngestResultAck{}, err
	}
	nowMs := domain.NowMillis()
	maxRetries := int16(variables.VisionIndexMaxRetries)
	if maxRetries <= 0 {
		maxRetries = 5
	}

	if in.Status == "error" {
		newStatus, errRec := postgres.FuncRecordMediaVisualIndexFailure(ctx, in.BlobID, in.SHA256, in.AlgoVersion, in.Error, maxRetries, nowMs)
		if errRec != nil {
			return vision_models.VisionIngestResultAck{}, errRec
		}
		if newStatus == variables.VisualIndexStatusQuarantined {
			metrics.Default().RecordVisionJobItems("vision_ingest", "quarantined", 1)
		} else {
			metrics.Default().RecordVisionJobItems("vision_ingest", "error", 1)
		}
		return vision_models.VisionIngestResultAck{
			BlobID:      in.BlobID,
			Status:      "recorded_error",
			IndexStatus: newStatus,
		}, nil
	}

	if in.PDQHashHex != "" {
		rawHash, errHex := hex.DecodeString(in.PDQHashHex)
		if errHex != nil || len(rawHash) != 32 {
			return vision_models.VisionIngestResultAck{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Empreinte PDQ hexadécimale invalide.", errHex)
		}
		if errUp := postgres.FuncUpsertMediaVisualIndexPDQ(ctx, in.BlobID, in.SHA256, rawHash, in.PDQQuality, in.AlgoVersion, nowMs); errUp != nil {
			return vision_models.VisionIngestResultAck{}, errUp
		}
	}
	if in.ORBFeaturePath != "" {
		if errUp := postgres.FuncUpsertMediaVisualIndexORB(ctx, in.BlobID, in.SHA256, in.ORBKeypointsCount, in.ORBFeaturePath, in.AlgoVersion, nowMs); errUp != nil {
			return vision_models.VisionIngestResultAck{}, errUp
		}
	}

	metrics.Default().RecordVisionJobItems("vision_ingest", "ok", 1)
	return vision_models.VisionIngestResultAck{
		BlobID:      in.BlobID,
		Status:      "ok",
		IndexStatus: variables.VisualIndexStatusIndexed,
	}, nil
}

// VerifyBlobIntegrityBatch contrôle périodiquement la cohérence S3 <-> sha256 / size_bytes de content.media_blobs.
func VerifyBlobIntegrityBatch(ctx context.Context, afterBlobID int64, limit int) (IntegrityBatchStats, error) {
	if limit <= 0 {
		limit = variables.VisionIntegrityBatchSize
	}
	if minio.MinioClient == nil {
		return IntegrityBatchStats{LastBlobID: afterBlobID}, numan_error.NewInternal(numan_error.New("minio client is not initialized"))
	}

	items, err := postgres.FuncListActiveBlobsForIntegrity(ctx, afterBlobID, limit)
	if err != nil {
		return IntegrityBatchStats{LastBlobID: afterBlobID}, err
	}
	stats := IntegrityBatchStats{
		LastBlobID: afterBlobID,
		Exhausted:  len(items) < limit,
	}
	if len(items) == 0 {
		return stats, nil
	}

	bucket := resolvePrivateBucket()
	for _, item := range items {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		stats.LastBlobID = item.ID

		obj, errGet := minio.MinioClient.GetObject(ctx, bucket, strings.TrimPrefix(item.StoragePath, "/"), miniogo.GetObjectOptions{})
		if errGet != nil {
			stats.Errors++
			metrics.Default().RecordVisionJobItems("verify_blob_integrity", "error", 1)
			numan_log.Error(ctx).Err(errGet).Dep(numan_log.DepMinIO).Int64("blob_id", item.ID).Str("path", item.StoragePath).Msg("vision_blob_integrity_s3_get_failed")
			continue
		}

		hasher := sha256.New()
		written, errCopy := io.Copy(hasher, obj)
		_ = obj.Close()
		if errCopy != nil {
			stats.Errors++
			metrics.Default().RecordVisionJobItems("verify_blob_integrity", "error", 1)
			numan_log.Error(ctx).Err(errCopy).Dep(numan_log.DepMinIO).Int64("blob_id", item.ID).Str("path", item.StoragePath).Msg("vision_blob_integrity_s3_read_failed")
			continue
		}

		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if actualSHA != strings.ToLower(strings.TrimSpace(item.SHA256)) || written != item.SizeBytes {
			stats.Mismatches++
			metrics.Default().RecordVisionJobItems("verify_blob_integrity", "mismatch", 1)
			numan_log.Error(ctx).
				Dep(numan_log.DepMinIO).
				Int64("blob_id", item.ID).
				Str("path", item.StoragePath).
				Int64("expected_size", item.SizeBytes).
				Int64("actual_size", written).
				Msg("vision_blob_integrity_mismatch")
			continue
		}

		stats.Verified++
		metrics.Default().RecordVisionJobItems("verify_blob_integrity", "ok", 1)
	}

	return stats, nil
}

// RefreshVisionIndexingDebt calcule la dette d'indexation (sha256, pdq, orb) depuis PostgreSQL L3
// et met à jour les gauges Prometheus + le cache mémoire exposé sur /admin/telemetry/overview.
func RefreshVisionIndexingDebt(ctx context.Context) (vision_models.VisionIndexingDebtSnapshot, error) {
	if infraPostgres.ReadDB() == nil {
		if cached := metrics.Default().VisionIndexingDebtSnapshot(); cached != nil {
			return *cached, nil
		}
		return vision_models.VisionIndexingDebtSnapshot{}, nil
	}
	snap, err := postgres.FuncGetVisionIndexingDebt(ctx, domain.NowMillis())
	if err != nil {
		return vision_models.VisionIndexingDebtSnapshot{}, err
	}
	metrics.Default().UpdateVisionIndexingDebt(snap)
	return snap, nil
}

func probeImageDimensionsBestEffort(data []byte, ext string) (int, int) {
	if ext == "avif" {
		if cfg, err := avif.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			return cfg.Width, cfg.Height
		}
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return cfg.Width, cfg.Height
	}
	return 1, 1
}
