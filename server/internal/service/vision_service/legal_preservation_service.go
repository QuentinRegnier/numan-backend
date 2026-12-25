package vision_service

import (
	"bytes"
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"os"
	"path"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	miniogo "github.com/minio/minio-go/v7"
)

func resolveLegalVaultBucket() string {
	bucket := strings.TrimSpace(os.Getenv("MINIO_LEGAL_VAULT_BUCKET"))
	if bucket == "" {
		return "numan-legal-vault"
	}
	return bucket
}

// PreserveVisualMatchesInLegalVaultService réalise l'étape (3) — Conservation judiciaire des preuves,
// strictement séparée de (1) découverte des occurrences et (2) décision de modération :
//   - Scelle les binaires sélectionnés dans le pool isolé `minio-legal-vault` (`MinioLegalVaultClient`),
//   - Crée un gel judiciaire explicite dans `moderation.legal_holds` (empêchant toute purge S3),
//   - Rapproche optionnellement les journaux `compliance.lcen_activity_logs` des comptes concernés,
//   - Enregistre un audit obligatoire CNIL Délib. 2021-122 dans `compliance.vault_access_audit`.
func PreserveVisualMatchesInLegalVaultService(
	ctx context.Context,
	adminUserID int64,
	searchID int64,
	input vision_models.PreserveVisualMatchesInput,
) (vision_models.PreserveVisualMatchesOutput, error) {
	if searchID <= 0 {
		return vision_models.PreserveVisualMatchesOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "search_id invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return vision_models.PreserveVisualMatchesOutput{}, err
	}

	sess, errLoad := loadVisualSearchSession(ctx, searchID)
	if errLoad != nil {
		return vision_models.PreserveVisualMatchesOutput{}, errLoad
	}

	nowMs := domain.NowMillis()
	holdID := pkg.SafeGenerateID()

	// 1. Audit obligatoire avant toute manipulation du Legal Vault (fail-closed)
	auditRef := fmt.Sprintf("visual_preserve:search=%d:hold=%d:case=%s:count=%d", searchID, holdID, input.CaseRef, len(input.MediaIDs))
	if len(auditRef) > 500 {
		auditRef = auditRef[:500]
	}
	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminUserID,
		"ADMIN_VISUAL_SEARCH_LEGAL_PRESERVE",
		compliance_models.LegalHoldTargetMedia,
		holdID,
		auditRef,
	); errAudit != nil {
		return vision_models.PreserveVisualMatchesOutput{}, errAudit
	}

	hotBucket := resolvePrivateBucket()
	vaultBucket := resolveLegalVaultBucket()
	items := make([]vision_models.PreservedMediaEvidence, 0, len(input.MediaIDs))
	vaultPaths := make([]string, 0, len(input.MediaIDs))
	lcenCountByOwner := make(map[int64]int)

	for _, mediaID := range input.MediaIDs {
		m, errM := postgres.FuncGetMedia(ctx, mediaID)
		if errM != nil {
			numan_log.Warn(ctx).Err(errM).MediaID(mediaID).Int64("search_id", searchID).Msg("visual_legal_preserve_media_load_failed")
			continue
		}

		ev := vision_models.PreservedMediaEvidence{
			MediaID: m.ID,
			BlobID:  m.BlobID,
			OwnerID: m.OwnerID,
		}
		if m.BlobID > 0 {
			if blob, errB := postgres.FuncGetMediaBlobByID(ctx, m.BlobID); errB == nil {
				ev.SHA256 = blob.SHA256
			}
		}

		// Copie isolée minio-hot -> minio-legal-vault
		if vp := copyMediaToLegalVaultBestEffort(ctx, hotBucket, vaultBucket, holdID, m.ID, m.StoragePath, ev.SHA256); vp != "" {
			ev.VaultPath = vp
			vaultPaths = append(vaultPaths, vp)
		}

		if input.IncludeLCENLogs && m.OwnerID > 0 {
			if cnt, cached := lcenCountByOwner[m.OwnerID]; cached {
				ev.LCENLogsCount = cnt
			} else if logs, errL := postgres.FuncQueryLCENActivityLogs(ctx, m.OwnerID, 0, 0, 500); errL == nil {
				lcenCountByOwner[m.OwnerID] = len(logs)
				ev.LCENLogsCount = len(logs)
			}
		}

		items = append(items, ev)
	}

	if len(items) == 0 {
		return vision_models.PreserveVisualMatchesOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Aucun des médias sélectionnés n'a pu être chargé pour conservation judiciaire.", nil)
	}

	expiresAt := input.ExpiresAt
	if expiresAt == 0 {
		if variables.IllicitContentVaultRetention > 0 {
			expiresAt = nowMs + variables.IllicitContentVaultRetention.Milliseconds()
		} else {
			expiresAt = nowMs
		}
	}

	snapPayload := map[string]any{
		"search_id":        sess.SearchID,
		"source_media_id":  sess.SourceMediaID,
		"source_blob_id":   sess.SourceBlobID,
		"source_sha256":    sess.SourceSHA256,
		"case_ref":         input.CaseRef,
		"preserved_items":  items,
		"evidentiary_note": visualLineageLegalReminderNote,
	}
	snapBytes, _ := json.Marshal(snapPayload)

	holdRec := compliance_models.LegalHoldRecord{
		ID:              holdID,
		TargetType:      compliance_models.LegalHoldTargetMedia,
		TargetID:        items[0].MediaID,
		Reason:          input.Reason,
		CaseRef:         input.CaseRef,
		CreatedBy:       adminUserID,
		SnapshotJSON:    snapBytes,
		VaultMediaPaths: vaultPaths,
		ExpiresAt:       expiresAt,
		CreatedAt:       nowMs,
	}
	if errHold := postgres.FuncCreateLegalHold(ctx, holdRec); errHold != nil {
		return vision_models.PreserveVisualMatchesOutput{}, errHold
	}

	numan_log.Info(ctx).
		Int64("admin_user_id", adminUserID).
		Int64("search_id", searchID).
		Int64("legal_hold_id", holdID).
		Int("preserved_count", len(items)).
		Int("vault_copies", len(vaultPaths)).
		Msg("admin_visual_search_legal_preservation_sealed")

	return vision_models.PreserveVisualMatchesOutput{
		SearchID:        searchID,
		LegalHoldID:     holdID,
		CaseRef:         input.CaseRef,
		VaultMediaPaths: vaultPaths,
		Items:           items,
		PreservedAtMs:   nowMs,
		EvidentiaryNote: visualLineageLegalReminderNote,
	}, nil
}

