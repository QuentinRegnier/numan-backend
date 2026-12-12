# European Payment Platform (`serverless/payment` + `server/billing`)

## 1. Architecture Overview & Strict Module Split

The Numan European Payment Platform separates **untrusted third-party PSP integration** from **core ACID billing & entitlement state** across two strictly isolated Go 1.25 modules (`go.mod` boundary with zero `replace` directives and AST isolation guards):

```text
/
├── server/                             # github.com/QuentinRegnier/numan-backend/server
│   ├── cmd/api/                        # monolith | api_node | ws_node | worker_node | scheduler_node
│   ├── internal/
│   │   ├── api/                        # Authenticated REST (/billing/*), Admin APIs & RequireEntitlementMiddleware
│   │   ├── api/worker_ingest/          # Internal :8081 payment webhook ingestion (POST /internal/payment/v1/webhooks/ingest)
│   │   ├── service/billing_service/    # ACID state machines, VAT/OSS/UK/CH integer engine, FX abstraction, invoicing, refunds, reconciliation
│   │   ├── repository/postgres/        # billing.* transactional persistence & gap-free sequence locking
│   │   ├── infrastructure/fx/          # Isolated free official ECB Data Portal SDMX FX adapter (zero billing_service coupling)
│   │   └── infrastructure/minio/       # Dedicated MinIO Billing Vault S3 client (10-year WORM PDF archive)
│   └── schema.sql                      # ONE canonical, self-contained PostgreSQL 16 bootstrap schema
├── serverless/payment/                 # github.com/QuentinRegnier/numan-backend/serverless/payment
│   ├── cmd/payment/                    # Standalone HTTP server (:8080 commands/webhooks, :9090 /metrics)
│   ├── internal/
│   │   ├── auth/                       # Strict Direction-1/2 HMAC v1 middleware & bounded anti-replay nonce store
│   │   ├── gateway/                    # Uniform PaymentGateway interface & adapters: mock, gocardless, mollie, novalnet
│   │   ├── registry/                   # Atomic GatewayRegistry (provider selection & health checks)
│   │   ├── iban/                       # Salted HMAC-SHA256 IBAN fingerprinting + bank-country extraction (zero raw IBAN egress)
│   │   ├── ingestclient/               # Direction-2 signed forwarder to local-DC payment-ingest-${DC_ID}:8081
│   │   └── observability/              # Prometheus /metrics, /healthz, /readyz
│   ├── Dockerfile                      # Minimal UID/GID 10001 read-only-rootfs image (build context = this dir only)
│   └── go.mod / go.sum
└── k8s/
    ├── 01-config/configmaps.yaml       # numan-payment-config (isolated) + numan-config (PAYMENT_SERVICE_URL, MINIO_BILLING_VAULT_*)
    ├── 01-config/secret-templates.yaml # 4 isolated payment Secrets + 2 dedicated MinIO Billing Vault Secrets
    ├── 02-security/networkpolicies.yaml# Default-deny + payment/payment-ingest/billing-vault/egress-psp-https policies
    ├── 04-storage/minio-billing-vault.yaml # Dedicated 10-year WORM StatefulSet (NEVER shares minio-legal-vault)
    ├── 05-apps/payment.yaml            # Isolated Deployment/payment (UID 10001, ro-rootfs, PDB, HPA, optional unused PSP secrets)
    └── 06-ingress/ingress.yaml         # Public /webhooks/payment -> payment:8080 ONLY (/internal/* never exposed)
```

### Hard Compile-Time & Runtime Isolation Boundaries

| Boundary | `serverless/payment` (Module A) | `server` (Module B) |
|---|---|---|
| **Go Imports** | Zero imports of `server/`, `database/sql`, `lib/pq`, `mongo-driver`, `go-redis`, `jwt`, `gin`, `minio-go`. | Zero PSP SDK imports, zero PSP HTTP clients, zero raw IBAN handling. |
| **Kubernetes Secrets** | Mounts **ONLY** `numan-payment-psp-secrets`, `numan-payment-cmd-hmac-secrets` (verify keys), `numan-payment-ingest-hmac-secrets` (sign + keys), `numan-payment-iban-secrets`. | Mounts `numan-payment-cmd-hmac-secrets` (sign + keys), `numan-payment-ingest-hmac-secrets` (verify keys on `api`/`worker`), `minio-billing-vault-users`. **NEVER** mounts `numan-payment-psp-secrets` or `numan-payment-iban-secrets`. |
| **Kubernetes ConfigMap** | Mounts **ONLY** isolated `ConfigMap/numan-payment-config`. **NEVER** mounts `numan-config`. | Mounts `numan-config` (`PAYMENT_SERVICE_URL`, `MINIO_BILLING_VAULT_ENDPOINT`, `MINIO_BILLING_VAULT_BUCKET_NAME`, `MINIO_BILLING_VAULT_REQUIRED`). |
| **Provider Replaceability** | Owns concrete adapters (`gocardless`, `mollie`, `novalnet`, `mock`) behind `PaymentGateway`. | Validates opaque provider slugs (`^[a-z][a-z0-9_-]{1,31}$`) with zero hardcoded PSP brand allowlist; swapping or adding PSPs requires zero `server/` code changes. |
| **Datastores** | Stateless — **zero** access to PostgreSQL, MongoDB, Redis, SMTP, or any MinIO pool. | Owns PostgreSQL `billing.*`, Redis L1 entitlement cache & replay store, MongoDB L2, and MinIO Billing Vault. |
| **Independent Deployment** | Built as `numan-payment:<tag>` and rolled independently for PSP swaps (`docs/runbooks/payment-psp-rotation.md`). | Built as `numan-api:<tag>` — **untouched** during PSP provider swaps or webhook secret rotations. |

