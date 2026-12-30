package scheduler_service

import (
	"context"
	"fmt"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	repoPostgres "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

func registerCategoryDComplianceJobs(eng *Engine) {
	// 26. compliance_lcen_partitions_maintenance (DEEP_IDLE, GlobalSQL, 24h, SLA 72h)
	eng.Register(JobDefinition{
		Name:         "compliance_lcen_partitions_maintenance",
		Category:     "compliance",
		Description:  "Pre-creates future monthly compliance.lcen_activity_logs partitions (+3 months) and drops expired partitions per variables.LCENActivityLogRetention",
		MinRegime:    scheduler_models.RegimeDeepIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  24 * time.Hour,
		MaxStaleness: 72 * time.Hour,
		Essential:    true,
		Fn:           runComplianceLCENPartitionsMaintenance,
	})

	// 27. compliance_vault_expiration_purge (DEEP_IDLE, GlobalSQL, 24h, SLA 72h)
	eng.Register(JobDefinition{
		Name:         "compliance_vault_expiration_purge",
		Category:     "compliance",
		Description:  "Purges expired records from compliance.lcen_identity_vault, moderation_archive, vault_access_audit, stegano_bans (+ Redis SRem), and expired legal_holds (+ MinIO Legal Vault RemoveObjects batch)",
		MinRegime:    scheduler_models.RegimeDeepIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  24 * time.Hour,
		MaxStaleness: 72 * time.Hour,
		Essential:    true,
		Fn:           runComplianceVaultExpirationPurge,
	})

	// 28. compliance_orphan_conversations_purge (DEEP_IDLE, GlobalSQL, 24h, SLA 72h)
	eng.Register(JobDefinition{
		Name:         "compliance_orphan_conversations_purge",
		Category:     "compliance",
		Description:  "Hard-deletes orphan conversations with 0 active members older than variables.OrphanConversationRetention across L3/L2/L1 (and marks linked media for 2-phase S3 purge)",
		MinRegime:    scheduler_models.RegimeDeepIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  24 * time.Hour,
		MaxStaleness: 72 * time.Hour,
		Fn:           runComplianceOrphanConversationsPurge,
	})

	// 29. gdpr_account_erasure_saga (MODERATE, GlobalSQL, 5m, SLA 1h)
	eng.Register(JobDefinition{
		Name:         "gdpr_account_erasure_saga",
		Category:     "compliance",
		Description:  "Executes resumable, idempotent GDPR Art. 17 Account Erasure Sagas across LCEN Vault, MinIO, Messaging, PostgreSQL L3, MongoDB L2, and Redis L1",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  5 * time.Minute,
		MaxStaleness: 1 * time.Hour,
		Essential:    true,
		Fn:           runGDPRAccountErasureSaga,
	})
}

func runComplianceLCENPartitionsMaintenance(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	created, err := repoPostgres.FuncEnsureLCENLogPartitions(ctx, 3)
	if err != nil {
		return cp, false, err
	}

	nowMs := domain.NowMillis()
	cutoffMs := variables.CutoffMillis(nowMs, variables.LCENActivityLogRetention)
	limit := 5000
	if trickle {
		limit = 1000
	}

	removed, err := repoPostgres.FuncDropExpiredLCENLogPartitions(ctx, cutoffMs, limit)
	if err != nil {
		return cp, false, err
	}
	if removed > 0 {
		metrics.Default().RecordComplianceVaultExpiration("lcen_activity_logs", uint64(removed))
	}

	cp.ItemsDone += int64(created) + removed
	numan_log.Info(ctx).
		Job("compliance_lcen_partitions_maintenance").
		Dep(numan_log.DepPostgres).
		Int("partitions_created", created).
		Int64("expired_removed", removed).
		Int64("cutoff_ms", cutoffMs).
		Msg("compliance_lcen_partitions_maintained")
	return cp, true, nil
}

func runComplianceVaultExpirationPurge(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	nowMs := domain.NowMillis()
	limit := 1000
	if trickle {
		limit = 200
	}

	// 1. Purge 2 étapes du coffre d'identité LCEN (1 an métadonnées compte / 5 ans état civil)
	scrubbed, deletedCivil, err := repoPostgres.FuncPurgeExpiredLCENVault(ctx, nowMs, limit)
	if err != nil {
		return cp, false, err
	}
	if scrubbed+deletedCivil > 0 {
		metrics.Default().RecordComplianceVaultExpiration("lcen_identity_vault", uint64(scrubbed+deletedCivil))
	}
	cp.ItemsDone += scrubbed + deletedCivil

	if err := pauseIfTrickle(ctx, trickle); err != nil {
		return cp, false, err
	}

	// 2. Archivage probatoire des dossiers de modération clos > DSAModerationActiveRetention & purge des archives expirées
	activeCutoffMs := variables.CutoffMillis(nowMs, variables.DSAModerationActiveRetention)
	archiveTTLMs := variables.ModerationProbativeArchiveRetention.Milliseconds()
	if archiveTTLMs < 0 {
		archiveTTLMs = 0
	}
	archivedMod, purgedModArchive, err := repoPostgres.FuncArchiveAndPurgeModeration(ctx, activeCutoffMs, archiveTTLMs, nowMs, limit)
	if err != nil {
		return cp, false, err
	}
	if purgedModArchive > 0 {
		metrics.Default().RecordComplianceVaultExpiration("moderation_archive", uint64(purgedModArchive))
	}
	cp.ItemsDone += archivedMod + purgedModArchive

	if err := pauseIfTrickle(ctx, trickle); err != nil {
		return cp, false, err
	}

	// 3. Purge de la piste d'audit d'accès au coffre-fort (> VaultAccessAuditRetention)
	auditCutoffMs := variables.CutoffMillis(nowMs, variables.VaultAccessAuditRetention)
	purgedAudit, err := repoPostgres.FuncPurgeExpiredVaultAudit(ctx, auditCutoffMs, limit)
	if err != nil {
		return cp, false, err
	}
	if purgedAudit > 0 {
		metrics.Default().RecordComplianceVaultExpiration("vault_access_audit", uint64(purgedAudit))
	}
	cp.ItemsDone += purgedAudit

	if err := pauseIfTrickle(ctx, trickle); err != nil {
		return cp, false, err
	}

	// 4. Purge des bannissements stéganographiques expirés + SRem sur Redis SteganoBanlist ET BanEvasionIdentityBlacklist (NL-6)
	expiredSteganoBans, err := repoPostgres.FuncPurgeExpiredSteganoBans(ctx, nowMs, limit)
	if err != nil {
		return cp, false, err
	}
	if len(expiredSteganoBans) > 0 {
		metrics.Default().RecordComplianceVaultExpiration("stegano_bans", uint64(len(expiredSteganoBans)))
		if repoRedis.SteganoBanlist != nil && repoRedis.SteganoBanlist.IsReady() {
			members := make([]any, 0, len(expiredSteganoBans))
			for _, item := range expiredSteganoBans {
				members = append(members, fmt.Sprintf("%d", item.UserID))
			}
			if errRem := repoRedis.SteganoBanlist.SRem(ctx, "global", members...); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).Job("compliance_vault_expiration_purge").Count(len(members)).Msg("compliance_stegano_banlist_srem_failed")
			}
		}
		emailHashes := make([]string, 0, len(expiredSteganoBans))
		phoneHashes := make([]string, 0, len(expiredSteganoBans))
		for _, item := range expiredSteganoBans {
			if item.EmailHash != "" {
				emailHashes = append(emailHashes, item.EmailHash)
			}
			if item.PhoneHash != "" {
				phoneHashes = append(phoneHashes, item.PhoneHash)
			}
		}
		if errRemID := cache_service.RemoveBannedIdentityHashes(ctx, emailHashes, phoneHashes); errRemID != nil {
			numan_log.Warn(ctx).Err(errRemID).Dep(numan_log.DepRedis).Job("compliance_vault_expiration_purge").Msg("compliance_stegano_identity_blacklist_srem_failed")
		}
	}
	cp.ItemsDone += int64(len(expiredSteganoBans))

	// 4b. Purge RGPD des appareils bannis expirés (moderation.banned_devices + SRem Redis L1)
	if expiredDevices, errDev := repoPostgres.FuncPurgeExpiredBannedDevices(ctx, nowMs, limit); errDev != nil {
		numan_log.Warn(ctx).Err(errDev).Dep(numan_log.DepPostgres).Job("compliance_vault_expiration_purge").Msg("compliance_banned_devices_purge_failed")
	} else if len(expiredDevices) > 0 {
		if errRem := cache_service.RemoveBannedDeviceHashes(ctx, expiredDevices); errRem != nil {
			numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).Job("compliance_vault_expiration_purge").Count(len(expiredDevices)).Msg("compliance_banned_devices_srem_failed")
		}
		cp.ItemsDone += int64(len(expiredDevices))
	}

	// 4c. Purge RGPD des certifications bannies expirées (moderation.banned_certifications + SRem Redis L1)
	if expiredCerts, errCert := repoPostgres.FuncPurgeExpiredBannedCertifications(ctx, nowMs, limit); errCert != nil {
		numan_log.Warn(ctx).Err(errCert).Dep(numan_log.DepPostgres).Job("compliance_vault_expiration_purge").Msg("compliance_banned_certifications_purge_failed")
	} else if len(expiredCerts) > 0 {
		if errRem := cache_service.RemoveBannedCertificationHashes(ctx, expiredCerts); errRem != nil {
			numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).Job("compliance_vault_expiration_purge").Count(len(expiredCerts)).Msg("compliance_banned_certifications_srem_failed")
		}
		cp.ItemsDone += int64(len(expiredCerts))
	}

	if err := pauseIfTrickle(ctx, trickle); err != nil {
		return cp, false, err
	}

	// 5. Expiration des legal_holds + suppression en lot sur MinIO Legal Vault (ZÉRO ListObjects !)
	expiredHolds, err := repoPostgres.FuncExpireLegalHolds(ctx, nowMs, limit)
	if err != nil {
		return cp, false, err
	}
	if len(expiredHolds) > 0 {
		metrics.Default().RecordComplianceVaultExpiration("legal_holds", uint64(len(expiredHolds)))
		metrics.Default().AddActiveLegalHolds(-int64(len(expiredHolds)))
	}
	var vaultMediaPaths []string
	for _, h := range expiredHolds {
		vaultMediaPaths = append(vaultMediaPaths, h.VaultMediaPaths...)
	}
	var removedVaultFiles int
	if len(vaultMediaPaths) > 0 {
		succeeded, failed := media_service.RemoveFromLegalVaultBatch(ctx, vaultMediaPaths)
		removedVaultFiles = len(succeeded)
		if len(failed) > 0 {
			numan_log.Warn(ctx).Dep(numan_log.DepMinIO).Job("compliance_vault_expiration_purge").Int("failed_count", len(failed)).Msg("compliance_legal_vault_binary_purge_partial_failure")
		}
	}
	cp.ItemsDone += int64(len(expiredHolds))

	numan_log.Info(ctx).
		Job("compliance_vault_expiration_purge").
		Int64("lcen_vault_scrubbed", scrubbed).
		Int64("lcen_vault_deleted", deletedCivil).
		Int64("mod_archived", archivedMod).
		Int64("mod_archive_purged", purgedModArchive).
		Int64("vault_audit_purged", purgedAudit).
		Int("stegano_bans_purged", len(expiredSteganoBans)).
		Int("legal_holds_expired", len(expiredHolds)).
		Int("legal_vault_files_removed", removedVaultFiles).
		Msg("compliance_vault_expiration_purge_completed")

	return cp, true, nil
}