func copyMediaToLegalVaultBestEffort(ctx context.Context, hotBucket, vaultBucket string, holdID, mediaID int64, storagePath, sha256Hex string) string {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(storagePath), "/")
	if cleanPath == "" || minio.MinioClient == nil || minio.MinioLegalVaultClient == nil {
		return ""
	}
	obj, errGet := minio.MinioClient.GetObject(ctx, hotBucket, cleanPath, miniogo.GetObjectOptions{})
	if errGet != nil {
		numan_log.Warn(ctx).Err(errGet).Dep(numan_log.DepMinIO).MediaID(mediaID).Str("path", cleanPath).Msg("visual_legal_vault_hot_get_failed")
		return ""
	}
	data, errRead := io.ReadAll(io.LimitReader(obj, maxBackfillBlobBytes))
	_ = obj.Close()
	if errRead != nil || len(data) == 0 {
		numan_log.Warn(ctx).Err(errRead).Dep(numan_log.DepMinIO).MediaID(mediaID).Str("path", cleanPath).Msg("visual_legal_vault_hot_read_failed")
		return ""
	}

	ext := strings.TrimPrefix(strings.ToLower(path.Ext(cleanPath)), ".")
	if ext == "" {
		ext = "avif"
	}
	suffix := sha256Hex
	if len(suffix) > 16 {
		suffix = suffix[:16]
	}
	if suffix == "" {
		suffix = "blob"
	}
	vaultKey := fmt.Sprintf("legal-vault/visual-holds/%d/%d_%s.%s", holdID, mediaID, suffix, ext)

	if _, errPut := minio.MinioLegalVaultClient.PutObject(ctx, vaultBucket, vaultKey, bytes.NewReader(data), int64(len(data)), miniogo.PutObjectOptions{
		ContentType: "image/" + ext,
	}); errPut != nil {
		numan_log.Warn(ctx).Err(errPut).Dep(numan_log.DepMinIO).MediaID(mediaID).Str("vault_path", vaultKey).Msg("visual_legal_vault_put_failed")
		return ""
	}
	return vaultKey
}
