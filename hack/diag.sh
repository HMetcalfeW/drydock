#!/bin/bash -p
# Prints bounded, redacted cluster diagnostics for debugging a failed run. Never reads Secrets.
# Under kind (default), warns and exits 0 when .bin/kubectl, .bin/kind, or the cluster is absent
# (while failing non-zero on a tampered .bin binary). Under existing/disposable, fails closed
# non-zero on trust, digest, kubeconfig, or cluster-marker errors.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256" "$@"

if [ "$#" -ne 0 ]; then
  log "usage: diag.sh"
  exit 2
fi

# Never fall back to .kube/config if cluster discovery fails.
KUBECONFIG="/dev/null/drydock-disabled"
export KUBECONFIG

if [ "${DRYDOCK_PLATFORM:-kind}" = kind ]; then
  if [ ! -e "$ROOT/.bin/kubectl" ] && [ ! -L "$ROOT/.bin/kubectl" ]; then
    log "warning: kubectl is absent from .bin; skipping diagnostics on kind"
    exit 0
  fi
  KUBECTL="$(trusted_tool kubectl)"
  rc=0
  try_cluster_kubeconfig || rc=$?
  if [ "$rc" -eq 1 ]; then
    log "warning: cluster kubeconfig unavailable; skipping diagnostics on kind"
    exit 0
  elif [ "$rc" -ne 0 ]; then
    exit "$rc"
  fi
else
  KUBECTL="$(trusted_tool kubectl)"
  use_cluster_kubeconfig
fi

