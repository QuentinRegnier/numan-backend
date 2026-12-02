# Known Technical Pitfalls (`common-pitfalls.md`)

This knowledge base records real issues observed in `numan-backend` to prevent regressions.

---

## 1. Column Count Mismatch Between `rows.Scan()`, `schema.sql`, and Test Mocks
- **Symptom:**
  `sql: expected 13 destination arguments in Scan, not 29` (observed in `internal/service/auth_service/add_certification_service_test.go`).
- **Root Cause:**
  `postgres.FuncLoadUser` (`internal/repository/postgres/func_load_user.go`) and view `auth.users_l3` (`schema.sql`) return and scan **29 columns**, while older `test.NewMockRows(...)` mocks (and a stale `"24-column shape"` comment in `schema.sql`) were not updated when 2FA, `trust_score`, and `last_infraction_at` columns were added.
- **Prevention:**
  Always run `make check-sql` (`python3 skills/schema-contract-validator/scripts/check_sql_scans.py`) and update all `FuncLoad*` test mocks whenever a column is added to a model or `schema.sql`.

## 2. Post Visibility Filter (`visibility >= 0` vs `visibility != 2`)
- **Symptom:**
  Friends-only posts (`visibility = 2`) disappear from queries and risk premature removal by orphan cleanup workers.
- **Root Cause:**
  In `schema.sql` (Decision D2), `-1` denotes soft-deleted posts whereas `2` denotes friends-only visibility.
- **Prevention:**
  Always filter active posts with `visibility >= 0`.

## 3. `pq.CopyIn` Incompatibility with `timestamptz`
- **Symptom:**
  PostgreSQL errors during worker batch flush on `int64` timestamp fields.
- **Root Cause:**
  `pq.CopyIn` serializes Go `int64` values as decimal text (e.g., `'1717600000000'`), which PostgreSQL rejects for `timestamptz`.
- **Prevention:**
  Every worker-persisted epoch-ms column must be `BIGINT` (`schema.sql` Decision D1).

## 4. Confusing Static Internal HMAC Signatures with Public API Ratchet HMAC
- **Root Cause:**
  `security.GenerateHMAC` (`internal/pkg/security/hmac_utils.go`) is strictly for internal service signatures (S3 / watermark microservice). Public API and WebSocket requests use rotating session Ratchet secrets in `internal/api/middleware/hmac.go`.

## 5. Open Moderation Report Guard (`r.state IN (0, 1)` vs `r.state < 2`)
- **Symptom:**
  Soft-deleted posts/media linked to **dismissed/rejected reports (`state = -1`)** are permanently exempted from cleanup, causing silent storage leaks.
- **Root Cause:**
  In `moderation.reports`, `-1` means dismissed/rejected, `0` means pending, `1` means under review, and `2` means resolved. Writing `r.state < 2` accidentally matches `-1` (dismissed)!
- **Prevention:**
  Always check active/open reports with `r.state IN (0, 1)` in SQL cleanup functions (`content.func_claim_media_for_hard_delete`, `content.func_hard_delete_*`).

## 6. Missing `updated_at` Refresh on Soft-Delete
- **Symptom:**
  Old posts/comments/messages/POIs that are soft-deleted by a user get hard-deleted immediately on the very next cleanup run instead of waiting for the configured `*SoftDeleteRetention` grace window.
- **Root Cause:**
  Soft-delete SQL functions (`bulkDeletePostgres`) only updated `visibility = -1` without updating `updated_at = nowMs`, so cleanup queries checking `updated_at <= cutoff` evaluated the original creation date.
- **Prevention:**
  Every soft-delete mutation MUST set `updated_at = <nowMs>` alongside `visibility = -1`.

## 7. Anti-Orphan S3 Hard Delete & Scaleway S3 Cost Rules
- **Symptom:**
  Deleting `content.media` in PostgreSQL before S3 deletion leaves unreferenced orphan files billing indefinitely on Scaleway S3; calling `StatObject` before `RemoveObject` or `ListObjects` on `minio-legal-vault` multiplies paid S3 API requests.
- **Prevention:**
  - Always use the 2-phase protocol (`FuncClaimMediaForHardDelete` → `media_service.RemovePhysicalMediaBatch` with `RemoveObjects` ≤1,000 keys/request → `FuncConfirmMediaHardDelete` ONLY for confirmed paths → L1/L2 eviction).
  - Treat S3 `NoSuchKey` / `404` as idempotent success without calling `StatObject`.
  - Never write logs/JSON snapshots to MinIO/S3 (PostgreSQL `compliance.*` only), never call `ListObjects` on `minio-legal-vault`, and keep `S3EnablePrefixSweepOnAccountDelete = false` by default.

## 8. Import Cycle Between `moderation_service` and `admin_service`
- **Root Cause:**
  `admin_service` imports `moderation_service` for audit/moderation flows; having `moderation_service` import `admin_service` (e.g., to ban an author during takedown) triggers a Go package import cycle.
- **Prevention:**
  When `moderation_service` needs to ban an author during illicit takedown, call lower-level repository/cache/realtime primitives directly or extract shared orchestration into a leaf package.

## 9. Gin Context Key Casing (`"userID"` vs `"user_id"`) & Deleted Sender Sentinel (`sender_id = 0`)
- **Root Cause:**
  - `pkg.GetUserIDFromContext(c)` reads Gin context key `"userID"` (camelCase), NOT `"user_id"`. Handler tests setting `c.Set("user_id", ...)` will silently receive `401 Unauthorized`.
  - Erased users' preserved messages use `sender_id = 0` (`"deleted_user"`, `sender_is_deleted = true`). Model validators (`MessagePayload.Validate()`) and read services (`get_messages_service.go`, `sync_messages_service.go`, `conversation_service`) MUST accept `sender_id == 0` without returning `404 NotFound` or validation errors.

## 10. Missing Blank Model Imports Break `make docs` (`swag init`)
- **Symptom:**
  `swag init` fails with `cannot find type definition: foo_models.BarOutput` even though the handler compiles cleanly.
- **Root Cause:**
  Handlers that delegate directly to a service and reference a model package only inside `@Success` / `@Failure` godoc comments do not import that model package, so `swag` cannot resolve the short package identifier in that file.
- **Prevention:**
  Add a blank import (`_ "github.com/QuentinRegnier/numan-backend/internal/domain/models/foo_models"`) in any handler file whose Swagger annotations reference types not directly named in its Go code, and always verify `make docs` passes.