These invariants are enforced automatically in CI by `k8s/scripts/check-refs.py` (manifest secret/ConfigMap/NetworkPolicy/Ingress guards) and Go AST isolation tests.

---

## 2. Inter-Service Security Protocol (HMAC v1 — Dual Independent Key Rings)

All internal communication between `server` and `serverless/payment` uses a strict bidirectional HMAC-SHA256 protocol with **two completely separate key rings** so compromising one direction cannot forge messages in the opposite direction:

| Direction | Sender | Receiver | Signing Secret(s) | Verification Secret(s) | Anti-Replay Store |
|---|---|---|---|---|---|
| **Direction 1** (`server -> payment`) | `api`, `worker`, `scheduler` | `Service/payment:8080` | `PAYMENT_CMD_HMAC_ACTIVE_KEY_ID` + `PAYMENT_CMD_HMAC_KEYS` | `PAYMENT_CMD_HMAC_KEYS` (`kid1:sec1,kid2:sec2`) | Bounded in-memory nonce store (`maxEntries=100000`, TTL `2*skew+30s`) |
| **Direction 2** (`payment -> server`) | `Deployment/payment` | `Service/payment-ingest-${DC_ID}:8081` | `PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID` + `PAYMENT_INGEST_HMAC_KEYS` | `PAYMENT_INGEST_HMAC_KEYS` (`kid1:sec1,kid2:sec2`) | Redis Tier 1 Core `SET NX EX` (`billing:ingest:nonce:<kid>:<nonce>`, TTL `180s`), **fail-closed `503`** if Redis is unreachable |

### Mandatory HTTP Headers

Every internal request in both directions MUST include all of the following headers (missing, malformed, or unknown `kid` -> `401`):

- `Content-Type: application/json` (strictly validated on `POST`)
- `X-Numan-Protocol-Version: v1`
- `X-Numan-Key-Id: <kid>`
- `X-Numan-Timestamp: <unix_seconds_int64>` (skew tolerance `±60s` default, max `300s`)
- `X-Numan-Nonce: <lowercase_hex_32_to_128_chars>` (>= 16 cryptographically random bytes)
- `X-Numan-Body-SHA256: <lowercase_hex_sha256_of_raw_body>`
- `X-Numan-Signature: <lowercase_hex_hmac_sha256>`

### Canonical Signature Payload

```text
v1\n<UPPER_HTTP_METHOD>\n<CANONICAL_PATH>\n<KEY_ID>\n<TIMESTAMP>\n<NONCE>\n<BODY_SHA256>
```

Security requirements:
- Minimum secret key length: **>= 16 bytes** (rejected on startup if shorter; **32+ random bytes / 64 hex chars** required in production).
- Constant-time comparison (`hmac.Equal` / `subtle.ConstantTimeCompare`) on both body SHA-256 and HMAC signature.
- Strict payload caps: **`256 KiB`** on internal endpoints; **`1 MiB`** on public PSP webhook intake.

---

## 3. Canonical Wire Contracts v1

### Direction 1: Internal Command API (`server -> payment:8080`)

| Endpoint | Request JSON | Response JSON | Purpose |
|---|---|---|---|
| `POST /internal/payment/v1/checkouts` | `CheckoutCommand` | `CheckoutSession` | Create PSP-hosted SEPA / European payment redirect session |
| `POST /internal/payment/v1/mandates/cancel` | `CancelMandateCommand` | `CancelMandateResult` | Cancel active SEPA mandate at the originating PSP |
| `POST /internal/payment/v1/refunds` | `RefundCommand` | `RefundResult` | Issue full or partial refund through the originating PSP |
| `POST /internal/payment/v1/status` | `StatusQuery` | `StatusResult` | Active reconciliation query for stale pending mandates, payments, or refunds (returns canonical bare statuses) |
| `GET /internal/payment/v1/providers/health` | *(empty)* | `ProvidersHealthResponse` | Active/enabled provider health & registry status |

### Public PSP Webhook Intake (`Traefik -> payment:8080`)

- `POST /webhooks/payment/{provider}` (aliased with `/webhooks/v1/{provider}`)
- Traefik Ingress `numan-https-payment-webhooks` routes **ONLY** `PathPrefix(/webhooks/payment)` on HTTPS (`websecure`) to `Service/payment:8080`.
- `/internal/*` endpoints on `payment:8080` and all endpoints on `payment-ingest:8081` are **never** exposed via Ingress or IngressRoute.
- `serverless/payment` validates each provider's native webhook signature (trying `*_WEBHOOK_SECRET_ACTIVE` first, then `*_WEBHOOK_SECRET_PREVIOUS` for zero-downtime secret rotation), translates the provider-specific payload into a canonical `CanonicalWebhookEvent` (including optional additive correlation fields `checkout_ref_id`, `mandate_ref_id`, `parent_ref_id`, `external_refund_ref`), hashes any raw IBAN locally (extracting only `bank_country_code` ISO-3166-1 alpha-2 and `iban_hash`), and forwards the signed canonical event to `http://payment-ingest-${DC_ID}:8081/internal/payment/v1/webhooks/ingest`.

### Direction 2: Canonical Webhook Ingestion (`payment -> payment-ingest-${DC_ID}:8081`)

- `POST /internal/payment/v1/webhooks/ingest` -> Request: `CanonicalWebhookEvent`, Response: `WebhookIngestAck`.
- Supported canonical event types:
  - Mandate lifecycle: `mandate.created`, `mandate.active`, `mandate.cancelled`, `mandate.failed`, `mandate.expired`
  - Payment lifecycle: `payment.pending`, `payment.settled`, `payment.failed_recoverable`, `payment.failed_permanent`, `payment.refunded`, `payment.chargeback`

