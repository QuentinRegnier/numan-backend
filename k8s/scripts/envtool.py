#!/usr/bin/env python3
"""envtool - the deployment-variable engine behind `make render` (Python 3.9+, standard library only,
except `inventory`/`lint` which use PyYAML when present).

Sub-commands
  lint                      template <-> sources consistency (T == E), syntax rules, collisions, secret-name rule
  check-env FILE [--strict-deploy]
                            parse + validate an environment file (types, ranges, cross-field rules)
  emit FILE                 NUL-separated NAME=VALUE of every template-scope variable (defaults applied)
  allowlist                 the envsubst allowlist: '${A} ${B} ...' for template-scope variables
  sources                   the exact list of template files the renderer processes (one per line)
  resolved FILE             sorted dotenv of ALL resolved variables (audit copy; contains no secrets by construction)
  inventory                 markdown variable -> file/resource/field inventory generated from the real sources

Exit codes: 0 ok | 1 validation/lint failure | 2 usage or environment error.

Nothing here evaluates shell code. Values are data: they are validated against a strict character set and are never
re-expanded.
"""
import ipaddress, os, re, sys
from fractions import Fraction

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
TEMPLATE = os.path.join(ROOT, "infrastructure.env.template")
SENTINEL = "__REQUIRED__"
GUARD = "__TEMPLATE_NOT_RENDERED__"
NAME_RE = re.compile(r"^[A-Z][A-Z0-9_]*$")
TOKEN_RE = re.compile(r"\$\{([^}]*)\}")           # any brace expansion
PURE_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
ANNOTATIONS = {"purpose", "type", "required", "scope", "env-specific", "constraints", "depends", "change-impact", "allow-empty"}
MANDATORY_ANN = ("purpose", "type", "required", "scope", "env-specific", "change-impact")
SECRET_NAME_RE = re.compile(r"(PASSWORD|SECRET|TOKEN|CREDENTIAL|PRIVATE|(^|_)KEY($|_))")
PLACEHOLDER_HOST_RE = re.compile(r"(^|\.)(example\.(com|org|net)|example|invalid|test|localhost|local)$")

# files that are rendered (templates) - everything else is never substituted
EXCLUDE_DIRS = {"build", "docs", "scripts", ".git"}
EXCLUDE_FILES = {"secret-templates.yaml"}


# ----------------------------------------------------------------------------------------- quantities
_SUFFIX = {"": Fraction(1), "n": Fraction(1, 10**9), "u": Fraction(1, 10**6), "m": Fraction(1, 1000),
           "k": Fraction(10**3), "M": Fraction(10**6), "G": Fraction(10**9), "T": Fraction(10**12),
           "P": Fraction(10**15), "E": Fraction(10**18), "Ki": Fraction(2**10), "Mi": Fraction(2**20),
           "Gi": Fraction(2**30), "Ti": Fraction(2**40), "Pi": Fraction(2**50), "Ei": Fraction(2**60)}
_QTY_RE = re.compile(r"^([0-9]+(?:\.[0-9]+)?|\.[0-9]+)(?:([eE][+-]?[0-9]+)|(Ki|Mi|Gi|Ti|Pi|Ei|n|u|m|k|M|G|T|P|E)?)$")


def parse_quantity(s):
    """Kubernetes resource.Quantity (positive) -> Fraction, or raise ValueError."""
    m = _QTY_RE.match(s or "")
    if not m:
        raise ValueError(f"not a valid Kubernetes quantity: {s!r}")
    num = Fraction(m.group(1))
    if m.group(2):
        return num * Fraction(10) ** int(m.group(2)[1:])
    return num * _SUFFIX[m.group(3) or ""]


# ----------------------------------------------------------------------------------------- type checks
def _hostname(v):
    if len(v) > 253 or "." not in v or v != v.lower():
        return "must be a lowercase DNS name with at least one dot (<=253 chars)"
    for lab in v.split("."):
        if not re.match(r"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$", lab):
            return f"invalid DNS label {lab!r}"
    if re.match(r"^[0-9.]+$", v):
        return "IP addresses are not accepted"
    return None


def _email(v):
    if not re.match(r"^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$", v) or len(v) > 254:
        return "not a valid e-mail address"
    return None


def _registry(v):
    if not re.match(r"^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)*$", v):
        return "expected host[:port][/path], lowercase, no scheme, no trailing slash"
    return None


def _tag(v):
    if not re.match(r"^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$", v):
        return "not a valid image tag"
    if v.lower() == "latest":
        return "'latest' is a mutable tag and is rejected"
    return None


def _imageref(v):
    m = re.match(r"^([a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?/)?([a-z0-9]+([._-][a-z0-9]+)*/)*[a-z0-9]+([._-][a-z0-9]+)*"
                 r"(:([A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(@sha256:[a-f0-9]{64})?$", v)
    if not m:
        return "not a valid image reference"
    if not m.group(8) and not m.group(9):
        return "image reference must carry a tag or a sha256 digest"
    if m.group(8) and m.group(8).lower() == "latest" and not m.group(9):
        return "'latest' is a mutable tag and is rejected"
    return None


def _cron(v):
    f = v.split(" ")
    if len(f) != 5:
        return "expected 5 space-separated fields"
    rng = [(0, 59), (0, 23), (1, 31), (1, 12), (0, 7)]
    for part, (lo, hi) in zip(f, rng):
        for item in part.split(","):
            m = re.match(r"^(\*|(\d+)(-(\d+))?)(/(\d+))?$", item)
            if not m:
                return f"invalid cron field {part!r}"
            for g in (m.group(2), m.group(4)):
                if g is not None and not (lo <= int(g) <= hi):
                    return f"cron value {g} outside {lo}-{hi}"
            if m.group(6) is not None and int(m.group(6)) == 0:
                return "cron step must be > 0"
    return None


