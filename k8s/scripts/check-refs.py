#!/usr/bin/env python3
"""Cross-reference checker for the rendered manifests.

Usage: kustomize build . | python3 scripts/check-refs.py 01-config/secret-templates.yaml

Verifies what schema validation cannot: every Secret/ConfigMap key referenced by a pod exists, Services select real
pods and ports, Ingress backends exist, ServiceAccounts/HPA targets/PDB selectors resolve, and every
numan.io/uses-* pod label is matched by the NetworkPolicies; the declared workloads fit the ResourceQuota; the Redis
container memory limit covers maxmemory. It proves manifests are CONSISTENT, not that they RUN.
"""
import os
import re
import sys
import yaml

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from envtool import parse_quantity


def pod_template(doc):
    kind = doc["kind"]
    if kind in ("Deployment", "StatefulSet"):
        return doc["spec"]["template"]
    if kind == "CronJob":
        return doc["spec"]["jobTemplate"]["spec"]["template"]
    if kind == "Job":
        return doc["spec"]["template"]
    return None


def ports_of(template):
    out = {}
    for container in template["spec"]["containers"]:
        for port in container.get("ports", []):
            out[port.get("name")] = port["containerPort"]
            out[port["containerPort"]] = port["containerPort"]
    return out


def match(selector, labels):
    return all(labels.get(key) == val for key, val in selector.items())


def qty(val):
    return parse_quantity(str(val))


def pod_effective(pod_spec, key):
    """Pod effective request/limit: max(sum(containers), max(init containers))."""
    def one(item):
        return item.get("resources", {}).get(key, {}) or {}

    tot = {"cpu": 0, "memory": 0}
    for cont in pod_spec["containers"]:
        res = one(cont)
        for resource_name in tot:
            if resource_name in res:
                tot[resource_name] += qty(res[resource_name])
    for cont in pod_spec.get("initContainers", []):
        res = one(cont)
        for resource_name in tot:
            if resource_name in res:
                tot[resource_name] = max(tot[resource_name], qty(res[resource_name]))
    return tot


def _parse_pg_mem_bytes(val):
    m_pg = re.match(r"^(\d+)(kB|MB|GB|TB)$", val or "")
    if not m_pg:
        return None
    return int(m_pg.group(1)) * {"kB": 1024, "MB": 1024**2, "GB": 1024**3, "TB": 1024**4}[m_pg.group(2)]


def referenced_secrets(pod_spec):
    out = set()
    for container in pod_spec.get("containers", []) + pod_spec.get("initContainers", []):
        for env_var in container.get("env", []):
            ref = env_var.get("valueFrom", {}).get("secretKeyRef", {}).get("name")
            if ref:
                out.add(ref)
        for env_from in container.get("envFrom", []):
            ref = env_from.get("secretRef", {}).get("name")
            if ref:
                out.add(ref)
    for vol in pod_spec.get("volumes", []):
        if "secret" in vol and vol["secret"].get("secretName"):
            out.add(vol["secret"]["secretName"])
    return out


