# Numan European Payment Platform — Production Validation Plan

> **Document Purpose:** Exhaustive test specification for all infrastructure, database, storage, PSP sandbox, Kubernetes, security, performance, and external legal/tax validations that **cannot** be proven by local unit/fake tests and **must** be executed against real staging/sandbox infrastructure before any production cutover.
>
> **Execution Status:** **ALL SCENARIOS IN THIS DOCUMENT ARE `NOT EXECUTED`** as of this phase. Local deterministic Go tests validate internal architecture and business algorithms only; they do **not** prove PostgreSQL constraint/lock semantics, MinIO WORM compliance, live PSP wire parity, Kubernetes zero-downtime rollouts, or legal compliance.

---

## Global Scenario Template Legend

Every test scenario below provides all 12 mandatory fields so any engineer or validation agent can execute it deterministically without guessing:
1. **Unique ID** | 2. **Domain** | 3. **Objective** | 4. **Prerequisites** | 5. **Environment** | 6. **Required Data** | 7. **Detailed Procedure** | 8. **Expected Result** | 9. **Acceptance Criteria** | 10. **Severity if Failed** | 11. **External Dependencies** | 12. **Status**

---

## Section A — Real PostgreSQL 16 Tests

### `PG-01` — Clean Database Full Schema Initialization (`server/schema.sql`, Verifying H1)
- **Domain:** PostgreSQL 16 / Schema & DDL
- **Objective:** Prove `server/schema.sql` applies cleanly from an empty database with zero errors, including `auth.user_passkeys` FK ordering (`H1`) and all `billing.*` tables, indexes, triggers, functions, and seeds.
- **Prerequisites:** Fresh isolated PostgreSQL 16.x database (`numan_clean`), `psql` client.
- **Environment:** Isolated staging PostgreSQL 16 instance (never production).
- **Required Data:** `server/schema.sql` at target commit.
- **Detailed Procedure:**
  1. Create empty database `CREATE DATABASE numan_clean;`.
  2. Run `psql -v ON_ERROR_STOP=1 -d numan_clean -f server/schema.sql`.
  3. Query `information_schema.tables`, `pg_indexes`, `pg_trigger`, `pg_proc`, and `SELECT count(*), count(DISTINCT country_code) FROM billing.vat_rates;`.
  4. Verify `auth.user_passkeys` has FK `user_passkeys_user_id_fkey` referencing `auth.users(id)`.
- **Expected Result:** Exit code `0`; `17` billing tables (incl. `billing.prices`, `billing.price_audit_events`, `billing.price_cache_outbox`, and `billing.refunds`), all indexes/triggers/functions created, `30` VAT seed rows across `29` jurisdictions, `user_passkeys_user_id_fkey` active.
- **Acceptance Criteria:** Zero SQL errors, all constraints active, exact table/function count matches schema specification.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server.
- **Status:** `NOT EXECUTED`

### `PG-02` — Additive Migration & Idempotency on Representative Existing Database
- **Domain:** PostgreSQL 16 / Migrations
- **Objective:** Verify `docs/migrations/20261206_billing_platform.sql` upgrades an existing pre-billing database without locking or altering existing schemas and is safely idempotent on repeated execution.
- **Prerequisites:** Representative copy of pre-billing schema (`util.now_ms()`, `auth.users`, `content.*`, `messaging.*`).
- **Environment:** Isolated staging PostgreSQL 16 clone.
- **Required Data:** `docs/migrations/20261206_billing_platform.sql`.
- **Detailed Procedure:**
  1. Apply migration once: `psql -v ON_ERROR_STOP=1 -d numan_existing -f docs/migrations/20261206_billing_platform.sql`.
  2. Re-apply the exact same migration file a second time.
  3. Verify `billing.vat_rates` still has `30` rows (no duplicate seed rows) and no pre-existing `auth`/`content`/`messaging` rows were modified.
- **Expected Result:** Both runs commit cleanly (`COMMIT`) with `ON_ERROR_STOP=1`; second run inserts `0` duplicate rows.
- **Acceptance Criteria:** Exit code `0` on both executions; zero data loss or duplicate rows.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server.
- **Status:** `NOT EXECUTED`

### `PG-03` — Gap-Free Invoice (`FAC`) & Credit Note (`AVO`) Numbering Under Rollback & 50-Way Concurrency
- **Domain:** PostgreSQL 16 / Transactions & Locks
- **Objective:** Prove `billing.func_allocate_document_number` enforces gap-free sequential numbering under rolled-back transactions and 50 concurrent workers.
- **Prerequisites:** `PG-01` or `PG-02` passed.
- **Environment:** Isolated staging PostgreSQL 16 instance.
- **Required Data:** Fiscal year `2026`, `doc_kind IN ('FAC', 'AVO')`.
- **Detailed Procedure:**
  1. Execute `BEGIN; SELECT * FROM billing.func_allocate_document_number('FAC', 2026); ROLLBACK;`.
  2. Launch 50 concurrent PostgreSQL sessions each calling `SELECT * FROM billing.func_allocate_document_number('FAC', 2026);` and committing.
  3. Repeat step 2 for `'AVO'`.
  4. Verify allocated sequences form exact contiguous sets `[1..50]` with zero duplicates and zero gaps.
- **Expected Result:** Rolled-back sequence is reused (`FAC-2026-000001`); 50 concurrent workers receive 50 distinct contiguous numbers `1..50` for both `FAC` and `AVO`.
- **Acceptance Criteria:** `COUNT(DISTINCT seq) = 50`, `MIN(seq) = 1`, `MAX(seq) = 50`, zero deadlocks.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server.
- **Status:** `NOT EXECUTED`

### `PG-04` — Transactional Partial Refunds Ledger (`billing.refunds`, M3) Under Concurrent Contention
- **Domain:** PostgreSQL 16 / Financial Ledger & Row Locks
- **Objective:** Prove `FOR UPDATE` payment locking + `billing.refunds` prevents cumulative partial refunds from exceeding `billing.payments.gross_amount_minor` and prevents duplicate `idempotency_key` execution.
- **Prerequisites:** `PG-01`/`PG-02` passed; settled test payment of `1000` minor units (`EUR 10.00`).
- **Environment:** Isolated staging PostgreSQL 16 instance.
- **Required Data:** 1 settled payment (`gross_amount_minor = 1000`).
- **Detailed Procedure:**
  1. Concurrently execute 10 transactions calling `FuncGetPaymentByIDForUpdateTx` -> `FuncSumActiveRefundedAmountTx` -> `FuncInsertRefundTx` each requesting `300` minor units with distinct `idempotency_key`s.
  2. Verify `SUM(amount_minor)` of inserted `pending`/`succeeded` rows is `<= 1000` (exact `900`, i.e., 3 accepted, 7 rejected).
  3. Attempt to insert a duplicate `idempotency_key` directly and verify `uq_billing_refunds_idempotency` rejects it.
  4. Attempt to insert `amount_minor = 0` or `-1` and verify `CHECK (amount_minor > 0)` rejects it.
- **Expected Result:** Exactly 3 partial refunds (`900` total) succeed; 7 are rejected; unique and check constraints enforce invariants at the DB layer.
- **Acceptance Criteria:** `SUM(amount_minor) <= gross_amount_minor` unconditionally; zero constraint bypasses.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server.
- **Status:** `NOT EXECUTED`

### `PG-05` — CHF/EUR Rolling Turnover Function (`billing.func_get_rolling_ch_turnover_chf`, M4)
- **Domain:** PostgreSQL 16 / FX & Fiscal Functions
- **Objective:** Prove `func_get_rolling_ch_turnover_chf` converts non-CHF invoices using `billing.fx_rates` (`EUR/CHF` or inverse `CHF/EUR`) and fails closed (raises exception) when non-CHF invoices exist without a CHF FX rate.
- **Prerequisites:** `PG-01`/`PG-02` passed.
- **Environment:** Isolated staging PostgreSQL 16 instance.
- **Required Data:** 1 EUR invoice (`eur_net_amount_minor = 10000`), 1 CHF invoice (`net_amount_minor = 5000`).
- **Detailed Procedure:**
  1. With no `EUR/CHF` or `CHF/EUR` row in `billing.fx_rates`, call `SELECT * FROM billing.func_get_rolling_ch_turnover_chf(2026);` -> confirm exception is raised (fail-closed, zero 1:1 fallback).
  2. Insert `('EUR', 'CHF', 935000, '2026-06-01', 'snb')` into `billing.fx_rates`.
  3. Re-run `SELECT * FROM billing.func_get_rolling_ch_turnover_chf(2026);` -> verify result is `5000 + 9350 = 14350` (not `15000`).
- **Expected Result:** Missing FX rate raises SQL error; with `0.935000` rate, result is exact `14350`.
- **Acceptance Criteria:** Zero 1:1 fallback; exact integer arithmetic match.
- **Severity if Failed:** `HIGH`
- **External Dependencies:** Real PostgreSQL 16 server.
- **Status:** `NOT EXECUTED`

### `PG-06` — Immutability Triggers, Optimistic Subscription Locking, Webhook Claim & GDPR Carve-Out
- **Domain:** PostgreSQL 16 / Triggers & Integrity
- **Objective:** Verify invoice/credit-note immutability triggers, optimistic version locking on `billing.subscriptions`, 25-way concurrent `func_claim_webhook_event`, and GDPR 10-year preservation on `DELETE FROM auth.users`.
- **Prerequisites:** `PG-01`/`PG-02` passed.
- **Environment:** Isolated staging PostgreSQL 16 instance.
- **Required Data:** Test user `id = 42`, issued invoice `FAC-2026-000001`, subscription `version = 1`.
- **Detailed Procedure:**
  1. Attempt `DELETE FROM billing.invoices` and financial `UPDATE` -> assert trigger raises exception.
  2. Transition `archive_status` `pending -> archived` -> assert allowed; attempt second mutation -> assert blocked.
  3. Run 25 concurrent `billing.func_claim_webhook_event` calls with identical `(provider, event_id)` -> assert exactly `1` returns `true` and `24` return `false`.
  4. Run `UPDATE billing.subscriptions ... WHERE id = $1 AND version = 99` -> assert `0` rows updated.
  5. Run `billing.func_anonymize_user_billing_records(42, util.now_ms())` then `DELETE FROM auth.users WHERE id = 42` -> verify invoice remains intact with `user_id IS NULL` and `anonymized_at_ms > 0`, and `billing.iban_blacklist.source_user_id` is nullified.
- **Expected Result:** All triggers, locks, uniqueness checks, and GDPR decoupling behave exactly as specified.
- **Acceptance Criteria:** 100% invariant enforcement at PostgreSQL engine level.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server.
- **Status:** `NOT EXECUTED`

### `PG-07` — Backup (`pg_dump`) & Clean Restore (`pg_restore`) Verification
- **Domain:** PostgreSQL 16 / Disaster Recovery
- **Objective:** Prove full custom-format backup and restore preserves all `billing.*` tables, sequences, triggers, immutability protections, and exact document numbers.
- **Prerequisites:** Populated staging DB from `PG-03`–`PG-06`.
- **Environment:** Isolated staging PostgreSQL 16 instance.
- **Required Data:** Populated `billing.*` schema.
- **Detailed Procedure:**
  1. Run `pg_dump --format=custom --file=/tmp/numan_billing.dump numan_existing`.
  2. Create fresh DB `numan_restore` and run `pg_restore --no-owner --dbname=numan_restore /tmp/numan_billing.dump`.
  3. Compare row counts, `billing.invoice_sequences.last_seq`, and trigger execution on `numan_restore`.
