# Runbook: Zero-Downtime PSP Swap, Secret Rotation & Rollback

This runbook covers all operational changes on the standalone European Payment Service (`Deployment/payment`). Because `serverless/payment` is fully decoupled from `server/`, **swapping the active PSP, rotating PSP API/webhook credentials, or rolling back a PSP change NEVER touches `StatefulSet/api`, `StatefulSet/websocket`, `StatefulSet/worker`, or `Deployment/scheduler`**.

---

## 1. Prerequisites & Blast-Radius Guarantee

Before starting any procedure:
1. Confirm your `kubectl` context matches `KUBE_CONTEXT` in `k8s/infrastructure.env`:
   ```bash
   kubectl config current-context
   kubectl -n numan get deploy/payment pdb/payment pods -l app.kubernetes.io/name=payment
   ```
2. Verify `Deployment/payment` has `replicas >= 2` and `PodDisruptionBudget/payment` (`minAvailable: 1`) is healthy (`RollingUpdate` with `maxSurge: 1, maxUnavailable: 0` guarantees zero dropped webhook or checkout requests).
3. Objects modified during a PSP swap:
   - **Touched:** `Secret/numan-payment-psp-secrets`, `ConfigMap/numan-payment-config`, `Deployment/payment` ONLY.
   - **Untouched:** `api`, `websocket`, `worker`, `scheduler`, `watermark`, `minio-*`, `postgres`, `mongo`, `redis`, `Ingress`.

---

## 2. Zero-Downtime Active PSP Swap (e.g. GoCardless → Mollie or Novalnet)

Existing mandates/subscriptions created on the previous PSP continue to receive webhooks and support cancellations, refunds, and reconciliation status queries as long as the previous provider remains listed in `PAYMENT_PROVIDERS_ENABLED` and its credentials remain in `Secret/numan-payment-psp-secrets`.

### Step 1 — Pre-provision Target PSP Credentials & Webhook Endpoint
1. In the target PSP dashboard (e.g. Mollie or Novalnet):
   - Register the public webhook URL: `https://<NUMAN_DOMAIN>/webhooks/payment/<target_provider>` (e.g. `/webhooks/payment/mollie`).
   - Record the API credential(s) and webhook signing secret.
2. Update your encrypted off-cluster `k8s/01-config/secrets.env` (`chmod 600`) with the target PSP's credentials while **keeping** the previous PSP's credentials intact:
   ```bash
   # Example: adding/updating Mollie credentials while retaining GoCardless credentials
   MOLLIE_API_KEY=<new-mollie-live-api-key>
   MOLLIE_WEBHOOK_SECRET_ACTIVE=<new-mollie-webhook-secret>
   MOLLIE_WEBHOOK_SECRET_PREVIOUS=<previous-or-same-secret>
   ```
3. Apply **only** `Secret/numan-payment-psp-secrets` (or run `k8s/scripts/create-secrets.sh`):
   ```bash
   bash k8s/scripts/create-secrets.sh
   ```
   > **Note:** Updating a Kubernetes Secret does not restart pods yet.

### Step 2 — Verify Target Provider Connectivity Before Traffic Cutover
1. Keep `PAYMENT_ACTIVE_PROVIDER` on the current provider (e.g. `gocardless`) while ensuring the target provider is included in `PAYMENT_PROVIDERS_ENABLED` (e.g. `gocardless,mollie,novalnet`).
2. Roll `Deployment/payment` to pick up the new Secret values:
   ```bash
   kubectl -n numan rollout restart deployment/payment
   kubectl -n numan rollout status deployment/payment --timeout=180s
   ```
3. Verify provider health via cluster-internal metrics/health endpoints:
   ```bash
   kubectl -n numan get pods -l app.kubernetes.io/name=payment
   kubectl -n numan logs -l app.kubernetes.io/name=payment --tail=50
   ```
4. If using Cilium `CiliumNetworkPolicy` or an HTTPS egress proxy, verify the target PSP FQDN (`api.mollie.com` / `payport.novalnet.de`) is already present in the egress allowlist **before** switching active checkout traffic.

