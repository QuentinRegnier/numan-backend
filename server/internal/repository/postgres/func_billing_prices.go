package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/google/uuid"
)

func toSQLNullString(s string) sql.NullString {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func toSQLNullInt32(n int) sql.NullInt32 {
	if n <= 0 {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: int32(n), Valid: true}
}

func scanPriceRow(scanner interface{ Scan(...any) error }) (billing_models.PriceRecord, error) {
	var (
		out      billing_models.PriceRecord
		interval sql.NullString
		intCount sql.NullInt32
		gbp      sql.NullInt64
		chf      sql.NullInt64
	)
	if err := scanner.Scan(
		&out.ID,
		&out.Name,
		&out.Description,
		&out.PriceType,
		&out.Active,
		&interval,
		&intCount,
		&out.AmountEURMinor,
		&gbp,
		&chf,
		&out.AutoConvert,
		&out.RoundingPolicy,
		&out.Version,
		&out.DeactivatedAtMs,
		&out.DeactivationReason,
		&out.CreatedByUserID,
		&out.UpdatedByUserID,
		&out.CreatedAtMs,
		&out.UpdatedAtMs,
	); err != nil {
		return billing_models.PriceRecord{}, err
	}
	if interval.Valid {
		out.BillingInterval = interval.String
	}
	if intCount.Valid {
		out.BillingIntervalCount = int(intCount.Int32)
	}
	out.AmountGBPMinor = nullableInt64Ptr(gbp)
	out.AmountCHFMinor = nullableInt64Ptr(chf)
	return out, nil
}

// FuncInsertPriceTx inserts a new multi-currency price catalog entry inside an active ACID transaction.
// Generates a stable RFC 4122 UUID if rec.ID is empty.
func FuncInsertPriceTx(ctx context.Context, tx *sql.Tx, rec billing_models.PriceRecord) (billing_models.PriceRecord, error) {
	if tx == nil {
		return billing_models.PriceRecord{}, billingNilTxErr()
	}
	priceID := strings.TrimSpace(rec.ID)
	if priceID == "" {
		priceID = uuid.NewString()
	} else if !billing_models.IsValidPriceUUID(priceID) {
		return billing_models.PriceRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid UUID price id is required.", nil)
	}
	rounding := strings.ToLower(strings.TrimSpace(rec.RoundingPolicy))
	if rounding == "" {
		rounding = billing_models.RoundingPolicyHalfUp
	}

	const query = `
		INSERT INTO billing.prices (
			id, name, description, price_type, active,
			billing_interval, billing_interval_count,
			amount_eur_minor, amount_gbp_minor, amount_chf_minor,
			auto_convert, rounding_policy, version,
			deactivated_at_ms, deactivation_reason,
			created_by_user_id, updated_by_user_id,
			created_at_ms, updated_at_ms
		) VALUES (
			$1::uuid, $2, $3, $4, $5,
			$6, $7,
			$8, $9, $10,
			$11, $12, 1,
			0, '',
			$13, $14,
			util.now_ms(), util.now_ms()
		)
		RETURNING id::text, name, description, price_type, active,
		          billing_interval, billing_interval_count,
		          amount_eur_minor, amount_gbp_minor, amount_chf_minor,
		          auto_convert, rounding_policy, version,
		          deactivated_at_ms, deactivation_reason,
		          created_by_user_id, updated_by_user_id,
		          created_at_ms, updated_at_ms`

	row := tx.QueryRowContext(
		ctx,
		query,
		priceID,
		strings.TrimSpace(rec.Name),
		strings.TrimSpace(rec.Description),
		strings.ToLower(strings.TrimSpace(rec.PriceType)),
		rec.Active,
		toSQLNullString(strings.ToLower(rec.BillingInterval)),
		toSQLNullInt32(rec.BillingIntervalCount),
		rec.AmountEURMinor,
		toSQLNullInt64(rec.AmountGBPMinor),
		toSQLNullInt64(rec.AmountCHFMinor),
		rec.AutoConvert,
		rounding,
		rec.CreatedByUserID,
		rec.UpdatedByUserID,
	)
	out, err := scanPriceRow(row)
	if err != nil {
		return billing_models.PriceRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert billing price catalog entry.",
			err,
		)
	}
	return out, nil
}

