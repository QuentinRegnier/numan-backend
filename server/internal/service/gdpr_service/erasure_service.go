package gdpr_service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/email_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/two_factor_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// RequestAccountDeletionService handles POST /users/me/delete-request (RGPD Art. 17).
// Validates re-authentication and DM transparency acknowledgement, creates the erasure request
// with dynamic grace period (`variables.AccountDeletionGracePeriod`), immediately revokes all
// sessions (L1 + L3 + WebSocket kick), deactivates the account, purges L1 visibility, records
// an LCEN account-close event, and dispatches a GDPR confirmation email.
func RequestAccountDeletionService(
	ctx context.Context,
	userID int64,
	input gdpr_models.DeleteAccountRequestInput,
) (gdpr_models.DeleteAccountRequestOutput, error) {
	if userID <= 0 {
		return gdpr_models.DeleteAccountRequestOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return gdpr_models.DeleteAccountRequestOutput{}, errVal
	}

	// 1. Load user source of truth from PostgreSQL L3
	userPayload, errUser := postgres.FuncLoadUser(ctx, userID, "", "", "")
	if errUser != nil {
		return gdpr_models.DeleteAccountRequestOutput{}, errUser
	}
	if userPayload.ID == 0 {
		return gdpr_models.DeleteAccountRequestOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
	}

	// 2. Re-authentication check (password hash match or cryptographic 2FA verification)
	if input.PasswordHash != "" {
		if strings.TrimSpace(userPayload.PasswordHash) != strings.TrimSpace(input.PasswordHash) {
			return gdpr_models.DeleteAccountRequestOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Mot de passe incorrect pour la confirmation de suppression.", nil)
		}
	} else {
		if !userPayload.TwoFactorEnabled {
			return gdpr_models.DeleteAccountRequestOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Ré-authentification invalide.", nil)
		}
		if err2FA := two_factor_service.VerifyUserTwoFactorCode(ctx, userPayload, input.TwoFactorCode); err2FA != nil {
			return gdpr_models.DeleteAccountRequestOutput{}, err2FA
		}
	}

	// 3. Deterministic HMAC-SHA256 email hash for vault/erasure correlation (no plaintext email in erasure_requests)
	vc, errCrypto := compliance_service.LoadVaultCryptoFromEnv(ctx)
	if errCrypto != nil {
		return gdpr_models.DeleteAccountRequestOutput{}, errCrypto
	}
	emailHash := vc.HashEmailDeterministic(userPayload.Email)

	nowMs := domain.NowMillis()
	grace := variables.AccountDeletionGracePeriod
	graceUntilMs := nowMs
	initialState := compliance_models.ErasureStateRequested
	immediate := true
	if grace > 0 {
		graceUntilMs = nowMs + grace.Milliseconds()
		initialState = compliance_models.ErasureStateGracePeriod
		immediate = false
	}

	// 4. Snapshot existing sessions so we can revoke them cleanly across L1 + L3 (Art. 19 Firebase token purge)
	sessions, _ := postgres.FuncLoadAllUserSessions(ctx, userID)
	sessionIDs := make([]int64, 0, len(sessions))
	firebaseIDs := make([]string, 0, len(sessions))
	for _, s := range sessions {
		if s.ID > 0 {
			sessionIDs = append(sessionIDs, s.ID)
		}
		if s.FirebaseInstallationID != "" {
			firebaseIDs = append(firebaseIDs, s.FirebaseInstallationID)
		}
	}

	progBytes, _ := json.Marshal(gdpr_models.ErasureSagaProgress{
		Username:    userPayload.Username,
		Email:       userPayload.Email,
		SessionIDs:  sessionIDs,
		FirebaseIDs: firebaseIDs,
	})

	reqID := pkg.SafeGenerateID()
	rec := compliance_models.ErasureRequestRecord{
		ID:           reqID,
		UserID:       userID,
		EmailSHA256:  emailHash,
		RequestType:  compliance_models.ErasureTypeUserSelf,
		State:        initialState,
		GraceUntilMs: graceUntilMs,
		RequestedBy:  userID,
		Reason:       input.Reason,
		ProgressJSON: progBytes,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}
	if errCreate := postgres.FuncCreateErasureRequest(ctx, rec); errCreate != nil {
		return gdpr_models.DeleteAccountRequestOutput{}, errCreate
	}

	// 5. Immediately deactivate account + revoke ALL L3 sessions (Art. 19 Firebase tokens) + purge L1 visibility + WS kick
	if errDeact := postgres.FuncSetUserDeactivated(ctx, userID, true, nowMs); errDeact != nil {
		numan_log.Warn(ctx).Err(errDeact).Dep(numan_log.DepPostgres).TargetUserID(userID).Msg("gdpr_delete_request_user_deactivate_failed")
	}
	revokedPG, errRev := postgres.FuncDeleteAllUserSessionsPG(ctx, userID)
	if errRev != nil {
		numan_log.Warn(ctx).Err(errRev).Dep(numan_log.DepPostgres).TargetUserID(userID).Msg("gdpr_delete_request_sessions_revoke_failed")
	}
	if errPurge := cache_service.PurgeAllUserDataFromL1(ctx, userID, userPayload.Username, cache_service.UserL1PurgeOptions{
		SessionIDs:      sessionIDs,
		FirebaseIDs:     firebaseIDs,
		NotifyWebSocket: true,
		WebSocketReason: "account_deletion_requested",
	}); errPurge != nil {
		numan_log.Warn(ctx).Err(errPurge).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("gdpr_delete_request_l1_purge_failed")
	}

	// 6. Asynchronous LCEN technical log (PostgreSQL ONLY)
	compliance_service.RecordLCENEvent(ctx, userID, 0, compliance_models.LCENActionAccountClose, compliance_models.LCENEntityUser, userID)

	// 7. Dispatch mandatory GDPR security email with cancellation window & LCEN legal notices
	if userPayload.Email != "" {
		if errEmail := email_service.DispatchSecurityEmail(
			ctx,
			userPayload.Email,
			"gdpr_deletion_requested",
			"Confirmation de ta demande de suppression de compte Numan",
			map[string]any{
				"Username":             userPayload.Username,
				"RequestID":            reqID,
				"ScheduledPurgeAt":     time.UnixMilli(graceUntilMs).UTC().Format(time.RFC3339),
				"GracePeriod":          grace.String(),
				"LCENAccountRetention": variables.LCENAccountMetaRetention.String(),
				"LCENCivilRetention":   variables.LCENCivilIdentityRetention.String(),
			},
		); errEmail != nil {
			numan_log.Warn(ctx).Err(errEmail).Dep(numan_log.DepSMTP).Entity("erasure_request", reqID).TargetUserID(userID).Msg("gdpr_delete_request_email_dispatch_failed")
		}
	}

	revokedTotal := int(revokedPG)
	if len(sessionIDs) > revokedTotal {
		revokedTotal = len(sessionIDs)
	}

	numan_log.Info(ctx).
		Entity("erasure_request", reqID).
		TargetUserID(userID).
		Str("state", initialState).
		Bool("immediate", immediate).
		Int("sessions_revoked", revokedTotal).
		Msg("gdpr_account_deletion_requested")

	return gdpr_models.DeleteAccountRequestOutput{
		RequestID:       reqID,
		State:           initialState,
		GraceUntilMs:    graceUntilMs,
		Immediate:       immediate,
		RequestedAt:     nowMs,
		SessionsRevoked: revokedTotal,
	}, nil
}

