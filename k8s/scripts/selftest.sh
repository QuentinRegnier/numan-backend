#!/usr/bin/env bash
# Self-test of the templating system. Needs python3+PyYAML, envsubst, kustomize/kubectl and (for the schema step)
# kubeconform with network access to the schema catalogs. Needs NO cluster and NO secrets: it uses tests/sample.env
# (reserved placeholder names) and writes only to a temporary directory.
#
#   make test        (or scripts/selftest.sh)
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
# shellcheck source=scripts/lib.sh
. scripts/lib.sh

T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
pass=0; failn=0
ok()  { echo "PASS  $*"; pass=$((pass+1)); }
bad() { echo "FAIL  $*"; failn=$((failn+1)); }
tree_hash() { LC_ALL=C find . -type f -not -path './build/*' -not -path './.git/*' -not -path './__pycache__/*' -not -path './scripts/__pycache__/*' | LC_ALL=C sort | xargs sha256sum | sha256sum | cut -d' ' -f1; }

SRC_BEFORE="$(tree_hash)"

echo "== 1. lint (T == E, syntax rules, collisions)"
if python3 scripts/envtool.py lint; then ok "lint"; else bad "lint"; fi

echo "== 2. render with sample values"
if bash scripts/render.sh --env-file tests/sample.env --out "$T/a" >"$T/a.log" 2>&1; then ok "render succeeds"; else bad "render failed"; tail -20 "$T/a.log"; fi

echo "== 3. determinism"
bash scripts/render.sh --env-file tests/sample.env --out "$T/b" >"$T/b.log" 2>&1
h1="$(grep '^hash=' "$T/a/.render.meta" | cut -d= -f2)"; h2="$(grep '^hash=' "$T/b/.render.meta" | cut -d= -f2)"
if [ -n "$h1" ] && [ "$h1" = "$h2" ]; then ok "identical inputs -> identical output (hash ${h1:0:12})"; else bad "rendering is not deterministic ($h1 vs $h2)"; fi
if diff -r "$T/a/rendered" "$T/b/rendered" >/dev/null; then ok "rendered trees identical"; else bad "rendered trees differ"; fi

echo "== 4. sources untouched"
if [ "$(tree_hash)" = "$SRC_BEFORE" ]; then ok "source templates unchanged by rendering"; else bad "rendering modified the source tree"; fi

echo "== 5. runtime references survive rendering"
C="$T/a/manifests/core.yaml"
# shellcheck disable=SC2016
if grep -q 'host=$(POSTGRES_HOST) user=$(POSTGRES_USER) password=$(POSTGRES_PASSWORD)' "$C"; then ok "Kubernetes \$(VAR) DSN reference intact"; else bad "DSN reference altered"; fi
# shellcheck disable=SC2016
if grep -q 'exec redis-server' "$C" && grep -q -- '--requirepass "$REDIS_PASSWORD"' "$C"; then ok "shell \$REDIS_PASSWORD in Redis args intact"; else bad "redis args altered"; fi
# shellcheck disable=SC2016
if grep -q 'set -- $hp' "$C"; then ok "shell snippets intact"; else bad "shell snippet altered"; fi
if ! grep -rnE '\$\{[A-Za-z_]' "$T/a/rendered" "$T/a/manifests" >/dev/null; then ok "no \${...} placeholder left"; else bad "unresolved placeholder"; fi

echo "== 6. schema validation + consistency of rendered output"
if command -v kubeconform >/dev/null 2>&1; then
  if bash scripts/validate.sh --out "$T/a" >"$T/v.log" 2>&1; then ok "validate.sh passes on rendered sample"; else bad "validate.sh failed"; tail -25 "$T/v.log"; fi
else echo "SKIP  kubeconform not installed"; fi

echo "== 7. gateway removal and routing"
if python3 - "$C" <<'PY'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
ing = {d["metadata"]["name"]: d for d in docs if d["kind"] == "Ingress"}
def backend(name, path):
    for r in ing[name]["spec"]["rules"]:
        for p in r["http"]["paths"]:
            if p["path"] == path:
                s = p["backend"]["service"]; return s["name"], s["port"]["number"]
