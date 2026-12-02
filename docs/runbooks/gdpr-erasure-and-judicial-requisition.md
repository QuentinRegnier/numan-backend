# Operational Runbook — GDPR Erasure, Judicial Requisitions, PHAROS & Legal Vault

> **Scope:** Day-2 operational procedures for DPOs, Legal Compliance officers, and SRE Administrators (`UserGradeAdmin = 4` + WireGuard VPN `10.8.0.0/24`).
> **Golden Security Rule:** Every privileged endpoint below enforces **fail-closed audit logging** into `compliance.vault_access_audit`. Never share decrypted outputs over unencrypted channels and never paste cleartext civil identity PII or encryption keys into tickets or logs.

---

## Prerequisites

- Authenticated Admin JWT (`UserGradeAdmin = 4`) + active session HMAC Ratchet headers (`X-Signature`, `X-Timestamp`).
- Active WireGuard VPN tunnel inside `WIREGUARD_SUBNET`.
- Official legal reference (`legal_basis_ref` / `case_ref`, e.g., `REQ-PARQUET-PARIS-2026-0412`, `PHAROS-2026-9910`, `DPO-ART17-2026-0088`).

---

## 1. Judicial Requisition Export (LCEN Art. 6 II / Décret 2021-1362)

Use when responding to a valid judicial requisition requesting civil identity, account metadata, and technical IP/port connection logs for a user (active or previously erased).

### Step-by-Step
1. Verify the official judicial requisition document and record its reference (`legal_basis_ref`).
2. Call `POST /admin/gdpr/requisition/export` with either `user_id` or `email` (email is deterministically hashed via `COMPLIANCE_HASH_PEPPER` to query `compliance.lcen_identity_vault` without plaintext lookup):
   ```json
   POST /api/v12/admin/gdpr/requisition/export
   {
     "user_id": 1234567890,
     "legal_basis_ref": "REQ-TGI-PARIS-2026-0412",
     "from_ms": 1735689600000,
     "to_ms": 1767225599000,
     "logs_limit": 2000
   }
   ```
3. The backend:
   - Atomically writes an audit row (`action = REQUISITION_EXPORT`) to `compliance.vault_access_audit` (fails closed if audit write fails).
   - Decrypts `civil_identity_enc` and `account_meta_enc` from `compliance.lcen_identity_vault` in memory using `COMPLIANCE_VAULT_ENCRYPTION_KEY`.
   - Fetches matching rows from monthly-partitioned `compliance.lcen_activity_logs` and active `moderation.legal_holds`.
4. Transmit the response bundle securely to the requesting judicial authority via the official encrypted judicial portal, then purge local workstation copies.

---

## 2. Severe Illicit Content Takedown & PHAROS / DSA Art. 18 Reporting

### 2.1 Immediate Takedown & Legal Vault Sealing
When moderators/admins confirm manifestly illicit content (CSAM, terrorism, incitement to violence, DSA Art. 18):

```json
POST /api/v12/moderation/content/takedown
{
  "target_type": 0,
  "target_id": 9876543210,
  "reason": "Contenu manifestement illicite — signalement PHAROS",
  "case_ref": "PHAROS-2026-0042",
  "preserve_legal_hold": true,
  "ban_author": true
}
```
- Captures a PostgreSQL JSON snapshot in `moderation.legal_holds.snapshot_json`.
- Copies binary media from `minio-hot` to isolated `minio-legal-vault` (`holds/<holdID>/<mediaID>.<ext>`) with SHA-256 verification.
- Physically hard-deletes the content from L1/L2/L3 (`ActionHardDelete`) and queues `minio-hot` physical deletion via 2-phase S3 cleanup.

### 2.2 Generating the PHAROS Evidentiary Bundle
```json
POST /api/v12/admin/moderation/pharos-package
{
  "target_type": 0,
  "target_id": 9876543210,
  "legal_basis_ref": "PHAROS-2026-0042",
  "logs_limit": 500
}
```
Returns the structured `PHAROSPackageOutput` (JSON snapshot, active legal holds, `minio-legal-vault` paths, and author LCEN IP/port activity logs) and writes a fail-closed `PHAROS_PACKAGE` audit entry.

---

## 3. Managing Judicial Legal Holds (`minio-legal-vault`)

### 3.1 Place a Legal Hold
```json
POST /api/v12/admin/gdpr/legal-hold
{
  "target_type": 0,
  "target_id": 9876543210,
  "reason": "Réquisition conservatoire — enquête en cours",
  "case_ref": "REQ-2026-8812",
  "capture_media_ids": [555111222],
  "expires_at": 0
}
```
- When `expires_at` is `0`, defaults to `now + variables.IllicitContentVaultRetention` (180 days).
- While active, the target entity and its media are **exempt** from automated soft-delete and 2-phase S3 purges.

