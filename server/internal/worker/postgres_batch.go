package worker

import (
	"context"
	"database/sql"
	"fmt"
	json "github.com/goccy/go-json"
	"net/http"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/lib/pq"
)

// ============================================================================
// CONSTANTES SPÉCIFIQUES AU BATCH POSTGRESQL
// ============================================================================
const (
	postgresDLQQueue = "postgres_errors" // File de quarantaine (Dead Letter Queue)
)

// ############################################################################
// # WORKER BATCH : POSTGRESQL (COLD STORAGE L3 - SOURCE DE VÉRITÉ)
// ############################################################################

// generateCopyQuery génère dynamiquement une requête COPY IN optimisée pour PostgreSQL
// en prenant en compte le schéma et la table. (Instruction protocolaire du driver pq)
func generateCopyQuery(fullTableName string, columns []string) string {
	quotedTableName := ""
	if strings.Contains(fullTableName, ".") {
		parts := strings.SplitN(fullTableName, ".", 2)
		quotedTableName = pq.QuoteIdentifier(parts[0]) + "." + pq.QuoteIdentifier(parts[1])
	} else {
		quotedTableName = pq.QuoteIdentifier(fullTableName)
	}

	quotedColumns := make([]string, len(columns))
	for i, col := range columns {
		quotedColumns[i] = pq.QuoteIdentifier(col)
	}

	return fmt.Sprintf("COPY %s (%s) FROM STDIN", quotedTableName, strings.Join(quotedColumns, ", "))
}

// flushPostgres est le chef d'orchestre de l'écriture relationnelle.
// Il garantit l'intégrité référentielle en ordonnant les requêtes topologiquement.
func flushPostgres(ctx context.Context, events []redis.AsyncEvent) {
	// ── ÉTAPE 1 : GROUPEMENT DES ÉVÉNEMENTS ─────────────────────────────────
	grouped := make(map[redis.EntityType][]redis.AsyncEvent)
	for _, e := range events {
		grouped[e.Type] = append(grouped[e.Type], e)
	}

	// ── ÉTAPE 2 : TRI TOPOLOGIQUE (INTÉGRITÉ RÉFÉRENTIELLE) ─────────────────
	// Empêche les violations de clés étrangères (Ex: insérer un post avant l'utilisateur).
	executionOrder := []redis.EntityType{
		redis.EntityUser,
		redis.EntityPasskey,
		redis.EntityUserSettings,
		redis.EntitySession,
		redis.EntityRelation,
		redis.EntityPost,
		redis.EntityComment,
		redis.EntityLike,
		redis.EntityRepost,
		redis.EntityMediaBlob,
		redis.EntityMedia,
		redis.EntityArticle,
		redis.EntityPOI,
		redis.EntityPOIReview,
		redis.EntityConversation,
		redis.EntityMembers,
		redis.EntityMessage,
	}

	var persistedEvents []redis.AsyncEvent

	// 1. Exécution ordonnée pour les entités liées
	for _, entityType := range executionOrder {
		if evts, exists := grouped[entityType]; exists {
			persisted := processEntityEvents(ctx, entityType, evts)
			persistedEvents = append(persistedEvents, persisted...)
			delete(grouped, entityType)
		}
	}

	// 2. Exécution du reste (Entités sans dépendances critiques)
	for entityType, evts := range grouped {
		persisted := processEntityEvents(ctx, entityType, evts)
		persistedEvents = append(persistedEvents, persisted...)
	}

	// ── ÉTAPE 3 : MISE À JOUR DES COMPTEURS (DÉNORMALISATION SQL) ───────────
	// WB-4: Seuls les événements dont la persistance a réussi modifient les compteurs
	updateCountersPostgres(ctx, persistedEvents)
}

// processEntityEvents achemine le lot d'événements vers la bonne opération SQL (Fast Path).
// Si le lot échoue, il déclenche le mécanisme de résilience par dichotomie (Slow Path).
// Retourne uniquement les événements qui ont été persistés avec succès.
func processEntityEvents(ctx context.Context, entityType redis.EntityType, events []redis.AsyncEvent) []redis.AsyncEvent {
	// WB-9: Exclusion explicite des entités sans table relationnelle (Vues, Télémétrie, Compteurs POI).
	// Elles n'ont pas de mapper et sont consommées exclusivement par updateCountersPostgres.
	if entityType == redis.EntityView || entityType == redis.EntityTelemetry || entityType == redis.EntityPOICounter {
		return events
	}

	var inserts, updates, deletes, hardDeletes, others []redis.AsyncEvent

	for _, e := range events {
		switch e.Action {
		case redis.ActionCreate:
			inserts = append(inserts, e)
		case redis.ActionUpdate:
			updates = append(updates, e)
		case redis.ActionDelete:
			deletes = append(deletes, e)
		case redis.ActionHardDelete:
			hardDeletes = append(hardDeletes, e)
		default:
			others = append(others, e)
		}
	}

	var persisted []redis.AsyncEvent

	if len(inserts) > 0 {
		if err := bulkInsertPostgres(ctx, entityType, inserts); err != nil {
			numan_log.Warn(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).Interface("entity", entityType).Action(numan_log.ActionCreate).Count(len(inserts)).Msg("postgres_fast_path_insert_failed_fallback_dichotomy")
			persisted = append(persisted, slowPathDichotomy(ctx, entityType, redis.ActionCreate, inserts)...)
		} else {
			persisted = append(persisted, inserts...)
		}
	}
	if len(updates) > 0 {
		if err := bulkUpdatePostgres(ctx, entityType, updates); err != nil {
			numan_log.Warn(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).Interface("entity", entityType).Action(numan_log.ActionUpdate).Count(len(updates)).Msg("postgres_fast_path_update_failed_fallback_dichotomy")
			persisted = append(persisted, slowPathDichotomy(ctx, entityType, redis.ActionUpdate, updates)...)
		} else {
			persisted = append(persisted, updates...)
		}
	}
	if len(deletes) > 0 {
		if err := bulkDeletePostgres(ctx, entityType, deletes); err != nil {
			numan_log.Warn(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).Interface("entity", entityType).Action(numan_log.ActionDelete).Count(len(deletes)).Msg("postgres_fast_path_delete_failed_fallback_dichotomy")
			persisted = append(persisted, slowPathDichotomy(ctx, entityType, redis.ActionDelete, deletes)...)
		} else {
			persisted = append(persisted, deletes...)
		}
	}
	if len(hardDeletes) > 0 {
		if err := bulkHardDeletePostgres(ctx, entityType, hardDeletes); err != nil {
			numan_log.Warn(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).Interface("entity", entityType).Action(numan_log.ActionDelete).Count(len(hardDeletes)).Msg("postgres_fast_path_hard_delete_failed_fallback_dichotomy")
			recovered := slowPathDichotomy(ctx, entityType, redis.ActionHardDelete, hardDeletes)
			persisted = append(persisted, recovered...)
			if len(recovered) > 0 {
				metrics.Default().RecordHardDelete(string(entityType), "l3", "ok", uint64(len(recovered)))
			}
			if failedCnt := len(hardDeletes) - len(recovered); failedCnt > 0 {
				metrics.Default().RecordHardDelete(string(entityType), "l3", "error", uint64(failedCnt))
			}
		} else {
			persisted = append(persisted, hardDeletes...)
			metrics.Default().RecordHardDelete(string(entityType), "l3", "ok", uint64(len(hardDeletes)))
		}
	}

	// Préserver les actions spéciales (ex: ActionBuild pour les réactions de messages)
	persisted = append(persisted, others...)

	return persisted
}

