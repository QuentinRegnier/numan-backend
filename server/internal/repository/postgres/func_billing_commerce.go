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
	"github.com/lib/pq"
)

const productSelectCols = `
	id::text, sku, kind, name, description, plan_code, price_id::text, active,
	metadata_json::text, created_at_ms, updated_at_ms`

func scanProductRow(scanner interface{ Scan(dest ...any) error }) (billing_models.ProductRecord, error) {
	var (
		rec     billing_models.ProductRecord
		priceID sql.NullString
	)
	if err := scanner.Scan(
		&rec.ID,
		&rec.SKU,
		&rec.Kind,
		&rec.Name,
		&rec.Description,
		&rec.PlanCode,
		&priceID,
		&rec.Active,
		&rec.MetadataJSON,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	); err != nil {
		return billing_models.ProductRecord{}, err
	}
	rec.PriceID = nullableStringPtr(priceID)
	return rec, nil
}

// FuncUpsertProductTx creates or updates a product in billing.products by SKU (or ID).
func FuncUpsertProductTx(ctx context.Context, tx *sql.Tx, rec billing_models.ProductRecord) (billing_models.ProductRecord, error) {
	if tx == nil {
		return billing_models.ProductRecord{}, billingNilTxErr()
	}
	const query = `
		INSERT INTO billing.products (
			id, sku, kind, name, description, plan_code, price_id, active,
			metadata_json, created_at_ms, updated_at_ms
		) VALUES (
			$1::uuid, trim($2), lower(trim($3)), trim($4), $5, trim($6), $7::uuid, $8,
			$9::jsonb, util.now_ms(), util.now_ms()
		)
		ON CONFLICT (sku) DO UPDATE
		SET kind = EXCLUDED.kind,
		    name = EXCLUDED.name,
		    description = EXCLUDED.description,
		    plan_code = EXCLUDED.plan_code,
		    price_id = EXCLUDED.price_id,
		    active = EXCLUDED.active,
		    metadata_json = EXCLUDED.metadata_json,
		    updated_at_ms = util.now_ms()
		RETURNING ` + productSelectCols

	out, err := scanProductRow(tx.QueryRowContext(
		ctx,
		query,
		strings.TrimSpace(rec.ID),
		rec.SKU,
		rec.Kind,
		rec.Name,
		rec.Description,
		rec.PlanCode,
		toSQLNullStringPtr(rec.PriceID),
		rec.Active,
		normalizeJSONBObject(rec.MetadataJSON),
	))
	if err != nil {
		return billing_models.ProductRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to upsert billing product.",
			err,
		)
	}
	return out, nil
}

// FuncListProductsPG lists catalog products with optional kind and active-only filters.
func FuncListProductsPG(ctx context.Context, kind string, activeOnly bool, limit, offset int) ([]billing_models.ProductRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + productSelectCols + `
		FROM billing.products
		WHERE ($1 = '' OR kind = lower(trim($1)))
		  AND ($2 = false OR active = true)
		ORDER BY created_at_ms DESC, sku ASC
		LIMIT $3 OFFSET $4`

	rows, err := db.QueryContext(ctx, query, strings.TrimSpace(kind), activeOnly, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list billing products.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_products_rows_close_failed")
		}
	}()

	results := make([]billing_models.ProductRecord, 0)
	for rows.Next() {
		rec, scanErr := scanProductRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan billing product.",
				scanErr,
			)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating billing products.",
			err,
		)
	}
	return results, nil
}

const orderSelectCols = `
	id, order_number, user_id, checkout_id, payment_id, status, currency,
	net_amount_minor, vat_amount_minor, gross_amount_minor, tax_country_code,
	metadata_json::text, fulfilled_at_ms, created_at_ms, updated_at_ms`