### Step 3 — Switch Active Provider (`ConfigMap/numan-payment-config` + `Deployment/payment` ONLY)
1. Update `PAYMENT_ACTIVE_PROVIDER` in `k8s/01-config/configmaps.yaml` (under `ConfigMap/numan-payment-config`, e.g. `"gocardless"` → `"mollie"`), re-render & validate:
   ```bash
   make -C k8s render-strict validate
   kubectl -n numan patch configmap numan-payment-config \
     --type merge -p '{"data":{"PAYMENT_ACTIVE_PROVIDER":"mollie"}}'
   ```
2. Trigger a zero-downtime rolling update of **`Deployment/payment` ONLY**:
   ```bash
   kubectl -n numan rollout restart deployment/payment
   kubectl -n numan rollout status deployment/payment --timeout=180s
   ```
3. Confirm zero restarts occurred on `api`, `worker`, `websocket`, or `scheduler`:
   ```bash
   kubectl -n numan get pods -l 'app.kubernetes.io/name in (api,worker,websocket,scheduler,payment)'
   ```

### Step 4 — Post-Cutover Verification
1. Check `Deployment/payment` `/readyz` and Prometheus metrics on `:9090/metrics`:
   - Confirm new checkouts succeed on the new provider with zero `5xx` errors.
   - Confirm existing subscriptions' recurring webhooks from the previous PSP still return `200 OK` and ingest cleanly into `payment-ingest-${DC_ID}:8081`.
2. **Decommissioning the old PSP (later, after all legacy mandates expire/migrate):**
   - Only remove the old provider from `PAYMENT_PROVIDERS_ENABLED` and revoke its credentials once **zero** active mandates or refundable/disputable payments remain on that provider in PostgreSQL (`billing.mandates` / `billing.payments`).

---

## 3. Instant Rollback Procedure

If the new PSP experiences elevated error rates, latency, or webhook verification failures:

1. **Revert `PAYMENT_ACTIVE_PROVIDER` immediately** in `ConfigMap/numan-payment-config`:
   ```bash
   kubectl -n numan patch configmap numan-payment-config \
     --type merge -p '{"data":{"PAYMENT_ACTIVE_PROVIDER":"gocardless"}}'
   kubectl -n numan rollout restart deployment/payment
   kubectl -n numan rollout status deployment/payment --timeout=120s
   ```
2. If a new container image tag (`PAYMENT_IMAGE_TAG`) was deployed simultaneously and is suspected of a regression, roll back the Deployment revision directly:
   ```bash
   kubectl -n numan rollout undo deployment/payment
   kubectl -n numan rollout status deployment/payment --timeout=120s
   ```
3. Verify any checkouts created on the attempted provider during the cutover window remain queryable and webhook-receivable because that provider stays listed in `PAYMENT_PROVIDERS_ENABLED`.
4. Trigger active reconciliation from `scheduler` (or wait for the next reconciliation tick) to settle any in-flight pending payments.

---

## 4. Zero-Downtime Dual Webhook Secret Rotation

Every PSP adapter in `serverless/payment` validates incoming webhook signatures against **both** `*_WEBHOOK_SECRET_ACTIVE` and `*_WEBHOOK_SECRET_PREVIOUS` in constant time so secret rotation never drops in-flight PSP retries.

1. **Generate the new webhook secret** in the PSP dashboard (or prepare the new shared secret).
2. **Phase 1 — Dual-key window (overlap):**
   - In `k8s/01-config/secrets.env`:
     - Move the current `*_WEBHOOK_SECRET_ACTIVE` value into `*_WEBHOOK_SECRET_PREVIOUS`.
     - Set `*_WEBHOOK_SECRET_ACTIVE` to the **new** webhook secret.
   - Apply Secrets and roll **`Deployment/payment` ONLY**:
     ```bash
     bash k8s/scripts/create-secrets.sh
     kubectl -n numan rollout restart deployment/payment
     kubectl -n numan rollout status deployment/payment --timeout=180s
     ```
3. **Phase 2 — Activate at PSP:**
   - Switch the PSP webhook endpoint to sign with the new secret. Both old (in-flight retries) and new deliveries verify cleanly.