- **Expected Result:** Zero restore errors; exact parity across all 14 billing tables, sequences, and triggers.
- **Acceptance Criteria:** Checksums and row counts match source DB 100%; post-restore `func_allocate_document_number` continues seamlessly without reusing numbers.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server, `pg_dump`/`pg_restore`.
- **Status:** `NOT EXECUTED`

---

## Section B — Real Redis 7 Tests

### `RD-01` — L1 Entitlement Cache Lifecycle (Hit, Miss, TTL, Invalidation, Source-of-Truth Consistency)
- **Domain:** Redis 7 / L1 Cache
- **Objective:** Verify entitlement reads hit Redis L1, rehydrate from L2/L3 on cache miss, expire cleanly at TTL, and reflect post-commit updates immediately.
- **Prerequisites:** Staging Redis 7 cluster + PostgreSQL 16 + MongoDB 7.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Test user `id = 42` with active `plus` subscription.
- **Detailed Procedure:**
  1. Clear Redis entitlement key -> call `GET /api/v12/billing/entitlement` -> verify L3 Postgres read + L1 Redis population with expected TTL.
  2. Call `GET /api/v12/billing/entitlement` again -> verify Redis L1 hit (`cache_version` matches).
  3. Trigger chargeback revocation -> verify Redis key updates atomically with incremented `cache_version` and `status = revoked_chargeback`.
  4. Flush Redis key manually -> verify next read returns `revoked_chargeback` from authoritative L3 (never stale `active`).
- **Expected Result:** Sub-5ms L1 hits; zero stale entitlement resurrection after cache flush or revocation.
- **Acceptance Criteria:** L1, L2, and L3 converge to identical entitlement state after every mutation.
- **Severity if Failed:** `HIGH`
- **External Dependencies:** Real Redis 7, MongoDB 7, PostgreSQL 16.
- **Status:** `NOT EXECUTED`

### `RD-02` — Direction-2 Cluster-Wide Anti-Replay & Fail-Closed Outage Behavior
- **Domain:** Redis 7 / Inter-Service Security
- **Objective:** Verify Direction-2 (`payment -> payment-ingest:8081`) nonce deduplication blocks cross-replica replays via Redis `SET NX EX 180s` and fails closed with HTTP `503` when Redis is unreachable.
- **Prerequisites:** `>= 2` replicas of `worker`/`api` ingest connected to shared Redis Tier 1 Core.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Valid signed Direction-2 HMAC v1 webhook ingest request.
- **Detailed Procedure:**
  1. Send signed request to Replica A -> expect `200 OK`.
  2. Replay identical signed request (same `X-Numan-Nonce`) to Replica B within 10s -> expect `409 Conflict` (`BILLING_REPLAY_DETECTED`).
  3. Block network connectivity from Replica A to Redis Tier 1 Core -> send fresh signed request -> expect `503 Service Unavailable` (fail-closed, NOT bypassed).
  4. Restore Redis connectivity -> send fresh signed request -> expect `200 OK`.
- **Expected Result:** Cross-replica replay returns `409`; Redis outage returns `503`; recovery resumes `200`.
- **Acceptance Criteria:** Zero replayed requests accepted across replicas; zero fail-open behavior during Redis outage.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real Redis 7 + multi-replica `server` ingest.
- **Status:** `NOT EXECUTED`

---

## Section C — Real MongoDB 7 Tests

### `MG-01` — L2 Entitlement Document Persistence, Indexes & Outage Fallback
- **Domain:** MongoDB 7 / L2 Warm Cache
- **Objective:** Verify MongoDB L2 entitlement reads/writes/upserts, index usage, concurrent updates, and graceful fallback to PostgreSQL L3 when MongoDB is unavailable.
- **Prerequisites:** Staging MongoDB 7 replica set + Redis 7 + PostgreSQL 16.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Test user `id = 42` entitlement projection.
- **Detailed Procedure:**
  1. Publish entitlement update -> inspect MongoDB `billing_entitlements` collection and verify `explain()` uses unique `user_id` index (`IXSCAN`, zero `COLLSCAN`).
  2. Flush Redis L1 -> request entitlement -> verify MongoDB L2 serves warm hit without querying PostgreSQL.
  3. Stop/isolate MongoDB + flush Redis L1 -> request entitlement -> verify seamless fallback to PostgreSQL L3 (`200 OK`).
  4. Restore MongoDB -> trigger entitlement update -> verify L2 re-syncs cleanly.
- **Expected Result:** Indexed L2 hits on L1 miss; transparent L3 fallback during MongoDB outage; clean recovery.
- **Acceptance Criteria:** Zero 5xx user errors during MongoDB outage; zero collection scans.
- **Severity if Failed:** `HIGH`
- **External Dependencies:** Real MongoDB 7 replica set.
- **Status:** `NOT EXECUTED`

---

## Section D — Real MinIO Billing Vault Tests

### `MN-01` — Dedicated Pool Isolation, WORM Object Lock (`COMPLIANCE` 10 Years) & Tamper Rejection
- **Domain:** MinIO Billing Vault / Statutory Archiving
- **Objective:** Verify invoices and credit notes archive exclusively to `StatefulSet/minio-billing-vault` (never Legal/Hot/Cold pools), enforce 10-year S3 Object Lock WORM `COMPLIANCE` mode, fail closed on SHA-256 mismatch, and recover via `RetryPendingPDFArchives`.
- **Prerequisites:** Deployed `minio-billing-vault` StatefulSet with bucket initialized (`mc retention set --default compliance 3650d`).
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Issued test invoice (`FAC-2026-000001`) and credit note (`AVO-2026-000001`).
- **Detailed Procedure:**
  1. Archive invoice & credit note -> verify objects exist ONLY in `minio-billing-vault` bucket (`invoices/2026/FAC-2026-000001.pdf`, `credit_notes/2026/AVO-2026-000001.pdf`) and NOT in `minio-legal-vault`, `minio-hot`, or `minio-cold`.
  2. Attempt `mc rm --force` / S3 `DeleteObject` (including versioned delete) with non-root credentials -> assert `AccessDenied` / Object Lock WORM rejection.
  3. Verify `mc stat` shows `RetainUntilDate` >= `now + 10 years` and `Mode: COMPLIANCE`.
  4. Download via `POST /api/v12/billing/invoices/download` -> verify `Content-Type: application/pdf` and byte-exact SHA-256 match.
  5. Temporarily scale `minio-billing-vault` to `0`, issue 1 invoice + 1 credit note (verify `archive_status = 'failed'`), restore `minio-billing-vault` to `1`, run `RetryPendingPDFArchives` -> verify BOTH transition to `archive_status = 'archived'` with matching SHA-256.
  6. Perform vault backup & restore drill to secondary bucket and verify SHA-256 parity.
- **Expected Result:** WORM deletion denied; zero cross-pool leakage; both invoices and credit notes self-heal after outage; backup/restore SHA-256 intact.
- **Acceptance Criteria:** WORM retention verified by S3 API; 100% SHA-256 parity on download and restore.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real MinIO server with Object Lock enabled.
- **Status:** `NOT EXECUTED`

---

## Section E — PSP Sandbox Certification Tests

> **Official Documentation References:**
> - **GoCardless API v2:** https://developer.gocardless.com/api-reference/ (Billing Requests, Billing Request Flows, Mandates, Payments, Refunds, Webhooks `Webhook-Signature` HMAC-SHA256)
> - **Mollie API v2:** https://docs.mollie.com/reference/ (Customers, Payments `sequenceType: first`, Mandates, Refunds, Webhooks `X-Mollie-Signature`)
> - **Novalnet API v2:** https://developer.novalnet.com/ (Seamless Payment Hosted Page `/v2/seamless/payment`, Transaction Details, Refund, Subscription Cancel, Webhook SHA-256 `strrev(secret)` checksum)

### E.1 — GoCardless Sandbox (`GC-01` .. `GC-06`)

#### `GC-01` — GoCardless Prerequisites, Credentials & Configuration Verification
- **Domain:** PSP Sandbox / GoCardless
- **Objective:** Validate GoCardless sandbox API token, `GoCardless-Version: 2015-07-06`, webhook endpoint registration, and `GET /internal/payment/v1/providers/health`.
- **Prerequisites:** GoCardless Sandbox merchant account, public HTTPS staging webhook URL (`https://<staging-host>/webhooks/payment/gocardless`).
- **Environment:** Staging `numan-payment` (`PAYMENT_ACTIVE_PROVIDER=gocardless`, `GOCARDLESS_BASE_URL=https://api-sandbox.gocardless.com`).
- **Required Data:** Sandbox `GOCARDLESS_API_TOKEN`, `GOCARDLESS_WEBHOOK_SECRET_ACTIVE` (+ `_PREVIOUS` for rotation).
- **Detailed Procedure:**
  1. Configure `numan-payment` Secrets with GoCardless sandbox credentials.
  2. Call `GET /internal/payment/v1/providers/health` via signed Direction-1 request.
- **Expected Result:** `200 OK` with `active_provider: "gocardless"` and `providers.gocardless: "ok"`.
- **Acceptance Criteria:** Live `GET /creditors?limit=1` succeeds against `api-sandbox.gocardless.com`.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** GoCardless Sandbox account & credentials.
- **Status:** `NOT EXECUTED`

#### `GC-02` — GoCardless Checkout, Billing Request Fulfillment Correlation (`BRQ -> MD/PM`, B1) & Settled Payment
- **Domain:** PSP Sandbox / GoCardless
- **Objective:** Execute real Billing Request + Billing Request Flow checkout, authorize sandbox SEPA mandate, and **verify exact live webhook JSON fields linking `BRQ...` -> `MD...` and `PM...`** (**B1**).
- **Prerequisites:** `GC-01` passed.
- **Environment:** Staging `server` + `numan-payment` + GoCardless Sandbox.
- **Required Data:** Test user `id = 42`, GoCardless sandbox test IBAN (`FR1420041010050500013M02606`).
- **Detailed Procedure:**
  1. Call `POST /api/v12/billing/checkout` (`plan_code: plus_monthly`, `currency: EUR`).
  2. Open returned `authorisation_url` in browser and complete sandbox SEPA mandate authorization.
  3. Capture raw `billing_requests` `fulfilled`, `mandates` `active`, and `payments` `confirmed` webhooks delivered by GoCardless Sandbox.
  4. Verify `Webhook-Signature` passes, `BRQ -> MD/PM` correlation links checkout -> mandate -> subscription -> payment, `FAC-*` invoice is issued & archived, and entitlement becomes `active`.
  5. Confirm raw IBAN never appears in PostgreSQL or logs (only salted `v1:<hash>` + `bank_country_code = FR`).
- **Expected Result:** End-to-end checkout -> active subscription + `FAC-*` PDF + `active` entitlement; exact `links` field names on live `billing_requests` `fulfilled` confirmed.
- **Acceptance Criteria:** Zero correlation mismatches; zero raw IBAN leakage; signature verified with real sandbox secret.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** GoCardless Sandbox.
- **Status:** `NOT EXECUTED`

