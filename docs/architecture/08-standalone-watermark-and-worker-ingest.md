# Standalone Watermark Service (`serverless/watermark`) & Data-Center-Local Worker Ingestion

## 1. Repository Split & Independent Builds

The repository is structured as two independent Go modules with an optional root `go.work` for local IDE convenience:

```text
/
├── server/                     # github.com/QuentinRegnier/numan-backend/server
│   ├── cmd/api/                # Main binary: monolith | api_node | ws_node | worker_node | scheduler_node
│   ├── cmd/admin/              # Forensic extraction CLI (v2 BCH5 + PostgreSQL lookup + v1 legacy fallback)
│   ├── internal/               # DDD layers: api, worker_ingest, domain, service, repository, worker
│   ├── admin/                  # Forensic extraction service
│   ├── docs/                   # Generated Swagger/OpenAPI + Redoc assets
│   ├── schema.sql              # Authoritative PostgreSQL L3 schema
│   ├── go.mod / go.sum
├── serverless/watermark/       # github.com/QuentinRegnier/numan-backend/serverless/watermark
│   ├── cmd/watermark/          # Standalone zero-disk AVIF DCT/BCH5 HTTP server (:8080, :9090/metrics)
│   ├── internal/               # auth, codec, config, image, storage, workerclient, observability
│   ├── Dockerfile              # Minimal UID/GID 10001 read-only-rootfs image (build context = this dir only)
│   ├── go.mod / go.sum
├── k8s/                        # Kubernetes templates, profiles, NetworkPolicies, scripts
├── docs/                       # Architecture docs, ADRs, SQL migrations, runbooks
├── Dockerfile                  # Main server image (server/ -> numan-api)
├── Makefile
└── go.work                     # Local dev convenience only (never required by standalone builds)
```

### Independent Build Commands

```bash
# Standalone watermark build & tests (works even when copied outside the repository by itself)
cd serverless/watermark && GOWORK=off go test -v ./...
docker build -t numan-watermark:test serverless/watermark

# Main backend server build & tests
cd server && GOWORK=off go test -v ./...
docker build --target prod -t numan-api:local .
```

`serverless/watermark` has **zero** imports from `server/` and **zero** `replace ../../...` directives (enforced by AST guard `internal/auth/isolation_guard_test.go`).

---

## 2. Security Model & Strict Secret Separation

Three cryptographically isolated trust boundaries are enforced:

| Boundary | Issuer / Sender | Verifier / Receiver | Mechanism | Kubernetes Secret(s) |
|---|---|---|---|---|
| **1. Client ↔ API** | Mobile/Web client | `api` / `websocket` | JWT + rotating Ratchet HMAC | `numan-app-secrets` (`JWT_SECRET`, `HMAC_SECRET`) |
| **2. API → Watermark capability** | `api` / `websocket` (`POST /media/sign`, feed views) | `watermark` (`GET /process?cap=...`) | **Ed25519 asymmetric signature** (default) | `numan-watermark-signing-secrets` (private key, API/WS only) ↔ `numan-watermark-verify-secrets` (public key ring, Watermark only) |
| **3. Watermark → Worker ingestion** | `watermark` | `worker-ingest` (`:8081`) | Dedicated HMAC-SHA256 + SHA-256 body digest + timestamp + Redis nonce | `numan-watermark-ingest-secrets` (Watermark + Worker-capable pods only) |
| **4. Watermark → MinIO Hot** | `watermark` | `minio-hot:9000` | Dedicated read-only IAM policy (`s3:GetObject` on hot bucket `/*` only) | `minio-hot-watermark-ro` |

**Why Ed25519 over symmetric HMAC for capabilities:**
HMAC is symmetric (shared secret, not a private key); if a symmetric secret were shared with the standalone watermark service, compromising a watermark container would permit forging arbitrary capabilities for any media/recipient. With Ed25519, the API retains the private key exclusively while `serverless/watermark` mounts **only** the public verification key ring, making capability forgery impossible even under full watermark pod compromise. If `WATERMARK_CAPABILITY_ALG=hmac-sha256` is explicitly enabled as an operational fallback, mitigate forgery risk via short TTLs (300s), narrow claims, strict secret isolation, and frequent key-ring rotation.

`Deployment/watermark` **never** mounts PostgreSQL, MongoDB, Redis, JWT, client HMAC, SMTP, Cold S3, or Legal Vault credentials, nor the shared `numan-config` ConfigMap.