---

## 4. ACID Billing State Machines & L1/L2/L3 Entitlement Propagation

### Authoritative PostgreSQL L3 (`billing.*`)

All financial transitions execute inside serializable/locked PostgreSQL transactions (never via asynchronous Write-Behind for money-moving state):
- **Idempotent Webhook Deduplication:** `(provider, event_id)` unique constraint in `billing.webhook_events` absorbs duplicate PSP retries cleanly without double-invoicing or double-crediting.
- **Reserve-Before-Call Checkouts:** `CreateCheckout` durably reserves `(user_id, idempotency_key)` with status `creating` in PostgreSQL BEFORE invoking `serverless/payment`, eliminating concurrent duplicate PSP checkout races.
- **Monotonic State Machines:**
  - **Mandates:** `pending -> active -> (cancelled | expired | failed)` — illegal transitions return `BILLING_INVALID_TRANSITION`.
  - **Payments:** `initiated -> pending_settlement -> settled -> (partially_refunded | refunded | chargeback)` and `partially_refunded -> (partially_refunded | refunded | chargeback)` and `pending_settlement -> failed`.
  - **Subscriptions:** `pending_mandate -> active -> grace_period -> suspended | cancelled_at_period_end | expired | revoked_chargeback` (`revoked_chargeback` is strictly terminal).
- **Manual Admin Full & Partial Refunds (`billing.refunds`):**
  - Refunds are NEVER initiated automatically by customers or webhooks; `AdminRefundPayment` requires a positive authenticated administrator ID (`authorized_by_user_id`).
  - Inside `FOR UPDATE` payment lock: binds `idempotency_key` to canonical `request_hash` (`payment_id`, `requested_full`, `amount_minor`, `reason`), sums all active reservations (`status IN ('pending', 'succeeded', 'ambiguous')`), and inserts a durable `pending` reservation before calling `serverless/payment`.
  - Definitive non-transient 4xx rejections (`400`/`404`/`422`) transition the row to `failed` (releasing balance). Timeouts, network failures, `408`/`409`/`429`, or `5xx` transition the row to **`ambiguous`** (reservation stays locked; caller receives HTTP `502` `BILLING_REFUND_AMBIGUOUS`, never `200 OK`).
  - Partial refund webhooks transition payments to `partially_refunded` while cumulative succeeded refunds `< gross_amount_minor` and issue proportional immutable credit notes (`AVO-YYYY-XXXXXX`), transitioning to `refunded` only once fully refunded.
- **Active Reconciliation (`scheduler_node` / monolith — 8 global-SQL-locked jobs):** Periodically polls `POST /internal/payment/v1/status` for stale pending settlements, mandates, and pending/ambiguous refunds (`ReconcilePendingRefunds`, strictly read-only — never re-issues PSP refunds).

### Subscription Access Policy, `BILLING_SUBSCRIPTION_GRACE_PERIOD`, & Entitlement Middleware

- **Dynamic Variable Ownership (`BILLING_SUBSCRIPTION_GRACE_PERIOD`):** Managed via the backend dynamic variable registry (`server/internal/variables/billing_constants.go`, updated live via `PATCH /api/v12/admin/variables/update`, default `0s`; see Section 10.1). Never mounted on `serverless/payment`. Invalid or negative values are rejected atomically.
- **Time-Based Evaluation:** Effective paid access holds **only** while:
  - `status IN ('active', 'cancelled_at_period_end')` AND `valid_until_ms > 0` AND `now_ms < valid_until_ms + BILLING_SUBSCRIPTION_GRACE_PERIOD`, OR
  - `status == 'grace_period'` AND `grace_until_ms > 0` AND `now_ms < grace_until_ms` (retry window is explicit and never double-stacked with `BILLING_SUBSCRIPTION_GRACE_PERIOD`).
  Exact boundary (`now_ms >= deadline`) downgrades immediately to `free` even before background expiration jobs run. `revoked_chargeback`, `suspended`, `pending_mandate`, and `expired` ALWAYS yield `free` immediately (grace never extends revoked accounts).
- **Middleware Order (`server/internal/api/middleware/entitlement_middleware.go`):**
  1. `JWTMiddleware` (authentication -> `401 Unauthorized`)
  2. `RequireEntitlementMiddleware(minTier)` (authorization -> `403 Forbidden` `BILLING_ENTITLEMENT_REQUIRED` or `503 Service Unavailable` fail-closed; defensively re-evaluates time-based expiry)
  3. Expensive business handler (never invoked unless entitlement is verified).
- **L1/L2/L3 Cache & Redis Outage Policy:** Once PostgreSQL commits an entitlement transition, L1 Redis (`billing:entitlement:<user_id>`) and L2 MongoDB projections are updated with monotonic `cache_version` CAS guards and pushed via Redis Tier 3 Pub/Sub to WebSocket clients. During a Redis L1 outage or version-counter reset (`observedVer == 0`), `cache_service.GetUserEntitlement` **bypasses L2 MongoDB** and queries **authoritative L3 PostgreSQL directly** (failing closed with `503` if PostgreSQL is also unreachable).

### Foreign Exchange (FX) Policy & Frankfurter v2 Multi-Source ECB Adapter