// CancelAccountDeletionService handles POST /users/me/cancel-deletion during the active grace period.
func CancelAccountDeletionService(
	ctx context.Context,
	userID int64,
	input gdpr_models.CancelDeletionInput,
) (gdpr_models.CancelDeletionOutput, error) {
	if userID <= 0 {
		return gdpr_models.CancelDeletionOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return gdpr_models.CancelDeletionOutput{}, errVal
	}

	nowMs := domain.NowMillis()
	canceled, errCancel := postgres.FuncCancelErasureRequestInGrace(ctx, userID, nowMs)
	if errCancel != nil {
		return gdpr_models.CancelDeletionOutput{}, errCancel
	}
	if canceled == nil {
		return gdpr_models.CancelDeletionOutput{}, numan_error.NewConflict(
			numan_error.CodeErasureNotCancelable,
			"Aucune demande de suppression annulable (période de grâce expirée ou purge déjà engagée).",
			nil,
		)
	}

	if errReact := postgres.FuncSetUserDeactivated(ctx, userID, false, nowMs); errReact != nil {
		return gdpr_models.CancelDeletionOutput{}, errReact
	}

	if userPayload, errU := postgres.FuncLoadUser(ctx, userID, "", "", ""); errU == nil && userPayload.Email != "" {
		if errEmail := email_service.DispatchSecurityEmail(
			ctx,
			userPayload.Email,
			"gdpr_deletion_canceled",
			"Annulation de la suppression de ton compte Numan",
			map[string]any{
				"Username":   userPayload.Username,
				"RequestID":  canceled.ID,
				"CanceledAt": time.UnixMilli(nowMs).UTC().Format(time.RFC3339),
			},
		); errEmail != nil {
			numan_log.Warn(ctx).Err(errEmail).Dep(numan_log.DepSMTP).Entity("erasure_request", canceled.ID).TargetUserID(userID).Msg("gdpr_cancel_deletion_email_dispatch_failed")
		}
	}

	numan_log.Info(ctx).
		Entity("erasure_request", canceled.ID).
		TargetUserID(userID).
		Msg("gdpr_account_deletion_canceled")

	return gdpr_models.CancelDeletionOutput{
		RequestID:  canceled.ID,
		State:      compliance_models.ErasureStateCanceled,
		CanceledAt: nowMs,
	}, nil
}

