# Edge Computing, Affinity Vectors & HMAC Security

## Offloaded Profiling (Edge Computing)
- Implicit and explicit behavioral signals are aggregated client-side via Exponential Moving Average (EMA) into a dense `[224]float32` affinity vector.
- The backend validates the submitted vector and executes similarity / LSH filtering (`internal/service/algorithm_service/`, `lsh_service.go`, `vectorization_service.go`), alongside Cuckoo Filters for O(1) RAM uniqueness checks.

## HTTP Security Chain (`internal/api/routes.go` & `middleware/`)
1. **Global Hardening:**
   - `SetTrustedProxies` (private Docker/Nginx networks only, preventing `X-Forwarded-For` spoofing).
   - `TraceIDMiddleware` & `CustomRecoveryMiddleware`.
   - Anti-Slowloris HTTP server timeouts (`ReadTimeout: 5s`, `WriteTimeout: 10s`, `IdleTimeout: 15s`).
   - `MaxBodySize()`, `RateLimiter()`, `CORSMiddleware()`.
2. **`secured` Route Group:**
   - `middleware.JWTMiddleware()`: user authentication and claims extraction.
   - `middleware.HMACMiddleware()`: request integrity (`Method|Path|Ts|Body`), anti-replay, and rotating session Ratchet (`internal/pkg/security/ratchet.go`).

## DCT Steganographic Watermarking (Standalone Serverless v2)
- `serverless/watermark/` is an independently built Go module and container image embedding 61-bit BCH(127, 92, t=5) canonical watermark IDs into AVIF luminance DCT blocks entirely in RAM ("Zero Disk").
- Public retrieval uses opaque Ed25519-signed capability URLs (`GET /process?cap=<opaque>`), with data-center-local canonical resolution via internal `worker-ingest:8081` (never routed through Traefik).
- Forensic attribution is performed via `server/cmd/admin` (v2 BCH5 + PostgreSQL `content.watermark_deliveries` lookup, with automatic v1 legacy `A|P|R|T` fallback). See [08-standalone-watermark-and-worker-ingest.md](./08-standalone-watermark-and-worker-ingest.md).
