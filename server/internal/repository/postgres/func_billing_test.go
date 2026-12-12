package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func int64Ptr(v int64) *int64 { return &v }

func sampleInvoiceCols() []string {
	return []string{
		"id", "invoice_number", "fiscal_year", "user_id", "customer_ref_hash", "customer_snapshot_json",
		"payment_id", "subscription_id", "provider", "external_ref_id", "currency",
		"net_amount_minor", "vat_amount_minor", "gross_amount_minor", "vat_rate_bps",
		"fx_rate_micros", "eur_net_amount_minor", "customer_country_code", "oss_applied",
		"franchise_applied", "legal_mention", "service_period_start_ms", "service_period_end_ms",
		"issued_at_ms", "settled_at_ms", "pdf_storage_key", "pdf_sha256", "archive_status",
		"retention_until_ms", "anonymized_at_ms", "created_at_ms",
	}
}

func sampleInvoiceRow() []driver.Value {
	return []driver.Value{
		int64(501), "FAC-2026-000001", int64(2026), int64(42), "cust_hash_42", `{"country":"FR"}`,
		int64(301), int64(201), "gocardless", "PM_EXT_1", "EUR",
		int64(833), int64(167), int64(1000), int64(2000),
		int64(1000000), int64(833), "FR", false,
		false, "", int64(1760000000000), int64(1762592000000),
		int64(1760000001000), int64(1760000000500), "invoices/2026/FAC-2026-000001.pdf", "abcd1234", "archived",
		int64(2075360001000), int64(0), int64(1760000001000),
	}
}

func sampleSubscriptionCols() []string {
	return []string{
		"id", "user_id", "provider", "plan_code", "price_id", "price_snapshot_json", "tier", "mode", "status", "mandate_id",
		"currency", "net_amount_minor", "vat_amount_minor", "gross_amount_minor",
		"vat_rate_bps", "tax_country_code", "oss_applied", "current_period_start_ms", "current_period_end_ms",
		"grace_until_ms", "cancel_at_period_end", "cancelled_at_ms", "next_retry_at_ms",
		"retry_count", "annual_renewal_notified_at_ms", "sepa_prenotified_at_ms",
		"version", "created_at_ms", "updated_at_ms",
	}
}

func sampleSubscriptionRow() []driver.Value {
	return []driver.Value{
		int64(201), int64(42), "gocardless", "plus_monthly", nil, `{}`, "plus", "recurring", "active", int64(101),
		"EUR", int64(833), int64(167), int64(1000),
		int64(2000), "FR", false, int64(1760000000000), int64(1762592000000),
		int64(0), false, int64(0), int64(0),
		int64(0), int64(0), int64(0),
		int64(2), int64(1760000000000), int64(1760000001000),
	}
}

