package moderation_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// GeneratePHAROSPackageService builds a structured evidentiary bundle for PHAROS / DSA Art. 18 reporting
// (content snapshot from PostgreSQL, active legal holds, sealed binary media paths in minio-legal-vault,
// and author LCEN technical IP activity logs) while mandatorily recording a CNIL Délib. 2021-122 audit entry.
func GeneratePHAROSPackageService(
	ctx context.Context,
	adminID int64,
	input moderation_models.PHAROSPackageInput,
) (moderation_models.PHAROSPackageOutput, error) {
	if adminID <= 0 {
		return moderation_models.PHAROSPackageOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification administrateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return moderation_models.PHAROSPackageOutput{}, errVal
	}

	// 1. Mandatory audit trail (CNIL Délib. 2021-122) — fail-closed if audit cannot be written
	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminID,
		compliance_models.AuditActionPHAROSPackage,
		input.TargetType,
		input.TargetID,
		input.LegalBasisRef,
	); errAudit != nil {
		return moderation_models.PHAROSPackageOutput{}, errAudit
	}

	nowMs := domain.NowMillis()
	holds, errHolds := postgres.FuncListActiveLegalHoldsByTarget(ctx, input.TargetType, input.TargetID)
	if errHolds != nil {
		return moderation_models.PHAROSPackageOutput{}, errHolds
	}
	if holds == nil {
		holds = []compliance_models.LegalHoldRecord{}
	}

	// Collect vault media paths and latest snapshot from active holds (falling back to live entity load if no hold exists)
	var contentSnapshot []byte
	seenVault := make(map[string]struct{})
	vaultPaths := make([]string, 0)
	for _, h := range holds {
		if len(contentSnapshot) == 0 && len(h.SnapshotJSON) > 0 && string(h.SnapshotJSON) != "{}" {
			contentSnapshot = h.SnapshotJSON
		}
		for _, p := range h.VaultMediaPaths {
			if _, ok := seenVault[p]; !ok && p != "" {
				seenVault[p] = struct{}{}
				vaultPaths = append(vaultPaths, p)
			}
		}
	}

	authorUserID := input.AuthorUserID
	if len(contentSnapshot) == 0 || authorUserID == 0 {
		liveReportTarget := legalHoldTargetToReportTarget(input.TargetType)
		if liveReportTarget >= 0 {
			snap := loadTargetForTakedown(ctx, liveReportTarget, input.TargetID)
			if len(contentSnapshot) == 0 {
				contentSnapshot = snap.SnapshotJSON
			}
			if authorUserID == 0 {
				authorUserID = snap.AuthorUserID
			}
		}
	}

	logsLimit := input.LogsLimit
	if logsLimit <= 0 {
		logsLimit = 500
	}
	var lcenLogs []compliance_models.LCENActivityLogPayload
	if authorUserID > 0 {
		logs, errLogs := postgres.FuncQueryLCENActivityLogs(ctx, authorUserID, 0, 0, logsLimit)
		if errLogs != nil {
			return moderation_models.PHAROSPackageOutput{}, errLogs
		}
		lcenLogs = logs
	}
	if lcenLogs == nil {
		lcenLogs = []compliance_models.LCENActivityLogPayload{}
	}

	out := moderation_models.PHAROSPackageOutput{
		PackageID:        pkg.SafeGenerateID(),
		GeneratedAt:      nowMs,
		LegalBasisRef:    input.LegalBasisRef,
		TargetType:       input.TargetType,
		TargetID:         input.TargetID,
		AuthorUserID:     authorUserID,
		ContentSnapshot:  contentSnapshot,
		ActiveLegalHolds: holds,
		VaultMediaPaths:  vaultPaths,
		LCENActivityLogs: lcenLogs,
	}

	numan_log.Info(ctx).
		Int64(numan_log.LogKeyUserID, adminID).
		Int("target_type", int(input.TargetType)).
		Int64("target_id", input.TargetID).
		Int("legal_holds_count", len(holds)).
		Int("lcen_logs_count", len(lcenLogs)).
		Msg("Bundle probatoire PHAROS / DSA Art. 18 généré avec audit")

	return out, nil
}