- **Domain Abstraction (`server/internal/service/billing_service/fx_provider.go`):** Business services depend solely on `ExchangeRateProvider` with explicit `FXUseCase` separation (`commercial`, `tax_accounting`, `swiss_turnover`). Swapping the FX source requires zero billing domain changes.
- **Frankfurter v2 Adapter (`server/internal/infrastructure/fx/frankfurter_provider.go`):** Isolated outside `billing_service`; queries Frankfurter v2 (`https://api.frankfurter.dev/v2/rates`, backed by official ECB reference rates for `tax_accounting` and `swiss_turnover`, with optional blended rates for `commercial`; see Section 10.2) with strict TLS >= 1.2, redirect blocking, singleflight deduplication, and bounded reads.
- **Exact Rational/Integer Arithmetic (Zero `float64`):** Decimal observations are parsed into `math/big.Rat` (handling direct `EUR->GBP/CHF`, exact rational inverse `GBP/CHF->EUR`, and cross pairs) and rounded half-up into `int64` micros (`1_000_000 = 1.000000`).
- **Staleness & Audit Provenance:** Persisted in `billing.fx_rates` with `provider`, `series_key`, `effective_date`, `retrieved_at_ms`, and `rounding_rule`. Default freshness window (`7 days`) tolerates weekends and TARGET closing days while failing closed (`503 BILLING_FX_RATE_UNAVAILABLE`) on missing, zero/negative, or stale rates — never silently falling back to `1:1`. Recurring non-EUR renewals resolve authoritative FX rates rather than hardcoding `1_000_000`.

---

## 5. European Fiscal Engine (VAT / OSS / UK / CH) & Gap-Free Invoicing

### Exact Integer Arithmetic (Zero Floating Point)

- Every monetary amount is represented in **minor currency units (`int64` cents/centimes/pence)** with overflow guards (`BILLING_ARITHMETIC_OVERFLOW`).
- **Country Proof & Geo-Fencing:**
  - EU/EEA sales enforce dual non-contradictory customer location evidence (`BILLING_COUNTRY_PROOF_REQUIRED`) and reject unsupported jurisdictions (`BILLING_COUNTRY_NOT_SUPPORTED`).
  - **Franchise en base / OSS toggle:** Controlled via dynamic variables (`BILLING_FRANCHISE_ENABLED`, `OSS_MODE_ENABLED`, `EU_OSS_THRESHOLD_EUR_MINOR = 1000000` = 10,000 EUR, `EU_OSS_ALERT_EUR_MINOR = 800000` = 8,000 EUR).
  - **UK & Switzerland feature gates:** `UK_SALES_ENABLED` (default `false`), `CH_SALES_ENABLED` (default `false`), and `CH_VAT_THRESHOLD_CHF_MINOR = 10000000` (100,000 CHF).
  - **Redirect allowlist:** `BILLING_ALLOWED_REDIRECT_HOSTS` prevents open-redirect abuse on checkout flows (`BILLING_INVALID_REDIRECT_URL`).

### Gap-Free Sequential Numbering & Immutability

- **Invoices:** `FAC-YYYY-XXXXXX` allocated inside a locked PostgreSQL sequence row (`SELECT ... FOR UPDATE`) committed in the same transaction as the invoice ledger row — guaranteed gap-free across horizontal replicas.
- **Credit Notes:** `AVO-YYYY-XXXXXX` issued exclusively for refunds, chargebacks, or billing corrections — finalized invoices are strictly immutable (`BILLING_INVOICE_IMMUTABLE`) and never edited or deleted.

---

## 6. Dedicated MinIO Billing Vault (10-Year WORM) & GDPR Art. 17(3)(b) Carve-Out

### Physical & Operational Separation from Legal Vault

Finalized invoice and credit-note PDFs are stored in a **dedicated MinIO instance** (`StatefulSet/minio-billing-vault`, `Service/minio-billing-vault:9000`, `ServiceAccount/minio-billing-vault`), **completely isolated** from `minio-hot`, `minio-cold`, and `minio-legal-vault` (judicial media holds):

- **S3 Object Lock (WORM) + Versioning:** Provisioned at bucket creation by `Job/minio-billing-vault-init` (`--with-lock`, versioning enabled, default retention `3650d` = 10 years — `GOVERNANCE` in staging/dev, `COMPLIANCE` in production to satisfy French Code de commerce Art. L123-22 and LPF Art. L102 B).
- **Least-Privilege IAM Policy (`minio-billing-vault-app`):** Grants `api`, `worker`, and `scheduler` **only** `s3:PutObject`, `s3:GetObject`, `s3:GetObjectVersion`, `s3:GetObjectRetention`, `s3:PutObjectRetention`, and `s3:ListBucket` on `${MINIO_BILLING_VAULT_BUCKET}` — **explicitly omitting `s3:DeleteObject` and `s3:DeleteObjectVersion`**.
- **Off-Site Disaster Recovery:** `CronJob/backup-minio-billing-vault` mirrors the Billing Vault nightly using a dedicated read-only IAM user without `--remove`.
- **Network Isolation:** `NetworkPolicy` `allow-ingress-to-minio-billing-vault` and `allow-egress-to-minio-billing-vault` restrict TCP `9000` strictly to `numan.io/uses-minio-billing-vault: "true"` (`api`, `worker`, `scheduler`, `minio-billing-vault-init`, `backup-minio-billing-vault`). `payment`, `watermark`, and `websocket` pods are blocked.

### GDPR Art. 17(3)(b) 10-Year Statutory Carve-Out

When a user triggers GDPR right-to-erasure (`Account Erasure Saga`):
- Active profile PII, social graph, messages, and hot/cold media are hard-deleted as documented in `docs/architecture/07-hard-delete-gdpr-lifecycle.md`.
- Finalized `billing.invoices`, `billing.credit_notes`, accounting ledger snapshots, and their archived WORM PDFs in `minio-billing-vault` are **legally exempted** under **GDPR Art. 17(3)(b)** (compliance with EU/Member State statutory accounting retention for 10 years).
- Foreign references to the erased user account are decoupled/pseudonymized where legally permitted without mutating finalized invoice snapshots or breaking sequential fiscal audit trails.

---

## 7. IBAN Hash Pepper Versioning & Anti-Fraud Blacklisting