---

## 3. Opaque Capability URL Contract (`GET /process?cap=<opaque>`)

Raw query parameters (`key`, `author`, `post`, `reader`, `ts`, `sig`) are replaced by a single opaque signed token:

```text
GET /process?cap=<base64url(canonical_json_claims)>.<base64url(ed25519_sig)>
```

Bound claims (`v=1`):
`v`, `aud="numan-watermark"`, `m="GET"`, `mid` (`media_id`), `ok` (`object_key`), `oe` (`object_version_or_etag`), `wid` (optional pre-resolved canonical 61-bit `watermark_id`), `aid` (`author_id`), `rid` (`recipient_id`), `ct` (`context_type`: `0`=avatar, `1`=post, `2`=conversation), `cid` (`context_id`), `iat`, `exp`, `kid`, `jti`.

Enforcement rules:
- Only `GET` allowed (`405` otherwise); missing/invalid signature -> `401`; wrong audience/method/future `iat`/path traversal/invalid claims -> `403`; expired -> `410 Gone`; worker/lease unavailable -> `503`. Never `502` for authorization failures.
- Every response sets `Cache-Control: private, no-store`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`, `Vary: Authorization`.
- Application logs never log raw `cap`, secrets, object keys, or user IDs.
- Traefik access logs drop `RequestPath` (`k8s/06-ingress/optional/traefik-helmchartconfig.yaml`) so `?cap=<token>` is never written to ingress logs.

---

## 4. 61-Bit Watermark IDs, Snowflake Evaluation & HiLo Lease Design

### Why Existing 63-Bit Snowflake Was Rejected
The repository's Snowflake generator (`server/internal/variables/snowflake_constant.go`) uses `41-bit timestamp_ms + 10-bit nodeID + 12-bit sequence` (`TimeShift = 22`). Truncating or constraining it to `< 2^61` leaves only `61 - 22 = 39` timestamp bits (`~17.4 years` from 2024-01-01, exhausting in **May 2041**), and horizontally autoscaled serverless watermark Deployments do not have static StatefulSet `NODE_ID` ordinals.

### Dedicated PostgreSQL HiLo Allocator
`content.watermark_id_allocator` + `content.watermark_id_leases` provide a durable, concurrency-safe monotonic 61-bit allocator (`0 < watermark_id <= 2^61 - 1 = 2305843009213693951`):
1. `POST /internal/watermark/v1/id-leases` locks `content.watermark_id_allocator WHERE allocator_key = 1 FOR UPDATE`, advances `next_id` by `block_size`, records an immutable audit row in `content.watermark_id_leases` (including `datacenter_id` and `issued_by_pod`), and returns `[start_id .. end_id]` + `expires_at`.
2. Requests are idempotent by `request_id` (Redis 10m cache) so client timeout retries do not burn a second range.
3. Consumed or expired leases are **never** reissued. Overflow beyond `2^61 - 1` fails closed (`503`).
4. Watermark pods cache the active lease in memory, consume IDs locally, proactively prefetch a standby lease at <=20% remaining or <=60s before expiry, and **fail closed (`503`)** if no valid lease is available.

---

## 5. Canonical Delivery Identity & Durable Transaction vs QueueDB

Authoritative table: `content.watermark_deliveries` (`server/schema.sql`, migration `docs/migrations/20261204_watermark_deliveries_and_hilo.sql`).

Canonical uniqueness constraint:
```sql
UNIQUE (media_id, media_version_or_etag, recipient_id, context_type, context_id)
```

### Strict Responsibility Split: Transactional PostgreSQL vs Redis QueueDB

| Operation | Path | Backing Store | Reason |
|---|---|---|---|
| **HiLo ID lease allocation** (`POST /internal/watermark/v1/id-leases`) | **Synchronous critical path** | PostgreSQL (`SELECT ... FOR UPDATE` in `content.func_allocate_watermark_id_lease`) | Prevents overlapping ID ranges across worker replicas and datacenters |
| **Canonical delivery resolution** (`POST /internal/watermark/v1/resolve`) | **Synchronous critical path** | PostgreSQL (`INSERT ... ON CONFLICT ON CONSTRAINT watermark_deliveries_canonical_scope_uq DO UPDATE ... RETURNING` in `content.func_resolve_watermark_delivery`) | Guarantees concurrent/retried requests receive ONE canonical `watermark_id` and that the durable record is committed **before** any AVIF image is rendered. A crash after a Redis pop can never produce an untraceable image. |
| **Post-render telemetry** (`POST /internal/watermark/v1/render-events`) | **Asynchronous non-critical path** | Redis QueueDB (`redis.EnqueueDB`, `EntityWatermarkDelivery`, `SchemaVersion: 1`) → Write-Behind worker batch (`handleWatermarkDeliveryRenderUpdates` + DLQ dichotomy) | High-throughput non-blocking updates to `rendered_at`, `status`, `render_count`, `last_render_duration_ms`, `last_error_code` without adding write latency to image streaming |

---

## 6. Internal Worker Ingestion Protocol (`:8081`) & Multi-Datacenter Locality

- Runs **exclusively** on pods where `role.RunsWriteBehind() == true` (`monolith` or `worker_node`) on dedicated internal port `8081`.
- Exposes **zero** public client REST routes and is **never** targeted by Traefik `Ingress` or `IngressRoute`.
- Every request is authenticated with:
  - `X-Numan-Key-Id`, `X-Numan-Timestamp` (±60s window), `X-Numan-Nonce` (Redis `SET NX EX` 120s replay protection), `X-Numan-Body-SHA256` (constant-time SHA-256 verification), `X-Numan-Datacenter`, `X-Numan-Signature` (constant-time HMAC-SHA256 over `v1\n<METHOD>\n<PATH>\n<TS>\n<NONCE>\n<DC>\n<SHA256>`).
  - Strict `64 KiB` body limit, `DisallowUnknownFields()`, `schema_version == 1`.
  - Rejects any `datacenter_id` mismatch (`403 DATACENTER_MISMATCH`).

### Kubernetes Multi-Datacenter Locality & Profile-Aware Endpoints
- Every app pod template carries `numan.io/datacenter: "${DC_ID}"`.
- `worker` pods always carry `numan.io/worker-ingest-capable: "true"`.
- `api` pods carry `numan.io/worker-ingest-capable: "${API_WORKER_INGEST_CAPABLE}"` (`"true"` in `all-in-one` / `dev-replica-test`, `"false"` in `distributed` / `ha-cluster` / `edge-stateless`).
- Two ClusterIP Services (`worker-ingest` and explicit per-DC `worker-ingest-${DC_ID}`) select `numan.io/worker-ingest-capable: "true"` AND `numan.io/datacenter: "${DC_ID}"`, load-balancing via Kubernetes Service across all local worker replicas without Traefik.
- Watermark pods call `http://worker-ingest-${DC_ID}:8081` (`numan-watermark-config`).
- `NetworkPolicy` (`allow-ingress-to-worker-ingest` & `allow-egress-to-worker-ingest`) restricts TCP `8081` strictly to `watermark` → `worker-ingest-capable` pods sharing the exact same `numan.io/datacenter: "${DC_ID}"` label.
- `k8s/scripts/envtool.py` and `k8s/scripts/check-refs.py` fail rendering/validation if `worker-ingest` would have zero active endpoints in any profile or if any Ingress references `worker-ingest`.