4. **Phase 3 — Retire previous secret (after PSP max retry window, typically 24–72h):**
   - Replace `*_WEBHOOK_SECRET_PREVIOUS` with the new active value (or clear/rotate to a dummy unused placeholder if supported) and roll `Deployment/payment`:
     ```bash
     bash k8s/scripts/create-secrets.sh
     kubectl -n numan rollout restart deployment/payment
     kubectl -n numan rollout status deployment/payment --timeout=180s
     ```
   - Revoke the old webhook secret in the PSP dashboard.

---

## 5. Internal HMAC Key-Ring Rotation (Direction 1 & Direction 2)

Never rotate Direction 1 and Direction 2 at the same time; rotate one ring at a time with full overlap.

### Direction 1 (`server -> payment` — `numan-payment-cmd-hmac-secrets`)
1. Generate a new 32-byte hex key: `openssl rand -hex 32`.
2. **Add new key to verifier first:** Append `pay-cmd-v2:<new-hex>` to `PAYMENT_CMD_HMAC_KEYS` (keeping `pay-cmd-v1:<old-hex>`), keep `PAYMENT_CMD_HMAC_ACTIVE_KEY_ID=pay-cmd-v1`, apply Secrets, and roll `Deployment/payment`.
3. **Switch signers to `pay-cmd-v2`:** Set `PAYMENT_CMD_HMAC_ACTIVE_KEY_ID=pay-cmd-v2`, apply Secrets, and roll `StatefulSet/api`, `StatefulSet/worker`, and `Deployment/scheduler`.
4. **Remove `pay-cmd-v1`:** After `>= 5 minutes` (exceeding max clock skew + anti-replay TTL), remove `pay-cmd-v1:<old-hex>` from `PAYMENT_CMD_HMAC_KEYS`, apply Secrets, and roll `Deployment/payment`.

### Direction 2 (`payment -> server` — `numan-payment-ingest-hmac-secrets`)
1. Generate a new 32-byte hex key: `openssl rand -hex 32`.
2. **Add new key to verifiers first:** Append `pay-ingest-v2:<new-hex>` to `PAYMENT_INGEST_HMAC_KEYS` (keeping `pay-ingest-v1:<old-hex>`), keep `PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID=pay-ingest-v1`, apply Secrets, and roll `StatefulSet/worker` (and `StatefulSet/api` in monolith profiles).
3. **Switch signer to `pay-ingest-v2`:** Set `PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID=pay-ingest-v2`, apply Secrets, and roll `Deployment/payment`.
4. **Remove `pay-ingest-v1`:** After `>= 5 minutes`, remove `pay-ingest-v1:<old-hex>` from `PAYMENT_INGEST_HMAC_KEYS`, apply Secrets, and roll `StatefulSet/worker` (and monolith `StatefulSet/api`).

---

## 6. IBAN Hash Pepper Rotation (`numan-payment-iban-secrets`)

Because `BILLING_IBAN_HASH_PEPPER` is used to produce deterministic fraud-blacklist fingerprints (`v<version>:<hmac-sha256>`), rotating the pepper requires preserving historical verification continuity:

1. **Never overwrite a pepper in place without versioning.** Doing so would break matching against existing `billing.iban_blacklist` rows.
2. Generate a new 32-byte random hex pepper: `openssl rand -hex 32`.
3. Append the new versioned pepper entry (e.g. `v2:<new-hex>`) while retaining the previous version (`v1:<old-hex>`) so `serverless/payment` hashes new IBANs with `v2` and emits/checks legacy versions during the transition window.
4. Apply `Secret/numan-payment-iban-secrets` via `k8s/scripts/create-secrets.sh` and perform a zero-downtime rolling restart of **`Deployment/payment` ONLY**:
   ```bash
   kubectl -n numan rollout restart deployment/payment
   kubectl -n numan rollout status deployment/payment --timeout=180s
   ```
5. Confirm `server/` workloads (`api`, `worker`, `websocket`, `scheduler`) remain untouched and never mount `numan-payment-iban-secrets`.