# redact_stream: streams stdin to stdout while scrubbing Authorization/Basic/Bearer headers,
# x-api-key headers, bare JWTs, provider keys, AWS credentials/assignments, the account ID of an ARN
# and of an ECR registry host, single-line JSON and stateful K8s YAML env name/value pairs (including
# block scalars), prefixed RustFS keys, and PEM private key blocks (including tail-truncated orphan
# END blocks).
redact_stream() {
  /usr/bin/python3 -I -B -c '
import re
import sys

PEM_BEGIN_RE = re.compile(r"-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----")
PEM_END_RE = re.compile(r"-----END [A-Z0-9 ]*PRIVATE KEY-----")
B64_PEM_BODY_RE = re.compile(r"[A-Za-z0-9+/=]{16,}")
B64_PEM_TAIL_RE = re.compile(r"(?:[A-Za-z0-9+/]{4}){0,3}(?:[A-Za-z0-9+/]{4}|[A-Za-z0-9+/]{3}=|[A-Za-z0-9+/]{2}==)")
SENSITIVE_ENV_NAME_RE = re.compile(
    r"""^[ \t]*(?:-[ \t]+)?name\s*:\s*["'\'']?(?:"""
    r"""AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|AWS_BEARER_TOKEN_BEDROCK|"""
    r"""ANTHROPIC_API_KEY|OPENROUTER_API_KEY|"""
    r"""(?:[A-Z0-9_]+_)?(?:TOKEN|SECRET|PASSWORD|PASSWD|KEY|CREDENTIALS?)"""
    r""")["'\'']?[ \t]*(?:#.*)?$""",
    re.IGNORECASE,
)
YAML_VALUE_PREFIX_RE = re.compile(r"^([ \t]*)(?:(-[ \t]+))?(value\s*:\s*)")
YAML_BLOCK_SCALAR_RE = re.compile(r"^[|>](?:[+-][1-9]?|[1-9][+-]?)?(?:[ \t]+#.*)?$")

RULES = [
    (re.compile(r"(?i)(Authorization\s*:\s*(?:Basic|Bearer)[ \t]+)[A-Za-z0-9._~+/=-]+"), r"\1[REDACTED]"),
    (re.compile(r"(?i)(\bBasic[ \t]+)[A-Za-z0-9+/]{8,}={0,2}"), r"\1[REDACTED]"),
    (re.compile(r"(?i)(\bBearer[ \t]+)[A-Za-z0-9._~+/=-]+"), r"\1[REDACTED]"),
    (re.compile(r"""(?i)(\bx-api-key["'\'']?\s*[:=]\s*["'\'']?)[^\s"'\'',;]+"""), r"\1[REDACTED]"),
    (
        re.compile(
            r"""(?i)("name"\s*:\s*"(?:[A-Z0-9_]+_)?(?:TOKEN|SECRET|PASSWORD|PASSWD|KEY|CREDENTIALS?|AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|AWS_BEARER_TOKEN_BEDROCK|ANTHROPIC_API_KEY|OPENROUTER_API_KEY)"\s*,\s*"value"\s*:\s*")([^"\\]|\\.)*(")"""
        ),
        r"\1[REDACTED]\3",
    ),
    (
        re.compile(
            r"""(?i)("value"\s*:\s*")([^"\\]|\\.)*("\s*,\s*"name"\s*:\s*"(?:[A-Z0-9_]+_)?(?:TOKEN|SECRET|PASSWORD|PASSWD|KEY|CREDENTIALS?|AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|AWS_BEARER_TOKEN_BEDROCK|ANTHROPIC_API_KEY|OPENROUTER_API_KEY)")"""
        ),
        r"\1[REDACTED]\3",
    ),
    (re.compile(r"\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b"), "[REDACTED:JWT]"),
    (re.compile(r"\bsk-ant-[A-Za-z0-9_-]+"), "[REDACTED:ANTHROPIC_KEY]"),
    (re.compile(r"\bsk-or-(?:v1-)?[A-Za-z0-9_-]+"), "[REDACTED:OPENROUTER_KEY]"),
    (re.compile(r"\b(?:AKIA|ASIA)[0-9A-Z]{16}\b"), "[REDACTED:AWS_ACCESS_KEY_ID]"),
    # The account of an ARN (its fifth field) and of an ECR registry host, classic, dual-stack or FIPS.
    # Other numbers of twelve digits stay: timestamps and counters have them.
    (re.compile(r"(?i)(arn:(?:[^:\s]*:){3})[0-9]{12}(?![0-9])"), r"\1[REDACTED:AWS_ACCOUNT_ID]"),
    (re.compile(r"(?i)(?<![0-9])[0-9]{12}(?=\.dkr[.-]ecr)"), "[REDACTED:AWS_ACCOUNT_ID]"),
    (re.compile(r"\bddrustfs_ak_[A-Za-z0-9_-]+"), "[REDACTED:RUSTFS_AK]"),
    (re.compile(r"\bddrustfs_sk_[A-Za-z0-9_-]+"), "[REDACTED:RUSTFS_SK]"),
    (
        re.compile(
            r"""(?i)(\b(?:AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|AWS_BEARER_TOKEN_BEDROCK|ANTHROPIC_API_KEY|OPENROUTER_API_KEY)["'\'']?\s*[:=]\s*["'\'']?)[^\s"'\'',;]+"""
        ),
        r"\1[REDACTED]",
    ),
]


def redact_line(line):
    for pat, repl in RULES:
        line = pat.sub(repl, line)
    return line


def split_eol(raw):
    if raw.endswith("\r\n"):
        return raw[:-2], "\r\n"
    if raw.endswith("\n"):
        return raw[:-1], "\n"
    return raw, ""


in_pem = False
redact_next_value = False
redact_block_indent = None
b64_buf = []


def flush_b64_buf():
    for buffered in b64_buf:
        sys.stdout.write(redact_line(buffered))
    b64_buf.clear()


for raw in sys.stdin:
    body, eol = split_eol(raw)
    if not in_pem and not PEM_BEGIN_RE.search(raw) and not PEM_END_RE.search(raw):
        if redact_block_indent is not None:
            if body.strip() == "":
                continue
            indent = len(body) - len(body.lstrip(" \t"))
            if indent > redact_block_indent:
                continue
            redact_block_indent = None
        if redact_next_value:
            redact_next_value = False
            m_val = YAML_VALUE_PREFIX_RE.match(body)
            if m_val:
                flush_b64_buf()
                val_rest = body[m_val.end() :].strip()
                sys.stdout.write(m_val.group(0) + "[REDACTED]" + eol)
                if val_rest == "" or YAML_BLOCK_SCALAR_RE.match(val_rest):
                    redact_block_indent = len(m_val.group(1)) + len(m_val.group(2) or "")
                continue
        if SENSITIVE_ENV_NAME_RE.match(body):
            flush_b64_buf()
            redact_next_value = True
            sys.stdout.write(redact_line(raw))
            continue
        s = body.strip()
        if B64_PEM_BODY_RE.fullmatch(s) or (b64_buf and B64_PEM_TAIL_RE.fullmatch(s)):
            b64_buf.append(raw)
            continue
        flush_b64_buf()
        sys.stdout.write(redact_line(raw))
        continue

    redact_next_value = False
    redact_block_indent = None
    started_in_pem = in_pem
    out = []
    pos = 0
    n = len(raw)
    while pos < n:
        if in_pem:
            m_end = PEM_END_RE.search(raw, pos)
            if m_end is None:
                pos = n
                break
            in_pem = False
            pos = m_end.end()
            if started_in_pem and not out and raw[pos:] in ("", "\n", "\r\n"):
                pos = n
                break
        else:
            m_begin = PEM_BEGIN_RE.search(raw, pos)
            m_end = PEM_END_RE.search(raw, pos)
            if m_end is not None and (m_begin is None or m_end.start() < m_begin.start()):
                # Orphan END marker (e.g. try_tail cut off BEGIN): drop buffered base64 key lines.
                b64_buf.clear()
                prefix = raw[pos : m_end.start()]
                ps = prefix.strip()
                if prefix and not (B64_PEM_BODY_RE.fullmatch(ps) or B64_PEM_TAIL_RE.fullmatch(ps)):
                    out.append(redact_line(prefix))
                out.append("[REDACTED-PEM]")
                pos = m_end.end()
                continue
            if m_begin is None:
                flush_b64_buf()
                out.append(redact_line(raw[pos:]))
                pos = n
                break
            flush_b64_buf()
            out.append(redact_line(raw[pos : m_begin.start()]))
            out.append("[REDACTED:PRIVATE_KEY]")
            in_pem = True
            pos = m_begin.end()
    rendered = "".join(out)
    if rendered:
        if not rendered.endswith("\n") and raw.endswith("\n"):
            rendered += "\n"
        sys.stdout.write(rendered)

flush_b64_buf()
'
}