// ============================================================================
// RÉSILIENCE : DICHOTOMIE & DEAD LETTER QUEUE (DLQ)
// ============================================================================

// slowPathDichotomy divise récursivement un lot en échec pour isoler la requête corrompue
// (ex: Doublon de clé unique, Violation de Foreign Key) sans bloquer les autres requêtes valides.
// Retourne la liste des événements dont la persistance a réussi.
func slowPathDichotomy(ctx context.Context, entity redis.EntityType, action redis.ActionType, events []redis.AsyncEvent) []redis.AsyncEvent {
	if len(events) == 0 {
		return nil
	}

	var err error
	switch action {
	case redis.ActionCreate:
		err = bulkInsertPostgres(ctx, entity, events)
	case redis.ActionUpdate:
		err = bulkUpdatePostgres(ctx, entity, events)
	case redis.ActionDelete:
		err = bulkDeletePostgres(ctx, entity, events)
	case redis.ActionHardDelete:
		err = bulkHardDeletePostgres(ctx, entity, events)
	}

	// Si ça passe, on a sauvé ce sous-lot, on arrête l'exploration.
	if err == nil {
		return events
	}

	// Si on échoue et qu'il n'y a qu'UN SEUL élément, c'est le coupable (Poison Pill) !
	if len(events) == 1 {
		sendToDLQ(ctx, entity, action, events[0], err)
		return nil
	}

	// Sinon on coupe en deux et on relance l'arbre de recherche.
	mid := len(events) / 2
	left := slowPathDichotomy(ctx, entity, action, events[:mid])
	right := slowPathDichotomy(ctx, entity, action, events[mid:])
	return append(left, right...)
}

// rollbackTx annule une transaction SQL en ignorant sql.ErrTxDone (transaction déjà terminée).
func rollbackTx(ctx context.Context, tx *sql.Tx, operation string) {
	if tx == nil {
		return
	}
	if err := tx.Rollback(); err != nil && !numan_error.Is(err, sql.ErrTxDone) {
		numan_log.Warn(ctx).
			Err(err).
			Worker("postgres_batch").
			Dep(numan_log.DepPostgres).
			Operation(operation).
			Msg("postgres_tx_rollback_failed")
	}
}

// sendToDLQ place l'événement impossible à exécuter en quarantaine.
func sendToDLQ(ctx context.Context, entity redis.EntityType, action redis.ActionType, event redis.AsyncEvent, dbErr error) {
	dlqPayload := map[string]any{
		"numan_error": dbErr.Error(),
		"time":        domain.NowTime().Format(time.RFC3339),
		"entity":      entity,
		"action":      action,
		"event":       event,
	}

	bytes, err := json.Marshal(dlqPayload)
	if err != nil {
		numan_log.Error(ctx).
			Err(err).
			Worker("postgres_batch").
			Dep(numan_log.DepRedis).
			Entity(string(entity), event.ID).
			Action(string(action)).
			Msg("postgres_dlq_payload_marshal_failed")
		return
	}
	if errPush := redis.DLQ.LPush(ctx, postgresDLQQueue, bytes); errPush != nil {
		numan_log.Error(ctx).
			Err(errPush).
			Worker("postgres_batch").
			Dep(numan_log.DepRedis).
			Entity(string(entity), event.ID).
			Action(string(action)).
			Msg("postgres_dlq_push_failed")
	}
	numan_log.Error(ctx).
		Err(dbErr).
		Worker("postgres_batch").
		Dep(numan_log.DepPostgres).
		Entity(string(entity), event.ID).
		Action(string(action)).
		Msg("postgres_poison_pill_routed_to_dlq")
}

// ============================================================================
// 1. BULK INSERT (COPY IN)
// ============================================================================

func bulkInsertPostgres(ctx context.Context, entity redis.EntityType, events []redis.AsyncEvent) error {
	// ── CAS PARTICULIER : UPSERT DES RÉACTIONS ──────────────────────────────
	if entity == redis.EntityMessageReaction {
		// Error already wrapped by handleMessageReactionUpsert; propagate it without wrapping again.
		return handleMessageReactionUpsert(ctx, events)
	}
	// ── CAS PARTICULIER : UPSERT DES AVIS POI (1 avis par user/POI) ─────────
	if entity == redis.EntityPOIReview {
		// Error already wrapped by handlePOIReviewUpsert; propagate it without wrapping again.
		return handlePOIReviewUpsert(ctx, events)
	}
	// ── CAS PARTICULIER : UPSERT IDEMPOTENT DES ARTICLES MARKDOWN ───────────
	if entity == redis.EntityArticle {
		// Error already wrapped by handleArticleUpsert; propagate it without wrapping again.
		return handleArticleUpsert(ctx, events)
	}
	if entity == redis.EntityWatermarkDelivery {
		return handleWatermarkDeliveryRenderUpdates(ctx, events)
	}
	if entity == redis.EntityMediaBlob {
		return handleMediaBlobUpsert(ctx, events)
	}

	mapper := getMapper(entity)
	if mapper == nil {
		err := numan_error.New("Aucun mapper Postgres défini pour l'entité")
		return numan_error.NewNotFound(numan_error.CodeNotFound, "Échec BulkInsert : mapper introuvable", err)
	}

	tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
	if errTx != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction BulkInsert", errTx)
	}

	committed := false
	defer func() {
		if !committed {
			rollbackTx(ctx, tx, "BulkInsert")
		}
	}()

	copyQuery := generateCopyQuery(mapper.TableName(), mapper.Columns())

	stmt, errStmt := tx.Prepare(copyQuery)
	if errStmt != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement COPY IN", errStmt)
	}
	defer func(stmt *sql.Stmt) {
		if errClose := stmt.Close(); errClose != nil {
			numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("copy_in").Msg("postgres_stmt_close_failed")
		}
	}(stmt)

	for _, e := range events {
		row, errRow := mapper.ToRow(e.Payload)
		if errRow != nil {
			// Error already wrapped by mapper.ToRow; propagate it without wrapping again.
			return errRow
		}
		if _, errExec := stmt.Exec(row...); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution COPY IN", errExec)
		}
	}

	if _, errFlush := stmt.Exec(); errFlush != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Flush COPY IN", errFlush)
	}

	if errCommit := tx.Commit(); errCommit != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit COPY IN", errCommit)
	}

	committed = true
	return nil
}

