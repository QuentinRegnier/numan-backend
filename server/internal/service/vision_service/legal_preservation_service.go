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
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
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

const legalPreserveMaxConcurrency = 8

var legalVaultCopyBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 64*1024))
	},
}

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
	n := len(input.MediaIDs)
	workers := legalPreserveMaxConcurrency
	if n < workers {
		workers = n
	}

	// 2a. Chargement parallèle borné des métadonnées médias (ordre d'entrée préservé)
	loadedMedias := make([]media_models.MediaPayload, n)
	loadedOK := make([]bool, n)
	if workers <= 1 {
		for i, mediaID := range input.MediaIDs {
			if m, errM := postgres.FuncGetMedia(ctx, mediaID); errM != nil {
				numan_log.Warn(ctx).Err(errM).MediaID(mediaID).Int64("search_id", searchID).Msg("visual_legal_preserve_media_load_failed")
			} else {
				loadedMedias[i] = m
				loadedOK[i] = true
			}
		}
	} else {
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for i, mediaID := range input.MediaIDs {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, mid int64) {
				defer wg.Done()
				defer func() { <-sem }()
				if m, errM := postgres.FuncGetMedia(ctx, mid); errM != nil {
					numan_log.Warn(ctx).Err(errM).MediaID(mid).Int64("search_id", searchID).Msg("visual_legal_preserve_media_load_failed")
				} else {
					loadedMedias[idx] = m
					loadedOK[idx] = true
				}
			}(i, mediaID)
		}
		wg.Wait()
	}

	// 2b. Déduplication des blob_id et owner_id pour éliminer les lectures SQL redondantes
	uniqueBlobIDs := make([]int64, 0, n)
	seenBlobs := make(map[int64]struct{}, n)
	uniqueOwnerIDs := make([]int64, 0, n)
	seenOwners := make(map[int64]struct{}, n)
	for i := range loadedMedias {
		if !loadedOK[i] {
			continue
		}
		if bID := loadedMedias[i].BlobID; bID > 0 {
			if _, ok := seenBlobs[bID]; !ok {
				seenBlobs[bID] = struct{}{}
				uniqueBlobIDs = append(uniqueBlobIDs, bID)
			}
		}
		if input.IncludeLCENLogs && loadedMedias[i].OwnerID > 0 {
			if _, ok := seenOwners[loadedMedias[i].OwnerID]; !ok {
				seenOwners[loadedMedias[i].OwnerID] = struct{}{}
				uniqueOwnerIDs = append(uniqueOwnerIDs, loadedMedias[i].OwnerID)
			}
		}
	}

	// 2c. Chargement parallèle dédupliqué des SHA-256 blobs + comptes LCEN
	blobSHA := make(map[int64]string, len(uniqueBlobIDs))
	lcenCountByOwner := make(map[int64]int, len(uniqueOwnerIDs))
	var muMeta sync.Mutex
	var wgMeta sync.WaitGroup
	semMeta := make(chan struct{}, legalPreserveMaxConcurrency)

	for _, bID := range uniqueBlobIDs {
		wgMeta.Add(1)
		semMeta <- struct{}{}
		go func(id int64) {
			defer wgMeta.Done()
			defer func() { <-semMeta }()
			if blob, errB := postgres.FuncGetMediaBlobByID(ctx, id); errB == nil && blob.SHA256 != "" {
				muMeta.Lock()
				blobSHA[id] = blob.SHA256
				muMeta.Unlock()
			}
		}(bID)
	}
	for _, oID := range uniqueOwnerIDs {
		wgMeta.Add(1)
		semMeta <- struct{}{}
		go func(id int64) {
			defer wgMeta.Done()
			defer func() { <-semMeta }()
			if logs, errL := postgres.FuncQueryLCENActivityLogs(ctx, id, 0, 0, 500); errL == nil {
				muMeta.Lock()
				lcenCountByOwner[id] = len(logs)
				muMeta.Unlock()
			}
		}(oID)
	}
	wgMeta.Wait()

	// 2d. Copie isolée minio-hot -> minio-legal-vault en parallèle borné (buffers poolés)
	vaultPathsByIdx := make([]string, n)
	if minio.MinioClient != nil && minio.MinioLegalVaultClient != nil {
		var wgCopy sync.WaitGroup
		semCopy := make(chan struct{}, legalPreserveMaxConcurrency)
		for i := range loadedMedias {
			if !loadedOK[i] {
				continue
			}
			m := loadedMedias[i]
			sha := blobSHA[m.BlobID]
			wgCopy.Add(1)
			semCopy <- struct{}{}
			go func(idx int, mid int64, sPath, shaHex string) {
				defer wgCopy.Done()
				defer func() { <-semCopy }()
				vaultPathsByIdx[idx] = copyMediaToLegalVaultBestEffort(ctx, hotBucket, vaultBucket, holdID, mid, sPath, shaHex)
			}(i, m.ID, m.StoragePath, sha)
		}
		wgCopy.Wait()
	}

	// 2e. Assemblage déterministe dans l'ordre exact d'entrée
	items := make([]vision_models.PreservedMediaEvidence, 0, n)
	vaultPaths := make([]string, 0, n)
	for i := range loadedMedias {
		if !loadedOK[i] {
			continue
		}
		m := loadedMedias[i]
		ev := vision_models.PreservedMediaEvidence{
			MediaID: m.ID,
			BlobID:  m.BlobID,
			OwnerID: m.OwnerID,
			SHA256:  blobSHA[m.BlobID],
		}
		if vp := vaultPathsByIdx[i]; vp != "" {
			ev.VaultPath = vp
			vaultPaths = append(vaultPaths, vp)
		}
		if input.IncludeLCENLogs && m.OwnerID > 0 {
			ev.LCENLogsCount = lcenCountByOwner[m.OwnerID]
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
	buf := legalVaultCopyBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 4<<20 {
			buf.Reset()
			legalVaultCopyBufPool.Put(buf)
		}
	}()
	_, errRead := io.Copy(buf, io.LimitReader(obj, maxBackfillBlobBytes))
	_ = obj.Close()
	if errRead != nil || buf.Len() == 0 {
		numan_log.Warn(ctx).Err(errRead).Dep(numan_log.DepMinIO).MediaID(mediaID).Str("path", cleanPath).Msg("visual_legal_vault_hot_read_failed")
		return ""
	}
	data := buf.Bytes()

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
