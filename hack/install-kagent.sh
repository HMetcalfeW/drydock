#!/bin/bash -p
# Installs kagent and Substrate into the drydock cluster with the sha256-verified CLI, in these steps:
#   1. Snapshot the config and every valuesFiles entry once into private scratch storage. A symlink, a file
#      others can write, an untracked or ignored file under $ROOT (a tracked file may be 0664, as under
#      umask 002) and a connection.namespace other than kagent, which moves the release, are refused.
#      Kagent's list gets, first, the images that install/oci-digests.txt records.
#   2. Pull the six upstream charts by the recorded digests, pin Substrate's images in the unpacked copies
#      and point the snapshot at the copies.
#   3. Offline, on those copies: `kagent install --dry-run`; then require of its values
#      config.server.auth.mode=trusted-proxy, config.server.auth.serviceAccount.authority=drydock and a
#      controller whose rights stop at namespace kagent (global.watchNamespaces=[kagent], no rbac.namespaces
#      key, config.kubernetes.watchNamespaces unset or [kagent], namespaceOverride unset, empty or kagent),
#      and of the charts rendered with them that every image is named by digest.
#   4. Only then reach the cluster (use_cluster_kubeconfig): apply the kagent Namespace and the controller's
#      deny-all base NetworkPolicy, delete Substrate's Job ate-system/rustfs-bucket-init when its image is not
#      the one of the rendered chart (a Job cannot be upgraded), and install that exact snapshot.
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
chart_dir="$SCRATCH_HOME/charts"
(umask 077 && mkdir "$chart_dir") || die "cannot create private chart directory"

# snapshot_kagent_config SRC_CONFIG SNAP_DIR: validates SRC_CONFIG and every referenced
# valuesFiles entry (non-symlink regular file owned by user; if inside $ROOT, git-tracked and
# not world-writable so umask-002 0664 checkouts work; if external, not group/world-writable)
# and materializes an immutable canonical JSON copy with rewritten paths. In that copy every chart
# repository is CHART_DIR; SNAP_DIR/chart-sources lists where each chart is to be pulled from.
snapshot_kagent_config() {
  local src="$1" dst_dir="$2"
  /usr/bin/python3 -I -B - "$ROOT" "$src" "$dst_dir" "$chart_dir" "$KAGENT_VERSION" "$SUBSTRATE_VERSION" <<'PY'
import json
import os
import re
import stat
import subprocess
import sys

MAX_FILE_BYTES = 1024 * 1024
INT_RE = re.compile(r"-?(?:0|[1-9][0-9]*)")
FLOAT_RE = re.compile(r"-?(?:0|[1-9][0-9]*)\.[0-9]+(?:[eE][+-]?[0-9]+)?")
# No "@": a repository with user information would put a credential in helm's arguments.
REPOSITORY_RE = re.compile(r"oci://[A-Za-z0-9._:/\[\]-]+")
KAGENT_CHARTS = "oci://ghcr.io/kagent-dev/kagent/helm"
SUBSTRATE_CHARTS = "oci://ghcr.io/kagent-dev/substrate/helm"
DIGEST_RE = re.compile(r"[^@]+@sha256:[0-9a-f]{64}")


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


def use_local_charts(doc, chart_dir, images, kagent_version, substrate_version):
    """Points the config's chart repositories at chart_dir, puts the values file IMAGES first in kagent's
    list and returns where each chart comes from."""
    install = doc.get("install")
    if install is None:
        install = doc["install"] = {}
    if not isinstance(install, dict):
        fail("install in the kagent config must be a mapping")
    # The CLI applies PostgreSQL from a manifest of its own, so no chart shows this image.
    for key in ("bundledPostgresImage", "bundled_postgres_image"):
        image = install.get(key)
        if image is not None and not (isinstance(image, str) and DIGEST_RE.fullmatch(image)):
            fail(f"install.{key} must name its image by digest (...@sha256:<64 hex>); remove the key to use the CLI's, which has one")

    def section(names, pin, var):
        present = [name for name in names if name in install]
        if len(present) > 1:
            fail(f"kagent config cannot define both install.{present[0]} and install.{present[1]}")
        key = present[0] if present else names[0]
        value = install.get(key)
        if value is None:
            return key, {}
        if not isinstance(value, dict):
            fail(f"install.{key} must be a mapping")
        version = value.get("version")
        if version is not None and version != pin:
            fail(
                f"install.{key}.version is {version!r}, but drydock installs {pin} "
                f"({var} in install/versions.env); remove it or set it to \"{pin}\""
            )
        repo = value.get("repository")
        if repo is not None and not (isinstance(repo, str) and REPOSITORY_RE.fullmatch(repo)):
            # The value is not echoed: a repository with user information would be a credential.
            fail(f"install.{key}.repository must be an oci:// repository without user information, such as a mirror of upstream's")
        return key, value

    kagent_key, kagent = section(("kagent",), kagent_version, "KAGENT_VERSION")
    substrate_key, substrate = section(("substrate",), substrate_version, "SUBSTRATE_VERSION")
    atelet_key, atelet = section(("atelet",), substrate_version, "SUBSTRATE_VERSION")
    podcert_key, podcert = section(("podCertificate", "pod_certificate"), substrate_version, "SUBSTRATE_VERSION")

    kagent_repo = (kagent.get("repository") or KAGENT_CHARTS).rstrip("/")
    substrate_repo = (substrate.get("repository") or SUBSTRATE_CHARTS).rstrip("/")
    atelet_repo = (atelet.get("repository") or substrate_repo).rstrip("/")
    podcert_repo = (podcert.get("repository") or substrate_repo).rstrip("/")

    # First in the list: it wins over what the CLI sets, and any later file of the operator's wins over it.
    files = "values_files" if "values_files" in kagent else "valuesFiles"
    install[kagent_key] = dict(kagent, repository=chart_dir, **{files: [images] + kagent.get(files, [])})
    install[substrate_key] = dict(substrate, repository=chart_dir)
    # Without a repository of their own, atelet and podCertificate take Substrate's.
    for key, value in ((atelet_key, atelet), (podcert_key, podcert)):
        if "repository" in value:
            install[key] = {k: v for k, v in value.items() if k != "repository"}

    return [
        ("kagent-crds", kagent_repo),
        ("kagent", kagent_repo),
        ("substrate-crds", substrate_repo),
        ("substrate", substrate_repo),
        ("substrate-atelet", atelet_repo),
        ("substrate-podcert", podcert_repo),
    ]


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
    root, src_cfg, dst_dir, chart_dir, kagent_version, substrate_version = sys.argv[1:7]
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
    images = os.path.join(dst_dir, "images.yaml")
    sources = use_local_charts(rewritten, chart_dir, images, kagent_version, substrate_version)
    write_private_bytes(
        os.path.join(dst_dir, "chart-sources"),
        "".join(f"{chart} {repo}\n" for chart, repo in sources).encode("utf-8"),
    )
    write_private_bytes(
        os.path.join(dst_dir, "kagent-config.yaml"),
        (json.dumps(rewritten, indent=2) + "\n").encode("utf-8"),
    )


if __name__ == "__main__":
    main()
PY
}

