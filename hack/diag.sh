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
# x-api-key headers, bare JWTs, provider keys, AWS credentials/assignments, single-line JSON
# and stateful K8s YAML env name/value pairs (including block scalars), prefixed RustFS keys,
# and PEM private key blocks (including tail-truncated orphan END blocks). A line that is a JSON
# object is parsed and each string in it is scrubbed as a text of its own. The rules run on every
# level of quoting a line holds. A line over 16384 characters is left out.
redact_stream() {
  /usr/bin/python3 -I -B -c '
import io
import json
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
ESCAPE_RE = re.compile(r"\\([\"\\])")
# Bounds the time and memory one line can take.
MAX_LINE = 16384

# The x-api-key and AWS values cannot start with \": that match would take only the backslash and hide
# the value from the next level of quoting.
RULES = [
    (re.compile(r"(?i)(Authorization\s*:\s*(?:Basic|Bearer)[ \t]+)[A-Za-z0-9._~+/=-]+"), r"\1[REDACTED]"),
    (re.compile(r"(?i)(\bBasic[ \t]+)[A-Za-z0-9+/]{8,}={0,2}"), r"\1[REDACTED]"),
    (re.compile(r"(?i)(\bBearer[ \t]+)[A-Za-z0-9._~+/=-]+"), r"\1[REDACTED]"),
    (re.compile(r"""(?i)(\bx-api-key["'\'']?\s*[:=]\s*["'\'']?)(?!\\+["'\''])[^\s"'\'',;]+"""), r"\1[REDACTED]"),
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
    # Matched from the start of its run of token characters, after one look ahead, so a run is read once.
    (
        re.compile(
            r"(?<![A-Za-z0-9_-])(?=[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b)"
            r"((?:[A-Za-z0-9_]*-)*?)\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b"
        ),
        r"\1[REDACTED:JWT]",
    ),
    (re.compile(r"\bsk-ant-[A-Za-z0-9_-]+"), "[REDACTED:ANTHROPIC_KEY]"),
    (re.compile(r"\bsk-or-(?:v1-)?[A-Za-z0-9_-]+"), "[REDACTED:OPENROUTER_KEY]"),
    (re.compile(r"\b(?:AKIA|ASIA)[0-9A-Z]{16}\b"), "[REDACTED:AWS_ACCESS_KEY_ID]"),
    (re.compile(r"\bddrustfs_ak_[A-Za-z0-9_-]+"), "[REDACTED:RUSTFS_AK]"),
    (re.compile(r"\bddrustfs_sk_[A-Za-z0-9_-]+"), "[REDACTED:RUSTFS_SK]"),
    (
        re.compile(
            r"""(?i)(\b(?:AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|AWS_BEARER_TOKEN_BEDROCK|ANTHROPIC_API_KEY|OPENROUTER_API_KEY)["'\'']?\s*[:=]\s*["'\'']?)(?!\\+["'\''])[^\s"'\'',;]+"""
        ),
        r"\1[REDACTED]",
    ),
]


def apply_rules(line):
    for pat, repl in RULES:
        line = pat.sub(repl, line)
    return line


def redact_line(line):
    # Quoted text, such as a logfmt field or a cut off JSON line, holds \" where the rules expect a
    # quote, so they run again with each level of quoting removed. A line with no match keeps its bytes.
    best = line
    while True:
        redacted = apply_rules(line)
        if redacted != line:
            best = redacted
        line = ESCAPE_RE.sub(r"\1", redacted)
        if line == redacted:
            return best


def split_eol(raw):
    if raw.endswith("\r\n"):
        return raw[:-2], "\r\n"
    if raw.endswith("\n"):
        return raw[:-1], "\n"
    return raw, ""


def redact_text(text):
    out = []
    redact_lines(io.StringIO(text), out.append)
    return "".join(out)


def sensitive_key(key):
    return apply_rules(key + ":x") != apply_rules(key) + ":x"


def sensitive_pair(name):
    pair = json.dumps({"name": name, "value": "x"}, separators=(",", ":"))
    return not apply_rules(pair).endswith("\"value\":\"x\"}")


def redact_value(value):
    if isinstance(value, str):
        return redact_text(value)
    if isinstance(value, list):
        return [redact_value(item) for item in value]
    if not isinstance(value, dict):
        return value
    # The rules ignore case, so Name and Value are a pair too.
    names = [item for key, item in value.items() if key.lower() == "name" and isinstance(item, str)]
    pair = any(sensitive_pair(name) for name in names)
    out = {}
    for key, item in value.items():
        secret = sensitive_key(key) or (pair and key.lower() == "value")
        out[redact_text(key)] = "[REDACTED]" if secret else redact_value(item)
    return out


def redact_json(line):
    """Return the redacted line, or None when the line is not a JSON object."""
    text = line.lstrip(" \t")
    if not text.startswith("{"):
        return None
    dropped = []

    def members(pairs):
        obj = dict(pairs)
        if len(obj) != len(pairs):
            dropped.append(True)
        return obj

    try:
        value = json.loads(text, object_pairs_hook=members)
        redacted = redact_value(value)
        # A duplicate key hides a member from the walk, so such a line is always written anew.
        if redacted == value and not dropped:
            return line
        return line[: len(line) - len(text)] + json.dumps(redacted, separators=(",", ":"))
    except (ValueError, RecursionError):
        return None


def redact_lines(lines, write):
    in_pem = False
    redact_next_value = False
    redact_block_indent = None
    b64_buf = []

    def flush_b64_buf():
        for buffered in b64_buf:
            write(redact_line(buffered))
        b64_buf.clear()

    for raw in lines:
        body, eol = split_eol(raw)
        if len(body) > MAX_LINE:
            flush_b64_buf()
            write("[line of %d characters left out]" % len(body) + eol)
            continue
        indent = len(body) - len(body.lstrip(" \t"))
        in_block = redact_block_indent is not None and (not body.strip() or indent > redact_block_indent)
        if not (in_pem or in_block or redact_next_value):
            parsed = redact_json(body)
            if parsed is not None:
                redact_block_indent = None
                flush_b64_buf()
                write(parsed + eol)
                continue
        if not in_pem and not PEM_BEGIN_RE.search(raw) and not PEM_END_RE.search(raw):
            if redact_block_indent is not None:
                if body.strip() == "":
                    continue
                if indent > redact_block_indent:
                    continue
                redact_block_indent = None
            if redact_next_value:
                redact_next_value = False
                m_val = YAML_VALUE_PREFIX_RE.match(body)
                if m_val:
                    flush_b64_buf()
                    val_rest = body[m_val.end() :].strip()
                    write(m_val.group(0) + "[REDACTED]" + eol)
                    if val_rest == "" or YAML_BLOCK_SCALAR_RE.match(val_rest):
                        redact_block_indent = len(m_val.group(1)) + len(m_val.group(2) or "")
                    continue
            if SENSITIVE_ENV_NAME_RE.match(body):
                flush_b64_buf()
                redact_next_value = True
                write(redact_line(raw))
                continue
            s = body.strip()
            if B64_PEM_BODY_RE.fullmatch(s) or (b64_buf and B64_PEM_TAIL_RE.fullmatch(s)):
                b64_buf.append(raw)
                continue
            flush_b64_buf()
            write(redact_line(raw))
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
            write(rendered)

    flush_b64_buf()


redact_lines(sys.stdin, sys.stdout.write)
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

  section "apiservice v1beta1.metrics.k8s.io"
  try_head 2000 "$KUBECTL" get apiservice v1beta1.metrics.k8s.io -o yaml

  for target in drydock-inference/inference-gateway drydock-inference/mock-llm kube-system/metrics-server kagent/kagent-controller kagent/orchestration-filter ate-system/atenet-egress; do
    section "logs ${target#*/} (last 200 lines)"
    try_tail 200 "$KUBECTL" logs -n "${target%%/*}" "deploy/${target#*/}" --tail=200
  done
}

collect_diag
exit 0