// GetDeletionStatusService handles GET /users/me/deletion-status (zero parameters).
func GetDeletionStatusService(ctx context.Context, userID int64) (gdpr_models.DeletionStatusOutput, error) {
	if userID <= 0 {
		return gdpr_models.DeletionStatusOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	rec, err := postgres.FuncGetLatestErasureRequestByUser(ctx, userID)
	if err != nil {
		return gdpr_models.DeletionStatusOutput{}, err
	}
	if rec == nil {
		return gdpr_models.DeletionStatusOutput{HasRequest: false}, nil
	}

	nowMs := domain.NowMillis()
	canCancel := (rec.State == compliance_models.ErasureStateGracePeriod || rec.State == compliance_models.ErasureStateRequested) && nowMs < rec.GraceUntilMs

	return gdpr_models.DeletionStatusOutput{
		HasRequest:   true,
		RequestID:    rec.ID,
		State:        rec.State,
		RequestType:  rec.RequestType,
		GraceUntilMs: rec.GraceUntilMs,
		CreatedAt:    rec.CreatedAt,
		CompletedAt:  rec.CompletedAt,
		CanCancel:    canCancel,
	}, nil
}

// AdminForceErasureService handles POST /admin/gdpr/erasure (immediate Art. 17 erasure, Grade 4 + WireGuard).
func AdminForceErasureService(
	ctx context.Context,
	adminID int64,
	input gdpr_models.AdminForceErasureInput,
) (gdpr_models.AdminForceErasureOutput, error) {
	if adminID <= 0 {
		return gdpr_models.AdminForceErasureOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification administrateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return gdpr_models.AdminForceErasureOutput{}, errVal
	}

	// 1. Mandatory CNIL Délib. 2021-122 audit entry (fail-closed)
	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminID,
		compliance_models.AuditActionForceErasure,
		compliance_models.LCENEntityUser,
		input.UserID,
		input.LegalBasisRef,
	); errAudit != nil {
		return gdpr_models.AdminForceErasureOutput{}, errAudit
	}

	vc, errCrypto := compliance_service.LoadVaultCryptoFromEnv(ctx)
	if errCrypto != nil {
		return gdpr_models.AdminForceErasureOutput{}, errCrypto
	}

	userPayload, _ := postgres.FuncLoadUser(ctx, input.UserID, "", "", "")
	emailHash := vc.HashEmailDeterministic(userPayload.Email)
	if emailHash == "" {
		emailHash = vc.HashEmailDeterministic("deleted-admin-force")
	}

	nowMs := domain.NowMillis()
	reqID := pkg.SafeGenerateID()

	sessions, _ := postgres.FuncLoadAllUserSessions(ctx, input.UserID)
	sessionIDs := make([]int64, 0, len(sessions))
	firebaseIDs := make([]string, 0, len(sessions))
	for _, s := range sessions {
		if s.ID > 0 {
			sessionIDs = append(sessionIDs, s.ID)
		}
		if s.FirebaseInstallationID != "" {
			firebaseIDs = append(firebaseIDs, s.FirebaseInstallationID)
		}
	}

	progBytes, _ := json.Marshal(gdpr_models.ErasureSagaProgress{
		Username:    userPayload.Username,
		Email:       userPayload.Email,
		SessionIDs:  sessionIDs,
		FirebaseIDs: firebaseIDs,
	})

	rec := compliance_models.ErasureRequestRecord{
		ID:           reqID,
		UserID:       input.UserID,
		EmailSHA256:  emailHash,
		RequestType:  compliance_models.ErasureTypeGDPRArt17Immediate,
		State:        compliance_models.ErasureStateRequested,
		GraceUntilMs: nowMs,
		RequestedBy:  adminID,
		Reason:       input.Reason,
		ProgressJSON: progBytes,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}
	if errCreate := postgres.FuncCreateErasureRequest(ctx, rec); errCreate != nil {
		return gdpr_models.AdminForceErasureOutput{}, errCreate
	}

	if errDeact := postgres.FuncSetUserDeactivated(ctx, input.UserID, true, nowMs); errDeact != nil {
		numan_log.Warn(ctx).Err(errDeact).Dep(numan_log.DepPostgres).TargetUserID(input.UserID).Msg("gdpr_admin_erasure_user_deactivate_failed")
	}
	if _, errRev := postgres.FuncDeleteAllUserSessionsPG(ctx, input.UserID); errRev != nil {
		numan_log.Warn(ctx).Err(errRev).Dep(numan_log.DepPostgres).TargetUserID(input.UserID).Msg("gdpr_admin_erasure_sessions_revoke_failed")
	}
	if errPurge := cache_service.PurgeAllUserDataFromL1(ctx, input.UserID, userPayload.Username, cache_service.UserL1PurgeOptions{
		SessionIDs:      sessionIDs,
		FirebaseIDs:     firebaseIDs,
		NotifyWebSocket: true,
		WebSocketReason: "admin_gdpr_erasure",
	}); errPurge != nil {
		numan_log.Warn(ctx).Err(errPurge).Dep(numan_log.DepRedis).TargetUserID(input.UserID).Msg("gdpr_admin_erasure_l1_purge_failed")
	}
	compliance_service.RecordLCENEvent(ctx, adminID, 0, compliance_models.LCENActionAccountClose, compliance_models.LCENEntityUser, input.UserID)

	return gdpr_models.AdminForceErasureOutput{
		RequestID:    reqID,
		UserID:       input.UserID,
		State:        compliance_models.ErasureStateRequested,
		GraceUntilMs: nowMs,
		CreatedAt:    nowMs,
	}, nil
}

