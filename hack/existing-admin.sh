# shellcheck shell=bash
# Scoped existing- and disposable-cluster admin kubeconfig projection and cluster-marker checks.
# Sourced by hack/lib.sh from use_cluster_kubeconfig / try_cluster_kubeconfig after clean_env.
# Works on bash 3.2; relies only on system /usr/bin/python3 -I -B (no PyYAML) and verified kubectl.
#
# A trust file with an eks object names an EKS cluster and takes the place of a supplied kubeconfig. The projected
# file then holds the one exec entry written here: the aws that use_aws accepted, fixed arguments and variables,
# every one of them a JSON-quoted string. kubectl runs it and keeps the token; no script here reads one.

# _existing_admin_fail MSG: removes any projected kubeconfig, restores the fail-closed ENOTDIR
# KUBECONFIG sentinel, and dies with MSG.
_existing_admin_fail() {
  rm -rf "$SCRATCH_HOME/kube"
  KUBECONFIG="/dev/null/drydock-disabled"
  export KUBECONFIG
  die "$1"
}

# _existing_admin_py SUBCOMMAND ARGS...: shared isolated Python helper. `trust-form` checks the trust and prints
# what it names and the sha256 of the trust bytes it read; `project` refuses other bytes than those and writes the
# kubeconfig (a supplied one, strict 4-field mTLS, or the eks exec entry); `verify-identity` and `verify-marker`
# check what the cluster answers. Sharing one module guarantees identical trust reading and canonical server URL
# normalization across them. The script is python's standard input, so every other input is an argument or a file.
_existing_admin_py() {
  /usr/bin/python3 -I -B - "$@" <<'PY'
import base64
import hashlib
import hmac
import ipaddress
import json
import os
import re
import stat
import sys
import urllib.parse

MAX_FILE_BYTES = 1024 * 1024
HEX64_RE = re.compile(r"[0-9a-f]{64}")
B64_RE = re.compile(r"[A-Za-z0-9+/=]+")
UID_RE = re.compile(r"[A-Za-z0-9._:-]{1,128}")
DNS_LABEL_RE = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")
# The keys of a trust file's eks object, all required and no other allowed. Each pattern must match the whole value.
EKS_KEYS = {
    "cluster_name": re.compile(r"[a-z][a-z0-9-]{2,24}"),
    "region": re.compile(r"[a-z]{2}(-[a-z]+)+-[0-9]"),
    "role_arn": re.compile(r"arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_-]{1,64}"),
    "aws_profile": re.compile(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}"),
    "certificate_authority_data": B64_RE,
}
# An unknown key of eks is named only when it looks like a key, so that a value written as one is not printed.
PLAIN_KEY_RE = re.compile(r"[a-z][a-z_]{0,39}")

FORBIDDEN_CLUSTER_KEYS = {
    "proxy-url",
    "insecure-skip-tls-verify",
    "certificate-authority",
    "tls-server-name",
    "disable-compression",
    "extensions",
}
FORBIDDEN_USER_KEYS = {
    "exec",
    "auth-provider",
    "token",
    "tokenFile",
    "token-file",
    "client-certificate",
    "client-key",
    "username",
    "password",
    "impersonate",
    "impersonate-uid",
    "impersonate-groups",
    "impersonate-user-extra",
    "extensions",
}


def fail(msg):
    sys.stderr.write(msg + "\n")
    sys.exit(1)


def is_inside_root_or_git(path, root_id):
    parent_candidates = [os.path.dirname(os.path.abspath(path))]
    try:
        parent_candidates.append(os.path.realpath(parent_candidates[0]))
    except OSError:
        fail(f"cannot resolve directory of {path}")
    for start in parent_candidates:
        cur = start
        while True:
            try:
                st = os.stat(cur)
            except OSError:
                fail(f"cannot stat directory {cur} while checking {path}")
            if (st.st_dev, st.st_ino) == root_id:
                return "inside the repository"
            if os.path.lexists(os.path.join(cur, ".git")):
                return "inside a git repository"
            nxt = os.path.dirname(cur)
            if nxt == cur:
                break
            cur = nxt
    return None


def is_default_host_kubeconfig(path, real_home):
    default_kc = os.path.join(real_home, ".kube", "config")
    norm_path = os.path.normpath(path)
    if norm_path == os.path.normpath(default_kc):
        return True
    try:
        real_path = os.path.realpath(path)
    except OSError:
        real_path = norm_path
    try:
        real_default = os.path.realpath(default_kc)
    except OSError:
        real_default = default_kc
    if real_path == real_default:
        return True
    try:
        real_kube_dir = os.path.realpath(os.path.join(real_home, ".kube"))
        if os.path.basename(norm_path) == "config" and os.path.realpath(os.path.dirname(norm_path)) == real_kube_dir:
            return True
    except OSError:
        pass
    try:
        st_path = os.lstat(path)
        st_def = os.lstat(default_kc)
        if (st_path.st_dev, st_path.st_ino) == (st_def.st_dev, st_def.st_ino):
            return True
    except OSError:
        pass
    return False


def validate_trust_parent_dir(trust_dir, required):
    try:
        lst = os.lstat(trust_dir)
    except FileNotFoundError:
        if required:
            fail(f"cluster trust directory {trust_dir} does not exist")
        return False
    except OSError as exc:
        fail(f"cannot inspect cluster trust directory {trust_dir}: {exc}")
    if stat.S_ISLNK(lst.st_mode):
        fail(f"cluster trust directory {trust_dir} is a symbolic link")
    if not stat.S_ISDIR(lst.st_mode):
        fail(f"cluster trust directory {trust_dir} is not a directory")
    if lst.st_uid != os.getuid():
        fail(f"cluster trust directory {trust_dir} is not owned by you")
    if (lst.st_mode & 0o022) != 0:
        fail(f"cluster trust directory {trust_dir} is writable by its group or by others")
    return True


def read_private_file(path, label, root_id, real_home, reject_default_kc=False):
    if not path or not isinstance(path, str):
        fail(f"{label} is required")
    if "\x00" in path or "\n" in path or "\r" in path:
        fail(f"{label} contains an invalid control character")
    if not os.path.isabs(path):
        fail(f"{label} must be an absolute path")
    if ".." in path.split(os.sep):
        fail(f"{label} must not contain '..' path segments")
    if reject_default_kc and is_default_host_kubeconfig(path, real_home):
        fail(f"{label} must not use the default host kubeconfig (~/.kube/config)")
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
    if (lst.st_mode & 0o077) != 0:
        fail(f"{label} {path} must not grant group or world permissions (require mode 0600)")
    reason = is_inside_root_or_git(path, root_id)
    if reason:
        fail(f"{label} {path} is {reason}; keep admin trust and kubeconfig files outside every git repository")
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
        if (fst.st_mode & 0o077) != 0:
            fail(f"{label} {path} must not grant group or world permissions (require mode 0600)")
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


def normalize_server_url(raw, label):
    if not isinstance(raw, str) or not raw or len(raw) > 512:
        fail(f"{label} must be a non-empty https:// server URL")
    if any(ch.isspace() or ord(ch) < 0x20 for ch in raw):
        fail(f"{label} contains whitespace or control characters")
    if "?" in raw or "#" in raw:
        fail(f"{label} must be a bare https://host[:port] origin without path, query, or fragment")
    if raw.lower().startswith("https://"):
        pre_auth = raw[8:].split("/", 1)[0]
        if "@" not in pre_auth and ("[" in pre_auth or "]" in pre_auth):
            if not pre_auth.startswith("[") or "]" not in pre_auth:
                fail(f"{label} has a malformed bracketed host")
            close_idx = pre_auth.find("]")
            bracket_inner = pre_auth[1:close_idx]
            tail = pre_auth[close_idx + 1 :]
            if tail == ":":
                fail(f"{label} has an empty port")
            if tail and not (tail.startswith(":") and len(tail) > 1 and tail[1:].isdigit()):
                fail(f"{label} has a malformed bracketed host")
            if "%" in bracket_inner:
                fail(f"{label} must not contain an IPv6 zone identifier")
            try:
                if ipaddress.ip_address(bracket_inner).version != 6:
                    fail(f"{label} bracketed host must be a valid IPv6 literal")
            except ValueError:
                fail(f"{label} bracketed host must be a valid IPv6 literal")
    try:
        parsed = urllib.parse.urlsplit(raw)
    except ValueError:
        fail(f"{label} is not a valid https:// server URL")
    if parsed.scheme.lower() != "https":
        fail(f"{label} must use https://")
    if parsed.username is not None or parsed.password is not None:
        fail(f"{label} must not contain userinfo")
    if parsed.path not in ("", "/") or parsed.query or parsed.fragment:
        fail(f"{label} must be a bare https://host[:port] origin without path, query, or fragment")
    netloc = parsed.netloc
    if netloc.endswith(":"):
        fail(f"{label} has an empty port")
    is_bracketed = "[" in netloc or "]" in netloc
    if is_bracketed:
        if not netloc.startswith("[") or "]" not in netloc:
            fail(f"{label} has a malformed bracketed host")
        close_idx = netloc.find("]")
        tail = netloc[close_idx + 1 :]
        if tail and not (tail.startswith(":") and len(tail) > 1 and tail[1:].isdigit()):
            fail(f"{label} has a malformed bracketed host")
    host = parsed.hostname
    if not host:
        fail(f"{label} is missing a host")
    if "%" in host:
        fail(f"{label} must not contain an IPv6 zone identifier")
    host = host.lower()
    try:
        ip = ipaddress.ip_address(host)
        if is_bracketed and ip.version != 6:
            fail(f"{label} bracketed host must be a valid IPv6 literal")
        canon_ip = (ip.ipv4_mapped or ip) if ip.version == 6 else ip
        host_out = f"[{canon_ip}]" if canon_ip.version == 6 else str(canon_ip)
    except ValueError:
        if is_bracketed:
            fail(f"{label} bracketed host must be a valid IPv6 literal")
        stripped = host.rstrip(".")
        if len(host) - len(stripped) > 1 or not stripped or len(stripped) > 253:
            fail(f"{label} has an invalid hostname")
        labels = stripped.split(".")
        if not all(DNS_LABEL_RE.fullmatch(lbl) for lbl in labels):
            fail(f"{label} has an invalid hostname")
        if labels[-1].isdigit() or labels[-1].startswith("0x"):
            fail(f"{label} has an invalid numeric hostname")
        host_out = stripped
    try:
        port = parsed.port
    except ValueError:
        fail(f"{label} has an invalid port")
    if port is None:
        port = 443
    elif not (1 <= port <= 65535):
        fail(f"{label} has an out-of-range port")
    return f"https://{host_out}:{port}"


def reject_dup_pairs(pairs):
    obj = {}
    for k, v in pairs:
        if k in obj:
            fail("duplicate key in JSON document")
        obj[k] = v
    return obj


def strip_yaml_comment(line):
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


def parse_yaml_scalar(val_str, lineno):
    v = val_str.strip()
    if not v:
        return ""
    if v in ("|", ">", "|-", ">-", "|+", ">+"):
        fail(f"kubeconfig line {lineno}: block scalars are not permitted")
    if v.startswith("&") or v.startswith("*") or v.startswith("!"):
        fail(f"kubeconfig line {lineno}: YAML anchors, aliases, and tags are not permitted")
    if v == "?" or v.startswith("? "):
        fail(f"kubeconfig line {lineno}: complex YAML keys are not permitted")
    if v == "{}":
        return {}
    if v == "[]":
        return []
    if v.startswith("{") or v.startswith("["):
        fail(f"kubeconfig line {lineno}: flow-style YAML collections are not permitted")
    if v[0] == '"':
        if len(v) < 2 or v[-1] != '"':
            fail(f"kubeconfig line {lineno}: unterminated double-quoted string")
        try:
            out = json.loads(v)
        except json.JSONDecodeError:
            fail(f"kubeconfig line {lineno}: invalid double-quoted string")
        if not isinstance(out, str):
            fail(f"kubeconfig line {lineno}: unexpected non-string value")
        return out
    if v[0] == "'":
        if len(v) < 2 or v[-1] != "'":
            fail(f"kubeconfig line {lineno}: unterminated single-quoted string")
        return v[1:-1].replace("''", "'")
    if v == "null" or v == "~":
        return None
    if v == "true":
        return True
    if v == "false":
        return False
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
                    fail(f"kubeconfig line {lineno}: empty key in YAML mapping")
                if raw_key[0] in ('"', "'"):
                    key = parse_yaml_scalar(raw_key, lineno)
                else:
                    if any(c in raw_key for c in ("{", "}", "[", "]")) or raw_key[0] in ("&", "*", "!", "?"):
                        fail(f"kubeconfig line {lineno}: unsupported YAML key syntax")
                    key = raw_key
                if not isinstance(key, str) or not key:
                    fail(f"kubeconfig line {lineno}: invalid key in YAML mapping")
                if key == "<<":
                    fail(f"kubeconfig line {lineno}: YAML merge keys are not permitted")
                return key, text[idx + 1 :].strip()
    return None


def split_key_value(text, lineno):
    pair = try_split_key_value(text, lineno)
    if pair is None:
        fail(f"kubeconfig line {lineno}: expected key: value mapping in YAML")
    return pair


def parse_strict_yaml(text):
    tokens = []
    seen_doc_start = False
    seen_doc_end = False
    seen_content = False
    for lineno, raw in enumerate(text.splitlines(), 1):
        if "\t" in raw[: len(raw) - len(raw.lstrip(" \t"))]:
            fail(f"kubeconfig line {lineno}: tabs are not permitted for indentation")
        stripped_comment = strip_yaml_comment(raw).rstrip()
        if not stripped_comment.strip():
            continue
        trimmed = stripped_comment.strip()
        if seen_doc_end:
            fail(f"kubeconfig line {lineno}: content after YAML document end marker is not permitted")
        if trimmed == "---":
            if seen_content or seen_doc_start:
                fail(f"kubeconfig line {lineno}: must contain a single YAML document")
            seen_doc_start = True
            continue
        if trimmed == "...":
            seen_doc_end = True
            continue
        seen_content = True
        indent = len(stripped_comment) - len(stripped_comment.lstrip(" "))
        tokens.append((indent, trimmed, lineno))
    if not tokens:
        fail("kubeconfig is empty")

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
                fail(f"kubeconfig line {lineno}: unexpected indentation")
            if not (content == "-" or content.startswith("- ")):
                break
            rest = content[1:].lstrip(" ")
            dash_col = indent
            pos += 1
            if not rest:
                if pos >= len(tokens) or tokens[pos][0] <= dash_col:
                    fail(f"kubeconfig line {lineno}: empty list item")
                items.append(parse_block(tokens[pos][0]))
            else:
                item_indent = dash_col + (len(content) - len(rest))
                if rest == "-" or rest.startswith("- "):
                    fail(f"kubeconfig line {lineno}: nested inline sequences are not permitted")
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
                        fail(f"kubeconfig line {c_line}: duplicate key")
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
                fail(f"kubeconfig line {lineno}: unexpected indentation")
            if content == "-" or content.startswith("- "):
                break
            pos += 1
            key, val_str = split_key_value(content, lineno)
            if key in obj:
                fail(f"kubeconfig line {lineno}: duplicate key")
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
        fail(f"kubeconfig line {tokens[pos][2]}: trailing content after document")
    return result


def parse_kubeconfig(raw_bytes):
    try:
        text = raw_bytes.decode("utf-8")
    except UnicodeDecodeError:
        fail("kubeconfig is not valid UTF-8")
    stripped = text.lstrip()
    if not stripped:
        fail("kubeconfig is empty")
    if stripped.startswith("{"):
        try:
            return json.loads(text, object_pairs_hook=reject_dup_pairs)
        except json.JSONDecodeError as exc:
            fail(f"kubeconfig JSON is invalid at line {exc.lineno} column {exc.colno}")
    return parse_strict_yaml(text)


def decode_b64_strict(value, label, source="kubeconfig "):
    if not isinstance(value, str) or not value or not B64_RE.fullmatch(value):
        fail(f"{source}{label} must be valid non-empty base64")
    try:
        decoded = base64.b64decode(value.encode("ascii"), validate=True)
    except Exception:
        fail(f"{source}{label} is not valid base64")
    if not decoded:
        fail(f"{source}{label} decoded to empty bytes")
    return decoded


def render_kubeconfig(server, ca_b64, user):
    """The projected kubeconfig: one cluster, one user and one context, all named drydock."""
    return (
        "apiVersion: v1\n"
        "kind: Config\n"
        "clusters:\n"
        "- name: drydock\n"
        "  cluster:\n"
        f"    server: {server}\n"
        f"    certificate-authority-data: {ca_b64}\n"
        "users:\n"
        "- name: drydock\n"
        "  user:\n"
        f"{user}"
        "contexts:\n"
        "- name: drydock\n"
        "  context:\n"
        "    cluster: drydock\n"
        "    user: drydock\n"
        "current-context: drydock\n"
    )


def eks_exec_user(eks, aws_path, real_home, system_path, scratch_home):
    """The user of an EKS kubeconfig. Every scalar is a JSON string, so no value can add a key."""
    quote = json.dumps
    args = [
        "eks", "get-token",
        "--cluster-name", eks["cluster_name"],
        "--region", eks["region"],
        "--role-arn", eks["role_arn"],
        "--profile", eks["aws_profile"],
        "--output", "json",
    ]
    env = (
        ("HOME", real_home),
        ("PATH", f"{os.path.dirname(aws_path)}:{system_path}"),
        ("AWS_SHARED_CREDENTIALS_FILE", "/dev/null"),
        ("AWS_PAGER", ""),
        ("AWS_CLI_AUTO_PROMPT", "off"),
        ("AWS_CLI_HISTORY_FILE", scratch_home),
    )
    return (
        "    exec:\n"
        f"      apiVersion: {quote('client.authentication.k8s.io/v1beta1')}\n"
        f"      interactiveMode: {quote('Never')}\n"
        f"      command: {quote(aws_path)}\n"
        f"      args: {quote(args)}\n"
        "      env:\n"
    ) + "".join(f"      - {{name: {quote(name)}, value: {quote(value)}}}\n" for name, value in env)


def validate_and_project_kubeconfig(doc, want_server, want_ca_sha256):
    if not isinstance(doc, dict):
        fail("kubeconfig root must be a mapping")
    allowed_top = {"apiVersion", "kind", "clusters", "contexts", "current-context", "users", "preferences"}
    for k in doc:
        if k not in allowed_top:
            fail("kubeconfig contains unsupported top-level key")
    if doc.get("apiVersion") != "v1" or doc.get("kind") != "Config":
        fail("kubeconfig must have apiVersion: v1 and kind: Config")
    prefs = doc.get("preferences")
    if prefs is not None and prefs != {}:
        fail("kubeconfig preferences must be empty")

    clusters = doc.get("clusters")
    if not isinstance(clusters, list) or len(clusters) != 1:
        count = len(clusters) if isinstance(clusters, list) else 0
        fail(f"kubeconfig must define exactly one cluster entry (found {count})")
    c_entry = clusters[0]
    if not isinstance(c_entry, dict) or set(c_entry.keys()) != {"name", "cluster"}:
        fail("kubeconfig cluster entry must contain only 'name' and 'cluster'")
    c_name = c_entry["name"]
    c_obj = c_entry["cluster"]
    if not isinstance(c_name, str) or not c_name or not isinstance(c_obj, dict):
        fail("kubeconfig cluster entry has invalid name or cluster object")
    for k in c_obj:
        if k in FORBIDDEN_CLUSTER_KEYS:
            fail(f"kubeconfig cluster field {k!r} is forbidden")
        if k not in ("server", "certificate-authority-data"):
            fail("kubeconfig cluster contains unsupported field")
    if "server" not in c_obj or "certificate-authority-data" not in c_obj:
        fail("kubeconfig cluster must define both 'server' and 'certificate-authority-data'")
    server = normalize_server_url(c_obj["server"], "kubeconfig cluster.server")
    if server != want_server:
        fail("kubeconfig server does not match trusted api_server")
    ca_b64 = c_obj["certificate-authority-data"]
    ca_bytes = decode_b64_strict(ca_b64, "certificate-authority-data")
    got_ca_sha = hashlib.sha256(ca_bytes).hexdigest()
    if not hmac.compare_digest(got_ca_sha, want_ca_sha256):
        fail("kubeconfig certificate-authority-data sha256 does not match trusted api_ca_sha256")

    users = doc.get("users")
    if not isinstance(users, list) or len(users) != 1:
        count = len(users) if isinstance(users, list) else 0
        fail(f"kubeconfig must define exactly one user entry (found {count})")
    u_entry = users[0]
    if not isinstance(u_entry, dict) or set(u_entry.keys()) != {"name", "user"}:
        fail("kubeconfig user entry must contain only 'name' and 'user'")
    u_name = u_entry["name"]
    u_obj = u_entry["user"]
    if not isinstance(u_name, str) or not u_name or not isinstance(u_obj, dict):
        fail("kubeconfig user entry has invalid name or user object")
    for k in u_obj:
        if k in FORBIDDEN_USER_KEYS:
            fail(f"kubeconfig user field {k!r} is forbidden")
        if k not in ("client-certificate-data", "client-key-data"):
            fail("kubeconfig user contains unsupported field")
    if set(u_obj.keys()) != {"client-certificate-data", "client-key-data"}:
        fail("kubeconfig user must define both 'client-certificate-data' and 'client-key-data'")
    cert_b64 = u_obj["client-certificate-data"]
    key_b64 = u_obj["client-key-data"]
    decode_b64_strict(cert_b64, "client-certificate-data")
    decode_b64_strict(key_b64, "client-key-data")

    contexts = doc.get("contexts")
    cur_ctx = doc.get("current-context")
    if contexts is not None and contexts != []:
        if not isinstance(contexts, list) or len(contexts) != 1:
            count = len(contexts) if isinstance(contexts, list) else 0
            fail(f"kubeconfig must define at most one context entry (found {count})")
        ctx_entry = contexts[0]
        if not isinstance(ctx_entry, dict) or set(ctx_entry.keys()) != {"name", "context"}:
            fail("kubeconfig context entry must contain only 'name' and 'context'")
        ctx_name = ctx_entry["name"]
        ctx_obj = ctx_entry["context"]
        if not isinstance(ctx_name, str) or not ctx_name or not isinstance(ctx_obj, dict):
            fail("kubeconfig context entry has invalid name or context object")
        for k in ctx_obj:
            if k not in ("cluster", "user", "namespace"):
                fail("kubeconfig context contains unsupported field")
        if ctx_obj.get("cluster") != c_name or ctx_obj.get("user") != u_name:
            fail("kubeconfig context does not match its sole cluster and user entries")
        if cur_ctx is not None and cur_ctx != "" and cur_ctx != ctx_name:
            fail("kubeconfig current-context does not match its sole context entry")
    elif cur_ctx is not None and cur_ctx != "":
        fail("kubeconfig sets current-context without a matching context entry")

    user = f"    client-certificate-data: {cert_b64}\n    client-key-data: {key_b64}\n"
    return render_kubeconfig(server, ca_b64, user), server


def parse_trust_json(raw_bytes, label):
    try:
        doc = json.loads(raw_bytes.decode("utf-8"), object_pairs_hook=reject_dup_pairs)
    except Exception:
        fail(f"{label} is not valid JSON")
    if not isinstance(doc, dict):
        fail(f"{label} must be a JSON object")
    return doc


def write_private_file(path, text):
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(path, flags, 0o600)
    try:
        fh = os.fdopen(fd, "wb")
    except Exception:
        os.close(fd)
        raise
    with fh:
        fh.write(text.encode("utf-8"))


def validate_eks(trust, label, api_ca_sha):
    """The eks object of a trust file, checked against the closed key set and against the trust's CA and server."""
    eks = trust["eks"]
    if not isinstance(eks, dict):
        fail(f"{label} eks must be an object")
    for key in eks:
        if key not in EKS_KEYS:
            shown = key if PLAIN_KEY_RE.fullmatch(key) else "<key>"
            fail(f"{label} eks.{shown} is not a known key")
    for key, pattern in EKS_KEYS.items():
        if key not in eks:
            fail(f"{label} eks.{key} is required")
        if not isinstance(eks[key], str) or not pattern.fullmatch(eks[key]):
            fail(f"{label} eks.{key} is malformed")
    ca = decode_b64_strict(eks["certificate_authority_data"], "certificate_authority_data", f"{label} eks.")
    if not hmac.compare_digest(hashlib.sha256(ca).hexdigest(), api_ca_sha):
        fail(f"{label} eks.certificate_authority_data does not match api_ca_sha256")
    endpoint = r"https://[0-9A-Fa-f]{32}\.[a-z0-9]{2,4}\." + re.escape(eks["region"]) + r"\.eks\.amazonaws\.com"
    if not re.fullmatch(endpoint, trust["api_server"]):
        fail(f"{label} api_server is not an EKS endpoint of the region in eks.region")
    return eks


def read_trust_file(path, label, root_id, real_home, read_sha):
    """The bytes of a trust file and their sha256. With read_sha, the sha256 that an earlier read gave, other bytes
    are refused before anything else is made of them."""
    trust_bytes = read_private_file(path, label, root_id, real_home)
    got_sha = hashlib.sha256(trust_bytes).hexdigest()
    if read_sha is not None and not hmac.compare_digest(got_sha, read_sha):
        fail("the trust file changed while it was read; run this again")
    return trust_bytes, got_sha


def load_trust(mode, root, real_home, drydock_kc, disp_trust_file, disp_trust_sha, read_sha=None):
    """Reads and checks the trust that mode names:
    (root_id, api_server, api_ca_sha, kc_path, cluster_uid, eks, trust_sha).

    eks is None for a trust file without an eks object, and kc_path is then the kubeconfig to project. With an eks
    object there is no kubeconfig to project, and naming one is refused. trust_sha is the sha256 of the trust file's
    bytes, and read_sha is that of an earlier read, which these bytes must equal."""
    try:
        rst = os.stat(root)
    except OSError as exc:
        fail(f"cannot stat repository root {root}: {exc}")
    root_id = (rst.st_dev, rst.st_ino)

    trust_dir = os.path.join(real_home, ".config", "drydock")
    persistent_trust_path = os.path.join(trust_dir, "cluster-trust.json")
    kc_path = ""
    cluster_uid = ""
    eks = None
    no_kubeconfig = "DRYDOCK_KUBECONFIG is required when DRYDOCK_PLATFORM=existing"

    if mode == "existing":
        if not drydock_kc and not os.path.lexists(persistent_trust_path):
            fail(no_kubeconfig)
        validate_trust_parent_dir(trust_dir, required=True)
        trust_bytes, trust_sha = read_trust_file(
            persistent_trust_path, "cluster trust file", root_id, real_home, read_sha
        )
        trust = parse_trust_json(trust_bytes, persistent_trust_path)
        api_server = normalize_server_url(trust.get("api_server"), "cluster-trust.json api_server")
        api_ca_sha = trust.get("api_ca_sha256")
        if not isinstance(api_ca_sha, str) or not HEX64_RE.fullmatch(api_ca_sha):
            fail("cluster-trust.json api_ca_sha256 must be 64 lowercase hex characters")
        if "eks" in trust:
            eks = validate_eks(trust, "cluster-trust.json", api_ca_sha)
            if drydock_kc:
                fail("cluster-trust.json has an eks object, so DRYDOCK_KUBECONFIG must be unset")
        elif not drydock_kc:
            fail(no_kubeconfig)
        else:
            kc_path = drydock_kc
    elif mode == "disposable":
        if not disp_trust_file:
            fail("DRYDOCK_DISPOSABLE_TRUST_FILE is required when DRYDOCK_PLATFORM=disposable")
        if not disp_trust_sha or not HEX64_RE.fullmatch(disp_trust_sha):
            fail("DRYDOCK_DISPOSABLE_TRUST_SHA256 must be 64 lowercase hex characters when DRYDOCK_PLATFORM=disposable")
        trust_bytes, trust_sha = read_trust_file(
            disp_trust_file, "disposable trust file", root_id, real_home, read_sha
        )
        if not hmac.compare_digest(trust_sha, disp_trust_sha):
            fail("DRYDOCK_DISPOSABLE_TRUST_FILE sha256 does not match DRYDOCK_DISPOSABLE_TRUST_SHA256")
        trust = parse_trust_json(trust_bytes, disp_trust_file)
        api_server = normalize_server_url(trust.get("api_server"), "disposable trust api_server")
        api_ca_sha = trust.get("api_ca_sha256")
        if not isinstance(api_ca_sha, str) or not HEX64_RE.fullmatch(api_ca_sha):
            fail("disposable trust api_ca_sha256 must be 64 lowercase hex characters")
        if "eks" in trust:
            eks = validate_eks(trust, "disposable trust", api_ca_sha)
            if "kubeconfig_path" in trust:
                fail("disposable trust has an eks object, so kubeconfig_path must be absent")
        else:
            kc_path = trust.get("kubeconfig_path")
            if not isinstance(kc_path, str) or not kc_path:
                fail("disposable trust kubeconfig_path is required")
        cluster_uid = trust.get("cluster_uid")
        if not isinstance(cluster_uid, str) or not UID_RE.fullmatch(cluster_uid):
            fail("disposable trust cluster_uid must be a non-empty identifier")
        if validate_trust_parent_dir(trust_dir, required=False) and os.path.lexists(persistent_trust_path):
            p_bytes = read_private_file(persistent_trust_path, "persistent cluster trust file", root_id, real_home)
            p_trust = parse_trust_json(p_bytes, persistent_trust_path)
            p_server_raw = p_trust.get("api_server")
            p_server = normalize_server_url(p_server_raw, "persistent cluster-trust.json api_server") if p_server_raw else ""
            p_ca_sha = p_trust.get("api_ca_sha256", "")
            if p_ca_sha != "" and (not isinstance(p_ca_sha, str) or not HEX64_RE.fullmatch(p_ca_sha)):
                fail("persistent cluster-trust.json api_ca_sha256 must be 64 lowercase hex characters")
            if p_server == api_server or (p_ca_sha and hmac.compare_digest(p_ca_sha, api_ca_sha)):
                fail("disposable trust collides with enrolled persistent cluster-trust.json; refusing to target persistent cluster")
    else:
        fail("unsupported existing-admin mode")
    return root_id, api_server, api_ca_sha, kc_path, cluster_uid, eks, trust_sha


def cmd_trust_form(args):
    if len(args) != 6:
        fail("internal error: invalid argument count to existing-admin trust reader")
    *_, eks, trust_sha = load_trust(*args)
    print(f"eks {eks['aws_profile']} {trust_sha}" if eks else f"kubeconfig {trust_sha}")


def cmd_project(args):
    if len(args) != 12:
        fail("internal error: invalid argument count to existing-admin projector")
    mode, root, real_home, out_cfg, out_meta, drydock_kc, disp_trust_file, disp_trust_sha = args[:8]
    aws_path, system_path, scratch_home, read_sha = args[8:]
    root_id, api_server, api_ca_sha, kc_path, cluster_uid, eks, _ = load_trust(
        mode, root, real_home, drydock_kc, disp_trust_file, disp_trust_sha, read_sha
    )
    meta = {"api_server": api_server, "cluster_uid": cluster_uid}

    if eks is None:
        kc_bytes = read_private_file(kc_path, "kubeconfig", root_id, real_home, reject_default_kc=True)
        doc = parse_kubeconfig(kc_bytes)
        projected, meta["api_server"] = validate_and_project_kubeconfig(doc, api_server, api_ca_sha)
    else:
        if not os.path.isabs(aws_path) or any(ch.isspace() or not ch.isprintable() for ch in aws_path):
            fail("the aws path must be absolute with no whitespace or control character")
        user = eks_exec_user(eks, aws_path, real_home, system_path, scratch_home)
        projected = render_kubeconfig(api_server, eks["certificate_authority_data"], user)
        arn = eks["role_arn"].split(":")
        meta["eks"] = {
            "account": arn[4],
            "role_name": arn[5].split("/", 1)[1],
            "aws_profile": eks["aws_profile"],
        }

    write_private_file(out_cfg, projected)
    write_private_file(out_meta, json.dumps(meta))


def unique_pairs(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ValueError("duplicate key")
    return obj


def cmd_verify_identity(args):
    """whoami_path holds what `kubectl auth whoami -o json` printed. The cluster must see the trusted role."""
    if len(args) != 2:
        fail("internal error: invalid argument count to EKS identity verifier")
    meta_path, whoami_path = args
    with open(meta_path, "r", encoding="utf-8") as fh:
        eks = json.load(fh)["eks"]
    refusal = "the cluster sees this sign-in as another identity than the trusted role"
    try:
        with open(whoami_path, "rb") as fh:
            doc = json.loads(fh.read(MAX_FILE_BYTES).decode("utf-8"), object_pairs_hook=unique_pairs)
        username = doc["status"]["userInfo"]["username"]
    except Exception:
        fail(refusal)
    prefix = f"arn:aws:sts::{eks['account']}:assumed-role/{eks['role_name']}/"
    if not isinstance(username, str) or not username.startswith(prefix):
        fail(refusal)
    session = username[len(prefix):]
    if not session or "/" in session:
        fail(refusal)


def cmd_verify_marker(args):
    if len(args) != 2:
        fail("internal error: invalid argument count to disposable marker verifier")
    meta_path, marker_path = args
    with open(meta_path, "r", encoding="utf-8") as fh:
        meta = json.load(fh)
    try:
        with open(marker_path, "r", encoding="utf-8") as fh:
            cm = json.load(fh)
    except Exception:
        fail("invalid kube-system/drydock-e2e-disposable ConfigMap JSON")

    if not isinstance(cm, dict) or cm.get("kind") != "ConfigMap":
        fail("kube-system/drydock-e2e-disposable is not a ConfigMap")
    md = cm.get("metadata") or {}
    if md.get("name") != "drydock-e2e-disposable" or md.get("namespace") != "kube-system":
        fail("unexpected metadata on disposable cluster marker ConfigMap")
    data = cm.get("data")
    if not isinstance(data, dict):
        fail("kube-system/drydock-e2e-disposable ConfigMap has no data map")

    if data.get("mode") != "disposable":
        fail("kube-system/drydock-e2e-disposable must set mode=disposable")
    disp_val = data.get("disposable")
    if disp_val is not None and disp_val != "true":
        fail("kube-system/drydock-e2e-disposable has invalid disposable flag")

    want_uid = meta.get("cluster_uid", "")
    if not want_uid or data.get("cluster_uid") != want_uid:
        fail("kube-system/drydock-e2e-disposable cluster_uid does not match disposable trust file")

    cm_server = data.get("api_server")
    if cm_server is not None:
        if not isinstance(cm_server, str):
            fail("kube-system/drydock-e2e-disposable api_server must be a string")
        canon_cm_server = normalize_server_url(cm_server, "kube-system/drydock-e2e-disposable api_server")
        if canon_cm_server != meta.get("api_server", ""):
            fail("kube-system/drydock-e2e-disposable api_server does not match disposable trust file")


def main():
    if len(sys.argv) < 2:
        fail("internal error: missing existing-admin subcommand")
    sub = sys.argv[1]
    if sub == "trust-form":
        cmd_trust_form(sys.argv[2:])
    elif sub == "project":
        cmd_project(sys.argv[2:])
    elif sub == "verify-identity":
        cmd_verify_identity(sys.argv[2:])
    elif sub == "verify-marker":
        cmd_verify_marker(sys.argv[2:])
    else:
        fail("internal error: unknown existing-admin subcommand")


if __name__ == "__main__":
    main()
PY
}

# _existing_admin_redact: the first four lines of standard input, without the ARNs, account IDs and EKS tokens
# that an error may quote. It reads all of its input, so no writer sees a closed pipe.
_existing_admin_redact() {
  sed -E -e '5,$d' -e 's/arn:[A-Za-z0-9_-]*:[^[:space:]"'\'']*/<arn>/g' -e 's/k8s-aws-v1\.[A-Za-z0-9_.=-]*/<token>/g' -e 's/[0-9]{12}/<account>/g'
}