def _timezone(v):
    if v == "Local" or not re.match(r"^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$", v):
        return "not an IANA time-zone name ('Local' is not allowed)"
    try:
        import zoneinfo
        try:
            zoneinfo.ZoneInfo(v)
        except zoneinfo.ZoneInfoNotFoundError:
            return "unknown to this machine's tz database (the cluster's database may differ: verify there too)"
        except Exception:
            pass
    except ImportError:
        zoneinfo = None
    if zoneinfo is None:
        return None
    return None


def _cidr(v):
    if "/" not in v:
        return "must be an IPv4 or IPv6 CIDR (e.g. 10.8.0.0/24)"
    try:
        ipaddress.ip_network(v, strict=False)
    except ValueError:
        return "not a valid IPv4/IPv6 CIDR network"
    return None


def _host_list(v):
    entries = v.split(",")
    for entry in entries:
        if ":" not in entry:
            return f"invalid host:port entry {entry!r} (expected comma-separated host:port list)"
        host, port = entry.rsplit(":", 1)
        if not re.match(r"^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$", host):
            return f"invalid hostname {host!r} in host-list"
        if not re.match(r"^[1-9][0-9]{0,4}$", port) or not (1 <= int(port) <= 65535):
            return f"invalid port {port!r} in host-list (must be 1..65535)"
    return None


def _ratio(v):
    if not re.match(r"^(0(\.[0-9]{1,4})?|1(\.0{1,4})?)$", v):
        return "must be a decimal ratio between 0.01 and 1.00 (e.g. 0.30)"
    fv = float(v)
    if not (0.0 < fv <= 1.0):
        return "must be strictly > 0.0 and <= 1.0"
    return None


def _redis_memory(v):
    if not re.match(r"^[1-9][0-9]*(mb|gb|m|g|kb|k)$", v):
        return "must be a Redis maxmemory size (e.g. 512mb, 4gb, 16gb)"
    return None


def _pg_memory(v):
    if not re.match(r"^[1-9][0-9]*(kB|MB|GB|TB)$", v):
        return "must be a PostgreSQL memory size (e.g. 16MB, 256MB, 1GB, 16GB)"
    return None


def _mongo_cache_gb(v):
    if not re.match(r"^[0-9]+(\.[0-9]+)?$", v):
        return "must be a positive number in GB (e.g. 0.5, 2, 24)"
    val = float(v)
    if not (0.25 <= val <= 256.0):
        return "must be between 0.25 and 256 GB"
    return None


def _provider_list(v):
    allowed = {"gocardless", "mollie", "novalnet", "mock"}
    items = [p.strip() for p in v.split(",")]
    if not items or any(p == "" for p in items):
        return "must be a non-empty comma-separated list of payment providers"
    seen = set()
    for p in items:
        if p not in allowed:
            return f"unsupported payment provider {p!r} (allowed: {', '.join(sorted(allowed))})"
        if p in seen:
            return f"duplicate payment provider {p!r}"
        seen.add(p)
    return None


def check_type(t, v):
    """Return an error string or None."""
    if t.startswith("int:"):
        _, lo, hi = t.split(":")
        if not re.match(r"^(0|[1-9][0-9]*)$", v):
            return "must be a non-negative integer without sign or leading zeros"
        if not (int(lo) <= int(v) <= int(hi)):
            return f"must be between {lo} and {hi}"
        return None
    if t.startswith("enum:"):
        allowed = t[5:].split("|")
        return None if v in allowed else f"must be one of: {', '.join(allowed)}"
    if t == "int-or-empty":
        if v == "":
            return None
        return check_type("int:1:36500", v)
    if t == "retention-mode":
        return None if v in ("", "GOVERNANCE", "COMPLIANCE") else "must be empty, GOVERNANCE or COMPLIANCE"
    simple = {
        "identifier": lambda x: None if re.match(r"^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])$", x) else "lowercase letters, digits, '-' (2-32 chars)",
        "bucket": lambda x: None if re.match(r"^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$", x) and ".." not in x else "invalid S3 bucket name",
        "k8s-name": lambda x: None if re.match(r"^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$", x) else "not a valid Kubernetes resource name",
        "kube-context": lambda x: None if re.match(r"^[A-Za-z0-9_.:@/-]+$", x) else "unexpected characters in context name",
        "semver": lambda x: None if re.match(r"^[0-9]+\.[0-9]+\.[0-9]+$", x) else "expected MAJOR.MINOR.PATCH",
        "bool": lambda x: None if x in ("true", "false") else "must be exactly true or false",
        "cidr": _cidr, "host-list": _host_list, "ratio": _ratio, "redis-memory": _redis_memory,
        "pg-memory": _pg_memory, "mongo-cache-gb": _mongo_cache_gb,
        "provider-list": _provider_list,
        "hostname": _hostname, "email": _email, "image-registry": _registry, "image-tag": _tag,
        "image-ref": _imageref, "cron": _cron, "timezone": _timezone,
    }
    if t == "quantity":
        try:
            if parse_quantity(v) <= 0:
                return "must be greater than zero"
        except ValueError as e:
            return str(e)
        return None
    if t in simple:
        return simple[t](v)
    return f"unknown type {t!r} in template"


# ----------------------------------------------------------------------------------------- template parsing
class Var:
    def __init__(self, name, default, ann, section, line):
        self.name, self.default, self.ann, self.section, self.line = name, default, ann, section, line

    def __getitem__(self, k):
        return self.ann.get(k, "")


def parse_value(raw):
    v = raw.rstrip("\n")
    if len(v) >= 2 and v[0] == v[-1] and v[0] in "\"'":
        v = v[1:-1]
    return v