def main():
    rendered = [d for d in yaml.safe_load_all(sys.stdin) if d]
    secrets = {}
    with open(sys.argv[1], encoding="utf-8") as fh:
        for d in yaml.safe_load_all(fh):
            if d and d["kind"] == "Secret":
                secrets[d["metadata"]["name"]] = set(d.get("stringData", {}) or {}) | set(d.get("data", {}) or {})

    by_kind = {}
    for d in rendered:
        by_kind.setdefault(d["kind"], {})[d["metadata"]["name"]] = d
    cms = {n: set(d.get("data", {}) or {}) for n, d in by_kind.get("ConfigMap", {}).items()}
    sas = set(by_kind.get("ServiceAccount", {}))
    errors = []

    workloads = {}
    for d in rendered:
        t = pod_template(d)
        if not t:
            continue
        name = f'{d["kind"]}/{d["metadata"]["name"]}'
        workloads[name] = t
        spec = t["spec"]
        if spec.get("serviceAccountName") not in sas:
            errors.append(f"{name}: serviceAccount {spec.get('serviceAccountName')!r} missing")
        for c in spec.get("containers", []) + spec.get("initContainers", []):
            if "resources" not in c or "limits" not in c["resources"] or "requests" not in c["resources"]:
                errors.append(f"{name}/{c['name']}: requests+limits required")
            for e in c.get("env", []):
                vf = e.get("valueFrom", {})
                if "secretKeyRef" in vf:
                    r = vf["secretKeyRef"]
                    if r["name"] not in secrets:
                        errors.append(f"{name}: secret {r['name']} not in templates")
                    elif r["key"] not in secrets[r["name"]]:
                        errors.append(f"{name}: key {r['key']} missing in secret {r['name']}")
                if "configMapKeyRef" in vf:
                    r = vf["configMapKeyRef"]
                    if r["name"] not in cms:
                        errors.append(f"{name}: configmap {r['name']} missing")
                    elif r["key"] not in cms[r["name"]]:
                        errors.append(f"{name}: key {r['key']} missing in configmap {r['name']}")
            for ef in c.get("envFrom", []):
                n = ef.get("configMapRef", {}).get("name")
                if n and n not in cms:
                    errors.append(f"{name}: envFrom configmap {n} missing")
        for v in spec.get("volumes", []):
            if "configMap" in v and v["configMap"]["name"] not in cms:
                errors.append(f"{name}: volume configmap {v['configMap']['name']} missing")

    svc_ports = {}
    for n, s in by_kind.get("Service", {}).items():
        sel = s["spec"].get("selector") or {}
        targets = [(w, t) for w, t in workloads.items() if not w.startswith(("CronJob", "Job")) and match(sel, t["metadata"]["labels"])]
        if not targets:
            errors.append(f"Service {n}: selector matches no workload")
            continue
        for p in s["spec"].get("ports", []):
            tp = p.get("targetPort", p["port"])
            for w, t in targets:
                if tp not in ports_of(t):
                    errors.append(f"Service {n}: targetPort {tp} not declared by {w}")
        svc_ports[n] = {p["port"] for p in s["spec"].get("ports", [])}

    for n, ing in by_kind.get("Ingress", {}).items():
        for r in ing["spec"].get("rules", []):
            for p in r["http"]["paths"]:
                sv = p["backend"]["service"]
                if sv["name"] not in svc_ports or sv["port"]["number"] not in svc_ports[sv["name"]]:
                    errors.append(f"Ingress {n}: backend {sv['name']}:{sv['port']['number']} not a Service port")
        mw = ing["metadata"].get("annotations", {}).get("traefik.ingress.kubernetes.io/router.middlewares", "")
        for m in filter(None, mw.split(",")):
            mname = m.split("@")[0].removeprefix("numan-")
            if mname not in by_kind.get("Middleware", {}):
                errors.append(f"Ingress {n}: middleware {m} not defined")

    for n, h in by_kind.get("HorizontalPodAutoscaler", {}).items():
        ref = h["spec"]["scaleTargetRef"]
        if ref["name"] not in by_kind.get(ref["kind"], {}):
            errors.append(f"HPA {n}: target {ref['kind']}/{ref['name']} missing")

    for n, p in by_kind.get("PodDisruptionBudget", {}).items():
        sel = p["spec"]["selector"]["matchLabels"]
        if not any(match(sel, t["metadata"]["labels"]) for t in workloads.values()):
            errors.append(f"PDB {n}: selector matches nothing")

    # NetworkPolicy coverage: every uses-* label must have an allow-ingress + allow-egress policy
    netpols = by_kind.get("NetworkPolicy", {})
    used = set()
    for w, t in workloads.items():
        for k, v in t["metadata"]["labels"].items():
            if k.startswith("numan.io/uses-") and v == "true":
                used.add(k.removeprefix("numan.io/uses-"))
    for u in used:
        for pol in (f"allow-ingress-to-{u}", f"allow-egress-to-{u}"):
            if pol not in netpols:
                errors.append(f"label uses-{u} has no NetworkPolicy {pol}")
    for w, t in workloads.items():
        if t["metadata"]["labels"].get("numan.io/egress-internet") == "true" and "allow-egress-internet-https" not in netpols:
            errors.append(f"{w}: egress-internet label without policy")
        if t["metadata"]["labels"].get("numan.io/egress-psp-https") == "true":
            if "allow-egress-psp-https" not in netpols:
                errors.append(f"{w}: egress-psp-https label without allow-egress-psp-https policy")
            if w != "Deployment/payment":
                errors.append(f"{w}: only Deployment/payment may declare numan.io/egress-psp-https=true")

    # pod anti-pattern guards
    for d in rendered:
        if d["kind"] == "ConfigMap" and d["metadata"]["name"] in ("numan-config", "numan-watermark-config", "numan-payment-config"):
            if d["metadata"]["name"] == "numan-config" and d["data"].get("CLEAN_DB_ON_STARTUP") != "false":
                errors.append("CLEAN_DB_ON_STARTUP must be 'false'")
            for k in d["data"]:
                if any(x in k for x in ("PASSWORD", "SECRET", "TOKEN", "_KEY")):
                    errors.append(f"{d['metadata']['name']} contains secret-looking key {k}")

    # ---- semantic checks on the rendered values ----------------------------------------------------------------------
    quota = next(iter(by_kind.get("ResourceQuota", {}).values()), None)
    hpa_max = {(h["spec"]["scaleTargetRef"]["kind"], h["spec"]["scaleTargetRef"]["name"]): h["spec"]["maxReplicas"] for h in by_kind.get("HorizontalPodAutoscaler", {}).values()}
    if quota:
        hard = quota["spec"]["hard"]
        for label, repl in (("initial replicas", lambda doc: doc["spec"].get("replicas", 1)), ("HPA maximum", lambda doc: hpa_max.get((doc["kind"], doc["metadata"]["name"]), doc["spec"].get("replicas", 1)))):
            sums = {"requests.cpu": 0, "requests.memory": 0, "limits.cpu": 0, "limits.memory": 0}
            pods = 0
            for d in rendered:
                if d["kind"] in ("Deployment", "StatefulSet"):
                    n = int(repl(d))
                    spec = d["spec"]["template"]["spec"]
                    pods += n
                    rq, lm = pod_effective(spec, "requests"), pod_effective(spec, "limits")
                    sums["requests.cpu"] += n * rq["cpu"]
                    sums["requests.memory"] += n * rq["memory"]
                    sums["limits.cpu"] += n * lm["cpu"]
                    sums["limits.memory"] += n * lm["memory"]
            for k, used_val in sums.items():
                if k in hard and used_val > qty(hard[k]):
                    msg = f"ResourceQuota {k}={hard[k]} is smaller than the declared workloads at {label} ({float(used_val):.3g})"
                    if label == "initial replicas":
                        errors.append(msg)
                    else:
                        print("WARNING: " + msg + " - the HPA could not reach its maximum")
            if "pods" in hard and pods > int(hard["pods"]):
                msg = f"ResourceQuota pods={hard['pods']} is smaller than the declared pods at {label} ({pods})"
                if label == "initial replicas":
                    errors.append(msg)
                else:
                    print("WARNING: " + msg)
        # StatefulSet volumes vs storage quota
        st = 0
        for d in rendered:
            if d["kind"] == "StatefulSet":
                for t in d["spec"].get("volumeClaimTemplates", []):
                    st += qty(t["spec"]["resources"]["requests"]["storage"]) * int(d["spec"].get("replicas", 1) or 0 or 1)
        if "requests.storage" in hard and st > qty(hard["requests.storage"]):
            errors.append("ResourceQuota requests.storage is smaller than the StatefulSet volumes")

    # Redis: container memory limit must cover maxmemory (AOF rewrite needs additional headroom)
    cm = by_kind.get("ConfigMap", {}).get("numan-config")
    rd = by_kind.get("StatefulSet", {}).get("redis")
    if cm and rd:
        m = re.match(r"^(\d+)(k|kb|m|mb|g|gb)?$", cm["data"].get("REDIS_MAXMEMORY", "").lower())
        if m:
            mult = {None: 1, "k": 1000, "kb": 1024, "m": 1000**2, "mb": 1024**2, "g": 1000**3, "gb": 1024**3}[m.group(2)]
            maxmem = int(m.group(1)) * mult
            lim = qty(rd["spec"]["template"]["spec"]["containers"][0]["resources"]["limits"]["memory"])
            if lim < maxmem:
                errors.append(f"Redis memory limit ({float(lim)/2**20:.0f}Mi) is below REDIS_MAXMEMORY ({cm['data']['REDIS_MAXMEMORY']}): the container would be OOM-killed")
            elif lim < maxmem * 1.05:
                print("WARNING: Redis memory limit leaves <5% headroom above maxmemory; AOF rewrite (fork + copy-on-write) can exceed it")

    # PostgreSQL: shared_buffers must fit inside container memory limit (both standalone StatefulSet & CNPG Cluster)
    pg_sts = by_kind.get("StatefulSet", {}).get("postgres")
    if pg_sts:
        pg_c = pg_sts["spec"]["template"]["spec"]["containers"][0]
        pg_lim = qty(pg_c["resources"]["limits"]["memory"])
        for arg in pg_c.get("args", []):
            if isinstance(arg, str) and arg.startswith("shared_buffers="):
                sb_raw = arg.split("=", 1)[1]
                sb_bytes = _parse_pg_mem_bytes(sb_raw)
                if sb_bytes is not None:
                    if pg_lim <= sb_bytes:
                        errors.append(f"PostgreSQL memory limit ({float(pg_lim)/2**20:.0f}Mi) must exceed shared_buffers ({sb_raw})")
                    elif sb_bytes > pg_lim * 0.50:
                        print(f"WARNING: PostgreSQL shared_buffers ({sb_raw}) exceeds 50% of container memory limit ({float(pg_lim)/2**20:.0f}Mi); ~25% is recommended")

    pg_cnpg = by_kind.get("Cluster", {}).get("postgres-ha")
    if pg_cnpg:
        sb_raw = pg_cnpg.get("spec", {}).get("postgresql", {}).get("parameters", {}).get("shared_buffers")
        pg_lim_str = pg_cnpg.get("spec", {}).get("resources", {}).get("limits", {}).get("memory")
        if sb_raw and pg_lim_str:
            sb_bytes = _parse_pg_mem_bytes(sb_raw)
            pg_lim = qty(pg_lim_str)
            if sb_bytes is not None:
                if pg_lim <= sb_bytes:
                    errors.append(f"CNPG PostgreSQL memory limit ({float(pg_lim)/2**20:.0f}Mi) must exceed shared_buffers ({sb_raw})")
                elif sb_bytes > pg_lim * 0.50:
                    print(f"WARNING: CNPG PostgreSQL shared_buffers ({sb_raw}) exceeds 50% of container memory limit ({float(pg_lim)/2**20:.0f}Mi)")

    # MongoDB: wiredTigerCacheSizeGB must fit inside container memory limit
    mg_sts = by_kind.get("StatefulSet", {}).get("mongo")
    if mg_sts:
        mg_c = mg_sts["spec"]["template"]["spec"]["containers"][0]
        mg_lim = qty(mg_c["resources"]["limits"]["memory"])
        mg_args_text = " ".join(str(a) for a in mg_c.get("args", []))
        m_wt = re.search(r"--wiredTigerCacheSizeGB\s+\"?([0-9]+(?:\.[0-9]+)?)\"?", mg_args_text)
        if m_wt:
            wt_bytes = float(m_wt.group(1)) * (1024**3)
            if mg_lim <= wt_bytes:
                errors.append(f"MongoDB memory limit ({float(mg_lim)/2**20:.0f}Mi) must exceed wiredTigerCacheSizeGB ({m_wt.group(1)}GB)")
            elif wt_bytes > mg_lim * 0.75:
                print(f"WARNING: MongoDB wiredTigerCacheSizeGB ({m_wt.group(1)}GB) exceeds 75% of container memory limit ({float(mg_lim)/2**20:.0f}Mi)")

    # no leftover gateway objects
    for kind, items in by_kind.items():
        for n in items:
            if "gateway" in n:
                errors.append(f"{kind}/{n}: obsolete gateway object still rendered")

    # ---- Watermark & Payment isolation, worker/payment-ingest locality & no public Ingress exposure checks ----
    # 1. No Ingress or IngressRoute may target worker-ingest*, payment-ingest*, port 8081, or /internal/payment.
    for n, ing in by_kind.get("Ingress", {}).items():
        for r in ing["spec"].get("rules", []):
            for p in r["http"]["paths"]:
                sv = p["backend"]["service"]
                path_val = p.get("path", "")
                if sv["name"].startswith(("worker-ingest", "payment-ingest")) or sv["port"].get("number") == 8081:
                    errors.append(f"Ingress {n}: internal ingest service ({sv['name']}:8081) must NEVER be exposed via public Ingress")
                if "/internal/payment" in path_val or path_val.startswith("/internal"):
                    errors.append(f"Ingress {n}: internal path {path_val!r} must NEVER be exposed via public Ingress")
    for n, ir in by_kind.get("IngressRoute", {}).items():
        for r in ir["spec"].get("routes", []):
            match_expr = str(r.get("match", ""))
            if "/internal/payment" in match_expr or "/internal/" in match_expr:
                errors.append(f"IngressRoute {n}: internal path in match {match_expr!r} must NEVER be exposed via public Traefik IngressRoute")
            for sv in r.get("services", []):
                if str(sv.get("name", "")).startswith(("worker-ingest", "payment-ingest")) or sv.get("port") == 8081:
                    errors.append(f"IngressRoute {n}: internal ingest service ({sv.get('name')}:8081) must NEVER be exposed via public Traefik IngressRoute")

    # 2. Service/worker-ingest* and Service/payment-ingest* must select at least one active workload (replicas >= 1) and pin numan.io/datacenter.
    replicas_by_workload = {
        f'{d["kind"]}/{d["metadata"]["name"]}': int(d["spec"].get("replicas", 1))
        for d in rendered
        if d["kind"] in ("Deployment", "StatefulSet")
    }
    for n, s in by_kind.get("Service", {}).items():
        if n in ("worker-ingest", "payment-ingest") or n.startswith(("worker-ingest-", "payment-ingest-")):
            sel = s["spec"].get("selector") or {}
            if "numan.io/datacenter" not in sel:
                errors.append(f"Service {n}: selector must pin numan.io/datacenter to prevent cross-DC routing")
            if sel.get("numan.io/worker-ingest-capable") != "true":
                errors.append(f"Service {n}: selector must require numan.io/worker-ingest-capable=true")
            matched = [w for w, t in workloads.items() if not w.startswith(("CronJob", "Job")) and match(sel, t["metadata"]["labels"])]
            active = [w for w in matched if replicas_by_workload.get(w, 0) >= 1]
            if not active:
                errors.append(f"Service {n}: matches no active worker-capable workload with replicas >= 1 (matched={matched})")

    # 3. Deployment/watermark secret & ConfigMap least-privilege isolation.
    wm_dep = by_kind.get("Deployment", {}).get("watermark")
    if wm_dep:
        wm_forbidden_secrets = {
            "numan-app-secrets",
            "numan-watermark-signing-secrets",
            "numan-payment-psp-secrets",
            "numan-payment-cmd-hmac-secrets",
            "numan-payment-ingest-hmac-secrets",
            "numan-payment-iban-secrets",
            "postgres-credentials",
            "postgres-cnpg-credentials",
            "mongo-credentials",
            "mongo-app-credentials",
            "mongo-keyfile",
            "redis-credentials",
            "compliance-vault-secrets",
            "minio-hot-root",
            "minio-hot-users",
            "minio-cold-root",
            "minio-cold-users",
            "minio-legal-vault-root",
            "minio-legal-vault-users",
            "minio-billing-vault-root",
            "minio-billing-vault-users",
            "backup-credentials",
        }
        wm_forbidden_env = {"JWT_SECRET", "HMAC_SECRET", "DB_DSN", "POSTGRES_PASSWORD", "MONGO_APP_PASSWORD", "REDIS_PASSWORD", "WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY"}
        wm_spec = wm_dep["spec"]["template"]["spec"]
        for c in wm_spec.get("containers", []):
            for ef in c.get("envFrom", []):
                cm_name = ef.get("configMapRef", {}).get("name")
                if cm_name in ("numan-config", "numan-payment-config"):
                    errors.append(f"Deployment/watermark must NOT mount ConfigMap {cm_name} (use numan-watermark-config)")
            for e in c.get("env", []):
                if e.get("name") in wm_forbidden_env:
                    errors.append(f"Deployment/watermark exposes forbidden env var {e.get('name')}")
        for sec_ref in sorted(referenced_secrets(wm_spec) & wm_forbidden_secrets):
            errors.append(f"Deployment/watermark mounts forbidden secret {sec_ref}")
        wm_labels = wm_dep["spec"]["template"]["metadata"]["labels"]
        for forbidden_lbl in (
            "numan.io/uses-postgres",
            "numan.io/uses-mongo",
            "numan.io/uses-redis",
            "numan.io/uses-minio-cold",
            "numan.io/uses-minio-legal-vault",
            "numan.io/uses-minio-billing-vault",
            "numan.io/uses-payment",
            "numan.io/uses-payment-ingest",
            "numan.io/egress-psp-https",
            "numan.io/egress-internet",
            "numan.io/uses-smtp",
        ):
            if wm_labels.get(forbidden_lbl) == "true":
                errors.append(f"Deployment/watermark must NOT declare forbidden network label {forbidden_lbl}")

    # 4. Deployment/payment strict isolation (PSP credentials & IBAN pepper ONLY; zero DB/Redis/MinIO/JWT/SMTP access).
    pay_dep = by_kind.get("Deployment", {}).get("payment")
    if pay_dep:
        pay_forbidden_secrets = {
            "numan-app-secrets",
            "numan-watermark-signing-secrets",
            "numan-watermark-verify-secrets",
            "numan-watermark-ingest-secrets",
            "postgres-credentials",
            "postgres-cnpg-credentials",
            "mongo-credentials",
            "mongo-app-credentials",
            "mongo-keyfile",
            "redis-credentials",
            "compliance-vault-secrets",
            "minio-hot-root",
            "minio-hot-users",
            "minio-hot-watermark-ro",
            "minio-cold-root",
            "minio-cold-users",
            "minio-legal-vault-root",
            "minio-legal-vault-users",
            "minio-billing-vault-root",
            "minio-billing-vault-users",
            "backup-credentials",
        }
        pay_forbidden_env = {
            "JWT_SECRET",
            "HMAC_SECRET",
            "DB_DSN",
            "POSTGRES_PASSWORD",
            "MONGO_APP_PASSWORD",
            "REDIS_PASSWORD",
            "SMTP_PASSWORD",
            "S3_SECRET_KEY",
            "MINIO_COLD_SECRET_KEY",
            "MINIO_LEGAL_VAULT_SECRET_KEY",
            "MINIO_BILLING_VAULT_SECRET_KEY",
            "COMPLIANCE_VAULT_ENCRYPTION_KEY",
            "WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY",
        }
        pay_spec = pay_dep["spec"]["template"]["spec"]
        for c in pay_spec.get("containers", []):
            for ef in c.get("envFrom", []):
                cm_name = ef.get("configMapRef", {}).get("name")
                if cm_name in ("numan-config", "numan-watermark-config"):
                    errors.append(f"Deployment/payment must NOT mount ConfigMap {cm_name} (use numan-payment-config)")
            for e in c.get("env", []):
                if e.get("name") in pay_forbidden_env:
                    errors.append(f"Deployment/payment exposes forbidden env var {e.get('name')}")
                cm_ref = e.get("valueFrom", {}).get("configMapKeyRef", {}).get("name")
                if cm_ref in ("numan-config", "numan-watermark-config"):
                    errors.append(f"Deployment/payment must NOT reference ConfigMap {cm_ref}")
        for sec_ref in sorted(referenced_secrets(pay_spec) & pay_forbidden_secrets):
            errors.append(f"Deployment/payment mounts forbidden secret {sec_ref}")
        pay_labels = pay_dep["spec"]["template"]["metadata"]["labels"]
        for forbidden_lbl in (
            "numan.io/uses-postgres",
            "numan.io/uses-mongo",
            "numan.io/uses-redis",
            "numan.io/uses-minio-hot",
            "numan.io/uses-minio-cold",
            "numan.io/uses-minio-legal-vault",
            "numan.io/uses-minio-billing-vault",
            "numan.io/uses-smtp",
            "numan.io/uses-worker-ingest",
            "numan.io/egress-internet",
        ):
            if pay_labels.get(forbidden_lbl) == "true":
                errors.append(f"Deployment/payment must NOT declare forbidden network label {forbidden_lbl}")

    # 5. Server workloads (api, worker, websocket, scheduler) must NEVER mount PSP or IBAN secrets.
    server_forbidden_payment_secrets = {"numan-payment-psp-secrets", "numan-payment-iban-secrets"}
    for srv_workload in ("StatefulSet/api", "StatefulSet/worker", "StatefulSet/websocket", "Deployment/scheduler"):
        tpl = workloads.get(srv_workload)
        if not tpl:
            continue
        for sec_ref in sorted(referenced_secrets(tpl["spec"]) & server_forbidden_payment_secrets):
            errors.append(f"{srv_workload} must NEVER mount isolated payment secret {sec_ref}")

    print(f"checked {len(rendered)} objects, {len(workloads)} pod templates, {len(secrets)} secret templates")
    if errors:
        print("\n".join("ERROR: " + e for e in errors))
        sys.exit(1)
    print("OK: references consistent")


if __name__ == "__main__":
    main()