# pin_substrate_images CHART: Substrate's chart has one image.tag for all its images, so values cannot pin them.
# Each `image:` line its componentImage helper builds takes the digest recorded for that image. Any other use
# of the helper, or none at all, is a chart this does not understand.
pin_substrate_images() {
  local templates="$chart_dir/$1/templates" file name names digest left pinned=0
  for file in "$templates"/*.yaml; do
    [ -f "$file" ] || continue
    names="$(sed -n 's/^ *image: {{ include "[a-z]*\.componentImage" (list "\([a-z0-9-]*\)" \.) }}$/\1/p' "$file")"
    for name in $names; do
      digest="$(oci_digest "ghcr.io/kagent-dev/substrate/$name:v$SUBSTRATE_VERSION")"
      sed "s/^\( *image: {{ include \"[a-z]*\.componentImage\" (list \"$name\" \.) }}\)\$/\1@$digest/" "$file" >"$file.pinned"
      mv "$file.pinned" "$file"
      pinned=1
    done
  done
  left="$(grep -r -h --exclude='*.tpl' 'componentImage' "$templates" |
    grep -v '^ *image: {{ include "[a-z]*\.componentImage" (list "[a-z0-9-]*" \.) }}@sha256:[0123456789abcdef]\{64\}$' || true)"
  [ "$pinned" -eq 1 ] && [ -z "$left" ] ||
    die "unexpected shape of chart $1: its image lines cannot all be pinned by digest; nothing was installed. Adapt pin_substrate_images in hack/install-kagent.sh to this chart. Lines left: ${left:-<no image line found>}"
}

# replace_bucket_init_job MANIFEST: Substrate's chart 1.1.0 names its one-time bucket Job rustfs-bucket-init, with no
# Helm hook or TTL, and a Job's spec.template cannot change, so an upgrade with another AWS CLI image stops at "field
# is immutable" (kagent-dev/substrate#158). This deletes the cluster's Job when its image is not that of the same Job
# in MANIFEST, the substrate chart rendered with the dry run's values; kagent install creates it again, and it creates
# the bucket only if that is missing. Remove this once the pinned chart names the Job by a hash of its spec.
replace_bucket_init_job() {
  local job=rustfs-bucket-init want have
  want="$(printf '%s\n' "$1" | awk -v job="$job" '
    function end_doc() { if (is_job && named) print image; is_job = named = meta = 0; image = "" }
    { gsub(/[\042\047]/, "") }
    /^---/ { end_doc() }
    /^[^[:space:]#]/ { meta = /^metadata:/ }
    /^kind:[[:space:]]+Job[[:space:]]*$/ { is_job = 1 }
    meta && $0 ~ ("^  name:[[:space:]]+" job "[[:space:]]*$") { named = 1 }
    /^[[:space:]]*(-[[:space:]]+)?image:[[:space:]]/ { image = image (image == "" ? "" : " ") $NF }
    END { end_doc() }')"
  [ -n "$want" ] || return 0
  # A missing Job, or namespace, is empty output and exit 0; any other failure of the read is not.
  have="$("$KUBECTL" -n ate-system get job "$job" --ignore-not-found -o 'jsonpath={.spec.template.spec.containers[*].image}')" ||
    die "could not read the Job ate-system/$job; kagent was not installed. Fix the kubectl error above and run make install again"
  [ -n "$have" ] && [ "$have" != "$want" ] || return 0
  log "replacing the Job ate-system/$job: its image is $have, the chart's is $want, and a Job's template cannot be changed; the new Job creates the bucket only if it is missing"
  "$KUBECTL" -n ate-system delete job "$job" --timeout=2m >/dev/null ||
    die "could not delete the Job ate-system/$job; kagent was not installed. Fix the kubectl error above and run make install again"
}

# The controller's and the worker's image, by their recorded digests, as values.
controller_digest="$(oci_digest "ghcr.io/kagent-dev/kagent/controller:$KAGENT_VERSION")"
worker="ghcr.io/kagent-dev/substrate/ateworker-gvisor:v$SUBSTRATE_VERSION"
worker_digest="$(oci_digest "$worker")"
cat >"$snap_dir/images.yaml" <<VALUES
controller:
  image:
    tag: "$KAGENT_VERSION@$controller_digest"
substrateWorkerPool:
  workerImage: "$worker@$worker_digest"
VALUES

snapshot_kagent_config "$config_src" "$snap_dir"

KAGENT="$(trusted_tool kagent)"
HELM="$(trusted_tool helm)"
KUBECTL="$(trusted_tool kubectl)"

# The six charts the CLI installs, pulled by the digests recorded for upstream's references, from upstream or
# from the mirror the config names. helm refuses bytes that do not have the digest. The dry run, the auth guard
# and the install below all read these copies.
while read -r chart repository; do
  case "$chart" in
    kagent | kagent-crds) path=kagent-dev/kagent version="$KAGENT_VERSION" ;;
    *) path=kagent-dev/substrate version="$SUBSTRATE_VERSION" ;;
  esac
  digest="$(oci_digest "ghcr.io/$path/helm/$chart:$version")"
  "$HELM" pull "$repository/$chart@$digest" --version "$version" --untar --untardir "$chart_dir" </dev/null >/dev/null ||
    die "could not pull $repository/$chart@$digest, the digest install/oci-digests.txt records; nothing was installed. Check that the registry answers and holds these bytes (a mirror must copy them unchanged), then run make install again"
  case "$chart" in
    substrate | substrate-atelet | substrate-podcert) pin_substrate_images "$chart" ;;
  esac
done <"$snap_dir/chart-sources"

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

# An operator's values can name any image, or leave one by tag: render what the plan would install and read it.
by_tag=""
substrate_manifest=""
for chart in kagent substrate substrate-atelet substrate-podcert; do
  rendered="$("$HELM" template "$chart" "$chart_dir/$chart" -f "$plan_dir/values/$chart.yaml" </dev/null)" ||
    die "could not render chart $chart with the values of the dry run; nothing was installed. Fix the helm error above and run make install again"
  [ "$chart" != substrate ] || substrate_manifest="$rendered"
  images="$(printf '%s\n' "$rendered" |
    sed -E -n 's/^[[:space:]]*(-[[:space:]]+)?(image|workerImage|guestImage):[[:space:]]+//p' |
    sed -e 's/[[:space:]]*$//' -e "s/^[\"']//" -e "s/[\"']\$//" -e '/^$/d' | LC_ALL=C sort -u)"
  [ -n "$images" ] ||
    die "chart $chart renders no image with the values of the dry run, so its digests cannot be checked; nothing was installed"
  while read -r image; do
    [[ "$image" =~ @sha256:[0123456789abcdef]{64}$ ]] || by_tag="$by_tag
  $image (chart $chart)"
  done <<<"$images"
done
[ -z "$by_tag" ] ||
  die "these images have no digest, so they would be pulled by tag:$by_tag
Nothing was installed. Name each by digest (...@sha256:<64 hex>) in your values file, or turn that component off (ui.enabled: false turns off the UI), and run make install again"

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

replace_bucket_init_job "$substrate_manifest"

# The CLI demands the variable even for Ollama; this value is a placeholder, not a credential.
PATH="$bin_dir:$SYSTEM_PATH" OLLAMA_API_KEY=not-a-secret \
  "$KAGENT" --config "$snap_cfg" --timeout 20m install