#### `GC-03` — GoCardless Pending, Failed (Recoverable `AM04` & Permanent), Chargeback & Out-of-Order / Duplicate Webhooks
- **Domain:** PSP Sandbox / GoCardless
- **Objective:** Verify GoCardless sandbox payment pending -> failed -> grace period, chargeback -> `revoked_chargeback` + IBAN blacklist + `AVO-*` credit note, duplicate delivery, and out-of-order late settlement rejection.
- **Prerequisites:** `GC-02` passed.
- **Environment:** Staging + GoCardless Sandbox Developer Simulator.
- **Required Data:** Sandbox payment IDs (`PM...`).
- **Detailed Procedure:**
  1. Trigger sandbox `failed` (`insufficient_funds` / `AM04`) -> verify `grace_period` + retry scheduling.
  2. Trigger sandbox `charged_back` -> verify immediate `revoked_chargeback`, IBAN hash blacklisted, `AVO-*` issued.
  3. Replay an already-delivered GoCardless webhook -> verify `200 OK` (`duplicate`) with zero double-invoicing/double-crediting.
  4. Replay a late `payments` `confirmed` event after `charged_back` -> verify subscription remains `revoked_chargeback`.
  5. Send webhook with tampered `Webhook-Signature` -> verify `401 Unauthorized`.
- **Expected Result:** Every state transition matches canonical state machine; duplicates & late settlements safely absorbed.
- **Acceptance Criteria:** Zero illegal state reactivations; invalid signature rejected fail-closed.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** GoCardless Sandbox.
- **Status:** `NOT EXECUTED`

#### `GC-04` — GoCardless Mandate Cancellation, Full & Partial Refunds (`total_amount_confirmation`) & Reconciliation
- **Domain:** PSP Sandbox / GoCardless
- **Objective:** Verify `POST /mandates/{id}/actions/cancel`, partial & full `POST /refunds` (including `GET /payments/{id}` `amount_refunded` + `total_amount_confirmation`), timeout/retry safety, and active reconciliation polling (`QueryPaymentStatus`/`QueryMandateStatus`).
- **Prerequisites:** `GC-02` passed with confirmed sandbox payment.
- **Environment:** Staging + GoCardless Sandbox.
- **Required Data:** Settled sandbox payment `PM...` (`499` minor units), active mandate `MD...`.
- **Detailed Procedure:**
  1. Issue partial refund `200` via `POST /api/v12/admin/billing/refund` (`idempotency_key: gc-p1`) -> verify GoCardless returns `201` (`RF...`), `billing.refunds` records `succeeded` (`200`), payment becomes `partially_refunded`, and proportional `AVO-*` credit note `-200` is issued.
  2. Issue second partial refund `299` (`idempotency_key: gc-p2`) -> verify `total_amount_confirmation = 499` accepted by GoCardless Sandbox, payment becomes `refunded`, and second `AVO-*` credit note `-299` is issued.
  3. Attempt third refund `1` -> verify rejected locally (`409 Conflict`) before contacting GoCardless.
  4. Cancel subscription via `POST /api/v12/billing/subscription/cancel` -> verify mandate transitions to `cancelled` in GoCardless Sandbox.
  5. Temporarily pause webhook ingress, trigger sandbox payment confirmation, run `ReconcilePendingSettlements` -> verify polling converges DB state.
- **Expected Result:** Partial refunds sum accurately against GoCardless `total_amount_confirmation`; over-refund blocked; cancellation and polling reconciliation succeed.
- **Acceptance Criteria:** Exact balance reconciliation between `billing.refunds` and GoCardless Sandbox dashboard.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** GoCardless Sandbox.
- **Status:** `NOT EXECUTED`

---

### E.2 — Mollie Sandbox (`ML-01` .. `ML-04`)

#### `ML-01` — Mollie Prerequisites, Credentials & Health Verification
- **Domain:** PSP Sandbox / Mollie
- **Objective:** Verify Mollie test API key (`test_...`), `MOLLIE_BASE_URL=https://api.mollie.com/v2`, and `GET /methods?limit=1` health check.
- **Prerequisites:** Mollie test profile with SEPA Direct Debit / iDEAL / Bancontact enabled.
- **Environment:** Staging `numan-payment` (`PAYMENT_ACTIVE_PROVIDER=mollie`, `MOLLIE_BASE_URL=https://api.mollie.com/v2`).
- **Required Data:** `MOLLIE_API_KEY` (`test_...`), `MOLLIE_WEBHOOK_SECRET_ACTIVE`.
- **Detailed Procedure:**
  1. Deploy `numan-payment` with Mollie test credentials.
  2. Call `GET /internal/payment/v1/providers/health`.
- **Expected Result:** `200 OK`, `providers.mollie: "ok"`.
- **Acceptance Criteria:** Live Mollie v2 API authenticates cleanly.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Mollie test account.
- **Status:** `NOT EXECUTED`

#### `ML-02` — Mollie Recurring Checkout (`POST /v2/customers` + `sequenceType: first`), Redirect & Paid Webhook
- **Domain:** PSP Sandbox / Mollie
- **Objective:** Verify recurring checkout auto-creates a Mollie customer (`cst_...`), creates `sequenceType: first` payment (`tr_...`), redirects to Mollie hosted checkout, processes `id=tr_...` webhook via authoritative `GET /v2/payments/{id}`, and extracts IBAN country/hash.
- **Prerequisites:** `ML-01` passed.
- **Environment:** Staging + Mollie Test Mode.
- **Required Data:** Test user `id = 43`, webhook URL configured.
- **Detailed Procedure:**
  1. Call `POST /api/v12/billing/checkout` (`plan_code: plus_monthly`, `currency: EUR`).
  2. Verify Mollie creates `cst_...` and `tr_...` (`sequenceType: first`) and returns `https://www.mollie.com/checkout/...`.
  3. Select "Paid" on Mollie test checkout screen.
  4. Verify Mollie webhook `id=tr_...` triggers server-side `GET /v2/payments/{id}` -> `payment.settled` -> `FAC-*` invoice + active entitlement.
  5. Verify `Idempotency-Key` retry returns identical Mollie resource without duplicate charge.
- **Expected Result:** Checkout, customer, mandate, payment settlement, and invoicing complete cleanly.
- **Acceptance Criteria:** Zero 422 errors on `sequenceType: first`; authoritative `GET /v2/payments/{id}` verified.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Mollie Test Mode.
- **Status:** `NOT EXECUTED`

#### `ML-03` — Mollie Failed, Expired, Chargeback, Duplicate & Invalid Signature Webhooks
- **Domain:** PSP Sandbox / Mollie
- **Objective:** Verify Mollie `failed`, `canceled`/`expired`, `amountChargedBack > 0`, duplicate webhooks, out-of-order events, and `X-Mollie-Signature` (`sha256=...`) validation.
- **Prerequisites:** `ML-02` passed.
- **Environment:** Staging + Mollie Test Mode.
- **Required Data:** Mollie test payments in `failed`, `expired`, and `paid` states.
- **Detailed Procedure:**
  1. Complete Mollie checkout selecting "Failed" -> verify `payment.failed_recoverable` / `grace_period`.
  2. Complete checkout selecting "Canceled" -> verify `payment.failed_permanent`.
  3. Trigger webhook with invalid `X-Mollie-Signature` -> expect `401`.
  4. Deliver duplicate `id=tr_...` webhook -> expect `200 OK` (`duplicate`) with zero double-invoicing.
- **Expected Result:** All failure/duplicate/signature paths conform to canonical state machine.
- **Acceptance Criteria:** Zero duplicate invoices; invalid signatures rejected.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Mollie Test Mode.
- **Status:** `NOT EXECUTED`

#### `ML-04` — Mollie Full & Partial Refunds (`POST /v2/payments/{id}/refunds`), Mandate Revocation & Reconciliation
- **Domain:** PSP Sandbox / Mollie
- **Objective:** Verify partial + full refunds via Mollie API v2, mandate deletion (`DELETE /v2/customers/{cust}/mandates/{mdt}`), timeout/retry handling, and active reconciliation.
- **Prerequisites:** `ML-02` passed with `paid` test payment and `valid` mandate.
- **Environment:** Staging + Mollie Test Mode.
- **Required Data:** Paid Mollie `tr_...` (`499` minor units), `customerId:mandateId`.
- **Detailed Procedure:**
  1. Issue partial refund `150` -> verify Mollie creates `re_...` (`1.50 EUR`).
  2. Issue remainder refund `349` -> verify Mollie accepts total `4.99 EUR`; verify third refund `1` blocked locally.
  3. Cancel subscription -> verify `DELETE /v2/customers/{cust}/mandates/{mdt}` revokes mandate in Mollie dashboard.
  4. Verify `ReconcilePendingSettlements` polls `GET /v2/payments/{id}` and converges missed webhooks.
- **Expected Result:** Partial/full refunds, cancellation, and reconciliation succeed end-to-end.
- **Acceptance Criteria:** Exact balance parity with Mollie Test dashboard.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Mollie Test Mode.
- **Status:** `NOT EXECUTED`

---

### E.3 — Novalnet Sandbox (`NN-01` .. `NN-04`)

#### `NN-01` — Novalnet Prerequisites, Credentials & Health Verification
- **Domain:** PSP Sandbox / Novalnet
- **Objective:** Verify Novalnet test `X-NN-Access-Key` (Base64-encoded payment access key), `NOVALNET_TARIFF_ID`, `NOVALNET_BASE_URL=https://payport.novalnet.de/v2`, and `POST /merchant/details`.
- **Prerequisites:** Novalnet Test Merchant account & tariff ID.
- **Environment:** Staging `numan-payment` (`PAYMENT_ACTIVE_PROVIDER=novalnet`, `NOVALNET_BASE_URL=https://payport.novalnet.de/v2`).
- **Required Data:** `NOVALNET_API_KEY`, `NOVALNET_TARIFF_ID`, `NOVALNET_WEBHOOK_SECRET_ACTIVE`.
- **Detailed Procedure:**
  1. Deploy `numan-payment` with Novalnet test credentials.
  2. Call `GET /internal/payment/v1/providers/health`.
- **Expected Result:** `200 OK`, `providers.novalnet: "ok"`.
- **Acceptance Criteria:** `POST /v2/merchant/details` returns `result.status == "SUCCESS"`.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Novalnet Test Merchant account.
- **Status:** `NOT EXECUTED`

#### `NN-02` — Novalnet Hosted Seamless Checkout (`POST /v2/seamless/payment`), Confirmation & Webhook Checksum
- **Domain:** PSP Sandbox / Novalnet
- **Objective:** Verify hosted payment page session creation via `POST /v2/seamless/payment`, customer payment completion, SHA-256 `strrev(secret)` webhook checksum verification, and IBAN extraction/hashing.
- **Prerequisites:** `NN-01` passed.
- **Environment:** Staging + Novalnet Sandbox.
- **Required Data:** Test user `id = 44`, Novalnet SEPA test IBAN (`DE24300209002411761956`).
- **Detailed Procedure:**
  1. Call `POST /api/v12/billing/checkout` -> verify Novalnet returns `result.redirect_url` and `transaction.tid`.
  2. Complete hosted payment page in sandbox.
  3. Verify `PAYMENT` webhook checksum passes (`tid + event.type + result.status + amount + currency + strrev(secret)`), `FAC-*` invoice issued, entitlement becomes `active`.
  4. Verify dual-secret rotation (`NOVALNET_WEBHOOK_SECRET_PREVIOUS`) works seamlessly during rotation window.