// FuncGetPriceByIDPG fetches an authoritative price catalog entry by UUID from the Read pool.
func FuncGetPriceByIDPG(ctx context.Context, priceID string) (*billing_models.PriceRecord, error) {
	id := strings.TrimSpace(priceID)
	if !billing_models.IsValidPriceUUID(id) {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID is required.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}

	const query = `
		SELECT id::text, name, description, price_type, active,
		       billing_interval, billing_interval_count,
		       amount_eur_minor, amount_gbp_minor, amount_chf_minor,
		       auto_convert, rounding_policy, version,
		       deactivated_at_ms, deactivation_reason,
		       created_by_user_id, updated_by_user_id,
		       created_at_ms, updated_at_ms
		FROM billing.prices
		WHERE id = $1::uuid`

	out, err := scanPriceRow(db.QueryRowContext(ctx, query, id))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing price not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch billing price.",
			err,
		)
	}
	return &out, nil
}

// FuncGetPriceByIDForUpdateTx locks a price row FOR UPDATE inside a write transaction.
func FuncGetPriceByIDForUpdateTx(ctx context.Context, tx *sql.Tx, priceID string) (*billing_models.PriceRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	id := strings.TrimSpace(priceID)
	if !billing_models.IsValidPriceUUID(id) {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID is required.", nil)
	}

	const query = `
		SELECT id::text, name, description, price_type, active,
		       billing_interval, billing_interval_count,
		       amount_eur_minor, amount_gbp_minor, amount_chf_minor,
		       auto_convert, rounding_policy, version,
		       deactivated_at_ms, deactivation_reason,
		       created_by_user_id, updated_by_user_id,
		       created_at_ms, updated_at_ms
		FROM billing.prices
		WHERE id = $1::uuid
		FOR UPDATE`

	out, err := scanPriceRow(tx.QueryRowContext(ctx, query, id))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing price not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lock billing price for update.",
			err,
		)
	}
	return &out, nil
}

// FuncUpdatePriceTx atomically updates a price catalog entry with optimistic concurrency control
// (WHERE id = $1 AND version = $2), incrementing version by 1. Returns 409 Conflict if version drifted.
func FuncUpdatePriceTx(ctx context.Context, tx *sql.Tx, rec billing_models.PriceRecord, expectedVersion int64) (billing_models.PriceRecord, error) {
	if tx == nil {
		return billing_models.PriceRecord{}, billingNilTxErr()
	}
	id := strings.TrimSpace(rec.ID)
	if !billing_models.IsValidPriceUUID(id) || expectedVersion <= 0 {
		return billing_models.PriceRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID and positive expected_version are required.", nil)
	}
	rounding := strings.ToLower(strings.TrimSpace(rec.RoundingPolicy))
	if rounding == "" {
		rounding = billing_models.RoundingPolicyHalfUp
	}

	const query = `
		UPDATE billing.prices
		SET name = $3,
		    description = $4,
		    price_type = $5,
		    billing_interval = $6,
		    billing_interval_count = $7,
		    amount_eur_minor = $8,
		    amount_gbp_minor = $9,
		    amount_chf_minor = $10,
		    auto_convert = $11,
		    rounding_policy = $12,
		    updated_by_user_id = $13,
		    version = version + 1,
		    updated_at_ms = util.now_ms()
		WHERE id = $1::uuid
		  AND version = $2
		RETURNING id::text, name, description, price_type, active,
		          billing_interval, billing_interval_count,
		          amount_eur_minor, amount_gbp_minor, amount_chf_minor,
		          auto_convert, rounding_policy, version,
		          deactivated_at_ms, deactivation_reason,
		          created_by_user_id, updated_by_user_id,
		          created_at_ms, updated_at_ms`

	row := tx.QueryRowContext(
		ctx,
		query,
		id,
		expectedVersion,
		strings.TrimSpace(rec.Name),
		strings.TrimSpace(rec.Description),
		strings.ToLower(strings.TrimSpace(rec.PriceType)),
		toSQLNullString(strings.ToLower(rec.BillingInterval)),
		toSQLNullInt32(rec.BillingIntervalCount),
		rec.AmountEURMinor,
		toSQLNullInt64(rec.AmountGBPMinor),
		toSQLNullInt64(rec.AmountCHFMinor),
		rec.AutoConvert,
		rounding,
		rec.UpdatedByUserID,
	)
	out, err := scanPriceRow(row)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return billing_models.PriceRecord{}, numan_error.NewConflict(
				numan_error.CodeConflict,
				"Billing price update conflict: price was modified concurrently.",
				err,
			)
		}
		return billing_models.PriceRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update billing price.",
			err,
		)
	}
	return out, nil
}