// handleMessageReactionUpsert gère l'insertion d'une réaction avec résolution de conflit.
func handleMessageReactionUpsert(ctx context.Context, events []redis.AsyncEvent) error {
	tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
	if errTx != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction Upsert", errTx)
	}

	stmt, errStmt := tx.Prepare("SELECT messaging.func_upsert_message_reaction($1, $2, $3, $4, $5)")
	if errStmt != nil {
		rollbackTx(ctx, tx, "MessageReaction Upsert")
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement Upsert", errStmt)
	}

	defer func(stmt *sql.Stmt) {
		if errClose := stmt.Close(); errClose != nil {
			numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("message_reaction_upsert").Msg("postgres_stmt_close_failed")
		}
	}(stmt)

	for _, e := range events {
		jsonBytes, errMarshal := json.Marshal(e.Payload)
		if errMarshal != nil {
			rollbackTx(ctx, tx, "MessageReaction Upsert")
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MessageReaction Upsert : Échec sérialisation payload", errMarshal)
		}
		var r message_models.MessageReactionPayload
		if errUnmarshal := json.Unmarshal(jsonBytes, &r); errUnmarshal != nil {
			rollbackTx(ctx, tx, "MessageReaction Upsert")
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MessageReaction Upsert : Échec désérialisation payload", errUnmarshal)
		}

		if _, errExec := stmt.Exec(r.ID, r.MessageID, r.UserID, r.Reaction, r.CreatedAt); errExec != nil {
			rollbackTx(ctx, tx, "MessageReaction Upsert")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution de la ligne Upsert", errExec)
		}
	}

	if errCommit := tx.Commit(); errCommit != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit Upsert", errCommit)
	}
	return nil
}

// handlePOIReviewUpsert gère la création ou mise à jour idempotente d'un avis/note POI (1 seul avis par user/POI).
func handlePOIReviewUpsert(ctx context.Context, events []redis.AsyncEvent) error {
	// Déduplication Last-Write-Wins sur la clé composite (poi_id, user_id) dans le même lot
	type reviewKey struct {
		poiID  int64
		userID int64
	}
	dedup := make(map[reviewKey]map_models.POIReviewPayload, len(events))
	orderedKeys := make([]reviewKey, 0, len(events))

	for _, e := range events {
		jsonBytes, err := json.Marshal(e.Payload)
		if err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIReview Upsert : Échec sérialisation payload", err)
		}
		var r map_models.POIReviewPayload
		if err := json.Unmarshal(jsonBytes, &r); err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIReview Upsert : Échec désérialisation payload", err)
		}
		k := reviewKey{poiID: r.POIID, userID: r.UserID}
		if _, exists := dedup[k]; !exists {
			orderedKeys = append(orderedKeys, k)
		}
		dedup[k] = r
	}

	tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
	if errTx != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction POIReview Upsert", errTx)
	}

	stmt, errStmt := tx.Prepare("SELECT content.func_upsert_poi_review($1, $2, $3, $4, $5, $6, $7, $8)")
	if errStmt != nil {
		rollbackTx(ctx, tx, "POIReview Upsert")
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement POIReview Upsert", errStmt)
	}
	defer func(stmt *sql.Stmt) {
		if errClose := stmt.Close(); errClose != nil {
			numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("poi_review_upsert").Msg("postgres_stmt_close_failed")
		}
	}(stmt)

	for _, k := range orderedKeys {
		r := dedup[k]
		if _, errExec := stmt.Exec(r.ID, r.POIID, r.UserID, r.Rating, r.Content, r.Visibility, r.CreatedAt, r.UpdatedAt); errExec != nil {
			rollbackTx(ctx, tx, "POIReview Upsert")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution ligne POIReview Upsert", errExec)
		}
	}

	if errCommit := tx.Commit(); errCommit != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit POIReview Upsert", errCommit)
	}
	return nil
}

// handleArticleUpsert gère la création ou mise à jour idempotente d'articles Markdown avec protection d'ordre monotone updated_at.
func handleArticleUpsert(ctx context.Context, events []redis.AsyncEvent) error {
	dedup := make(map[int64]article_models.ArticlePayload, len(events))
	orderedIDs := make([]int64, 0, len(events))

	for _, e := range events {
		jsonBytes, err := json.Marshal(e.Payload)
		if err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Article Upsert : Échec sérialisation payload", err)
		}
		var a article_models.ArticlePayload
		if err := json.Unmarshal(jsonBytes, &a); err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Article Upsert : Échec désérialisation payload", err)
		}
		if a.ID <= 0 {
			a.ID = e.ID
		}
		if a.ID <= 0 {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Article Upsert : ID manquant", nil)
		}
		a.Normalize()

		cur, exists := dedup[a.ID]
		if !exists {
			orderedIDs = append(orderedIDs, a.ID)
			dedup[a.ID] = a
			continue
		}
		if shouldReplaceArticleState(cur, cur.Visibility < 0, a, a.Visibility < 0) {
			dedup[a.ID] = a
		}
	}

	tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
	if errTx != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction Article Upsert", errTx)
	}

	stmt, errStmt := tx.Prepare("SELECT content.func_upsert_article($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)")
	if errStmt != nil {
		rollbackTx(ctx, tx, "Article Upsert")
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement Article Upsert", errStmt)
	}
	defer func(stmt *sql.Stmt) {
		if errClose := stmt.Close(); errClose != nil {
			numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("article_upsert").Msg("postgres_stmt_close_failed")
		}
	}(stmt)

	for _, id := range orderedIDs {
		a := dedup[id]
		expiresAtVal := int64(0)
		if a.ExpiresAt != nil && *a.ExpiresAt > 0 {
			expiresAtVal = *a.ExpiresAt
		}
		if _, errExec := stmt.Exec(
			a.ID,
			a.Title,
			a.Summary,
			a.CoverMediaID,
			a.MarkdownMediaID,
			pq.Array(a.AttachmentMediaIDs),
			a.PartnerURL,
			a.Visibility,
			expiresAtVal,
			a.CreatedAt,
			a.UpdatedAt,
		); errExec != nil {
			rollbackTx(ctx, tx, "Article Upsert")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution ligne Article Upsert", errExec)
		}
	}

	if errCommit := tx.Commit(); errCommit != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit Article Upsert", errCommit)
	}
	return nil
}