// AdminExportRequisitionService handles POST /admin/gdpr/requisition/export (Grade 4 + WireGuard).
// Decrypts compliance.lcen_identity_vault on-the-fly via AES-256-GCM and NEVER logs decrypted PII.
func AdminExportRequisitionService(
	ctx context.Context,
	adminID int64,
	input gdpr_models.AdminRequisitionExportInput,
) (gdpr_models.AdminRequisitionExportOutput, error) {
	if adminID <= 0 {
		return gdpr_models.AdminRequisitionExportOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification administrateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return gdpr_models.AdminRequisitionExportOutput{}, errVal
	}

	vc, errCrypto := compliance_service.LoadVaultCryptoFromEnv(ctx)
	if errCrypto != nil {
		return gdpr_models.AdminRequisitionExportOutput{}, errCrypto
	}

	var emailHash string
	if input.Email != "" {
		emailHash = vc.HashEmailDeterministic(input.Email)
	}

	// 1. Mandatory CNIL Délib. 2021-122 audit BEFORE reading/decrypting any vault record
	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminID,
		compliance_models.AuditActionExportRequisition,
		compliance_models.LCENEntityUser,
		input.UserID,
		input.LegalBasisRef,
	); errAudit != nil {
		return gdpr_models.AdminRequisitionExportOutput{}, errAudit
	}

	vaultRec, errVault := postgres.FuncGetLCENIdentityVault(ctx, input.UserID, emailHash)
	if errVault != nil {
		return gdpr_models.AdminRequisitionExportOutput{}, errVault
	}

	targetUserID := input.UserID
	var civilOut *compliance_models.CivilIdentityVaultPayload
	var accountOut *compliance_models.AccountMetaVaultPayload

	if vaultRec != nil {
		if targetUserID == 0 {
			targetUserID = vaultRec.UserID
		}
		if len(vaultRec.CivilIdentityEnc) > 0 {
			var civil compliance_models.CivilIdentityVaultPayload
			if errDec := vc.DecryptJSON(vaultRec.CivilIdentityEnc, &civil); errDec != nil {
				return gdpr_models.AdminRequisitionExportOutput{}, errDec
			}
			civilOut = &civil
		}
		if len(vaultRec.AccountMetaEnc) > 0 {
			var acc compliance_models.AccountMetaVaultPayload
			if errDec := vc.DecryptJSON(vaultRec.AccountMetaEnc, &acc); errDec != nil {
				return gdpr_models.AdminRequisitionExportOutput{}, errDec
			}
			accountOut = &acc
		}
	}

	logsLimit := input.LogsLimit
	if logsLimit <= 0 {
		logsLimit = 2000
	}
	var lcenLogs []compliance_models.LCENActivityLogPayload
	var holds []compliance_models.LegalHoldRecord
	if targetUserID > 0 {
		var errLogs error
		lcenLogs, errLogs = postgres.FuncQueryLCENActivityLogs(ctx, targetUserID, input.FromMs, input.ToMs, logsLimit)
		if errLogs != nil {
			return gdpr_models.AdminRequisitionExportOutput{}, errLogs
		}
		var errHolds error
		holds, errHolds = postgres.FuncListActiveLegalHoldsForUser(ctx, targetUserID)
		if errHolds != nil {
			return gdpr_models.AdminRequisitionExportOutput{}, errHolds
		}
	}
	if lcenLogs == nil {
		lcenLogs = []compliance_models.LCENActivityLogPayload{}
	}
	if holds == nil {
		holds = []compliance_models.LegalHoldRecord{}
	}

	// SECURITY: NEVER log decrypted civil identity PII! Only log non-PII counts and IDs.
	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		TargetUserID(targetUserID).
		Bool("vault_record_found", vaultRec != nil).
		Int("lcen_logs_count", len(lcenLogs)).
		Int("active_holds_count", len(holds)).
		Msg("lcen_requisition_export_generated")

	return gdpr_models.AdminRequisitionExportOutput{
		ExportID:         pkg.SafeGenerateID(),
		GeneratedAt:      domain.NowMillis(),
		LegalBasisRef:    input.LegalBasisRef,
		UserID:           targetUserID,
		CivilIdentity:    civilOut,
		AccountMeta:      accountOut,
		VaultMetadata:    vaultRec,
		LCENActivityLogs: lcenLogs,
		ActiveLegalHolds: holds,
	}, nil
}