// FuncDeactivatePriceTx marks a catalog price inactive inside an ACID transaction,
// optionally enforcing expectedVersion > 0 optimistic concurrency control.
func FuncDeactivatePriceTx(
	ctx context.Context,
	tx *sql.Tx,
	priceID string,
	expectedVersion int64,
	actorUserID int64,
	reason string,
	deactivatedAtMs int64,
) (billing_models.PriceRecord, error) {
	if tx == nil {
		return billing_models.PriceRecord{}, billingNilTxErr()
	}
	id := strings.TrimSpace(priceID)
	if !billing_models.IsValidPriceUUID(id) {
		return billing_models.PriceRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID is required.", nil)
	}

	const query = `
		UPDATE billing.prices
		SET active = false,
		    deactivated_at_ms = $3,
		    deactivation_reason = $4,
		    updated_by_user_id = $5,
		    version = version + 1,
		    updated_at_ms = util.now_ms()
		WHERE id = $1::uuid
		  AND ($2 = 0 OR version = $2)
		RETURNING id::text, name, description, price_type, active,
		          billing_interval, billing_interval_count,
		          amount_eur_minor, amount_gbp_minor, amount_chf_minor,
		          auto_convert, rounding_policy, version,
		          deactivated_at_ms, deactivation_reason,
		          created_by_user_id, updated_by_user_id,
		          created_at_ms, updated_at_ms`

	row := tx.QueryRowContext(ctx, query, id, expectedVersion, deactivatedAtMs, strings.TrimSpace(reason), actorUserID)
	out, err := scanPriceRow(row)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			if expectedVersion == 0 {
				return billing_models.PriceRecord{}, numan_error.NewNotFound(
					numan_error.CodeNotFound,
					"Billing price not found.",
					err,
				)
			}
			return billing_models.PriceRecord{}, numan_error.NewConflict(
				numan_error.CodeConflict,
				"Billing price deactivation conflict: version mismatch or missing price.",
				err,
			)
		}
		return billing_models.PriceRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to deactivate billing price.",
			err,
		)
	}
	return out, nil
}

// FuncListPricesPG lists catalog prices with optional active/type filtering and pagination.
func FuncListPricesPG(ctx context.Context, activeOnly *bool, priceType string, limit, offset int) ([]billing_models.PriceRecord, error) {
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	pt := strings.ToLower(strings.TrimSpace(priceType))
	activeFilter := -1
	if activeOnly != nil {
		if *activeOnly {
			activeFilter = 1
		} else {
			activeFilter = 0
		}
	}

	const query = `
		SELECT id::text, name, description, price_type, active,
		       billing_interval, billing_interval_count,
		       amount_eur_minor, amount_gbp_minor, amount_chf_minor,
		       auto_convert, rounding_policy, version,
		       deactivated_at_ms, deactivation_reason,
		       created_by_user_id, updated_by_user_id,
		       created_at_ms, updated_at_ms
		FROM billing.prices
		WHERE ($1 = -1 OR ($1 = 1 AND active = true) OR ($1 = 0 AND active = false))
		  AND ($2 = '' OR price_type = $2)
		ORDER BY created_at_ms DESC, id ASC
		LIMIT $3 OFFSET $4`

	rows, err := db.QueryContext(ctx, query, activeFilter, pt, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list billing prices.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_prices_list_rows_close_failed")
		}
	}()

	res := make([]billing_models.PriceRecord, 0, limit)
	for rows.Next() {
		item, errScan := scanPriceRow(rows)
		if errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan billing price row.",
				errScan,
			)
		}
		res = append(res, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Error iterating billing price rows.",
			errRows,
		)
	}
	return res, nil
}

// FuncInsertPriceAuditTx records an immutable administrative audit event inside the same transaction
// as the corresponding billing.prices create/update/deactivate mutation.
func FuncInsertPriceAuditTx(ctx context.Context, tx *sql.Tx, ev billing_models.PriceAuditEvent) error {
	if tx == nil {
		return billingNilTxErr()
	}
	prevJSON := strings.TrimSpace(ev.PreviousState)
	if prevJSON == "" {
		prevJSON = "{}"
	}
	newJSON := strings.TrimSpace(ev.NewState)
	if newJSON == "" {
		newJSON = "{}"
	}

	const query = `
		INSERT INTO billing.price_audit_events (
			price_id, actor_user_id, action, previous_state, new_state, reason, created_at_ms
		) VALUES ($1::uuid, $2, $3, $4::jsonb, $5::jsonb, $6, $7)`

	if _, err := tx.ExecContext(
		ctx,
		query,
		strings.TrimSpace(ev.PriceID),
		ev.ActorUserID,
		strings.TrimSpace(ev.Action),
		prevJSON,
		newJSON,
		strings.TrimSpace(ev.Reason),
		ev.CreatedAtMs,
	); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to persist billing price audit event.",
			err,
		)
	}
	return nil
}