// handleWatermarkDeliveryRenderUpdates persiste en lot les événements asynchrones post-rendu
// (rendered_at, status, render_count, last_render_duration_ms, last_error_code) dans PostgreSQL
// via la fonction SQL idempotente content.func_record_watermark_render_event.
func handleWatermarkDeliveryRenderUpdates(ctx context.Context, events []redis.AsyncEvent) error {
	payloads := make([]watermark_models.WatermarkDeliveryRenderEventPayload, 0, len(events))
	for _, e := range events {
		jsonBytes, err := json.Marshal(e.Payload)
		if err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "WatermarkDelivery RenderEvent : Échec sérialisation payload", err)
		}
		var ev watermark_models.WatermarkDeliveryRenderEventPayload
		if err := json.Unmarshal(jsonBytes, &ev); err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "WatermarkDelivery RenderEvent : Échec désérialisation payload", err)
		}
		if err := ev.Validate(); err != nil {
			return err
		}
		payloads = append(payloads, ev)
	}

	tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
	if errTx != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction WatermarkDelivery RenderEvent", errTx)
	}

	stmt, errStmt := tx.Prepare("SELECT content.func_record_watermark_render_event($1, $2, $3, $4, $5)")
	if errStmt != nil {
		rollbackTx(ctx, tx, "WatermarkDelivery RenderEvent")
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement WatermarkDelivery RenderEvent", errStmt)
	}
	defer func(stmt *sql.Stmt) {
		if errClose := stmt.Close(); errClose != nil {
			numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("watermark_delivery_render_event").Msg("postgres_stmt_close_failed")
		}
	}(stmt)

	for _, ev := range payloads {
		if _, errExec := stmt.Exec(ev.WatermarkID, ev.RenderedAtMs, ev.Status, ev.DurationMs, ev.ErrorCode); errExec != nil {
			rollbackTx(ctx, tx, "WatermarkDelivery RenderEvent")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution WatermarkDelivery RenderEvent", errExec)
		}
	}

	if errCommit := tx.Commit(); errCommit != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit WatermarkDelivery RenderEvent", errCommit)
	}
	return nil
}

// handleMediaBlobUpsert persiste en lot les blobs physiques de manière idempotente (ON CONFLICT (sha256)).
func handleMediaBlobUpsert(ctx context.Context, events []redis.AsyncEvent) error {
	dedup := make(map[string]media_models.MediaBlobPayload, len(events))
	orderedKeys := make([]string, 0, len(events))

	for _, e := range events {
		jsonBytes, err := json.Marshal(e.Payload)
		if err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MediaBlob Upsert : Échec sérialisation payload", err)
		}
		var b media_models.MediaBlobPayload
		if err := json.Unmarshal(jsonBytes, &b); err != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "MediaBlob Upsert : Échec désérialisation payload", err)
		}
		if b.ID <= 0 {
			b.ID = e.ID
		}
		if errVal := b.Validate(); errVal != nil {
			return errVal
		}
		if _, exists := dedup[b.SHA256]; !exists {
			orderedKeys = append(orderedKeys, b.SHA256)
		}
		dedup[b.SHA256] = b
	}

	tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
	if errTx != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction MediaBlob Upsert", errTx)
	}

	stmt, errStmt := tx.Prepare("SELECT content.func_upsert_media_blob($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)")
	if errStmt != nil {
		rollbackTx(ctx, tx, "MediaBlob Upsert")
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement MediaBlob Upsert", errStmt)
	}
	defer func(stmt *sql.Stmt) {
		if errClose := stmt.Close(); errClose != nil {
			numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("media_blob_upsert").Msg("postgres_stmt_close_failed")
		}
	}(stmt)

	for _, sha := range orderedKeys {
		b := dedup[sha]
		if _, errExec := stmt.Exec(
			b.ID,
			b.SHA256,
			b.StoragePath,
			b.SizeBytes,
			b.Format,
			b.Width,
			b.Height,
			b.StorageStatus,
			b.RefCount,
			b.GraceUntil,
			b.CreatedAt,
			b.UpdatedAt,
		); errExec != nil {
			rollbackTx(ctx, tx, "MediaBlob Upsert")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution MediaBlob Upsert", errExec)
		}
	}

	if errCommit := tx.Commit(); errCommit != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit MediaBlob Upsert", errCommit)
	}
	return nil
}

// ============================================================================
// 2. BULK UPDATE (Table Temporaire + COPY IN + UPDATE FROM)
// ============================================================================

func bulkUpdatePostgres(ctx context.Context, entity redis.EntityType, events []redis.AsyncEvent) error {
	if entity == redis.EntityPOIReview {
		// Error already wrapped by handlePOIReviewUpsert; propagate it without wrapping again.
		return handlePOIReviewUpsert(ctx, events)
	}
	if entity == redis.EntityArticle {
		// Error already wrapped by handleArticleUpsert; propagate it without wrapping again.
		return handleArticleUpsert(ctx, events)
	}
	if entity == redis.EntityWatermarkDelivery {
		return handleWatermarkDeliveryRenderUpdates(ctx, events)
	}
	if entity == redis.EntityMediaBlob {
		return handleMediaBlobUpsert(ctx, events)
	}

	mapper := getMapper(entity)
	if mapper == nil {
		err := numan_error.New("Aucun mapper Postgres défini")
		return numan_error.NewNotFound(numan_error.CodeNotFound, "Échec BulkUpdate : mapper introuvable", err)
	}

	// ── DÉDUPLICATION RAM (LAST-WRITE-WINS) ─────────────────────────────────
	// Indispensable : Si un événement a muté deux fois dans la même fenêtre de Flush,
	// injecter deux fois la même Primary Key dans la table temporaire ferait crasher
	// la commande SQL "UPDATE ... FROM".
	dedupMap := make(map[int64]redis.AsyncEvent)
	for _, e := range events {
		dedupMap[e.ID] = e
	}

	dedupEvents := make([]redis.AsyncEvent, 0, len(dedupMap))
	for _, e := range dedupMap {
		dedupEvents = append(dedupEvents, e)
	}

	tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
	if errTx != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction BulkUpdate", errTx)
	}

	committed := false
	defer func() {
		if !committed {
			rollbackTx(ctx, tx, "BulkUpdate")
		}
	}()

	// Génération d'une table temporaire propre à la session
	safeTableName := strings.ReplaceAll(mapper.TableName(), ".", "_")
	tempTable := fmt.Sprintf("tmp_%s_%d", safeTableName, domain.NowTime().UnixNano())

	queryCreateTable := fmt.Sprintf("CREATE TEMP TABLE %s (LIKE %s INCLUDING DEFAULTS) ON COMMIT DROP", tempTable, mapper.TableName())
	if _, errExec := tx.ExecContext(ctx, queryCreateTable); errExec != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec création table temporaire BulkUpdate", errExec)
	}

	// Remplissage de la table temporaire
	stmt, errStmt := tx.Prepare(pq.CopyIn(tempTable, mapper.Columns()...))
	if errStmt != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation CopyIn Temp Table", errStmt)
	}
	defer func(stmt *sql.Stmt) {
		if errClose := stmt.Close(); errClose != nil {
			numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("copy_in_temp").Msg("postgres_stmt_close_failed")
		}
	}(stmt)

	for _, e := range dedupEvents {
		row, errRow := mapper.ToRow(e.Payload)
		if errRow != nil {
			// Error already wrapped by mapper.ToRow; propagate it without wrapping again.
			return errRow
		}
		if _, errExec := stmt.Exec(row...); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution ligne CopyIn Temp Table", errExec)
		}
	}

	if _, errFlush := stmt.Exec(); errFlush != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Flush Temp Table", errFlush)
	}

	// Application des changements (Merge) de la table temporaire vers la table réelle
	queryUpdate := mapper.BuildUpdateQuery(tempTable)
	if _, errMerge := tx.ExecContext(ctx, queryUpdate); errMerge != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec requête MERGE UPDATE", errMerge)
	}

	if errCommit := tx.Commit(); errCommit != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit BulkUpdate", errCommit)
	}

	committed = true
	return nil
}