---

## 7. 61-Bit BCH(127, 92, t=5) Watermark Codec & Legacy Migration

### Frame Specification (128 bits = 16 bytes)
- Bits `0..15` (16 bits): Magic `0x4E57` (`"NW"`)
- Bits `16..19` (4 bits): Format Version `0x2`
- Bits `20..22` (3 bits): Flags (`0`)
- Bits `23..83` (61 bits): Canonical `watermark_id` (`1 .. 2^61 - 1`)
- Bits `84..91` (8 bits): CRC-8 (poly `0x07`) over bits `0..83`
- Bits `92..126` (35 bits): Systematic BCH(127, 92, t=5) parity over $GF(2^7)$, primitive poly $x^7+x^3+1$ (`0x89`), generator poly mask `0xca76024d7`
- Bit `127` (1 bit): Overall even parity bit

Embedded in 8×8 luminance DCT blocks (Koch-Zhao mid-frequency `(4,5)` vs `(5,4)`) while preserving RGB chrominance, tiled across up to 16 full 128-block regions with soft-margin majority voting + Berlekamp-Massey / Chien search decoding.

### Cross-Module Golden Test Vectors
Verified independently in both `serverless/watermark/internal/codec/codec_test.go` and `server/internal/pkg/watermarkcodec/codec_test.go`:

