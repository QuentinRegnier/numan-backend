package postgres

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

func complianceDBError(msg string, err error) error {
	return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, msg, err)
}

// ExpiredLegalHoldItem holds the ID and frozen MinIO Legal Vault binary media paths of an expired legal hold.
type ExpiredLegalHoldItem struct {
	HoldID          int64
	VaultMediaPaths []string
}

// OrphanConversationPurgeItem holds a purged orphan conversation ID and the linked media IDs transitioned to -3.
type OrphanConversationPurgeItem struct {
	ConversationID int64
	MediaIDs       []int64
}

// CompletedErasureSummary represents a completed account erasure returned for backup replay.
type CompletedErasureSummary struct {
	RequestID   int64  `json:"request_id"`
	UserID      int64  `json:"user_id"`
	EmailSHA256 string `json:"email_sha256"`
	CompletedAt int64  `json:"completed_at"`
}

// FuncEnsureLCENLogPartitions creates monthly compliance.lcen_activity_logs_YYYY_MM partitions ahead of time.
func FuncEnsureLCENLogPartitions(ctx context.Context, monthsAhead int) (int, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var created int
	err := db.QueryRowContext(ctx, `SELECT compliance.func_ensure_lcen_log_partitions($1)`, monthsAhead).Scan(&created)
	if err != nil {
		return 0, complianceDBError("échec de création des partitions LCEN", err)
	}
	return created, nil
}

// FuncDropExpiredLCENLogPartitions drops expired monthly LCEN partitions and deletes bounded expired rows.
func FuncDropExpiredLCENLogPartitions(ctx context.Context, cutoffMs int64, limit int) (int64, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var removed int64
	err := db.QueryRowContext(ctx, `SELECT compliance.func_drop_expired_lcen_log_partitions($1, $2)`, cutoffMs, limit).Scan(&removed)
	if err != nil {
		return 0, complianceDBError("échec de purge des logs LCEN expirés", err)
	}
	return removed, nil
}

// FuncPurgeExpiredVaultAudit deletes expired rows from compliance.vault_access_audit.
func FuncPurgeExpiredVaultAudit(ctx context.Context, cutoffMs int64, limit int) (int64, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var deleted int64
	err := db.QueryRowContext(ctx, `SELECT compliance.func_purge_expired_vault_audit($1, $2)`, cutoffMs, limit).Scan(&deleted)
	if err != nil {
		return 0, complianceDBError("échec de purge de l'audit d'accès au coffre-fort", err)
	}
	return deleted, nil
}

// FuncPurgeExpiredLCENVault executes the 2-stage expiration purge (1y account_meta scrub, 5y civil_identity delete).
func FuncPurgeExpiredLCENVault(ctx context.Context, nowMs int64, limit int) (scrubbed int64, deleted int64, err error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, 0, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	err = db.QueryRowContext(
		ctx,
		`SELECT scrubbed_account_meta, deleted_civil_rows FROM compliance.func_purge_expired_lcen_vault($1, $2)`,
		nowMs, limit,
	).Scan(&scrubbed, &deleted)
	if err != nil {
		return 0, 0, complianceDBError("échec de purge du coffre d'identité LCEN", err)
	}
	return scrubbed, deleted, nil
}

// FuncArchiveAndPurgeModeration archives closed moderation tickets beyond active retention and purges expired archives.
func FuncArchiveAndPurgeModeration(ctx context.Context, activeCutoffMs, archiveTTLMs, nowMs int64, limit int) (archived int64, purged int64, err error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, 0, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	err = db.QueryRowContext(
		ctx,
		`SELECT archived_count, purged_archive_count FROM compliance.func_archive_and_purge_moderation($1, $2, $3, $4)`,
		activeCutoffMs, archiveTTLMs, nowMs, limit,
	).Scan(&archived, &purged)
	if err != nil {
		return 0, 0, complianceDBError("échec d'archivage/purge de modération", err)
	}
	return archived, purged, nil
}

// ExpiredSteganoBanItem représente un bannissement stéganographique expiré purgé (NL-6 : inclut email_hash/phone_hash pour SRem L1).
type ExpiredSteganoBanItem struct {
	UserID    int64
	EmailHash string
	PhoneHash string
}

