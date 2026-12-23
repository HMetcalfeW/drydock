#!/bin/bash -p
# Installs kagent and Substrate into the drydock cluster with the sha256-verified CLI.
# Snapshots the outer config and all referenced valuesFiles once into private scratch storage
# (rejecting symlinks, world-writable tracked files under $ROOT, untracked/ignored files under
# $ROOT, and group/world-writable external files while permitting umask-002 0664 tracked files),
# refuses a connection.namespace other than kagent in the outer config (it moves the release),
# runs `kagent install --dry-run` + an ephemeral local Helm template guard asserting
# config.server.auth.mode=trusted-proxy, config.server.auth.serviceAccount.authority=drydock and a
# controller whose rights stop at namespace kagent (global.watchNamespaces=[kagent], no rbac.namespaces
# key, config.kubernetes.watchNamespaces unset or [kagent], namespaceOverride unset, empty or kagent),
# and only then connects to the cluster via use_cluster_kubeconfig. There it first applies the kagent
# Namespace and the controller's deny-all base NetworkPolicy, then installs that exact snapshot.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256 DRYDOCK_KAGENT_CONFIG" "$@"

if [ "$#" -ne 0 ]; then
  log "usage: install-kagent.sh"
  exit 2
fi

# Keep offline dry-run and Helm template evaluation fail-closed against accidental cluster contact.
KUBECONFIG="/dev/null/drydock-disabled"
export KUBECONFIG