Raw IBANs are **never** persisted in PostgreSQL, MongoDB, Redis, logs, or transmitted into `server/`:
1. `serverless/payment` normalizes the IBAN received from the PSP (uppercase, whitespace stripped), extracts the 2-letter ISO bank country code (`iban[:2]`), and computes a versioned salted fingerprint:
   ```text
   v<pepper_version>:<hex(HMAC-SHA256(pepper, normalized_iban))>
   ```
2. Only `iban_hash` and `bank_country_code` cross Direction 2 into `server/`.
3. `server/` stores `iban_hash` for chargeback/fraud blacklisting (`BILLING_IBAN_BLACKLISTED`) without holding raw banking coordinates.
4. **Pepper Rotation & Versioning:**
   - Prefixing hashes with `v<N>:` enables multi-version verification during rotation: `BILLING_IBAN_HASH_PEPPER` can carry a versioned key ring (new writes hashed with active `v(N+1)`, blacklist lookups verified against active and historical versions) without invalidating existing fraud-blacklist entries. See `docs/runbooks/payment-psp-rotation.md` Section 5.

---

## 8. Kubernetes Network Isolation & L7 FQDN Egress Architecture

### Same-Datacenter Locality & Zero-Trust Matrix

| Source | Destination | Port | NetworkPolicy |
|---|---|---|---|
| Traefik (`kube-system`) | `Deployment/payment` (`/webhooks/payment`) | `8080/TCP` | `allow-ingress-to-payment` (+ `allow-traefik-ingress`) |
| `api`, `worker`, `scheduler` | `Deployment/payment` (`/internal/payment/v1/*`) | `8080/TCP` | `allow-egress-to-payment` + `allow-ingress-to-payment` |
| `Deployment/payment` (`DC_ID`) | `worker` / monolith `api` (`DC_ID`) | `8081/TCP` | `allow-egress-to-payment-ingest` + `allow-ingress-to-payment-ingest` |
| `Deployment/payment` | Public PSP APIs (Internet HTTPS) | `443/TCP` | `allow-egress-psp-https` (blocks RFC1918, `169.254/16`, `100.64/10`, `127/8`) |
| `api`, `worker`, `scheduler`, init, backup | `StatefulSet/minio-billing-vault` | `9000/TCP` | `allow-egress-to-minio-billing-vault` + `allow-ingress-to-minio-billing-vault` |

### Production L7 FQDN Egress Enforcement (Standard NetworkPolicy Limitation)

Standard Kubernetes `networking.k8s.io/v1` `NetworkPolicy` operates strictly at **L3/L4 (IP CIDRs + TCP/UDP ports)** and **cannot** natively enforce FQDN allowlists (`api.gocardless.com`, `api.mollie.com`, `payport.novalnet.de`) because PSP APIs sit behind dynamic CDN/anycast IP ranges.

`allow-egress-psp-https` establishes the mandatory L3/L4 baseline (TCP `443` only, denying all private RFC1918, link-local/cloud-metadata `169.254.0.0/16`, CGNAT/WireGuard `100.64.0.0/10`, and loopback `127.0.0.0/8` ranges). In production clusters, pair it with **one** of the following L7 FQDN controls:

#### Option A (Recommended): Cilium CNI `CiliumNetworkPolicy` with `toFQDNs`

```yaml
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: payment-psp-fqdn-egress
  namespace: numan
spec:
  endpointSelector:
    matchLabels:
      app.kubernetes.io/name: payment
  egress:
    # 1. DNS interception required for Cilium FQDN-to-IP cache population
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: kube-system
            k8s-app: kube-dns
      toPorts:
        - ports:
            - port: "53"
              protocol: ANY
          rules:
            dns:
              - matchName: "api.gocardless.com"
              - matchName: "api-sandbox.gocardless.com"
              - matchName: "api.mollie.com"
              - matchName: "payport.novalnet.de"
    # 2. Strict L7 FQDN-locked HTTPS egress to approved European PSP endpoints ONLY
    - toFQDNs:
        - matchName: "api.gocardless.com"
        - matchName: "api-sandbox.gocardless.com"
        - matchName: "api.mollie.com"
        - matchName: "payport.novalnet.de"
      toPorts:
        - ports:
            - port: "443"
              protocol: TCP
```

#### Option B (Flannel / kube-router Clusters): Dedicated HTTPS Egress Proxy Firewall

On clusters using K3s's default Flannel + kube-router CNI (where `CiliumNetworkPolicy` is unavailable):
1. Deploy a hardened **Envoy** or **Squid** forward proxy in an isolated `egress-proxy` namespace with a strict HTTP `CONNECT` / TLS SNI allowlist limited to `api.gocardless.com:443`, `api.mollie.com:443`, and `payport.novalnet.de:443`.
2. Set `HTTPS_PROXY=http://psp-egress-proxy.egress-proxy.svc.cluster.local:3128` and `NO_PROXY=payment-ingest-${DC_ID},localhost,127.0.0.1` in `ConfigMap/numan-payment-config`.
3. Replace the `0.0.0.0/0` `ipBlock` rule in `allow-egress-psp-https` with a `podSelector`/`namespaceSelector` targeting **only** `psp-egress-proxy:3128`.

---

## 9. Multi-Replica Anti-Replay Security Assessment (M1) & Schema Ordering (H1)

### M1 — Direction-1 vs Direction-2 Replay Protection Across Multiple Replicas