def parse_template(path=TEMPLATE):
    if not os.path.isfile(path):
        raise SystemExit(f"template not found: {path}")
    vars_, ann, section, errs = [], {}, "", []
    for i, line in enumerate(open(path, encoding="utf-8"), 1):
        s = line.rstrip("\n")
        if not s.strip():
            ann = {}
            continue
        m = re.match(r"^#\s*([a-z-]+):\s*(.*)$", s)
        if s.startswith("#"):
            hdr = re.match(r"^#\s+(\d+\. .*)$", s)
            if hdr:
                section = hdr.group(1)
            if m and m.group(1) in ANNOTATIONS:
                ann[m.group(1)] = m.group(2).strip()
            continue
        m = re.match(r"^([A-Za-z_][A-Za-z0-9_]*)=(.*)$", s)
        if not m:
            errs.append(f"{path}:{i}: not a NAME=value line: {s[:60]!r}")
            continue
        vars_.append(Var(m.group(1), parse_value(m.group(2)), ann, section, i))
        ann = {}
    return vars_, errs


def parse_envfile(path):
    """Strict dotenv parse. Returns (dict, errors)."""
    data, errs = {}, []
    try:
        lines = open(path, encoding="utf-8").read().split("\n")
    except OSError as e:
        raise SystemExit(f"cannot read env file: {e}")
    for i, line in enumerate(lines, 1):
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        m = re.match(r"^([A-Za-z_][A-Za-z0-9_]*)=(.*)$", line)
        if not m:
            errs.append(f"{path}:{i}: not a NAME=value line (no 'export', no spaces around '=')")
            continue
        n, v = m.group(1), parse_value(m.group(2))
        if n in data:
            errs.append(f"{path}:{i}: duplicate variable {n}")
        data[n] = v
    return data, errs


# ----------------------------------------------------------------------------------------- sources
def source_files():
    out = []
    for d, dirs, files in os.walk(ROOT):
        rel_dir = os.path.relpath(d, ROOT)
        dirs[:] = sorted(x for x in dirs if not (rel_dir == "." and x in EXCLUDE_DIRS) and x != "__pycache__")
        for f in sorted(files):
            if f.endswith((".yaml", ".yml")) and f not in EXCLUDE_FILES:
                out.append(os.path.relpath(os.path.join(d, f), ROOT))
    return sorted(out)


def scan_sources():
    """-> (tokens: {name: [(file,line)]}, bad: [(file,line,text)], bare: [(file,line,name)])"""
    tokens, bad, lines_by_file = {}, [], {}
    for rel in source_files():
        text = open(os.path.join(ROOT, rel), encoding="utf-8").read()
        lines_by_file[rel] = text.split("\n")
        for ln, line in enumerate(lines_by_file[rel], 1):
            for m in TOKEN_RE.finditer(line):
                inner = m.group(1)
                if PURE_RE.match(inner):
                    tokens.setdefault(inner, []).append((rel, ln))
                else:
                    bad.append((rel, ln, m.group(0)))
    return tokens, bad, lines_by_file


def runtime_names(lines_by_file):
    """Names that belong to the application/runtime layer: ConfigMap keys, container env names, Secret keys."""
    names = set()
    for rel, lines in lines_by_file.items():
        for line in lines:
            m = re.match(r"^\s+- name: ([A-Z][A-Z0-9_]*)\s*$", line)
            if m:
                names.add(m.group(1))
            m = re.match(r"^  ([A-Z][A-Z0-9_]*): ", line)       # ConfigMap data keys (2-space indented UPPER keys)
            if m:
                names.add(m.group(1))
    sec = os.path.join(ROOT, "01-config", "secret-templates.yaml")
    if os.path.isfile(sec):
        for line in open(sec, encoding="utf-8"):
            m = re.match(r"^  ([A-Z][A-Z0-9_]*): ", line)
            if m:
                names.add(m.group(1))
    return names