config_src="$ROOT/install/kagent-config.yaml"
if [ -n "${DRYDOCK_KAGENT_CONFIG-}" ]; then
  case "${DRYDOCK_PLATFORM:-kind}" in
    existing | disposable)
      case "$DRYDOCK_KAGENT_CONFIG" in
        /*) config_src="$DRYDOCK_KAGENT_CONFIG" ;;
        *)
          log "error: DRYDOCK_KAGENT_CONFIG must be an absolute path, not '$DRYDOCK_KAGENT_CONFIG'"
          exit 2
          ;;
      esac
      ;;
    *)
      log "error: DRYDOCK_KAGENT_CONFIG is allowed only when DRYDOCK_PLATFORM=existing or disposable (got ${DRYDOCK_PLATFORM:-kind})"
      exit 2
      ;;
  esac
fi

snap_dir="$SCRATCH_HOME/kagent-snap"
(umask 077 && mkdir "$snap_dir") || die "cannot create private snapshot directory"

# snapshot_kagent_config SRC_CONFIG SNAP_DIR: validates SRC_CONFIG and every referenced
# valuesFiles entry (non-symlink regular file owned by user; if inside $ROOT, git-tracked and
# not world-writable so umask-002 0664 checkouts work; if external, not group/world-writable)
# and materializes an immutable canonical JSON copy with rewritten paths.
snapshot_kagent_config() {
  local src="$1" dst_dir="$2"
  /usr/bin/python3 -I -B - "$ROOT" "$src" "$dst_dir" <<'PY'
import json
import os
import re
import stat
import subprocess
import sys

MAX_FILE_BYTES = 1024 * 1024
INT_RE = re.compile(r"-?(?:0|[1-9][0-9]*)")
FLOAT_RE = re.compile(r"-?(?:0|[1-9][0-9]*)\.[0-9]+(?:[eE][+-]?[0-9]+)?")


def fail(msg):
    sys.stderr.write(f"install-kagent.sh: error: {msg}\n")
    sys.exit(1)


def is_inside_root(path, root_id):
    abs_path = os.path.abspath(path)
    parent_candidates = [os.path.dirname(abs_path)]
    try:
        parent_candidates.append(os.path.realpath(parent_candidates[0]))
        parent_candidates.append(os.path.dirname(os.path.realpath(abs_path)))
    except OSError:
        fail(f"cannot resolve directory of {path}")
    seen = set()
    for start in parent_candidates:
        if start in seen:
            continue
        seen.add(start)
        cur = start
        while True:
            try:
                st = os.stat(cur)
            except OSError:
                fail(f"cannot stat directory {cur} while checking {path}")
            if (st.st_dev, st.st_ino) == root_id:
                return True
            nxt = os.path.dirname(cur)
            if nxt == cur:
                break
            cur = nxt
    return False


def require_git_tracked(root, path):
    real_root = os.path.realpath(root)
    real_path = os.path.realpath(path)
    rel = os.path.relpath(real_path, real_root)
    if rel == ".." or rel.startswith(".." + os.sep) or os.path.isabs(rel):
        fail(f"{path} resolves outside repository root {root}")
    cmd = [
        "git",
        "--literal-pathspecs",
        "-c", "core.attributesFile=/dev/null",
        "-c", "core.excludesFile=/dev/null",
        "-c", "core.hooksPath=/dev/null",
        "-c", "core.fsmonitor=false",
        "-C", root,
        "--work-tree=" + root,
        "ls-files",
        "--error-unmatch",
        "--",
        rel,
    ]
    try:
        proc = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    except FileNotFoundError:
        fail("git not found; it is needed to verify tracked kagent config files under the repository")
    if proc.returncode != 0:
        fail(f"{path} is inside the repository and is not tracked by git (untracked or ignored)")


def read_validated_file(root, root_id, path, label):
    if not path or "\x00" in path or "\n" in path or "\r" in path:
        fail(f"{label} path is invalid")
    if ".." in path.split(os.sep):
        fail(f"{label} must not contain '..' path segments")
    try:
        lst = os.lstat(path)
    except FileNotFoundError:
        fail(f"{label} {path} does not exist")
    except OSError as exc:
        fail(f"cannot inspect {label} {path}: {exc}")
    if stat.S_ISLNK(lst.st_mode):
        fail(f"{label} {path} is a symbolic link")
    if not stat.S_ISREG(lst.st_mode):
        fail(f"{label} {path} is not a regular file")
    if lst.st_uid != os.getuid():
        fail(f"{label} {path} is not owned by you")
    inside_root = is_inside_root(path, root_id)
    if inside_root:
        if (lst.st_mode & 0o002) != 0:
            fail(f"{label} {path} is writable by others")
        require_git_tracked(root, path)
    else:
        if (lst.st_mode & 0o022) != 0:
            fail(f"{label} {path} is writable by its group or by others")
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(path, flags)
    except OSError as exc:
        fail(f"cannot open {label} {path}: {exc}")
    try:
        fst = os.fstat(fd)
        if not stat.S_ISREG(fst.st_mode):
            fail(f"{label} {path} is not a regular file")
        if fst.st_uid != os.getuid():
            fail(f"{label} {path} is not owned by you")
        if inside_root:
            if (fst.st_mode & 0o002) != 0:
                fail(f"{label} {path} is writable by others")
        elif (fst.st_mode & 0o022) != 0:
            fail(f"{label} {path} is writable by its group or by others")
        if fst.st_size > MAX_FILE_BYTES:
            fail(f"{label} {path} exceeds maximum allowed size ({MAX_FILE_BYTES} bytes)")
        chunks = []
        total = 0
        while True:
            chunk = os.read(fd, 65536)
            if not chunk:
                break
            total += len(chunk)
            if total > MAX_FILE_BYTES:
                fail(f"{label} {path} exceeds maximum allowed size ({MAX_FILE_BYTES} bytes)")
            chunks.append(chunk)
        return b"".join(chunks)
    finally:
        os.close(fd)


def write_private_bytes(path, data):
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(path, flags, 0o600)
    try:
        fh = os.fdopen(fd, "wb")
    except Exception:
        os.close(fd)
        raise
    with fh:
        fh.write(data)


def reject_dup_pairs(pairs):
    obj = {}
    for k, v in pairs:
        if k in obj:
            fail(f"duplicate key {k!r} in kagent config JSON")
        obj[k] = v
    return obj


def strip_comment(line):
    in_s = False
    in_d = False
    esc = False
    for idx, ch in enumerate(line):
        if in_d:
            if esc:
                esc = False
            elif ch == "\\":
                esc = True
            elif ch == '"':
                in_d = False
        elif in_s:
            if ch == "'":
                in_s = False
        else:
            if ch == '"':
                in_d = True
            elif ch == "'":
                in_s = True
            elif ch == "#" and (idx == 0 or line[idx - 1].isspace()):
                return line[:idx]
    return line


def parse_inline_scalar_list(raw, lineno):
    text = raw.strip()
    if not text.startswith("[") or not text.endswith("]"):
        fail(f"kagent config line {lineno}: malformed inline YAML sequence")
    inner = text[1:-1].strip()
    if not inner:
        return []
    items = []
    cur = []
    in_s = False
    in_d = False
    esc = False
    for ch in inner:
        if in_d:
            cur.append(ch)
            if esc:
                esc = False
            elif ch == "\\":
                esc = True
            elif ch == '"':
                in_d = False
        elif in_s:
            cur.append(ch)
            if ch == "'":
                in_s = False
        else:
            if ch == '"':
                in_d = True
                cur.append(ch)
            elif ch == "'":
                in_s = True
                cur.append(ch)
            elif ch in ("{", "}", "[", "]"):
                fail(f"kagent config line {lineno}: nested flow collections are not permitted")
            elif ch == ",":
                token = "".join(cur).strip()
                if not token:
                    fail(f"kagent config line {lineno}: empty item in inline sequence")
                items.append(parse_yaml_scalar(token, lineno, allow_inline_list=False))
                cur = []
            else:
                cur.append(ch)
    if in_s or in_d:
        fail(f"kagent config line {lineno}: unterminated quote in inline sequence")
    tail = "".join(cur).strip()
    if not tail:
        fail(f"kagent config line {lineno}: trailing comma in inline sequence")
    items.append(parse_yaml_scalar(tail, lineno, allow_inline_list=False))
    return items


def parse_yaml_scalar(val_str, lineno, allow_inline_list=True):
    v = val_str.strip()
    if not v:
        return ""
    if v in ("|", ">", "|-", ">-", "|+", ">+"):
        fail(f"kagent config line {lineno}: block scalars are not permitted")
    if v.startswith("&") or v.startswith("*") or v.startswith("!"):
        fail(f"kagent config line {lineno}: YAML anchors, aliases, and tags are not permitted")
    if v == "?" or v.startswith("? "):
        fail(f"kagent config line {lineno}: complex YAML keys are not permitted")
    if v == "{}":
        return {}
    if v == "[]":
        return []
    if v.startswith("{"):
        fail(f"kagent config line {lineno}: flow-style YAML mappings are not permitted")
    if v.startswith("["):
        if not allow_inline_list:
            fail(f"kagent config line {lineno}: nested flow sequences are not permitted")
        return parse_inline_scalar_list(v, lineno)
    if v[0] == '"':
        if len(v) < 2 or v[-1] != '"':
            fail(f"kagent config line {lineno}: unterminated double-quoted string")
        try:
            out = json.loads(v)
        except json.JSONDecodeError:
            fail(f"kagent config line {lineno}: invalid double-quoted string")
        if not isinstance(out, str):
            fail(f"kagent config line {lineno}: unexpected non-string value")
        return out
    if v[0] == "'":
        if len(v) < 2 or v[-1] != "'":
            fail(f"kagent config line {lineno}: unterminated single-quoted string")
        return v[1:-1].replace("''", "'")
    if v == "null" or v == "~":
        return None
    if v == "true":
        return True
    if v == "false":
        return False
    if INT_RE.fullmatch(v):
        return int(v)
    if FLOAT_RE.fullmatch(v):
        return float(v)
    return v


def try_split_key_value(text, lineno):
    if not text or text[0] in ("{", "[", "&", "*", "!", "?"):
        return None
    in_s = False
    in_d = False
    esc = False
    for idx, ch in enumerate(text):
        if in_d:
            if esc:
                esc = False
            elif ch == "\\":
                esc = True
            elif ch == '"':
                in_d = False
        elif in_s:
            if ch == "'":
                in_s = False
        else:
            if ch == '"':
                in_d = True
            elif ch == "'":
                in_s = True
            elif ch == ":" and (idx + 1 == len(text) or text[idx + 1].isspace()):
                raw_key = text[:idx].strip()
                if not raw_key:
                    fail(f"kagent config line {lineno}: empty key in YAML mapping")
                if raw_key[0] in ('"', "'"):
                    key = parse_yaml_scalar(raw_key, lineno, allow_inline_list=False)
                else:
                    if any(c in raw_key for c in ("{", "}", "[", "]")) or raw_key[0] in ("&", "*", "!", "?"):
                        fail(f"kagent config line {lineno}: unsupported YAML key syntax")
                    key = raw_key
                if not isinstance(key, str) or not key:
                    fail(f"kagent config line {lineno}: invalid key in YAML mapping")
                if key == "<<":
                    fail(f"kagent config line {lineno}: YAML merge keys are not permitted")
                return key, text[idx + 1 :].strip()
    return None


def split_key_value(text, lineno):
    pair = try_split_key_value(text, lineno)
    if pair is None:
        fail(f"kagent config line {lineno}: expected key: value mapping in YAML")
    return pair


def parse_strict_yaml(text):
    tokens = []
    seen_doc_start = False
    seen_doc_end = False
    seen_content = False
    for lineno, raw in enumerate(text.splitlines(), 1):
        if "\t" in raw[: len(raw) - len(raw.lstrip(" \t"))]:
            fail(f"kagent config line {lineno}: tabs are not permitted for indentation")
        stripped_comment = strip_comment(raw).rstrip()
        if not stripped_comment.strip():
            continue
        trimmed = stripped_comment.strip()
        if seen_doc_end:
            fail(f"kagent config line {lineno}: content after YAML document end marker is not permitted")
        if trimmed == "---":
            if seen_content or seen_doc_start:
                fail(f"kagent config line {lineno}: must contain a single YAML document")
            seen_doc_start = True
            continue
        if trimmed == "...":
            seen_doc_end = True
            continue
        seen_content = True
        indent = len(stripped_comment) - len(stripped_comment.lstrip(" "))
        tokens.append((indent, trimmed, lineno))
    if not tokens:
        fail("kagent config is empty")

    pos = 0

    def parse_block(expected_indent):
        nonlocal pos
        if pos >= len(tokens):
            return None
        indent, content, _ = tokens[pos]
        if indent < expected_indent:
            return None
        if content == "-" or content.startswith("- "):
            return parse_seq(indent)
        return parse_map(indent)

    def parse_seq(seq_indent):
        nonlocal pos
        items = []
        while pos < len(tokens):
            indent, content, lineno = tokens[pos]
            if indent < seq_indent:
                break
            if indent > seq_indent:
                fail(f"kagent config line {lineno}: unexpected indentation")
            if not (content == "-" or content.startswith("- ")):
                break
            rest = content[1:].lstrip(" ")
            dash_col = indent
            pos += 1
            if not rest:
                if pos >= len(tokens) or tokens[pos][0] <= dash_col:
                    fail(f"kagent config line {lineno}: empty list item")
                items.append(parse_block(tokens[pos][0]))
            else:
                item_indent = dash_col + (len(content) - len(rest))
                if rest == "-" or rest.startswith("- "):
                    fail(f"kagent config line {lineno}: nested inline sequences are not permitted")
                pair = try_split_key_value(rest, lineno)
                if pair is None:
                    items.append(parse_yaml_scalar(rest, lineno))
                    continue
                key, val_str = pair
                item = {}
                if val_str:
                    item[key] = parse_yaml_scalar(val_str, lineno)
                else:
                    if pos < len(tokens) and tokens[pos][0] > item_indent:
                        item[key] = parse_block(tokens[pos][0])
                    else:
                        item[key] = None
                while pos < len(tokens) and tokens[pos][0] == item_indent:
                    c_indent, c_content, c_line = tokens[pos]
                    if c_content == "-" or c_content.startswith("- "):
                        break
                    pos += 1
                    k2, v2 = split_key_value(c_content, c_line)
                    if k2 in item:
                        fail(f"kagent config line {c_line}: duplicate key {k2!r}")
                    if v2:
                        item[k2] = parse_yaml_scalar(v2, c_line)
                    else:
                        if pos < len(tokens) and tokens[pos][0] > c_indent:
                            item[k2] = parse_block(tokens[pos][0])
                        else:
                            item[k2] = None
                items.append(item)
        return items

    def parse_map(map_indent):
        nonlocal pos
        obj = {}
        while pos < len(tokens):
            indent, content, lineno = tokens[pos]
            if indent < map_indent:
                break
            if indent > map_indent:
                fail(f"kagent config line {lineno}: unexpected indentation")
            if content == "-" or content.startswith("- "):
                break
            pos += 1
            key, val_str = split_key_value(content, lineno)
            if key in obj:
                fail(f"kagent config line {lineno}: duplicate key {key!r}")
            if val_str:
                obj[key] = parse_yaml_scalar(val_str, lineno)
            else:
                if pos < len(tokens) and tokens[pos][0] > map_indent:
                    obj[key] = parse_block(tokens[pos][0])
                elif pos < len(tokens) and tokens[pos][0] == map_indent and (
                    tokens[pos][1] == "-" or tokens[pos][1].startswith("- ")
                ):
                    obj[key] = parse_seq(map_indent)
                else:
                    obj[key] = None
        return obj

    result = parse_block(tokens[0][0])
    if pos != len(tokens):
        fail(f"kagent config line {tokens[pos][2]}: trailing content after document")
    return result


def parse_kagent_config(raw_bytes):
    try:
        text = raw_bytes.decode("utf-8")
    except UnicodeDecodeError:
        fail("kagent config is not valid UTF-8")
    stripped = text.lstrip()
    if not stripped:
        fail("kagent config is empty")
    if stripped.startswith("{"):
        try:
            doc = json.loads(text, object_pairs_hook=reject_dup_pairs)
        except json.JSONDecodeError as exc:
            fail(f"kagent config JSON is invalid at line {exc.lineno} column {exc.colno}")
    else:
        doc = parse_strict_yaml(text)
    if not isinstance(doc, dict):
        fail("kagent config root must be a mapping")
    return doc


def require_kagent_namespace(doc, src):
    # The CLI takes kagent's Helm release namespace from this key, so no chart value shows it, and the
    # base NetworkPolicy selects the controller only in kagent. The CLI knows no other spelling.
    connection = doc.get("connection")
    if connection is None:
        return
    if not isinstance(connection, dict):
        fail(f"kagent scope guard failed: {src}: connection must be a mapping")
    namespace = connection.get("namespace")
    if namespace is not None and namespace != "kagent":
        fail(
            f'kagent scope guard failed: {src}: connection.namespace must be unset or "kagent" '
            f"(got {json.dumps(namespace)}); remove the key or set it to kagent"
        )


def main():
    root, src_cfg, dst_dir = sys.argv[1:4]
    try:
        rst = os.stat(root)
    except OSError as exc:
        fail(f"cannot stat repository root {root}: {exc}")
    root_id = (rst.st_dev, rst.st_ino)

    outer_bytes = read_validated_file(root, root_id, src_cfg, "kagent config")
    doc = parse_kagent_config(outer_bytes)
    require_kagent_namespace(doc, src_cfg)

    src_dir = os.path.dirname(os.path.realpath(src_cfg))
    snap_index = 0

    def snapshot_value_file(entry):
        nonlocal snap_index
        if not isinstance(entry, str) or not entry.strip():
            fail("valuesFiles entries must be non-empty file paths")
        if ".." in entry.split(os.sep):
            fail("valuesFiles entry must not contain '..' path segments")
        resolved = entry if os.path.isabs(entry) else os.path.normpath(os.path.join(src_dir, entry))
        data = read_validated_file(root, root_id, resolved, "valuesFiles entry")
        snap_path = os.path.join(dst_dir, f"values-{snap_index}.yaml")
        snap_index += 1
        write_private_bytes(snap_path, data)
        return snap_path

    def rewrite_node(node):
        if isinstance(node, dict):
            out = {}
            seen_vf = False
            for k, v in node.items():
                if not isinstance(k, str):
                    fail("kagent config mapping keys must be strings")
                if k.replace("_", "").lower() == "valuesfiles":
                    if k not in ("valuesFiles", "values_files"):
                        fail(f"unsupported valuesFiles key spelling {k!r}; use 'valuesFiles' or 'values_files'")
                    if seen_vf:
                        fail("kagent config mapping cannot define both 'valuesFiles' and 'values_files'")
                    seen_vf = True
                    if not isinstance(v, list):
                        fail(f"{k} must be a list of file paths")
                    out[k] = [snapshot_value_file(entry) for entry in v]
                else:
                    out[k] = rewrite_node(v)
            return out
        if isinstance(node, list):
            return [rewrite_node(item) for item in node]
        return node

    rewritten = rewrite_node(doc)
    write_private_bytes(
        os.path.join(dst_dir, "kagent-config.yaml"),
        (json.dumps(rewritten, indent=2) + "\n").encode("utf-8"),
    )


if __name__ == "__main__":
    main()
PY
}

snapshot_kagent_config "$config_src" "$snap_dir"

KAGENT="$(trusted_tool kagent)"
HELM="$(trusted_tool helm)"
KUBECTL="$(trusted_tool kubectl)"

# Link only the sha256-verified helm and kubectl binaries into a private directory and scope
# PATH=$SCRATCH_HOME/bin:$SYSTEM_PATH strictly to the kagent CLI invocations.
bin_dir="$SCRATCH_HOME/bin"
(umask 077 && mkdir "$bin_dir") || die "cannot create private bin directory"
ln -s "$HELM" "$bin_dir/helm"
ln -s "$KUBECTL" "$bin_dir/kubectl"

snap_cfg="$snap_dir/kagent-config.yaml"
plan_dir="$SCRATCH_HOME/plan"

PATH="$bin_dir:$SYSTEM_PATH" OLLAMA_API_KEY=not-a-secret \
  "$KAGENT" --config "$snap_cfg" install --dry-run --output-dir "$plan_dir" >/dev/null ||
  die "kagent install --dry-run failed"

plan_values="$plan_dir/values/kagent.yaml"
[ -f "$plan_values" ] || die "kagent install --dry-run did not produce values/kagent.yaml"

eval_chart="$SCRATCH_HOME/eval-chart"
(umask 077 && mkdir -p "$eval_chart/templates") || die "cannot create auth check chart"
cat >"$eval_chart/Chart.yaml" <<'CHART'
apiVersion: v2
name: drydock-auth-check
version: 0.1.0
CHART
cat >"$eval_chart/templates/check.yaml" <<'CHECK'
{{- $mode := "" -}}
{{- $authority := "" -}}
{{- if and (kindIs "map" .Values.config) (kindIs "map" .Values.config.server) (kindIs "map" .Values.config.server.auth) -}}
  {{- if kindIs "string" .Values.config.server.auth.mode -}}
    {{- $mode = .Values.config.server.auth.mode -}}
  {{- end -}}
  {{- if kindIs "map" .Values.config.server.auth.serviceAccount -}}
    {{- if kindIs "string" .Values.config.server.auth.serviceAccount.authority -}}
      {{- $authority = .Values.config.server.auth.serviceAccount.authority -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- if ne $mode "trusted-proxy" -}}
{{- fail (printf "kagent auth guard failed: config.server.auth.mode must be trusted-proxy (got %q)" $mode) -}}
{{- end -}}
{{- if ne $authority "drydock" -}}
{{- fail (printf "kagent auth guard failed: config.server.auth.serviceAccount.authority must be drydock (got %q)" $authority) -}}
{{- end -}}
{{- /* The kagent chart turns these three keys into the controller's Roles or ClusterRoles. */ -}}
{{- $watch := "null" -}}
{{- if kindIs "map" .Values.global -}}
  {{- $watch = toJson .Values.global.watchNamespaces -}}
{{- end -}}
{{- if ne $watch "[\"kagent\"]" -}}
{{- fail (printf "kagent scope guard failed: global.watchNamespaces must be [\"kagent\"] (got %s)" $watch) -}}
{{- end -}}
{{- /* A present key overrides the list above, and an empty one restores the ClusterRoles. */ -}}
{{- if and (kindIs "map" .Values.rbac) (hasKey .Values.rbac "namespaces") -}}
{{- fail (printf "kagent scope guard failed: rbac.namespaces must be unset (got %s)" (toJson .Values.rbac.namespaces)) -}}
{{- end -}}
{{- /* The chart adds a Role for each namespace here and merges a present key over its own watch list;
     an empty list reaches kagent, which watches every namespace for it. */ -}}
{{- if and (kindIs "map" .Values.config) (kindIs "map" .Values.config.kubernetes) -}}
  {{- if hasKey .Values.config.kubernetes "watchNamespaces" -}}
    {{- $configWatch := toJson .Values.config.kubernetes.watchNamespaces -}}
    {{- if ne $configWatch "[\"kagent\"]" -}}
    {{- fail (printf "kagent scope guard failed: config.kubernetes.watchNamespaces must be unset or [\"kagent\"] (got %s)" $configWatch) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- /* This moves the controller, and the base NetworkPolicy selects it only in kagent. */ -}}
{{- with .Values.namespaceOverride -}}
  {{- if ne (toJson .) "\"kagent\"" -}}
  {{- fail (printf "kagent scope guard failed: namespaceOverride must be unset or \"kagent\" (got %s)" (toJson .)) -}}
  {{- end -}}
{{- end -}}
CHECK