// ============================================================================
// 3. BULK DELETE (CASCADES LOGIQUES ET PHYSIQUES)
// ============================================================================

func bulkDeletePostgres(ctx context.Context, entity redis.EntityType, events []redis.AsyncEvent) error {
	mapper := getMapper(entity)
	if mapper == nil {
		err := numan_error.New("Aucun mapper Postgres défini")
		return numan_error.NewNotFound(numan_error.CodeNotFound, "Échec BulkDelete : mapper introuvable", err)
	}

	// ── CAS SPÉCIAL : LES LIKES (Clé Composite) ─────────────────────────────
	if entity == redis.EntityLike {
		tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
		if errTx != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction Like Delete", errTx)
		}

		stmt, errStmt := tx.Prepare("SELECT content.func_delete_like($1, $2, $3)")
		if errStmt != nil {
			rollbackTx(ctx, tx, "Like Delete")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement Like Delete", errStmt)
		}
		defer func(stmt *sql.Stmt) {
			if errClose := stmt.Close(); errClose != nil {
				numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("delete_likes").Msg("postgres_stmt_close_failed")
			}
		}(stmt)

		for _, e := range events {
			jsonBytes, errMarshal := json.Marshal(e.Payload)
			if errMarshal != nil {
				rollbackTx(ctx, tx, "Like Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Like Delete : Échec sérialisation payload", errMarshal)
			}
			var l struct {
				TargetType int   `json:"target_type"`
				TargetID   int64 `json:"target_id"`
				UserID     int64 `json:"user_id"`
			}
			if errUnmarshal := json.Unmarshal(jsonBytes, &l); errUnmarshal != nil {
				rollbackTx(ctx, tx, "Like Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Like Delete : Échec désérialisation payload", errUnmarshal)
			}

			if _, errExec := stmt.Exec(l.TargetType, l.TargetID, l.UserID); errExec != nil {
				rollbackTx(ctx, tx, "Like Delete")
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution Like Delete", errExec)
			}
		}

		if errCommit := tx.Commit(); errCommit != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit Like Delete", errCommit)
		}
		return nil
	}

	// ── CAS SPÉCIAL : LES RELATIONS (Clé Composite) ─────────────────────────
	if entity == redis.EntityRelation {
		tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
		if errTx != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction Relation Delete", errTx)
		}

		stmt, errStmt := tx.Prepare("SELECT auth.func_delete_relation($1, $2)")
		if errStmt != nil {
			rollbackTx(ctx, tx, "Relation Delete")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement Relation Delete", errStmt)
		}
		defer func(stmt *sql.Stmt) {
			if errClose := stmt.Close(); errClose != nil {
				numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("delete_relations").Msg("postgres_stmt_close_failed")
			}
		}(stmt)

		for _, e := range events {
			jsonBytes, errMarshal := json.Marshal(e.Payload)
			if errMarshal != nil {
				rollbackTx(ctx, tx, "Relation Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Relation Delete : Échec sérialisation payload", errMarshal)
			}
			var r struct {
				PrimaryID   int64 `json:"primary_id"`
				SecondaryID int64 `json:"secondary_id"`
			}
			if errUnmarshal := json.Unmarshal(jsonBytes, &r); errUnmarshal != nil {
				rollbackTx(ctx, tx, "Relation Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Relation Delete : Échec désérialisation payload", errUnmarshal)
			}

			if _, errExec := stmt.Exec(r.PrimaryID, r.SecondaryID); errExec != nil {
				rollbackTx(ctx, tx, "Relation Delete")
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution Relation Delete", errExec)
			}
		}

		if errCommit := tx.Commit(); errCommit != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit Relation Delete", errCommit)
		}
		return nil
	}

	// ── CAS SPÉCIAL : RÉACTIONS AUX MESSAGES (Clé Composite) ────────────────
	if entity == redis.EntityMessageReaction {
		tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
		if errTx != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction Msg Reaction Delete", errTx)
		}

		stmt, errStmt := tx.Prepare("SELECT messaging.func_delete_message_reaction($1, $2)")
		if errStmt != nil {
			rollbackTx(ctx, tx, "Msg Reaction Delete")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement Msg Reaction Delete", errStmt)
		}
		defer func(stmt *sql.Stmt) {
			if errClose := stmt.Close(); errClose != nil {
				numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("delete_message_reactions").Msg("postgres_stmt_close_failed")
			}
		}(stmt)

		for _, e := range events {
			jsonBytes, errMarshal := json.Marshal(e.Payload)
			if errMarshal != nil {
				rollbackTx(ctx, tx, "Msg Reaction Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Msg Reaction Delete : Échec sérialisation payload", errMarshal)
			}
			var r message_models.MessageReactionPayload
			if errUnmarshal := json.Unmarshal(jsonBytes, &r); errUnmarshal != nil {
				rollbackTx(ctx, tx, "Msg Reaction Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Msg Reaction Delete : Échec désérialisation payload", errUnmarshal)
			}

			if _, errExec := stmt.Exec(r.MessageID, r.UserID); errExec != nil {
				rollbackTx(ctx, tx, "Msg Reaction Delete")
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution Msg Reaction Delete", errExec)
			}
		}

		if errCommit := tx.Commit(); errCommit != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit Msg Reaction Delete", errCommit)
		}
		return nil
	}

	// ── CAS SPÉCIAL : REPUBLICATIONS (Soft-Delete Clé Composite) ────────────
	if entity == redis.EntityRepost {
		tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
		if errTx != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction Repost Delete", errTx)
		}

		stmt, errStmt := tx.Prepare("SELECT content.func_soft_delete_repost($1, $2, $3)")
		if errStmt != nil {
			rollbackTx(ctx, tx, "Repost Delete")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement Repost Delete", errStmt)
		}
		defer func(stmt *sql.Stmt) {
			if errClose := stmt.Close(); errClose != nil {
				numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("delete_repost").Msg("postgres_stmt_close_failed")
			}
		}(stmt)

		for _, e := range events {
			jsonBytes, errMarshal := json.Marshal(e.Payload)
			if errMarshal != nil {
				rollbackTx(ctx, tx, "Repost Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Repost Delete : Échec sérialisation payload", errMarshal)
			}
			var r struct {
				UserID         int64  `json:"user_id"`
				OriginalPostID int64  `json:"original_post_id"`
				DeletedAt      *int64 `json:"deleted_at"`
			}
			if errUnmarshal := json.Unmarshal(jsonBytes, &r); errUnmarshal != nil {
				rollbackTx(ctx, tx, "Repost Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Repost Delete : Échec désérialisation payload", errUnmarshal)
			}
			deletedAt := domain.NowMillis()
			if r.DeletedAt != nil && *r.DeletedAt > 0 {
				deletedAt = *r.DeletedAt
			}
			if _, errExec := stmt.Exec(r.UserID, r.OriginalPostID, deletedAt); errExec != nil {
				rollbackTx(ctx, tx, "Repost Delete")
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution Repost Soft Delete", errExec)
			}
		}

		if errCommit := tx.Commit(); errCommit != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit Repost Delete", errCommit)
		}
		return nil
	}

	// ── CAS SPÉCIAL : FAVORIS (Clé Composite) ───────────────────────────────
	if entity == redis.EntitySaved {
		tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
		if errTx != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction Saved Delete", errTx)
		}

		stmt, errStmt := tx.Prepare("SELECT content.func_unsave_post($1, $2)")
		if errStmt != nil {
			rollbackTx(ctx, tx, "Saved Delete")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement Saved Delete", errStmt)
		}
		defer func(stmt *sql.Stmt) {
			if errClose := stmt.Close(); errClose != nil {
				numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("delete_saved").Msg("postgres_stmt_close_failed")
			}
		}(stmt)

		for _, e := range events {
			jsonBytes, errMarshal := json.Marshal(e.Payload)
			if errMarshal != nil {
				rollbackTx(ctx, tx, "Saved Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Saved Delete : Échec sérialisation payload", errMarshal)
			}
			var s struct {
				UserID int64 `json:"user_id"`
				PostID int64 `json:"post_id"`
			}
			if errUnmarshal := json.Unmarshal(jsonBytes, &s); errUnmarshal != nil {
				rollbackTx(ctx, tx, "Saved Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Saved Delete : Échec désérialisation payload", errUnmarshal)
			}

			if _, errExec := stmt.Exec(s.UserID, s.PostID); errExec != nil {
				rollbackTx(ctx, tx, "Saved Delete")
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution Saved Delete", errExec)
			}
		}

		if errCommit := tx.Commit(); errCommit != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit Saved Delete", errCommit)
		}
		return nil
	}

	// ── CAS SPÉCIAL : AVIS & NOTES POI (Clé Composite poi_id, user_id) ──────
	if entity == redis.EntityPOIReview {
		tx, errTx := postgres.WriteDB().BeginTx(ctx, nil)
		if errTx != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec démarrage transaction POIReview Delete", errTx)
		}

		stmt, errStmt := tx.Prepare("SELECT content.func_soft_delete_poi_review($1, $2)")
		if errStmt != nil {
			rollbackTx(ctx, tx, "POIReview Soft Delete")
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec préparation statement POIReview Soft Delete", errStmt)
		}
		defer func(stmt *sql.Stmt) {
			if errClose := stmt.Close(); errClose != nil {
				numan_log.Error(ctx).Err(errClose).Worker("postgres_batch").Dep(numan_log.DepPostgres).Operation("soft_delete_poi_review").Msg("postgres_stmt_close_failed")
			}
		}(stmt)

		for _, e := range events {
			jsonBytes, err := json.Marshal(e.Payload)
			if err != nil {
				rollbackTx(ctx, tx, "POIReview Soft Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIReview Soft Delete : Échec sérialisation payload", err)
			}
			var del struct {
				POIID  int64 `json:"poi_id"`
				UserID int64 `json:"user_id"`
			}
			if err := json.Unmarshal(jsonBytes, &del); err != nil {
				rollbackTx(ctx, tx, "POIReview Soft Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIReview Soft Delete : Échec désérialisation payload", err)
			}
			if del.POIID <= 0 || del.UserID <= 0 {
				rollbackTx(ctx, tx, "POIReview Soft Delete")
				return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "POIReview Soft Delete : poi_id ou user_id manquant", nil)
			}

			if _, errExec := stmt.Exec(del.POIID, del.UserID); errExec != nil {
				rollbackTx(ctx, tx, "POIReview Soft Delete")
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec exécution POIReview Soft Delete", errExec)
			}
		}

		if errCommit := tx.Commit(); errCommit != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Commit POIReview Soft Delete", errCommit)
		}
		return nil
	}

	// ── COMPORTEMENT STANDARD (Par IDs) ─────────────────────────────────────
	ids := make([]int64, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}

	var query string

	if entity == redis.EntityPost {
		query = "SELECT content.func_bulk_soft_delete_posts($1, $2)"
		if _, errExec := postgres.WriteDB().ExecContext(ctx, query, pq.Array(ids), variables.MediaVisibilitySoftDeleted); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Soft Delete Posts & Cascades", errExec)
		}
		return nil

	} else if entity == redis.EntityMessage {
		query = "SELECT messaging.func_bulk_soft_delete_messages($1)"
		if _, errExec := postgres.WriteDB().ExecContext(ctx, query, pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Soft Delete Message & Cascades", errExec)
		}
		return nil

	} else if entity == redis.EntityComment {
		query = "SELECT content.func_bulk_soft_delete_comments($1)"
		if _, errExec := postgres.WriteDB().ExecContext(ctx, query, pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Soft Delete Comment", errExec)
		}
		return nil

	} else if entity == redis.EntityPOI {
		query = "SELECT content.func_bulk_soft_delete_pois($1)"
		if _, errExec := postgres.WriteDB().ExecContext(ctx, query, pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Soft Delete POIs & Cascades", errExec)
		}
		return nil

	} else if entity == redis.EntityArticle {
		query = "SELECT content.func_bulk_soft_delete_articles($1)"
		if _, errExec := postgres.WriteDB().ExecContext(ctx, query, pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Soft Delete Articles", errExec)
		}
		return nil

	} else {
		parts := strings.SplitN(mapper.TableName(), ".", 2)
		if len(parts) == 2 {
			query = "SELECT util.func_bulk_hard_delete($1, $2, $3)"
			if _, errExec := postgres.WriteDB().ExecContext(ctx, query, parts[0], parts[1], pq.Array(ids)); errExec != nil {
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Générique", errExec)
			}
		} else {
			query = "SELECT util.func_bulk_hard_delete('public', $1, $2)"
			if _, errExec := postgres.WriteDB().ExecContext(ctx, query, parts[0], pq.Array(ids)); errExec != nil {
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Générique", errExec)
			}
		}
		return nil
	}
}