| Direction | Anti-Replay Store | Multi-Replica Behavior | Compensating Idempotency Controls |
|---|---|---|---|
| **Direction 2** (`payment -> server:8081`) | Shared Redis Tier 1 Core (`SET NX EX 180s`, fail-closed `503` if Redis unavailable) | **Cluster-wide single-use.** Replaying a signed webhook ingest request to any `api`/`worker` replica is rejected with `409 Conflict` (`BILLING_REPLAY_DETECTED`). | PostgreSQL `billing.webhook_events` `UNIQUE (provider, event_id)` guarantees ACID idempotency even if Redis resets. |
| **Direction 1** (`server -> payment:8080`) | Per-pod bounded in-memory `NonceStore` (`maxEntries=100000`, TTL `2*skew+30s`, fail-closed when full) | **Per-pod single-use.** Same-replica replay is rejected (`401`). A request intercepted on the internal cluster network could theoretically be replayed **once per sibling `payment` replica** within the `±60s` clock-skew window. | 1. **Zero Redis in `serverless/payment` (architectural boundary):** Adding Redis credentials/access to `payment` would violate its stateless isolation model.<br>2. **Transport & network defense:** Internal cluster-only `NetworkPolicy` + mandatory production mTLS/TLS (`INTERNAL_REQUIRE_TLS=true`) prevent internal wire interception.<br>3. **End-to-end command idempotency:** Every mutating Direction-1 command (`CreateCheckout`, `CancelMandate`, `CreateRefund`) carries a deterministic `IdempotencyKey` forwarded to the PSP (`Idempotency-Key` header / custom ref) AND backed by durable PostgreSQL `billing.checkouts` / `billing.refunds` idempotency keys. Read-only commands (`QueryStatus`, `ProvidersHealth`) are inherently idempotent. |

**Security Decision:** Retain stateless per-pod `NonceStore` on Direction 1 (do **not** couple `serverless/payment` to Redis), enforce internal TLS/mTLS before production cutover (**B3**), and rely on end-to-end command idempotency (`IdempotencyKey` + `billing.refunds` / `billing.checkouts`) so even a theoretical cross-replica replay cannot trigger duplicate financial execution.

### H1 — Authoritative Single-File Schema Bootstrap (`server/schema.sql`)

`server/schema.sql` is the **one canonical, self-contained PostgreSQL 16 bootstrap file** for initializing an empty database (zero multi-file assembly scripts). All `FOREIGN KEY` constraints referencing `auth.users(id)` (including `auth.user_passkeys.user_id_fkey`) are declared in **Section 4** of `server/schema.sql` **after** `ALTER TABLE ONLY auth.users ADD CONSTRAINT users_pkey PRIMARY KEY (id)`, guaranteeing clean-database initialization without constraint removal. Additive billing upgrades on pre-existing databases apply the Git-tracked `docs/migrations/20261206_billing_platform.sql` idempotently.

---

## 10. Dynamic Grace Period, Frankfurter v2 FX Integration & Multi-Currency Price Catalog

### 10.1 Dynamic Subscription Grace Period (`BILLING_SUBSCRIPTION_GRACE_PERIOD`)

- **Ownership & Location:** Managed exclusively in the main backend dynamic variable system (`server/internal/variables/billing_constants.go`, registered in `registry_init.go`, exposed via `PATCH /api/v12/admin/variables/update`). **Removed completely from Kubernetes ConfigMaps, `k8s/infrastructure.env.template`, startup env checks, and `serverless/payment`.**
- **Format & Safe Default:** Go `time.Duration` syntax (`0s`, `30m`, `24h`, `168h`), default **`0s`**. Validation rejects empty strings, `null`, malformed syntax, negative values, and values exceeding `MaxBillingSubscriptionGracePeriod` (`100 years`) or `int64` duration overflow. Corrupt or missing Redis entries reset fail-closed to `0s` — never a permissive grace window.
- **Hot Propagation Without Restart:**
  1. `PATCH /api/v12/admin/variables/update` validates the patch atomically (`variables.ValidateAndPreparePatch`).
  2. `cache_service.ApplyAndBroadcastDynamicVariablesPatch` persists overrides into Redis Tier 1 Core (`system:{dynamic_vars}:variables`) via Lua transaction and broadcasts a version event on Tier 3 Pub/Sub (`system:variables:sync` / `DynamicVariablesSync`).
  3. All API/Worker/Scheduler instances subscribed via `variables_service.InitDynamicVariables` (backed by a 30s version reconciliation loop) call `ApplyRemoteState`, firing the registered `onChange` hook (`variables.SetBillingSubscriptionGracePeriodHook` -> `billing_models.SetSubscriptionGracePeriod` atomic store).
  4. Subsequent entitlement middleware & cache evaluations immediately apply `now < current_period_end_ms + grace_period` without restarting any pod. Exact boundary (`now == deadline`), `revoked_chargeback`, and `suspended` states remain unconditionally denied, and PostgreSQL `billing.subscriptions` remains authoritative (fail-closed `503` if PostgreSQL is unreachable).

### 10.2 Frankfurter v2 Foreign Exchange Integration (`server/internal/infrastructure/fx/frankfurter_provider.go`)

- **Provider Isolation:** `billing_service` depends strictly on the provider-agnostic `ExchangeRateProvider` interface (`fx_provider.go`) and **never** imports `internal/infrastructure/fx` or `net/http`. Frankfurter v2 (`https://api.frankfurter.dev/`, free, keyless, no API key) is injected in `server/cmd/api/main.go`.
- **Reference-Rate Semantics:** Frankfurter provides reference rates updated as underlying central banks publish observations — **not** a live interbank trading feed.
- **Endpoints Used:**
  - `GET /v2/rates?base=<BASE>&quotes=<QUOTES>[&date=YYYY-MM-DD][&providers=ecb][&expand=providers]`
  - `GET /v2/rate/<BASE>/<QUOTE>[?date=YYYY-MM-DD][&providers=ecb][&expand=providers]`