// FuncPurgeExpiredSteganoBans deletes expired stegano bans and returns the affected user IDs and identity hashes for Redis SRem.
func FuncPurgeExpiredSteganoBans(ctx context.Context, nowMs int64, limit int) ([]ExpiredSteganoBanItem, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx, `SELECT user_id, email_hash, phone_hash FROM moderation.func_purge_expired_stegano_bans($1, $2)`, nowMs, limit)
	if err != nil {
		return nil, complianceDBError("échec de purge des bannissements stéganographiques expirés", err)
	}
	defer func() { _ = rows.Close() }()

	var items []ExpiredSteganoBanItem
	for rows.Next() {
		var item ExpiredSteganoBanItem
		if scanErr := rows.Scan(&item.UserID, &item.EmailHash, &item.PhoneHash); scanErr != nil {
			return nil, complianceDBError("erreur scan stegano_bans expirés", scanErr)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération stegano_bans expirés", err)
	}
	return items, nil
}

// FuncExpireLegalHolds marks expired legal holds as released and returns their MinIO Legal Vault media paths
// so Go can delete them via RemoveObjects in batches with ZERO ListObjects calls.
func FuncExpireLegalHolds(ctx context.Context, nowMs int64, limit int) ([]ExpiredLegalHoldItem, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx, `SELECT hold_id, vault_media_paths FROM moderation.func_expire_legal_holds($1, $2)`, nowMs, limit)
	if err != nil {
		return nil, complianceDBError("échec d'expiration des gels judiciaires", err)
	}
	defer func() { _ = rows.Close() }()

	var items []ExpiredLegalHoldItem
	for rows.Next() {
		var item ExpiredLegalHoldItem
		var paths pq.StringArray
		if scanErr := rows.Scan(&item.HoldID, &paths); scanErr != nil {
			return nil, complianceDBError("erreur scan legal_holds expirés", scanErr)
		}
		item.VaultMediaPaths = []string(paths)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération legal_holds expirés", err)
	}
	return items, nil
}

// FuncPurgeOrphanConversations hard-deletes conversations with 0 active members older than cutoffMs.
func FuncPurgeOrphanConversations(ctx context.Context, cutoffMs int64, limit int) ([]OrphanConversationPurgeItem, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx, `SELECT conversation_id, media_ids FROM messaging.func_purge_orphan_conversations($1, $2)`, cutoffMs, limit)
	if err != nil {
		return nil, complianceDBError("échec de purge des conversations orphelines", err)
	}
	defer func() { _ = rows.Close() }()

	var items []OrphanConversationPurgeItem
	for rows.Next() {
		var item OrphanConversationPurgeItem
		var mediaIDs pq.Int64Array
		if scanErr := rows.Scan(&item.ConversationID, &mediaIDs); scanErr != nil {
			return nil, complianceDBError("erreur scan conversations orphelines", scanErr)
		}
		item.MediaIDs = []int64(mediaIDs)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération conversations orphelines", err)
	}
	return items, nil
}