func runComplianceOrphanConversationsPurge(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	nowMs := domain.NowMillis()
	cutoffMs := variables.CutoffMillis(nowMs, variables.OrphanConversationRetention)
	limit := 500
	if trickle {
		limit = 100
	}

	purged, err := repoPostgres.FuncPurgeOrphanConversations(ctx, cutoffMs, limit)
	if err != nil {
		return cp, false, err
	}
	if len(purged) == 0 {
		return cp, true, nil
	}

	convIDs := make([]int64, 0, len(purged))
	var mediaIDs []int64
	for _, item := range purged {
		convIDs = append(convIDs, item.ConversationID)
		mediaIDs = append(mediaIDs, item.MediaIDs...)
	}
	metrics.Default().RecordHardDelete("conversation", "l3", "ok", uint64(len(convIDs)))

	// Purge L2 MongoDB (conversations, members, messages, media)
	if _, errMongo := repoMongo.FuncPurgeConversationsL2(ctx, convIDs, mediaIDs); errMongo != nil {
		metrics.Default().RecordHardDelete("conversation", "l2", "error", uint64(len(convIDs)))
		numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Job("compliance_orphan_conversations_purge").Count(len(convIDs)).Msg("compliance_orphan_conversations_l2_purge_failed")
	} else {
		metrics.Default().RecordHardDelete("conversation", "l2", "ok", uint64(len(convIDs)))
	}

	// Purge L1 Redis (cache conversation, membres, index messages, ledger)
	for _, cid := range convIDs {
		idStr := fmt.Sprintf("%d", cid)
		if repoRedis.Conversations != nil && repoRedis.Conversations.IsReady() {
			if errDel := repoRedis.Conversations.DeleteObject(ctx, idStr); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).ConversationID(cid).Msg("orphan_conversation_cache_evict_failed")
			}
		}
		if repoRedis.ConvMembers != nil && repoRedis.ConvMembers.IsReady() {
			if errDel := repoRedis.ConvMembers.DeleteObject(ctx, idStr); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).ConversationID(cid).Msg("orphan_conversation_members_cache_evict_failed")
			}
		}
		if repoRedis.ConvMeta != nil && repoRedis.ConvMeta.IsReady() {
			if errDel := repoRedis.ConvMeta.DeleteObject(ctx, idStr); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).ConversationID(cid).Msg("orphan_conversation_meta_cache_evict_failed")
			}
		}
		if repoRedis.MessagesIndex != nil && repoRedis.MessagesIndex.IsReady() {
			if errDel := repoRedis.MessagesIndex.DeleteObject(ctx, idStr); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).ConversationID(cid).Msg("orphan_conversation_messages_index_evict_failed")
			}
		}
		if repoRedis.ConvMessageLedger != nil && repoRedis.ConvMessageLedger.IsReady() {
			if errDel := repoRedis.ConvMessageLedger.DeleteObject(ctx, idStr); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).ConversationID(cid).Msg("orphan_conversation_ledger_evict_failed")
			}
		}
		if repoRedis.ConvWatermarks != nil && repoRedis.ConvWatermarks.IsReady() {
			if errDel := repoRedis.ConvWatermarks.DeleteObject(ctx, idStr); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).ConversationID(cid).Msg("orphan_conversation_watermarks_evict_failed")
			}
		}
	}
	for _, mid := range mediaIDs {
		if repoRedis.Media != nil && repoRedis.Media.IsReady() {
			if errDel := repoRedis.Media.DeleteObject(ctx, fmt.Sprintf("%d", mid)); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MediaID(mid).Msg("orphan_conversation_media_cache_evict_failed")
			}
		}
	}

	cp.ItemsDone += int64(len(convIDs))
	numan_log.Info(ctx).
		Job("orphan_conversations_purge").
		Int("orphan_conversations_purged", len(convIDs)).
		Int("media_marked_for_2phase_s3", len(mediaIDs)).
		Msg("orphan_conversations_purged")

	return cp, true, nil
}