- **Expected Result:** Hosted page redirect works; real Novalnet webhook checksum validates on first try; invoice & entitlement created.
- **Acceptance Criteria:** Zero checksum mismatches on real Novalnet payloads; zero raw IBAN stored.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Novalnet Sandbox.
- **Status:** `NOT EXECUTED`

#### `NN-03` — Novalnet Failure, Chargeback (`parent_tid`), Duplicate & Tampered Checksum Webhooks
- **Domain:** PSP Sandbox / Novalnet
- **Objective:** Verify `TRANSACTION_CANCEL`, `CHARGEBACK` (correlating `event.parent_tid` to original payment TID), duplicate deliveries, out-of-order events, and invalid checksum rejection.
- **Prerequisites:** `NN-02` passed.
- **Environment:** Staging + Novalnet Sandbox Webhook Simulator.
- **Required Data:** Confirmed sandbox TID.
- **Detailed Procedure:**
  1. Trigger `CHARGEBACK` webhook referencing `parent_tid` -> verify `revoked_chargeback`, IBAN blacklisted, `AVO-*` issued.
  2. Replay identical webhook -> verify `200 OK` (`duplicate`).
  3. Tamper `transaction.amount` without updating checksum -> verify `401 Unauthorized`.
- **Expected Result:** `parent_tid` correlates cleanly; tampered payload rejected; duplicates idempotent.
- **Acceptance Criteria:** Zero fraudulent state changes; 100% checksum enforcement.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Novalnet Sandbox.
- **Status:** `NOT EXECUTED`

#### `NN-04` — Novalnet Full & Partial Refunds (`POST /v2/transaction/refund`), Subscription Cancel & Reconciliation
- **Domain:** PSP Sandbox / Novalnet
- **Objective:** Verify partial & full refunds via `POST /v2/transaction/refund`, `POST /v2/subscription/cancel`, and `POST /v2/transaction/details` polling reconciliation.
- **Prerequisites:** `NN-02` passed with confirmed sandbox TID.
- **Environment:** Staging + Novalnet Sandbox.
- **Required Data:** Confirmed TID (`499` minor units).
- **Detailed Procedure:**
  1. Issue partial refund `200` -> verify Novalnet returns `SUCCESS` + refund TID.
  2. Issue remaining `299` -> verify `SUCCESS`; verify subsequent `1` blocked locally.
  3. Call `POST /api/v12/billing/subscription/cancel` -> verify Novalnet `POST /v2/subscription/cancel` succeeds.
  4. Run `ReconcilePendingSettlements` -> verify `POST /v2/transaction/details` converges pending state.
- **Expected Result:** Refunds, cancellation, and reconciliation succeed cleanly.
- **Acceptance Criteria:** Balance parity with Novalnet Merchant Admin Portal.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Novalnet Sandbox.
- **Status:** `NOT EXECUTED`

---

### E.4 — Additional PSP & Payment Gateway Tests (`PAY-01` .. `PAY-03`)

#### `PAY-01` — Payment Gateway HMAC Contract, Canonical Payload Integrity & Authentication Failure Handling
- **Domain:** Payment Gateway / Internal API Security
- **Objective:** Verify that the Payment gateway and the business backend enforce the documented canonical HMAC protocol, reject altered or incorrectly signed requests, validate timestamps and required authentication headers, and never process unauthenticated internal payment operations.
- **Prerequisites:** `K8S-01` and `SEC-01` infrastructure available; both internal communication directions configured with staging keys.
- **Environment:** Staging Kubernetes cluster with the Payment gateway and API deployed.
- **Required Data:** Dedicated staging HMAC keys for Direction 1 and Direction 2, valid signed request fixtures, expired timestamps, malformed signatures, and modified request-body fixtures.
- **Detailed Procedure:**
  1. Send a valid signed request through Direction 1 and verify that the backend accepts it and processes the operation exactly once.
  2. Repeat with a modified body while retaining the original signature -> verify authentication failure and zero business-state mutation.
  3. Repeat with an invalid signature, missing signature header, missing timestamp, malformed timestamp, and timestamp outside the permitted window -> verify rejection.
  4. Verify that canonicalization is deterministic for the documented method, path, timestamp, nonce, and body representation. Include empty bodies, JSON whitespace differences, Unicode content, and query-string encoding where supported by the protocol.
  5. Repeat equivalent authentication-negative cases for Direction 2.
  6. Inspect application logs and HTTP error responses -> verify that HMAC keys, complete signatures, and sensitive payload contents are not exposed.
- **Expected Result:** Only correctly authenticated requests conforming to the canonical protocol are accepted. Invalid requests cause no payment or billing state changes.
- **Acceptance Criteria:** 100% rejection of invalid authentication fixtures; zero state mutations from rejected requests; deterministic signature verification across replicas.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, internal TLS configuration, staging HMAC secrets.
- **Status:** `NOT EXECUTED`

#### `PAY-02` — PSP Adapter Contract Conformance & Provider Replacement Without Billing-Domain Changes
- **Domain:** Payment Gateway / Adapter Architecture & Provider Portability
- **Objective:** Verify that each PSP adapter translates provider-specific requests, responses, errors, and payment states into the canonical Payment gateway contract, and that switching the active provider does not require changes to the business backend or Billing domain.
- **Prerequisites:** At least two configured staging-compatible providers or one real provider and one deterministic mock provider; `K8S-01` passed.
- **Environment:** Staging Kubernetes cluster.
- **Required Data:** Canonical checkout, payment-status, refund, and webhook fixtures; provider-specific success, pending, failure, timeout, and malformed-response fixtures.
- **Detailed Procedure:**
  1. Submit equivalent canonical checkout requests through each configured adapter and verify that each produces a valid canonical gateway response.
  2. Exercise provider-specific success, pending, declined, timeout, malformed-response, and unavailable-provider cases -> verify consistent canonical error and status mapping.
  3. Deliver equivalent logical payment events through each provider adapter -> verify that the backend receives the same canonical event semantics, independently of provider-specific payload structure.
  4. Switch `PAYMENT_ACTIVE_PROVIDER` using the documented Payment configuration procedure and restart or roll only the Payment Deployment as required.
  5. Verify that `api`, `worker`, `scheduler`, and `ws` remain untouched and that the backend continues using the same canonical Payment contract.
  6. Inspect dependency boundaries and the deployed backend artifact -> verify that PSP SDKs, PSP credentials, and provider-specific adapter implementations are not required by the business backend.
- **Expected Result:** Provider-specific behavior remains encapsulated in Payment adapters. Provider replacement does not require Billing-domain or backend business-logic changes.
- **Acceptance Criteria:** All adapters pass the same canonical contract suite; zero PSP SDK or PSP secret dependency in the backend; zero core backend Deployment restarts caused solely by a PSP swap.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, configured PSP sandbox accounts or deterministic provider simulators.
- **Status:** `NOT EXECUTED`

#### `PAY-03` — Concurrent Checkout Idempotency, Duplicate Webhook Delivery & Cross-Replica Processing
- **Domain:** Payment Processing / Idempotency & Distributed Concurrency
- **Objective:** Verify that concurrent checkout submissions and duplicate PSP webhook deliveries cannot create duplicate payments, duplicate invoice issuance, or duplicate entitlement activation when requests are distributed across multiple Payment and API replicas.
- **Prerequisites:** `K8S-01` passed; at least two Payment replicas and two API replicas; one PSP sandbox or deterministic PSP simulator.
- **Environment:** Staging Kubernetes cluster.
- **Required Data:** Test customer, stable checkout idempotency key, signed webhook fixture, and a payment eligible for settlement.
- **Detailed Procedure:**
  1. Submit at least 20 concurrent checkout requests with the same customer, purchase parameters, and idempotency key, distributed across the available API replicas.
  2. Verify that the operation produces one logical checkout and one PSP payment creation, with subsequent responses returning the existing operation or its canonical result.
  3. Deliver the same valid settlement webhook concurrently to multiple Payment replicas.
  4. Verify that only one canonical settlement is committed and that invoice issuance and entitlement activation occur once.
  5. Repeat with a different idempotency key to verify that genuinely distinct purchase attempts are not incorrectly merged.
  6. Restart one Payment replica during duplicate delivery and verify that deduplication remains effective after the replica restart.
- **Expected Result:** Idempotency and event deduplication remain correct across replicas and process restarts, without relying solely on process-local memory.
- **Acceptance Criteria:** Exactly one logical PSP payment per idempotency key; exactly one settlement effect, invoice issuance, and entitlement transition; zero duplicate financial ledger entries.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, PostgreSQL 16, Redis 7, PSP sandbox or deterministic simulator.
- **Status:** `NOT EXECUTED`

---

## Section F — Real Kubernetes Cluster Tests

### `K8S-01` — Independent Deployment, Zero-Downtime Rolling Update, PDB & Isolated PSP Swap (`B4`)
- **Domain:** Kubernetes / Deployment & Availability
- **Objective:** Prove `Deployment/payment` deploys with `>= 2` replicas, survives rolling updates & rollbacks with **zero failed requests**, respects `PodDisruptionBudget`, and allows swapping `PAYMENT_ACTIVE_PROVIDER` without restarting `api`, `worker`, `scheduler`, or `ws`.
- **Prerequisites:** Staging Kubernetes cluster (K3s/Cilium or equivalent), container images built & pushed to staging registry, `PAYMENT_MIN_REPLICAS=2`.
- **Environment:** Staging Kubernetes cluster.
- **Required Data:** Rendered manifests via `k8s/scripts/render.sh`, continuous synthetic traffic generator hitting `/internal/payment/v1/status` and `/webhooks/payment/mock`.
- **Detailed Procedure:**
  1. Record pod UIDs & start times of `api`, `worker`, `scheduler`, and `ws`.
  2. Start continuous HTTP probe (`10 req/s`) against `Service/payment:8080`.
  3. Update `ConfigMap/numan-payment-config` (`PAYMENT_ACTIVE_PROVIDER`) and execute `kubectl rollout restart deployment/payment`.
  4. Verify `maxUnavailable: 0` rolling update completes, SIGTERM graceful shutdown drains in-flight requests (`0` HTTP 5xx / connection resets), and `kubectl rollout undo deployment/payment` rolls back cleanly.
  5. Test `kubectl drain` on one worker node hosting a `payment` pod -> confirm PDB (`minAvailable: 1`) permits eviction cleanly with `replicas=2` while maintaining 100% availability.
  6. Re-check pod UIDs of `api`, `worker`, `scheduler`, `ws` -> assert zero restarts.
- **Expected Result:** `0` dropped requests during rollout, rollback, and node drain; `0` restarts on `api`/`worker`/`scheduler`/`ws`.
- **Acceptance Criteria:** `100.0%` request success rate across rollout & rollback; untouched core workload UIDs.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real Kubernetes cluster (`>= 2` nodes).
- **Status:** `NOT EXECUTED`