| Canonical 61-bit `watermark_id` | 16-Byte BCH5 Frame Hex |
|---|---|
| `1` | `4e57200000000000000013d89a6c3ffb` |
| `42` | `4e572000000000000002aec74483c509` |
| `1024` | `4e57200000000000004006e88519f2a5` |
| `9876543210123456` | `4e572002316a9e9a5f0c00d4312951ed` |
| `2305843009213693951` (`2^61 - 1`) | `4e5721fffffffffffffffe0694a2eb3a` |

### Migration from Legacy v1 (`A:<author>|P:<post>|R:<reader>|T:<ts>`)
1. Apply `docs/migrations/20261204_watermark_deliveries_and_hilo.sql` to PostgreSQL (additive, zero lock on existing tables).
2. Provision new Kubernetes Secrets (`numan-watermark-signing-secrets`, `numan-watermark-verify-secrets`, `numan-watermark-ingest-secrets`, `minio-hot-watermark-ro`) and re-run `minio-hot-init`.
3. Deploy `server` (`api` + `worker` with `:8081` ingest active) first, then deploy standalone `serverless/watermark`.
4. Forensic extraction (`server/cmd/admin`, `server/admin/service/forensic_service.go`) decodes v2 BCH5 first (and enriches via `content.func_get_watermark_delivery_by_id` when `DB_DSN` is set), automatically falling back to the v1 plaintext parser for previously leaked/archived images.

---

## 8. Secret Rotation & Operational Failure Modes

### Zero-Downtime Secret Rotation
1. **Ed25519 Capability Keys:**
   - Generate new Ed25519 keypair (`kid2`).
   - Add `kid2:<new-pub>` to `WATERMARK_CAPABILITY_PUBLIC_KEYS` (keeping `kid1:<old-pub>`) and roll `Deployment/watermark`.
   - Update `numan-watermark-signing-secrets` (`WATERMARK_CAPABILITY_ACTIVE_KEY_ID=kid2`, `WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY=<new-priv>`) and roll `StatefulSet/api` and `StatefulSet/websocket`.
   - After `MaxCapabilityTTLSec` (<= 1h), remove `kid1` from `WATERMARK_CAPABILITY_PUBLIC_KEYS` and roll `Deployment/watermark`.
2. **Worker-Ingest HMAC Keys:**
   - Add `ingest-v2:<new-secret>` to `WATERMARK_WORKER_INGEST_KEYS` (keeping `ingest-v1:<old-secret>`) and roll worker-capable pods first (`worker` or monolith `api`).
   - Update `WATERMARK_WORKER_INGEST_KEY_ID=ingest-v2` and roll `Deployment/watermark`.
   - Remove `ingest-v1` from `WATERMARK_WORKER_INGEST_KEYS` and roll worker-capable pods.
3. **MinIO Read-Only Credentials (`minio-hot-watermark-ro`):**
   - Update `MINIO_HOT_WATERMARK_RO_*` in `secrets.env`, run `scripts/create-secrets.sh`, re-run `job/minio-hot-init`, and roll `Deployment/watermark`.

### Failure Modes & Recovery
- **Local `worker-ingest` unreachable / PostgreSQL primary down:** New uncached deliveries fail closed with `503 Service Unavailable`; watermark **never** embeds an unresolved candidate ID. Already-resolved canonical IDs in the bounded 5-minute in-memory cache continue serving cleanly.
- **Redis down during worker-ingest request:** Replay nonce check (`SET NX EX`) fails closed with `503` (never disables replay protection silently). Non-critical render events drop safely with `numan_watermark_worker_errors_total` incremented while critical delivery attribution remains durable in PostgreSQL.
- **Worker-ingest DLQ (`postgres_errors`):** Poison render events are isolated via binary dichotomy into `postgres_errors` DLQ without affecting valid batches.
- **Cross-DC misconfiguration:** Rejected at three independent layers: (1) Kubernetes per-DC Service selector (`numan.io/datacenter`), (2) Kubernetes NetworkPolicy (`numan.io/datacenter`), and (3) application-layer `X-Numan-Datacenter` + payload `datacenter_id` enforcement (`403 DATACENTER_MISMATCH`).