func scanOrderRow(scanner interface{ Scan(dest ...any) error }) (billing_models.OrderRecord, error) {
	var (
		rec        billing_models.OrderRecord
		uid        sql.NullInt64
		checkoutID sql.NullInt64
		paymentID  sql.NullInt64
	)
	if err := scanner.Scan(
		&rec.ID,
		&rec.OrderNumber,
		&uid,
		&checkoutID,
		&paymentID,
		&rec.Status,
		&rec.Currency,
		&rec.NetAmountMinor,
		&rec.VATAmountMinor,
		&rec.GrossAmountMinor,
		&rec.TaxCountryCode,
		&rec.MetadataJSON,
		&rec.FulfilledAtMs,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	); err != nil {
		return billing_models.OrderRecord{}, err
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.CheckoutID = nullableInt64Ptr(checkoutID)
	rec.PaymentID = nullableInt64Ptr(paymentID)
	return rec, nil
}

// FuncCreateOrderTx inserts an order and its order_items atomically inside tx.
func FuncCreateOrderTx(ctx context.Context, tx *sql.Tx, order billing_models.OrderRecord, items []billing_models.OrderItemRecord) (billing_models.OrderRecord, error) {
	if tx == nil {
		return billing_models.OrderRecord{}, billingNilTxErr()
	}
	const orderQuery = `
		INSERT INTO billing.orders (
			order_number, user_id, checkout_id, payment_id, status, currency,
			net_amount_minor, vat_amount_minor, gross_amount_minor, tax_country_code,
			metadata_json, fulfilled_at_ms, created_at_ms, updated_at_ms
		) VALUES (
			trim($1), $2, $3, $4, trim($5), upper(trim($6)),
			$7, $8, $9, upper(trim($10)),
			$11::jsonb, $12, util.now_ms(), util.now_ms()
		)
		RETURNING ` + orderSelectCols

	out, err := scanOrderRow(tx.QueryRowContext(
		ctx,
		orderQuery,
		order.OrderNumber,
		toSQLNullInt64(order.UserID),
		toSQLNullInt64(order.CheckoutID),
		toSQLNullInt64(order.PaymentID),
		order.Status,
		order.Currency,
		order.NetAmountMinor,
		order.VATAmountMinor,
		order.GrossAmountMinor,
		order.TaxCountryCode,
		normalizeJSONBObject(order.MetadataJSON),
		order.FulfilledAtMs,
	))
	if err != nil {
		return billing_models.OrderRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert billing order.",
			err,
		)
	}

	const itemQuery = `
		INSERT INTO billing.order_items (
			order_id, product_id, price_id, sku, title, quantity,
			unit_gross_minor, net_amount_minor, vat_amount_minor, gross_amount_minor,
			vat_rate_bps, metadata_json, created_at_ms
		) VALUES (
			$1, $2::uuid, $3::uuid, trim($4), trim($5), $6,
			$7, $8, $9, $10,
			$11, $12::jsonb, util.now_ms()
		)
		RETURNING id, order_id, product_id::text, price_id::text, sku, title, quantity,
			unit_gross_minor, net_amount_minor, vat_amount_minor, gross_amount_minor,
			vat_rate_bps, metadata_json::text, created_at_ms`

	out.Items = make([]billing_models.OrderItemRecord, 0, len(items))
	for _, it := range items {
		var (
			saved   billing_models.OrderItemRecord
			prodID  sql.NullString
			priceID sql.NullString
		)
		if errItem := tx.QueryRowContext(
			ctx,
			itemQuery,
			out.ID,
			toSQLNullStringPtr(it.ProductID),
			toSQLNullStringPtr(it.PriceID),
			it.SKU,
			it.Title,
			it.Quantity,
			it.UnitGrossMinor,
			it.NetAmountMinor,
			it.VATAmountMinor,
			it.GrossAmountMinor,
			it.VATRateBps,
			normalizeJSONBObject(it.MetadataJSON),
		).Scan(
			&saved.ID,
			&saved.OrderID,
			&prodID,
			&priceID,
			&saved.SKU,
			&saved.Title,
			&saved.Quantity,
			&saved.UnitGrossMinor,
			&saved.NetAmountMinor,
			&saved.VATAmountMinor,
			&saved.GrossAmountMinor,
			&saved.VATRateBps,
			&saved.MetadataJSON,
			&saved.CreatedAtMs,
		); errItem != nil {
			return billing_models.OrderRecord{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to insert billing order item.",
				errItem,
			)
		}
		saved.ProductID = nullableStringPtr(prodID)
		saved.PriceID = nullableStringPtr(priceID)
		out.Items = append(out.Items, saved)
	}
	return out, nil
}