### `K8S-02` — Readiness & Liveness Probe Resilience Under Upstream PSP Outage
- **Domain:** Kubernetes / Probes & Resilience
- **Objective:** Prove `/readyz` stays `200 OK` during an upstream PSP outage (verifying D2 fix) and transitions to `503` immediately upon SIGTERM shutdown.
- **Prerequisites:** `K8S-01` deployed.
- **Environment:** Staging Kubernetes cluster.
- **Required Data:** Temporarily unreachable PSP sandbox endpoint (or simulated egress block).
- **Detailed Procedure:**
  1. Block outbound access to the configured PSP sandbox temporarily.
  2. Observe `kubectl get pods -l app.kubernetes.io/name=payment` for 60 seconds -> assert pods remain `Ready` and do NOT crash-loop or detach from `Service/payment`.
  3. Send `SIGTERM` to one `payment` pod -> verify `/readyz` flips to `503` immediately while active HTTP requests complete gracefully.
- **Expected Result:** Pods stay Ready during upstream PSP outage; clean drain on SIGTERM.
- **Acceptance Criteria:** Zero CrashLoopBackOff or cascading unready states on external PSP failure.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real Kubernetes cluster.
- **Status:** `NOT EXECUTED`

### `K8S-03` — NetworkPolicy Isolation & L7 FQDN Egress Enforcement (`B2`)
- **Domain:** Kubernetes / Network Security
- **Objective:** Verify default-deny NetworkPolicies prevent `payment` from reaching Postgres/Redis/Mongo/MinIO, prevent `api`/`worker` from bypassing `payment` to reach PSPs, and verify Cilium `toFQDNs` (or egress proxy) blocks arbitrary Internet HTTPS egress from `payment`.
- **Prerequisites:** `K8S-01` deployed + Cilium `CiliumNetworkPolicy` `payment-psp-fqdn-egress` (or HTTPS egress proxy).
- **Environment:** Staging Kubernetes cluster with CNI enforcing NetworkPolicies.
- **Required Data:** Ephemeral debug netshoot pod or policy test job matching pod labels.
- **Detailed Procedure:**
  1. From a pod with `app.kubernetes.io/name=payment` labels: attempt TCP connections to `postgres:5432`, `redis:6379`, `mongo:27017`, `minio-billing-vault:9000`, `169.254.169.254:80`, and `https://example.com:443` -> ALL MUST FAIL (timeout/refused).
  2. From the same pod: test TCP 443 to approved PSP FQDN (`api-sandbox.gocardless.com:443`) and TCP 8081 to `payment-ingest-${DC_ID}:8081` -> MUST SUCCEED.
  3. Verify external Traefik ingress rejects `/internal/payment/v1/checkouts` (`404`) and only routes `/webhooks/payment/*`.
- **Expected Result:** Every unauthorized path blocked; only explicitly allowlisted internal + PSP FQDN paths permitted.
- **Acceptance Criteria:** `100%` of negative network probes denied; `100%` of positive probes succeed.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real Kubernetes cluster with NetworkPolicy + L7 FQDN CNI / proxy.
- **Status:** `NOT EXECUTED`

---

## Section G — Real Security Tests

### `SEC-01` — Internal TLS / mTLS Enforcement (`B3`) & Zero-Downtime Dual-Direction HMAC Key Rotation
- **Domain:** Security / Transport & Cryptography
- **Objective:** Verify `INTERNAL_REQUIRE_TLS=true` with real cluster CA / service-mesh mTLS on both Direction 1 (`:8080`) and Direction 2 (`:8081`), reject plaintext HTTP and untrusted certs, and complete a full zero-downtime key rotation (`k1 -> k1+k2 -> k2`) per `docs/runbooks/payment-psp-rotation.md`.
- **Prerequisites:** Staging K8s cluster with Cert-Manager internal CA or Cilium/Linkerd mTLS enabled.
- **Environment:** Staging Kubernetes cluster.
- **Required Data:** Distinct `>= 32`-byte keys `k1`, `k2` for Direction 1 and Direction 2.
- **Detailed Procedure:**
  1. Configure `INTERNAL_REQUIRE_TLS=true` and `INTERNAL_TLS_CA_FILE` on `payment` and `server`.
  2. Attempt plaintext HTTP call or self-signed untrusted cert -> verify hard rejection.
  3. Perform 3-step key rotation (`add k2` -> `switch active to k2` -> `remove k1`) under live synthetic traffic (`5 req/s`) for both Direction 1 and Direction 2.
  4. Verify zero `401` errors during overlap, and verify a synthetic request signed with retired `k1` returns `401` after step 3.
- **Expected Result:** Strict TLS/mTLS enforcement; zero failed requests during key rotation; retired keys immediately rejected.
- **Acceptance Criteria:** `0` auth failures during rotation; `100%` rejection of plaintext, untrusted certs, and retired keys.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging K8s cluster + internal PKI / service mesh.
- **Status:** `NOT EXECUTED`

### `SEC-02` — Secret Isolation, Log Redaction & RBAC Audit
- **Domain:** Security / Secrets & Observability
- **Objective:** Audit live pod environments, logs, Prometheus `/metrics`, and HTTP error responses in staging to prove zero secret/PII/IBAN leakage and strict K8s Secret isolation.
- **Prerequisites:** Full staging flows executed (`GC-02`, `ML-02`, `NN-02`).
- **Environment:** Staging Kubernetes cluster.
- **Required Data:** Staging logs, `/metrics` scrapes, `kubectl get pod -o json` env/volume specs.
- **Detailed Procedure:**
  1. Inspect `api`, `worker`, `scheduler`, `ws` pod specs -> confirm NONE mount `numan-payment-psp-secrets` or `numan-payment-iban-secrets`.
  2. Inspect `payment` pod spec -> confirm it mounts NONE of `numan-config`, DB/Redis/Mongo/MinIO/JWT secrets.
  3. Search all staging logs & `/metrics` outputs for test IBAN prefixes (`FR14`, `DE24`, `NL55`), HMAC secrets, and PSP API keys -> assert `0` matches.
  4. Verify non-admin JWT calling `/api/v12/admin/billing/*` receives `403 Forbidden`.
- **Expected Result:** Strict secret separation; zero secret or raw IBAN matches across all logs and metrics; strict admin RBAC.
- **Acceptance Criteria:** `0` secret/IBAN occurrences; `0` unauthorized secret mounts.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster & log aggregator.
- **Status:** `NOT EXECUTED`

---

## Section H — Performance & Load Tests

> **Threshold Note:** Initial latency and throughput targets below are **baseline engineering proposals** aligned with Numan's sub-5ms cached read / ACID write architecture and **require confirmation against final production hardware sizing** before Go-Live.

### `PERF-01` — Entitlement Read Throughput & Latency Under Load (L1/L2/L3)
- **Domain:** Performance / Read Path
- **Objective:** Measure P50, P95, P99 latency and RPS on `GET /api/v12/billing/entitlement` across cache-warm and cache-miss ratios.
- **Prerequisites:** Staging cluster with production-equivalent CPU/memory limits.
- **Environment:** Staging Kubernetes cluster + k6 / Vegeta load generator.
- **Required Data:** 10,000 synthetic users (`95%` L1 hit, `4%` L2 hit, `1%` L3 miss).
- **Detailed Procedure:**
  1. Ramp from `50 RPS` to `1,000 RPS` over 10 minutes; sustain peak for 15 minutes.
  2. Record P50, P95, P99 latency, error rate, CPU, and RSS memory on `api` and Redis.
- **Expected Result:** Smooth scaling without connection pool exhaustion or OOM kills.
- **Acceptance Criteria:** *(Proposed, requires confirmation)*: P50 `< 5ms`, P95 `< 20ms`, P99 `< 50ms`, error rate `< 0.01%`.
- **Severity if Failed:** `MEDIUM`
- **External Dependencies:** Staging cluster + load generator.
- **Status:** `NOT EXECUTED`

### `PERF-02` — Concurrent Checkout, Webhook Ingest & Invoice Numbering Saturation + Overload Recovery
- **Domain:** Performance / Write Path & Resilience
- **Objective:** Measure throughput, lock contention (`billing.invoice_sequences`), CPU/memory saturation, and post-overload recovery under concurrent `payment.settled` webhooks and checkouts.
- **Prerequisites:** Staging cluster with `numan-payment` (`mock` provider for pure platform benchmark, avoiding external PSP rate limits) + PostgreSQL 16 + MinIO Billing Vault.
- **Environment:** Staging Kubernetes cluster.
- **Required Data:** Synthetic signed webhook bursts (`50` -> `250` webhooks/sec).
- **Detailed Procedure:**
  1. Ramp concurrent `payment.settled` webhooks until saturation (`P99 > 500ms` or `503` backpressure).
  2. Sustain moderate load (`50%` saturation) for a 4-hour soak test (or 24h pre-GA soak) monitoring goroutine count, heap allocs, and DB connection count.
  3. Inject a 2-minute 2x overload spike, then drop back to normal load and measure recovery time.
- **Expected Result:** Zero deadlocks, zero memory leaks, zero invoice numbering gaps, automatic recovery within `< 60s` after overload subsides.
- **Acceptance Criteria:** *(Proposed, requires confirmation)*: Webhook ingest P95 `< 150ms`, P99 `< 400ms` at `100 RPS`; flat RSS over soak duration; `0` sequence gaps.
- **Severity if Failed:** `HIGH`
- **External Dependencies:** Staging cluster + load generator.
- **Status:** `NOT EXECUTED`

---

## Section I — External Tax & Legal Compliance Validation (`B5`)

> **Mandatory Legal Disclaimer:** Every scenario below **MUST** be reviewed and signed off in writing by qualified European/French/UK/Swiss tax and consumer-law counsel. Software tests alone **cannot** certify legal compliance.

### `LEG-01` — EU-27 VAT Rates, OSS €10,000 Threshold & French CGI Art. 293 B Franchise
- **Domain:** Tax & Legal / VAT & OSS
- **Objective:** Obtain written tax-counsel certification of all 30 seeded rows in `billing.vat_rates`, French Art. 293 B franchise eligibility & SME caps, and EU OSS €10,000 rolling cross-border threshold logic.
- **Prerequisites:** Draft tax configuration table (`billing_constants.go`, `billing.vat_rates`, `vat_engine.go`).
- **Environment:** External legal/accounting review.
- **Required Data:** Current statutory EU-27 VAT rate schedule (specifically confirming Estonia 24% effective date, Romania/Slovakia statutory rates), Numan SAS legal incorporation status & turnover projection.
- **Detailed Procedure:**
  1. Tax advisor reviews all 30 seeded rates and signs off on updates to apply via `POST /api/v12/admin/billing/vat-rates/set`.
  2. Confirm whether `BILLING_FRANCHISE_ENABLED` should start `true` or `false` based on Numan SAS tax election.
  3. Confirm EU Reg 282/2011 Art. 24b country-proof policy (especially provisional IP-only pre-checkout quote behavior vs 2-signal enforcement at checkout/settlement).
- **Expected Result:** Signed tax compliance memo specifying exact initial `billing.vat_rates` rows and dynamic variable settings.
- **Acceptance Criteria:** Written approval from licensed French/EU tax counsel (expert-comptable / avocat fiscaliste).
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** External tax counsel.
- **Status:** `NOT EXECUTED`

