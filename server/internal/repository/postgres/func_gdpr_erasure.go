package postgres

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// UserMediaErasureItem represents one media row belonging to a user eligible for S3 + SQL erasure.
type UserMediaErasureItem struct {
	ID          int64
	BlobID      int64
	StoragePath string
}

// MessagingErasureResult summarizes messaging ownership transfers and dissociations during account erasure.
type MessagingErasureResult struct {
	OwnershipsTransferred int64
	MessagesDissociated   int64
	MembersDeleted        int64
	AffectedConvIDs       []int64
}

// FuncCreateErasureRequest inserts a new account erasure request into compliance.erasure_requests.
func FuncCreateErasureRequest(ctx context.Context, rec compliance_models.ErasureRequestRecord) error {
	if err := rec.Validate(); err != nil {
		return err
	}
	db := pgInfra.WriteDB()
	if db == nil {
		return numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	prog := "{}"
	if len(rec.ProgressJSON) > 0 {
		prog = string(rec.ProgressJSON)
	}
	rep := "{}"
	if len(rec.ReportJSON) > 0 {
		rep = string(rec.ReportJSON)
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO compliance.erasure_requests
		 (id, user_id, email_sha256, request_type, state, grace_until_ms, requested_by, reason, progress_json, report_json, last_error, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9::jsonb, $10::jsonb, NULLIF($11, ''), $12, $13)`,
		rec.ID, rec.UserID, rec.EmailSHA256, rec.RequestType, rec.State, rec.GraceUntilMs,
		rec.RequestedBy, rec.Reason, prog, rep, rec.LastError, rec.CreatedAt, rec.UpdatedAt,
	)
	if err != nil {
		if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
			return numan_error.NewConflict(numan_error.CodeErasureAlreadyPending, "Une demande de suppression est déjà en cours pour ce compte.", err)
		}
		if strings.Contains(err.Error(), "duplicate key") || strings.Contains(err.Error(), "unique") {
			return numan_error.NewConflict(numan_error.CodeErasureAlreadyPending, "Une demande de suppression est déjà en cours pour ce compte.", err)
		}
		return complianceDBError("échec de création de la demande d'effacement RGPD", err)
	}
	return nil
}

// FuncGetLatestErasureRequestByUser returns the most recent erasure request for a user (or nil if none).
func FuncGetLatestErasureRequestByUser(ctx context.Context, userID int64) (*compliance_models.ErasureRequestRecord, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var r compliance_models.ErasureRequestRecord
	var progBytes, repBytes []byte
	err := db.QueryRowContext(ctx,
		`SELECT id, user_id, email_sha256, request_type, state, grace_until_ms, requested_by,
		        COALESCE(reason, ''), COALESCE(progress_json, '{}'::jsonb), COALESCE(report_json, '{}'::jsonb),
		        COALESCE(last_error, ''), created_at, updated_at, COALESCE(completed_at, 0)
		 FROM compliance.erasure_requests
		 WHERE user_id = $1
		 ORDER BY created_at DESC
		 LIMIT 1`,
		userID,
	).Scan(
		&r.ID, &r.UserID, &r.EmailSHA256, &r.RequestType, &r.State, &r.GraceUntilMs, &r.RequestedBy,
		&r.Reason, &progBytes, &repBytes, &r.LastError, &r.CreatedAt, &r.UpdatedAt, &r.CompletedAt,
	)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, complianceDBError("échec de lecture de la demande d'effacement RGPD", err)
	}
	r.ProgressJSON = json.RawMessage(progBytes)
	r.ReportJSON = json.RawMessage(repBytes)
	return &r, nil
}

// FuncCancelErasureRequestInGrace atomically cancels an erasure request only if still within its grace window.
func FuncCancelErasureRequestInGrace(ctx context.Context, userID int64, nowMs int64) (*compliance_models.ErasureRequestRecord, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var r compliance_models.ErasureRequestRecord
	var progBytes, repBytes []byte
	err := db.QueryRowContext(ctx,
		`UPDATE compliance.erasure_requests
		 SET state = 'CANCELED', updated_at = $2
		 WHERE id = (
		   SELECT id FROM compliance.erasure_requests
		   WHERE user_id = $1
		     AND state IN ('GRACE_PERIOD', 'REQUESTED')
		     AND grace_until_ms > $2
		   ORDER BY created_at DESC
		   LIMIT 1
		 )
		 RETURNING id, user_id, email_sha256, request_type, state, grace_until_ms, requested_by,
		           COALESCE(reason, ''), COALESCE(progress_json, '{}'::jsonb), COALESCE(report_json, '{}'::jsonb),
		           COALESCE(last_error, ''), created_at, updated_at, COALESCE(completed_at, 0)`,
		userID, nowMs,
	).Scan(
		&r.ID, &r.UserID, &r.EmailSHA256, &r.RequestType, &r.State, &r.GraceUntilMs, &r.RequestedBy,
		&r.Reason, &progBytes, &repBytes, &r.LastError, &r.CreatedAt, &r.UpdatedAt, &r.CompletedAt,
	)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, complianceDBError("échec d'annulation de la demande d'effacement RGPD", err)
	}
	r.ProgressJSON = json.RawMessage(progBytes)
	r.ReportJSON = json.RawMessage(repBytes)
	return &r, nil
}

// FuncListDueErasureRequests fetches active/in-progress erasure requests whose grace period has elapsed.
func FuncListDueErasureRequests(ctx context.Context, nowMs int64, limit int) ([]compliance_models.ErasureRequestRecord, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := db.QueryContext(ctx,
		`SELECT id, user_id, email_sha256, request_type, state, grace_until_ms, requested_by,
		        COALESCE(reason, ''), COALESCE(progress_json, '{}'::jsonb), COALESCE(report_json, '{}'::jsonb),
		        COALESCE(last_error, ''), created_at, updated_at, COALESCE(completed_at, 0)
		 FROM compliance.erasure_requests
		 WHERE state NOT IN ('COMPLETED', 'CANCELED')
		   AND grace_until_ms <= $1
		 ORDER BY updated_at ASC
		 LIMIT $2`,
		nowMs, limit,
	)
	if err != nil {
		return nil, complianceDBError("échec de récupération des demandes d'effacement échues", err)
	}
	defer rows.Close()

	var out []compliance_models.ErasureRequestRecord
	for rows.Next() {
		var r compliance_models.ErasureRequestRecord
		var progBytes, repBytes []byte
		if scanErr := rows.Scan(
			&r.ID, &r.UserID, &r.EmailSHA256, &r.RequestType, &r.State, &r.GraceUntilMs, &r.RequestedBy,
			&r.Reason, &progBytes, &repBytes, &r.LastError, &r.CreatedAt, &r.UpdatedAt, &r.CompletedAt,
		); scanErr != nil {
			return nil, complianceDBError("erreur scan erasure_request", scanErr)
		}
		r.ProgressJSON = json.RawMessage(progBytes)
		r.ReportJSON = json.RawMessage(repBytes)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération erasure_requests", err)
	}
	return out, nil
}

// FuncUpdateErasureRequestState checkpoints the Saga state machine cleanly in PostgreSQL.
func FuncUpdateErasureRequestState(
	ctx context.Context,
	requestID int64,
	state string,
	progressJSON json.RawMessage,
	reportJSON json.RawMessage,
	lastError string,
	nowMs int64,
	completedAt int64,
) error {
	db := pgInfra.WriteDB()
	if db == nil {
		return numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	prog := "{}"
	if len(progressJSON) > 0 {
		prog = string(progressJSON)
	}
	rep := "{}"
	if len(reportJSON) > 0 {
		rep = string(reportJSON)
	}
	var comp any
	if completedAt > 0 {
		comp = completedAt
	}
	_, err := db.ExecContext(ctx,
		`UPDATE compliance.erasure_requests
		 SET state = $2,
		     progress_json = $3::jsonb,
		     report_json = $4::jsonb,
		     last_error = NULLIF($5, ''),
		     updated_at = $6,
		     completed_at = COALESCE($7, completed_at)
		 WHERE id = $1`,
		requestID, state, prog, rep, lastError, nowMs, comp,
	)
	if err != nil {
		return complianceDBError("échec de mise à jour de l'état de la Saga d'effacement", err)
	}
	return nil
}

// FuncSetUserDeactivated toggles auth.users.desactivated atomically in PostgreSQL L3.
func FuncSetUserDeactivated(ctx context.Context, userID int64, deactivated bool, nowMs int64) error {
	db := pgInfra.WriteDB()
	if db == nil {
		return numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	_, err := db.ExecContext(ctx,
		`UPDATE auth.users SET desactivated = $2, updated_at = $3 WHERE id = $1`,
		userID, deactivated, nowMs,
	)
	if err != nil {
		return complianceDBError("échec de mise à jour de l'état desactivated utilisateur", err)
	}
	return nil
}

// FuncDeleteAllUserSessionsPG deletes all auth.sessions rows for a user (including Firebase installation tokens, GDPR Art. 19).
func FuncDeleteAllUserSessionsPG(ctx context.Context, userID int64) (int64, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	res, err := db.ExecContext(ctx, `DELETE FROM auth.sessions WHERE user_id = $1`, userID)
	if err != nil {
		return 0, complianceDBError("échec de révocation des sessions utilisateur en PostgreSQL", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// FuncCheckUserExistsPG checks whether a user row still exists in auth.users (used by post-backup replay).
func FuncCheckUserExistsPG(ctx context.Context, userID int64) (bool, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return false, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth.users WHERE id = $1)`, userID).Scan(&exists); err != nil {
		return false, complianceDBError("échec de vérification d'existence utilisateur", err)
	}
	return exists, nil
}

// FuncCheckUsersExistPG checks in a single SQL query which user IDs still exist in auth.users.
func FuncCheckUsersExistPG(ctx context.Context, userIDs []int64) (map[int64]bool, error) {
	existing := make(map[int64]bool, len(userIDs))
	if len(userIDs) == 0 {
		return existing, nil
	}
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM auth.users WHERE id = ANY($1)`, pq.Array(userIDs))
	if err != nil {
		return nil, complianceDBError("échec de vérification par lot d'existence utilisateurs", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if errScan := rows.Scan(&id); errScan != nil {
			return nil, complianceDBError("échec de lecture d'existence utilisateurs", errScan)
		}
		existing[id] = true
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, complianceDBError("échec d'itération d'existence utilisateurs", errRows)
	}
	return existing, nil
}

// FuncListUserMediaForErasure returns a bounded batch of user media eligible for physical S3 + SQL deletion.
// Excludes:
//   - Media referenced by active public articles (content.articles)
//   - Media under an active judicial legal_hold
//   - When purgeDMMedia == false, media attached to DM messages in conversations with other active members
func FuncListUserMediaForErasure(ctx context.Context, userID int64, purgeDMMedia bool, limit int) ([]UserMediaErasureItem, error) {
	db := pgInfra.ReadDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 || limit > 1000 {
		limit = 250
	}
	rows, err := db.QueryContext(ctx,
		`SELECT m.id, COALESCE(m.blob_id, 0), COALESCE(m.storage_path, '')
		 FROM content.media m
		 WHERE m.owner_id = $1
		   AND NOT EXISTS (
		     SELECT 1 FROM moderation.legal_holds lh
		     WHERE lh.released_at IS NULL AND lh.target_type = 4 AND lh.target_id = m.id
		   )
		   AND NOT EXISTS (
		     SELECT 1 FROM content.articles a
		     WHERE a.is_active = TRUE AND m.storage_path IS NOT NULL AND a.body LIKE '%' || m.storage_path || '%'
		   )
		   AND ($2 = TRUE OR NOT EXISTS (
		     SELECT 1 FROM messaging.messages msg
		     JOIN messaging.members mb ON mb.conversation_id = msg.conversation_id AND mb.user_id <> $1
		     WHERE msg.sender_id = $1
		       AND msg.attachments IS NOT NULL
		       AND msg.attachments::text LIKE '%' || m.id::text || '%'
		   ))
		 ORDER BY m.id ASC
		 LIMIT $3`,
		userID, purgeDMMedia, limit,
	)
	if err != nil {
		return nil, complianceDBError("échec de listage des médias utilisateur pour effacement RGPD", err)
	}
	defer rows.Close()

	var items []UserMediaErasureItem
	for rows.Next() {
		var it UserMediaErasureItem
		if scanErr := rows.Scan(&it.ID, &it.BlobID, &it.StoragePath); scanErr != nil {
			return nil, complianceDBError("erreur scan média utilisateur RGPD", scanErr)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, complianceDBError("erreur itération médias utilisateur RGPD", err)
	}
	return items, nil
}

// FuncConfirmUserMediaDeletedPG physically deletes confirmed-purged media rows from PostgreSQL content.media.
func FuncConfirmUserMediaDeletedPG(ctx context.Context, mediaIDs []int64) (int64, error) {
	if len(mediaIDs) == 0 {
		return 0, nil
	}
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	res, err := db.ExecContext(ctx, `DELETE FROM content.media WHERE id = ANY($1)`, pq.Array(mediaIDs))
	if err != nil {
		return 0, complianceDBError("échec de confirmation suppression content.media RGPD", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// FuncProcessUserMessagingErasurePG executes Phase 6.2 Step 3 in PostgreSQL:
// 1) Auto-transfers group/community ownership (role=2) to the highest-role/oldest remaining active member.
// 2) Dissociates sent messages (sender_id = 0) and optionally scrubs purged DM media attachments.
// 3) Deletes user's message_reactions and members rows.
func FuncProcessUserMessagingErasurePG(ctx context.Context, userID int64, purgeDMMedia bool, nowMs int64) (MessagingErasureResult, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return MessagingErasureResult{}, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}

	var result MessagingErasureResult

	// 1. Collect affected conversation IDs
	rowsConv, errConv := db.QueryContext(ctx, `SELECT conversation_id FROM messaging.members WHERE user_id = $1`, userID)
	if errConv != nil {
		return result, complianceDBError("échec de listage des conversations de l'utilisateur", errConv)
	}
	for rowsConv.Next() {
		var cid int64
		if scanErr := rowsConv.Scan(&cid); scanErr == nil && cid > 0 {
			result.AffectedConvIDs = append(result.AffectedConvIDs, cid)
		}
	}
	_ = rowsConv.Close()

	// 2. Auto-transfer ownership (role = 2) for groups/communities where user is owner and another member exists
	resTransfer, errTransfer := db.ExecContext(ctx,
		`WITH owned_convs AS (
		   SELECT conversation_id FROM messaging.members WHERE user_id = $1 AND role = 2
		 ),
		 successors AS (
		   SELECT DISTINCT ON (m.conversation_id) m.id
		   FROM messaging.members m
		   JOIN owned_convs oc ON oc.conversation_id = m.conversation_id
		   WHERE m.user_id <> $1
		   ORDER BY m.conversation_id, m.role DESC, m.joined_at ASC
		 )
		 UPDATE messaging.members
		 SET role = 2
		 WHERE id IN (SELECT id FROM successors)`,
		userID,
	)
	if errTransfer != nil {
		return result, complianceDBError("échec du transfert automatique de propriété des conversations", errTransfer)
	}
	result.OwnershipsTransferred, _ = resTransfer.RowsAffected()

	// 3. Dissociate sent messages (sender_id = 0) to protect third-party conversation history
	var resMsg sql.Result
	var errMsg error
	if purgeDMMedia {
		resMsg, errMsg = db.ExecContext(ctx,
			`UPDATE messaging.messages
			 SET sender_id = 0,
			     attachments = CASE
			       WHEN attachments IS NOT NULL AND attachments::text <> '{}' THEN '{"media_unavailable":true,"placeholder":"[media_unavailable]"}'::jsonb
			       ELSE attachments
			     END,
			     updated_at = $2
			 WHERE sender_id = $1`,
			userID, nowMs,
		)
	} else {
		resMsg, errMsg = db.ExecContext(ctx,
			`UPDATE messaging.messages
			 SET sender_id = 0, updated_at = $2
			 WHERE sender_id = $1`,
			userID, nowMs,
		)
	}
	if errMsg != nil {
		return result, complianceDBError("échec de dissociation des messages de l'utilisateur", errMsg)
	}
	result.MessagesDissociated, _ = resMsg.RowsAffected()

	// 4. Delete user's reactions & memberships
	if _, errReact := db.ExecContext(ctx, `DELETE FROM messaging.message_reactions WHERE user_id = $1`, userID); errReact != nil {
		return result, complianceDBError("échec de suppression des réactions de l'utilisateur", errReact)
	}
	resMem, errMem := db.ExecContext(ctx, `DELETE FROM messaging.members WHERE user_id = $1`, userID)
	if errMem != nil {
		return result, complianceDBError("échec de suppression des appartenances conversations de l'utilisateur", errMem)
	}
	result.MembersDeleted, _ = resMem.RowsAffected()

	return result, nil
}

// FuncPurgeUserL3DataChunked removes all remaining user-owned L3 PostgreSQL rows in bounded chunks
// (avoiding long table locks) and deletes the auth.users row once child chunks are drained.
func FuncPurgeUserL3DataChunked(ctx context.Context, userID int64, batchSize int, deleteSteganoBan bool) (deletedRows int64, postIDs []int64, done bool, err error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return 0, nil, false, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}
	if batchSize <= 0 || batchSize > 5000 {
		batchSize = 500
	}

	// Capture user post IDs before deletion so L1 MOST/LSH caches can be evicted
	rowsPosts, errP := db.QueryContext(ctx, `SELECT id FROM content.posts WHERE user_id = $1 LIMIT $2`, userID, batchSize)
	if errP == nil {
		for rowsPosts.Next() {
			var pid int64
			if rowsPosts.Scan(&pid) == nil && pid > 0 {
				postIDs = append(postIDs, pid)
			}
		}
		_ = rowsPosts.Close()
	}

	chunkQueries := []struct {
		name string
		sql  string
	}{
		{"relations", `DELETE FROM auth.relations WHERE ctid IN (SELECT ctid FROM auth.relations WHERE primary_id = $1 OR secondary_id = $1 LIMIT $2)`},
		{"likes", `DELETE FROM content.likes WHERE ctid IN (SELECT ctid FROM content.likes WHERE user_id = $1 LIMIT $2)`},
		{"saved", `DELETE FROM content.saved WHERE ctid IN (SELECT ctid FROM content.saved WHERE user_id = $1 LIMIT $2)`},
		{"reposts", `DELETE FROM content.reposts WHERE ctid IN (SELECT ctid FROM content.reposts WHERE user_id = $1 LIMIT $2)`},
		{"poi_reviews", `DELETE FROM content.poi_reviews WHERE ctid IN (SELECT ctid FROM content.poi_reviews WHERE user_id = $1 LIMIT $2)`},
		{"comments", `DELETE FROM content.comments WHERE ctid IN (SELECT ctid FROM content.comments WHERE user_id = $1 LIMIT $2)`},
		{"posts", `DELETE FROM content.posts WHERE id IN (SELECT id FROM content.posts WHERE user_id = $1 LIMIT $2)`},
		{"notifications", `DELETE FROM activity.notifications WHERE ctid IN (SELECT ctid FROM activity.notifications WHERE user_id = $1 OR actor_id = $1 LIMIT $2)`},
	}

	moreRemaining := false
	for _, q := range chunkQueries {
		res, execErr := db.ExecContext(ctx, q.sql, userID, batchSize)
		if execErr != nil {
			return deletedRows, postIDs, false, complianceDBError("échec de purge L3 chunkée ("+q.name+")", execErr)
		}
		n, _ := res.RowsAffected()
		deletedRows += n
		if n >= int64(batchSize) {
			moreRemaining = true
		}
	}

	if moreRemaining {
		return deletedRows, postIDs, false, nil
	}

	// Final direct tables + anti-ban-evasion decoupling + auth.users
	// For moderation.banned_devices and moderation.banned_certifications (user_id bigint NOT NULL, no FK):
	// expired entries are physically deleted, while still-active bans are decoupled (user_id = 0)
	// under RGPD Art. 17 §3.e so hashed anti-evasion blocklists remain enforceable without linking to the erased account.
	directQueries := []string{
		`DELETE FROM auth.sessions WHERE user_id = $1`,
		`DELETE FROM auth.user_passkeys WHERE user_id = $1`,
		`DELETE FROM auth.user_settings WHERE user_id = $1`,
		`DELETE FROM moderation.banned_devices WHERE user_id = $1 AND expires_at IS NOT NULL AND expires_at <= util.now_ms()`,
		`UPDATE moderation.banned_devices SET user_id = 0 WHERE user_id = $1`,
		`DELETE FROM moderation.banned_certifications WHERE user_id = $1 AND expires_at IS NOT NULL AND expires_at <= util.now_ms()`,
		`UPDATE moderation.banned_certifications SET user_id = 0 WHERE user_id = $1`,
	}
	if deleteSteganoBan {
		directQueries = append(directQueries, `DELETE FROM moderation.stegano_bans WHERE user_id = $1`)
	}
	directQueries = append(directQueries, `DELETE FROM auth.users WHERE id = $1`)

	for _, q := range directQueries {
		res, execErr := db.ExecContext(ctx, q, userID)
		if execErr != nil {
			return deletedRows, postIDs, false, complianceDBError("échec de purge finale L3 utilisateur", execErr)
		}
		n, _ := res.RowsAffected()
		deletedRows += n
	}

	return deletedRows, postIDs, true, nil
}

// extractAttachmentMediaIDs parses media_id / media_ids from a message's JSONB attachments object.
func extractAttachmentMediaIDs(attachmentsRaw []byte) []int64 {
	if len(attachmentsRaw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(attachmentsRaw, &m); err != nil || len(m) == 0 {
		return nil
	}
	seen := make(map[int64]struct{})
	var ids []int64
	addID := func(v any) {
		switch x := v.(type) {
		case float64:
			if id := int64(x); id > 0 {
				if _, ok := seen[id]; !ok {
					seen[id] = struct{}{}
					ids = append(ids, id)
				}
			}
		case int64:
			if x > 0 {
				if _, ok := seen[x]; !ok {
					seen[x] = struct{}{}
					ids = append(ids, x)
				}
			}
		}
	}
	if v, ok := m["media_id"]; ok {
		addID(v)
	}
	if arr, ok := m["media_ids"].([]any); ok {
		for _, item := range arr {
			addID(item)
		}
	}
	return ids
}

// FuncRedactMessageContentPG redacts a specific message in PostgreSQL L3 (REDACT_CONTENT mode)
// and optionally marks attached media for 2-phase S3 physical deletion (visibility = -3).
func FuncRedactMessageContentPG(
	ctx context.Context,
	conversationID int64,
	messageID int64,
	redactedText string,
	purgeAttachments bool,
	nowMs int64,
) ([]int64, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}

	var rawAtt []byte
	errSel := db.QueryRowContext(ctx,
		`SELECT COALESCE(attachments, '{}'::jsonb) FROM messaging.messages WHERE id = $1 AND conversation_id = $2`,
		messageID, conversationID,
	).Scan(&rawAtt)
	if errSel != nil {
		if numan_error.Is(errSel, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Message introuvable dans cette conversation.", errSel)
		}
		return nil, complianceDBError("échec de lecture du message pour caviardage RGPD", errSel)
	}

	var purgedMediaIDs []int64
	if purgeAttachments {
		purgedMediaIDs = extractAttachmentMediaIDs(rawAtt)
		_, errUpd := db.ExecContext(ctx,
			`UPDATE messaging.messages
			 SET content = $3,
			     attachments = CASE
			       WHEN attachments IS NOT NULL AND attachments::text <> '{}' THEN '{"media_unavailable":true,"placeholder":"[media_unavailable]"}'::jsonb
			       ELSE attachments
			     END,
			     updated_at = $4
			 WHERE id = $1 AND conversation_id = $2`,
			messageID, conversationID, redactedText, nowMs,
		)
		if errUpd != nil {
			return nil, complianceDBError("échec de caviardage du message en PostgreSQL", errUpd)
		}
		if len(purgedMediaIDs) > 0 {
			if _, errMed := db.ExecContext(ctx,
				`UPDATE content.media SET visibility = -3, purge_claimed_at = NULL, updated_at = $2 WHERE id = ANY($1)`,
				pq.Array(purgedMediaIDs), nowMs,
			); errMed != nil {
				return nil, complianceDBError("échec de marquage des pièces jointes pour purge 2-phase S3", errMed)
			}
		}
		return purgedMediaIDs, nil
	}

	_, errUpd := db.ExecContext(ctx,
		`UPDATE messaging.messages SET content = $3, updated_at = $4 WHERE id = $1 AND conversation_id = $2`,
		messageID, conversationID, redactedText, nowMs,
	)
	if errUpd != nil {
		return nil, complianceDBError("échec de caviardage texte du message en PostgreSQL", errUpd)
	}
	return nil, nil
}

// FuncMarkMessageAttachmentsForPurgePG inspects a message's attachments and marks any linked content.media
// rows as visibility = -3 (2-phase S3 physical deletion) before HARD_DELETE_MESSAGE.
func FuncMarkMessageAttachmentsForPurgePG(
	ctx context.Context,
	conversationID int64,
	messageID int64,
	nowMs int64,
) ([]int64, error) {
	db := pgInfra.WriteDB()
	if db == nil {
		return nil, numan_error.NewInternal(numan_error.New("PostgreSQL DB not initialized"))
	}

	var rawAtt []byte
	errSel := db.QueryRowContext(ctx,
		`SELECT COALESCE(attachments, '{}'::jsonb) FROM messaging.messages WHERE id = $1 AND conversation_id = $2`,
		messageID, conversationID,
	).Scan(&rawAtt)
	if errSel != nil {
		if numan_error.Is(errSel, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Message introuvable dans cette conversation.", errSel)
		}
		return nil, complianceDBError("échec de lecture des pièces jointes du message", errSel)
	}

	mediaIDs := extractAttachmentMediaIDs(rawAtt)
	if len(mediaIDs) > 0 {
		if _, errMed := db.ExecContext(ctx,
			`UPDATE content.media SET visibility = -3, purge_claimed_at = NULL, updated_at = $2 WHERE id = ANY($1)`,
			pq.Array(mediaIDs), nowMs,
		); errMed != nil {
			return nil, complianceDBError("échec de marquage 2-phase S3 des médias du message", errMed)
		}
	}
	return mediaIDs, nil
}