// ============================================================================
// 4. BULK HARD DELETE (SUPPRESSION PHYSIQUE ATOMIQUE + 2-PHASE S3)
// ============================================================================

func bulkHardDeletePostgres(ctx context.Context, entity redis.EntityType, events []redis.AsyncEvent) error {
	if len(events) == 0 {
		return nil
	}

	// Les tables de jointure à clé composite sont déjà supprimées physiquement par bulkDeletePostgres.
	switch entity {
	case redis.EntityLike, redis.EntityRelation, redis.EntityMessageReaction, redis.EntitySaved, redis.EntityRepost:
		return bulkDeletePostgres(ctx, entity, events)
	}

	ids := make([]int64, 0, len(events))
	for _, e := range events {
		if e.ID > 0 {
			ids = append(ids, e.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	switch entity {
	case redis.EntityPost:
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_bulk_hard_delete_posts($1)", pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Posts & Cascades", errExec)
		}
		return nil

	case redis.EntityComment:
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_bulk_hard_delete_comments($1)", pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Commentaires", errExec)
		}
		return nil

	case redis.EntityMessage:
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT messaging.func_bulk_hard_delete_messages($1)", pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Messages & Cascades", errExec)
		}
		return nil

	case redis.EntityPOI:
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_bulk_hard_delete_pois($1)", pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete POIs & Cascades", errExec)
		}
		return nil

	case redis.EntityPOIReview:
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_bulk_hard_delete_poi_reviews($1)", pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Avis POI", errExec)
		}
		return nil

	case redis.EntityArticle:
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_bulk_hard_delete_articles($1)", pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Articles", errExec)
		}
		return nil

	case redis.EntityMedia:
		// RÈGLE 2-PHASE ANTI-ORPHELINS S3 : ne jamais DELETE content.media avant confirmation MinIO.
		// On bascule uniquement en visibility = -3 ; le worker 2-phase détruira l'objet MinIO puis confirmera le DELETE SQL.
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_mark_media_pending_hard_delete($1)", pq.Array(ids)); errExec != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec marquage Médias pending hard delete (-3)", errExec)
		}
		return nil

	default:
		mapper := getMapper(entity)
		if mapper == nil {
			err := numan_error.New("Aucun mapper Postgres défini pour Hard Delete")
			return numan_error.NewNotFound(numan_error.CodeNotFound, "Échec BulkHardDelete : mapper introuvable", err)
		}
		parts := strings.SplitN(mapper.TableName(), ".", 2)
		if len(parts) == 2 {
			if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT util.func_bulk_hard_delete($1, $2, $3)", parts[0], parts[1], pq.Array(ids)); errExec != nil {
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Générique", errExec)
			}
		} else {
			if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT util.func_bulk_hard_delete('public', $1, $2)", parts[0], pq.Array(ids)); errExec != nil {
				return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Échec Hard Delete Générique", errExec)
			}
		}
		return nil
	}
}

