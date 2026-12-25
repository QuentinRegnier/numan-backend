#!/usr/bin/env bash
# ==============================================================================
# NUMAN BACKEND — EXÉCUTION COMPLÈTE DES BENCHMARKS (100% DOCKER RÉEL)
# ==============================================================================
# Usage :
#   ./run_benchmarks.sh                         # Lance tout (benchtime=250ms, rapide & propre sur 16 Go RAM)
#   ./run_benchmarks.sh --benchtime 1s          # Passe finale ultra-précise (1s par benchmark)
#   ./run_benchmarks.sh --only sync_handlers    # Un seul package (MAJ incrémentale de benchmark.csv / benchmark.txt)
#   ./run_benchmarks.sh --ranking-only          # Régénère benchmark.csv & benchmark.txt depuis les reports existants
#   ./run_benchmarks.sh --skip-docker           # Suppose Docker déjà lancé
#   ./run_benchmarks.sh --docker-only           # Smoke benchmark Docker uniquement
# ==============================================================================

set -uo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SERVER_DIR="$ROOT_DIR/server"
HANDLERS_DIR="$SERVER_DIR/internal/api/handlers"
LOG_DIR="$ROOT_DIR/.bench-logs"
mkdir -p "$LOG_DIR"

RUN_DOCKER=1
RUN_HANDLERS=1
RANKING_ONLY=0
BENCH_TIME="${NUMAN_BENCH_TIME:-250ms}"
ONLY_FILTER=""

while [ "$#" -gt 0 ]; do
  case "$1" in
    --skip-docker) RUN_DOCKER=0 ;;
    --docker-only) RUN_HANDLERS=0 ;;
    --ranking-only)
      RUN_DOCKER=0
      RUN_HANDLERS=0
      RANKING_ONLY=1
      ;;
    --benchtime)
      shift
      if [ "$#" -eq 0 ]; then
        echo "Option --benchtime requiert une valeur (ex: 250ms, 500ms, 1s)" >&2
        exit 1
      fi
      BENCH_TIME="$1"
      ;;
    --only)
      shift
      if [ "$#" -eq 0 ]; then
        echo "Option --only requiert un nom de package (ex: sync_handlers)" >&2
        exit 1
      fi
      if [ -n "$ONLY_FILTER" ]; then
        ONLY_FILTER="${ONLY_FILTER},$1"
      else
        ONLY_FILTER="$1"
      fi
      ;;
    -h|--help)
      sed -n '2,12p' "$0"
      exit 0
      ;;
    *)
      echo "Option inconnue : $1 (utilise --help)" >&2
      exit 1
      ;;
  esac
  shift
done

# Couleurs terminal
GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
RESET='\033[0m'

# Découverte triée des 34 packages de handlers contenant TestRunAllBenchmarks
HANDLER_PKGS=()
if [ "$RUN_HANDLERS" -eq 1 ]; then
  while IFS= read -r dir; do
    rel="./${dir#"$SERVER_DIR/"}"
    if [ -n "$ONLY_FILTER" ]; then
      short="${rel#./internal/api/handlers/}"
      short="${short%/test}"
      matched=0
      IFS=',' read -ra want_list <<< "$ONLY_FILTER"
      for want in "${want_list[@]}"; do
        if [ "$short" = "$want" ]; then
          matched=1
          break
        fi
      done
      if [ "$matched" -eq 0 ]; then
        continue
      fi
    fi
    HANDLER_PKGS+=("$rel")
  done < <(find "$SERVER_DIR/internal/api/handlers" -type f -name "benchmark_test.go" -exec dirname {} \; | sort)
fi

