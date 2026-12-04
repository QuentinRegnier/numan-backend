# ADR 0004 — Standalone AVIF Steganographic Watermarking via DCT + 61-Bit BCH5

- **Status:** Accepted & Superseded to v2 Standalone Architecture (`serverless/watermark/`, `server/internal/api/worker_ingest/`, `server/admin/service/`)

## Context
To trace unauthorized content leaks without writing temporary media files to disk and without coupling serverless media processing to main backend databases or secrets, the platform requires an independently buildable and deployable watermarking service with a compact, error-correcting canonical identifier.

## Decision
1. **Standalone Serverless Module:** Extract watermarking completely out of `cmd/watermark` into `serverless/watermark/` with its own `go.mod`, `go.sum`, `Dockerfile` (UID 10001, read-only rootfs, zero parent imports), and isolated credentials.
2. **Asymmetric Capability URLs:** Replace raw query parameters with opaque Ed25519-signed capability tokens (`GET /process?cap=<opaque>`) where the API keeps the private key and `serverless/watermark` receives only public verification keys.
3. **61-Bit BCH(127, 92, t=5) Canonical IDs:** Replace variable-length plaintext `A|P|R|T` payloads with a 128-bit tiled Koch-Zhao DCT frame containing a 61-bit canonical `watermark_id` backed by `content.watermark_deliveries` and a durable PostgreSQL HiLo lease allocator (avoiding 63-bit Snowflake exhaustion).
4. **Data-Center-Local Internal Worker Ingestion:** Expose `:8081` (`Service/worker-ingest`, `Service/worker-ingest-${DC_ID}`, never on Traefik) exclusively on worker-capable pods for synchronous lease allocation + canonical delivery resolution and asynchronous QueueDB render telemetry.
5. **Backward-Compatible Forensic Extraction:** `server/admin/service/forensic_service.go` decodes v2 BCH5 first (with optional PostgreSQL delivery lookup) and falls back to legacy v1 `A|P|R|T` parsing during migration.

## Consequences
- Compromise of `serverless/watermark` cannot access databases, mint capabilities, or reach non-local datacenters.
- Concurrent/retried image fetches deterministically receive one canonical durable `watermark_id` prior to rendering.
- See [08-standalone-watermark-and-worker-ingest.md](../architecture/08-standalone-watermark-and-worker-ingest.md) for the full specification, golden vectors, and rotation runbooks.