func TestBillingPostgresStoredFunctionsAndCRUD(t *testing.T) {
	ctx := context.Background()

	t.Run("WithBillingTx_ClaimWebhook_And_AllocateDocumentNumber", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case query == "SELECT * FROM billing.func_claim_webhook_event($1, $2, $3, $4, $5, $6)":
				return test.NewMockRows([]string{"claimed"}, [][]driver.Value{{true}}), nil
			case query == "SELECT * FROM billing.func_allocate_document_number($1, $2)":
				return test.NewMockRows([]string{"doc_number", "seq_val"}, [][]driver.Value{{"FAC-2026-000001", int64(1)}}), nil
			default:
				return nil, sql.ErrNoRows
			}
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		err := WithBillingTx(ctx, func(tx *sql.Tx) error {
			claimed, err := FuncClaimWebhookEventTx(ctx, tx, "gocardless", "EV_1", "PM_1", "payment.settled", "sha256hex", 1760000000000)
			require.NoError(t, err)
			assert.True(t, claimed)

			docNum, seq, err := FuncAllocateDocumentNumberTx(ctx, tx, "FAC", 2026)
			require.NoError(t, err)
			assert.Equal(t, "FAC-2026-000001", docNum)
			assert.Equal(t, int64(1), seq)

			require.NoError(t, FuncMarkWebhookProcessedTx(ctx, tx, "gocardless", "EV_1", "processed", 1760000000500))
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("FuncGetUserEntitlementPG_Active_And_FallbackFree", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
				[][]driver.Value{{int64(42), "premium", "active", int64(1765000000000), int64(1760000001000)}},
			), nil
		}, nil)

		view, err := FuncGetUserEntitlementPG(ctx, 42)
		require.NoError(t, err)
		assert.Equal(t, int64(42), view.UserID)
		assert.Equal(t, billing_models.TierPremium, view.Tier)
		assert.Equal(t, billing_models.SubStatusActive, view.Status)
		assert.Equal(t, int64(1765000000000), view.ValidUntilMs)

		// Empty result returns canonical free entitlement
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"}, nil), nil
		}, nil)
		freeView, err := FuncGetUserEntitlementPG(ctx, 99)
		require.NoError(t, err)
		assert.Equal(t, billing_models.TierFree, freeView.Tier)
		assert.Equal(t, "none", freeView.Status)
	})

	t.Run("FuncIsIBANBlacklistedPG_And_BlacklistTx", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"blacklisted"}, [][]driver.Value{{true}}), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		blocked, err := FuncIsIBANBlacklistedPG(ctx, "iban_hash_xyz")
		require.NoError(t, err)
		assert.True(t, blocked)

		err = WithBillingTx(ctx, func(tx *sql.Tx) error {
			return FuncBlacklistIBANTx(ctx, tx, "iban_hash_xyz", "sepa_chargeback", int64Ptr(301), int64Ptr(42), 2075360000000)
		})
		require.NoError(t, err)
	})

	t.Run("FuncGetActiveVATRatePG_UpsertVATRate_And_FXRate", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if query == "SELECT * FROM billing.func_get_active_vat_rate($1, $2, $3)" {
				return test.NewMockRows(
					[]string{"id", "country_code", "rate_bps", "rate_type", "effective_from_ms", "effective_to_ms", "legislation_ref", "created_at_ms"},
					[][]driver.Value{{int64(1), "DE", int64(1900), "standard", int64(1735689600000), nil, "DE UStG §12(1)", int64(1735689600000)}},
				), nil
			}
			return test.NewMockRows(
				[]string{"id", "base_currency", "quote_currency", "rate_micros", "effective_date", "source", "provider", "series_key", "is_blended", "attribution_json", "retrieved_at_ms", "rounding_rule", "created_at_ms"},
				[][]driver.Value{{int64(2), "GBP", "EUR", int64(1175000), "2026-12-06", "ecb", billing_models.FXProviderFrankfurterECB, "frankfurter:v2:ecb:GBP/EUR", false, `[{"key":"ECB","rate":"1.175"}]`, int64(1765000000000), "half_up_integer_micros", int64(1765000000000)}},
			), nil
		}, nil)

		vat, err := FuncGetActiveVATRatePG(ctx, "DE", "standard", 1765000000000)
		require.NoError(t, err)
		assert.Equal(t, int64(1900), vat.RateBps)
		assert.Nil(t, vat.EffectiveToMs)

		fx, err := FuncGetLatestFXRatePG(ctx, "GBP", "EUR", "2026-12-06")
		require.NoError(t, err)
		assert.Equal(t, int64(1175000), fx.RateMicros)
		assert.Equal(t, billing_models.FXProviderFrankfurterECB, fx.Provider)
		assert.False(t, fx.IsBlended)
		assert.Equal(t, `[{"key":"ECB","rate":"1.175"}]`, fx.AttributionJSON)

		// Upsert VAT rate
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"id", "country_code", "rate_bps", "rate_type", "effective_from_ms", "effective_to_ms", "legislation_ref", "created_at_ms"},
				[][]driver.Value{{int64(5), "FR", int64(2000), "standard", int64(1735689600000), nil, "FR CGI Art. 278", int64(1765000000000)}},
			), nil
		}, nil)
		upserted, err := FuncUpsertVATRatePG(ctx, billing_models.VATRateRecord{
			CountryCode:     "FR",
			RateBps:         2000,
			RateType:        "standard",
			EffectiveFromMs: 1735689600000,
			LegislationRef:  "FR CGI Art. 278",
		})
		require.NoError(t, err)
		assert.Equal(t, int64(5), upserted.ID)
	})

	t.Run("RollingThresholds_EU_And_CH", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if query == "SELECT * FROM billing.func_get_rolling_eu_crossborder_eur_net($1)" {
				return test.NewMockRows([]string{"current_year_eur_minor", "prev_year_eur_minor"}, [][]driver.Value{{int64(850000), int64(420000)}}), nil
			}
			return test.NewMockRows([]string{"current_year_chf_minor"}, [][]driver.Value{{int64(5000000)}}), nil
		}, nil)

		currEU, prevEU, err := FuncGetRollingEUCrossBorderNetPG(ctx, 2026)
		require.NoError(t, err)
		assert.Equal(t, int64(850000), currEU)
		assert.Equal(t, int64(420000), prevEU)

		currCH, err := FuncGetRollingCHTurnoverPG(ctx, 2026)
		require.NoError(t, err)
		assert.Equal(t, int64(5000000), currCH)
	})

	t.Run("Subscriptions_Invoices_AccountingExport_And_GDPRAnonymize", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch query {
			case "SELECT * FROM billing.func_get_user_active_subscription($1)":
				return test.NewMockRows(sampleSubscriptionCols(), [][]driver.Value{sampleSubscriptionRow()}), nil
			case "SELECT * FROM billing.func_list_user_invoices($1, $2, $3)":
				return test.NewMockRows(sampleInvoiceCols(), [][]driver.Value{sampleInvoiceRow()}), nil
			case "SELECT * FROM billing.func_get_invoice_by_id($1)":
				return test.NewMockRows(sampleInvoiceCols(), [][]driver.Value{sampleInvoiceRow()}), nil
			case "SELECT * FROM billing.func_list_accounting_export($1, $2, $3)":
				return test.NewMockRows(
					[]string{
						"document_type", "document_number", "original_invoice_ref", "settled_at_ms", "issued_at_ms",
						"currency", "net_amount_minor", "vat_amount_minor", "vat_rate_bps", "gross_amount_minor",
						"fx_rate_micros", "eur_net_amount_minor", "customer_country_code", "oss_applied",
						"franchise_applied", "provider", "external_ref_id",
					},
					[][]driver.Value{{
						"invoice", "FAC-2026-000001", "", int64(1760000000500), int64(1760000001000),
						"EUR", int64(833), int64(167), int64(2000), int64(1000),
						int64(1000000), int64(833), "FR", false,
						false, "gocardless", "PM_EXT_1",
					}},
				), nil
			case "SELECT * FROM billing.func_anonymize_user_billing_records($1, $2)":
				return test.NewMockRows(
					[]string{"invoices_anonymized", "credit_notes_anonymized", "consents_decoupled"},
					[][]driver.Value{{int64(3), int64(1), int64(2)}},
				), nil
			default:
				return nil, sql.ErrNoRows
			}
		}, nil)

		sub, err := FuncGetUserSubscriptionPG(ctx, 42)
		require.NoError(t, err)
		assert.Equal(t, int64(201), sub.ID)
		assert.Equal(t, billing_models.TierPlus, sub.Tier)

		invs, err := FuncListUserInvoicesPG(ctx, 42, 20, 0)
		require.NoError(t, err)
		require.Len(t, invs, 1)
		assert.Equal(t, "FAC-2026-000001", invs[0].InvoiceNumber)

		inv, err := FuncGetInvoiceByIDPG(ctx, 501)
		require.NoError(t, err)
		assert.Equal(t, int64(501), inv.ID)

		exportRows, err := FuncListAccountingExportPG(ctx, 1759000000000, 1765000000000, false)
		require.NoError(t, err)
		require.Len(t, exportRows, 1)
		assert.Equal(t, "FAC-2026-000001", exportRows[0].DocumentNumber)

		err = WithBillingTx(ctx, func(tx *sql.Tx) error {
			invN, cnN, consN, errAnon := FuncAnonymizeUserBillingRecordsTx(ctx, tx, 42, 1765000000000)
			require.NoError(t, errAnon)
			assert.Equal(t, int64(3), invN)
			assert.Equal(t, int64(1), cnN)
			assert.Equal(t, int64(2), consN)
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("ReconciliationQueries", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(sampleSubscriptionCols(), [][]driver.Value{sampleSubscriptionRow()}), nil
		}, nil)

		list, err := FuncListExpiredGraceSubscriptionsPG(ctx, 1765000000000, 50)
		require.NoError(t, err)
		require.Len(t, list, 1)

		list2, err := FuncListRetryDueSubscriptionsPG(ctx, 1765000000000, 3, 50)
		require.NoError(t, err)
		require.Len(t, list2, 1)

		list3, err := FuncListExpiredSubscriptionsPG(ctx, 1765000000000, 50)
		require.NoError(t, err)
		require.Len(t, list3, 1)

		list4, err := FuncListAnnualRenewalReminderDuePG(ctx, 1762000000000, 1763000000000, 50)
		require.NoError(t, err)
		require.Len(t, list4, 1)

		list5, err := FuncListSEPAPrenotificationDuePG(ctx, 1762000000000, 1763000000000, 50)
		require.NoError(t, err)
		require.Len(t, list5, 1)
	})

	t.Run("ValidationErrors_And_ImmutableArchiveConflict", func(t *testing.T) {
		_, err := FuncGetInvoiceByIDPG(ctx, 0)
		test.AssertBadRequestError_Postgres(t, err)

		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return nil, numan_error.New("billing.invoices archive metadata cannot be modified once archived")
		})
		err = FuncUpdateInvoiceArchivePG(ctx, 501, "k", "sha", "archived")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusConflict, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeBillingInvoiceImmutable, appErr.Code)
	})
}