// FuncInsertVaultAccessAudit appends an immutable CNIL Délib. 2021-122 audit entry to compliance.vault_access_audit.
func FuncInsertVaultAccessAudit(ctx context.Context, audit compliance_models.VaultAccessAuditPayload) error {
	if err := audit.Validate(); err != nil {
		return err
	}
	db := pgInfra.WriteDB()
	if db == nil {
		return numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO compliance.vault_access_audit (id, actor_user_id, actor_ip, action, target_type, target_id, legal_basis_ref, created_at)
		 VALUES ($1, $2, $3::inet, $4, $5, $6, $7, $8)`,
		audit.ID, audit.ActorUserID, audit.ActorIP, audit.Action, audit.TargetType, audit.TargetID, audit.LegalBasisRef, audit.CreatedAt,
	)
	if err != nil {
		return complianceDBError("échec d'enregistrement de l'audit d'accès coffre-fort", err)
	}
	return nil
}

// FuncUpsertLCENIdentityVault stores or refreshes an encrypted civil identity + account metadata record in compliance.lcen_identity_vault.
func FuncUpsertLCENIdentityVault(ctx context.Context, rec compliance_models.LCENIdentityVaultRecord) error {
	if err := rec.Validate(); err != nil {
		return err
	}
	db := pgInfra.WriteDB()
	if db == nil {
		return numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO compliance.lcen_identity_vault
		 (user_id, email_sha256, civil_identity_enc, account_meta_enc, key_version, closed_at, account_expires_at, civil_expires_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (user_id) DO UPDATE SET
		   email_sha256       = EXCLUDED.email_sha256,
		   civil_identity_enc = COALESCE(EXCLUDED.civil_identity_enc, compliance.lcen_identity_vault.civil_identity_enc),
		   account_meta_enc   = COALESCE(EXCLUDED.account_meta_enc, compliance.lcen_identity_vault.account_meta_enc),
		   key_version        = EXCLUDED.key_version,
		   closed_at          = EXCLUDED.closed_at,
		   account_expires_at = EXCLUDED.account_expires_at,
		   civil_expires_at   = EXCLUDED.civil_expires_at`,
		rec.UserID, rec.EmailSHA256, rec.CivilIdentityEnc, rec.AccountMetaEnc,
		rec.KeyVersion, rec.ClosedAt, rec.AccountExpiresAt, rec.CivilExpiresAt, rec.CreatedAt,
	)
	if err != nil {
		return complianceDBError("échec d'archivage dans compliance.lcen_identity_vault", err)
	}
	return nil
}

// FuncGetLCENIdentityVault retrieves a sealed vault record by userID (or deterministic email_sha256 when userID == 0).
func FuncGetLCENIdentityVault(ctx context.Context, userID int64, emailSHA256 string) (*compliance_models.LCENIdentityVaultRecord, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var row *sql.Row
	if userID > 0 {
		row = db.QueryRowContext(ctx,
			`SELECT user_id, email_sha256, civil_identity_enc, account_meta_enc, key_version, closed_at, account_expires_at, civil_expires_at, created_at
			 FROM compliance.lcen_identity_vault WHERE user_id = $1`, userID)
	} else {
		row = db.QueryRowContext(ctx,
			`SELECT user_id, email_sha256, civil_identity_enc, account_meta_enc, key_version, closed_at, account_expires_at, civil_expires_at, created_at
			 FROM compliance.lcen_identity_vault WHERE email_sha256 = $1 ORDER BY closed_at DESC LIMIT 1`, emailSHA256)
	}
	var rec compliance_models.LCENIdentityVaultRecord
	if err := row.Scan(
		&rec.UserID, &rec.EmailSHA256, &rec.CivilIdentityEnc, &rec.AccountMetaEnc,
		&rec.KeyVersion, &rec.ClosedAt, &rec.AccountExpiresAt, &rec.CivilExpiresAt, &rec.CreatedAt,
	); err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, complianceDBError("échec de lecture compliance.lcen_identity_vault", err)
	}
	return &rec, nil
}

// FuncQueryLCENActivityLogs queries LCEN technical logs for judicial requisition export.
func FuncQueryLCENActivityLogs(ctx context.Context, userID int64, fromMs, toMs int64, limit int) ([]compliance_models.LCENActivityLogPayload, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 || limit > 10000 {
		limit = 2000
	}
	rows, err := db.QueryContext(ctx,
		`SELECT id, user_id, COALESCE(session_id, 0), host(ip_addr), source_port, action_type, entity_type, entity_id, COALESCE(user_agent_hash, ''), occurred_at
		 FROM compliance.lcen_activity_logs
		 WHERE user_id = $1 AND ($2 <= 0 OR occurred_at >= $2) AND ($3 <= 0 OR occurred_at <= $3)
		 ORDER BY occurred_at DESC
		 LIMIT $4`,
		userID, fromMs, toMs, limit,
	)
	if err != nil {
		return nil, complianceDBError("échec de lecture des logs LCEN", err)
	}
	defer func() { _ = rows.Close() }()

	var logs []compliance_models.LCENActivityLogPayload
	for rows.Next() {
		var l compliance_models.LCENActivityLogPayload
		if scanErr := rows.Scan(&l.ID, &l.UserID, &l.SessionID, &l.IPAddr, &l.SourcePort, &l.ActionType, &l.EntityType, &l.EntityID, &l.UserAgentHash, &l.OccurredAt); scanErr != nil {
			return nil, complianceDBError("erreur scan log LCEN", scanErr)
		}
		logs = append(logs, l)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération logs LCEN", err)
	}
	return logs, nil
}

