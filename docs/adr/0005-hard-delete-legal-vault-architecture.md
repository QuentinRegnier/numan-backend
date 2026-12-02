# ADR 0005 — Hard Delete, CNIL Intermediate Archiving & Legal Vault Architecture

- **Status:** Accepted (implemented across `schema.sql`, `internal/variables/`, `internal/service/compliance_service/`, `internal/service/gdpr_service/`, `internal/service/media_service/hard_delete_service.go`, `internal/service/moderation_service/`, `internal/worker/`, `internal/service/scheduler_service/`, and `k8s/04-storage/minio-legal-vault.yaml`)

## Context

`numan-backend` operates a high-throughput L1 (Redis) / L2 (MongoDB) / L3 (PostgreSQL) / MinIO architecture serving EU/FR/UK users. Relying solely on soft deletes (`visibility = -1`) creates three critical risks:
1. **Regulatory Non-Compliance:** Violates GDPR Art. 5.1.e (storage limitation) and Art. 17 (right to erasure), while naive immediate hard deletion violates French LCEN Art. 6 II / Décret 2021-1362 (1-year IP/account metadata and 5-year civil identity retention) and EU DSA Art. 18/20 (illicit content evidence preservation and 6-month moderation appeal window).
2. **S3 Orphan Leaks & Scaleway Pay-Per-Use Costs:** Deleting `content.media` rows before confirming physical S3 deletion leaves unbilled-orphan risk; conversely, storing high-frequency technical logs or running `ListObjects` / `StatObject` sweeps on object storage generates unbounded Scaleway S3 API request charges.
3. **Resurrection & Cache Contamination:** Partial deletions across L3/L2/L1 leave stale user entries in TTL-0 Redis indexes (`UsersLex`, `RankedPosts`, `Sessions`) or resurrect erased accounts after a PostgreSQL backup restore.

## Decision

1. **PostgreSQL-Only Compliance Schema (`compliance.*`) for All Logs, Vaults & Snapshots:**
   - Store `lcen_identity_vault` (AES-256-GCM encrypted civil identity + HMAC-SHA256 email hash), monthly-partitioned `lcen_activity_logs`, `erasure_requests`, `moderation_archive`, `vault_access_audit`, and `moderation.legal_holds.snapshot_json` **exclusively in PostgreSQL** (fixed-cost server).
   - Explicitly exclude `EntityLCENLog`, `EntityLegalHold`, and `EntityErasureRequest` from Redis L1 Object Cache and MongoDB L2 (`mongo_batch.go`).
2. **Isolated Binary-Only Legal Vault (`minio-legal-vault`):**
   - Deploy a dedicated Kubernetes MinIO pool (`k8s/04-storage/minio-legal-vault.yaml`) with strict NetworkPolicy and least-privilege IAM, used **exclusively** for frozen binary media sealed with SHA-256 under explicit judicial `legal_holds` or severe illicit takedowns.
   - Enforce zero `StatObject` before delete, batched `RemoveObjects` (≤1,000 keys/request), zero `ListObjects` on `minio-legal-vault` (expirations driven purely from PostgreSQL `vault_media_paths`), and `S3EnablePrefixSweepOnAccountDelete = false` by default.
3. **2-Phase Anti-Orphan S3 Hard Delete Protocol:**
   - Media physical deletion follows `Claim (visibility = -3, purge_claimed_at lease) → MinIO RemoveObjects → Confirm SQL DELETE → Evict L1 → Purge L2`, protecting `maps/` and `static/` prefixes and active `legal_holds` / open `reports (state IN (0, 1))`.
4. **First-Class `ActionHardDelete` + Resumable Account Erasure Saga:**
   - Add terminal `redis.ActionHardDelete` to the Write-Behind bus for L3/L2 physical cascades.
   - Execute GDPR Art. 17 account erasure via a chunked, checkpointed, idempotent 7-stage Saga (`compliance.erasure_requests`, Scheduler Job #29 `gdpr_account_erasure_saga`) with exhaustive L1 purge (`PurgeAllUserDataFromL1`), `sender_id = 0` (`"deleted_user"`) messaging preservation for third parties, and post-backup DR replay (`POST /admin/gdpr/replay-erasures`).
5. **100% Runtime-Configurable Dynamic Retention (Including `0s`):**
   - Register all 28 retention variables in `internal/variables/retention_constants.go` with a `nonNegativeDuration` (`>= 0`) validator so operators can adjust retention or trigger immediate purge (`0s`) live via `PATCH /admin/variables/update`.

## Consequences

- **Positive:**
  - Full EU GDPR / CNIL / LCEN / DSA / UK compliance with cryptographic separation and fail-closed audit logging (`compliance.vault_access_audit`).
  - Zero S3 API waste on logs/metadata and zero orphan S3 objects even on mid-cycle worker crashes.
  - Sub-5ms API latency preserved via asynchronous `EntityLCENLog` Write-Behind ingestion and background Saga execution.
- **Trade-offs & Operational Requirements:**
  - Operators must provision and rotate `COMPLIANCE_VAULT_ENCRYPTION_KEY` (32-byte AES-256 key) and `COMPLIANCE_HASH_PEPPER` in Kubernetes Secrets (`k8s/01-config/secret-templates.yaml`) and back up the key securely alongside PostgreSQL backups.
  - Post-backup disaster recovery MUST include executing `POST /admin/gdpr/replay-erasures` with the backup's timestamp to prevent erased account resurrection.