- **Blended vs Official Provider-Specific Rates:**
  - `commercial` (`FXUseCaseCommercial`): Uses Frankfurter v2 **blended** rates (`provider = frankfurter_v2_blended`, `is_blended = true`) with `?expand=providers` attribution for indicative conversions and auto-converted commercial catalog prices.
  - `tax_accounting` (`FXUseCaseTaxAccounting`) & `swiss_turnover` (`FXUseCaseSwissTurnover`): Explicitly request **official provider-specific ECB** rates (`?providers=ecb`, `provider = frankfurter_v2_ecb`, `is_blended = false`). Blended rates are **never** accepted for statutory VAT/OSS or Swiss CHF 100,000 turnover calculations (enforced both in `RepositoryFXProvider` and in PostgreSQL `billing.func_get_rolling_ch_turnover_chf` via `r.is_blended = false`).
- **Exact Arithmetic & HTTP Hardening:** All JSON numbers are decoded via `json.Number` into arbitrary-precision `math/big.Rat` (zero `float32`/`float64` enforced by AST guard), supporting exact rational inversion, EUR-pivot cross conversions, and half-up integer micros rounding (`1_000_000 = 1.000000`). Outbound HTTP enforces TLS >= 1.2, redirect rejection (`http.ErrUseLastResponse`), 512 KiB max body cap, and timeouts.
- **Per-Use-Case Freshness, Caching & Provenance:**
  - Freshness is configured per use case via dynamic variables (never one universal 7-day rule): `BILLING_FX_COMMERCIAL_MAX_AGE` (default `72h`), `BILLING_FX_TAX_MAX_AGE` (default `168h` / 7d for ECB TARGET holidays), `BILLING_FX_SWISS_TURNOVER_MAX_AGE` (default `168h`).
  - **Complete Provider Attribution:** `billing_models.FXProviderAttribution` (custom zero-float JSON marshaler/unmarshaler) preserves every provider's `key`, individual observation `date` (which may differ from the aggregate rate date), exact decimal `rate` string, optional `excluded` boolean (`nil` when omitted), and any unknown/future optional provenance fields verbatim inside `billing.fx_rates.attribution_json` (JSONB), remaining backward-compatible with legacy `[{"key":"...","rate":"..."}]` rows.
  - **Storage Tiering:** Short-lived L1 Redis cache (`billing:fx:<provider>:<base>:<quote>:<date>`, TTL `variables.VeryShortTTL` = `5m`) -> durable L3 PostgreSQL `billing.fx_rates` (`UNIQUE (base_currency, quote_currency, effective_date, provider)` storing `is_blended`, `attribution_json`, `series_key`, `retrieved_at_ms`, `rounding_rule`) -> upstream Frankfurter v2 cache-through.
  - **Outage Behavior:** When Frankfurter is unreachable, valid fresh cached/persisted rates matching the exact use-case policy continue serving; missing or stale rates fail closed (`503 BILLING_FX_RATE_UNAVAILABLE`) without substituting another provider or defaulting to `1:1`.
- **Commercial Margin Separation:** Optional commercial margin is dynamically configured via `BILLING_FX_COMMERCIAL_MARGIN_BPS` (default `0`, bounded `[0, 2000]` bps), kept strictly separate from `FXQuote.RateMicros`, and **always `0`** for `tax_accounting` and `swiss_turnover`.

### 10.3 Durable Multi-Currency Price Catalog (`billing.prices`)

- **Schema & Independence:** `billing.prices` (UUID primary key `id`, `name`, `description`, `price_type IN ('one_time','subscription')`, `active`, `billing_interval IN ('month','year')`, `billing_interval_count`, integer minor-unit `amount_eur_minor` + nullable `amount_gbp_minor`/`amount_chf_minor`, `auto_convert`, `rounding_policy`, optimistic `version`, deactivation metadata, actor/timestamps), append-only `billing.price_audit_events`, and durable transactional `billing.price_cache_outbox`. Designed independently of any future `articles` / `products` module: future entities will simply hold `price_id uuid REFERENCES billing.prices(id)`.
- **Subscription Interval Rules:** DB `CHECK` and domain `Validate()` enforce that `one_time` prices forbid `billing_interval`/`billing_interval_count`, while `subscription` prices require `billing_interval` (`month` | `year`) and `billing_interval_count` (`1..120`).
- **Manual vs Automatic Pricing Modes (Zero Ambiguity):**
  - **Manual (`auto_convert = false`):** Uses explicitly configured EUR/GBP/CHF integer minor amounts. Nullable GBP/CHF represent intentionally unconfigured currencies and return HTTP `422` if requested — never auto-converted and never substituted with EUR or treated as `0`.
  - **Automatic (`auto_convert = true`):** EUR is the canonical immutable reference; manual GBP/CHF columns MUST be `NULL` (enforced by DB `CHECK` constraint + validator so manual and auto values never compete). GBP/CHF are calculated from EUR via Frankfurter v2 blended rate, `BILLING_FX_COMMERCIAL_MARGIN_BPS`, exact `math/big.Rat` math, and explicit deterministic rounding (`half_up`, `ceil_99`, `ceil_95`, `ceil_00`).
