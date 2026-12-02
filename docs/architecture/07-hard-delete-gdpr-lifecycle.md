# Hard Delete, GDPR / LCEN / DSA Lifecycle & Legal Vault Manifesto

> **Authoritative Architecture Specification** — Reflects the live, verified implementation of `numan-backend` across L1 Redis, L2 MongoDB, L3 PostgreSQL (`schema.sql`), MinIO Hot (`minio-hot`), MinIO Legal Vault (`minio-legal-vault`), the Write-Behind bus, the Activity-Aware Scheduler (29 jobs), and Kubernetes manifests.

---

## 1. Executive Summary & Architectural Pillars

`numan-backend` implements a **legally compliant, cost-disciplined, sub-5ms-latency Hard Delete and Intermediate Archiving ("Coffre-Fort") lifecycle** satisfying **EU GDPR (Art. 5, 17, 19, 32)**, **French CNIL (Délibérations 2021-122 & 2022-100)**, **French LCEN (Art. 6 II & Décret n° 2021-1362)**, **EU DSA (Art. 16, 17, 18, 20)**, and **UK GDPR / Online Safety Act**.

Six structural invariants govern the entire system:

1. **100% Runtime-Configurable Dynamic Retention (Zero Restarts, `0s` Immediate Purge):**
   All 28 retention windows, grace periods, batch sizes, and policy flags are declared in [`internal/variables/retention_constants.go`](../../internal/variables/retention_constants.go) and registered in [`internal/variables/registry_init.go`](../../internal/variables/registry_init.go) under category `"retention"`. Administrators can adjust any variable live via `PATCH /admin/variables/update`. Setting any duration variable to **`0s`** (validated by `nonNegativeDuration`) makes `variables.CutoffMillis(nowMs, 0) == nowMs`, causing the very next scheduler/worker cycle to physically purge eligible records immediately without waiting.
2. **Strict Scaleway S3 Pay-Per-Use Cost Guardrail (PostgreSQL-Only for Logs & Metadata):**
   - PostgreSQL runs on a fixed-cost server. **100% of technical LCEN activity logs, encrypted civil identities, moderation archives, vault access audit trails, erasure saga state, and JSON legal-hold snapshots live exclusively in PostgreSQL (`compliance.*` and `moderation.legal_holds.snapshot_json`)**.
   - **Zero logs, zero JSON metadata, and zero audit files are ever written to MinIO/S3 or MongoDB L2.**
   - **`minio-legal-vault`** is strictly reserved for frozen **binary media files** (images, videos, attachments) sealed under a judicial `legal_hold` or severe illicit moderation takedown (CSAM, terrorism, DSA Art. 18 / PHAROS).
   - Every S3 deletion uses batched `RemoveObjects` (up to **1,000 keys per API call**), **never** calls `StatObject`/`HeadObject` before delete (`NoSuchKey` = idempotent success), **never** scans `minio-legal-vault` with `ListObjects` (expirations are driven strictly by PostgreSQL `moderation.legal_holds.vault_media_paths`), and keeps `S3EnablePrefixSweepOnAccountDelete = false` by default.
3. **True CNIL Intermediate Archiving ("Coffre-Fort"):**
   - Dedicated `compliance` PostgreSQL schema (`compliance.lcen_identity_vault`, monthly-partitioned `compliance.lcen_activity_logs`, `compliance.erasure_requests`, `compliance.moderation_archive`, `compliance.vault_access_audit`) — strictly excluded from Redis L1 and MongoDB L2.
   - Application-level **AES-256-GCM** encryption (`COMPLIANCE_VAULT_ENCRYPTION_KEY`) with key versioning (`key_version`) for civil identity & account metadata, plus deterministic **HMAC-SHA256** (`COMPLIANCE_HASH_PEPPER`) email hashing for judicial lookups without cleartext indexing.
   - **Fail-closed mandatory audit trail** (`compliance.vault_access_audit`, CNIL Délib. 2021-122) on every privileged read, judicial requisition export, PHAROS package generation, legal hold create/release, forced admin erasure, and targeted DPO message redaction.
   - Dedicated isolated Kubernetes MinIO pool **`minio-legal-vault`** (`k8s/04-storage/minio-legal-vault.yaml`) with strict NetworkPolicy (ingress allowed only from `numan-api`, `numan-worker`, `numan-scheduler`, `numan-admin-cli`, and `backup-jobs`), least-privilege IAM users (`numan-vault-rw` / `numan-vault-ro`), and SSE encryption.