### 3.2 Release a Legal Hold
```json
POST /api/v12/admin/gdpr/legal-hold/release
{
  "hold_id": 777000111,
  "legal_basis_ref": "MAINLEVEE-2026-9901",
  "purge_vault_media": true
}
```
- Marks the hold released (`released_at = now`).
- If `purge_vault_media == true`, checks `postgres.FuncFilterUnreferencedVaultPaths` to ensure no other active legal hold references the same binary file, then calls `RemoveFromLegalVaultBatch` (`RemoveObjects`, zero `ListObjects`).

---

## 4. DPO Targeted Art. 17 Message Redaction

When a user or third party exercises GDPR Art. 17 over a specific private message (e.g., doxxing, leaked sensitive personal data inside a group or DM conversation):

```json
POST /api/v12/admin/gdpr/redact-message
{
  "conversation_id": 444555666,
  "message_id": 888999000,
  "legal_basis_ref": "DPO-ART17-2026-0088",
  "redact_mode": "REDACT_CONTENT",
  "purge_attachments": true
}
```
- **`REDACT_CONTENT`:** Replaces content with `"[Message supprimé — RGPD]"` across L3/L2/L1, marks attached media `visibility = -3` for 2-phase S3 physical deletion, and broadcasts WS `message.updated`.
- **`HARD_DELETE_MESSAGE`:** Enqueues `ActionHardDelete` (`TargetAll`), evicts L1 message cache + `MessagesIndex`, and broadcasts WS `message.deleted`.
- Always writes a fail-closed `REDACT_MESSAGE` entry in `compliance.vault_access_audit`.

---

## 5. Forced Admin Account Erasure & DR Backup Non-Resurrection

### 5.1 Forced Account Erasure (No Grace Period)
```json
POST /api/v12/admin/gdpr/erasure
{
  "user_id": 1234567890,
  "reason": "Décision DPO — Art. 17 immédiat",
  "legal_basis_ref": "DPO-ERASURE-2026-0019",
  "force_immediate": true
}
```

### 5.2 Post-Backup Disaster Recovery Non-Resurrection Replay
**MANDATORY after any PostgreSQL PITR / snapshot restoration from timestamp `T`:**
1. Restore PostgreSQL and preserve (or replay) `compliance.erasure_requests` up to the incident timestamp.
2. Execute:
   ```json
   POST /api/v12/admin/gdpr/replay-erasures
   {
     "since_ms": 1767225600000,
     "legal_basis_ref": "DR-RESTORE-2026-05-14"
   }
   ```
3. Verify the response counters (`replayed_count`, `failed_count == 0`) and confirm `numan_erasure_saga_runs_total{stage="COMPLETED",status="ok"}` incremented in Prometheus.

---

## 6. Live Dynamic Retention Tuning (Including `0s` Immediate Purge)

Any of the 28 retention variables in `internal/variables/retention_constants.go` can be tuned live without restarting pods:

```json
PATCH /api/v12/admin/variables/update
{
  "updates": {
    "PostSoftDeleteRetention": "0s",
    "MediaSoftDeleteRetention": "24h"
  }
}
```
- Setting a duration to `"0s"` causes the next scheduled run of the corresponding job (`pg_mongo_old_soft_deletes_purge`, `media_cleanup_worker`, `compliance_vault_expiration_purge`, `compliance_lcen_partitions_maintenance`, `compliance_orphan_conversations_purge`, or `gdpr_account_erasure_saga`) to hard-delete all eligible records immediately.
- To run a compliance job immediately without waiting for `DEEP_IDLE`, use `POST /api/v12/admin/scheduler/trigger` with the job name (e.g., `"gdpr_account_erasure_saga"` or `"compliance_vault_expiration_purge"`).

---

## 7. Key Rotation (`COMPLIANCE_VAULT_ENCRYPTION_KEY`)

1. Generate a new 32-byte random hex/base64 key in the secrets manager and increment `COMPLIANCE_VAULT_KEY_VERSION`.
2. Update the Kubernetes secret `numan-compliance-secrets` (`k8s/01-config/secret-templates.yaml`), keeping previous key versions available during rolling re-encryption if historical rows must remain readable.
3. Perform a rolling restart of `numan-api`, `numan-worker`, and `numan-scheduler`.
4. Verify decryption succeeds on a test vault entry and check `compliance.vault_access_audit` records the verification.