// FuncListCompletedErasuresSince returns completed erasures since sinceMs for post-restore GDPR replay.
func FuncListCompletedErasuresSince(ctx context.Context, sinceMs int64) ([]CompletedErasureSummary, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx, `SELECT request_id, user_id, email_sha256, completed_at FROM compliance.func_list_completed_erasures_since($1)`, sinceMs)
	if err != nil {
		return nil, complianceDBError("échec de récupération des effacements complétés", err)
	}
	defer func() { _ = rows.Close() }()

	var out []CompletedErasureSummary
	for rows.Next() {
		var s CompletedErasureSummary
		if scanErr := rows.Scan(&s.RequestID, &s.UserID, &s.EmailSHA256, &s.CompletedAt); scanErr != nil {
			return nil, complianceDBError("erreur scan effacement complété", scanErr)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération effacements complétés", err)
	}
	return out, nil
}

// FuncCreateLegalHold inserts a polymorphic legal hold into moderation.legal_holds (text/JSON in PostgreSQL, binary media paths only).
func FuncCreateLegalHold(ctx context.Context, hold compliance_models.LegalHoldRecord) error {
	if err := hold.Validate(); err != nil {
		return err
	}
	db := pgInfra.WriteDB()
	if db == nil {
		return numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var postID any
	if hold.PostID > 0 {
		postID = hold.PostID
	}
	var expiresAt any
	if hold.ExpiresAt > 0 {
		expiresAt = hold.ExpiresAt
	}
	var snap any
	if len(hold.SnapshotJSON) > 0 {
		snap = string(hold.SnapshotJSON)
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO moderation.legal_holds
		 (id, target_type, target_id, post_id, reason, case_ref, created_by, snapshot_json, vault_media_paths, expires_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8::jsonb, $9, $10, $11)`,
		hold.ID, hold.TargetType, hold.TargetID, postID, hold.Reason, hold.CaseRef,
		hold.CreatedBy, snap, pq.Array(hold.VaultMediaPaths), expiresAt, hold.CreatedAt,
	)
	if err != nil {
		return complianceDBError("échec de création du gel judiciaire", err)
	}
	return nil
}

// FuncReleaseLegalHold releases an active legal hold by ID and returns its vault_media_paths for optional cleanup.
func FuncReleaseLegalHold(ctx context.Context, holdID int64, releasedAtMs int64) ([]string, bool, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return nil, false, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var paths pq.StringArray
	err := db.QueryRowContext(ctx,
		`UPDATE moderation.legal_holds
		 SET released_at = $2
		 WHERE id = $1 AND released_at IS NULL
		 RETURNING COALESCE(vault_media_paths, ARRAY[]::text[])`,
		holdID, releasedAtMs,
	).Scan(&paths)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, complianceDBError("échec de levée du gel judiciaire", err)
	}
	return []string(paths), true, nil
}

// FuncListActiveLegalHoldsForUser returns active legal holds targeting a user or their content.
func FuncListActiveLegalHoldsForUser(ctx context.Context, userID int64) ([]compliance_models.LegalHoldRecord, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx,
		`SELECT id, target_type, target_id, COALESCE(post_id, 0), reason, COALESCE(case_ref, ''), created_by,
		        COALESCE(snapshot_json, '{}'::jsonb), COALESCE(vault_media_paths, ARRAY[]::text[]),
		        COALESCE(expires_at, 0), COALESCE(released_at, 0), created_at
		 FROM moderation.legal_holds
		 WHERE released_at IS NULL
		   AND (
		     (target_type = 0 AND target_id IN (SELECT id FROM content.posts WHERE user_id = $1))
		     OR (target_type = 1 AND target_id = $1)
		     OR (target_type = 2 AND target_id IN (SELECT id FROM content.comments WHERE user_id = $1))
		     OR (target_type = 3 AND target_id IN (SELECT id FROM messaging.messages WHERE sender_id = $1))
		     OR (target_type = 4 AND target_id IN (SELECT id FROM content.media WHERE owner_id = $1))
		   )
		 ORDER BY created_at DESC`,
		userID,
	)
	if err != nil {
		return nil, complianceDBError("échec de lecture des gels judiciaires actifs", err)
	}
	defer func() { _ = rows.Close() }()

	var holds []compliance_models.LegalHoldRecord
	for rows.Next() {
		var h compliance_models.LegalHoldRecord
		var snapBytes []byte
		var paths pq.StringArray
		if scanErr := rows.Scan(
			&h.ID, &h.TargetType, &h.TargetID, &h.PostID, &h.Reason, &h.CaseRef, &h.CreatedBy,
			&snapBytes, &paths, &h.ExpiresAt, &h.ReleasedAt, &h.CreatedAt,
		); scanErr != nil {
			return nil, complianceDBError("erreur scan legal_hold", scanErr)
		}
		h.SnapshotJSON = json.RawMessage(snapBytes)
		h.VaultMediaPaths = []string(paths)
		holds = append(holds, h)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération legal_holds", err)
	}
	return holds, nil
}

// FuncListActiveLegalHoldsByTarget returns active legal holds targeting a specific polymorphic entity.
func FuncListActiveLegalHoldsByTarget(ctx context.Context, targetType int16, targetID int64) ([]compliance_models.LegalHoldRecord, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx,
		`SELECT id, target_type, target_id, COALESCE(post_id, 0), reason, COALESCE(case_ref, ''), created_by,
		        COALESCE(snapshot_json, '{}'::jsonb), COALESCE(vault_media_paths, ARRAY[]::text[]),
		        COALESCE(expires_at, 0), COALESCE(released_at, 0), created_at
		 FROM moderation.legal_holds
		 WHERE released_at IS NULL
		   AND target_type = $1
		   AND target_id = $2
		 ORDER BY created_at DESC`,
		targetType, targetID,
	)
	if err != nil {
		return nil, complianceDBError("échec de lecture des gels judiciaires actifs pour la cible", err)
	}
	defer func() { _ = rows.Close() }()

	var holds []compliance_models.LegalHoldRecord
	for rows.Next() {
		var h compliance_models.LegalHoldRecord
		var snapBytes []byte
		var paths pq.StringArray
		if scanErr := rows.Scan(
			&h.ID, &h.TargetType, &h.TargetID, &h.PostID, &h.Reason, &h.CaseRef, &h.CreatedBy,
			&snapBytes, &paths, &h.ExpiresAt, &h.ReleasedAt, &h.CreatedAt,
		); scanErr != nil {
			return nil, complianceDBError("erreur scan legal_hold cible", scanErr)
		}
		h.SnapshotJSON = json.RawMessage(snapBytes)
		h.VaultMediaPaths = []string(paths)
		holds = append(holds, h)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération legal_holds cible", err)
	}
	return holds, nil
}

// FuncFilterUnreferencedVaultPaths returns the subset of vault paths no longer referenced by any active legal hold.
func FuncFilterUnreferencedVaultPaths(ctx context.Context, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx,
		`SELECT p
		 FROM unnest($1::text[]) AS p
		 WHERE NOT EXISTS (
		   SELECT 1 FROM moderation.legal_holds lh
		   WHERE lh.released_at IS NULL
		     AND lh.vault_media_paths IS NOT NULL
		     AND p = ANY(lh.vault_media_paths)
		 )`,
		pq.Array(paths),
	)
	if err != nil {
		return nil, complianceDBError("échec de vérification des références actives du Legal Vault", err)
	}
	defer func() { _ = rows.Close() }()

	var unreferenced []string
	for rows.Next() {
		var p string
		if scanErr := rows.Scan(&p); scanErr != nil {
			return nil, complianceDBError("erreur scan chemin Legal Vault non référencé", scanErr)
		}
		unreferenced = append(unreferenced, p)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération chemins Legal Vault non référencés", err)
	}
	return unreferenced, nil
}
