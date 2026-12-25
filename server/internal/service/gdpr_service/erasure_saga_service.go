package gdpr_service

import (
	"context"
	"database/sql"
	"fmt"
	json "github.com/goccy/go-json"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/billing_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/email_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ExecuteAccountErasureSaga executes the resumable, 100% idempotent multi-tier GDPR Art. 17 Account Erasure Saga
// from whatever checkpoint state `req.State` currently holds until `COMPLETED` (or yields cleanly on transient error
// so the next scheduler tick resumes at the exact failed stage).
func ExecuteAccountErasureSaga(
	ctx context.Context,
	req compliance_models.ErasureRequestRecord,
) (compliance_models.ErasureRequestRecord, error) {
	nowMs := domain.NowMillis()
	if req.State == compliance_models.ErasureStateCompleted || req.State == compliance_models.ErasureStateCanceled {
		return req, nil
	}
	if req.GraceUntilMs > nowMs {
		return req, nil
	}

	sagaStart := time.Now()
	defer func() {
		metrics.Default().RecordErasureSagaDuration(time.Since(sagaStart).Seconds())
	}()

	var prog gdpr_models.ErasureSagaProgress
	if len(req.ProgressJSON) > 0 {
		if errUnmarshal := json.Unmarshal(req.ProgressJSON, &prog); errUnmarshal != nil {
			numan_log.Warn(ctx).Err(errUnmarshal).Entity("erasure_request", req.ID).TargetUserID(req.UserID).Msg("gdpr_erasure_progress_unmarshal_failed")
		}
	}

	checkpoint := func(nextState string, lastErr string, completedAt int64) error {
		progBytes, errMarshal := json.Marshal(prog)
		if errMarshal != nil {
			numan_log.Warn(ctx).Err(errMarshal).Entity("erasure_request", req.ID).TargetUserID(req.UserID).Msg("gdpr_erasure_progress_marshal_failed")
		}
		var reportBytes []byte
		if nextState == compliance_models.ErasureStateCompleted {
			reportBytes = progBytes
		} else {
			reportBytes = req.ReportJSON
		}
		ts := domain.NowMillis()
		if errUpd := postgres.FuncUpdateErasureRequestState(ctx, req.ID, nextState, progBytes, reportBytes, lastErr, ts, completedAt); errUpd != nil {
			return errUpd
		}
		req.State = nextState
		req.ProgressJSON = progBytes
		req.ReportJSON = reportBytes
		req.LastError = lastErr
		req.UpdatedAt = ts
		if completedAt > 0 {
			req.CompletedAt = completedAt
		}
		return nil
	}

	saveCheckpointBestEffort := func(state, errMsg string) {
		if errCP := checkpoint(state, errMsg, 0); errCP != nil {
			numan_log.Warn(ctx).Err(errCP).Dep(numan_log.DepPostgres).Entity("erasure_request", req.ID).TargetUserID(req.UserID).Str("state", state).Msg("gdpr_erasure_checkpoint_save_failed")
		}
	}

	batchSize := variables.AccountErasureBatchSize
	if batchSize <= 0 {
		batchSize = 250
	}

	// ── STAGE 1: REQUESTED / GRACE_PERIOD / FAILED -> VAULTED ───────────────
	if req.State == compliance_models.ErasureStateRequested ||
		req.State == compliance_models.ErasureStateGracePeriod ||
		req.State == compliance_models.ErasureStateFailed {
		if err := runStageVaultIdentityAndLegalHolds(ctx, &req, &prog); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStateVaulted, "error")
			saveCheckpointBestEffort(req.State, err.Error())
			return req, err
		}
		if err := checkpoint(compliance_models.ErasureStateVaulted, "", 0); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStateVaulted, "error")
			return req, err
		}
		metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStateVaulted, "ok")
	}

	// ── STAGE 2: VAULTED -> PURGING_MEDIA ───────────────────────────────────
	if req.State == compliance_models.ErasureStateVaulted {
		if err := checkpoint(compliance_models.ErasureStatePurgingMedia, "", 0); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingMedia, "error")
			return req, err
		}
	}
	if req.State == compliance_models.ErasureStatePurgingMedia {
		if err := runStagePurgeMedia(ctx, req.UserID, batchSize, &prog); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingMedia, "error")
			saveCheckpointBestEffort(compliance_models.ErasureStatePurgingMedia, err.Error())
			return req, err
		}
		if err := checkpoint(compliance_models.ErasureStatePurgingMessaging, "", 0); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingMedia, "error")
			return req, err
		}
		metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingMedia, "ok")
	}

	// ── STAGE 3: PURGING_MESSAGING -> PURGING_L3 ────────────────────────────
	if req.State == compliance_models.ErasureStatePurgingMessaging {
		msgRes, errMsg := postgres.FuncProcessUserMessagingErasurePG(
			ctx,
			req.UserID,
			variables.DMPrivateMediaPurgeOnAccountDelete,
			domain.NowMillis(),
		)
		if errMsg != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingMessaging, "error")
			saveCheckpointBestEffort(compliance_models.ErasureStatePurgingMessaging, errMsg.Error())
			return req, errMsg
		}
		prog.OwnershipsTransferred += msgRes.OwnershipsTransferred
		prog.MessagesDissociated += msgRes.MessagesDissociated
		prog.MembersDeleted += msgRes.MembersDeleted
		prog.AffectedConvIDs = appendUniqueInt64(prog.AffectedConvIDs, msgRes.AffectedConvIDs...)
		if err := checkpoint(compliance_models.ErasureStatePurgingL3, "", 0); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingMessaging, "error")
			return req, err
		}
		metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingMessaging, "ok")
	}

	// ── STAGE 4: PURGING_L3 -> PURGING_L2 ───────────────────────────────────
	if req.State == compliance_models.ErasureStatePurgingL3 {
		// GDPR Art. 17(3)(b) / French Code de commerce Art. L123-22 (10-year statutory carve-out):
		// Decouple user_id and anonymize non-statutory PII on billing.* records BEFORE auth.users purge,
		// while strictly preserving immutable invoices, credit notes, VAT proofs, and consumer consents.
		if errBilling := runStageBillingGDPRCarveOut(ctx, req.ID, req.UserID); errBilling != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL3, "error")
			saveCheckpointBestEffort(compliance_models.ErasureStatePurgingL3, errBilling.Error())
			return req, errBilling
		}

		deleteStegano := variables.SteganoBanRetention == 0
		for {
			deleted, postIDs, done, errL3 := postgres.FuncPurgeUserL3DataChunked(ctx, req.UserID, batchSize, deleteStegano)
			if errL3 != nil {
				metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL3, "error")
				saveCheckpointBestEffort(compliance_models.ErasureStatePurgingL3, errL3.Error())
				return req, errL3
			}
			prog.L3RowsDeleted += deleted
			prog.PostIDs = appendUniqueInt64(prog.PostIDs, postIDs...)
			if done {
				break
			}
			saveCheckpointBestEffort(compliance_models.ErasureStatePurgingL3, "")
		}
		if err := checkpoint(compliance_models.ErasureStatePurgingL2, "", 0); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL3, "error")
			return req, err
		}
		metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL3, "ok")
		metrics.Default().RecordHardDelete("user", "l3", "ok", 1)
	}

	// ── STAGE 5: PURGING_L2 -> PURGING_L1 ───────────────────────────────────
	if req.State == compliance_models.ErasureStatePurgingL2 {
		l2Count, errL2 := mongo.FuncPurgeUserFromAllL2Collections(ctx, req.UserID)
		if errL2 != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL2, "error")
			saveCheckpointBestEffort(compliance_models.ErasureStatePurgingL2, errL2.Error())
			return req, errL2
		}
		prog.L2DocsDeleted += l2Count
		if err := checkpoint(compliance_models.ErasureStatePurgingL1, "", 0); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL2, "error")
			return req, err
		}
		metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL2, "ok")
		metrics.Default().RecordHardDelete("user", "l2", "ok", 1)
	}

	// ── STAGE 6: PURGING_L1 -> COMPLETED ────────────────────────────────────
	if req.State == compliance_models.ErasureStatePurgingL1 {
		if errPurgeL1 := cache_service.PurgeAllUserDataFromL1(ctx, req.UserID, prog.Username, cache_service.UserL1PurgeOptions{
			SessionIDs:      prog.SessionIDs,
			FirebaseIDs:     prog.FirebaseIDs,
			ConversationIDs: prog.AffectedConvIDs,
			PostIDs:         prog.PostIDs,
			NotifyWebSocket: true,
			WebSocketReason: "account_erasure_completed",
		}); errPurgeL1 != nil {
			numan_log.Warn(ctx).Err(errPurgeL1).Dep(numan_log.DepRedis).TargetUserID(req.UserID).Msg("gdpr_erasure_l1_purge_failed")
		}
		completedAt := domain.NowMillis()
		recipientEmail := prog.Email
		// Clear PII from progress/report JSON stored in compliance.erasure_requests before final COMPLETED seal
		prog.Email = ""
		prog.Username = ""
		if err := checkpoint(compliance_models.ErasureStateCompleted, "", completedAt); err != nil {
			metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStatePurgingL1, "error")
			return req, err
		}
		metrics.Default().RecordErasureSagaRun(compliance_models.ErasureStateCompleted, "ok")
		metrics.Default().RecordHardDelete("user", "l1", "ok", 1)

		// Final GDPR Art. 17 confirmation email
		if recipientEmail != "" {
			if errEmail := email_service.DispatchSecurityEmail(
				ctx,
				recipientEmail,
				"gdpr_deletion_completed",
				"Suppression définitive de ton compte Numan effectuée",
				map[string]any{
					"RequestID":            req.ID,
					"CompletedAt":          time.UnixMilli(completedAt).UTC().Format(time.RFC3339),
					"LCENAccountRetention": variables.LCENAccountMetaRetention.String(),
					"LCENCivilRetention":   variables.LCENCivilIdentityRetention.String(),
					"LCENLogsRetention":    variables.LCENActivityLogRetention.String(),
				},
			); errEmail != nil {
				numan_log.Warn(ctx).Err(errEmail).Dep(numan_log.DepSMTP).Entity("erasure_request", req.ID).TargetUserID(req.UserID).Msg("gdpr_erasure_confirmation_email_failed")
			}
		}

		numan_log.Info(ctx).
			Entity("erasure_request", req.ID).
			TargetUserID(req.UserID).
			Int64("media_purged", prog.MediaPurged).
			Int64("messages_dissociated", prog.MessagesDissociated).
			Int64("l3_rows_deleted", prog.L3RowsDeleted).
			Int64("l2_docs_deleted", prog.L2DocsDeleted).
			Msg("gdpr_account_erasure_saga_completed")
	}

	return req, nil
}