// CreateLegalHoldService places an explicit judicial/compliance legal hold on a polymorphic entity,
// optionally sealing associated binary media into `minio-legal-vault` and recording a mandatory audit entry.
func CreateLegalHoldService(
	ctx context.Context,
	adminID int64,
	input moderation_models.CreateLegalHoldInput,
) (moderation_models.CreateLegalHoldOutput, error) {
	if adminID <= 0 {
		return moderation_models.CreateLegalHoldOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification administrateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return moderation_models.CreateLegalHoldOutput{}, errVal
	}

	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminID,
		compliance_models.AuditActionCreateLegalHold,
		input.TargetType,
		input.TargetID,
		input.CaseRef,
	); errAudit != nil {
		return moderation_models.CreateLegalHoldOutput{}, errAudit
	}

	nowMs := domain.NowMillis()
	holdID := pkg.SafeGenerateID()

	expiresAt := input.ExpiresAt
	if expiresAt == 0 {
		if variables.IllicitContentVaultRetention > 0 {
			expiresAt = nowMs + variables.IllicitContentVaultRetention.Milliseconds()
		} else {
			expiresAt = nowMs
		}
	}

	snapJSON := input.SnapshotJSON
	mediaIDs := append([]int64(nil), input.CaptureMediaIDs...)
	liveReportTarget := legalHoldTargetToReportTarget(input.TargetType)
	var preloadedMedia *loadedTargetSnapshot
	if (len(snapJSON) == 0 || len(mediaIDs) == 0) && liveReportTarget >= 0 {
		loaded := loadTargetForTakedown(ctx, liveReportTarget, input.TargetID)
		preloadedMedia = &loaded
		if len(snapJSON) == 0 {
			snapJSON = loaded.SnapshotJSON
		}
		if len(mediaIDs) == 0 {
			mediaIDs = append(mediaIDs, loaded.MediaIDs...)
		}
	}

	var preloadedMedPtr *media_models.MediaPayload
	if preloadedMedia != nil {
		preloadedMedPtr = preloadedMedia.Media
	}
	vaultPaths := sealMediaListToLegalVault(ctx, mediaIDs, preloadedMedPtr, "holds", holdID)

	var postID int64
	if input.TargetType == compliance_models.LegalHoldTargetPost {
		postID = input.TargetID
	}

	rec := compliance_models.LegalHoldRecord{
		ID:              holdID,
		TargetType:      input.TargetType,
		TargetID:        input.TargetID,
		PostID:          postID,
		Reason:          input.Reason,
		CaseRef:         input.CaseRef,
		CreatedBy:       adminID,
		SnapshotJSON:    snapJSON,
		VaultMediaPaths: vaultPaths,
		ExpiresAt:       expiresAt,
		CreatedAt:       nowMs,
	}
	if errCreate := postgres.FuncCreateLegalHold(ctx, rec); errCreate != nil {
		return moderation_models.CreateLegalHoldOutput{}, errCreate
	}
	metrics.Default().AddActiveLegalHolds(1)

	numan_log.Info(ctx).
		Int64(numan_log.LogKeyUserID, adminID).
		Int64("hold_id", holdID).
		Int("target_type", int(input.TargetType)).
		Int64("target_id", input.TargetID).
		Int("vault_media_count", len(vaultPaths)).
		Msg("Gel judiciaire (Legal Hold) posé avec succès")

	return moderation_models.CreateLegalHoldOutput{
		HoldID:          holdID,
		TargetType:      input.TargetType,
		TargetID:        input.TargetID,
		CaseRef:         input.CaseRef,
		VaultMediaPaths: vaultPaths,
		ExpiresAt:       expiresAt,
		CreatedAt:       nowMs,
	}, nil
}

// ReleaseLegalHoldService lifts an active legal hold with mandatory audit logging and optional safe
// binary media purge from `minio-legal-vault` (only for paths no longer referenced by any other active hold).
func ReleaseLegalHoldService(
	ctx context.Context,
	adminID int64,
	input moderation_models.ReleaseLegalHoldInput,
) (moderation_models.ReleaseLegalHoldOutput, error) {
	if adminID <= 0 {
		return moderation_models.ReleaseLegalHoldOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification administrateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return moderation_models.ReleaseLegalHoldOutput{}, errVal
	}

	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminID,
		compliance_models.AuditActionReleaseLegalHold,
		compliance_models.LCENEntityLegalHold,
		input.HoldID,
		input.LegalBasisRef,
	); errAudit != nil {
		return moderation_models.ReleaseLegalHoldOutput{}, errAudit
	}

	nowMs := domain.NowMillis()
	vaultPaths, released, errRel := postgres.FuncReleaseLegalHold(ctx, input.HoldID, nowMs)
	if errRel != nil {
		return moderation_models.ReleaseLegalHoldOutput{}, errRel
	}
	if !released {
		return moderation_models.ReleaseLegalHoldOutput{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Gel judiciaire introuvable ou déjà levé.",
			nil,
		)
	}
	metrics.Default().AddActiveLegalHolds(-1)

	var purgedPaths []string
	if input.PurgeVaultMedia && len(vaultPaths) > 0 {
		unreferenced, errCheck := postgres.FuncFilterUnreferencedVaultPaths(ctx, vaultPaths)
		if errCheck != nil {
			numan_log.Warn(ctx).Err(errCheck).Int64("hold_id", input.HoldID).Msg("Legal Hold levé mais échec vérification références Legal Vault")
		} else if len(unreferenced) > 0 {
			deleted, failed := media_service.RemoveFromLegalVaultBatch(ctx, unreferenced)
			purgedPaths = deleted
			if len(failed) > 0 {
				numan_log.Warn(ctx).Int64("hold_id", input.HoldID).Int("failed_count", len(failed)).Msg("Purge partielle des binaires minio-legal-vault lors de la levée du gel")
			}
		}
	}

	numan_log.Info(ctx).
		Int64(numan_log.LogKeyUserID, adminID).
		Int64("hold_id", input.HoldID).
		Int("purged_vault_paths", len(purgedPaths)).
		Msg("Gel judiciaire levé avec succès")

	return moderation_models.ReleaseLegalHoldOutput{
		HoldID:           input.HoldID,
		ReleasedAt:       nowMs,
		PurgedVaultPaths: purgedPaths,
	}, nil
}

func legalHoldTargetToReportTarget(t int16) int {
	switch t {
	case compliance_models.LegalHoldTargetPost:
		return variables.ReportTargetPost
	case compliance_models.LegalHoldTargetComment:
		return variables.ReportTargetComment
	case compliance_models.LegalHoldTargetMessage:
		return variables.ReportTargetMessage
	case compliance_models.LegalHoldTargetMedia:
		return variables.ReportTargetMedia
	case compliance_models.LegalHoldTargetPOI:
		return variables.ReportTargetPOI
	case compliance_models.LegalHoldTargetPOIReview:
		return variables.ReportTargetPOIReview
	default:
		return -1
	}
}