### `LEG-02` — United Kingdom (`UK_SALES_ENABLED`) & Switzerland (`CH_SALES_ENABLED`) Jurisdictional Gates
- **Domain:** Tax & Legal / Non-EU Jurisdictions
- **Objective:** Verify UK HMRC VAT registration (zero threshold, VATA 1994) and Swiss ESTV LTVA CHF 100,000 worldwide turnover rules before ever enabling `UK_SALES_ENABLED=true` or `CH_SALES_ENABLED=true`.
- **Prerequisites:** `LEG-01` in progress; `PG-05` passed.
- **Environment:** External legal/accounting review.
- **Required Data:** Numan SAS worldwide revenue forecast, ECB/SNB daily FX feed integration for `EUR/CHF` & `GBP/EUR` in `billing.fx_rates`.
- **Detailed Procedure:**
  1. Confirm `UK_SALES_ENABLED=false` and `CH_SALES_ENABLED=false` remain disabled at EU launch.
  2. Before enabling GB: register with HMRC, verify UK VAT invoice mentions.
  3. Before enabling CH: confirm worldwide vs Swiss turnover calculation against LTVA Art. 10 and validate automated SNB/ECB `EUR/CHF` FX ingestion.
- **Expected Result:** Both non-EU gates stay fail-closed until respective registrations and counsel approvals are recorded.
- **Acceptance Criteria:** Written sign-off per jurisdiction prior to flipping feature flags.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** UK/Swiss tax counsel & HMRC/ESTV registration.
- **Status:** `NOT EXECUTED`

### `LEG-03` — Invoicing, Credit Notes, 10-Year Retention, GDPR Carve-Out & Consumer Law Notices
- **Domain:** Tax & Legal / Commercial, Consumer & Privacy Law
- **Objective:** Validate rendered PDF invoices (`FAC-*`) & credit notes (`AVO-*`), real seller legal entity block (`SIRET`/`SIREN`/`VAT_OR_OSS_ID`), 10-year Code de commerce Art. L123-22 retention + GDPR Art. 17(3)(b) anonymization scope, EU Directive 2011/83/EU withdrawal-waiver wording (`waiver_text_hash`), French Loi Chatel annual renewal notice (`billing_annual_renewal_reminder.html`), and SEPA Direct Debit pre-notification lead times.
- **Prerequisites:** Sample rendered PDFs from `invoice_service_test.go`, all 7 `billing_*.html` email templates, GDPR erasure spec.
- **Environment:** External legal & DPO review.
- **Required Data:** Real Numan SAS corporate registration data, canonical Terms of Sale & withdrawal-waiver text.
- **Detailed Procedure:**
  1. Counsel reviews rendered `FAC` and `AVO` PDFs against French CGI Annexe II Art. 242 nonies A mandatory mentions.
  2. Counsel authors and signs off canonical withdrawal-waiver text and records its SHA-256 hash (`waiver_text_hash`) for frontend & backend enforcement.
  3. Counsel reviews Loi Chatel (30–90 days), 3-click cancellation confirmation, and SEPA pre-notification (14 days default) email templates.
  4. DPO signs off on pseudonymized fields retained for 10 years after user erasure (`invoices`, `credit_notes`, `consumer_consents`, `vat_country_proofs`, `iban_blacklist`).
- **Expected Result:** Signed legal & DPO compliance dossier; real `BILLING_LEGAL_*` values configured for production.
- **Acceptance Criteria:** Written approval from legal counsel and DPO; zero placeholder `00000000000000` SIRET/SIREN in non-dev environments.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Legal counsel & DPO.
- **Status:** `NOT EXECUTED`

---

## Section J — Live Frankfurter v2 FX, Dynamic Grace Period & Ambiguous Refund Validation