type poiBatchCounterDelta struct {
	ratingSum   int64
	reviewCount int
}

// updateCountersPostgres regroupe les événements (Deltas) en mémoire avant d'appeler
// les procédures stockées optimisées dans PostgreSQL, minimisant ainsi les conflits transactionnels.
func updateCountersPostgres(ctx context.Context, events []redis.AsyncEvent) {
	likeDeltas := make(map[int64]int)
	commentDeltas := make(map[int64]int)
	viewDeltas := make(map[int64]int)
	repostDeltas := make(map[int64]int)
	commentLikeDeltas := make(map[int64]int)

	// ISOLATION DES MÉTRIQUES DE MODÉRATION
	postReportDeltas := make(map[int64]int)
	commentReportDeltas := make(map[int64]int)

	telemetryDwellSum := make(map[int64]float64)
	telemetryDwellSq := make(map[int64]float64)
	telemetryClicks := make(map[int64]int)
	messageReactionDeltas := make(map[int64]map[string]int)
	// Compteurs POI agrégés exclusivement via EntityPOICounter (émis par interaction_worker.go)
	// pour éviter tout double comptage avec EntityPOIReview.
	poiCounterDeltas := make(map[int64]poiBatchCounterDelta)

	// A. Agréggation des Métriques
	for _, e := range events {
		delta := 0
		if e.Action == redis.ActionCreate {
			delta = 1
		} else if e.Action == redis.ActionDelete {
			delta = -1
		}

		jsonBytes, err := json.Marshal(e.Payload)
		if err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).Entity(string(e.Type), e.ID).Msg("postgres_counters_payload_marshal_failed")
			continue
		}

		if e.Type == redis.EntityLike {
			if delta == 0 {
				continue
			}
			var p struct {
				TargetType  int    `json:"target_type"`
				TargetID    int64  `json:"target_id"`
				UserID      int64  `json:"user_id"`
				ViaRepostID *int64 `json:"via_repost_id"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil {
				if p.TargetType == 0 && p.TargetID != 0 {
					likeDeltas[p.TargetID] += delta
					if delta > 0 && p.ViaRepostID != nil && *p.ViaRepostID > 0 {
						RegisterRepostAttribution(*p.ViaRepostID, p.TargetID, p.UserID, "like")
					}
				} else if p.TargetType == 1 && p.TargetID != 0 {
					commentLikeDeltas[p.TargetID] += delta
				}
			}
		} else if e.Type == redis.EntityRepost {
			if delta == 0 {
				continue
			}
			var p struct {
				OriginalPostID int64 `json:"original_post_id"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.OriginalPostID != 0 {
				repostDeltas[p.OriginalPostID] += delta
			}
		} else if e.Type == redis.EntityComment {
			if delta == 0 {
				continue
			}
			var p struct {
				PostID      int64  `json:"post_id"`
				UserID      int64  `json:"user_id"`
				ViaRepostID *int64 `json:"via_repost_id"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.PostID != 0 {
				commentDeltas[p.PostID] += delta
				if delta > 0 && p.ViaRepostID != nil && *p.ViaRepostID > 0 {
					RegisterRepostAttribution(*p.ViaRepostID, p.PostID, p.UserID, "comment")
				}
			}
		} else if e.Type == redis.EntityView {
			if e.Action != redis.ActionCreate {
				continue
			}
			var p struct {
				TargetID int64 `json:"target_id"`
				Count    int   `json:"count"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.TargetID != 0 {
				vDelta := 1
				if p.Count != 0 {
					vDelta = p.Count
				}
				if vDelta != 0 {
					viewDeltas[p.TargetID] += vDelta
				}
			}
		} else if e.Type == redis.EntityReport {
			if delta == 0 {
				continue
			}
			var r struct {
				TargetType int     `json:"target_type"`
				TargetIDs  []int64 `json:"target_ids"`
			}
			if err := json.Unmarshal(jsonBytes, &r); err == nil {
				for _, id := range r.TargetIDs {
					// ROUTAGE SÉMANTIQUE STRICT
					switch r.TargetType {
					case variables.ReportTargetPost:
						postReportDeltas[id] += delta
					case variables.ReportTargetComment:
						commentReportDeltas[id] += delta
					case variables.ReportTargetMessage, variables.ReportTargetConversation, variables.ReportTargetUser:
						// Évolution future
					default:
						numan_log.Warn(ctx).Worker("postgres_batch").Dep(numan_log.DepPostgres).Int("target_type", r.TargetType).Msg("postgres_counters_unhandled_report_target_type")
					}
				}
			}
		} else if e.Type == redis.EntityTelemetry {
			if e.Action != redis.ActionCreate {
				continue
			}
			var t telemetry_models.TelemetryEvent
			if err := json.Unmarshal(jsonBytes, &t); err == nil && t.Validate() == nil {
				viewDeltas[t.PostID] += 1 // Une télémétrie correspond toujours à une vue

				dwellVal := float64(t.DwellTimeMs)
				telemetryDwellSum[t.PostID] += dwellVal
				telemetryDwellSq[t.PostID] += dwellVal * dwellVal

				clicks := 0
				if t.IsClicked {
					clicks++
				}
				if t.DeepScroll {
					clicks++
				}
				if t.ProfileVisit {
					clicks++
				}

				telemetryClicks[t.PostID] += clicks
				if t.ViaRepostID != nil && *t.ViaRepostID > 0 {
					RegisterRepostAttribution(*t.ViaRepostID, t.PostID, 0, "view")
				}
			}
		} else if e.Type == redis.EntityMessage && e.Action == redis.ActionBuild {
			var p struct {
				MessageID int64          `json:"message_id"`
				Deltas    map[string]int `json:"deltas"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.MessageID != 0 {
				if messageReactionDeltas[p.MessageID] == nil {
					messageReactionDeltas[p.MessageID] = make(map[string]int)
				}
				for emoji, d := range p.Deltas {
					messageReactionDeltas[p.MessageID][emoji] += d
				}
			}
		} else if e.Type == redis.EntityPOICounter {
			var p struct {
				POIID       int64 `json:"poi_id"`
				RatingSum   int64 `json:"rating_sum"`
				ReviewCount int   `json:"review_count"`
			}
			if err := json.Unmarshal(jsonBytes, &p); err == nil && p.POIID != 0 {
				d := poiCounterDeltas[p.POIID]
				d.ratingSum += p.RatingSum
				d.reviewCount += p.ReviewCount
				poiCounterDeltas[p.POIID] = d
			}
		}
	}

	// B. Exécution vers Procédures Stockées PostgreSQL (Cold Storage L3)
	for id, delta := range repostDeltas {
		if delta == 0 {
			continue
		}
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_post_repost($1, $2)", id, delta); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).PostID(id).Int("delta", delta).Msg("postgres_increment_post_repost_failed")
		}
	}
	for id, delta := range likeDeltas {
		if delta == 0 {
			continue
		}
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_post_like($1, $2)", id, delta); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).PostID(id).Operation("func_increment_post_like").Msg("postgres_counter_increment_failed")
		}
	}
	for id, delta := range commentDeltas {
		if delta == 0 {
			continue
		}
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_post_comment($1, $2)", id, delta); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).PostID(id).Operation("func_increment_post_comment").Msg("postgres_counter_increment_failed")
		}
	}
	for id, delta := range viewDeltas {
		if delta == 0 {
			continue
		}
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_post_view($1, $2)", id, delta); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).PostID(id).Operation("func_increment_post_view").Msg("postgres_counter_increment_failed")
		}
	}
	for id, delta := range commentLikeDeltas {
		if delta == 0 {
			continue
		}
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_comment_metrics($1, $2)", id, delta); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).CommentID(id).Operation("func_increment_comment_metrics").Msg("postgres_counter_increment_failed")
		}
	}

	// EXÉCUTION SÉPARÉE DES COMPTEURS DE SIGNALEMENT (L3)
	for id, delta := range postReportDeltas {
		if delta == 0 {
			continue
		}
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_post_report($1, $2)", id, delta); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).PostID(id).Operation("func_increment_post_report").Msg("postgres_counter_increment_failed")
		}
	}
	for id, delta := range commentReportDeltas {
		if delta == 0 {
			continue
		}
		// Appel de la procédure stockée spécifique aux commentaires
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_comment_report($1, $2)", id, delta); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).CommentID(id).Operation("func_increment_comment_report").Msg("postgres_counter_increment_failed")
		}
	}

	for id, sum := range telemetryDwellSum {
		if _, err := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_post_telemetry($1, $2, $3, $4)", id, sum, telemetryDwellSq[id], telemetryClicks[id]); err != nil {
			numan_log.Error(ctx).Err(err).Worker("postgres_batch").Dep(numan_log.DepPostgres).PostID(id).Operation("func_increment_post_telemetry").Msg("postgres_counter_increment_failed")
		}
	}
	for msgID, deltas := range messageReactionDeltas {
		validDeltas := make(map[string]int)
		for emoji, d := range deltas {
			if d != 0 {
				validDeltas[emoji] = d
			}
		}

		if len(validDeltas) > 0 {
			deltasJSON, err := json.Marshal(validDeltas)
			if err != nil {
				continue
			}
			if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT messaging.func_apply_reaction_delta($1, $2::jsonb)", msgID, string(deltasJSON)); errExec != nil {
				numan_log.Error(ctx).Err(errExec).Worker("postgres_batch").Dep(numan_log.DepPostgres).MessageID(msgID).Operation("func_apply_reaction_delta").Msg("postgres_counter_increment_failed")
			}
		}
	}
	for poiID, d := range poiCounterDeltas {
		if d.ratingSum == 0 && d.reviewCount == 0 {
			continue
		}
		if _, errExec := postgres.WriteDB().ExecContext(ctx, "SELECT content.func_increment_poi_counters($1, $2, $3)", poiID, d.ratingSum, d.reviewCount); errExec != nil {
			numan_log.Error(ctx).Err(errExec).Worker("postgres_batch").Dep(numan_log.DepPostgres).Int64("poi_id", poiID).Operation("func_increment_poi_counters").Msg("postgres_counter_increment_failed")
		}
	}
}