# ----------------------------------------------------------------------------------------- lint
def cmd_lint():
    errs = []
    vars_, perr = parse_template()
    errs += perr
    seen = {}
    for v in vars_:
        if not NAME_RE.match(v.name):
            errs.append(f"template:{v.line}: variable name {v.name!r} must match [A-Z][A-Z0-9_]*")
        if v.name in seen:
            errs.append(f"template:{v.line}: duplicate variable {v.name} (first at line {seen[v.name]})")
        seen[v.name] = v.line
        if SECRET_NAME_RE.search(v.name):
            errs.append(f"template:{v.line}: {v.name} looks like a secret; secrets never belong in this file")
        for k in MANDATORY_ANN:
            if not v[k]:
                errs.append(f"template:{v.line}: {v.name} lacks the '{k}' annotation")
        if v["scope"] not in ("template", "cli"):
            errs.append(f"template:{v.line}: {v.name} scope must be template|cli")
        if v["required"] not in ("yes", "no"):
            errs.append(f"template:{v.line}: {v.name} required must be yes|no")
        if re.search(r"[\"'`$\\#]", v.default) or any(ord(c) < 32 for c in v.default):
            errs.append(f"template:{v.line}: {v.name} default contains a forbidden character")
        if v["required"] == "yes" and v.default != SENTINEL:
            errs.append(f"template:{v.line}: {v.name} is required but its value is not {SENTINEL}")
        if v["required"] == "no":
            if v.default == SENTINEL:
                errs.append(f"template:{v.line}: {v.name} is optional but set to {SENTINEL}")
            elif v.default == "" and v["allow-empty"] != "yes":
                errs.append(f"template:{v.line}: {v.name} has an empty default without 'allow-empty: yes'")
            elif v.default != "" or v["allow-empty"] == "yes":
                e = check_type(v["type"], v.default)
                if e and not (v.default == "" and v["allow-empty"] == "yes"):
                    errs.append(f"template:{v.line}: default of {v.name} invalid: {e}")
    e_t = {v.name for v in vars_ if v["scope"] == "template"}
    e_c = {v.name for v in vars_ if v["scope"] == "cli"}

    tokens, bad, lines_by_file = scan_sources()
    for rel, ln, txt in bad:
        errs.append(f"{rel}:{ln}: {txt} is not a plain deployment variable. Brace form is reserved for deployment variables; "
                    "use $NAME for shell variables and $(NAME) for Kubernetes references")
    tokens_set = set(tokens)
    for n in sorted(tokens_set - e_t):
        loc = ", ".join(f"{f}:{l}" for f, l in tokens[n][:3])
        errs.append(f"T\\E: ${{{n}}} is used ({loc}) but not defined (as scope=template) in the template")
    for n in sorted(e_t - tokens_set):
        errs.append(f"E\\T: {n} is defined in the template but never used by any manifest")
    # CLI-scope variables must be consumed by the scripts/Makefile
    script_text = ""
    for base in ("scripts", ""):
        d = os.path.join(ROOT, base)
        for f in sorted(os.listdir(d)):
            p = os.path.join(d, f)
            if os.path.isfile(p) and (base == "scripts" or f == "Makefile"):
                try:
                    script_text += open(p, encoding="utf-8").read()
                except UnicodeDecodeError:
                    pass
    for n in sorted(e_c):
        if n not in script_text:
            errs.append(f"CLI variable {n} is not referenced by any script or the Makefile")
        if n in tokens_set:
            errs.append(f"CLI variable {n} must not be substituted into manifests")
    # collisions: bare $NAME of an allowlisted variable (envsubst would substitute it)
    for rel, lines in lines_by_file.items():
        for ln, line in enumerate(lines, 1):
            for m in re.finditer(r"\$([A-Za-z_][A-Za-z0-9_]*)", line):
                if m.group(1) in e_t:
                    errs.append(f"{rel}:{ln}: bare ${m.group(1)} collides with a deployment variable and would be substituted")
    for n in sorted(runtime_names(lines_by_file) & (e_t | e_c)):
        errs.append(f"name collision: {n} is both a deployment variable and a runtime (ConfigMap/env/Secret) name")
    # every template must itself be valid YAML (an unquoted placeholder inside a flow mapping, for example, is not)
    try:
        import yaml
    except ImportError:
        yaml = None
        print("note: PyYAML not installed - template YAML syntax check skipped", file=sys.stderr)
    if yaml is not None:
        for rel in source_files():
            try:
                list(yaml.safe_load_all(open(os.path.join(ROOT, rel), encoding="utf-8")))
            except yaml.YAMLError as e:
                errs.append(f"{rel}: template is not valid YAML before substitution: {str(e).splitlines()[0]} ({str(e).splitlines()[-1].strip()[:80]})")
    # template must not hold executable content on non-comment lines
    for i, line in enumerate(open(TEMPLATE, encoding="utf-8"), 1):
        if not line.startswith("#") and re.search(r"[`]|\$\(", line):
            errs.append(f"template:{i}: command substitution is not allowed")
    # guard marker must exist only in kustomization files
    for rel, lines in lines_by_file.items():
        for ln, line in enumerate(lines, 1):
            if GUARD in line and not rel.endswith("kustomization.yaml"):
                errs.append(f"{rel}:{ln}: guard marker outside a kustomization file")
    if errs:
        print("\n".join("LINT ERROR: " + e for e in errs))
        return 1
    print(f"lint OK: {len(e_t)} template-scope + {len(e_c)} cli-scope variables; T == E ({len(tokens_set)} variables used in {len(source_files())} source files)")
    return 0