func runStageVaultIdentityAndLegalHolds(
	ctx context.Context,
	req *compliance_models.ErasureRequestRecord,
	prog *gdpr_models.ErasureSagaProgress,
) error {
	vc, errCrypto := compliance_service.LoadVaultCryptoFromEnv(ctx)
	if errCrypto != nil {
		return errCrypto
	}

	userPayload, errUser := postgres.FuncLoadUser(ctx, req.UserID, "", "", "")
	if errUser != nil {
		return errUser
	}

	// If the user row was already deleted on an earlier crash/replay, vaulting is idempotently complete.
	if userPayload.ID > 0 {
		if prog.Username == "" {
			prog.Username = userPayload.Username
		}
		if prog.Email == "" {
			prog.Email = userPayload.Email
		}

		sessions, _ := postgres.FuncLoadAllUserSessions(ctx, req.UserID)
		deviceIDs := make([]string, 0, len(sessions))
		for _, s := range sessions {
			if s.ID > 0 {
				prog.SessionIDs = appendUniqueInt64(prog.SessionIDs, s.ID)
			}
			if s.FirebaseInstallationID != "" {
				deviceIDs = append(deviceIDs, s.FirebaseInstallationID)
				prog.FirebaseIDs = appendUniqueString(prog.FirebaseIDs, s.FirebaseInstallationID)
			}
		}

		civil := compliance_models.CivilIdentityVaultPayload{
			UserID:    userPayload.ID,
			FirstName: userPayload.FirstName,
			LastName:  userPayload.LastName,
			Email:     userPayload.Email,
			Phone:     userPayload.Phone,
		}
		accMeta := compliance_models.AccountMetaVaultPayload{
			UserID:       userPayload.ID,
			Username:     userPayload.Username,
			PasswordHash: userPayload.PasswordHash,
			CreatedAt:    userPayload.CreatedAt,
			SessionCount: len(sessions),
			DeviceIDs:    deviceIDs,
		}
		if userPayload.TwoFactorEnabled {
			accMeta.TwoFactorMethod = fmt.Sprintf("%d", userPayload.TwoFactorMethod)
		}

		civilEnc, keyVer, errEnc1 := vc.EncryptJSON(civil)
		if errEnc1 != nil {
			return errEnc1
		}
		accEnc, _, errEnc2 := vc.EncryptJSON(accMeta)
		if errEnc2 != nil {
			return errEnc2
		}

		nowMs := domain.NowMillis()
		accExpires := nowMs + variables.LCENAccountMetaRetention.Milliseconds()
		civilExpires := nowMs + variables.LCENCivilIdentityRetention.Milliseconds()

		vaultRec := compliance_models.LCENIdentityVaultRecord{
			UserID:           userPayload.ID,
			EmailSHA256:      req.EmailSHA256,
			CivilIdentityEnc: civilEnc,
			AccountMetaEnc:   accEnc,
			KeyVersion:       keyVer,
			ClosedAt:         nowMs,
			AccountExpiresAt: accExpires,
			CivilExpiresAt:   civilExpires,
			CreatedAt:        nowMs,
		}
		if errUpsert := postgres.FuncUpsertLCENIdentityVault(ctx, vaultRec); errUpsert != nil {
			return errUpsert
		}
	}

	// Seal any binary media referenced by active legal holds for this user into minio-legal-vault before media purge
	holds, errHolds := postgres.FuncListActiveLegalHoldsForUser(ctx, req.UserID)
	if errHolds == nil {
		for _, h := range holds {
			if len(h.VaultMediaPaths) > 0 {
				continue
			}
			if h.TargetType == compliance_models.LegalHoldTargetMedia && h.TargetID > 0 {
				if med, errM := postgres.FuncGetMedia(ctx, h.TargetID); errM == nil && med.StoragePath != "" {
					_, _, _ = media_service.CopyToLegalVault(ctx, med.StoragePath, "holds", h.ID, med.ID)
				}
			}
		}
	}
	return nil
}