### `FX-01` — Live Frankfurter v2 Connectivity, Blended Rates & Attribution (`expand=providers`)
- **Domain:** Foreign Exchange / Frankfurter v2 API Integration
- **Objective:** Verify live keyless HTTPS fetches against `https://api.frankfurter.dev/v2/rates?base=EUR&quotes=GBP,CHF&expand=providers` and `GET /v2/rate/EUR/GBP`, exact `math/big.Rat` integer micros persistence in `billing.fx_rates` (`provider = frankfurter_v2_blended`, `is_blended = true`, `attribution_json`), short-lived Redis lookup caching (`billing:fx:*`), and safe outage degradation.
- **Prerequisites:** Staging `server` with egress HTTPS to `api.frankfurter.dev` enabled (zero API key or subscription required).
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Commercial multi-currency pricing requests (`EUR -> GBP`, `EUR -> CHF`).
- **Detailed Procedure:**
  1. Trigger `FrankfurterProvider.FetchRateWithOptions` for `EUR -> GBP` and `EUR -> CHF` (blended + `expand=providers`) against live `https://api.frankfurter.dev`.
  2. Confirm `billing.fx_rates` stores positive integer `rate_micros`, `is_blended = true`, `provider = 'frankfurter_v2_blended'`, complete per-provider `attribution_json` (preserving each provider's `key`, individual observation `date`, exact `rate`, optional `excluded` flag, and any extra fields), and `rounding_rule = 'half_up_integer_micros'`.
  3. Confirm Redis `billing:fx:frankfurter_v2_blended:EUR:GBP:<date>` is populated and serves subsequent lookups without hitting `api.frankfurter.dev`.
- **Expected Result:** Live Frankfurter v2 JSON array & attribution parsed with zero float64; durable PG persistence and Redis L1 cache hit verified.
- **Acceptance Criteria:** Zero API keys required; zero float drift; complete attribution provenance stored.
- **Severity if Failed:** `HIGH`
- **External Dependencies:** Live Frankfurter v2 public API (`https://api.frankfurter.dev/`).
- **Status:** `NOT EXECUTED`

### `FX-02` — Frankfurter v2 Provider-Specific Retrieval (`providers=ecb`), Freshness & Historical Reproducibility
- **Domain:** Foreign Exchange / Tax Accounting & Historical Reproducibility
- **Objective:** Verify `providers=ecb` retrieves official ECB rates (`provider = frankfurter_v2_ecb`, `is_blended = false`), verify per-use-case freshness windows (`BILLING_FX_COMMERCIAL_MAX_AGE` vs `BILLING_FX_TAX_MAX_AGE` vs `BILLING_FX_SWISS_TURNOVER_MAX_AGE`), verify historical date queries (`date=YYYY-MM-DD`) reproduce exact prior-date rates, and verify fail-closed `503 BILLING_FX_RATE_UNAVAILABLE` when Frankfurter is blocked and cached/persisted rates exceed use-case freshness.
- **Prerequisites:** `FX-01` passed; staging PostgreSQL 16 + Redis 7.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Historical invoice dates and current non-EUR transactions (`GBP`, `CHF`).
- **Detailed Procedure:**
  1. Fetch `EUR -> GBP` and `EUR -> CHF` for `FXUseCaseTaxAccounting` and `FXUseCaseSwissTurnover` -> verify `providers=ecb` is requested, `is_blended = false` is stored alongside the blended row on the same date without conflict, and `commercial_margin_bps = 0`.
  2. Query a historical date (`date=2026-06-15`) -> verify exact historical observation is persisted and subsequent accounting recalculations reuse the persisted historical rate rather than today's rate.
  3. Lower `BILLING_FX_COMMERCIAL_MAX_AGE` via dynamic variables while blocking egress to `api.frankfurter.dev` -> verify stale commercial requests fail closed `503` while fresh official ECB tax rates within `BILLING_FX_TAX_MAX_AGE` continue serving from PostgreSQL.
- **Expected Result:** Blended and official ECB rates coexist without cross-contamination; per-use-case freshness enforced; historical calculations 100% reproducible.
- **Acceptance Criteria:** Zero blended rates ever used for `tax_accounting` or `swiss_turnover`; zero `1:1` fallback on outage/staleness.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Live Frankfurter v2 API (`api.frankfurter.dev`), real PostgreSQL 16, real Redis 7.
- **Status:** `NOT EXECUTED`

### `ENT-01` — Dynamic Variable `BILLING_SUBSCRIPTION_GRACE_PERIOD` Multi-Replica Hot Propagation (Zero Restart)
- **Domain:** Subscriptions & Access Control / Dynamic Variables & Kubernetes
- **Objective:** Verify `BILLING_SUBSCRIPTION_GRACE_PERIOD` is updated via `PATCH /api/v12/admin/variables/update`, persists in Redis, propagates across `>= 2` API replicas via `DynamicVariablesSync` Pub/Sub **without any Kubernetes Deployment restart**, enforces `now < current_period_end_ms + grace_period` (denying exact boundary, `revoked_chargeback`, and `suspended`), and confirm Kubernetes manifests/ConfigMaps no longer define `SUBSCRIPTION_GRACE_PERIOD`.
- **Prerequisites:** Staging Kubernetes cluster with `>= 2` `api` replicas, Redis 7, MongoDB 7, PostgreSQL 16.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Test user with active subscription expiring within 2 minutes, plus one `revoked_chargeback` user and one `suspended` user.
- **Detailed Procedure:**
  1. Inspect rendered `ConfigMap/numan-config`, `Deployment/api`, and `Deployment/payment` -> confirm `SUBSCRIPTION_GRACE_PERIOD` / `BILLING_SUBSCRIPTION_GRACE_PERIOD` is completely absent from Kubernetes manifests and pod env vars.
  2. Record `api` pod UIDs and restart counts (`kubectl get pods -l app=api`).
  3. Send `PATCH /api/v12/admin/variables/update` with `{"BILLING_SUBSCRIPTION_GRACE_PERIOD": "15m"}` to Replica A.
  4. Verify Replica B receives the `DynamicVariablesSync` Pub/Sub update within `< 2s` and immediately permits access for the expired user within `period_end + 15m` while denying exact boundary `period_end + 15m`, `revoked_chargeback`, and `suspended`.
  5. Confirm `api`, `worker`, and `payment` pod UIDs and restart counts did **not** change (zero Deployment restart required).
  6. Submit invalid payloads (`""`, `"-5m"`, `"invalid"`, `"999999999999h"`) -> verify `400 Bad Request` with zero mutation.
- **Expected Result:** Instant cross-replica hot propagation with zero pod restarts; strict boundary & revocation enforcement; invalid values rejected fail-closed.
- **Acceptance Criteria:** Zero Deployment restarts; 100% consistency across all API replicas; zero unauthorized accesses.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster (`>= 2` API replicas), Redis 7, PostgreSQL 16.
- **Status:** `NOT EXECUTED`

### `ENT-02` — Redis Dynamic Variable Notification Outage & Entitlement PostgreSQL Fallback Drill
- **Domain:** Subscriptions & Access Control / Resilience
- **Objective:** Verify behavior when Redis Pub/Sub notifications are disrupted or Redis is temporarily unreachable: admin variable writes fail closed (`500 CodeCacheError`), missed Pub/Sub events self-heal via the 30s reconciliation loop once Redis returns, and entitlement middleware degrades safely to authoritative PostgreSQL L3 (failing closed `503` if PostgreSQL is also unreachable).
- **Prerequisites:** `ENT-01` passed.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Active and revoked test users.
- **Detailed Procedure:**
  1. Sever Redis connectivity from Replica A -> attempt `PATCH /api/v12/admin/variables/update` -> assert HTTP `500` `CACHE_ERROR` with no split-brain in-memory mutation.
  2. While Redis is isolated, invoke paid route guarded by `RequireEntitlementMiddleware` -> assert active user succeeds via PostgreSQL L3 and `revoked_chargeback` user is denied `403` (stale Mongo L2 bypassed).
  3. Restore Redis after updating `BILLING_SUBSCRIPTION_GRACE_PERIOD` on Replica B while Replica A's Pub/Sub was disconnected -> verify Replica A's 30s reconciliation loop converges to the new Redis version automatically.
  4. Isolate PostgreSQL + flush Redis -> verify paid route fails closed with HTTP `503`.
- **Expected Result:** Zero split-brain updates, zero stale revoked access during Redis outage, automatic reconciliation recovery, fail-closed `503` on PG outage.
- **Acceptance Criteria:** 100% fail-closed behavior on authority loss; automatic convergence within `<= 35s` after Redis recovery.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, Redis 7, PostgreSQL 16.
- **Status:** `NOT EXECUTED`

---

### Additional Subscription Lifecycle Tests (`SUB-01` .. `SUB-02`)

#### `SUB-01` — Subscription Renewal, Failed Recurring Payment, Retry Policy & Grace-Period Lifecycle
- **Domain:** Subscriptions / Recurring Billing & Entitlement State Machine
- **Objective:** Verify the complete recurring subscription lifecycle, including successful renewal, failed recurring payment, configured retry behavior, grace-period enforcement, recovery after successful retry, and final suspension or revocation according to the implemented business policy.
- **Prerequisites:** `ENT-01`, `ENT-02`, and the relevant PSP sandbox payment scenario passed; recurring subscription support available in staging.
- **Environment:** Staging Kubernetes cluster with PostgreSQL 16, Redis 7, and PSP sandbox.
- **Required Data:** Test subscription with a persisted accepted-price snapshot, configurable renewal date, deterministic PSP success and failure responses, and a controllable test clock or equivalent safe time-control mechanism.
- **Detailed Procedure:**
  1. Create a subscription with an accepted price snapshot and a known billing interval.
  2. Trigger its scheduled renewal -> verify that the PSP receives the accepted amount and currency rather than a newly resolved catalog price.
  3. Simulate a successful recurring payment -> verify one renewal transaction, one period extension, and one corresponding invoice.
  4. Simulate a failed recurring payment -> verify the documented retry schedule, durable retry state, and absence of an unauthorized period extension.
  5. Advance the test clock across `current_period_end` and the configured grace boundary -> verify access follows the exact entitlement rule.
  6. Restore PSP payment success during the permitted recovery window -> verify the subscription recovers without duplicate charges or duplicate invoices.
  7. Exhaust the configured retry policy -> verify the final subscription and entitlement states match the documented policy.
- **Expected Result:** Recurring billing, retries, subscription periods, invoices, and entitlement decisions remain consistent through success and failure paths.
- **Acceptance Criteria:** Zero duplicate renewal charges; zero duplicate invoices; accepted price snapshot preserved; exact grace-boundary enforcement; no access beyond the final authorized period.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, PostgreSQL 16, Redis 7, PSP recurring-payment sandbox.
- **Status:** `NOT EXECUTED`

#### `SUB-02` — Subscription Cancellation Timing, Renewal Race & Terminal-State Protection
- **Domain:** Subscriptions / State Transitions & Concurrency
- **Objective:** Verify cancellation behavior at the end of the current period, immediate cancellation where explicitly supported, and race conditions between cancellation, recurring renewal, payment settlement, chargeback, and webhook delivery.
- **Prerequisites:** `SUB-01` and the relevant PSP cancellation scenario passed.
- **Environment:** Staging Kubernetes cluster with PostgreSQL 16 and PSP sandbox.
- **Required Data:** Active recurring subscription, accepted price snapshot, authenticated administrator and customer test accounts, and deterministic cancellation/renewal/webhook fixtures.
- **Detailed Procedure:**
  1. Request cancellation at period end -> verify that the subscription remains active only until its authorized end date and that no later renewal is scheduled.
  2. Request cancellation immediately where the product policy and provider integration support it -> verify the documented effective date and entitlement behavior.
  3. Race a cancellation request against a scheduled renewal job -> verify that database locking and state-transition rules prevent an unauthorized renewal or duplicate cancellation.
  4. Deliver a delayed successful-payment webhook after cancellation -> verify that the event is reconciled without silently reactivating a terminal or cancelled subscription.
  5. Deliver duplicate and out-of-order cancellation, settlement, and chargeback events -> verify deterministic state transitions and durable event deduplication.
  6. Verify that a `revoked_chargeback` or otherwise terminally revoked subscription cannot be reactivated by a stale success webhook.
- **Expected Result:** Subscription state transitions remain deterministic under concurrent operations and delayed or duplicated provider events.
- **Acceptance Criteria:** Zero unauthorized renewals; zero terminal-state resurrection; zero duplicate cancellation or settlement effects; entitlement state consistent with the final authorized subscription state.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, PostgreSQL 16, PSP sandbox or deterministic event simulator.
- **Status:** `NOT EXECUTED`

---

## Section K — Multi-Currency Price Catalog, Cache Consistency & Snapshot Validation

### `PC-01` — PostgreSQL Price Catalog Persistence, Constraints & Audit Trail (`billing.prices`)
- **Domain:** Price Catalog / PostgreSQL 16
- **Objective:** Verify `billing.prices` and `billing.price_audit_events` enforce stable UUID primary keys, positive integer minor units, `one_time` vs `subscription` interval `CHECK` constraints, mutual exclusivity of `auto_convert = true` with manual `amount_gbp_minor`/`amount_chf_minor`, and transactional audit logging.
- **Prerequisites:** `PG-01` passed.
- **Environment:** Isolated staging PostgreSQL 16 instance.
- **Required Data:** Sample manual and auto-converted one-time and subscription prices.
- **Detailed Procedure:**
  1. Create one-time manual price (`EUR=999`, `GBP=899`, `CHF=NULL`) and monthly/yearly auto-converted subscription prices via admin endpoints -> verify rows in `billing.prices` and matching `'create'` rows in `billing.price_audit_events`.
  2. Attempt direct SQL inserts violating `chk_billing_prices_interval_by_type` (one-time with `'month'` interval; subscription with `NULL` interval) and `chk_billing_prices_auto_convert_no_manual_fx` (`auto_convert = true` with non-null `amount_gbp_minor`) -> verify PostgreSQL rejects all with constraint errors.
  3. Attempt `UPDATE billing.price_audit_events SET reason = 'tampered'` and `DELETE FROM billing.price_audit_events` -> verify `trg_price_audit_events_immutable` raises an exception blocking both; verify production non-owner app role lacks `UPDATE`, `DELETE`, `TRUNCATE`, and table ownership on `billing.price_audit_events`.
  4. Verify `billing.checkouts.price_id`, `billing.subscriptions.price_id`, and `billing.price_cache_outbox.price_id` foreign keys reference `billing.prices(id)`.
- **Expected Result:** All valid catalog entries persist with stable UUIDs and transactional audit rows; all invalid DB states rejected by engine constraints.
- **Acceptance Criteria:** Zero constraint bypasses; 1:1 audit trail coverage for every mutation.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server.
- **Status:** `NOT EXECUTED`

### `PC-02` — Redis Price-Cache Invalidation, Multi-Replica Consistency & Outage Fallback
- **Domain:** Price Catalog / Redis 7 & Multi-Replica Consistency
- **Objective:** Verify price catalog reads warm Redis (`billing:price:{uuid}`, `billing:price:resolved:*`), admin updates/deactivations atomically invalidate Redis and broadcast `BillingPriceSync` across `>= 2` API replicas, and Redis outages fall back transparently to authoritative PostgreSQL without data loss.
- **Prerequisites:** `PC-01` passed; `>= 2` `api` replicas connected to shared Redis 7 + PostgreSQL 16.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Active manual & auto-converted price UUIDs.
- **Detailed Procedure:**
  1. Read price UUID on Replica A & Replica B -> verify L1 Redis cache populated (`billing:price:{uuid}`) and resolved commercial price cached under collision-free key (`billing:price:resolved:<uuid>:v<ver>:...`).
  2. Update `amount_eur_minor` via `PUT /api/v12/admin/billing/prices/update` on Replica A -> verify `billing.price_cache_outbox` row is inserted atomically, `billing:price_ver:{uuid}` increments, old `billing:price:{uuid}` is deleted, `BillingPriceSync` event fires, outbox row is marked processed, and Replica B immediately returns the new price and version.
  3. Simulate post-commit crash / Redis outage during update -> verify API returns `200 OK`, pending `billing.price_cache_outbox` row remains `processed_at_ms = 0`, reads fall back to PostgreSQL while Redis is down, and once Redis returns, `billing_reconcile_price_cache_outbox` (`30s` cadence) drains the outbox and converges all replicas (hard-capped by `60s` `MinuteTTL`).
  4. Change `BILLING_FX_COMMERCIAL_MARGIN_BPS` -> verify resolved cache key changes immediately (zero stale cached commercial price).
- **Expected Result:** Zero stale prices served across replicas after update/deactivation; transparent PostgreSQL fallback during Redis outage.
- **Acceptance Criteria:** Immediate post-update convergence across all replicas; zero lost writes during Redis outage.
- **Severity if Failed:** `HIGH`
- **External Dependencies:** Staging Kubernetes cluster (`>= 2` API replicas), Redis 7, PostgreSQL 16.
- **Status:** `NOT EXECUTED`

### `PC-03` — Immutable Accepted Price Snapshots & Subscription Renewal Price Stability
- **Domain:** Price Catalog / Commercial Immutability & Renewals
- **Objective:** Verify that an accepted customer price snapshot persisted on a checkout/subscription (`price_snapshot_json`) remains immutable and that recurring subscription renewals continue charging the customer's accepted currency and amount (e.g. `GBP 8.99`) even after catalog repricing, deactivation, or live FX rate shifts.
- **Prerequisites:** `PC-01` & `PC-02` passed.
- **Environment:** Staging Kubernetes namespace + PostgreSQL 16.
- **Required Data:** Active subscription referencing a catalog price UUID with persisted `price_snapshot_json` (`GBP 899`).
- **Detailed Procedure:**
  1. Persist a checkout & active subscription with `AcceptedPriceSnapshot` (`GBP 899`, `EUR 1000`, FX provenance, margin, rounding policy).
  2. Update the catalog price EUR amount from `1000` to `1500` and subsequently deactivate the catalog price.
  3. Trigger subscription renewal price resolution -> verify renewal currency remains `GBP` and amount remains exact `899` minor units, while new purchase attempts against the deactivated price UUID are rejected (`409`).
- **Expected Result:** Existing subscription renewal price is 100% insulated from catalog edits, deactivation, and FX changes; snapshot fields remain intact.
- **Acceptance Criteria:** Zero unauthorized renewal price drift; 100% immutable snapshot provenance.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16 server, staging backend.
- **Status:** `NOT EXECUTED`

### `PC-04` — Administrative Price-Management Authorization & Security Controls
- **Domain:** Price Catalog / Security & RBAC
- **Objective:** Verify all 5 `/api/v12/admin/billing/prices/*` endpoints enforce WireGuard + JWT + HMAC + `AdminGuard` + Zero-Trust `LeftAdmin` authorization, resolve actor identity strictly from authenticated context (ignoring spoofed body fields), and return accurate HTTP status codes (`401`/`403`/`400`/`422`/`404`/`409`).
- **Prerequisites:** Staging API deployed behind WireGuard/Ingress.
- **Environment:** Staging Kubernetes namespace.
- **Required Data:** Unauthenticated client, standard user JWT (`grade=0`), admin JWT (`grade=4`), non-existent UUID.
- **Detailed Procedure:**
  1. Call `/admin/billing/prices/create` without JWT -> assert `401 Unauthorized`.
  2. Call with non-admin JWT -> assert `403 Forbidden`.
  3. Call with admin JWT and invalid price payload (negative amount, one-time with interval, competing `auto_convert=true` + manual GBP) -> assert `400` or `422` (NEVER `403`).
  4. Submit valid create with spoofed `"actor_user_id": 1` in body -> assert `201 Created` and `created_by_user_id` + `billing.price_audit_events.actor_user_id` equal the authenticated JWT admin ID.
  5. Query missing UUID -> assert `404 Not Found`; submit concurrent stale `expected_version` update -> assert `409 Conflict`.
- **Expected Result:** Every auth, permission, status code, and audit-identity invariant holds end-to-end.
- **Acceptance Criteria:** Zero privilege escalation, zero spoofed audit identities, exact HTTP status code compliance.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, Auth/WireGuard middleware, PostgreSQL 16.
- **Status:** `NOT EXECUTED`

### `PC-05` — Catalog `price_id` Checkout Integration & Accepted Snapshot Propagation
- **Domain:** Price Catalog / Checkout & Subscription Integration
- **Objective:** Validate the future integration between the multi-currency price catalog and the checkout/subscription purchase flow: an active catalog `price_id` must be resolved, validated, and snapshotted at purchase time, with the accepted snapshot propagated to the resulting subscription. This scenario must not be considered implemented merely because catalog CRUD and snapshot storage exist.
- **Prerequisites:** `PC-01`, `PC-02`, and `PC-03` passed; the application implements an explicitly documented catalog-backed checkout flow.
- **Environment:** Staging Kubernetes cluster with PostgreSQL 16, Redis 7, and PSP sandbox or deterministic simulator.
- **Required Data:** Active manual and auto-converted price UUIDs; inactive price UUID; supported EUR, GBP, and CHF purchase cases; test customer; configured commercial FX policy.
- **Detailed Procedure:**
  1. Submit a checkout request using an active `price_id` and a supported currency -> verify that the backend resolves the authoritative catalog price and does not trust a client-supplied amount.
  2. Attempt to override the amount, currency conversion rate, margin, or rounding result in the request body -> verify that client-supplied pricing values cannot override the server-resolved price.
  3. Purchase a manual-currency price in a configured currency -> verify that the exact configured minor-unit amount is used.
  4. Request a currency that is not configured for a manual price -> verify an explicit validation failure, with no silent EUR fallback or zero-value checkout.
  5. Purchase an auto-converted price -> verify that the accepted snapshot contains the resolved amount, currency, original EUR amount, FX rate, FX date, provider provenance, margin, rounding policy, pricing mode, catalog version, and acceptance timestamp.
  6. Complete the PSP payment -> verify that the checkout snapshot is propagated unchanged to the resulting subscription.
  7. Deactivate or reprice the catalog entry after checkout creation -> verify that the existing checkout and any resulting subscription retain the accepted snapshot, while new purchase attempts against the inactive price are rejected.
  8. Verify that legacy `plan_code` checkout behavior remains backward-compatible if it is intentionally retained during the migration period.
- **Expected Result:** Catalog-backed purchases use server-authoritative pricing and persist a complete immutable accepted-price snapshot through checkout and subscription creation.
- **Acceptance Criteria:** Zero client-controlled price overrides; zero silent currency fallback; 100% snapshot propagation integrity; no repricing of an already accepted purchase; inactive catalog prices cannot be used for new purchases.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, PostgreSQL 16, Redis 7, PSP sandbox or deterministic simulator.
- **Status:** `NOT EXECUTED`

---

### `RF-01` — Ambiguous Refund Timeout & `ReconcilePendingRefunds` Safe Recovery Drill
- **Domain:** Financial Ledger & Reconciliation / Refunds
- **Objective:** Verify that an upstream PSP timeout during `POST /api/v12/admin/billing/refund` records an `ambiguous` refund row (keeping balance locked and returning `502 BILLING_REFUND_AMBIGUOUS`), blocks duplicate retries, and is safely resolved by the `billing_reconcile_pending_refunds` scheduler job without re-issuing a second PSP refund.
- **Prerequisites:** Staging cluster + PSP sandbox + fault-injection proxy (or simulated upstream timeout).
- **Environment:** Staging Kubernetes namespace + PSP Sandbox.
- **Required Data:** Settled sandbox payment (`1000` minor units) with `FAC-*` invoice.
- **Detailed Procedure:**
  1. Inject a 15s upstream timeout on `POST /internal/payment/v1/refunds` -> invoke `POST /api/v12/admin/billing/refund` (`400` minor units, `idem-amb-1`) -> assert HTTP `502` `BILLING_REFUND_AMBIGUOUS` and `billing.refunds.status = 'ambiguous'`.
  2. Replay `idem-amb-1` -> assert HTTP `502` `BILLING_REFUND_AMBIGUOUS` with zero second PSP call.
  3. Attempt new refund for `700` minor units -> assert rejected (`400`) because `400` remains locked.
  4. Remove fault injection and run `billing_reconcile_pending_refunds` -> assert read-only `QueryStatus(refund|payment)` resolves row to `succeeded` (with proportional `-400` credit note) or `failed` (releasing balance).
- **Expected Result:** Zero double-refunds; reservation locked until reconciled; exact credit note alignment.
- **Acceptance Criteria:** 100% ledger parity with PSP sandbox dashboard after timeout recovery.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Real PostgreSQL 16, PSP Sandbox, Staging cluster.
- **Status:** `NOT EXECUTED`

---

## Section L — Additional Billing & Financial Integrity Tests

### `BILL-01` — End-to-End VAT Calculation, Checkout Tax Snapshot & Invoice Reproducibility
- **Domain:** Billing / VAT Calculation & Fiscal Traceability
- **Objective:** Verify that the VAT jurisdiction, applicable rate, tax basis, tax amount, and fiscal evidence selected during checkout are preserved and reproduced consistently in the issued invoice, independently of later VAT-rate configuration changes.
- **Prerequisites:** `PG-01` passed; `LEG-01` legal review completed before any production tax decision; VAT engine and checkout tax snapshot functionality available.
- **Environment:** Staging Kubernetes cluster with PostgreSQL 16 and representative test VAT configuration.
- **Required Data:** Synthetic customer locations and VAT evidence for domestic, intra-EU cross-border, and non-EU cases; configured VAT rates with known effective dates; test prices in minor units.
- **Detailed Procedure:**
  1. Create representative taxable checkout scenarios for domestic sales, intra-EU cross-border sales, and an applicable non-EU jurisdiction.
  2. Verify that the tax engine selects the expected jurisdiction and rate based on the configured customer evidence and effective date.
  3. Verify that the checkout persists the applicable VAT jurisdiction, rate, taxable basis, tax amount, currency, and relevant country-proof references or evidence identifiers.
  4. Complete payment and issue the invoice -> verify that invoice tax values exactly match the accepted checkout tax snapshot.
  5. Change the applicable VAT-rate configuration after the original purchase -> verify that the historical invoice and its tax snapshot remain unchanged.
  6. Attempt a checkout with missing or insufficient jurisdiction evidence where the policy requires stronger proof -> verify that the system follows its documented fail-closed or provisional-quote behavior.
  7. Recalculate the original transaction using its persisted historical inputs -> verify exact reproducibility without silently using the current VAT rate.
- **Expected Result:** Checkout, payment, tax calculation, and invoice records preserve one consistent fiscal calculation with sufficient historical evidence for audit.
- **Acceptance Criteria:** Zero unexplained discrepancy between accepted checkout tax and issued invoice; zero historical invoice mutation after VAT configuration changes; all jurisdiction decisions traceable to persisted evidence and effective-date rules.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging backend, PostgreSQL 16, representative VAT fixtures, external tax-counsel approval for production rules.
- **Status:** `NOT EXECUTED`

### `BILL-02` — Settlement-to-Ledger Atomicity, Invoice Uniqueness & Recovery After Partial Failure
- **Domain:** Billing / Financial Consistency & Distributed Transaction Recovery
- **Objective:** Verify that a confirmed payment settlement produces a consistent durable billing result even when failures occur between webhook receipt, ledger persistence, invoice creation, entitlement activation, and asynchronous side effects.
- **Prerequisites:** `PG-01`, `PG-03`, `PG-04`, and `PAY-03` passed.
- **Environment:** Staging Kubernetes cluster with PostgreSQL 16, Redis 7, and PSP sandbox or deterministic simulator.
- **Required Data:** Test checkout, signed settlement webhook, fault-injection capability at documented processing boundaries, and a way to inspect the billing ledger, invoice, entitlement, and event-processing records.
- **Detailed Procedure:**
  1. Process a successful settlement under normal conditions -> verify the expected durable payment, ledger, invoice, and entitlement state.
  2. Inject a process failure immediately after webhook authentication but before durable event processing -> redeliver the webhook and verify successful recovery.
  3. Inject a failure after durable settlement persistence but before invoice issuance -> verify that retry or reconciliation completes invoice issuance without creating a second settlement.
  4. Inject a failure after invoice issuance but before entitlement cache propagation -> verify that the durable billing state remains correct and entitlement state converges through the documented recovery path.
  5. Deliver the same settlement event to multiple API replicas while one replica is restarted -> verify that only one financial effect is committed.
  6. Compare the final PostgreSQL records with the PSP sandbox transaction state and the issued fiscal documents.
- **Expected Result:** Every accepted settlement converges to one consistent durable billing outcome despite process crashes and asynchronous side-effect failures.
- **Acceptance Criteria:** Exactly one settlement ledger effect and one invoice per logical payment; no lost confirmed payments; no duplicate invoices; entitlement eventually matches the authoritative PostgreSQL state.
- **Severity if Failed:** `BLOCKER`
- **External Dependencies:** Staging Kubernetes cluster, PostgreSQL 16, Redis 7, PSP sandbox or deterministic simulator, fault-injection tooling.
- **Status:** `NOT EXECUTED`

---

## Addition Review Notes

- `PAY-01` validates the canonical internal authentication contract. It complements, rather than replaces, the existing live TLS and HMAC key-rotation scenario `SEC-01`.
- `PAY-02` validates the architectural provider boundary and canonical adapter behavior. It is not a request to add a new PSP or change the current provider configuration.
- `PAY-03` focuses on concurrent checkout and settlement deduplication across replicas. It complements the existing Direction 2 anti-replay test `RD-02`.
- `SUB-01` and `SUB-02` cover recurring lifecycle behavior and race conditions not fully demonstrated by the supplied grace-period and PSP-specific scenarios.
- `PC-05` is particularly important because the implementation report explicitly states that catalog-backed `price_id` checkout integration is not yet implemented. This scenario is therefore a future acceptance test, not a claim that the current application already supports it.
- `BILL-01` and `BILL-02` validate end-to-end fiscal and financial consistency, beyond isolated database constraints and external legal review.

> **Execution Evidence Policy:** Do not mark any scenario as passed based solely on unit tests, mocks, static checks, or a successful local build. Record the actual environment, evidence, execution date, and result when each real validation is performed.