# _existing_admin_verify_identity KUBECTL DIR META PROFILE: asks the cluster who the EKS sign-in is, in the first
# request that reaches it, and returns only for the trusted role. kubectl gets the token from aws; no script does.
# A sign-in that has lapsed is the operator's to renew (exit 2).
_existing_admin_verify_identity() {
  local kubectl="$1" dir="$2" meta="$3" profile="$4" rc=0 said="" line
  local answer="$dir/whoami.json" err="$dir/whoami.err"
  "$kubectl" auth whoami -o json >"$answer" 2>"$err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    said="$(cat "$err" 2>/dev/null || true)"
    if aws_signin_lapsed "$said"; then
      rm -rf "$SCRATCH_HOME/kube"
      KUBECONFIG="/dev/null/drydock-disabled"
      export KUBECONFIG
      log "error: the AWS sign-in for profile $profile is missing or has lapsed; sign in again (for IAM Identity Center: aws sso login --profile $profile) and rerun"
      exit 2
    fi
    printf '%s\n' "$said" | _existing_admin_redact | while IFS= read -r line; do log "kubectl: $line"; done
    _existing_admin_fail "could not confirm the EKS identity"
  fi
  if ! _existing_admin_py verify-identity "$meta" "$answer" 2>"$err"; then
    said="$(cat "$err" 2>/dev/null || true)"
    _existing_admin_fail "${said:-could not confirm the EKS identity}"
  fi
  rm -f "$answer" "$err"
}