// AdminReplayErasuresService handles POST /admin/gdpr/replay-erasures (post-backup DR non-resurrection).
func AdminReplayErasuresService(
	ctx context.Context,
	adminID int64,
	input gdpr_models.AdminReplayErasuresInput,
) (gdpr_models.AdminReplayErasuresOutput, error) {
	if adminID <= 0 {
		return gdpr_models.AdminReplayErasuresOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification administrateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return gdpr_models.AdminReplayErasuresOutput{}, errVal
	}

	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminID,
		compliance_models.AuditActionReplayErasures,
		compliance_models.LCENEntityUser,
		0,
		input.LegalBasisRef,
	); errAudit != nil {
		return gdpr_models.AdminReplayErasuresOutput{}, errAudit
	}

	completed, errList := postgres.FuncListCompletedErasuresSince(ctx, input.SinceMs)
	if errList != nil {
		return gdpr_models.AdminReplayErasuresOutput{}, errList
	}

	out := gdpr_models.AdminReplayErasuresOutput{
		SinceMs:         input.SinceMs,
		FoundCompleted:  len(completed),
		RequeuedUserIDs: []int64{},
		DryRun:          input.DryRun,
	}

	nowMs := domain.NowMillis()
	for _, item := range completed {
		exists, errExists := postgres.FuncCheckUserExistsPG(ctx, item.UserID)
		if errExists != nil {
			return out, errExists
		}
		if !exists {
			out.AlreadyPurgedCount++
			continue
		}
		out.RequeuedCount++
		out.RequeuedUserIDs = append(out.RequeuedUserIDs, item.UserID)

		if input.DryRun {
			continue
		}

		replayRec := compliance_models.ErasureRequestRecord{
			ID:           pkg.SafeGenerateID(),
			UserID:       item.UserID,
			EmailSHA256:  item.EmailSHA256,
			RequestType:  compliance_models.ErasureTypeAdminForced,
			State:        compliance_models.ErasureStateRequested,
			GraceUntilMs: nowMs,
			RequestedBy:  adminID,
			Reason:       "Post-backup DR non-resurrection replay: " + input.LegalBasisRef,
			CreatedAt:    nowMs,
			UpdatedAt:    nowMs,
		}
		if errIns := postgres.FuncCreateErasureRequest(ctx, replayRec); errIns != nil {
			// Ignore duplicate active erasure request cleanly
			if appErr, ok := numan_error.AsAppError(errIns); !ok || appErr.Code != numan_error.CodeErasureAlreadyPending {
				return out, errIns
			}
		}
		if errDeact := postgres.FuncSetUserDeactivated(ctx, item.UserID, true, nowMs); errDeact != nil {
			numan_log.Warn(ctx).Err(errDeact).Dep(numan_log.DepPostgres).TargetUserID(item.UserID).Msg("gdpr_replay_erasure_user_deactivate_failed")
		}
		if _, errRev := postgres.FuncDeleteAllUserSessionsPG(ctx, item.UserID); errRev != nil {
			numan_log.Warn(ctx).Err(errRev).Dep(numan_log.DepPostgres).TargetUserID(item.UserID).Msg("gdpr_replay_erasure_sessions_revoke_failed")
		}
		if errPurge := cache_service.PurgeAllUserDataFromL1(ctx, item.UserID, "", cache_service.UserL1PurgeOptions{
			NotifyWebSocket: true,
			WebSocketReason: "dr_erasure_replay",
		}); errPurge != nil {
			numan_log.Warn(ctx).Err(errPurge).Dep(numan_log.DepRedis).TargetUserID(item.UserID).Msg("gdpr_replay_erasure_l1_purge_failed")
		}
	}

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		Int("completed_checked", out.FoundCompleted).
		Int("requeued_count", out.RequeuedCount).
		Bool("dry_run", out.DryRun).
		Msg("gdpr_dr_erasure_replay_executed")

	return out, nil
}