"$HELM" template eval "$eval_chart" -f "$plan_values" >/dev/null ||
  die "kagent effective auth configuration failed validation (requires config.server.auth.mode=trusted-proxy, config.server.auth.serviceAccount.authority=drydock and global.watchNamespaces=[kagent] with no rbac.namespaces)"

use_cluster_kubeconfig

# The controller is selected by an ingress policy before it exists and after the chart is uninstalled.
# NetworkPolicies add up: this one admits no pod, so the chart's kagent-controller peers stay as they are.
log "applying the base NetworkPolicy kagent/kagent-controller-base: it admits no pod to the controller; make profile installs the chart's policy, which admits its callers"
"$KUBECTL" apply --server-side -f - <<'BASE_POLICY' || die "could not apply the controller's base NetworkPolicy kagent-controller-base; kagent was not installed. Fix the kubectl error above and run make install again"
apiVersion: v1
kind: Namespace
metadata:
  name: kagent
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: kagent-controller-base
  namespace: kagent
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: kagent
      app.kubernetes.io/component: controller
  policyTypes:
    - Ingress
  ingress: []
BASE_POLICY

# The CLI demands the variable even for Ollama; this value is a placeholder, not a credential.
PATH="$bin_dir:$SYSTEM_PATH" OLLAMA_API_KEY=not-a-secret \
  "$KAGENT" --config "$snap_cfg" --timeout 20m install