func runStagePurgeMedia(
	ctx context.Context,
	userID int64,
	batchSize int,
	prog *gdpr_models.ErasureSagaProgress,
) error {
	for {
		items, errList := postgres.FuncListUserMediaForErasure(ctx, userID, variables.DMPrivateMediaPurgeOnAccountDelete, batchSize)
		if errList != nil {
			return errList
		}
		if len(items) == 0 {
			break
		}

		paths := make([]string, 0, len(items))
		pathToIDs := make(map[string][]int64, len(items))
		var immediateConfirmIDs []int64

		for _, it := range items {
			cleanPath := strings.TrimPrefix(strings.TrimSpace(it.StoragePath), "/")
			// Ne JAMAIS supprimer directement un blob physique dédupliqué (`BlobID > 0` ou `blobs/v1/`) sur S3 :
			// un autre utilisateur ou un legal_hold peut encore le référencer. Seule la ligne logique content.media
			// est supprimée ici ; le GC 2-phase `media_blob_cleanup` détruira le blob S3 lorsqu'il sera réellement orphelin.
			if cleanPath == "" || it.BlobID > 0 || strings.HasPrefix(cleanPath, variables.MediaBlobsStoragePrefix) {
				immediateConfirmIDs = append(immediateConfirmIDs, it.ID)
				continue
			}
			paths = append(paths, it.StoragePath)
			pathToIDs[it.StoragePath] = append(pathToIDs[it.StoragePath], it.ID)
		}

		var succeededPaths []string
		var failedPaths map[string]error
		if len(paths) > 0 {
			succeededPaths, failedPaths = media_service.RemovePhysicalMediaBatch(ctx, paths)
		}

		confirmedIDs := append([]int64(nil), immediateConfirmIDs...)
		for _, p := range succeededPaths {
			confirmedIDs = append(confirmedIDs, pathToIDs[p]...)
		}

		if len(confirmedIDs) > 0 {
			nDel, errConf := postgres.FuncConfirmUserMediaDeletedPG(ctx, confirmedIDs)
			if errConf != nil {
				return errConf
			}
			prog.MediaPurged += nDel
			for _, mid := range confirmedIDs {
				if errDel := object_cache_service.DeleteMediaFromObjectCache(ctx, mid); errDel != nil {
					numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MediaID(mid).TargetUserID(userID).Msg("gdpr_erasure_media_cache_evict_failed")
				}
			}
		}

		if len(failedPaths) > 0 {
			return numan_error.Errorf("s3 physical media deletion failed for %d items (user %d, retry on next cycle)", len(failedPaths), userID)
		}

		if len(items) < batchSize {
			break
		}
	}

	// Optional safety prefix sweep on minio-hot ONLY when explicitly enabled (false by default to avoid Scaleway S3 ListObjects costs)
	if variables.S3EnablePrefixSweepOnAccountDelete {
		if _, errSweep := media_service.PurgeUserMediaPrefix(ctx, userID); errSweep != nil {
			numan_log.Warn(ctx).Err(errSweep).Dep(numan_log.DepMinIO).TargetUserID(userID).Msg("gdpr_erasure_s3_prefix_sweep_failed")
		}
	}

	return nil
}