section() {
  printf '\n===== %s =====\n' "$*"
}

try_head() {
  local limit="$1"
  shift
  { "$@" 2>&1 || true; } | awk -v n="$limit" 'NR <= n { print }' | redact_stream
}

try_tail() {
  local limit="$1"
  shift
  { "$@" 2>&1 || true; } | tail -n "$limit" | redact_stream
}

# request_log LIMIT CMD...: try_tail for the inference gateway's access log, whose lines hold text that
# callers and providers chose. Only the values on an allow-list are printed, each matched in full against
# its own pattern. The errors of CMD itself are not log lines and go through redact_stream alone.
# The model name is what the caller asked for, even if no such model exists: any text of its shape is printed.
request_log() {
  local limit="$1" errors="$SCRATCH_HOME/request-log.err" how=" with your cluster's kubeconfig: kubectl"
  [ "${DRYDOCK_PLATFORM:-kind}" != kind ] || how=": .bin/kubectl --kubeconfig .kube/config --context kind-drydock"
  shift
  { "$@" 2>"$errors" || true; } | tail -n "$limit" | {
    /usr/bin/python3 -I -B -c '
import json
import re
import sys

LIMIT = 65536
MAX_NAMES = 50
MAX_VALUES = 4
FINISH_KEY = "gen_ai.response.finish_reasons"
# A provider writes the finish reason, so only the names of the Anthropic, Bedrock, OpenAI and gateway formats.
FINISH = (
    "end_turn|max_tokens|stop_sequence|tool_use|refusal|pause_turn|model_context_window_exceeded"
    "|content_filtered|guardrail_intervened|stop|length|tool_calls|content_filter|function_call"
    "|max_output_tokens|incomplete|cancelled|error"
)
# The names the gateway sets itself (ProxyResponseReason). The free text in "error" is never printed.
REASON = (
    "DirectResponse|NotFound|NoHealthyBackend|Internal|InvalidRequest|RequestBodyReadFailed|JwtAuth|Oidc"
    "|BasicAuth|APIKeyAuth"
    "|ExtAuth|Authorization|Timeout|ExtProc|RateLimit|Overload|Guardrail|ModelRouting|MCP|UpstreamFailure"
    "|DownstreamDisconnect"
)
TIME = ("time", "time", r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z")
REQUEST = (
    TIME,
    ("route", "route", r"[a-z0-9-]{1,63}/[a-z0-9.:_-]{1,128}"),
    ("status", "http.status", r"[0-9]{3}"),
    ("duration", "duration", r"[0-9]{1,10}ms"),
    ("finish", FINISH_KEY, FINISH),
    ("output_tokens", "gen_ai.usage.output_tokens", r"[0-9]{1,10}"),
    ("reason", "reason", REASON),
    # Last, because the caller chooses it: after a model named bearer, redact_stream takes the next text
    # for a token. Not gen_ai.request.model: on Bedrock it can be an ARN with an account ID.
    ("model", "agw.ai.original_model", r"[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.max)?"),
)
OTHER = (
    TIME,
    ("level", "level", r"trace|debug|info|warn|error"),
    ("scope", "scope", r"[a-z0-9_]{1,64}(::[a-z0-9_]{1,64}){0,7}"),
)
SHOWN = {key for _, key, _ in REQUEST + OTHER}


def value(entry, key, pattern):
    if key not in entry:
        return "-"
    found = entry[key] if key == FINISH_KEY else [entry[key]]
    if not isinstance(found, list) or not found:
        return "[left out]"
    shown = [v if isinstance(v, str) and re.fullmatch(pattern, v) else "[left out]" for v in found[:MAX_VALUES]]
    return ",".join(shown + ["..."] * (len(found) > MAX_VALUES))


names, unread = set(), 0
while True:
    line = sys.stdin.buffer.readline(LIMIT + 1)
    if not line:
        break
    entry = None
    if len(line) <= LIMIT:
        try:
            entry = json.loads(line.decode("utf-8", "replace"), parse_int=str)  # 3.11+ refuses a long int
        except (ValueError, RecursionError):
            pass
    else:
        while line and not line.endswith(b"\n"):
            line = sys.stdin.buffer.readline(LIMIT)
    if not isinstance(entry, dict):
        unread += 1
        continue
    names.update(entry.keys() - SHOWN)
    request = entry.get("scope") == "request"
    text = " ".join("%s=%s" % (label, value(entry, key, pattern)) for label, key, pattern in (REQUEST if request else OTHER))
    print(text if request else text + " message left out")

named = sorted(name for name in names if re.fullmatch(r"[a-z][a-z0-9_.]{0,63}", name))[:MAX_NAMES]
print("other fields seen: %s (and %d not named)" % (", ".join(named) or "none named", len(names) - len(named)))
print("lines left out as too long or not a JSON object: %d" % unread)
print("To read the whole log, which can hold credentials, run%s logs -n drydock-inference deploy/inference-gateway" % sys.argv[1])
' "$how" 2>/dev/null || {
      cat >/dev/null
      echo "log left out: the filter failed"
    }
  } | redact_stream
  # No file when it could not be created: the report goes on.
  [ ! -f "$errors" ] || tail -n "$limit" "$errors" | redact_stream
}