# ----------------------------------------------------------------------------------------- env resolution
def resolve(path, strict=False):
    """-> (resolved dict, errors list, notes list)"""
    vars_, perr = parse_template()
    if perr:
        return {}, perr, []
    by = {v.name: v for v in vars_}
    data, errs = parse_envfile(path)
    notes = []
    for n in sorted(data):
        if n not in by:
            errs.append(f"unknown variable {n} (typo? not defined in infrastructure.env.template)")
    resolved, defaulted = {}, []
    for v in vars_:
        if v.name in data:
            val = data[v.name]
        else:
            val = v.default
            if val != SENTINEL:
                defaulted.append(v.name)
        resolved[v.name] = val
    for v in vars_:
        val = resolved[v.name]
        if val == SENTINEL or (val == "" and v["allow-empty"] != "yes" and v.name in data) or (val == "" and v["required"] == "yes"):
            errs.append(f"{v.name}: required value missing (still {SENTINEL if val == SENTINEL else 'empty'}); {v['purpose'][:90]}")
            continue
        if val == "" and v["allow-empty"] == "yes":
            continue
        if re.search(r"[\"'`$\\#]", val) or any(ord(c) < 32 for c in val) or val != val.strip() or (" " in val and v["type"] != "cron"):
            errs.append(f"{v.name}: value contains a forbidden character or whitespace (not allowed: $ ` \" ' \\ # control chars; spaces only in cron)")
            continue
        e = check_type(v["type"], val)
        if e:
            errs.append(f"{v.name}: {e} (got {val!r}; constraints: {v['constraints']})")
    if defaulted:
        notes.append(f"{len(defaulted)} variable(s) not set in the env file use the template default")
    if errs:
        return resolved, errs, notes
    r = resolved
    # ---- cross-field rules (only reached when every individual value is valid)
    def q(key):
        return parse_quantity(r[key])
    for n in sorted(r):
        if n.endswith("_CPU_REQUEST") or n.endswith("_MEMORY_REQUEST"):
            lim = n.replace("_REQUEST", "_LIMIT")
            if lim in r and q(n) > q(lim):
                errs.append(f"{n} ({r[n]}) must be <= {lim} ({r[lim]})")
        if n.endswith("_MIN_REPLICAS"):
            mx = n.replace("_MIN_", "_MAX_")
            if mx in r and int(r[n]) > int(r[mx]):
                errs.append(f"{n} ({r[n]}) must be <= {mx} ({r[mx]})")
            if int(r[n]) < 1:
                errs.append(f"{n} must be >= 1 (an HPA minimum of 0 is invalid)")
    if q("BACKUP_CPU_LIMIT") < parse_quantity("100m"):
        errs.append("BACKUP_CPU_LIMIT must be >= 100m (the fixed request)")
    if q("BACKUP_MEMORY_LIMIT") < parse_quantity("128Mi"):
        errs.append("BACKUP_MEMORY_LIMIT must be >= 128Mi (the fixed request)")
    for a, b in (("QUOTA_REQUESTS_CPU", "QUOTA_LIMITS_CPU"), ("QUOTA_REQUESTS_MEMORY", "QUOTA_LIMITS_MEMORY")):
        if q(a) > q(b):
            errs.append(f"{a} ({r[a]}) must be <= {b} ({r[b]})")
    pg_standalone = int(r["DB_POSTGRES_STANDALONE_REPLICAS"])
    pg_cnpg = int(r["DB_POSTGRES_INSTANCES"])
    pg_storage_count = pg_standalone if pg_standalone > 0 else pg_cnpg
    mongo_replicas = int(r["DB_MONGO_REPLICAS"])
    redis_replicas = int(r["DB_REDIS_REPLICAS"])
    redis_core_cluster_replicas = int(r["DB_REDIS_CORE_CLUSTER_REPLICAS"])
    sentinel_replicas = int(r["DB_REDIS_SENTINEL_REPLICAS"])

    total = (
        q("PVC_SIZE_POSTGRES") * pg_storage_count
        + q("PVC_SIZE_MONGODB") * mongo_replicas
        + q("PVC_SIZE_REDIS") * (redis_replicas + redis_core_cluster_replicas)
        + q("PVC_SIZE_MINIO_HOT")
        + q("PVC_SIZE_MINIO_COLD")
        + q("PVC_SIZE_MINIO_LEGAL_VAULT")
        + q("PVC_SIZE_MINIO_BILLING_VAULT")
    )
    if total > q("QUOTA_REQUESTS_STORAGE"):
        errs.append(
            f"total PVC storage across replicas ({float(total) / (2**30):.1f}Gi) exceeds "
            f"QUOTA_REQUESTS_STORAGE ({r['QUOTA_REQUESTS_STORAGE']})"
        )

    # ---- Database HA & quorum validation (supports 1=standalone, 2=dev replica test, odd>=3=prod HA)
    if pg_standalone == 1 and pg_cnpg > 1:
        errs.append(
            "DB_POSTGRES_INSTANCES > 1 with DB_POSTGRES_STANDALONE_REPLICAS=1 would run both standalone and CNPG "
            "PostgreSQL simultaneously; set DB_POSTGRES_STANDALONE_REPLICAS=0 when using CloudNativePG HA"
        )
    if pg_cnpg == 2:
        if strict:
            errs.append(
                "DB_POSTGRES_INSTANCES=2 has no automatic HA quorum if 1 node fails (dev-only); "
                "use 1 (standalone) or an odd count >= 3 (e.g. 3) for strict/production deploys"
            )
        else:
            notes.append(
                "DB_POSTGRES_INSTANCES=2 (dev/test Primary+Replica mode): valid for testing read routing & manual "
                "failover, but cannot maintain automatic HA quorum in production (use 3+ odd in prod)"
            )
    elif pg_cnpg >= 4 and pg_cnpg % 2 == 0:
        errs.append(f"DB_POSTGRES_INSTANCES={pg_cnpg} is even (>=4); use an odd count (3, 5, 7, 9) for HA quorum")
    if r["DB_POSTGRES_READ_HOST"] and pg_standalone == 1 and pg_cnpg < 2:
        errs.append(
            "DB_POSTGRES_READ_HOST is set while running standalone PostgreSQL (DB_POSTGRES_STANDALONE_REPLICAS=1, "
            "DB_POSTGRES_INSTANCES=1); deploy CloudNativePG with DB_POSTGRES_INSTANCES >= 2 or leave DB_POSTGRES_READ_HOST empty"
        )
    if pg_standalone == 0 and r["DB_POSTGRES_HOST"] == "postgres":
        notes.append("DB_POSTGRES_STANDALONE_REPLICAS=0 with DB_POSTGRES_HOST=postgres: CNPG primary Service is 'postgres-rw'")

    if mongo_replicas > 1:
        if not r["DB_MONGO_REPLICA_SET"]:
            errs.append("DB_MONGO_REPLICAS > 1 requires DB_MONGO_REPLICA_SET to be set (e.g. rs0)")
        if not r["DB_MONGO_HOSTS"]:
            errs.append(
                "DB_MONGO_REPLICAS > 1 requires DB_MONGO_HOSTS (e.g. mongo-0.mongo-headless:27017,mongo-1.mongo-headless:27017,...)"
            )
        if mongo_replicas == 2:
            if strict:
                errs.append(
                    "DB_MONGO_REPLICAS=2 has no Raft voting majority if 1 node dies (dev-only); "
                    "use 1 (standalone) or an odd count >= 3 (e.g. 3) for strict/production deploys"
                )
            else:
                notes.append(
                    "DB_MONGO_REPLICAS=2 (dev/test Primary+Secondary mode): valid for testing read preferences & failover "
                    "locally, but 2 voting members cannot elect a Primary if 1 node fails (use 3+ odd in prod)"
                )
        elif mongo_replicas >= 4 and mongo_replicas % 2 == 0:
            errs.append(f"DB_MONGO_REPLICAS={mongo_replicas} is even (>=4); MongoDB Raft quorum requires an odd count (3, 5, 7, 9)")

    if sentinel_replicas > 0:
        if sentinel_replicas < 3 or sentinel_replicas % 2 == 0:
            errs.append(
                f"DB_REDIS_SENTINEL_REPLICAS={sentinel_replicas} is invalid: Sentinel requires 0 (disabled) or an odd quorum >= 3 (3, 5, 7)"
            )
        if not r["DB_REDIS_SENTINEL_ADDRS"]:
            errs.append(
                "DB_REDIS_SENTINEL_REPLICAS > 0 requires DB_REDIS_SENTINEL_ADDRS "
                "(e.g. redis-sentinel-0.redis-sentinel-headless:26379,...)"
            )
        quorum = int(r["DB_REDIS_SENTINEL_QUORUM"])
        min_quorum = (sentinel_replicas // 2) + 1
        if quorum > sentinel_replicas or quorum < min_quorum:
            errs.append(
                f"DB_REDIS_SENTINEL_QUORUM={quorum} must be between {min_quorum} and {sentinel_replicas} "
                f"for DB_REDIS_SENTINEL_REPLICAS={sentinel_replicas}"
            )
        if int(r["DB_REDIS_SENTINEL_FAILOVER_TIMEOUT_MS"]) < int(r["DB_REDIS_SENTINEL_DOWN_AFTER_MS"]):
            errs.append("DB_REDIS_SENTINEL_FAILOVER_TIMEOUT_MS must be >= DB_REDIS_SENTINEL_DOWN_AFTER_MS")
    if redis_replicas > 1 and sentinel_replicas == 0:
        if strict or redis_replicas >= 3:
            errs.append(
                f"DB_REDIS_REPLICAS={redis_replicas} requires DB_REDIS_SENTINEL_REPLICAS >= 3 (odd) for automatic failover"
            )
        else:
            notes.append(
                "DB_REDIS_REPLICAS=2 with DB_REDIS_SENTINEL_REPLICAS=0 (dev/test mode): replication active without "
                "automatic Sentinel election (enable 3 Sentinels for automatic failover)"
            )
    if redis_replicas == 0 and redis_core_cluster_replicas == 0 and not r["DB_REDIS_CORE_CLUSTER_ADDRS"]:
        errs.append(
            "Both DB_REDIS_REPLICAS=0 and DB_REDIS_CORE_CLUSTER_REPLICAS=0 with empty DB_REDIS_CORE_CLUSTER_ADDRS: "
            "Tier 1 Redis Core must have either standalone/Sentinel (DB_REDIS_REPLICAS >= 1), in-cluster Redis Core "
            "Cluster (DB_REDIS_CORE_CLUSTER_REPLICAS >= 6), or external DB_REDIS_CORE_CLUSTER_ADDRS"
        )
    if redis_core_cluster_replicas > 0:
        if not r["DB_REDIS_CORE_CLUSTER_ADDRS"]:
            errs.append(
                "DB_REDIS_CORE_CLUSTER_REPLICAS > 0 requires DB_REDIS_CORE_CLUSTER_ADDRS "
                "(e.g. redis-core-cluster-0.redis-core-cluster-headless:6379,...)"
            )
        if redis_core_cluster_replicas < 3:
            errs.append(
                f"DB_REDIS_CORE_CLUSTER_REPLICAS={redis_core_cluster_replicas} is invalid: Redis Cluster requires at least 3 masters (6+ with replicas for HA)"
            )
        elif redis_core_cluster_replicas < 6:
            if strict:
                errs.append(
                    f"DB_REDIS_CORE_CLUSTER_REPLICAS={redis_core_cluster_replicas} has no Master/Replica HA (strict/prod requires >= 6: 3+ masters with 1 replica each)"
                )
            else:
                notes.append(
                    f"DB_REDIS_CORE_CLUSTER_REPLICAS={redis_core_cluster_replicas} (dev/test mode): Redis Cluster without full 1-replica HA (use >= 6 in production)"
                )
        if redis_replicas > 0:
            notes.append(
                "Both DB_REDIS_REPLICAS > 0 and DB_REDIS_CORE_CLUSTER_REPLICAS > 0 (migration overlap): set DB_REDIS_REPLICAS=0 after Redis Core Cluster cutover"
            )

    lock, mode, days = r["MINIO_COLD_OBJECT_LOCK"], r["MINIO_COLD_RETENTION_MODE"], r["MINIO_COLD_RETENTION_DAYS"]
    if (mode or days) and lock != "true":
        errs.append("MINIO_COLD_RETENTION_MODE/DAYS require MINIO_COLD_OBJECT_LOCK=true")
    if bool(mode) != bool(days):
        errs.append("MINIO_COLD_RETENTION_MODE and MINIO_COLD_RETENTION_DAYS must be set together (or both empty)")
    if lock == "true" and r["MINIO_COLD_VERSIONING"] != "true":
        errs.append("MINIO_COLD_OBJECT_LOCK=true requires MINIO_COLD_VERSIONING=true")
    lv_lock, lv_mode, lv_days = (
        r["MINIO_LEGAL_VAULT_OBJECT_LOCK"],
        r["MINIO_LEGAL_VAULT_RETENTION_MODE"],
        r["MINIO_LEGAL_VAULT_RETENTION_DAYS"],
    )
    if (lv_mode or lv_days) and lv_lock != "true":
        errs.append("MINIO_LEGAL_VAULT_RETENTION_MODE/DAYS require MINIO_LEGAL_VAULT_OBJECT_LOCK=true")
    if bool(lv_mode) != bool(lv_days):
        errs.append("MINIO_LEGAL_VAULT_RETENTION_MODE and MINIO_LEGAL_VAULT_RETENTION_DAYS must be set together (or both empty)")
    if lv_lock == "true" and r["MINIO_LEGAL_VAULT_VERSIONING"] != "true":
        errs.append("MINIO_LEGAL_VAULT_OBJECT_LOCK=true requires MINIO_LEGAL_VAULT_VERSIONING=true")
    bv_lock, bv_mode, bv_days = (
        r["MINIO_BILLING_VAULT_OBJECT_LOCK"],
        r["MINIO_BILLING_VAULT_RETENTION_MODE"],
        r["MINIO_BILLING_VAULT_RETENTION_DAYS"],
    )
    if (bv_mode or bv_days) and bv_lock != "true":
        errs.append("MINIO_BILLING_VAULT_RETENTION_MODE/DAYS require MINIO_BILLING_VAULT_OBJECT_LOCK=true")
    if bool(bv_mode) != bool(bv_days):
        errs.append("MINIO_BILLING_VAULT_RETENTION_MODE and MINIO_BILLING_VAULT_RETENTION_DAYS must be set together (or both empty)")
    if bv_lock == "true" and r["MINIO_BILLING_VAULT_VERSIONING"] != "true":
        errs.append("MINIO_BILLING_VAULT_OBJECT_LOCK=true requires MINIO_BILLING_VAULT_VERSIONING=true")
    enabled_providers = [p.strip() for p in r["BILLING_PROVIDERS_ENABLED"].split(",") if p.strip()]
    if r["BILLING_ACTIVE_PROVIDER"] not in enabled_providers:
        errs.append(
            f"BILLING_ACTIVE_PROVIDER ({r['BILLING_ACTIVE_PROVIDER']}) must be included in BILLING_PROVIDERS_ENABLED ({r['BILLING_PROVIDERS_ENABLED']})"
        )
    if strict:
        if r["BILLING_ACTIVE_PROVIDER"] == "mock" or "mock" in enabled_providers:
            errs.append("BILLING_ACTIVE_PROVIDER / BILLING_PROVIDERS_ENABLED must not include 'mock' in --strict-deploy")
        if bv_lock != "true" or bv_mode != "COMPLIANCE":
            notes.append(
                f"MINIO_BILLING_VAULT_OBJECT_LOCK={bv_lock}, MINIO_BILLING_VAULT_RETENTION_MODE={bv_mode!r}: "
                "production 10-year fiscal invoice immutability (Code de commerce Art. L123-22) recommends OBJECT_LOCK=true and RETENTION_MODE=COMPLIANCE"
            )
    dc_index = int(r["DC_INDEX"])
    dc_min, dc_max = dc_index * 128, dc_index * 128 + 127
    ranges = []

    api_start = int(r["API_NODE_ID_START"])
    api_end = api_start + int(r["API_MAX_REPLICAS"]) - 1
    ranges.append(("API", api_start, api_end))

    ws_replicas = int(r["WS_REPLICAS"])
    if ws_replicas > 0:
        ws_start = int(r["WS_NODE_ID_START"])
        ws_end = ws_start + ws_replicas - 1
        ranges.append(("WebSocket", ws_start, ws_end))

    worker_replicas = int(r["WORKER_REPLICAS"])
    if worker_replicas > 0:
        w_start = int(r["WORKER_NODE_ID_START"])
        w_end = w_start + worker_replicas - 1
        ranges.append(("Worker", w_start, w_end))

    for label, start, end in ranges:
        if end > 1023:
            errs.append(f"{label} Snowflake NODE_ID range ({start}..{end}) exceeds 10-bit Snowflake maximum (1023)")
        if start < dc_min or end > dc_max:
            errs.append(
                f"{label} Snowflake NODE_ID range ({start}..{end}) is outside DC_INDEX={dc_index} "
                f"partition ({dc_min}..{dc_max})"
            )

    for i in range(len(ranges)):
        for j in range(i + 1, len(ranges)):
            l1, s1, e1 = ranges[i]
            l2, s2, e2 = ranges[j]
            if s1 <= e2 and s2 <= e1:
                errs.append(f"{l1} NODE_ID range ({s1}..{e1}) overlaps {l2} NODE_ID range ({s2}..{e2})")

    if r["WS_BACKEND_SERVICE"] == "websocket" and ws_replicas < 1:
        errs.append("WS_BACKEND_SERVICE=websocket requires WS_REPLICAS >= 1")
    if r["API_SERVER_ROLE"] == "api_node" and r["WS_BACKEND_SERVICE"] == "api":
        errs.append("API_SERVER_ROLE=api_node does not expose /ws; set WS_BACKEND_SERVICE=websocket and WS_REPLICAS >= 1")
    if r["API_SERVER_ROLE"] == "monolith" and r["API_WORKER_INGEST_CAPABLE"] != "true":
        errs.append("API_SERVER_ROLE=monolith requires API_WORKER_INGEST_CAPABLE=true so worker-ingest has endpoints in all-in-one mode")
    if r["API_SERVER_ROLE"] == "api_node" and r["API_WORKER_INGEST_CAPABLE"] != "false":
        errs.append("API_SERVER_ROLE=api_node must set API_WORKER_INGEST_CAPABLE=false so worker-ingest targets dedicated worker pods only")
    if r["API_SERVER_ROLE"] == "api_node" and worker_replicas < 1:
        if int(r["WATERMARK_MIN_REPLICAS"]) >= 1 or int(r["PAYMENT_MIN_REPLICAS"]) >= 1:
            errs.append("API_SERVER_ROLE=api_node with WORKER_REPLICAS=0 leaves Service/worker-ingest and Service/payment-ingest with zero endpoints while watermark/payment are enabled")
        else:
            notes.append("API_SERVER_ROLE=api_node with WORKER_REPLICAS=0: no Write-Behind workers will run in this cluster")
    if strict:
        for n in ("NUMAN_DOMAIN", "IMAGE_REGISTRY"):
            host = r[n].split("/")[0].split(":")[0]
            if PLACEHOLDER_HOST_RE.search(host):
                errs.append(f"{n}: {r[n]!r} is a reserved/placeholder domain; refusing to deploy")
        dom = r["ACME_EMAIL"].split("@")[1]
        if PLACEHOLDER_HOST_RE.search(dom):
            errs.append(f"ACME_EMAIL: domain {dom!r} is a reserved/placeholder domain; refusing to deploy")
        if r["TLS_ISSUER"] == "letsencrypt-staging":
            notes.append("TLS_ISSUER=letsencrypt-staging: certificates will NOT be trusted by browsers")
    return r, errs, notes


def cmd_check(path, strict):
    _resolved, errs, notes = resolve(path, strict)
    for n in notes:
        print("note:", n, file=sys.stderr)
    if errs:
        print("\n".join("ENV ERROR: " + e for e in errs))
        return 1
    print(f"env OK: {path}")
    return 0


def cmd_emit(path):
    resolved_map, errs, _ = resolve(path)
    if errs:
        print("\n".join("ENV ERROR: " + e for e in errs), file=sys.stderr)
        return 1
    vars_, _ = parse_template()
    for v in vars_:
        if v["scope"] == "template":
            sys.stdout.write(f"{v.name}={resolved_map[v.name]}\0")
    return 0


def cmd_allowlist():
    vars_, _ = parse_template()
    print(" ".join("${%s}" % v.name for v in vars_ if v["scope"] == "template"))
    return 0


def cmd_resolved(path):
    resolved_map, errs, _ = resolve(path)
    if errs:
        print("\n".join("ENV ERROR: " + e for e in errs), file=sys.stderr)
        return 1
    for n in sorted(resolved_map):
        print(f"{n}={resolved_map[n]}")
    return 0


# ----------------------------------------------------------------------------------------- inventory
def walk(node, path, hits, token_re):
    if isinstance(node, dict):
        for k, v in node.items():
            walk(v, path + [str(k)], hits, token_re)
    elif isinstance(node, list):
        for i, v in enumerate(node):
            walk(v, path + [f"[{i}]"], hits, token_re)
    elif isinstance(node, str):
        for m in token_re.finditer(node):
            hits.append((m.group(1), ".".join(path).replace(".[", "[")))


def cmd_inventory():
    try:
        import yaml
    except ImportError:
        print("inventory needs PyYAML (pip install pyyaml)", file=sys.stderr)
        return 2
    vars_, _ = parse_template()
    refs = {v.name: [] for v in vars_}
    token_re = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}")
    for rel in source_files():
        text = open(os.path.join(ROOT, rel), encoding="utf-8").read()
        for doc in yaml.safe_load_all(text):
            if not isinstance(doc, dict):
                continue
            kind = doc.get("kind", "?")
            name = (doc.get("metadata") or {}).get("name", "-")
            hits = []
            walk(doc, [], hits, token_re)
            for n, fld in hits:
                if n in refs:
                    refs[n].append((rel, f"{kind}/{name}", fld))
    out = ["# Deployment-variable inventory", "",
           "*Generated by `make inventory` (`scripts/envtool.py inventory`) from the real template and sources - do not edit by hand.*", "",
           f"Variables: **{len(vars_)}** ({sum(1 for v in vars_ if v['scope']=='template')} substituted into manifests, "
           f"{sum(1 for v in vars_ if v['scope']=='cli')} consumed by the CLI scripts only; "
           f"{sum(1 for v in vars_ if v.default == SENTINEL)} require operator input).", "",
           "Legend: **Req** = operator input required (no safe default). **Immutable/impact** is the `change-impact` annotation.", ""]
    cur = None
    for v in vars_:
        if v.section != cur:
            cur = v.section
            out += ["", f"## {cur}", "", "| Variable | Req | Default | Type | Used in (file → resource → field) | Validation | Change impact |", "|---|---|---|---|---|---|---|"]
        uses = refs[v.name]
        if v["scope"] == "cli":
            used = "CLI scripts (`scripts/`, `Makefile`)"
        else:
            used = "<br>".join(f"`{f}` → {r} → `{fld}`" for f, r, fld in uses)
        dflt = "**operator input**" if v.default == SENTINEL else (f"`{v.default}`" if v.default else "*(empty)*")
        out.append(f"| `{v.name}` | {'yes' if v['required']=='yes' else 'no'} | {dflt} | `{v['type']}` | {used} | {v['constraints'] or '-'} | {v['change-impact']} |".replace("\n", " "))
    print("\n".join(out))
    return 0


def main(argv):
    if len(argv) < 2:
        print(__doc__)
        return 2
    c = argv[1]
    if c == "lint":
        return cmd_lint()
    if c == "allowlist":
        return cmd_allowlist()
    if c == "sources":
        print("\n".join(source_files()))
        return 0
    if c == "inventory":
        return cmd_inventory()
    if c in ("check-env", "emit", "resolved") and len(argv) >= 3:
        if c == "check-env":
            return cmd_check(argv[2], "--strict-deploy" in argv[3:])
        return cmd_emit(argv[2]) if c == "emit" else cmd_resolved(argv[2])
    print(__doc__)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