- **Crash-Safe Redis Caching, Transactional Outbox & Bounded Consistency:** Reuses `server/internal/repository/redis/` collections (`BillingPrices`, `BillingPriceResolved`, `BillingPriceVer`, `BillingPriceSync`):
  - Raw price cache: `billing:price:{<uuid>}` with Lua CAS against `billing:price_ver:{<uuid>}` and tightly bounded TTL `variables.MinuteTTL` (`60s`).
  - Resolved price cache key: `billing:price:resolved:<uuid>:v<ver>:<currency>:<mode>:<fx_date>:<fx_rate_micros>:m<margin_bps>:<rounding_policy>` (TTL `variables.MinuteTTL` = `60s`, collision-free across every pricing dimension).
  - **Crash-Safe Outbox Sequence:** Inside the **same ACID PostgreSQL transaction**, admin create/update/deactivate writes (1) `billing.prices`, (2) `billing.price_audit_events`, and (3) a pending row in `billing.price_cache_outbox` (`processed_at_ms = 0`). Immediately post-commit, the service flushes `InvalidateAndBroadcastPrice` (atomic Lua `BumpAndInvalidateBillingPrice` + Tier 3 Pub/Sub `BillingPriceSync`) and marks the outbox row processed.
  - **Explicit API Semantics on Post-Commit Redis Failure:** Because PostgreSQL has already committed authoritatively, the API returns `201 Created` / `200 OK` with the committed `PriceRecord` (never an ambiguous `500` that could entice duplicate retries; optimistic `expected_version` also prevents duplicate updates with `409 Conflict`).
  - **Guaranteed Recovery & Maximum Stale Window:** If the process crashes immediately after commit, Redis is unreachable, or Pub/Sub drops a message, the pending `billing.price_cache_outbox` row is reliably drained by scheduler job `billing_reconcile_price_cache_outbox` (`MinInterval: 30s`, `RegimePeak`, `LockScopeGlobalSQL`) once Redis is reachable. During a Redis outage, reads fall back directly to authoritative PostgreSQL (`0s` staleness). Even under worst-case partition, stale cached prices are strictly hard-capped by `MinuteTTL = 60s`.
- **Audit Immutability & Operational Prerequisite:**
  - Every create/update/deactivate inserts a before/after `billing.price_audit_events` row in the same transaction; an audit insert failure rolls back the entire price & outbox transaction.
  - Actor ID is resolved exclusively from authenticated server-side Gin context (body & query spoofing ignored).
  - Application code has zero `UPDATE`/`DELETE`/`TRUNCATE` queries or routes against `billing.price_audit_events` (enforced by AST/static test `TestArchitecture_PriceAuditEventsStrictlyAppendOnlyAndTriggerProtected`).
  - Database schema enforces a `BEFORE UPDATE OR DELETE` trigger (`billing.func_enforce_price_audit_immutability()` + `trg_price_audit_events_immutable`) in both `server/schema.sql` and `docs/migrations/20261206_billing_platform.sql`.
  - **Operational DB Role Prerequisite:** Because `server/schema.sql` is role-agnostic, production operators MUST provision a non-owner application DB role with only `INSERT, SELECT` privileges on `billing.price_audit_events` (explicitly revoking `UPDATE, DELETE, TRUNCATE` and table ownership so the app role cannot run `TRUNCATE` or `DROP TRIGGER`).
- **Immutable Accepted Price Snapshots & Renewal Stability:** `billing.checkouts` and `billing.subscriptions` include `price_id uuid REFERENCES billing.prices(id)` and `price_snapshot_json jsonb`. `BuildAcceptedPriceSnapshot` freezes `price_id`, `price_version`, `price_type`, interval, `accepted_amount_minor`, `unrounded_amount_minor`, `currency`, `original_eur_minor`, `fx_rate_micros`, `fx_observation_date`, `fx_provider`, `fx_source`, `fx_is_blended`, `fx_attribution`, `commercial_margin_bps`, `rounding_policy`, `pricing_mode`, and `accepted_at_ms`. `ResolveSubscriptionRenewalPrice` ensures recurring renewals strictly preserve the customer's accepted currency and amount and never recalculate from catalog edits or live FX changes.
- **Admin CRUD API:** Mounted under `adminGroup` (`JWTMiddleware` + `HMACMiddleware` + `AdminGuard`) with Zero-Trust `security_service.LeftAdmin` / injectable `AuthorizePriceCatalogAdmin` and context-only actor resolution (never request body):
  - `POST /api/v12/admin/billing/prices/create` (`201`)
  - `POST /api/v12/admin/billing/prices/get` (`200`)
  - `PUT /api/v12/admin/billing/prices/update` (`200` / `409` on version conflict)
  - `POST /api/v12/admin/billing/prices/deactivate` (`200` / `409`)
  - `POST /api/v12/admin/billing/prices/list` (`200`)
- **Existing vs Missing `price_id` Subscription Creation Route:** Currently, the public checkout endpoint `POST /api/v12/billing/checkout` accepts legacy hardcoded `plan_code` entries (`server/internal/service/billing_service/plans.go`) and **does not yet accept a catalog UUID `price_id`**. When the future `articles`/`products` module is introduced, checkout initiation should be extended to accept `price_id`, verify `active = true` and `price_type = subscription`, resolve currency pricing via `ResolvePriceForCurrency`, persist `price_id` + `BuildAcceptedPriceSnapshot` on `billing.checkouts` and `billing.subscriptions`, and link activation through existing idempotent PSP checkout + webhook flows.

---

## 11. Local Verification vs Real-World Validation Boundary

Local deterministic Go tests (`httptest.Server`, `FakeRedisServer`, `postgres_fake`, `mtest`, AST boundary checks, static SQL scan checks, and `envtool.py lint`) validate architecture, state machines, integer/rational math, idempotency, concurrency barriers, and protocol framing — they **cannot** prove real PostgreSQL 16 lock/constraint execution, MinIO WORM compliance, live Frankfurter v2 API availability, live PSP sandbox wire parity (GoCardless/Mollie/Novalnet), Kubernetes rolling updates/NetworkPolicies, or legal/tax sign-off. All real-world staging and external validation scenarios are tracked as `NOT EXECUTED` in `tests/PRODUCTION_VALIDATION_PLAN.md`.