# use_existing_cluster_kubeconfig: validates trust & kubeconfig, writes a projected 0600 kubeconfig
# under $SCRATCH_HOME/kube/config, verifies the EKS identity (a trust with an eks object) and the
# cluster-side disposable marker invariant via verified kubectl, and exports KUBECONFIG.
use_existing_cluster_kubeconfig() {
  local mode="${DRYDOCK_PLATFORM-}" dir cfg meta err kubectl marker_out form form_shape trust_sha aws_profile="" aws_path=""
  case "$mode" in
    existing | disposable) ;;
    *) die "use_existing_cluster_kubeconfig requires DRYDOCK_PLATFORM=existing or disposable" ;;
  esac
  [ -n "${SCRATCH_HOME-}" ] && [ -n "${REAL_HOME-}" ] || die "use_existing_cluster_kubeconfig must run after clean_env"
  dir="$SCRATCH_HOME/kube"
  (umask 077 && mkdir -p "$dir") || die "cannot create a private directory for the kubeconfig"
  cfg="$dir/config"
  meta="$dir/meta.json"
  err="$dir/project.err"

  if ! form="$(_existing_admin_py trust-form "$mode" "$ROOT" "$REAL_HOME" \
    "${DRYDOCK_KUBECONFIG-}" "${DRYDOCK_DISPOSABLE_TRUST_FILE-}" "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}" 2>"$err")"; then
    form="$(cat "$err" 2>/dev/null || true)"
    _existing_admin_fail "${form:-existing-cluster trust validation failed}"
  fi
  # The answer has one shape: the form, with the profile of an eks object, and the sha256 of the trust bytes read.
  form_shape='^(kubeconfig|eks ([A-Za-z0-9_][A-Za-z0-9_.-]{0,63})) ([0-9a-f]{64})$'
  [[ "$form" =~ $form_shape ]] || _existing_admin_fail "existing-cluster trust validation failed"
  # Taken at once: the functions below match patterns of their own.
  aws_profile="${BASH_REMATCH[2]}"
  trust_sha="${BASH_REMATCH[3]}"
  if [ -n "$aws_profile" ]; then
    # For the messages of use_aws only: what needs aws, where its setup is described and the profile to sign in to.
    AWS_PURPOSE="the EKS sign-in" AWS_GUIDE=docs/eks.md AWS_PROFILE="$aws_profile" use_aws
    refuse_aws_alias eks
    aws_path="$AWS"
  fi

  if ! _existing_admin_py project "$mode" "$ROOT" "$REAL_HOME" "$cfg" "$meta" \
    "${DRYDOCK_KUBECONFIG-}" "${DRYDOCK_DISPOSABLE_TRUST_FILE-}" "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}" \
    "$aws_path" "$SYSTEM_PATH" "$SCRATCH_HOME" "$trust_sha" 2>"$err"; then
    local msg
    msg="$(cat "$err" 2>/dev/null || true)"
    _existing_admin_fail "${msg:-existing-cluster kubeconfig validation failed}"
  fi
  rm -f "$err"

  kubectl="$(trusted_tool kubectl)"
  KUBECONFIG="$cfg"
  export KUBECONFIG
  [ -z "$aws_path" ] || _existing_admin_verify_identity "$kubectl" "$dir" "$meta" "$aws_profile"

  if [ "$mode" = existing ]; then
    local krc=0
    marker_out="$("$kubectl" -n kube-system get configmap drydock-e2e-disposable --ignore-not-found -o name 2>/dev/null)" || krc=$?
    if [ "$krc" -ne 0 ]; then
      _existing_admin_fail "cannot verify kube-system/drydock-e2e-disposable marker on existing cluster (kubectl exited $krc)"
    fi
    if [ -n "$marker_out" ]; then
      _existing_admin_fail "refusing existing-cluster admin against a disposable cluster (kube-system/drydock-e2e-disposable is present)"
    fi
  else
    local krc=0
    marker_out="$("$kubectl" -n kube-system get configmap drydock-e2e-disposable -o json 2>/dev/null)" || krc=$?
    if [ "$krc" -ne 0 ]; then
      _existing_admin_fail "disposable cluster marker kube-system/drydock-e2e-disposable is missing or unreadable (kubectl exited $krc)"
    fi
    local marker_file="$dir/marker.json"
    (umask 077 && printf '%s\n' "$marker_out" >"$marker_file")
    if ! _existing_admin_py verify-marker "$meta" "$marker_file" 2>"$err"; then
      local msg
      msg="$(cat "$err" 2>/dev/null || true)"
      _existing_admin_fail "${msg:-disposable cluster marker verification failed}"
    fi
    rm -f "$err" "$marker_file"
  fi
  rm -f "$meta"
}