// FuncUpdateOrderStatusByCheckoutTx transitions an order linked to checkoutID (and attaches paymentID).
func FuncUpdateOrderStatusByCheckoutTx(ctx context.Context, tx *sql.Tx, checkoutID int64, paymentID *int64, status string, fulfilledAtMs int64) error {
	if tx == nil {
		return billingNilTxErr()
	}
	if checkoutID <= 0 {
		return nil
	}
	const query = `
		UPDATE billing.orders
		SET payment_id = COALESCE($2, payment_id),
		    status = trim($3),
		    fulfilled_at_ms = CASE WHEN $4 > 0 AND fulfilled_at_ms = 0 THEN $4 ELSE fulfilled_at_ms END,
		    updated_at_ms = util.now_ms()
		WHERE checkout_id = $1`
	if _, err := tx.ExecContext(ctx, query, checkoutID, toSQLNullInt64(paymentID), status, fulfilledAtMs); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update billing order status by checkout.",
			err,
		)
	}
	return nil
}

// FuncUpdateOrderStatusByPaymentTx transitions an order linked to paymentID (e.g. refunded / partially_refunded).
func FuncUpdateOrderStatusByPaymentTx(ctx context.Context, tx *sql.Tx, paymentID int64, status string) error {
	if tx == nil {
		return billingNilTxErr()
	}
	if paymentID <= 0 {
		return nil
	}
	const query = `
		UPDATE billing.orders
		SET status = trim($2),
		    updated_at_ms = util.now_ms()
		WHERE payment_id = $1`
	if _, err := tx.ExecContext(ctx, query, paymentID, status); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update billing order status by payment.",
			err,
		)
	}
	return nil
}

// FuncListOrdersPG lists orders (filtered by userID when > 0, or all orders when userID == 0 for admin) with line items.
func FuncListOrdersPG(ctx context.Context, userID int64, limit, offset int) ([]billing_models.OrderRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + orderSelectCols + `
		FROM billing.orders
		WHERE ($1 <= 0 OR user_id = $1)
		ORDER BY created_at_ms DESC, id DESC
		LIMIT $2 OFFSET $3`

	rows, err := db.QueryContext(ctx, query, userID, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list billing orders.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_orders_rows_close_failed")
		}
	}()

	orders := make([]billing_models.OrderRecord, 0)
	orderIDs := make([]int64, 0)
	idxByID := make(map[int64]int)
	for rows.Next() {
		rec, scanErr := scanOrderRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan billing order.",
				scanErr,
			)
		}
		idxByID[rec.ID] = len(orders)
		orderIDs = append(orderIDs, rec.ID)
		orders = append(orders, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating billing orders.",
			err,
		)
	}
	if len(orderIDs) == 0 {
		return orders, nil
	}

	const itemsQuery = `
		SELECT id, order_id, product_id::text, price_id::text, sku, title, quantity,
			unit_gross_minor, net_amount_minor, vat_amount_minor, gross_amount_minor,
			vat_rate_bps, metadata_json::text, created_at_ms
		FROM billing.order_items
		WHERE order_id = ANY($1)
		ORDER BY id ASC`

	itemRows, errItems := db.QueryContext(ctx, itemsQuery, pq.Array(orderIDs))
	if errItems != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to load billing order items.",
			errItems,
		)
	}
	defer func() {
		if closeErr := itemRows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_order_items_rows_close_failed")
		}
	}()

	for itemRows.Next() {
		var (
			it      billing_models.OrderItemRecord
			prodID  sql.NullString
			priceID sql.NullString
		)
		if scanErr := itemRows.Scan(
			&it.ID,
			&it.OrderID,
			&prodID,
			&priceID,
			&it.SKU,
			&it.Title,
			&it.Quantity,
			&it.UnitGrossMinor,
			&it.NetAmountMinor,
			&it.VATAmountMinor,
			&it.GrossAmountMinor,
			&it.VATRateBps,
			&it.MetadataJSON,
			&it.CreatedAtMs,
		); scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan billing order item.",
				scanErr,
			)
		}
		it.ProductID = nullableStringPtr(prodID)
		it.PriceID = nullableStringPtr(priceID)
		if idx, ok := idxByID[it.OrderID]; ok {
			orders[idx].Items = append(orders[idx].Items, it)
		}
	}
	if err := itemRows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating billing order items.",
			err,
		)
	}
	return orders, nil
}