// FuncInsertPriceCacheOutboxTx durably records a pending Redis invalidation event inside the
// SAME PostgreSQL transaction as the corresponding billing.prices mutation so a post-commit crash
// or Redis outage can never leave stale cache entries unrecoverable.
func FuncInsertPriceCacheOutboxTx(ctx context.Context, tx *sql.Tx, ev billing_models.PriceCacheOutboxEvent) (billing_models.PriceCacheOutboxEvent, error) {
	if tx == nil {
		return billing_models.PriceCacheOutboxEvent{}, billingNilTxErr()
	}
	const query = `
		INSERT INTO billing.price_cache_outbox (
			price_id, price_version, action, created_at_ms, processed_at_ms, attempts, last_error
		) VALUES ($1::uuid, $2, $3, $4, 0, 0, '')
		RETURNING id, price_id::text, price_version, action, created_at_ms, processed_at_ms, attempts, last_error`

	var out billing_models.PriceCacheOutboxEvent
	if err := tx.QueryRowContext(
		ctx,
		query,
		strings.TrimSpace(ev.PriceID),
		ev.PriceVersion,
		strings.TrimSpace(ev.Action),
		ev.CreatedAtMs,
	).Scan(
		&out.ID,
		&out.PriceID,
		&out.PriceVersion,
		&out.Action,
		&out.CreatedAtMs,
		&out.ProcessedAtMs,
		&out.Attempts,
		&out.LastError,
	); err != nil {
		return billing_models.PriceCacheOutboxEvent{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert billing price cache outbox event.",
			err,
		)
	}
	return out, nil
}

// FuncListPendingPriceCacheOutboxPG fetches pending (unprocessed) price cache invalidation outbox
// rows ordered oldest-first for crash/outage reconciliation.
func FuncListPendingPriceCacheOutboxPG(ctx context.Context, limit int) ([]billing_models.PriceCacheOutboxEvent, error) {
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	const query = `
		SELECT id, price_id::text, price_version, action, created_at_ms, processed_at_ms, attempts, last_error
		FROM billing.price_cache_outbox
		WHERE processed_at_ms = 0
		ORDER BY id ASC
		LIMIT $1`

	rows, err := db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list pending billing price cache outbox events.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_prices_list_rows_close_failed")
		}
	}()

	out := make([]billing_models.PriceCacheOutboxEvent, 0, limit)
	for rows.Next() {
		var item billing_models.PriceCacheOutboxEvent
		if errScan := rows.Scan(
			&item.ID,
			&item.PriceID,
			&item.PriceVersion,
			&item.Action,
			&item.CreatedAtMs,
			&item.ProcessedAtMs,
			&item.Attempts,
			&item.LastError,
		); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan billing price cache outbox row.",
				errScan,
			)
		}
		out = append(out, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Error iterating billing price cache outbox rows.",
			errRows,
		)
	}
	return out, nil
}

// FuncMarkPriceCacheOutboxProcessedPG marks an outbox entry processed after Redis invalidation & Pub/Sub succeed.
func FuncMarkPriceCacheOutboxProcessedPG(ctx context.Context, outboxID int64, processedAtMs int64) error {
	if outboxID <= 0 {
		return nil
	}
	db := infradb.WriteDB()
	if db == nil {
		return billingNilDBErr("write")
	}
	const query = `
		UPDATE billing.price_cache_outbox
		SET processed_at_ms = $2,
		    attempts = attempts + 1,
		    last_error = ''
		WHERE id = $1
		  AND processed_at_ms = 0`
	if _, err := db.ExecContext(ctx, query, outboxID, processedAtMs); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to mark billing price cache outbox event processed.",
			err,
		)
	}
	return nil
}

// FuncRecordPriceCacheOutboxFailurePG increments attempts and records the latest error while leaving
// processed_at_ms = 0 so the reconciler retries invalidation until Redis converges.
func FuncRecordPriceCacheOutboxFailurePG(ctx context.Context, outboxID int64, errMsg string) error {
	if outboxID <= 0 {
		return nil
	}
	db := infradb.WriteDB()
	if db == nil {
		return billingNilDBErr("write")
	}
	trimmedErr := strings.TrimSpace(errMsg)
	if len(trimmedErr) > 512 {
		trimmedErr = trimmedErr[:512]
	}
	const query = `
		UPDATE billing.price_cache_outbox
		SET attempts = attempts + 1,
		    last_error = $2
		WHERE id = $1
		  AND processed_at_ms = 0`
	if _, err := db.ExecContext(ctx, query, outboxID, trimmedErr); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to record billing price cache outbox failure.",
			err,
		)
	}
	return nil
}
