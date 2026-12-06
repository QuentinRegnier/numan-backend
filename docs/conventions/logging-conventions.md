# Structured Logging & Error-Encapsulation Conventions

This document defines the permanent structured logging and error-encapsulation standards across `numan-backend`
(`server/` and `serverless/watermark/`).

---

## 1. Single DDD Abstraction & Encapsulation

### `server/`
- **Logging:** All production logging MUST go exclusively through `server/internal/domain/numan_log` (which wraps
  `server/internal/pkg/logger`).
- **Errors:** All error creation, wrapping, and inspection MUST go exclusively through
  `server/internal/domain/numan_error` (`New`, `Errorf`, `Is`, `As`, `Join`, `Unwrap`, `AsAppError`, and semantic
  `*AppError` constructors).
- **Forbidden in `server/internal/`:**
  - Importing `log`, `log/slog`, `github.com/rs/zerolog`, or `errors` (outside explicit low-level allowlists).
  - Calling `fmt.Print*`, `fmt.Fprint*`, or `fmt.Errorf` (`fmt.Sprintf` remains allowed so `go vet printf` checks
    stay active).
  - Calling `numan_log.*.Msgf(...)` (string interpolation into log messages is forbidden).
  - Calling `numan_log.Fatal(...)` outside `server/cmd/`.

### `serverless/watermark/`
- Maintains **zero compile-time dependency** on `server/` (enforced by `TestStandaloneModuleIsolation`).
- Uses `log/slog` JSON output configured in `serverless/watermark/internal/observability/observability.go` to emit
  the **exact same canonical JSON schema** (`message`, lowercase `level`, `service`, `datacenter`, `trace_id`,
  `error_code`, `http_status`, `latency_ms`, `method`, `route`, `dependency`, `worker_name`, `operation`).

---

## 2. Canonical JSON Schema & `LogBuilder` Fluent API

Every JSON log line emitted by `server/` includes immutable service tags (`service`, `server_role`, `datacenter` via
`logger.SetServiceMeta`), RFC3339Nano `time`, accurate call-site `caller`, lowercase `level`, and context-propagated
`trace_id`, `user_id`, `session_id`, and `ip_address`.

Use typed fluent methods on `numan_log.LogBuilder` instead of ad-hoc raw string keys:

| Canonical Key | `LogBuilder` Method | Context / Global Source |
| :--- | :--- | :--- |
| `service`, `server_role`, `datacenter` | `.Datacenter(dc)` | `logger.SetServiceMeta(role, dc)` at startup |
| `trace_id` | — | `TraceIDMiddleware` / `numan_log.WithTraceID` |
| `user_id` | — | `JWTMiddleware` / `numan_log.WithUserID` |
| `session_id` | `.Session(id)` / `.SessionID(id)` | `HMACMiddleware` / `numan_log.WithSessionID` |
| `ip_address` | `.IP(ip)` | `ClientMetaMiddleware` / `numan_log.WithIPAddress` |
| `method`, `route`, `http_status` | `.HTTP(m, r, s)` / `.Method(m)` / `.Route(r)` | `AccessLogMiddleware` / `LogBuilder.Err` |
| `latency_ms` | `.Latency(d)` | Milliseconds (`float64`, microsecond precision) |
| `error_code` | `.Err(appErr)` | Automatically extracted from `*numan_error.AppError` |
| `entity_type`, `entity_id`, `action` | `.Entity(t, id)` / `.Action(a)` | Domain mutations & audits |
| `dependency` | `.Dep(numan_log.Dep*)` | Infrastructure & service boundaries |
| `worker_name`, `shard_id`, `job` | `.Worker(w)` / `.Shard(i)` / `.Job(j)` | Background workers & scheduler jobs |
| Domain IDs (`conversation_id`, `post_id`, ...) | `.ConversationID(id)`, `.PostID(id)`, ... | Never use `conv_id` or `worker` |
| `collection`, `bucket`, `operation`, `count`, `lang` | `.Collection()`, `.Bucket()`, ... | Storage & batch diagnostics |

### Detached Goroutines
When spawning a background goroutine from a request handler/service, preserve correlation metadata without retaining
pooled `*gin.Context` references or request cancellation:

```go
bgCtx := numan_log.DetachContext(ctx)
go func() {
    if err := doAsyncWork(bgCtx); err != nil {
        numan_log.Warn(bgCtx).Err(err).Dep(numan_log.DepRedis).Msg("async_work_failed")
    }
}()
```

---

## 3. Event Message Naming Convention

- Every `.Msg(...)` value MUST be a short, explicit **English `snake_case` event key** matching `^[a-z][a-z0-9_]*$`.
- Examples: `http_request_completed`, `panic_recovered`, `session_cache_l1_miss`, `orphan_purge_failed`,
  `gdpr_l1_user_cache_purged`, `watermark_capability_rejected`.
- **Forbidden:** French prose, emojis, uppercase letters, spaces, punctuation, and string interpolation. Put all
  dynamic diagnostic values in typed structured fields.

---

## 4. Log-Level Matrix & Boundary Discipline ("Log Once")

| Level | Sampling | Operational Semantics |
| :--- | :--- | :--- |
| `DEBUG` | Burst-sampled | Normal cache misses, internal branches, probes (`/healthz`, `/readyz`, `/metrics`), expected `4xx`. |
| `INFO` | Burst-sampled | Service/worker lifecycle events, `http_request_completed` (`2xx`/`3xx`), compliance/audit events. |
| `WARN` | Burst-sampled | Recoverable degradations (L1->L2/L3 fallback, transient errors, `401`/`403`/`429`, cache evict). |
| `ERROR` | **Never sampled (100%)** | `5xx`, L3/Write-Behind enqueue/DLQ failures, unrecovered worker failures, recovered panics. |
| `FATAL` | **Never sampled (100%)** | Bootstrap failure in `server/cmd/` ONLY — never inside `server/internal/`. |

### Boundary Rules
- **Repositories:** Wrap and return errors via `numan_error` without logging them unless handling an internal
  fallback or absorbed cleanup error (e.g., `defer rows.Close()`).
- **Services:** Log absorbed degradations, async goroutine errors, and compliance/business audits; do not log errors
  that are simply returned to the HTTP handler.
- **HTTP Handlers & Middleware:** Rely on `numan_error.RespondWithError(c, err)` and `AccessLogMiddleware()`
  (`http_request_completed`) + `CustomRecoveryMiddleware()` (`panic_recovered`).
- **Workers & Goroutines:** Always log errors at the top-level boundary since no HTTP caller exists.
- **Zero Secrets:** Never log passwords, JWTs, HMAC secrets, TOTP secrets, recovery codes, capability tokens, signed
  query strings, raw authorization headers, DSN credentials, or unnecessary PII.

---

## 5. Automated AST Encapsulation Guard

`server/internal/domain/numan_log/logging_guard_test.go` (`TestLoggingAndErrorEncapsulationGuard`) runs on every
`go test ./...` and fails the build if:
- Any non-allowlisted file in `server/internal/` imports `log`, `log/slog`, `github.com/rs/zerolog`, or `errors`.
- Any non-allowlisted file in `server/internal/` calls `fmt.Print*`, `fmt.Fprint*`, or `fmt.Errorf`.
- Any file calls `numan_log.*.Msgf(...)`.
- Any file in `server/internal/` calls `numan_log.Fatal(...)`.
- Any `numan_log` chain uses deprecated raw keys (`"conv_id"`, `"worker"`, `"code"`) or non-ASCII /
  non-`snake_case` `.Msg(...)` strings.