assert backend("numan-https-app", "/") == ("api", 8080), backend("numan-https-app", "/")
assert backend("numan-https-app", "/ws") == ("api", 8080)
assert backend("numan-https-watermark", "/process") == ("watermark", 8080)
assert backend("numan-https-payment-webhooks", "/webhooks/payment") == ("payment", 8080)
assert backend("numan-http-redirect", "/") == ("api", 8080)
red = ing["numan-http-redirect"]["metadata"]["annotations"]
assert red["traefik.ingress.kubernetes.io/router.entrypoints"] == "web"
assert red["traefik.ingress.kubernetes.io/router.middlewares"] == "numan-redirect-https@kubernetescrd"
mw = {d["metadata"]["name"]: d for d in docs if d["kind"] == "Middleware"}
assert mw["redirect-https"]["spec"]["redirectScheme"] == {"scheme": "https", "permanent": True}
bufs = [n for n, i in ing.items() if "limit-body-20m" in i["metadata"]["annotations"].get("traefik.ingress.kubernetes.io/router.middlewares", "")]
assert bufs == ["numan-https-watermark"], bufs        # buffering never sits in front of / or /ws (media streaming)
for d in docs:
    assert "gateway" not in d["metadata"]["name"], d["metadata"]["name"]
PY
then ok "ingress routing verified in rendered output"; else bad "ingress routing check failed"; fi
if grep -rIn 'edge-gateway\|nginx-gateway' "$T/a/manifests" "$T/a/rendered" >/dev/null; then bad "gateway reference in rendered output"; else ok "no gateway reference in rendered output"; fi

echo "== 7b. distributed profile worker-ingest endpoints & secret isolation"
cat tests/sample.env > "$T/dist.env"
cat >> "$T/dist.env" <<'EOF'
DC_ID=de-fra
DC_INDEX=1
CLUSTER_PROFILE=distributed
API_SERVER_ROLE=api_node
API_WORKER_INGEST_CAPABLE=false
API_NODE_ID_START=129
WS_BACKEND_SERVICE=websocket
WS_REPLICAS=2
WS_NODE_ID_START=192
WORKER_REPLICAS=2
WORKER_NODE_ID_START=224
SCHEDULER_REPLICAS=1
QUOTA_MAX_PODS=80
QUOTA_REQUESTS_CPU=24
QUOTA_REQUESTS_MEMORY=48Gi
QUOTA_LIMITS_CPU=64
QUOTA_LIMITS_MEMORY=96Gi
EOF
if bash scripts/render.sh --env-file "$T/dist.env" --out "$T/dist" >"$T/dist.log" 2>&1 \
  && python3 scripts/check-refs.py 01-config/secret-templates.yaml < "$T/dist/manifests/core.yaml" >"$T/dist-refs.log" 2>&1; then
  ok "distributed profile renders with active DC-scoped worker-ingest & payment-ingest endpoints & isolated watermark/payment"
else
  bad "distributed profile validation failed"
  tail -20 "$T/dist.log" "$T/dist-refs.log" 2>/dev/null || true
fi

echo "== 8. the unrendered source tree cannot be built or applied"
if kbuild . >/dev/null 2>"$T/guard.err"; then
  bad "source tree built without rendering"
elif grep -q '__TEMPLATE_NOT_RENDERED__' "$T/guard.err"; then
  ok "guard blocks building the unrendered tree"
else
  bad "guard message missing"
fi

echo "== 9. strict mode refuses reserved placeholder domains"
if bash scripts/render.sh --env-file tests/sample.env --strict --out "$T/s" >"$T/s.log" 2>&1; then bad "strict render accepted placeholder domains"; else ok "strict render rejected the sample (placeholder domains)"; fi

echo "== 10. shell environment cannot alter the output"
NUMAN_DOMAIN=evil.shell.test API_MAX_REPLICAS=9 HOME_PROBE=1 bash scripts/render.sh --env-file tests/sample.env --out "$T/e" >/dev/null 2>&1
h3="$(grep '^hash=' "$T/e/.render.meta" | cut -d= -f2)"
if [ "$h3" = "$h1" ]; then ok "exported shell variables ignored (output identical)"; else bad "shell environment changed the output"; fi