4. **2-Phase Anti-Orphan S3 Hard Delete Protocol:**
   A `content.media` row in PostgreSQL is **never** deleted before physical deletion on MinIO is confirmed:
   `Claim (SQL lease visibility = -3 / purge_claimed_at) → MinIO RemoveObjects batch → Confirm SQL DELETE → Evict Redis L1 → Purge MongoDB L2`.
5. **Non-Blocking Sub-5ms API Latency:**
   - Technical LCEN logs (`redis.EntityLCENLog`) are enqueued asynchronously via `redis.EnqueueDB(..., redis.TargetPostgres)` and bulk-flushed via `pq.CopyIn` into `compliance.lcen_activity_logs`.
   - Account erasure runs as a chunked, resumable, 100% idempotent state-machine Saga (`gdpr_account_erasure_saga`, job #29) in the Activity-Aware Scheduler, never blocking HTTP handlers or real-time Write-Behind queues.
6. **Third-Party Rights in Private Messaging & DPO Targeted Redaction:**
   On sender account erasure, conversations with remaining active participants dissociate the erased sender's messages (`sender_id = 0`, rendered as synthetic `"deleted_user"` with `sender_is_deleted: true`), group/community ownership auto-transfers to the oldest remaining admin/member, orphan conversations (`active_members == 0`) are hard-deleted, and DPOs have an audited `POST /admin/gdpr/redact-message` tool for Art. 17 targeted redaction or hard delete.

---

## 2. Multi-Tier Architecture & Data Separation

```mermaid
flowchart TB
    subgraph Active["Active Production Data Plane (Sub-5ms)"]
        API["HTTP / WS API (numan-api)"]
        L1["L1 Redis 3-Tier (Core + Object Pool + Pub/Sub)"]
        WB["Write-Behind Queue (64 Shards, ActionHardDelete + EntityLCENLog)"]
        L2["L2 MongoDB (17 Warm Collections)"]
        L3["L3 PostgreSQL (auth, content, messaging, moderation, map)"]
        MHOT["MinIO Hot (numan-media / numan-public)"]
    end

    subgraph Vault["CNIL Intermediate Archiving (Coffre-Fort — Never in L1/L2)"]
        COMP["PostgreSQL compliance.* Schema\n- lcen_identity_vault (AES-256-GCM)\n- lcen_activity_logs (Monthly Partitions)\n- erasure_requests (Saga State)\n- moderation_archive\n- vault_access_audit (Fail-Closed)"]
        LH["PostgreSQL moderation.legal_holds\n(snapshot_json + vault_media_paths[])"]
        MVAULT["Isolated K8s Pool: minio-legal-vault\n(Frozen Binary Media ONLY — SHA-256 Sealed)"]
    end

    API -->|"Hot Reads/Writes"| L1
    API -->|"Async EnqueueDB"| WB
    WB -->|"Bulk / ActionHardDelete"| L3
    WB -->|"Bulk / ActionHardDelete (Compliance Excluded)"| L2
    WB -->|"pq.CopyIn (TargetPostgres ONLY)"| COMP
    L3 -->|"2-Phase Claim/Confirm"| MHOT
    L3 -->|"Takedown / Legal Hold Binary Seal"| MVAULT
    L3 -->|"Encrypted Vaulting & Audit"| COMP
    L3 -->|"Text/JSON Snapshots (Zero S3)"| LH
```

### Write-Behind `ActionHardDelete` Propagation

`redis.ActionHardDelete` (`"HARD_DELETE"`) is a first-class Write-Behind action distinct from `ActionDelete` (soft delete):
- **Coalescing (`internal/worker/worker.go`):** `ActionHardDelete` is strictly terminal and overrides any preceding `ActionCreate`, `ActionUpdate`, or `ActionDelete` for the same entity in a batch window.
- **PostgreSQL L3 (`internal/worker/postgres_batch.go`):** Dispatches to atomic SQL hard-delete functions (`content.func_hard_delete_posts_batch`, `content.func_hard_delete_comments_batch`, `messaging.func_hard_delete_messages_batch`, `map.func_hard_delete_pois_batch`, `map.func_hard_delete_poi_reviews_batch`, `content.func_hard_delete_articles_batch`, `content.func_confirm_media_hard_delete`), which respect active `moderation.legal_holds` and open `moderation.reports (state IN (0, 1))`, mark linked media `visibility = -3` for 2-phase S3 cleanup, and update parent counters atomically.
- **MongoDB L2 (`internal/worker/mongo_batch.go`):** Issues physical `DeleteOneModel` + child cascade `DeleteMany` (e.g. post comments/likes/saved/media; message reactions; comment likes) without mutating counters or soft-deleting.
- **Compliance Isolation:** `EntityLCENLog`, `EntityLegalHold`, and `EntityErasureRequest` are explicitly skipped in `mongo_batch.go` so compliance data can never leak into L2 MongoDB.

---

## 3. Two-Phase Anti-Orphan S3 Hard Delete Protocol

To guarantee **zero orphan S3 files** (no phantom Scaleway billing) and **zero broken references**, `internal/worker/media_cleanup_worker.go` executes a strict 2-phase protocol:

```mermaid
sequenceDiagram
    participant W as Media Cleanup Worker
    participant PG as PostgreSQL L3 (content.media)
    participant S3 as MinIO Hot (RemoveObjects)
    participant R as Redis L1 (Object Cache)
    participant M as MongoDB L2 (content.media)

    W->>PG: Phase 1 — FuncClaimMediaForHardDelete(nowMs, dynamicCutoffs, leaseCutoff, batchSize)
    Note over PG: Selects aged soft-deleted/rejected/pending/visibility=-3 rows<br/>EXCLUDING active legal_holds & open reports (state IN (0,1))<br/>Sets visibility = -3, purge_claimed_at = nowMs (FOR UPDATE SKIP LOCKED)
    PG-->>W: ClaimedMediaItem[] (id, storage_path)
    W->>W: Guard: skip protected prefixes (maps/, static/)
    W->>S3: Phase 2 — RemovePhysicalMediaBatch (RemoveObjects <= 1,000 keys/req, NO StatObject)
    Note over S3: NoSuchKey / 404 treated as idempotent success
    S3-->>W: succeededPaths[], failedPaths{}
    alt At least one path confirmed deleted
        W->>PG: Phase 3 — FuncConfirmMediaHardDelete(confirmedIDs ONLY)
        Note over PG: Failed S3 IDs remain in PG with visibility=-3;<br/>auto-retried after MediaHardDeleteLeaseDuration (15m)
        W->>R: Phase 4 — DeleteMediaFromObjectCache(confirmedIDs)
        W->>M: Phase 5 — MongoDeleteMediaByIDs(confirmedIDs)
    end
```

### Static Asset Protection
- `media_service.IsProtectedStoragePath(path)` unconditionally blocks physical deletion on prefixes `maps/` (`variables.MapsStoragePrefix`) and `static/` (`variables.StaticStoragePrefix`) across both `RemovePhysicalMediaBatch` and `processMediaCleanup`.

---

## 4. Account Erasure Saga (GDPR Art. 17) State Machine

Account deletion is orchestrated by `internal/service/gdpr_service/erasure_service.go` (request/cancel/status/admin force) and `internal/service/gdpr_service/erasure_saga_service.go` (resumable Saga executed by Scheduler Job #29 `gdpr_account_erasure_saga`).

```mermaid
stateDiagram-v2
    [*] --> GRACE_PERIOD: POST /users/me/delete-request\n(AccountDeletionGracePeriod > 0)
    [*] --> REQUESTED: POST /users/me/delete-request (grace == 0)\nOR POST /admin/gdpr/erasure (ForceImmediate)
    GRACE_PERIOD --> CANCELED: POST /users/me/cancel-deletion\n(before grace_until_ms)
    GRACE_PERIOD --> VAULTED: Grace expired -> Stage 1\n(AES-256-GCM Civil Vault + Seal Legal Holds)
    REQUESTED --> VAULTED: Stage 1\n(AES-256-GCM Civil Vault + Seal Legal Holds)
    FAILED --> VAULTED: Automatic Retry on next tick
    VAULTED --> PURGING_MEDIA: Stage 2\n(2-Phase S3 RemoveObjects on user media)
    PURGING_MEDIA --> PURGING_MESSAGING: Stage 3\n(Auto-transfer ownership + sender_id=0 + DM media)
    PURGING_MESSAGING --> PURGING_L3: Stage 4\n(Chunked PG L3 deletes + auth.users DELETE)
    PURGING_L3 --> PURGING_L2: Stage 5\n(MongoDB L2 DeleteMany across 17 collections)
    PURGING_L2 --> PURGING_L1: Stage 6\n(PurgeAllUserDataFromL1 + WS session.revoked)
    PURGING_L1 --> COMPLETED: Stage 7\n(Clear PII from progress_json + Final GDPR Email)
    COMPLETED --> [*]
    CANCELED --> [*]
```

### Exhaustive L1 Redis Purge (`cache_service.PurgeAllUserDataFromL1`)
Stage 6 purges every user-scoped structure across Tier 1 (Core) and Tier 2 (Object Pool):
- **Identity & Autocomplete:** `Users`, `UsersLite`, `UsersLex` (`ZRem` of `strings.ToLower(username):<userID>`), `UserSettings`, `Presence`.
- **Auth & Real-Time:** All `Sessions` + user session index, `Passkeys`, `PreAuthSessions`, `realtime_service` `session.revoked` WebSocket kick.
- **Social & Profile:** `UserTimeline`, `Saved`, `SpeedRelations`, `SpeedRelationsIndex`, `SpeedAddable`, `AuthorPostWindows`.
- **Messaging & Notifications:** `UserInbox`, `InboxActivity`, `UserSyncLedger`, `Notifications`, `NotificationCursors`, `NotificationActivity`, member removal from `ConvMembers` + `ConvLite` invalidation.
- **Algorithms & Discovery:** `TelemetryProfiles`, `UserRecoList*`, `UsersLang`, `CuckooUserRecoSkips`, `Feeds*`, `CuckooSeen`, and eviction of the author's posts from `MOST` (`RankedPosts`, `TagPosts`) and `LSHBuckets`.

### Post-Backup DR Non-Resurrection
After restoring a PostgreSQL backup from time `T`, administrators execute `POST /admin/gdpr/replay-erasures` with `since_ms = T`. PostgreSQL `compliance.func_list_completed_erasures_since(p_since_ms)` returns all `COMPLETED` erasures since `T`, and `ReplayCompletedErasuresService` idempotently re-runs the purge stages across L3, L2, and L1 so no previously erased user can resurrect.

---

## 5. Complete Matrix of Dynamic Retention Variables (28 Variables)

All variables are registered under category `"retention"` in [`internal/variables/registry_init.go`](../../internal/variables/registry_init.go) and updated live via `PATCH /admin/variables/update` without restarting any pod.

| Variable Name | Default Value | Type / Constraint | Legal / Operational Role | Behavior When Set to `0s` / `0` |
|---|---|---|---|---|
| `PostSoftDeleteRetention` | `720h` (30d) | `duration >= 0` | Grace window before hard-deleting soft-deleted posts (`visibility = -1`) | Immediate hard-delete on next `pg_mongo_old_soft_deletes_purge` |
| `CommentSoftDeleteRetention` | `720h` (30d) | `duration >= 0` | Grace window before hard-deleting soft-deleted comments | Immediate hard-delete on next cron |
| `MessageSoftDeleteRetention` | `720h` (30d) | `duration >= 0` | Grace window before hard-deleting soft-deleted messages | Immediate hard-delete on next cron |
| `POISoftDeleteRetention` | `720h` (30d) | `duration >= 0` | Grace window before hard-deleting soft-deleted map POIs | Immediate hard-delete on next cron |
| `POIReviewSoftDeleteRetention` | `720h` (30d) | `duration >= 0` | Grace window before hard-deleting soft-deleted POI reviews | Immediate hard-delete on next cron |
| `ArticleSoftDeleteRetention` | `720h` (30d) | `duration >= 0` | Grace window before hard-deleting soft-deleted articles | Immediate hard-delete on next cron |
| `MediaSoftDeleteRetention` | `48h` (2d) | `duration >= 0` | Grace window before 2-phase S3 purge of soft-deleted media | Immediate S3 claim & purge on next worker cycle |
| `MediaRejectedRetention` | `0s` | `duration >= 0` | Delay before purging moderation-rejected media (`visibility = -2`) | Immediate S3 purge (default) |
| `MediaPendingUploadRetention` | `6h` | `duration >= 0` | TTL for unfinalized media uploads (`visibility = 0`) | Immediate S3 purge on next cycle |
| `ArticlePendingMediaRetention` | `24h` | `duration >= 0` | TTL for unattached admin article draft assets | Immediate S3 purge on next cycle |
| `AbortedMultipartRetention` | `24h` | `duration >= 0` | Age threshold to abort incomplete S3 multipart uploads | Aborts all incomplete multipart uploads immediately |
| `ExpiredSessionRetention` | `168h` (7d) | `duration >= 0` | Age threshold to hard-delete expired `auth.sessions` | Purges all expired sessions immediately |
| `SyncLedgerRetention` | `720h` (30d) | `duration >= 0` | Window for Redis `UserSyncLedger` / `ConvMessageLedger` entries | Prunes all aged entries immediately |
| `OrphanConversationRetention` | `168h` (7d) | `duration >= 0` | Age threshold for `0`-member conversations before hard-delete | Purges all 0-member conversations immediately |
| `AccountDeletionGracePeriod` | `336h` (14d) | `duration >= 0` | User-cancellable grace period after `POST /users/me/delete-request` | Enters `REQUESTED` immediately (zero grace wait) |
| `AccountErasureBatchSize` | `500` | `int` (50–5000) | Chunk size per L3/Media deletion loop inside Erasure Saga | N/A (bounded integer) |
| `DMPrivateMediaPurgeOnAccountDelete` | `true` | `bool` | Whether erased user's DM media attachments are physically purged (`true`) or preserved for recipients (`false`) | `false` preserves recipient DM media |
| `S3EnablePrefixSweepOnAccountDelete` | `false` | `bool` | **Cost Guard:** Optional `ListObjects` safety sweep under `users/<id>/` on account erasure | Kept `false` by default to eliminate paid S3 `ListObjects` calls |
| `LCENActivityLogRetention` | `8760h` (365d) | `duration >= 0` | LCEN Décret 2021-1362 technical connection/creation IP log retention (monthly partitions) | Drops/purges all partitions older than `now` |
| `LCENAccountMetaRetention` | `8760h` (365d) | `duration >= 0` | LCEN technical account metadata retention after account closure (`account_meta_enc`) | Scrubs `account_meta_enc` immediately on next vault purge |
| `LCENCivilIdentityRetention` | `43800h` (5y) | `duration >= 0` | LCEN civil identity retention (`civil_identity_enc`, AES-256-GCM) | Hard-deletes `lcen_identity_vault` row immediately |
| `DSAModerationActiveRetention` | `4320h` (180d) | `duration >= 0` | DSA Art. 20 active appeal window for closed moderation tickets before intermediate archiving | Archives closed moderation tickets immediately |
| `ModerationProbativeArchiveRetention` | `26280h` (3y) | `duration >= 0` | CNIL probative archive duration (`compliance.moderation_archive`) | Purges expired moderation archives immediately |
| `IllicitContentVaultRetention` | `4320h` (180d) | `duration >= 0` | Default retention for judicial `legal_holds` & frozen binary media in `minio-legal-vault` | Expires legal holds & purges `minio-legal-vault` immediately |
| `VaultAccessAuditRetention` | `8760h` (365d) | `duration >= 0` | CNIL Délib. 2021-122 audit trail retention (`compliance.vault_access_audit`) | Purges audit rows older than `now` |
| `SteganoBanRetention` | `26280h` (3y) | `duration >= 0` | Retention for forensic DCT steganography ban records (`moderation.stegano_bans`) | Purges expired bans (+ `SteganoBanlist` SRem) immediately |
| `MediaHardDeleteLeaseDuration` | `15m` | `duration >= 0` | 2-phase S3 claim lease duration before crashed worker items are re-claimed | Re-claims stuck `visibility = -3` items immediately |
| `MediaHardDeleteBatchSize` | `200` | `int` (10–1000) | Number of media rows claimed per 2-phase worker cycle (capped at S3 1,000-key limit) | N/A (bounded integer) |

---

## 6. Regulatory Compliance Matrix (EU / FR / UK)

| Legal Framework | Obligation | Concrete Technical Implementation in `numan-backend` |
|---|---|---|
| **RGPD Art. 17** (Right to Erasure) | Erase personal data from active systems without undue delay | `POST /users/me/delete-request` → Resumable 7-stage `AccountErasureSaga` across MinIO Hot, Messaging, PostgreSQL L3, MongoDB L2, and Redis L1 (`PurgeAllUserDataFromL1`) + `POST /admin/gdpr/redact-message` |
| **RGPD Art. 19** (Notification to Recipients/Processors) | Propagate erasure to third-party processors | Push device tokens (`firebase_installation_id`) extracted & purged from L3/L2/L1 during erasure; WebSocket `session.revoked` terminates live devices immediately |
| **RGPD Art. 5.1.e** (Storage Limitation) | Bounded retention, no indefinite storage | All 28 dynamic retention variables enforced by 4 Category D Compliance Scheduler jobs (#26–#29) + `pg_mongo_old_soft_deletes_purge` + `media_cleanup_worker` |
| **RGPD Art. 32** (Security of Processing) | Encryption & strict access control | AES-256-GCM encryption (`VaultCrypto`, key-versioned) for `lcen_identity_vault`, HMAC-SHA256 email hash, isolated K8s `minio-legal-vault` with dedicated NetworkPolicy + IAM |
| **CNIL Délib. 2021-122 & 2022-100** | True intermediate archiving & immutable access audit | `compliance.*` schema completely isolated from Redis L1 and MongoDB L2; fail-closed `compliance.vault_access_audit` on every privileged access/export/hold/redaction |
| **LCEN Art. 6 II & Décret n° 2021-1362** | Retain civil identity (5y), account creation metadata (1y), and technical IP/port creation/login logs (1y) for judicial requisitions | Asynchronous `RecordLCENEvent` → `compliance.lcen_activity_logs` (monthly partitions, PG-only) + `compliance.lcen_identity_vault` (2-stage expiration) + `POST /admin/gdpr/requisition/export` |
| **EU DSA Art. 16, 17, 18, 20** | Notice-and-action, statement of reasons, 6-month appeal window, reporting severe crimes to authorities | `TakedownIllicitContentService` (atomic hard delete + `legal_hold` + SHA-256 seal in `minio-legal-vault`), `DSAModerationActiveRetention = 180d`, `POST /admin/moderation/pharos-package` |
| **UK GDPR & UK Online Safety Act** | Equivalent erasure, safety preservation, and auditability | Unified dynamic retention controls + polymorphic `moderation.legal_holds` supporting UK/EU/FR judicial references (`case_ref` / `legal_basis_ref`) |

---

## 7. API & Real-Time Contract Inventory

### HTTP Endpoints (All Validated, Swagger-Documented, Rate-Limited, HMAC-Protected)

| Endpoint | Access Level | Purpose |
|---|---|---|
| `POST /users/me/delete-request` | Authenticated User (JWT + HMAC) | Request self-service account erasure (starts `AccountDeletionGracePeriod` or immediate `REQUESTED` if `0s`, revokes sessions, emails confirmation) |
| `POST /users/me/cancel-deletion` | Authenticated User (JWT + HMAC) | Cancel pending account deletion while inside `GRACE_PERIOD` (`now < grace_until_ms`) |
| `GET /users/me/deletion-status` | Authenticated User (JWT + HMAC) | Inspect current erasure state (`NONE`, `GRACE_PERIOD`, `REQUESTED`, `VAULTED`, `PURGING_*`, `COMPLETED`) |
| `POST /moderation/content/takedown` | Moderator / Admin (Grade ≥ 3) | Immediate illicit content takedown (Post/Comment/Message/Media), optional `legal_hold` + SHA-256 binary sealing into `minio-legal-vault` + L1/L2/L3 `ActionHardDelete` |
| `POST /admin/moderation/pharos-package` | Admin (Grade 4 + WireGuard) | Generate audited PHAROS / DSA Art. 18 evidentiary bundle (PG snapshot, active holds, `minio-legal-vault` paths, author LCEN IP logs) |
| `POST /admin/gdpr/legal-hold` | Admin (Grade 4 + WireGuard) | Place polymorphic judicial legal hold + optional binary media sealing into `minio-legal-vault` (audited) |
| `POST /admin/gdpr/legal-hold/release` | Admin (Grade 4 + WireGuard) | Lift active legal hold + optional safe unreferenced binary purge from `minio-legal-vault` (audited) |
| `POST /admin/gdpr/erasure` | Admin (Grade 4 + WireGuard) | Force immediate or grace-period account erasure for a user (audited) |
| `POST /admin/gdpr/requisition/export` | Admin (Grade 4 + WireGuard) | Decrypt `lcen_identity_vault` (AES-256-GCM) + query `lcen_activity_logs` & `legal_holds` by `user_id` or `email` (HMAC-SHA256) with mandatory `legal_basis_ref` (fail-closed audit) |
| `POST /admin/gdpr/replay-erasures` | Admin (Grade 4 + WireGuard) | Post-backup DR non-resurrection replay for all `COMPLETED` erasures since `since_ms` (audited) |
| `POST /admin/gdpr/redact-message` | Admin (Grade 4 + WireGuard) | DPO Art. 17 targeted message `REDACT_CONTENT` (`"[Message supprimé — RGPD]"` + 2-phase attachment purge + WS `message.updated`) or `HARD_DELETE_MESSAGE` (`ActionHardDelete` + WS `message.deleted`), fail-closed audited |

### WebSocket Events (`asyncapi.yaml`)
- `session.revoked`: Pushed immediately when an account requests deletion or completes Stage 6 (`PurgeAllUserDataFromL1`) so active client sockets disconnect cleanly.
- `message.updated` & `message.deleted`: Broadcast to active conversation members upon DPO targeted redaction (`REDACT_CONTENT` / `HARD_DELETE_MESSAGE`).
- `MessageView.sender_is_deleted`: `true` whenever `sender_id == 0` (`"deleted_user"` sentinel).

---

## 8. Prometheus Observability (`internal/pkg/metrics/compliance_metrics.go`)

Exposed natively at `/metrics` via the zero-dependency Prometheus text renderer:

| Metric | Type | Labels | Description |
|---|---|---|---|
| `numan_hard_delete_total` | Counter | `entity`, `layer`, `status` | Total hard-delete operations across `l1`, `l2`, `l3`, `s3_hot`, and `s3_legal_vault` |
| `numan_s3_purge_failures_total` | Counter | `pool` | Physical S3/MinIO `RemoveObjects` failures (`hot` or `legal_vault`) — alert on sustained non-zero rate |
| `numan_erasure_saga_runs_total` | Counter | `stage`, `status` | GDPR Account Erasure Saga stage transitions (`VAULTED` .. `COMPLETED`, `ok` / `error`) |
| `numan_erasure_saga_duration_seconds` | Histogram | `le` | End-to-end execution duration of Account Erasure Saga runs |
| `numan_lcen_logs_ingested_total` | Counter | `action` | LCEN technical logs enqueued (`login`, `logout`, `create`, `update`, `delete`, `account_close`, `moderation_takedown`) |
| `numan_compliance_vault_expirations_total` | Counter | `vault_table` | Expired compliance rows purged (`lcen_activity_logs`, `lcen_identity_vault`, `moderation_archive`, `vault_access_audit`, `stegano_bans`, `legal_holds`) |
| `numan_legal_holds_active` | Gauge | — | Current active judicial legal holds count |

---

## 9. Preprod-to-Prod Cutover: `RedisOrphanCleanerDryRun`

The Redis orphan cleaner (`internal/worker/redis_orphan_cleanup_worker.go`, scheduled via `redis_orphan_cleanup`) ships with `variables.RedisOrphanCleanerDryRun = true` (already dynamic via `PATCH /admin/variables/update`).

Recommended cutover procedure:
1. **Observe 48–72h in Preprod/Prod with `RedisOrphanCleanerDryRun = true`:** Monitor structured logs (`redis_orphan_cleanup`) and Prometheus counters to confirm detected orphans match expected deleted entities and zero false positives occur on active keys or the `Posts` tombstone.
2. **Verify Snowflake Grace Window:** Confirm `RedisOrphanCleanerGraceWindow` safely exceeds maximum Write-Behind flush latency (default safety margin prevents unlinking freshly created entities not yet flushed to L3).
3. **Flip Live Without Restart:**
   ```json
   PATCH /admin/variables/update
   { "updates": { "RedisOrphanCleanerDryRun": false } }
   ```
4. **Monitor 24h Post-Flip:** Watch cache hit ratio, L2 fallback rate, and `numan_hard_delete_total`; rollback instantly to `true` via the same endpoint if any anomaly appears.