TOTAL_STEPS=${#HANDLER_PKGS[@]}
if [ "$RUN_DOCKER" -eq 1 ]; then
  TOTAL_STEPS=$((TOTAL_STEPS + 1))
fi

if [ "$TOTAL_STEPS" -eq 0 ] && [ "$RANKING_ONLY" -eq 0 ]; then
  echo "Aucun benchmark à exécuter."
  exit 0
fi

# ------------------------------------------------------------------------------
# GÉNÉRATION / MISE À JOUR INCRÉMENTALE DE benchmark.csv ET benchmark.txt
# ------------------------------------------------------------------------------
update_benchmark_ranking() {
  local updated_pkgs_csv="${1:-}"
  if ! command -v python3 >/dev/null 2>&1; then
    echo -e "${YELLOW}⚠️  python3 introuvable : génération de benchmark.csv / benchmark.txt ignorée.${RESET}"
    return 0
  fi

  NUMAN_HANDLERS_DIR="$HANDLERS_DIR" NUMAN_UPDATED_PKGS="$updated_pkgs_csv" NUMAN_RANKING_ONLY="$RANKING_ONLY" python3 - <<'PY'
import csv
import os
import re
from datetime import datetime
from pathlib import Path

HANDLERS_DIR = Path(os.environ["NUMAN_HANDLERS_DIR"])
CSV_PATH = HANDLERS_DIR / "benchmark.csv"
TXT_PATH = HANDLERS_DIR / "benchmark.txt"
RAW_UPDATED = os.environ.get("NUMAN_UPDATED_PKGS", "").strip()
RANKING_ONLY = os.environ.get("NUMAN_RANKING_ONLY", "0") == "1"

# ==============================================================================
# OBJECTIFS SLA HARDCODÉS (EN MILLISECONDES / ALLOCS) — À AJUSTER SELON TES BESOINS
# ==============================================================================
TARGETS = {
    # Catégorie          : base_ms, redis_ms, mongo_ms, pg_ms, max_allocs
    "health":             (0.25,    0.50,     2.00,     3.00,  200),
    "autocomplete":       (0.50,    1.00,     4.00,     6.00,  600),
    "light":              (0.50,    1.00,     3.00,     4.00,  500),
    "read_single":        (0.80,    1.50,     5.00,     8.00,  800),
    "search":             (1.00,    3.00,    10.00,    15.00, 3000),
    "list_read":          (1.00,    3.00,    10.00,    15.00, 3000),
    "write":              (1.00,    2.00,     5.00,     8.00, 1200),
    "delete":             (0.80,    2.00,     5.00,     8.00, 1200),
    "feed_hit":           (8.00,    5.00,    15.00,    20.00, 5000),
    "feed_scroll":       (45.00,   25.00,    70.00,    70.00, 30000),
    "feed_force":        (55.00,   35.00,    95.00,    85.00, 45000),
    "heavy":              (3.00,    8.00,    20.00,    25.00, 8000),
    "default":            (1.00,    3.00,     8.00,    12.00, 2000),
}

# Surcharges explicites par route exacte (prioritaires sur la heuristique de catégorie)
ROUTE_OVERRIDES = {
    "GET /healthz":                       "health",
    "GET /readyz":                        "health",
    "POST /search/autocomplete/tags":     "autocomplete",
    "POST /search/autocomplete/text":     "autocomplete",
    "POST /search/post":                  "search",
    "POST /profile/get":                  "read_single",
    "POST /saved/get":                    "list_read",
    "DELETE /group/user/ban/set":         "delete",
    "POST /feed/get":                     "feed_hit",
    "POST /feed/get (scroll)":            "feed_scroll",
    "POST /feed/get/force":               "feed_force",
    "POST /users/recommendations":        "heavy",
    "POST /users/recommendations/force":  "heavy",
    "POST /communities/recommendations":  "heavy",
    "PATCH /sync/telemetry":              "heavy",
    "POST /admin/gdpr/erasure":           "heavy",
    "POST /admin/gdpr/requisition/export":"heavy",
    "POST /admin/gdpr/replay-erasures":   "heavy",
    "POST /admin/media/visual-search":    "heavy",
    "POST /admin/map/poi/import":         "heavy",
}

def classify_route(route: str) -> str:
    r = route.strip()
    if r in ROUTE_OVERRIDES:
        return ROUTE_OVERRIDES[r]
    rl = r.lower()
    if "autocomplete" in rl:
        return "autocomplete"
    if "/healthz" in rl or "/readyz" in rl:
        return "health"
    if "/feed/get/force" in rl:
        return "feed_force"
    if "scroll" in rl and "/feed/get" in rl:
        return "feed_scroll"
    if "/feed/get" in rl:
        return "feed_hit"
    if rl.startswith("delete ") or "/delete" in rl or "/ban/set" in rl or "/unpin" in rl or "/release" in rl:
        return "delete"
    if "/search/" in rl:
        return "search"
    if "/export" in rl or "/import" in rl or "/upload" in rl or "/recommendations" in rl or "/erasure" in rl or "batch" in rl:
        return "heavy"
    if rl.startswith("get "):
        return "light"
    if "/list" in rl or rl.endswith("/get") or "/queue" in rl or "/muted" in rl:
        return "list_read"
    return "write"

def parse_float(s: str):
    try:
        return float(s.strip())
    except Exception:
        return None

def parse_int(s: str):
    try:
        return int(float(s.strip()))
    except Exception:
        return None

def parse_report_file(path: Path, is_stress: bool):
    rows = []
    if not path.is_file():
        return rows
    for line in path.read_text(encoding="utf-8", errors="ignore").splitlines():
        if not line.startswith("Benchmark") or "|" not in line:
            continue
        parts = [p.strip() for p in line.split("|")]
        if is_stress and len(parts) >= 9:
            route = parts[1]
            mode = parts[2].lower()
            ms = parse_float(parts[6])
            bop = parse_int(parts[7])
            allocs = parse_int(parts[8])
            if mode in ("redis", "mongo", "postgres") and ms is not None:
                rows.append((route, mode, ms, bop, allocs))
        elif (not is_stress) and len(parts) >= 6:
            route = parts[1]
            ms = parse_float(parts[4])
            bop = parse_int(parts[5])
            allocs = parse_int(parts[6]) if len(parts) >= 7 else None
            if ms is not None:
                rows.append((route, "base", ms, bop, allocs))
    return rows

def collect_package_rows(pkg_name: str, report_dir: Path):
    by_route = {}
    now_str = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
    for route, mode, ms, bop, allocs in parse_report_file(report_dir / "base_benchmark.txt", False):
        rec = by_route.setdefault(route, {"package": pkg_name, "route": route, "updated_at": now_str})
        rec["base_ms"] = ms
        rec["base_bytes"] = bop
        rec["base_allocs"] = allocs
    for route, mode, ms, bop, allocs in parse_report_file(report_dir / "stress_benchmark.txt", True):
        rec = by_route.setdefault(route, {"package": pkg_name, "route": route, "updated_at": now_str})
        key = "pg" if mode == "postgres" else mode
        rec[f"{key}_ms"] = ms
        rec[f"{key}_bytes"] = bop
        rec[f"{key}_allocs"] = allocs
    return list(by_route.values())

def compute_row_metrics(rec: dict) -> dict:
    cat = classify_route(rec["route"])
    t_base, t_redis, t_mongo, t_pg, t_allocs = TARGETS[cat]

    def f(k):
        v = rec.get(k)
        return float(v) if v not in (None, "") else None

    def i(k):
        v = rec.get(k)
        return int(float(v)) if v not in (None, "") else None

    base_ms, redis_ms, mongo_ms, pg_ms = f("base_ms"), f("redis_ms"), f("mongo_ms"), f("pg_ms")
    base_b, redis_b, mongo_b, pg_b = i("base_bytes"), i("redis_bytes"), i("mongo_bytes"), i("pg_bytes")
    base_a, redis_a, mongo_a, pg_a = i("base_allocs"), i("redis_allocs"), i("mongo_allocs"), i("pg_allocs")

    alloc_vals = [x for x in (base_a, redis_a, mongo_a, pg_a) if x is not None]
    max_allocs = max(alloc_vals) if alloc_vals else None

    ratios = {}
    if base_ms is not None and t_base > 0:
        ratios["base"] = base_ms / t_base
    if redis_ms is not None and t_redis > 0:
        ratios["redis"] = redis_ms / t_redis
    if mongo_ms is not None and t_mongo > 0:
        ratios["mongo"] = mongo_ms / t_mongo
    if pg_ms is not None and t_pg > 0:
        ratios["pg"] = pg_ms / t_pg
    if max_allocs is not None and t_allocs > 0:
        ratios["allocs"] = max_allocs / t_allocs

    worst_ratio = max(ratios.values()) if ratios else 0.0
    avg_ratio = (sum(ratios.values()) / len(ratios)) if ratios else 0.0
    score = round((0.65 * worst_ratio + 0.35 * avg_ratio) * 100.0, 1)

    if worst_ratio <= 1.0:
        status = "OK"
    elif worst_ratio <= 1.5:
        status = "WARN"
    elif worst_ratio <= 3.0:
        status = "OVER"
    else:
        status = "CRIT"

    return {
        "status": status,
        "score": score,
        "package": rec["package"],
        "route": rec["route"],
        "category": cat,
        "target_base_ms": t_base,
        "target_redis_ms": t_redis,
        "target_mongo_ms": t_mongo,
        "target_pg_ms": t_pg,
        "target_allocs": t_allocs,
        "base_ms": base_ms,
        "base_bytes": base_b,
        "base_allocs": base_a,
        "redis_ms": redis_ms,
        "redis_bytes": redis_b,
        "redis_allocs": redis_a,
        "mongo_ms": mongo_ms,
        "mongo_bytes": mongo_b,
        "mongo_allocs": mongo_a,
        "pg_ms": pg_ms,
        "pg_bytes": pg_b,
        "pg_allocs": pg_a,
        "max_allocs": max_allocs,
        "worst_ratio": round(worst_ratio, 2),
        "updated_at": rec.get("updated_at") or datetime.now().strftime("%Y-%m-%d %H:%M:%S"),
    }

FIELDS = [
    "rank", "status", "score", "package", "route", "category",
    "target_base_ms", "target_redis_ms", "target_mongo_ms", "target_pg_ms", "target_allocs",
    "base_ms", "base_bytes", "base_allocs",
    "redis_ms", "redis_bytes", "redis_allocs",
    "mongo_ms", "mongo_bytes", "mongo_allocs",
    "pg_ms", "pg_bytes", "pg_allocs",
    "max_allocs", "worst_ratio", "updated_at",
]

# Chargement incrémental si benchmark.csv existe et qu'on met à jour un sous-ensemble de packages
existing_rows = []
updated_pkgs = {p.strip() for p in RAW_UPDATED.split(",") if p.strip()}
incremental = CSV_PATH.is_file() and bool(updated_pkgs) and not RANKING_ONLY

if incremental:
    with CSV_PATH.open("r", encoding="utf-8", newline="") as f:
        for row in csv.DictReader(f):
            if row.get("package") not in updated_pkgs:
                existing_rows.append(compute_row_metrics(row))

new_rows = []
for report_dir in sorted(HANDLERS_DIR.rglob("test/reports")):
    if not report_dir.is_dir():
        continue
    pkg_rel = report_dir.parent.parent.relative_to(HANDLERS_DIR).as_posix()
    if incremental and pkg_rel not in updated_pkgs:
        continue
    for rec in collect_package_rows(pkg_rel, report_dir):
        new_rows.append(compute_row_metrics(rec))

all_rows = existing_rows + new_rows
all_rows.sort(key=lambda r: (r["score"], r["worst_ratio"], r["package"], r["route"]))

for idx, r in enumerate(all_rows, start=1):
    r["rank"] = idx

# 1. Écriture CSV (source de vérité manipulable)
def fmt_csv(v):
    if v is None:
        return ""
    if isinstance(v, float):
        return f"{v:.4f}"
    return str(v)

with CSV_PATH.open("w", encoding="utf-8", newline="") as f:
    w = csv.DictWriter(f, fieldnames=FIELDS)
    w.writeheader()
    for r in all_rows:
        w.writerow({k: fmt_csv(r.get(k)) for k in FIELDS})

# 2. Écriture benchmark.txt (tableau aligné déterministe, sans prose IA)
counts = {"OK": 0, "WARN": 0, "OVER": 0, "CRIT": 0}
for r in all_rows:
    counts[r["status"]] = counts.get(r["status"], 0) + 1

def fmt_ms(v):
    return f"{v:7.3f}" if v is not None else "      -"

def fmt_int(v):
    return f"{v:7d}" if v is not None else "      -"

mode_label = f"MAJ incrémentale ({','.join(sorted(updated_pkgs))})" if incremental else "Rebuild complet"
header = [
    "=" * 192,
    f"  NUMAN BACKEND — CLASSEMENT OBJECTIF DES ROUTES (GÉNÉRÉ PAR run_benchmarks.sh — {mode_label})",
    f"  Mis à jour : {datetime.now().strftime('%Y-%m-%d %H:%M:%S')} | Routes : {len(all_rows)} | OK: {counts['OK']} | WARN: {counts['WARN']} | OVER: {counts['OVER']} | CRIT: {counts['CRIT']}",
    "  Score = (0.65 * pire_ratio_vs_objectif + 0.35 * ratio_moyen_vs_objectif) * 100  |  <=100 = dans le budget SLA  |  CSV : benchmark.csv",
    "=" * 192,
    f"  {'Rang':>4} | {'Statut':<4} | {'Score':>6} | {'Cat':<12} | {'Package':<32} | {'Route':<50} | {'Base ms':>7} | {'Red ms':>7} | {'Mgo ms':>7} | {'PG ms':>7} | {'TgtRed':>6} | {'TgtPG':>6} | {'MaxAll':>7} | {'Ratio':>5}",
    "-" * 192,
]

lines = list(header)
for r in all_rows:
    lines.append(
        f"  #{r['rank']:03d} | {r['status']:<4} | {r['score']:6.1f} | {r['category']:<12} | {r['package']:<32} | {r['route']:<50} | "
        f"{fmt_ms(r['base_ms'])} | {fmt_ms(r['redis_ms'])} | {fmt_ms(r['mongo_ms'])} | {fmt_ms(r['pg_ms'])} | "
        f"{r['target_redis_ms']:6.2f} | {r['target_pg_ms']:6.2f} | {fmt_int(r['max_allocs'])} | {r['worst_ratio']:4.2f}x"
    )
lines.append("=" * 192)
TXT_PATH.write_text("\n".join(lines) + "\n", encoding="utf-8")

print(f"📊 Ranking mis à jour ({mode_label}) : {len(all_rows)} routes | OK={counts['OK']} WARN={counts['WARN']} OVER={counts['OVER']} CRIT={counts['CRIT']}")
print(f"   CSV : {CSV_PATH}")
print(f"   TXT : {TXT_PATH}")
PY
}

if [ "$RANKING_ONLY" -eq 1 ]; then
  update_benchmark_ranking ""
  exit 0
fi

CURRENT_STEP=0
PASSED=0
FAILED=0
FAILED_LIST=()
START_TS=$(date +%s)
DOCKER_STARTED=0

cleanup() {
  if [ "$DOCKER_STARTED" -eq 1 ]; then
    echo ""
    echo -e "${CYAN}🛑 Arrêt et nettoyage des conteneurs Docker de benchmark...${RESET}"
    (cd "$ROOT_DIR" && make bench-down >/dev/null 2>&1) || true
    DOCKER_STARTED=0
  fi
}
trap cleanup EXIT INT TERM

format_duration() {
  local secs=$1
  printf "%02dm%02ds" $((secs / 60)) $((secs % 60))
}

reset_bench_datastores() {
  local log_file=$1
  # Redis 7: flush all keys across all DBs
  docker exec numan_bench_redis redis-cli FLUSHALL >>"$log_file" 2>&1 || return 1

  # MongoDB 7: drop the benchmark database completely
  docker exec numan_bench_mongo mongosh --quiet numan_mongo --eval 'db.dropDatabase()' >>"$log_file" 2>&1 || return 1

  # PostgreSQL 16: truncate all tables across all non-system schemas
  docker exec numan_bench_postgres psql -U postgres -d numan_bench -v ON_ERROR_STOP=1 -q -c "
    DO \$\$
    DECLARE
      stmt text;
    BEGIN
      SELECT 'TRUNCATE TABLE ' || string_agg(format('%I.%I', schemaname, tablename), ', ') || ' CASCADE'
        INTO stmt
      FROM pg_tables
      WHERE schemaname NOT IN ('pg_catalog', 'information_schema');
      IF stmt IS NOT NULL THEN
        EXECUTE stmt;
      END IF;
    END \$\$;
  " >>"$log_file" 2>&1 || return 1
}

draw_progress() {
  local done_count=$1
  local total=$2
  local label=$3
  local width=36
  local pct=$((done_count * 100 / total))
  local filled=$((done_count * width / total))
  local empty=$((width - filled))
  local elapsed=$(( $(date +%s) - START_TS ))

  local bar_fill=""
  local bar_empty=""
  for ((i = 0; i < filled; i++)); do bar_fill+="█"; done
  for ((i = 0; i < empty; i++)); do bar_empty+="░"; done

  printf "\r\033[K${CYAN}[${GREEN}%s${CYAN}%s]${RESET} ${BOLD}%3d%%${RESET} (%d/%d) | ⏱ %s | %s" \
    "$bar_fill" "$bar_empty" "$pct" "$done_count" "$total" "$(format_duration "$elapsed")" "$label"
}

echo -e "${BOLD}==============================================================================${RESET}"
echo -e "${BOLD}  🚀 NUMAN BACKEND — SUITE COMPLÈTE DE BENCHMARKS ($TOTAL_STEPS étapes | benchtime=$BENCH_TIME)${RESET}"
echo -e "${BOLD}  Logs détaillés : $LOG_DIR${RESET}"
echo -e "${BOLD}==============================================================================${RESET}"

# ------------------------------------------------------------------------------
# 1. DÉMARRAGE DOCKER RÉEL (Redis 7 + MongoDB 7 + PostgreSQL 16 + schema.sql)
#    Les conteneurs restent actifs pour toutes les 34 suites de handlers.
# ------------------------------------------------------------------------------
if [ "$RUN_DOCKER" -eq 1 ]; then
  draw_progress "$CURRENT_STEP" "$TOTAL_STEPS" "Démarrage Docker réel (Redis 7 + Mongo 7 + Postgres 16)..."
  docker_log="$LOG_DIR/docker_real.log"
  step_start=$(date +%s)

  if (cd "$ROOT_DIR" && make bench-up >"$docker_log" 2>&1); then
    DOCKER_STARTED=1
    if (cd "$ROOT_DIR" && make bench-real >>"$docker_log" 2>&1); then
      step_dur=$(( $(date +%s) - step_start ))
      PASSED=$((PASSED + 1))
      printf "\r\033[K${GREEN}  ✅ PASS${RESET} | %-48s | %s\n" "docker_real (Redis 7 / Mongo 7 / Postgres 16)" "$(format_duration "$step_dur")"
    else
      step_dur=$(( $(date +%s) - step_start ))
      FAILED=$((FAILED + 1))
      FAILED_LIST+=("docker_real (voir $docker_log)")
      printf "\r\033[K${RED}  ❌ FAIL${RESET} | %-48s | %s (log: %s)\n" "docker_real" "$(format_duration "$step_dur")" "$docker_log"
    fi
  else
    step_dur=$(( $(date +%s) - step_start ))
    FAILED=$((FAILED + 1))
    FAILED_LIST+=("docker_real: make bench-up a échoué (voir $docker_log)")
    printf "\r\033[K${RED}  ❌ FAIL${RESET} | %-48s | %s (Docker démarré ?)\n" "docker_real (bench-up)" "$(format_duration "$step_dur")"
  fi

  CURRENT_STEP=$((CURRENT_STEP + 1))
  draw_progress "$CURRENT_STEP" "$TOTAL_STEPS" "En cours..."
fi

# ------------------------------------------------------------------------------
# 2. SUITES HANDLERS (34 PACKAGES SÉQUENTIELS — NUMAN_REAL_BENCH=1 SUR DOCKER)
# ------------------------------------------------------------------------------
if [ "$RUN_HANDLERS" -eq 1 ]; then
  for pkg in "${HANDLER_PKGS[@]}"; do
    short_name="${pkg#./internal/api/handlers/}"
    short_name="${short_name%/test}"
    safe_name="${short_name//\//_}"
    pkg_log="$LOG_DIR/${safe_name}.log"

    draw_progress "$CURRENT_STEP" "$TOTAL_STEPS" "$short_name (Docker)"
    step_start=$(date +%s)

    : >"$pkg_log"
    if ! reset_bench_datastores "$pkg_log"; then
      step_dur=$(( $(date +%s) - step_start ))
      FAILED=$((FAILED + 1))
      FAILED_LIST+=("$short_name: reset Redis/Mongo/Postgres échoué (voir $pkg_log)")
      printf "\r\033[K${RED}  ❌ FAIL${RESET} | %-48s | %s (reset DB échoué: %s)\n" "$short_name" "$(format_duration "$step_dur")" "$pkg_log"
    elif (cd "$SERVER_DIR" && NUMAN_REAL_BENCH=1 NUMAN_BENCH_TIME="$BENCH_TIME" GOWORK=off go test -p 1 -timeout 20m -run TestRunAllBenchmarks "$pkg" >>"$pkg_log" 2>&1); then
      step_dur=$(( $(date +%s) - step_start ))
      PASSED=$((PASSED + 1))
      printf "\r\033[K${GREEN}  ✅ PASS${RESET} | %-48s | %s\n" "$short_name" "$(format_duration "$step_dur")"
    else
      step_dur=$(( $(date +%s) - step_start ))
      FAILED=$((FAILED + 1))
      FAILED_LIST+=("$short_name (voir $pkg_log)")
      printf "\r\033[K${RED}  ❌ FAIL${RESET} | %-48s | %s (log: %s)\n" "$short_name" "$(format_duration "$step_dur")" "$pkg_log"
    fi

    CURRENT_STEP=$((CURRENT_STEP + 1))
    draw_progress "$CURRENT_STEP" "$TOTAL_STEPS" "En cours..."
  done
fi

draw_progress "$TOTAL_STEPS" "$TOTAL_STEPS" "Terminé !"
echo ""
echo ""
if [ "$RUN_HANDLERS" -eq 1 ]; then
  update_benchmark_ranking "$ONLY_FILTER"
fi
TOTAL_ELAPSED=$(( $(date +%s) - START_TS ))
echo -e "${BOLD}==============================================================================${RESET}"
echo -e "${BOLD}  📊 RÉSUMÉ FINAL — $(format_duration "$TOTAL_ELAPSED")${RESET}"
echo -e "  ${GREEN}PASS : $PASSED / $TOTAL_STEPS${RESET} | ${RED}FAIL : $FAILED / $TOTAL_STEPS${RESET}"
if [ "${#FAILED_LIST[@]}" -gt 0 ]; then
  echo -e "  ${YELLOW}Packages en échec :${RESET}"
  for item in "${FAILED_LIST[@]}"; do
    echo -e "    - $item"
  done
  echo -e "${BOLD}==============================================================================${RESET}"
  exit 1
fi
echo -e "${BOLD}==============================================================================${RESET}"