echo "== 11. negative cases (every one must FAIL the render)"
neg() { # neg <description> <NAME=value (replaces a sample value) | +NAME=value (appends, even if duplicate) | -NAME (deletes)>
  local f="$T/neg.env" o="$2"
  case "$o" in
    -*) grep -v "^${o#-}=" tests/sample.env > "$f";;
    +*) cp tests/sample.env "$f"; printf '%s\n' "${o#+}" >> "$f";;
    *)  grep -v "^${o%%=*}=" tests/sample.env > "$f"; printf '%s\n' "$o" >> "$f";;
  esac
  if bash scripts/render.sh --env-file "$f" --out "$T/n" >"$T/n.log" 2>&1; then bad "accepted: $1"
  elif grep -qE 'ENV ERROR|LINT ERROR' "$T/n.log"; then ok "rejected: $1  [$(grep -m1 -E 'ENV ERROR|LINT ERROR' "$T/n.log" | cut -c11-120)]"
  else bad "failed for the WRONG reason: $1"; tail -3 "$T/n.log"; fi
}
neg "missing required NUMAN_DOMAIN" "-NUMAN_DOMAIN"
neg "required value still __REQUIRED__" "API_IMAGE_TAG=__REQUIRED__"
neg "image tag latest" "API_IMAGE_TAG=latest"
neg "invalid quantity (GB)" "API_MEMORY_LIMIT=1GB"
neg "request above limit" "API_CPU_REQUEST=4"
neg "min replicas above max" "API_MIN_REPLICAS=5"$'\n'"API_MAX_REPLICAS=3"
neg "non-integer replicas" "WATERMARK_MIN_REPLICAS=two"
neg "invalid cron" "BACKUP_SCHEDULE_REDIS=61 25 * * *"
neg "invalid time zone" "SYSTEM_TIMEZONE=Mars/Olympus"
neg "invalid bool" "HSTS_INCLUDE_SUBDOMAINS=yes"
neg "unknown variable (typo)" "NUMAN_DOMIAN=x.test"
# shellcheck disable=SC2016
neg "dollar sign in value" 'STORAGE_CLASS=local$path'
# shellcheck disable=SC2016
neg "command substitution in value" 'STORAGE_CLASS=$(touch /tmp/selftest-pwn)'
neg "retention days without object lock" "MINIO_COLD_RETENTION_DAYS=365"
neg "bad hostname" "NUMAN_DOMAIN=Not_A_Host"
neg "bad e-mail" "ACME_EMAIL=nobody"
neg "PVC sum above quota" "PVC_SIZE_POSTGRES=2Ti"
neg "duplicate variable" "+NUMAN_DOMAIN=another.selftest.invalid"
if [ -e /tmp/selftest-pwn ]; then bad "command substitution was EXECUTED"; else ok "no template/value content was executed"; fi

echo "== 12. linter catches template defects (temporary copy of the repo)"
cp -r . "$T/repo" && rm -rf "$T/repo/build"
lintfail() { if (cd "$T/repo" && python3 scripts/envtool.py lint >/dev/null 2>&1); then bad "lint accepted: $1"; else ok "lint rejected: $1"; fi; }
# shellcheck disable=SC2016
( cd "$T/repo" && sed -i 's/\${API_CPU_LIMIT}/${API_CPU_LIMT}/' 05-apps/api.yaml ); lintfail "undefined variable used in a manifest"
cp 05-apps/api.yaml "$T/repo/05-apps/api.yaml"
( cd "$T/repo" && echo 'UNUSED_THING=1' >> infrastructure.env.template ); lintfail "variable without annotations / never used"
cp infrastructure.env.template "$T/repo/infrastructure.env.template"
# shellcheck disable=SC2016
( cd "$T/repo" && echo '# ${target%%:*}' >> 03-databases/postgresql.yaml ); lintfail "brace expansion that is not a plain deployment variable name"

if [ "$(tree_hash)" = "$SRC_BEFORE" ]; then ok "source tree still untouched after all tests"; else bad "source tree modified during tests"; fi
echo; echo "RESULT: $pass passed, $failn failed"; [ "$failn" = 0 ]