allocated_resources() {
  { "$KUBECTL" describe nodes 2>&1 || true; } | sed -n '/^Allocated resources:/,/^Events:/p' | awk 'NR <= 500 { print }' | redact_stream
}

collect_diag() {
  section "pods (all namespaces)"
  try_head 500 "$KUBECTL" get pods -A -o wide
  section "events (all namespaces)"
  try_tail 200 "$KUBECTL" get events -A --sort-by=.lastTimestamp
  section "node allocated resources"
  allocated_resources || true

  local resource target
  for resource in gateways.gateway.networking.k8s.io agentgatewaymodels.agentgateway.dev agents.api.kagent.dev agenttemplates.api.kagent.dev modelconfigs.api.kagent.dev; do
    section "$resource"
    try_head 2000 "$KUBECTL" get "$resource" -A -o yaml
  done

  section "deployment drydock-snapshots"
  try_head 2000 "$KUBECTL" get deployment -n kagent drydock-snapshots -o yaml

  section "apiservice v1beta1.metrics.k8s.io"
  try_head 2000 "$KUBECTL" get apiservice v1beta1.metrics.k8s.io -o yaml

  for target in drydock-inference/inference-gateway drydock-inference/mock-llm kube-system/metrics-server kagent/kagent-controller kagent/orchestration-filter kagent/drydock-snapshots ate-system/atenet-egress; do
    section "logs ${target#*/} (last 200 lines)"
    if [ "$target" = drydock-inference/inference-gateway ]; then
      request_log 200 "$KUBECTL" logs -n "${target%%/*}" "deploy/${target#*/}" --tail=200
    else
      try_tail 200 "$KUBECTL" logs -n "${target%%/*}" "deploy/${target#*/}" --tail=200
    fi
  done
}

collect_diag
exit 0