func runStageBillingGDPRCarveOut(ctx context.Context, erasureRequestID int64, userID int64) error {
	// 1. Cancel any active/pending recurring PSP mandates BEFORE decoupling user_id in PostgreSQL
	// so deleted users are never billed indefinitely after losing account access.
	cancelledMandates, errCancel := billing_service.DefaultService().CancelActiveMandatesForGDPR(ctx, userID)
	if errCancel != nil {
		numan_log.Error(ctx).
			Err(errCancel).
			Entity("erasure_request", erasureRequestID).
			TargetUserID(userID).
			Msg("gdpr_erasure_billing_mandate_cancel_failed")
		return errCancel
	}

	nowMs := domain.NowMillis()
	var (
		invCount     int64
		cnCount      int64
		consentCount int64
	)

	errTx := postgres.WithBillingTx(ctx, func(tx *sql.Tx) error {
		inv, cn, consents, errAnon := postgres.FuncAnonymizeUserBillingRecordsTx(ctx, tx, userID, nowMs)
		if errAnon != nil {
			if numan_error.Is(errAnon, sql.ErrNoRows) {
				// billing.func_anonymize_user_billing_records always yields 1 row in PostgreSQL;
				// sql.ErrNoRows only occurs in unstubbed legacy mock DB tests.
				return nil
			}
			return errAnon
		}
		invCount = inv
		cnCount = cn
		consentCount = consents
		return nil
	})
	if errTx != nil {
		return errTx
	}

	if _, errInv := cache_service.InvalidateUserEntitlement(ctx, userID); errInv != nil {
		numan_log.Warn(ctx).
			Err(errInv).
			Dep(numan_log.DepRedis).
			Entity("erasure_request", erasureRequestID).
			TargetUserID(userID).
			Msg("gdpr_erasure_billing_entitlement_invalidate_failed")
	}

	numan_log.Info(ctx).
		Dep(numan_log.DepPostgres).
		Entity("erasure_request", erasureRequestID).
		TargetUserID(userID).
		Int("mandates_cancelled_psp", cancelledMandates).
		Int64("invoices_anonymized", invCount).
		Int64("credit_notes_anonymized", cnCount).
		Int64("consents_decoupled", consentCount).
		Msg("gdpr_erasure_billing_carveout_applied")

	return nil
}

func appendUniqueInt64(dst []int64, src ...int64) []int64 {
	seen := make(map[int64]struct{}, len(dst))
	for _, v := range dst {
		seen[v] = struct{}{}
	}
	for _, v := range src {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			dst = append(dst, v)
		}
	}
	return dst
}

func appendUniqueString(dst []string, src ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, v := range dst {
		seen[v] = struct{}{}
	}
	for _, v := range src {
		if v != "" {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				dst = append(dst, v)
			}
		}
	}
	return dst
}
