#!/usr/bin/env python3
"""Drydock cancel-aware serial 2025-11-25/2025-06-18 MCP stdio bridge & trust helper.

Stdlib-only, Python 3.9+ / LibreSSL 2.8.3 compatible (runs under /usr/bin/python3 -I -B).
Zero workload-repo or cluster-kit hardcoded domains/IPs: all name constraints are parsed
dynamically from the single-cert Offline Edge Root CA PEM.
"""
from __future__ import annotations

import argparse
import base64
import binascii
import errno
import fcntl
import hashlib
import hmac
import http.client
import ipaddress
import json
import math
import os
import pwd
import queue
import re
import secrets
import select
import signal
import socket
import ssl
import stat
import subprocess
import sys
import threading
import time
import urllib.parse
from typing import Any, Dict, List, NamedTuple, Optional, Set, Tuple

SUPPORTED_PROTOCOLS = ("2025-11-25", "2025-06-18")
READ_ONLY_TOOLS = frozenset(
    {"list_agents", "prepare_invoke", "find_invocation", "list_sessions", "list_tasks", "get_task"}
)
MAX_RESPONSE_BYTES = 8 * 1024 * 1024  # 8 MiB hard cap
MAX_STDIN_LINE_BYTES = 1024 * 1024  # 1 MiB (4x gateway 256 KiB cap)
MAX_PENDING_CALLS = 64
MAX_CA_FILE_BYTES = 1 * 1024 * 1024
MAX_TRUST_FILE_BYTES = 64 * 1024
MAX_HELPER_FILE_BYTES = 16 * 1024 * 1024
MAX_GEN_FILE_BYTES = 128
HELPER_MAX_OUTPUT_BYTES = 16 * 1024
HELPER_DEADLINE_SECS = 30.0
HTTP_TIMEOUT_SECS = 120.0
TOKEN_REFRESH_MARGIN_SECS = 120.0  # > Drydock RequestTimeout (90s)
KILL_GRACE_SECS = 1.0
CONNECT_POLL_SLICE_SECS = 0.025
EDGE_HEADER_NAME = "X-Drydock-Edge"
EDGE_HEADER_VALUE = "agentgateway"
DEFAULT_SYSTEM_PATH = "/usr/bin:/bin:/usr/sbin:/sbin"

_DNS_LABEL_RE = re.compile(r"\A[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?\Z")
_LOWER_DNS_LABEL_RE = re.compile(r"\A[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\Z")
_ACCEPTANCE_ID_RE = re.compile(r"\Adrydock-acceptance-[0-9a-f]{32}\Z")
_BEARER_TOKEN_RE = re.compile(r"\A[\x21-\x7e]+\Z")
_BEARER_CHALLENGE_RE = re.compile(r"\Abearer(?:[ \t].*)?\Z", re.IGNORECASE)
_HEX64_RE = re.compile(r"\A[0-9a-f]{64}\Z")
_GEN_LINE_RE = re.compile(r"\Ageneration=([1-9][0-9]*)\n\Z")
_INODE_RE = re.compile(r"\A([0-9]+):([0-9]+)\Z")

_REMOTE_ENTRY_REQUIRED_KEYS = frozenset(
    {"ca_path", "ca_sha256", "token_helper_path", "token_helper_sha256", "generation"}
)
_REMOTE_ENTRY_ALLOWED_KEYS = _REMOTE_ENTRY_REQUIRED_KEYS | frozenset({"disabled"})
_DISPOSABLE_REQUIRED_KEYS = _REMOTE_ENTRY_REQUIRED_KEYS | frozenset({"gateway_url"})
_DISPOSABLE_ALLOWED_KEYS = _DISPOSABLE_REQUIRED_KEYS | frozenset(
    {
        "disabled",
        "api_server",
        "api_ca_sha256",
        "kubeconfig_path",
        "cluster_uid",
        "orchestration_values_path",
        "orchestration_values_sha256",
    }
)

_SENSITIVE_PARTS = frozenset(
    {
        "..",
        ".git",
        ".aws",
        ".ssh",
        ".gnupg",
        ".kube",
        ".docker",
        ".netrc",
        ".npmrc",
        ".pypirc",
        "credentials",
        "credentials.json",
        "kubeconfig",
        "id_rsa",
        "id_ed25519",
        "secrets",
        "secret.yml",
        "secret.yaml",
        "secrets.yml",
        "secrets.yaml",
    }
)
_SENSITIVE_SUFFIXES = (".env", ".pem", ".key", ".p12", ".pfx", ".tfstate", ".tfvars")

# Exact 7-tool schema parity with drydock/internal/orchestration/mcp.go + async_mcp.go
# (go-sdk@v1.9.1 / jsonschema-go@v0.4.3). Verified live in hack/remote_bridge_test.go.
STATIC_TOOLS: List[Dict[str, Any]] = [
    {
        "annotations": {"idempotentHint": True, "readOnlyHint": True},
        "description": "Find a prepared async invocation by receipt without dispatching or spending. Returns the task handle or outcome_unknown when reconciliation cannot prove a unique match.",
        "inputSchema": {
            "additionalProperties": False,
            "properties": {
                "agent": {
                    "additionalProperties": False,
                    "description": "Canonical agent object copied verbatim from prepare_invoke.",
                    "properties": {
                        "name": {"type": "string"},
                        "namespace": {"type": "string"},
                    },
                    "required": ["namespace", "name"],
                    "type": "object",
                },
                "expected_content_sha256": {
                    "description": "Message content SHA-256 copied verbatim from prepare_invoke.",
                    "type": "string",
                },
                "expected_principal_fingerprint": {
                    "description": "Principal fingerprint copied verbatim from prepare_invoke.",
                    "type": "string",
                },
                "message_id": {
                    "description": "Server-prepared ddm- message_id copied verbatim from prepare_invoke.",
                    "type": "string",
                },
                "session_id": {
                    "description": "Session ID copied from prepare_invoke for continuations; omit or leave empty for fresh invocations.",
                    "type": "string",
                },
            },
            "required": [
                "message_id",
                "agent",
                "expected_principal_fingerprint",
                "expected_content_sha256",
            ],
            "type": "object",
        },
        "name": "find_invocation",
        "outputSchema": {
            "additionalProperties": False,
            "properties": {
                "context_id": {"type": "string"},
                "kind": {"type": "string"},
                "message_id": {"type": "string"},
                "session_id": {"type": "string"},
                "state": {"type": "string"},
                "task_id": {"type": "string"},
            },
            "required": [
                "kind",
                "session_id",
                "context_id",
                "task_id",
                "message_id",
                "state",
            ],
            "type": "object",
        },
    },
    {
        "annotations": {"idempotentHint": True, "readOnlyHint": True},
        "description": "Read one task in your session.",
        "inputSchema": {
            "additionalProperties": False,
            "properties": {
                "from_item": {"type": "integer"},
                "max_bytes": {"type": "integer"},
                "session_id": {"type": "string"},
                "task_id": {"type": "string"},
            },
            "required": ["session_id", "task_id"],
            "type": "object",
        },
        "name": "get_task",
    },
    {
        "description": "Send text to an admitted agent or continue your session. Set return_immediately=true with a message_id from prepare_invoke for async dispatch; on outcome_unknown or an ambiguous failure, reconcile read-only with find_invocation before retrying.",
        "inputSchema": {
            "additionalProperties": False,
            "properties": {
                "agent": {
                    "additionalProperties": False,
                    "properties": {
                        "name": {"type": "string"},
                        "namespace": {"type": "string"},
                    },
                    "required": ["namespace", "name"],
                    "type": ["null", "object"],
                },
                "message": {"type": "string"},
                "message_id": {"type": "string"},
                "return_immediately": {
                    "description": "When true, dispatch asynchronously using a server-prepared message_id from prepare_invoke and return immediately.",
                    "type": "boolean",
                },
                "session_id": {"type": "string"},
            },
            "required": ["message"],
            "type": "object",
        },
        "name": "invoke_agent",
    },
    {
        "annotations": {"idempotentHint": True, "readOnlyHint": True},
        "description": "List agents admitted at this endpoint.",
        "inputSchema": {
            "additionalProperties": False,
            "properties": {"namespace": {"type": "string"}},
            "type": "object",
        },
        "name": "list_agents",
        "outputSchema": {
            "additionalProperties": False,
            "properties": {
                "agents": {
                    "items": {
                        "additionalProperties": False,
                        "properties": {
                            "name": {"type": "string"},
                            "namespace": {"type": "string"},
                        },
                        "required": ["namespace", "name"],
                        "type": "object",
                    },
                    "type": ["null", "array"],
                }
            },
            "required": ["agents"],
            "type": "object",
        },
    },
    {
        "annotations": {"idempotentHint": True, "readOnlyHint": True},
        "description": "List your sessions for a selected agent.",
        "inputSchema": {
            "additionalProperties": False,
            "properties": {
                "agent": {
                    "additionalProperties": False,
                    "properties": {
                        "name": {"type": "string"},
                        "namespace": {"type": "string"},
                    },
                    "required": ["namespace", "name"],
                    "type": "object",
                },
                "all_states": {"type": "boolean"},
                "page_size": {"type": "integer"},
                "page_token": {"type": "string"},
            },
            "required": ["agent"],
            "type": "object",
        },
        "name": "list_sessions",
    },
    {
        "annotations": {"idempotentHint": True, "readOnlyHint": True},
        "description": "List tasks in your session.",
        "inputSchema": {
            "additionalProperties": False,
            "properties": {
                "max_bytes": {"type": "integer"},
                "page_size": {"type": "integer"},
                "page_token": {"type": "string"},
                "session_id": {"type": "string"},
            },
            "required": ["session_id"],
            "type": "object",
        },
        "name": "list_tasks",
    },
    {
        "annotations": {"idempotentHint": False, "readOnlyHint": True},
        "description": "Prepare a server-validated message ID and receipt for an asynchronous agent invocation.",
        "inputSchema": {
            "additionalProperties": False,
            "properties": {
                "agent": {
                    "additionalProperties": False,
                    "properties": {
                        "name": {"type": "string"},
                        "namespace": {"type": "string"},
                    },
                    "required": ["namespace", "name"],
                    "type": ["null", "object"],
                },
                "message": {"type": "string"},
                "session_id": {"type": "string"},
            },
            "required": ["message"],
            "type": "object",
        },
        "name": "prepare_invoke",
        "outputSchema": {
            "additionalProperties": False,
            "properties": {
                "agent": {
                    "additionalProperties": False,
                    "properties": {
                        "name": {"type": "string"},
                        "namespace": {"type": "string"},
                    },
                    "required": ["namespace", "name"],
                    "type": "object",
                },
                "content_sha256": {"type": "string"},
                "expires_at": {"type": "string"},
                "message_id": {"type": "string"},
                "origin": {"type": "string"},
                "principal_fingerprint": {"type": "string"},
                "session_id": {"type": "string"},
                "session_mode": {"type": "string"},
            },
            "required": [
                "message_id",
                "origin",
                "principal_fingerprint",
                "agent",
                "session_mode",
                "content_sha256",
                "expires_at",
            ],
            "type": "object",
        },
    },
]


# ---------------------------------------------------------------------------
# Strict JSON helpers & coded errors (never leak raw payloads/paths)
# ---------------------------------------------------------------------------


class CertConstraintError(ValueError):
    """Raised when CA or leaf DER fails strict Name Constraints checks."""


class TrustError(ValueError):
    """Raised when trust file, CA, or token helper validation fails."""


class PRReviewPathError(ValueError):
    """Raised when a pr-review receipt path or .gen sidecar fails validation."""


class BridgeCodedError(RuntimeError):
    """Error carrying a fixed, bounded JSON-RPC code and sanitized message."""

    def __init__(self, code: int, public_message: str) -> None:
        super().__init__(public_message)
        self.code = code
        self.public_message = public_message


class TokenHelperError(BridgeCodedError):
    def __init__(self, public_message: str = "token helper failed") -> None:
        super().__init__(-32000, public_message)


class TrustGenerationError(BridgeCodedError):
    def __init__(self, public_message: str = "trust generation changed") -> None:
        super().__init__(-32000, public_message)


class UpstreamTooLargeError(BridgeCodedError):
    def __init__(self) -> None:
        super().__init__(-32000, "upstream response too large")


class UpstreamTimeoutError(BridgeCodedError):
    def __init__(self) -> None:
        super().__init__(-32000, "upstream request timed out")


class UpstreamEdgeError(BridgeCodedError):
    def __init__(self) -> None:
        super().__init__(-32000, "upstream edge header invalid")


class UpstreamResponse(NamedTuple):
    status: int
    content_types: List[str]
    edge_values: List[str]
    www_authenticate: List[str]
    body: bytes


class ResolvedTrust(NamedTuple):
    origin: str
    host: str
    port: int
    ca_path: str
    ca_sha256: str
    ca_bytes: bytes
    token_helper_path: str
    token_helper_sha256: str
    generation: int
    trust_file: str


def _reject_json_constant(token: str) -> Any:
    raise ValueError(f"forbidden JSON constant: {token}")


def _reject_dup_pairs(pairs: List[Tuple[str, Any]]) -> Dict[str, Any]:
    obj: Dict[str, Any] = {}
    for k, v in pairs:
        if k in obj:
            raise ValueError("duplicate key in JSON document")
        obj[k] = v
    return obj


def strict_json_loads(raw: str) -> Any:
    return json.loads(
        raw,
        parse_constant=_reject_json_constant,
        object_pairs_hook=_reject_dup_pairs,
    )


def strict_json_dumps(obj: Any) -> str:
    return json.dumps(obj, separators=(",", ":"), ensure_ascii=True, allow_nan=False)


# ---------------------------------------------------------------------------
# Origin normalization (strips :443, matching gateway-client.sh & prreview)
# ---------------------------------------------------------------------------


def _is_valid_dns_name(name: str, *, allow_leading_dot: bool = False) -> bool:
    if not name or not name.isascii():
        return False
    check = name[1:] if (allow_leading_dot and name.startswith(".")) else name
    if not check or len(check) > 253:
        return False
    return all(bool(_DNS_LABEL_RE.fullmatch(label)) for label in check.split("."))


def normalize_gateway_origin(origin: str) -> Tuple[str, str, int]:
    """Normalize a bare HTTPS gateway origin, stripping :443.

    Returns (canonical_url, connect_sni_host, port).
    """
    if not isinstance(origin, str) or not origin or len(origin) > 512:
        raise ValueError("origin must be a non-empty HTTPS URL")
    if any(ord(c) <= 0x20 or ord(c) >= 0x7F for c in origin):
        raise ValueError("origin contains invalid characters")
    if "?" in origin or "#" in origin or ";" in origin:
        raise ValueError("origin must not contain query, fragment, or parameters")
    parsed = urllib.parse.urlsplit(origin)
    if parsed.scheme.lower() != "https":
        raise ValueError("origin scheme must be https")
    if parsed.username is not None or parsed.password is not None or "@" in parsed.netloc:
        raise ValueError("origin must not contain userinfo")
    if parsed.path not in ("", "/") or parsed.query or parsed.fragment:
        raise ValueError("origin must not contain a path")
    netloc = parsed.netloc
    if not netloc or netloc.endswith(":"):
        raise ValueError("origin missing host or has empty port")

    is_bracketed = "[" in netloc or "]" in netloc
    port_str: Optional[str] = None
    if is_bracketed:
        if not netloc.startswith("[") or "]" not in netloc:
            raise ValueError("origin has malformed bracketed host")
        close_idx = netloc.find("]")
        raw_host = netloc[1:close_idx]
        tail = netloc[close_idx + 1:]
        if "%" in raw_host:
            raise ValueError("origin must not contain IPv6 zone identifier")
        if tail:
            if not (tail.startswith(":") and len(tail) > 1 and tail[1:].isdigit()):
                raise ValueError("origin has invalid port")
            port_str = tail[1:]
        try:
            ipv6 = ipaddress.IPv6Address(raw_host)
        except ValueError as exc:
            raise ValueError("origin bracketed host must be a valid IPv6 literal") from exc
        if ipv6.ipv4_mapped is not None:
            sni_host = f"::ffff:{ipv6.ipv4_mapped}"
        else:
            sni_host = str(ipv6)
        host_out = f"[{sni_host}]"
    else:
        if ":" in netloc:
            raw_host, port_str = netloc.split(":", 1)
            if not port_str or not port_str.isdigit():
                raise ValueError("origin has invalid port")
        else:
            raw_host = netloc
        lower_host = raw_host.lower()
        stripped = lower_host[:-1] if lower_host.endswith(".") else lower_host
        if not stripped or len(stripped) > 253 or stripped.endswith("."):
            raise ValueError("origin hostname is invalid")
        if not all(bool(_LOWER_DNS_LABEL_RE.fullmatch(lbl)) for lbl in stripped.split(".")):
            raise ValueError("origin hostname is invalid")
        sni_host = lower_host
        host_out = lower_host

    if port_str is None:
        port = 443
    else:
        stripped_port = port_str.lstrip("0")
        if not stripped_port or len(stripped_port) > 5:
            raise ValueError("origin port out of range")
        port = int(stripped_port)
        if port < 1 or port > 65535:
            raise ValueError("origin port out of range")

    canonical = f"https://{host_out}" if port == 443 else f"https://{host_out}:{port}"
    return canonical, sni_host, port


# Keep alias for existing Stage 0 unit tests
validate_origin = normalize_gateway_origin


def validate_acceptance_id(acceptance_id: Optional[str]) -> Optional[str]:
    if acceptance_id is None or acceptance_id == "":
        return None
    if not _ACCEPTANCE_ID_RE.fullmatch(acceptance_id):
        raise ValueError("acceptance-id must match ^drydock-acceptance-[0-9a-f]{32}$")
    return acceptance_id


# ---------------------------------------------------------------------------
# Trust file, CA file, and token helper validation (single source of truth)
# ---------------------------------------------------------------------------


def _get_root_id(root: str) -> Tuple[int, int]:
    if not root or not os.path.isabs(root):
        raise TrustError("repository root must be an absolute path")
    try:
        st = os.stat(root)
    except OSError as exc:
        raise TrustError("cannot stat repository root") from exc
    return (st.st_dev, st.st_ino)


def _default_real_home() -> str:
    return pwd.getpwuid(os.getuid()).pw_dir


def _check_abs_no_dotdot(path: Any, label: str) -> str:
    if not isinstance(path, str) or not path:
        raise TrustError(f"{label} is required")
    if "\x00" in path or "\n" in path or "\r" in path:
        raise TrustError(f"{label} contains control characters")
    if not os.path.isabs(path):
        raise TrustError(f"{label} must be an absolute path")
    if ".." in path.split(os.sep):
        raise TrustError(f"{label} must not contain '..' path segments")
    return path


def _is_inside_root_or_git(path: str, root_id: Tuple[int, int]) -> Optional[str]:
    parent = os.path.dirname(os.path.abspath(path))
    candidates = [parent]
    try:
        real_parent = os.path.realpath(parent)
        if real_parent != parent:
            candidates.append(real_parent)
    except OSError as exc:
        raise TrustError("cannot resolve parent directory") from exc
    for start in candidates:
        cur = start
        while True:
            try:
                st = os.stat(cur)
            except OSError as exc:
                raise TrustError("cannot stat parent directory") from exc
            if (st.st_dev, st.st_ino) == root_id:
                return "inside the repository"
            if os.path.lexists(os.path.join(cur, ".git")):
                return "inside a git repository"
            nxt = os.path.dirname(cur)
            if nxt == cur:
                break
            cur = nxt
    return None


def _validate_private_dir(dir_path: str, label: str) -> None:
    try:
        lst = os.lstat(dir_path)
    except FileNotFoundError as exc:
        raise TrustError(f"{label} does not exist") from exc
    except OSError as exc:
        raise TrustError(f"cannot inspect {label}") from exc
    if stat.S_ISLNK(lst.st_mode):
        raise TrustError(f"{label} must not be a symbolic link")
    if not stat.S_ISDIR(lst.st_mode):
        raise TrustError(f"{label} must be a directory")
    if lst.st_uid != os.getuid():
        raise TrustError(f"{label} is not owned by the current user")
    if (lst.st_mode & 0o022) != 0:
        raise TrustError(f"{label} must not be writable by group or others")


def read_private_0600_file(
    path: str,
    label: str,
    *,
    root_id: Optional[Tuple[int, int]],
    max_bytes: int,
    check_outside_git: bool = True,
) -> bytes:
    path = _check_abs_no_dotdot(path, label)
    try:
        lst = os.lstat(path)
    except FileNotFoundError as exc:
        raise TrustError(f"{label} does not exist") from exc
    except OSError as exc:
        raise TrustError(f"cannot inspect {label}") from exc
    if stat.S_ISLNK(lst.st_mode):
        raise TrustError(f"{label} must not be a symbolic link")
    if not stat.S_ISREG(lst.st_mode):
        raise TrustError(f"{label} must be a regular file")
    if lst.st_uid != os.getuid():
        raise TrustError(f"{label} is not owned by the current user")
    if (lst.st_mode & 0o777) != 0o600:
        raise TrustError(f"{label} must have mode 0600")
    if check_outside_git:
        assert root_id is not None
        reason = _is_inside_root_or_git(path, root_id)
        if reason:
            raise TrustError(f"{label} is {reason}; keep trust and CA files outside every git repository")
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(path, flags)
    except OSError as exc:
        raise TrustError(f"cannot open {label}") from exc
    try:
        fst = os.fstat(fd)
        if not stat.S_ISREG(fst.st_mode):
            raise TrustError(f"{label} must be a regular file")
        if fst.st_uid != os.getuid():
            raise TrustError(f"{label} is not owned by the current user")
        if (fst.st_mode & 0o777) != 0o600:
            raise TrustError(f"{label} must have mode 0600")
        if fst.st_size > max_bytes:
            raise TrustError(f"{label} exceeds maximum size")
        chunks: List[bytes] = []
        total = 0
        while True:
            chunk = os.read(fd, 65536)
            if not chunk:
                break
            total += len(chunk)
            if total > max_bytes:
                raise TrustError(f"{label} exceeds maximum size")
            chunks.append(chunk)
        return b"".join(chunks)
    finally:
        os.close(fd)


def _validate_helper_ancestors(parent: str) -> None:
    norm_parent = os.path.normpath(re.sub(r"^/+", "/", parent))
    try:
        pst = os.lstat(norm_parent)
    except FileNotFoundError as exc:
        raise TrustError("token_helper_path parent directory does not exist") from exc
    except OSError as exc:
        raise TrustError("cannot inspect token_helper_path parent directory") from exc
    if stat.S_ISLNK(pst.st_mode) or not stat.S_ISDIR(pst.st_mode):
        raise TrustError("token_helper_path parent must be a real directory")

    try:
        real_parent = os.path.realpath(norm_parent)
    except OSError as exc:
        raise TrustError("cannot resolve token_helper_path parent directory") from exc

    uid = os.getuid()
    starts = [norm_parent]
    if real_parent != norm_parent:
        starts.append(real_parent)

    seen: Set[str] = set()
    for start in starts:
        cur = start
        while True:
            if cur not in seen:
                seen.add(cur)
                try:
                    st = os.lstat(cur)
                except FileNotFoundError as exc:
                    raise TrustError("token_helper_path parent directory does not exist") from exc
                except OSError as exc:
                    raise TrustError("cannot inspect token_helper_path parent directory") from exc
                if st.st_uid not in (uid, 0):
                    raise TrustError("token_helper_path parent directory is not owned by the current user or root")
                if stat.S_ISLNK(st.st_mode):
                    if st.st_uid != 0:
                        raise TrustError("token_helper_path ancestor must not be a non-root symbolic link")
                elif stat.S_ISDIR(st.st_mode):
                    if (st.st_mode & 0o022) != 0 and not (
                        st.st_uid == 0 and bool(st.st_mode & stat.S_ISVTX)
                    ):
                        raise TrustError("token_helper_path parent directory must not be writable by group or others")
                else:
                    raise TrustError("token_helper_path ancestor must be a directory")
            nxt = os.path.dirname(cur)
            if nxt == cur:
                break
            cur = nxt


def validate_token_helper(
    path: str,
    expected_sha256: str,
    *,
    root: str,
    require_disposable: bool,
) -> str:
    path = _check_abs_no_dotdot(path, "token_helper_path")
    parent = os.path.dirname(path) or "/"
    _validate_helper_ancestors(parent)
    try:
        lst = os.lstat(path)
    except FileNotFoundError as exc:
        raise TrustError("token_helper_path does not exist") from exc
    except OSError as exc:
        raise TrustError("cannot inspect token_helper_path") from exc
    if stat.S_ISLNK(lst.st_mode):
        raise TrustError("token_helper_path must not be a symbolic link")
    if not stat.S_ISREG(lst.st_mode):
        raise TrustError("token_helper_path must be a regular file")
    if lst.st_uid != os.getuid():
        raise TrustError("token_helper_path is not owned by the current user")
    if (lst.st_mode & 0o022) != 0:
        raise TrustError("token_helper_path must not be writable by group or others")
    if (lst.st_mode & 0o100) == 0:
        raise TrustError("token_helper_path must be executable by owner")

    if require_disposable:
        want_disp = os.path.realpath(os.path.join(root, "hack", "disposable-token-helper.sh"))
        got_disp = os.path.realpath(path)
        if got_disp != want_disp:
            raise TrustError("disposable token_helper_path must resolve to hack/disposable-token-helper.sh")

    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(path, flags)
    except OSError as exc:
        raise TrustError("cannot open token_helper_path") from exc
    try:
        fst = os.fstat(fd)
        if not stat.S_ISREG(fst.st_mode):
            raise TrustError("token_helper_path must be a regular file")
        if fst.st_uid != os.getuid():
            raise TrustError("token_helper_path is not owned by the current user")
        if (fst.st_mode & 0o022) != 0:
            raise TrustError("token_helper_path must not be writable by group or others")
        if (fst.st_mode & 0o100) == 0:
            raise TrustError("token_helper_path must be executable by owner")
        if fst.st_size > MAX_HELPER_FILE_BYTES:
            raise TrustError("token_helper_path exceeds maximum size")
        h = hashlib.sha256()
        total = 0
        while True:
            chunk = os.read(fd, 65536)
            if not chunk:
                break
            total += len(chunk)
            if total > MAX_HELPER_FILE_BYTES:
                raise TrustError("token_helper_path exceeds maximum size")
            h.update(chunk)
        got_sha = h.hexdigest()
    finally:
        os.close(fd)
    if not hmac.compare_digest(got_sha, expected_sha256):
        raise TrustError("token_helper_path sha256 mismatch")
    return path


def _validate_trust_entry_fields(entry: Any, *, allowed_keys: frozenset, required_keys: frozenset, label: str) -> Dict[str, Any]:
    if not isinstance(entry, dict):
        raise TrustError(f"{label} must be a JSON object")
    keys = set(entry.keys())
    unknown = keys - allowed_keys
    if unknown:
        raise TrustError(f"{label} contains unsupported key(s)")
    missing = required_keys - keys
    if missing:
        raise TrustError(f"{label} is missing required key(s)")

    ca_path = _check_abs_no_dotdot(entry["ca_path"], f"{label} ca_path")
    helper_path = _check_abs_no_dotdot(entry["token_helper_path"], f"{label} token_helper_path")
    ca_sha = entry["ca_sha256"]
    if not isinstance(ca_sha, str) or not _HEX64_RE.fullmatch(ca_sha):
        raise TrustError(f"{label} ca_sha256 must be 64 lowercase hex characters")
    helper_sha = entry["token_helper_sha256"]
    if not isinstance(helper_sha, str) or not _HEX64_RE.fullmatch(helper_sha):
        raise TrustError(f"{label} token_helper_sha256 must be 64 lowercase hex characters")
    gen = entry["generation"]
    if not isinstance(gen, int) or isinstance(gen, bool) or gen < 1:
        raise TrustError(f"{label} generation must be a positive integer")
    disabled = entry.get("disabled", False)
    if not isinstance(disabled, bool):
        raise TrustError(f"{label} disabled must be a boolean")
    return {
        "ca_path": ca_path,
        "ca_sha256": ca_sha,
        "token_helper_path": helper_path,
        "token_helper_sha256": helper_sha,
        "generation": gen,
        "disabled": disabled,
    }


def _validate_disposable_optional_fields(doc: Dict[str, Any]) -> None:
    for str_key in ("api_server", "kubeconfig_path", "cluster_uid", "orchestration_values_path"):
        if str_key in doc and (not isinstance(doc[str_key], str) or not doc[str_key]):
            raise TrustError(f"disposable trust {str_key} must be a non-empty string")
    for sha_key in ("api_ca_sha256", "orchestration_values_sha256"):
        if sha_key in doc:
            val = doc[sha_key]
            if not isinstance(val, str) or not _HEX64_RE.fullmatch(val):
                raise TrustError(f"disposable trust {sha_key} must be 64 lowercase hex characters")


def _write_private_0600_bytes(dest: str, data: bytes) -> None:
    dest = _check_abs_no_dotdot(dest, "copy_ca_to")
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(dest, flags, 0o600)
    try:
        os.fchmod(fd, 0o600)
        view = memoryview(data)
        written = 0
        while written < len(view):
            written += os.write(fd, view[written:])
    finally:
        os.close(fd)


def resolve_remote_trust(
    *,
    platform: str,
    root: str,
    real_home: str,
    raw_origin: str,
    disposable_trust_file: Optional[str] = None,
    disposable_trust_sha256: Optional[str] = None,
    env_token_helper: Optional[str] = None,
    env_gateway_ca: Optional[str] = None,
    copy_ca_to: Optional[str] = None,
) -> ResolvedTrust:
    if platform not in ("kind", "existing", "disposable"):
        raise TrustError("invalid DRYDOCK_PLATFORM")
    root_id = _get_root_id(root)
    try:
        canon_origin, sni_host, port = normalize_gateway_origin(raw_origin)
    except ValueError as exc:
        raise TrustError(f"invalid gateway origin: {exc}") from exc

    if platform == "disposable":
        if not disposable_trust_file:
            raise TrustError("DRYDOCK_DISPOSABLE_TRUST_FILE is required when DRYDOCK_PLATFORM=disposable")
        if not disposable_trust_sha256 or not _HEX64_RE.fullmatch(disposable_trust_sha256):
            raise TrustError("DRYDOCK_DISPOSABLE_TRUST_SHA256 must be 64 lowercase hex characters")
        trust_file = disposable_trust_file
        raw_bytes = read_private_0600_file(
            trust_file,
            "disposable trust file",
            root_id=root_id,
            max_bytes=MAX_TRUST_FILE_BYTES,
            check_outside_git=True,
        )
        got_trust_sha = hashlib.sha256(raw_bytes).hexdigest()
        if not hmac.compare_digest(got_trust_sha, disposable_trust_sha256):
            raise TrustError("DRYDOCK_DISPOSABLE_TRUST_FILE sha256 mismatch")
        try:
            doc = strict_json_loads(raw_bytes.decode("utf-8", errors="strict"))
        except Exception as exc:
            raise TrustError("disposable trust file is not valid strict JSON") from exc
        parsed = _validate_trust_entry_fields(
            doc,
            allowed_keys=_DISPOSABLE_ALLOWED_KEYS,
            required_keys=_DISPOSABLE_REQUIRED_KEYS,
            label="disposable trust file",
        )
        _validate_disposable_optional_fields(doc)
        try:
            enrolled_origin, _, _ = normalize_gateway_origin(doc["gateway_url"])
        except ValueError as exc:
            raise TrustError("disposable trust gateway_url is invalid") from exc
        if enrolled_origin != canon_origin:
            raise TrustError("origin is not enrolled in disposable trust file")
        if parsed["disabled"]:
            raise TrustError("origin enrollment is disabled")
    else:
        trust_dir = os.path.join(real_home, ".config", "drydock")
        _validate_private_dir(trust_dir, "remote trust directory")
        trust_file = os.path.join(trust_dir, "remote-trust.json")
        raw_bytes = read_private_0600_file(
            trust_file,
            "remote trust file",
            root_id=root_id,
            max_bytes=MAX_TRUST_FILE_BYTES,
            check_outside_git=True,
        )
        try:
            doc = strict_json_loads(raw_bytes.decode("utf-8", errors="strict"))
        except Exception as exc:
            raise TrustError("remote trust file is not valid strict JSON") from exc
        if not isinstance(doc, dict):
            raise TrustError("remote trust file must be a JSON object keyed by gateway_url")
        entries: Dict[str, Dict[str, Any]] = {}
        for raw_key, raw_entry in doc.items():
            try:
                key_origin, _, _ = normalize_gateway_origin(raw_key)
            except ValueError as exc:
                raise TrustError("remote trust file contains an invalid gateway_url key") from exc
            if key_origin in entries:
                raise TrustError("remote trust file contains duplicate normalized gateway_url")
            entries[key_origin] = _validate_trust_entry_fields(
                raw_entry,
                allowed_keys=_REMOTE_ENTRY_ALLOWED_KEYS,
                required_keys=_REMOTE_ENTRY_REQUIRED_KEYS,
                label=f"remote trust entry for {key_origin}",
            )
        if canon_origin not in entries:
            raise TrustError("origin is not enrolled in remote-trust.json")
        parsed = entries[canon_origin]
        if parsed["disabled"]:
            raise TrustError("origin enrollment is disabled")

    ca_bytes = read_private_0600_file(
        parsed["ca_path"],
        "gateway CA file",
        root_id=root_id,
        max_bytes=MAX_CA_FILE_BYTES,
        check_outside_git=True,
    )
    if not hmac.compare_digest(hashlib.sha256(ca_bytes).hexdigest(), parsed["ca_sha256"]):
        raise TrustError("gateway CA sha256 mismatch")
    SingleRootConstraints.from_ca_pem_bytes(ca_bytes)

    helper_path = validate_token_helper(
        parsed["token_helper_path"],
        parsed["token_helper_sha256"],
        root=root,
        require_disposable=(platform == "disposable"),
    )

    if env_token_helper:
        env_helper = _check_abs_no_dotdot(env_token_helper, "DRYDOCK_TOKEN_HELPER")
        try:
            env_lst = os.lstat(env_helper)
        except OSError as exc:
            raise TrustError("DRYDOCK_TOKEN_HELPER does not exist") from exc
        if stat.S_ISLNK(env_lst.st_mode) or not stat.S_ISREG(env_lst.st_mode):
            raise TrustError("DRYDOCK_TOKEN_HELPER must be a regular non-symlink file")
        if os.path.realpath(env_helper) != os.path.realpath(helper_path):
            raise TrustError("DRYDOCK_TOKEN_HELPER does not match enrolled token_helper_path")

    if env_gateway_ca:
        env_ca_bytes = read_private_0600_file(
            env_gateway_ca,
            "DRYDOCK_GATEWAY_CA",
            root_id=None,
            max_bytes=MAX_CA_FILE_BYTES,
            check_outside_git=False,
        )
        if not hmac.compare_digest(hashlib.sha256(env_ca_bytes).hexdigest(), parsed["ca_sha256"]):
            raise TrustError("DRYDOCK_GATEWAY_CA sha256 does not match enrolled ca_sha256")

    effective_ca_path = parsed["ca_path"]
    if copy_ca_to:
        _write_private_0600_bytes(copy_ca_to, ca_bytes)
        effective_ca_path = copy_ca_to

    return ResolvedTrust(
        origin=canon_origin,
        host=sni_host,
        port=port,
        ca_path=effective_ca_path,
        ca_sha256=parsed["ca_sha256"],
        ca_bytes=ca_bytes,
        token_helper_path=helper_path,
        token_helper_sha256=parsed["token_helper_sha256"],
        generation=parsed["generation"],
        trust_file=trust_file,
    )


def verify_live_trust(
    *,
    platform: str,
    root: str,
    real_home: str,
    origin: str,
    expected_generation: int,
    expected_ca_sha256: str,
    expected_helper_path: str,
    expected_helper_sha256: str,
    disposable_trust_file: Optional[str] = None,
    disposable_trust_sha256: Optional[str] = None,
    env_token_helper: Optional[str] = None,
) -> ResolvedTrust:
    live = resolve_remote_trust(
        platform=platform,
        root=root,
        real_home=real_home,
        raw_origin=origin,
        disposable_trust_file=disposable_trust_file,
        disposable_trust_sha256=disposable_trust_sha256,
        env_token_helper=env_token_helper,
    )
    if live.generation != expected_generation:
        raise TrustError("trust generation changed")
    if not hmac.compare_digest(live.ca_sha256, expected_ca_sha256):
        raise TrustError("trust ca_sha256 changed")
    if os.path.realpath(live.token_helper_path) != os.path.realpath(expected_helper_path):
        raise TrustError("trust token_helper_path changed")
    if not hmac.compare_digest(live.token_helper_sha256, expected_helper_sha256):
        raise TrustError("trust token_helper_sha256 changed")
    return live


# ---------------------------------------------------------------------------
# pr-review receipt canonicalization & atomic .gen sidecar helpers
# Matches internal/prreview/files.go:25-42, 83-145 verbatim.
# ---------------------------------------------------------------------------


def prreview_sensitive_path(name: str) -> bool:
    lower = name.lower()
    for part in lower.split("/"):
        if part in _SENSITIVE_PARTS:
            return True
        if ".env." in part or ".tfstate." in part or part.endswith(_SENSITIVE_SUFFIXES):
            return True
    return "/.config/gh/" in ("/" + lower + "/")


def prreview_standard_system_path(absolute: str) -> str:
    if sys.platform == "darwin" and (
        (absolute + "/").startswith("/tmp/") or (absolute + "/").startswith("/var/")
    ):
        return "/private" + absolute
    return absolute


def prreview_open_parent(raw_receipt: str) -> Tuple[int, str, str]:
    """Validate receipt path identically to internal/prreview/files.go and open its parent dir with O_NOFOLLOW.

    Returns (parent_dir_fd, basename, canonical_abs_receipt_path).
    Caller owns parent_dir_fd and MUST close it.
    """
    if not isinstance(raw_receipt, str) or not raw_receipt:
        raise PRReviewPathError("receipt path is missing")
    if "\x00" in raw_receipt or "\n" in raw_receipt or "\r" in raw_receipt:
        raise PRReviewPathError("receipt path contains invalid control characters")
    if raw_receipt.endswith("/"):
        raise PRReviewPathError("receipt path must name a file")
    if ".." in raw_receipt.split("/"):
        raise PRReviewPathError("receipt path must not contain '..' segments")

    cwd = os.getcwd()
    joined = raw_receipt if os.path.isabs(raw_receipt) else os.path.join(cwd, raw_receipt)
    joined = re.sub(r"^/+", "/", joined)
    absolute = os.path.normpath(joined)
    if prreview_sensitive_path(absolute):
        raise PRReviewPathError("receipt path is missing or reserved for credentials")

    base = os.path.basename(absolute)
    if not base or base in (".", ".."):
        raise PRReviewPathError("receipt path must name a file")
    parent_abs = os.path.dirname(absolute) or "/"
    std_parent = prreview_standard_system_path(parent_abs)
    canon_receipt = os.path.join(std_parent, base)
    if prreview_sensitive_path(canon_receipt):
        raise PRReviewPathError("receipt path is reserved for credentials")

    o_dir = getattr(os, "O_DIRECTORY", 0)
    o_nofollow = getattr(os, "O_NOFOLLOW", 0)
    o_cloexec = getattr(os, "O_CLOEXEC", 0)
    cur_fd = os.open("/", os.O_RDONLY | o_dir | o_cloexec)
    try:
        for part in std_parent.lstrip("/").split("/"):
            if not part:
                continue
            try:
                nxt_fd = os.open(
                    part,
                    os.O_RDONLY | o_dir | o_nofollow | o_cloexec,
                    dir_fd=cur_fd,
                )
            except OSError as exc:
                raise PRReviewPathError(
                    f"open input directory without following symlinks failed: {exc.strerror or exc}"
                ) from exc
            os.close(cur_fd)
            cur_fd = nxt_fd
        return cur_fd, base, canon_receipt
    except Exception:
        os.close(cur_fd)
        raise


def _stat_no_follow_at(dir_fd: int, name: str) -> Optional[os.stat_result]:
    try:
        return os.stat(name, dir_fd=dir_fd, follow_symlinks=False)
    except FileNotFoundError:
        return None


def prreview_reserve_gen(raw_receipt: str, generation: int) -> Tuple[str, str]:
    if not isinstance(generation, int) or isinstance(generation, bool) or generation < 1:
        raise PRReviewPathError("generation must be a positive integer")
    dir_fd, base, canon = prreview_open_parent(raw_receipt)
    gen_name = base + ".gen"
    tmp_name = ".drydock-gen-" + secrets.token_hex(12)
    tmp_created = False
    try:
        try:
            fcntl.flock(dir_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise PRReviewPathError("another review operation holds the receipt directory lock") from exc
        if _stat_no_follow_at(dir_fd, base) is not None:
            raise PRReviewPathError("receipt path already exists")
        if _stat_no_follow_at(dir_fd, gen_name) is not None:
            raise PRReviewPathError("receipt generation sidecar already exists")

        o_nofollow = getattr(os, "O_NOFOLLOW", 0)
        o_cloexec = getattr(os, "O_CLOEXEC", 0)
        tmp_fd = os.open(
            tmp_name,
            os.O_WRONLY | os.O_CREAT | os.O_EXCL | o_nofollow | o_cloexec,
            0o600,
            dir_fd=dir_fd,
        )
        tmp_created = True
        try:
            os.fchmod(tmp_fd, 0o600)
            payload = f"generation={generation}\n".encode("ascii")
            written = 0
            while written < len(payload):
                written += os.write(tmp_fd, payload[written:])
            os.fsync(tmp_fd)
        finally:
            os.close(tmp_fd)

        try:
            os.link(tmp_name, gen_name, src_dir_fd=dir_fd, dst_dir_fd=dir_fd)
        except FileExistsError as exc:
            raise PRReviewPathError("receipt generation sidecar already exists") from exc
        os.unlink(tmp_name, dir_fd=dir_fd)
        tmp_created = False
        os.fsync(dir_fd)

        st = os.stat(gen_name, dir_fd=dir_fd, follow_symlinks=False)
        return f"{st.st_dev}:{st.st_ino}", canon
    finally:
        if tmp_created:
            try:
                os.unlink(tmp_name, dir_fd=dir_fd)
            except OSError:
                pass
        os.close(dir_fd)


def prreview_verify_gen(raw_receipt: str, expected_generation: int) -> str:
    if not isinstance(expected_generation, int) or isinstance(expected_generation, bool) or expected_generation < 1:
        raise PRReviewPathError("generation must be a positive integer")
    dir_fd, base, canon = prreview_open_parent(raw_receipt)
    gen_name = base + ".gen"
    o_nofollow = getattr(os, "O_NOFOLLOW", 0)
    o_cloexec = getattr(os, "O_CLOEXEC", 0)
    o_nonblock = getattr(os, "O_NONBLOCK", 0)
    try:
        try:
            fd = os.open(gen_name, os.O_RDONLY | o_nofollow | o_nonblock | o_cloexec, dir_fd=dir_fd)
        except FileNotFoundError as exc:
            raise PRReviewPathError("receipt generation sidecar is missing") from exc
        except OSError as exc:
            raise PRReviewPathError("cannot open receipt generation sidecar") from exc
        try:
            st = os.fstat(fd)
            if not stat.S_ISREG(st.st_mode):
                raise PRReviewPathError("receipt generation sidecar must be a regular file")
            if st.st_uid != os.getuid():
                raise PRReviewPathError("receipt generation sidecar is not owned by the current user")
            if (st.st_mode & 0o777) != 0o600:
                raise PRReviewPathError("receipt generation sidecar must have mode 0600")
            if st.st_size > MAX_GEN_FILE_BYTES:
                raise PRReviewPathError("receipt generation sidecar is too large")
            raw = os.read(fd, MAX_GEN_FILE_BYTES + 1)
        finally:
            os.close(fd)
        try:
            text = raw.decode("ascii", errors="strict")
        except UnicodeDecodeError as exc:
            raise PRReviewPathError("receipt generation sidecar is malformed") from exc
        m = _GEN_LINE_RE.fullmatch(text)
        if not m:
            raise PRReviewPathError("receipt generation sidecar is malformed")
        got_gen = int(m.group(1))
        if got_gen != expected_generation:
            raise PRReviewPathError(
                f"receipt generation ({got_gen}) does not match active trust generation ({expected_generation})"
            )
        return canon
    finally:
        os.close(dir_fd)


def prreview_cleanup_gen(raw_receipt: str, inode_token: str) -> bool:
    m = _INODE_RE.fullmatch(inode_token)
    if not m:
        raise PRReviewPathError("invalid inode specification")
    want_dev, want_ino = int(m.group(1)), int(m.group(2))
    dir_fd, base, _ = prreview_open_parent(raw_receipt)
    gen_name = base + ".gen"
    try:
        try:
            fcntl.flock(dir_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return False
        if _stat_no_follow_at(dir_fd, base) is not None:
            return False
        st = _stat_no_follow_at(dir_fd, gen_name)
        if st is None:
            return False
        if not stat.S_ISREG(st.st_mode) or st.st_uid != os.getuid():
            return False
        if (st.st_dev, st.st_ino) != (want_dev, want_ino):
            return False
        os.unlink(gen_name, dir_fd=dir_fd)
        os.fsync(dir_fd)
        return True
    finally:
        os.close(dir_fd)


def prreview_retire_gen(raw_receipt: str) -> str:
    dir_fd, base, canon = prreview_open_parent(raw_receipt)
    gen_name = base + ".gen"
    try:
        try:
            fcntl.flock(dir_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise PRReviewPathError("another review operation holds the receipt directory lock") from exc
        if _stat_no_follow_at(dir_fd, base) is not None:
            raise PRReviewPathError("refusing to retire generation sidecar while receipt file exists")
        st = _stat_no_follow_at(dir_fd, gen_name)
        if st is None:
            raise PRReviewPathError("orphan generation sidecar does not exist")
        if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
            raise PRReviewPathError("orphan generation sidecar must be a regular non-symlink file")
        if st.st_uid != os.getuid():
            raise PRReviewPathError("orphan generation sidecar is not owned by the current user")
        os.unlink(gen_name, dir_fd=dir_fd)
        os.fsync(dir_fd)
        return canon + ".gen"
    finally:
        os.close(dir_fd)


# ---------------------------------------------------------------------------
# Minimal strict ASN.1 DER parser & RFC 5280 Name Constraints verifier
# ---------------------------------------------------------------------------


def _read_der_tlv(buf: bytes, pos: int) -> Tuple[int, bytes, int]:
    if pos >= len(buf):
        raise CertConstraintError("truncated DER tag")
    tag = buf[pos]
    pos += 1
    if (tag & 0x1F) == 0x1F:
        raise CertConstraintError("unsupported high-tag-number form")
    if pos >= len(buf):
        raise CertConstraintError("truncated DER length")
    first = buf[pos]
    pos += 1
    if first < 0x80:
        length = first
    else:
        nbytes = first & 0x7F
        if nbytes == 0 or nbytes > 4 or pos + nbytes > len(buf):
            raise CertConstraintError("invalid DER length")
        if buf[pos] == 0x00:
            raise CertConstraintError("non-minimal DER length (leading zero)")
        length = int.from_bytes(buf[pos:pos + nbytes], "big")
        if length < 0x80:
            raise CertConstraintError("non-minimal DER length (long form < 128)")
        pos += nbytes
    end = pos + length
    if end > len(buf):
        raise CertConstraintError("truncated DER value")
    return tag, buf[pos:end], end


def _iter_der(buf: bytes) -> List[Tuple[int, bytes]]:
    out: List[Tuple[int, bytes]] = []
    pos = 0
    while pos < len(buf):
        tag, val, pos = _read_der_tlv(buf, pos)
        out.append((tag, val))
    return out


def _decode_oid(val: bytes) -> str:
    if not val or (val[-1] & 0x80):
        raise CertConstraintError("invalid or truncated OID")
    subids: List[int] = []
    acc = 0
    in_subid = False
    for b in val:
        if not in_subid and b == 0x80:
            raise CertConstraintError("non-minimal OID subidentifier")
        in_subid = True
        acc = (acc << 7) | (b & 0x7F)
        if not (b & 0x80):
            subids.append(acc)
            acc = 0
            in_subid = False
    first = subids[0]
    if first < 40:
        parts = [0, first]
    elif first < 80:
        parts = [1, first - 40]
    else:
        parts = [2, first - 80]
    parts.extend(subids[1:])
    return ".".join(str(p) for p in parts)


def _decode_nonneg_int(val: bytes) -> int:
    if not val or (val[0] & 0x80):
        raise CertConstraintError("invalid non-negative DER integer")
    if len(val) > 1 and val[0] == 0x00 and (val[1] & 0x80) == 0:
        raise CertConstraintError("non-minimal DER integer")
    return int.from_bytes(val, "big")


def _parse_extensions(ext_wrapper_val: bytes) -> Dict[str, Tuple[bool, bytes]]:
    ext_seq_tag, ext_seq_val, ext_seq_end = _read_der_tlv(ext_wrapper_val, 0)
    if ext_seq_tag != 0x30 or ext_seq_end != len(ext_wrapper_val):
        raise CertConstraintError("extensions wrapper must be single DER SEQUENCE")
    exts: Dict[str, Tuple[bool, bytes]] = {}
    for et, ev in _iter_der(ext_seq_val):
        if et != 0x30:
            raise CertConstraintError("extension entry must be SEQUENCE")
        e_parts = _iter_der(ev)
        if len(e_parts) not in (2, 3) or e_parts[0][0] != 0x06:
            raise CertConstraintError("malformed extension")
        oid = _decode_oid(e_parts[0][1])
        if oid in exts:
            raise CertConstraintError(f"duplicate extension OID {oid}")
        critical = False
        if len(e_parts) == 3:
            if e_parts[1][0] != 0x01 or e_parts[1][1] not in (b"\x00", b"\xff"):
                raise CertConstraintError("invalid DER boolean in extension critical")
            critical = e_parts[1][1] == b"\xff"
            val_part = e_parts[2]
        else:
            val_part = e_parts[1]
        if val_part[0] != 0x04:
            raise CertConstraintError("extension value must be OCTET STRING")
        exts[oid] = (critical, val_part[1])
    return exts


def _parse_tbs_certificate(der: bytes) -> Tuple[bytes, Dict[str, Tuple[bool, bytes]]]:
    tag, cert_val, end = _read_der_tlv(der, 0)
    if tag != 0x30 or end != len(der):
        raise CertConstraintError("certificate must be single DER SEQUENCE")
    cert_items = _iter_der(cert_val)
    if len(cert_items) != 3 or cert_items[0][0] != 0x30:
        raise CertConstraintError("malformed certificate structure")
    tbs_items = _iter_der(cert_items[0][1])
    idx = 1 if (tbs_items and tbs_items[0][0] == 0xA0) else 0
    if len(tbs_items) < idx + 6 or tbs_items[idx + 4][0] != 0x30:
        raise CertConstraintError("incomplete TBSCertificate")
    subject_der = tbs_items[idx + 4][1]
    exts: Dict[str, Tuple[bool, bytes]] = {}
    saw_exts = False
    for t, v in tbs_items[idx + 6:]:
        if t == 0xA3:
            if saw_exts:
                raise CertConstraintError("duplicate extensions block")
            saw_exts = True
            exts = _parse_extensions(v)
        elif t not in (0x81, 0x82):
            raise CertConstraintError(f"unexpected tag 0x{t:02x} in TBSCertificate")
    return subject_der, exts


def _decode_directory_string(tag: int, raw: bytes) -> str:
    try:
        if tag == 0x0C:  # UTF8String
            return raw.decode("utf-8", errors="strict")
        if tag in (0x13, 0x16):  # PrintableString, IA5String
            return raw.decode("ascii", errors="strict")
        if tag == 0x14:  # TeletexString / T61String
            return raw.decode("latin-1", errors="strict")
        if tag == 0x1E:  # BMPString
            if len(raw) % 2 != 0:
                raise CertConstraintError("invalid BMPString length")
            return raw.decode("utf-16-be", errors="strict")
        if tag == 0x1C:  # UniversalString
            if len(raw) % 4 != 0:
                raise CertConstraintError("invalid UniversalString length")
            return raw.decode("utf-32-be", errors="strict")
    except UnicodeDecodeError as exc:
        raise CertConstraintError("invalid DirectoryString encoding") from exc
    raise CertConstraintError(f"unsupported DirectoryString tag 0x{tag:02x}")


def _extract_subject_cns(subject_der: bytes) -> List[str]:
    cns: List[str] = []
    for rdn_tag, rdn_val in _iter_der(subject_der):
        if rdn_tag != 0x31:
            raise CertConstraintError("subject RDN must be SET")
        for atv_tag, atv_val in _iter_der(rdn_val):
            if atv_tag != 0x30:
                raise CertConstraintError("subject AttributeTypeAndValue must be SEQUENCE")
            parts = _iter_der(atv_val)
            if len(parts) != 2 or parts[0][0] != 0x06:
                raise CertConstraintError("malformed subject AttributeTypeAndValue")
            if _decode_oid(parts[0][1]) == "2.5.4.3":
                cns.append(_decode_directory_string(parts[1][0], parts[1][1]))
    return cns


def _parse_ipv4_constraint(raw: bytes) -> ipaddress.IPv4Network:
    if len(raw) != 8:
        raise CertConstraintError(f"IPv4 nameConstraint must be 8 bytes, got {len(raw)}")
    ip_int = int.from_bytes(raw[:4], "big")
    mask_int = int.from_bytes(raw[4:], "big")
    inv = (~mask_int) & 0xFFFFFFFF
    if (inv & (inv + 1)) != 0:
        raise CertConstraintError("non-contiguous IPv4 mask in nameConstraints")
    if (ip_int & mask_int) != ip_int:
        raise CertConstraintError("host bits set in IPv4 nameConstraints")
    prefixlen = bin(mask_int).count("1")
    if prefixlen == 0:
        raise CertConstraintError("IPv4 /0 mask is forbidden in nameConstraints")
    return ipaddress.IPv4Network((ip_int, prefixlen), strict=True)


def _dns_matches_constraint(name: str, constraint: str) -> bool:
    if not _is_valid_dns_name(name, allow_leading_dot=False):
        return False
    if not _is_valid_dns_name(constraint, allow_leading_dot=True):
        return False
    name_l = name.lower()
    c_l = constraint.lower()
    if c_l.startswith("."):
        return name_l.endswith(c_l) and name_l != c_l[1:]
    return name_l == c_l or name_l.endswith("." + c_l)


def _parse_single_ca_pem_bytes(raw: bytes) -> bytes:
    if len(raw) > MAX_CA_FILE_BYTES:
        raise CertConstraintError("CA file exceeds size limit")
    try:
        pem = raw.decode("ascii", errors="strict")
    except UnicodeDecodeError as exc:
        raise CertConstraintError("CA file must be plain ASCII PEM") from exc
    blocks: List[bytes] = []
    in_block = False
    b64_lines: List[str] = []
    for line in pem.splitlines():
        s = line.strip()
        if not in_block:
            if not s:
                continue
            if s != "-----BEGIN CERTIFICATE-----":
                raise CertConstraintError("unexpected non-empty line outside CERTIFICATE block")
            in_block = True
            b64_lines = []
        elif s == "-----END CERTIFICATE-----":
            if not b64_lines:
                raise CertConstraintError("empty CERTIFICATE block")
            try:
                blocks.append(base64.b64decode("".join(b64_lines), validate=True))
            except (binascii.Error, ValueError) as exc:
                raise CertConstraintError("invalid base64 in CERTIFICATE block") from exc
            in_block = False
        elif not s or s.startswith("-----"):
            raise CertConstraintError("unexpected line inside CERTIFICATE block")
        else:
            b64_lines.append(s)
    if in_block or len(blocks) != 1:
        raise CertConstraintError(f"CA file must contain strictly 1 certificate, found {len(blocks)}")
    return blocks[0]


def _verify_ca_basic_constraints(exts: Dict[str, Tuple[bool, bytes]]) -> None:
    if "2.5.29.19" not in exts:
        raise CertConstraintError("CA missing basicConstraints")
    bc_crit, bc_val = exts["2.5.29.19"]
    if not bc_crit:
        raise CertConstraintError("CA basicConstraints must be critical")
    bc_tag, bc_seq, bc_end = _read_der_tlv(bc_val, 0)
    if bc_tag != 0x30 or bc_end != len(bc_val):
        raise CertConstraintError("malformed basicConstraints")
    bc_parts = _iter_der(bc_seq)
    if len(bc_parts) != 2 or bc_parts[0] != (0x01, b"\xff") or bc_parts[1][0] != 0x02:
        raise CertConstraintError("CA must have cA=TRUE and explicit pathLenConstraint=0")
    if _decode_nonneg_int(bc_parts[1][1]) != 0:
        raise CertConstraintError("CA pathLenConstraint must be 0")


def _parse_ca_name_constraints(
    exts: Dict[str, Tuple[bool, bytes]],
) -> Tuple[List[str], List[ipaddress.IPv4Network]]:
    if "2.5.29.30" not in exts:
        raise CertConstraintError("CA missing nameConstraints (OID 2.5.29.30)")
    nc_crit, nc_val = exts["2.5.29.30"]
    if not nc_crit:
        raise CertConstraintError("CA nameConstraints must be critical")
    nc_tag, nc_seq, nc_end = _read_der_tlv(nc_val, 0)
    if nc_tag != 0x30 or nc_end != len(nc_val):
        raise CertConstraintError("malformed nameConstraints")
    permitted_raw: Optional[bytes] = None
    for t, v in _iter_der(nc_seq):
        if t == 0xA0:
            if permitted_raw is not None:
                raise CertConstraintError("duplicate permittedSubtrees")
            permitted_raw = v
        elif t == 0xA1:
            raise CertConstraintError("excludedSubtrees is not permitted")
        else:
            raise CertConstraintError(f"unexpected tag 0x{t:02x} in nameConstraints")
    if permitted_raw is None:
        raise CertConstraintError("nameConstraints missing permittedSubtrees")
    return _parse_permitted_subtrees(permitted_raw)


def _parse_permitted_subtrees(
    permitted_raw: bytes,
) -> Tuple[List[str], List[ipaddress.IPv4Network]]:
    dns_permitted: List[str] = []
    ipv4_permitted: List[ipaddress.IPv4Network] = []
    for st_tag, st_val in _iter_der(permitted_raw):
        if st_tag != 0x30:
            raise CertConstraintError("GeneralSubtree must be SEQUENCE")
        st_items = _iter_der(st_val)
        if len(st_items) != 1:
            raise CertConstraintError("GeneralSubtree must contain only base GeneralName")
        gn_tag, gn_val = st_items[0]
        if gn_tag == 0x82:  # dNSName [2]
            try:
                dns_str = gn_val.decode("ascii", errors="strict")
            except UnicodeDecodeError as exc:
                raise CertConstraintError("non-ASCII dNSName in permittedSubtrees") from exc
            if not _is_valid_dns_name(dns_str, allow_leading_dot=True):
                raise CertConstraintError("invalid dNSName syntax in permittedSubtrees")
            dns_permitted.append(dns_str)
        elif gn_tag == 0x87:  # iPAddress [7]
            ipv4_permitted.append(_parse_ipv4_constraint(gn_val))
        else:
            raise CertConstraintError(f"unsupported GeneralName tag 0x{gn_tag:02x} in permittedSubtrees")
    if not dns_permitted and not ipv4_permitted:
        raise CertConstraintError("empty permittedSubtrees")
    return dns_permitted, ipv4_permitted


class SingleRootConstraints:
    def __init__(
        self,
        dns_permitted: List[str],
        ipv4_permitted: List[ipaddress.IPv4Network],
        ca_der: bytes = b"",
    ) -> None:
        self.dns_permitted = dns_permitted
        self.ipv4_permitted = ipv4_permitted
        self.ca_der = ca_der

    @classmethod
    def from_ca_pem_bytes(cls, raw_pem: bytes) -> "SingleRootConstraints":
        ca_der = _parse_single_ca_pem_bytes(raw_pem)
        _, exts = _parse_tbs_certificate(ca_der)
        _verify_ca_basic_constraints(exts)
        dns_permitted, ipv4_permitted = _parse_ca_name_constraints(exts)
        return cls(dns_permitted, ipv4_permitted, ca_der=ca_der)

    def _verify_leaf_san(self, exts: Dict[str, Tuple[bool, bytes]]) -> None:
        if "2.5.29.17" not in exts:
            raise CertConstraintError("leaf certificate missing subjectAltName")
        _, san_val = exts["2.5.29.17"]
        san_tag, san_seq, san_end = _read_der_tlv(san_val, 0)
        if san_tag != 0x30 or san_end != len(san_val):
            raise CertConstraintError("malformed subjectAltName")
        san_entries = _iter_der(san_seq)
        if not san_entries:
            raise CertConstraintError("empty subjectAltName")
        for gn_tag, gn_val in san_entries:
            if gn_tag == 0x82:
                try:
                    dns_name = gn_val.decode("ascii", errors="strict")
                except UnicodeDecodeError as exc:
                    raise CertConstraintError("non-ASCII leaf dNSName") from exc
                if not self.dns_permitted or not any(
                    _dns_matches_constraint(dns_name, c) for c in self.dns_permitted
                ):
                    raise CertConstraintError("leaf dNSName violates CA nameConstraints")
            elif gn_tag == 0x87:
                if len(gn_val) != 4:
                    raise CertConstraintError("leaf iPAddress must be 4-byte IPv4")
                ip_addr = ipaddress.IPv4Address(gn_val)
                if not self.ipv4_permitted or not any(ip_addr in net for net in self.ipv4_permitted):
                    raise CertConstraintError("leaf iPAddress violates CA nameConstraints")
            else:
                raise CertConstraintError(f"unsupported leaf SAN tag 0x{gn_tag:02x}")

    def _verify_leaf_cns(self, subject_der: bytes) -> None:
        for cn in _extract_subject_cns(subject_der):
            if not cn:
                continue
            ip_addr: Optional[ipaddress.IPv4Address] = None
            try:
                ip_addr = ipaddress.IPv4Address(cn)
            except ValueError:
                ip_addr = None
            if ip_addr is not None:
                if not self.ipv4_permitted or not any(ip_addr in net for net in self.ipv4_permitted):
                    raise CertConstraintError("leaf CN IP violates CA nameConstraints")
            elif not self.dns_permitted or not any(
                _dns_matches_constraint(cn, c) for c in self.dns_permitted
            ):
                raise CertConstraintError("leaf CN violates CA nameConstraints")

    def verify_leaf_der(self, leaf_der: bytes) -> None:
        subject_der, exts = _parse_tbs_certificate(leaf_der)
        self._verify_leaf_san(exts)
        self._verify_leaf_cns(subject_der)


# ---------------------------------------------------------------------------
# Single-lock call cancellation, non-blocking PGID escalation & HTTPS wrapper
# ---------------------------------------------------------------------------


def _pgid_alive(pgid: int) -> bool:
    try:
        os.killpg(pgid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    except OSError as exc:
        return exc.errno != errno.ESRCH


class _ManagedProc:
    """Tracks a token-helper subprocess and its PGID signal/reap lifecycle."""

    def __init__(self, proc: subprocess.Popen) -> None:
        self.proc = proc
        self.pgid = proc.pid
        self.term_sent = False
        self.term_deadline: Optional[float] = None
        self.kill_sent = False
        self.reaped = False
        self.timer: Optional[threading.Timer] = None


class ActiveCallControl:
    """Single-lock coordinator for queued/active calls, helper PGIDs, and sockets."""

    def __init__(
        self,
        *,
        kill_grace_secs: float = KILL_GRACE_SECS,
        max_pending_calls: int = MAX_PENDING_CALLS,
    ) -> None:
        self._lock = threading.Lock()
        self._kill_grace_secs = kill_grace_secs
        self._max_pending_calls = max_pending_calls
        self._pending_ids: Set[Tuple[type, Any]] = set()
        self._cancelled_ids: Set[Tuple[type, Any]] = set()
        self._active_id: Optional[Tuple[type, Any]] = None
        self._active_proc: Optional[_ManagedProc] = None
        self._active_dup_sock: Optional[socket.socket] = None
        self._shutdown = False

    def _id_key(self, req_id: Any) -> Tuple[type, Any]:
        return (type(req_id), req_id)

    def enqueue_call(self, req_id: Any) -> bool:
        with self._lock:
            k = self._id_key(req_id)
            if self._shutdown or k in self._pending_ids:
                return False
            if len(self._pending_ids) >= self._max_pending_calls:
                raise BridgeCodedError(-32000, "too many pending requests")
            self._pending_ids.add(k)
            return True

    def begin_call(self, req_id: Any) -> bool:
        with self._lock:
            k = self._id_key(req_id)
            if self._shutdown or k in self._cancelled_ids or k not in self._pending_ids:
                self._cancelled_ids.discard(k)
                self._pending_ids.discard(k)
                return False
            self._active_id = k
            return True

    def end_call(self, req_id: Any) -> None:
        with self._lock:
            k = self._id_key(req_id)
            self._cancelled_ids.discard(k)
            self._pending_ids.discard(k)
            if self._active_id == k:
                self._active_id = None
                self._active_proc = None
            if self._active_dup_sock is not None:
                try:
                    self._active_dup_sock.close()
                except OSError:
                    pass
                self._active_dup_sock = None

    def is_cancelled(self, req_id: Any) -> bool:
        with self._lock:
            return self._shutdown or self._id_key(req_id) in self._cancelled_ids

    def register_proc(self, req_id: Any, proc: subprocess.Popen) -> Optional[_ManagedProc]:
        with self._lock:
            k = self._id_key(req_id)
            if self._shutdown or k in self._cancelled_ids or self._active_id != k:
                return None
            mp = _ManagedProc(proc)
            self._active_proc = mp
            return mp

    def _escalate_kill_pgid(self, mp: _ManagedProc) -> None:
        with self._lock:
            if mp.reaped or mp.kill_sent:
                return
            mp.kill_sent = True
            try:
                os.killpg(mp.pgid, signal.SIGKILL)
            except OSError:
                pass

    def _signal_proc_locked(self, mp: _ManagedProc) -> None:
        if mp.reaped or mp.term_sent:
            return
        mp.term_sent = True
        mp.term_deadline = time.monotonic() + self._kill_grace_secs
        try:
            os.killpg(mp.pgid, signal.SIGTERM)
        except OSError:
            pass
        timer = threading.Timer(self._kill_grace_secs, self._escalate_kill_pgid, args=(mp,))
        timer.daemon = True
        mp.timer = timer
        timer.start()

    def signal_proc(self, mp: _ManagedProc) -> None:
        with self._lock:
            self._signal_proc_locked(mp)

    def get_term_deadline(self, mp: _ManagedProc) -> Optional[float]:
        with self._lock:
            return mp.term_deadline

    def is_kill_sent(self, mp: _ManagedProc) -> bool:
        with self._lock:
            return mp.kill_sent

    def is_reaped(self, mp: _ManagedProc) -> bool:
        with self._lock:
            return mp.reaped

    def poll_reap_proc(self, mp: _ManagedProc, *, force_kill_group: bool = False) -> Optional[int]:
        """Worker-thread-only non-blocking reap synchronized with killpg signalling.

        Never fires SIGKILL before mp.term_deadline (kill_grace_secs after SIGTERM).
        Marks mp.reaped only after both the leader is reaped and no process remains
        alive in mp.pgid.
        """
        with self._lock:
            if mp.reaped:
                return mp.proc.returncode
            rc = mp.proc.poll()
            if mp.term_sent:
                now = time.monotonic()
                if (
                    force_kill_group
                    and not mp.kill_sent
                    and mp.term_deadline is not None
                    and now >= mp.term_deadline
                ):
                    mp.kill_sent = True
                    try:
                        os.killpg(mp.pgid, signal.SIGKILL)
                    except OSError:
                        pass
                if rc is not None and not _pgid_alive(mp.pgid):
                    mp.reaped = True
                    if self._active_proc is mp:
                        self._active_proc = None
                    if mp.timer is not None:
                        mp.timer.cancel()
                        mp.timer = None
                    return rc
                return None
            if rc is not None:
                if not _pgid_alive(mp.pgid):
                    mp.reaped = True
                    if self._active_proc is mp:
                        self._active_proc = None
                    if mp.timer is not None:
                        mp.timer.cancel()
                        mp.timer = None
                return rc
            return None

    def register_socket(self, req_id: Any, raw_sock: socket.socket) -> Optional[socket.socket]:
        """Duplicate raw_sock FD under the lock; return the dup socket or None if cancelled."""
        with self._lock:
            k = self._id_key(req_id)
            if self._shutdown or k in self._cancelled_ids or self._active_id != k:
                return None
            dup_fd = os.dup(raw_sock.fileno())
            try:
                dup_sock = socket.socket(family=raw_sock.family, type=raw_sock.type, fileno=dup_fd)
            except Exception:
                os.close(dup_fd)
                raise
            if self._active_dup_sock is not None:
                try:
                    self._active_dup_sock.close()
                except OSError:
                    pass
            self._active_dup_sock = dup_sock
            return dup_sock

    def clear_socket(self, dup_sock: Optional[socket.socket]) -> None:
        if dup_sock is None:
            return
        with self._lock:
            if self._active_dup_sock is dup_sock:
                self._active_dup_sock = None
            try:
                dup_sock.close()
            except OSError:
                pass

    def _shutdown_active_sock_locked(self) -> None:
        if self._active_dup_sock is not None:
            try:
                self._active_dup_sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass

    def shutdown_active_socket(self, req_id: Any) -> None:
        k = self._id_key(req_id)
        with self._lock:
            if self._active_id == k:
                self._shutdown_active_sock_locked()

    def cancel(self, req_id: Any) -> None:
        k = self._id_key(req_id)
        with self._lock:
            if k not in self._pending_ids:
                return
            self._cancelled_ids.add(k)
            if self._active_id == k:
                self._shutdown_active_sock_locked()
                if self._active_proc is not None:
                    self._signal_proc_locked(self._active_proc)

    def cancel_all(self) -> None:
        with self._lock:
            self._shutdown = True
            self._cancelled_ids.update(self._pending_ids)
            self._shutdown_active_sock_locked()
            if self._active_proc is not None:
                self._signal_proc_locked(self._active_proc)


class ConstrainedHTTPSConnection(http.client.HTTPSConnection):
    """Single-use HTTPSConnection with cancellable connect, monotonic deadline, and DER check."""

    def __init__(
        self,
        host: str,
        port: Optional[int],
        *,
        context: ssl.SSLContext,
        constraints: SingleRootConstraints,
        control: ActiveCallControl,
        req_id: Any,
        deadline: float,
        connect_host: Optional[str] = None,
    ) -> None:
        remaining = max(0.001, deadline - time.monotonic())
        super().__init__(host, port=port, timeout=remaining, context=context)
        self._constraints = constraints
        self._control = control
        self._req_id = req_id
        self._deadline = deadline
        self._connect_host = connect_host or host
        self._dup_sock: Optional[socket.socket] = None
        self._ssl_sock: Optional[ssl.SSLSocket] = None

    def _remaining_or_timeout(self) -> float:
        remaining = self._deadline - time.monotonic()
        if remaining <= 0:
            raise UpstreamTimeoutError()
        return remaining

    def _cancellable_connect_one(
        self, af: int, socktype: int, proto: int, sa: Any
    ) -> socket.socket:
        raw_sock = socket.socket(af, socktype, proto)
        try:
            dup_sock = self._control.register_socket(self._req_id, raw_sock)
        except Exception:
            try:
                raw_sock.close()
            except OSError:
                pass
            raise
        if dup_sock is None:
            raw_sock.close()
            raise InterruptedError("request cancelled before TCP connect")
        self._dup_sock = dup_sock
        try:
            raw_sock.setblocking(False)
            err = raw_sock.connect_ex(sa)
            if err in (errno.EINPROGRESS, errno.EALREADY, errno.EWOULDBLOCK):
                self._wait_connect(raw_sock)
            elif err != 0:
                raise OSError(err, os.strerror(err))
            if self._control.is_cancelled(self._req_id):
                raise InterruptedError("request cancelled after TCP connect")
            raw_sock.settimeout(self._remaining_or_timeout())
            return raw_sock
        except Exception:
            try:
                raw_sock.close()
            except OSError:
                pass
            self.release_cancel_socket()
            raise

    def _wait_connect(self, raw_sock: socket.socket) -> None:
        while True:
            if self._control.is_cancelled(self._req_id):
                raise InterruptedError("request cancelled during TCP connect")
            remaining = self._remaining_or_timeout()
            _, writable, _ = select.select([], [raw_sock], [], min(remaining, CONNECT_POLL_SLICE_SECS))
            if writable:
                if self._control.is_cancelled(self._req_id):
                    raise InterruptedError("request cancelled during TCP connect")
                so_err = raw_sock.getsockopt(socket.SOL_SOCKET, socket.SO_ERROR)
                if so_err != 0:
                    raise OSError(so_err, os.strerror(so_err))
                return

    def _open_tcp_socket(self) -> socket.socket:
        last_err: Optional[OSError] = None
        infos = socket.getaddrinfo(self._connect_host, self.port, 0, socket.SOCK_STREAM)
        if not infos:
            raise OSError("getaddrinfo returned empty list")
        for af, socktype, proto, _, sa in infos:
            try:
                return self._cancellable_connect_one(af, socktype, proto, sa)
            except (InterruptedError, UpstreamTimeoutError):
                raise
            except OSError as exc:
                last_err = exc
        assert last_err is not None
        raise last_err

    def connect(self) -> None:
        raw_sock = self._open_tcp_socket()
        try:
            raw_sock.settimeout(self._remaining_or_timeout())
            ssl_sock = self._context.wrap_socket(raw_sock, server_hostname=self.host)
        except Exception:
            try:
                raw_sock.close()
            except OSError:
                pass
            self.release_cancel_socket()
            raise
        try:
            leaf_der = ssl_sock.getpeercert(binary_form=True)
            if not leaf_der:
                raise CertConstraintError("peer provided no binary DER certificate")
            self._constraints.verify_leaf_der(leaf_der)
            ssl_sock.settimeout(self._remaining_or_timeout())
        except Exception:
            try:
                ssl_sock.close()
            except OSError:
                pass
            self.release_cancel_socket()
            raise
        self._ssl_sock = ssl_sock
        self.sock = ssl_sock

    def set_remaining_timeout(self) -> None:
        remaining = self._remaining_or_timeout()
        if self._ssl_sock is not None:
            self._ssl_sock.settimeout(remaining)

    def release_cancel_socket(self) -> None:
        if self._dup_sock is not None:
            self._control.clear_socket(self._dup_sock)
            self._dup_sock = None

    def close(self) -> None:
        # Keep _dup_sock active across getresponse()'s internal Connection: close detachment
        # until the outer try/finally calls release_cancel_socket().
        super().close()


# ---------------------------------------------------------------------------
# Token decoding, strict validation, and bounded HTTP body reading
# ---------------------------------------------------------------------------


def decode_jwt_exp(token: str) -> Optional[float]:
    parts = token.split(".")
    if len(parts) != 3:
        return None
    seg = parts[1]
    padded = seg + ("=" * (-len(seg) % 4))
    try:
        payload = strict_json_loads(base64.urlsafe_b64decode(padded.encode("ascii")).decode("utf-8"))
    except Exception:
        return None
    if not isinstance(payload, dict):
        return None
    exp = payload.get("exp")
    if isinstance(exp, (int, float)) and not isinstance(exp, bool) and math.isfinite(float(exp)):
        return float(exp)
    return None


def is_valid_rpc_id(val: Any) -> bool:
    if isinstance(val, bool) or val is None:
        return False
    return isinstance(val, (str, int))


def parse_bearer_output(stdout_b: bytes) -> str:
    try:
        raw = stdout_b.decode("ascii", errors="strict")
    except UnicodeDecodeError as exc:
        raise TokenHelperError("token helper returned invalid bearer") from exc
    if raw.endswith("\n"):
        raw = raw[:-1]
    if raw.endswith("\r"):
        raw = raw[:-1]
    if not raw or not _BEARER_TOKEN_RE.fullmatch(raw):
        raise TokenHelperError("token helper returned invalid bearer")
    return raw


def has_valid_edge_header(edge_values: List[str]) -> bool:
    return [v.strip() for v in edge_values] == [EDGE_HEADER_VALUE]


def has_bearer_challenge(www_auth_values: List[str]) -> bool:
    return any(bool(_BEARER_CHALLENGE_RE.fullmatch(v.strip())) for v in www_auth_values)


def has_json_content_type(content_types: List[str]) -> bool:
    if len(content_types) != 1:
        return False
    media_type = content_types[0].split(";", 1)[0].strip().lower()
    return media_type == "application/json"


def validate_jsonrpc_response(resp: Any, expected_id: Any) -> Tuple[bool, str]:
    if not isinstance(resp, dict):
        return False, "upstream response invalid: not an object"
    if resp.get("jsonrpc") != "2.0":
        return False, "upstream response invalid: jsonrpc version"
    if "method" in resp:
        return False, "upstream response invalid: contains method"
    if "id" not in resp:
        return False, "upstream response invalid: missing id"
    resp_id = resp["id"]
    if type(resp_id) is not type(expected_id) or resp_id != expected_id:
        return False, "upstream response invalid: id mismatch"
    has_result = "result" in resp
    has_error = "error" in resp
    if has_result == has_error:
        return False, "upstream response invalid: result/error shape"
    if has_error:
        err = resp["error"]
        if (
            not isinstance(err, dict)
            or not isinstance(err.get("code"), int)
            or isinstance(err.get("code"), bool)
            or not isinstance(err.get("message"), str)
        ):
            return False, "upstream response invalid: malformed error"
    return True, ""


def read_bounded_body(
    resp: http.client.HTTPResponse,
    limit: int = MAX_RESPONSE_BYTES,
    *,
    deadline: Optional[float] = None,
    conn: Optional[ConstrainedHTTPSConnection] = None,
) -> bytes:
    chunks: List[bytes] = []
    total = 0
    while True:
        if deadline is not None:
            if (deadline - time.monotonic()) <= 0:
                raise UpstreamTimeoutError()
            if conn is not None:
                conn.set_remaining_timeout()
        chunk = resp.read1(65536)
        if not chunk:
            break
        total += len(chunk)
        if total > limit:
            raise UpstreamTooLargeError()
        chunks.append(chunk)
    body = b"".join(chunks)
    if not resp.chunked and resp.length not in (None, 0):
        raise http.client.IncompleteRead(body, resp.length)
    return body


def build_helper_env(
    *,
    origin: str,
    real_home: str,
    scratch_home: Optional[str] = None,
    system_path: Optional[str] = None,
    platform: str = "kind",
    disposable_trust_file: Optional[str] = None,
    disposable_trust_sha256: Optional[str] = None,
) -> Dict[str, str]:
    path_val = system_path or DEFAULT_SYSTEM_PATH
    env: Dict[str, str] = {
        "PATH": path_val,
        "LANG": "C",
        "LC_ALL": "C",
        "DRYDOCK_REAL_HOME": real_home,
        "DRYDOCK_GATEWAY_URL": origin,
    }
    if scratch_home:
        env["HOME"] = scratch_home
    tmpdir = os.environ.get("TMPDIR")
    if tmpdir and os.path.isabs(tmpdir):
        env["TMPDIR"] = tmpdir
    if platform == "disposable":
        env["DRYDOCK_PLATFORM"] = "disposable"
        if disposable_trust_file:
            env["DRYDOCK_DISPOSABLE_TRUST_FILE"] = disposable_trust_file
        if disposable_trust_sha256:
            env["DRYDOCK_DISPOSABLE_TRUST_SHA256"] = disposable_trust_sha256
    return env


# ---------------------------------------------------------------------------
# MCPBridge: serial worker + non-blocking reader with strict trust binding
# ---------------------------------------------------------------------------


def _build_ssl_context(ca_der: bytes) -> ssl.SSLContext:
    ctx = ssl.create_default_context(ssl.Purpose.SERVER_AUTH, cadata=ca_der)
    ctx.check_hostname = True
    ctx.verify_mode = ssl.CERT_REQUIRED
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    return ctx


class MCPBridge:
    def __init__(
        self,
        *,
        origin: str,
        root: str,
        real_home: str,
        platform: str = "kind",
        ttl: int = 3600,
        scratch_home: Optional[str] = None,
        system_path: Optional[str] = None,
        disposable_trust_file: Optional[str] = None,
        disposable_trust_sha256: Optional[str] = None,
        env_token_helper: Optional[str] = None,
        env_gateway_ca: Optional[str] = None,
        acceptance_id: Optional[str] = None,
        connect_host: Optional[str] = None,
        http_timeout: float = HTTP_TIMEOUT_SECS,
        helper_timeout: float = HELPER_DEADLINE_SECS,
        kill_grace_secs: float = KILL_GRACE_SECS,
    ) -> None:
        if ttl < 600 or ttl > 3600:
            raise ValueError("--ttl must be in 600..3600")
        self.platform = platform
        self.root = root
        self.real_home = real_home
        self.scratch_home = scratch_home
        self.system_path = system_path
        self.disposable_trust_file = disposable_trust_file
        self.disposable_trust_sha256 = disposable_trust_sha256
        self.env_token_helper = env_token_helper
        self.acceptance_id = validate_acceptance_id(acceptance_id)
        self.connect_host = connect_host
        self.ttl = ttl
        self.http_timeout = http_timeout
        self.helper_timeout = helper_timeout

        resolved = resolve_remote_trust(
            platform=platform,
            root=root,
            real_home=real_home,
            raw_origin=origin,
            disposable_trust_file=disposable_trust_file,
            disposable_trust_sha256=disposable_trust_sha256,
            env_token_helper=env_token_helper,
            env_gateway_ca=env_gateway_ca,
        )
        self.origin = resolved.origin
        self.host = resolved.host
        self.port = resolved.port
        self.ca_path = resolved.ca_path
        self.ca_sha256 = resolved.ca_sha256
        self.helper_path = resolved.token_helper_path
        self.helper_sha256 = resolved.token_helper_sha256
        self.generation = resolved.generation
        self.trust_file = resolved.trust_file

        # Single verified read of ca_path -> exact parsed DER bytes passed via cadata (zero TOCTOU).
        self.constraints = SingleRootConstraints.from_ca_pem_bytes(resolved.ca_bytes)
        self.ssl_ctx = _build_ssl_context(self.constraints.ca_der)
        self.write_lock = threading.Lock()
        self.control = ActiveCallControl(kill_grace_secs=kill_grace_secs)
        self.work_q: "queue.Queue[Optional[Tuple[Any, Dict[str, Any], str]]]" = queue.Queue()
        self.initialized = False
        self.negotiated_version = SUPPORTED_PROTOCOLS[0]
        self._cached_token: Optional[str] = None
        self._cached_refresh_wall: Optional[float] = None
        self._cached_refresh_mono: Optional[float] = None
        self._cached_generation: Optional[int] = None
        self._wake_lock = threading.Lock()
        self._wake_w: Optional[int] = None
        self._fatal_exit_code: Optional[int] = None
        self._signal_code: Optional[int] = None

    def send_json(self, obj: Dict[str, Any]) -> None:
        line = strict_json_dumps(obj) + "\n"
        with self.write_lock:
            sys.stdout.write(line)
            sys.stdout.flush()

    def send_error(self, req_id: Any, code: int, message: str) -> None:
        clean_msg = message[:256].replace("\r", " ").replace("\n", " ")
        self.send_json(
            {"jsonrpc": "2.0", "id": req_id, "error": {"code": code, "message": clean_msg}}
        )

    def _wake_main_loop(self, code: Optional[int] = None) -> None:
        with self._wake_lock:
            if code is not None and self._fatal_exit_code is None:
                self._fatal_exit_code = code
            fd = self._wake_w
            if fd is not None:
                try:
                    os.write(fd, b"x")
                except OSError:
                    pass

    def _get_exit_code(self) -> Optional[int]:
        if self._signal_code is not None:
            return self._signal_code
        with self._wake_lock:
            return self._fatal_exit_code

    def _clear_token_cache(self) -> None:
        self._cached_token = None
        self._cached_refresh_wall = None
        self._cached_refresh_mono = None
        self._cached_generation = None

    def _verify_live_trust(self) -> None:
        try:
            verify_live_trust(
                platform=self.platform,
                root=self.root,
                real_home=self.real_home,
                origin=self.origin,
                expected_generation=self.generation,
                expected_ca_sha256=self.ca_sha256,
                expected_helper_path=self.helper_path,
                expected_helper_sha256=self.helper_sha256,
                disposable_trust_file=self.disposable_trust_file,
                disposable_trust_sha256=self.disposable_trust_sha256,
                env_token_helper=self.env_token_helper,
            )
        except (TrustError, CertConstraintError) as exc:
            self._clear_token_cache()
            msg = str(exc)
            if isinstance(exc, TrustError) and "generation" in msg:
                raise TrustGenerationError("trust generation changed") from exc
            if isinstance(exc, TrustError) and "disabled" in msg:
                raise TrustGenerationError("trust enrollment disabled") from exc
            raise TrustGenerationError("trust verification failed") from exc

    def _is_cached_token_valid(self) -> bool:
        if self._cached_token is None or self._cached_generation != self.generation:
            return False
        if self._cached_refresh_wall is None or self._cached_refresh_mono is None:
            return False
        return (
            time.time() < self._cached_refresh_wall
            and time.monotonic() < self._cached_refresh_mono
        )

    def _cache_token(self, tok: str, mint_wall: float, mint_mono: float) -> None:
        jwt_exp = decode_jwt_exp(tok)
        wall_exp = mint_wall + float(self.ttl)
        if jwt_exp is not None:
            wall_exp = min(wall_exp, jwt_exp)
        effective_lifetime = wall_exp - mint_wall
        self._cached_token = tok
        self._cached_refresh_wall = wall_exp - TOKEN_REFRESH_MARGIN_SECS
        self._cached_refresh_mono = mint_mono + effective_lifetime - TOKEN_REFRESH_MARGIN_SECS
        self._cached_generation = self.generation

    def _read_helper_streams(
        self, req_id: Any, mp: _ManagedProc, deadline: float
    ) -> Tuple[bytes, bytes, bool, bool]:
        """Read bounded stdout/stderr until EOF, cancellation, timeout, or overflow."""
        assert mp.proc.stdout is not None and mp.proc.stderr is not None
        out_fd = mp.proc.stdout.fileno()
        err_fd = mp.proc.stderr.fileno()
        open_fds = [out_fd, err_fd]
        out_buf = bytearray()
        err_buf = bytearray()
        timed_out = False
        overflow = False
        while open_fds:
            if self.control.is_cancelled(req_id) and self.control.is_kill_sent(mp):
                break
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                timed_out = True
                break
            readable, _, _ = select.select(open_fds, [], [], min(0.05, remaining))
            for fd in readable:
                chunk = os.read(fd, 4096)
                if not chunk:
                    open_fds.remove(fd)
                    continue
                buf = out_buf if fd == out_fd else err_buf
                buf.extend(chunk)
                if len(buf) > HELPER_MAX_OUTPUT_BYTES:
                    overflow = True
                    return bytes(out_buf), bytes(err_buf), timed_out, overflow
        return bytes(out_buf), bytes(err_buf), timed_out, overflow

    def _reap_managed_proc(
        self, req_id: Any, mp: _ManagedProc, *, force_kill: bool, deadline: float
    ) -> Tuple[Optional[int], bool]:
        if force_kill:
            self.control.signal_proc(mp)
            term_deadline = self.control.get_term_deadline(mp)
            grace_end = (
                term_deadline
                if term_deadline is not None
                else (time.monotonic() + self.control._kill_grace_secs)
            )
            reap_deadline = max(time.monotonic(), grace_end) + 2.0
            while time.monotonic() < reap_deadline:
                rc = self.control.poll_reap_proc(mp, force_kill_group=True)
                if rc is not None:
                    return rc, False
                time.sleep(0.01)
            return self.control.poll_reap_proc(mp, force_kill_group=True), False

        while time.monotonic() < deadline:
            rc = self.control.poll_reap_proc(mp, force_kill_group=False)
            if rc is not None:
                if _pgid_alive(mp.pgid) or not self.control.is_reaped(mp):
                    self._reap_managed_proc(req_id, mp, force_kill=True, deadline=deadline)
                return rc, False
            if self.control.is_cancelled(req_id):
                rc_k, _ = self._reap_managed_proc(req_id, mp, force_kill=True, deadline=deadline)
                return rc_k, False
            time.sleep(0.01)
        rc, _ = self._reap_managed_proc(req_id, mp, force_kill=True, deadline=deadline)
        return rc, True

    def _spawn_token_helper(self) -> subprocess.Popen:
        try:
            validate_token_helper(
                self.helper_path,
                self.helper_sha256,
                root=self.root,
                require_disposable=(self.platform == "disposable"),
            )
        except TrustError as exc:
            self._clear_token_cache()
            raise TrustGenerationError("trust verification failed") from exc
        cmd = [self.helper_path, "--ttl", str(self.ttl), "--caller", "orchestrator"]
        helper_env = build_helper_env(
            origin=self.origin,
            real_home=self.real_home,
            scratch_home=self.scratch_home,
            system_path=self.system_path,
            platform=self.platform,
            disposable_trust_file=self.disposable_trust_file,
            disposable_trust_sha256=self.disposable_trust_sha256,
        )
        try:
            return subprocess.Popen(
                cmd,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                start_new_session=True,
                env=helper_env,
            )
        except OSError as exc:
            raise TokenHelperError("token helper failed") from exc

    def _run_token_helper(self, req_id: Any) -> Tuple[int, bytes]:
        if self.control.is_cancelled(req_id):
            raise InterruptedError("request cancelled before spawning token helper")
        proc = self._spawn_token_helper()
        deadline = time.monotonic() + self.helper_timeout
        mp: Optional[_ManagedProc] = None
        reaped = False
        try:
            mp = self.control.register_proc(req_id, proc)
            if mp is None:
                mp = _ManagedProc(proc)
                raise InterruptedError("request cancelled while spawning token helper")
            stdout_b, _, timed_out, overflow = self._read_helper_streams(req_id, mp, deadline)
            cancelled = self.control.is_cancelled(req_id)
            rc, reap_timed_out = self._reap_managed_proc(
                req_id, mp, force_kill=(cancelled or timed_out or overflow), deadline=deadline
            )
            reaped = True
            if cancelled or self.control.is_cancelled(req_id):
                raise InterruptedError("request cancelled during token mint")
            if overflow:
                raise TokenHelperError("token helper output too large")
            if timed_out or reap_timed_out:
                raise TokenHelperError("token helper timed out")
            return (-1 if rc is None else rc), stdout_b
        finally:
            if not reaped:
                target = mp if mp is not None else _ManagedProc(proc)
                self._reap_managed_proc(req_id, target, force_kill=True, deadline=deadline)
            for stream in (proc.stdout, proc.stderr):
                if stream is not None:
                    try:
                        stream.close()
                    except OSError:
                        pass

    def _get_token(self, req_id: Any, *, force_refresh: bool = False) -> str:
        self._verify_live_trust()
        if not force_refresh and self._is_cached_token_valid():
            assert self._cached_token is not None
            return self._cached_token
        mint_wall = time.time()
        mint_mono = time.monotonic()
        rc, stdout_b = self._run_token_helper(req_id)
        if rc != 0:
            raise TokenHelperError("token helper failed")
        tok = parse_bearer_output(stdout_b)
        self._cache_token(tok, mint_wall, mint_mono)
        return tok

    def _build_upstream_headers(self, token: str, protocol_version: str) -> Dict[str, str]:
        host_header = f"[{self.host}]" if ":" in self.host else self.host
        if self.port != 443:
            host_header = f"{host_header}:{self.port}"
        headers = {
            "Host": host_header,
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": protocol_version,
            "Authorization": f"Bearer {token}",
            "Connection": "close",
        }
        if self.acceptance_id:
            headers["X-Drydock-Acceptance-ID"] = self.acceptance_id
        return headers

    def _start_http_watchdog(
        self, req_id: Any, deadline: float
    ) -> Tuple[threading.Timer, threading.Event]:
        fired = threading.Event()

        def _on_deadline() -> None:
            fired.set()
            self.control.shutdown_active_socket(req_id)

        timer = threading.Timer(max(0.01, deadline - time.monotonic()), _on_deadline)
        timer.daemon = True
        timer.start()
        return timer, fired

    def _close_upstream(
        self,
        resp: Optional[http.client.HTTPResponse],
        conn: ConstrainedHTTPSConnection,
        watchdog: threading.Timer,
    ) -> None:
        watchdog.cancel()
        if resp is not None:
            try:
                resp.close()
            except OSError:
                pass
        try:
            conn.close()
        except OSError:
            pass
        conn.release_cancel_socket()

    def _call_upstream(
        self, req_id: Any, msg: Dict[str, Any], token: str, protocol_version: str
    ) -> UpstreamResponse:
        payload = strict_json_dumps(msg).encode("utf-8")
        headers = self._build_upstream_headers(token, protocol_version)
        deadline = time.monotonic() + self.http_timeout
        conn = ConstrainedHTTPSConnection(
            self.host,
            self.port,
            context=self.ssl_ctx,
            constraints=self.constraints,
            control=self.control,
            req_id=req_id,
            deadline=deadline,
            connect_host=self.connect_host,
        )
        watchdog, deadline_fired = self._start_http_watchdog(req_id, deadline)
        resp: Optional[http.client.HTTPResponse] = None
        try:
            conn.request("POST", "/mcp", body=payload, headers=headers)
            conn.set_remaining_timeout()
            resp = conn.getresponse()
            if deadline_fired.is_set() or time.monotonic() >= deadline:
                raise UpstreamTimeoutError()
            edge_vals = resp.headers.get_all(EDGE_HEADER_NAME) or []
            ctypes = resp.headers.get_all("Content-Type") or []
            www_auth = resp.headers.get_all("WWW-Authenticate") or []
            if not has_valid_edge_header(edge_vals):
                raise UpstreamEdgeError()
            body = b""
            if resp.status == 200 and has_json_content_type(ctypes):
                body = read_bounded_body(resp, MAX_RESPONSE_BYTES, deadline=deadline, conn=conn)
                if deadline_fired.is_set() or time.monotonic() >= deadline:
                    raise UpstreamTimeoutError()
            return UpstreamResponse(resp.status, ctypes, edge_vals, www_auth, body)
        except (InterruptedError, BridgeCodedError):
            raise
        except Exception:
            if (deadline_fired.is_set() or time.monotonic() >= deadline) and not self.control.is_cancelled(req_id):
                raise UpstreamTimeoutError()
            raise
        finally:
            self._close_upstream(resp, conn, watchdog)

    @staticmethod
    def _is_read_only_tool_call(msg: Dict[str, Any]) -> bool:
        params = msg.get("params")
        if not isinstance(params, dict):
            return False
        name = params.get("name")
        return isinstance(name, str) and name in READ_ONLY_TOOLS

    def _dispatch_with_retry(
        self, req_id: Any, msg: Dict[str, Any], protocol_version: str
    ) -> UpstreamResponse:
        token = self._get_token(req_id, force_refresh=False)
        self._verify_live_trust()
        up = self._call_upstream(req_id, msg, token, protocol_version)
        if (
            up.status == 401
            and has_valid_edge_header(up.edge_values)
            and has_bearer_challenge(up.www_authenticate)
            and not self.control.is_cancelled(req_id)
        ):
            self._clear_token_cache()
            if not self._is_read_only_tool_call(msg):
                return up
            self._verify_live_trust()
            token = self._get_token(req_id, force_refresh=True)
            self._verify_live_trust()
            up = self._call_upstream(req_id, msg, token, protocol_version)
        return up

    def _send_upstream_result(self, req_id: Any, up: UpstreamResponse) -> None:
        if up.status == 401:
            self.send_error(req_id, -32000, "authentication failed")
            return
        if up.status != 200:
            self.send_error(req_id, -32000, f"upstream HTTP {int(up.status)}")
            return
        if not has_json_content_type(up.content_types):
            self.send_error(req_id, -32603, "upstream response invalid: content-type")
            return
        try:
            parsed = strict_json_loads(up.body.decode("utf-8", errors="strict"))
        except Exception:
            self.send_error(req_id, -32603, "upstream response invalid: malformed json")
            return
        ok, reason = validate_jsonrpc_response(parsed, req_id)
        if not ok:
            self.send_error(req_id, -32603, reason)
            return
        self.send_json(parsed)

    def _handle_tools_call(self, req_id: Any, msg: Dict[str, Any], protocol_version: str) -> None:
        if not self.control.begin_call(req_id):
            return
        try:
            up = self._dispatch_with_retry(req_id, msg, protocol_version)
            if self.control.is_cancelled(req_id):
                return
            self._send_upstream_result(req_id, up)
        except InterruptedError:
            return
        except TrustGenerationError as exc:
            if not self.control.is_cancelled(req_id):
                self.send_error(req_id, exc.code, exc.public_message)
            self.control.cancel_all()
            self._wake_main_loop(code=3)
        except BridgeCodedError as exc:
            if not self.control.is_cancelled(req_id):
                self.send_error(req_id, exc.code, exc.public_message)
        except (CertConstraintError, ssl.SSLError):
            if not self.control.is_cancelled(req_id):
                self.send_error(req_id, -32000, "certificate validation failed")
        except (socket.timeout, TimeoutError):
            if not self.control.is_cancelled(req_id):
                self.send_error(req_id, -32000, "upstream request timed out")
        except (OSError, http.client.HTTPException):
            if not self.control.is_cancelled(req_id):
                self.send_error(req_id, -32000, "upstream connection failed")
        except Exception:
            if not self.control.is_cancelled(req_id):
                self.send_error(req_id, -32000, "bridge internal error")
        finally:
            self.control.end_call(req_id)

    def _worker_loop(self) -> None:
        while True:
            item = self.work_q.get()
            if item is None:
                return
            req_id, msg, protocol_version = item
            try:
                self._handle_tools_call(req_id, msg, protocol_version)
            except Exception:
                try:
                    self.send_error(req_id, -32000, "bridge internal error")
                except Exception:
                    pass

    def _handle_initialize(self, req_id: Any, msg: Dict[str, Any]) -> None:
        params = msg.get("params") if isinstance(msg.get("params"), dict) else {}
        client_ver = params.get("protocolVersion")
        if isinstance(client_ver, str) and client_ver in SUPPORTED_PROTOCOLS:
            self.negotiated_version = client_ver
        else:
            self.negotiated_version = SUPPORTED_PROTOCOLS[0]
        self.initialized = True
        self.send_json(
            {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "protocolVersion": self.negotiated_version,
                    "capabilities": {"tools": {}},
                    "serverInfo": {"name": "drydock-orchestration", "version": "1.0"},
                },
            }
        )

    def _dispatch_request(self, req_id: Any, method: str, msg: Dict[str, Any]) -> None:
        if method == "initialize":
            self._handle_initialize(req_id, msg)
        elif method == "ping":
            self.send_json({"jsonrpc": "2.0", "id": req_id, "result": {}})
        elif method == "tools/list":
            self.send_json({"jsonrpc": "2.0", "id": req_id, "result": {"tools": STATIC_TOOLS}})
        elif method == "tools/call":
            if not self.initialized:
                self.send_error(req_id, -32600, "Server not initialized")
                return
            try:
                enqueued = self.control.enqueue_call(req_id)
            except BridgeCodedError as exc:
                self.send_error(req_id, exc.code, exc.public_message)
                return
            if not enqueued:
                self.send_error(req_id, -32600, "Invalid Request")
                return
            self.work_q.put((req_id, msg, self.negotiated_version))
        else:
            self.send_error(req_id, -32601, "Method not found")

    def _dispatch_stdin_line(self, raw_line: bytes) -> None:
        stripped = raw_line.strip()
        if not stripped:
            return
        try:
            line = stripped.decode("utf-8", errors="strict")
            msg = strict_json_loads(line)
        except Exception:
            self.send_error(None, -32700, "Parse error")
            return
        if not isinstance(msg, dict):
            self.send_error(None, -32600, "Invalid Request")
            return
        raw_id = msg.get("id")
        err_id = raw_id if ("id" in msg and is_valid_rpc_id(raw_id)) else None
        if msg.get("jsonrpc") != "2.0" or not isinstance(msg.get("method"), str) or not msg["method"]:
            self.send_error(err_id, -32600, "Invalid Request")
            return
        method = msg["method"]
        if "id" not in msg:
            if method == "notifications/cancelled":
                params = msg.get("params")
                if isinstance(params, dict) and "requestId" in params and is_valid_rpc_id(params["requestId"]):
                    self.control.cancel(params["requestId"])
            return
        if not is_valid_rpc_id(raw_id):
            self.send_error(None, -32600, "Invalid Request")
            return
        self._dispatch_request(raw_id, method, msg)

    def _read_stdin_loop(self, stdin_fd: int, wake_r: int) -> None:
        buf = bytearray()
        while True:
            try:
                readable, _, _ = select.select([stdin_fd, wake_r], [], [])
            except InterruptedError:
                continue
            if wake_r in readable:
                return
            if stdin_fd not in readable:
                continue
            try:
                chunk = os.read(stdin_fd, 65536)
            except InterruptedError:
                continue
            if not chunk:
                if buf:
                    if len(buf) > MAX_STDIN_LINE_BYTES:
                        self.send_error(None, -32600, "request line too large")
                        self._wake_main_loop(code=2)
                        return
                    self._dispatch_stdin_line(bytes(buf))
                return
            buf.extend(chunk)
            while True:
                nl = buf.find(b"\n")
                if nl < 0:
                    if len(buf) > MAX_STDIN_LINE_BYTES:
                        self.send_error(None, -32600, "request line too large")
                        self._wake_main_loop(code=2)
                        return
                    break
                if nl > MAX_STDIN_LINE_BYTES:
                    self.send_error(None, -32600, "request line too large")
                    self._wake_main_loop(code=2)
                    return
                line_b = bytes(buf[:nl])
                del buf[:nl + 1]
                self._dispatch_stdin_line(line_b)
                if self._get_exit_code() is not None:
                    return

    def run(self) -> int:
        wake_r, wake_w = os.pipe()
        os.set_blocking(wake_r, False)
        os.set_blocking(wake_w, False)
        with self._wake_lock:
            self._wake_w = wake_w

        def _on_signal(signum: int, _frame: Any) -> None:
            if self._signal_code is None:
                self._signal_code = 128 + signum
            try:
                os.write(wake_w, b"s")
            except OSError:
                pass

        prev_int = signal.signal(signal.SIGINT, _on_signal)
        prev_term = signal.signal(signal.SIGTERM, _on_signal)
        worker = threading.Thread(target=self._worker_loop, daemon=True)
        worker.start()
        try:
            self._read_stdin_loop(sys.stdin.buffer.fileno(), wake_r)
        finally:
            signal.signal(signal.SIGINT, signal.SIG_IGN)
            signal.signal(signal.SIGTERM, signal.SIG_IGN)
            self.control.cancel_all()
            self.work_q.put(None)
            worker.join(timeout=max(5.0, self.control._kill_grace_secs + 3.0))
            with self._wake_lock:
                self._wake_w = None
            for fd in (wake_r, wake_w):
                try:
                    os.close(fd)
                except OSError:
                    pass
            signal.signal(signal.SIGINT, prev_int)
            signal.signal(signal.SIGTERM, prev_term)
        code = self._get_exit_code()
        return 0 if code is None else code


# ---------------------------------------------------------------------------
# CLI subcommands
# ---------------------------------------------------------------------------


def _add_common_trust_args(ap: argparse.ArgumentParser) -> None:
    ap.add_argument("--origin", required=True)
    ap.add_argument("--root", default=os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
    ap.add_argument("--real-home", default=None)
    ap.add_argument("--platform", default="kind")
    ap.add_argument("--disposable-trust-file", default=None)
    ap.add_argument("--disposable-trust-sha256", default=None)
    ap.add_argument("--env-token-helper", default=None)
    ap.add_argument("--env-gateway-ca", default=None)


def _cmd_bridge(args: argparse.Namespace) -> int:
    if args.ttl < 600 or args.ttl > 3600:
        sys.stderr.write("error: --ttl must be in 600..3600\n")
        return 2
    for name, val in (
        ("--http-timeout", args.http_timeout),
        ("--helper-timeout", args.helper_timeout),
        ("--kill-grace", args.kill_grace),
    ):
        if not math.isfinite(val) or val <= 0:
            sys.stderr.write(f"error: {name} must be a positive finite number\n")
            return 2
    real_home = args.real_home or _default_real_home()
    try:
        bridge = MCPBridge(
            origin=args.origin,
            root=args.root,
            real_home=real_home,
            platform=args.platform,
            ttl=args.ttl,
            scratch_home=args.scratch_home,
            system_path=args.system_path,
            disposable_trust_file=args.disposable_trust_file,
            disposable_trust_sha256=args.disposable_trust_sha256,
            env_token_helper=args.env_token_helper,
            env_gateway_ca=args.env_gateway_ca,
            acceptance_id=args.acceptance_id,
            connect_host=args.connect_host,
            http_timeout=args.http_timeout,
            helper_timeout=args.helper_timeout,
            kill_grace_secs=args.kill_grace,
        )
    except Exception as exc:
        sys.stderr.write(f"error: {type(exc).__name__}: {exc}\n")
        return 2
    return bridge.run()


def _cmd_resolve_trust(args: argparse.Namespace) -> int:
    real_home = args.real_home or _default_real_home()
    try:
        resolved = resolve_remote_trust(
            platform=args.platform,
            root=args.root,
            real_home=real_home,
            raw_origin=args.origin,
            disposable_trust_file=args.disposable_trust_file,
            disposable_trust_sha256=args.disposable_trust_sha256,
            env_token_helper=args.env_token_helper,
            env_gateway_ca=args.env_gateway_ca,
            copy_ca_to=args.copy_ca_to,
        )
    except CertConstraintError as exc:
        sys.stderr.write(f"error: CertConstraintError: {exc}\n")
        return 2
    except Exception as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 2
    sys.stdout.write(
        f"origin={resolved.origin}\n"
        f"generation={resolved.generation}\n"
        f"ca_path={resolved.ca_path}\n"
        f"ca_sha256={resolved.ca_sha256}\n"
        f"token_helper_path={resolved.token_helper_path}\n"
        f"token_helper_sha256={resolved.token_helper_sha256}\n"
        f"trust_file={resolved.trust_file}\n"
    )
    return 0


def _cmd_verify_trust(args: argparse.Namespace) -> int:
    real_home = args.real_home or _default_real_home()
    try:
        verify_live_trust(
            platform=args.platform,
            root=args.root,
            real_home=real_home,
            origin=args.origin,
            expected_generation=args.expected_generation,
            expected_ca_sha256=args.expected_ca_sha256,
            expected_helper_path=args.expected_helper_path,
            expected_helper_sha256=args.expected_helper_sha256,
            disposable_trust_file=args.disposable_trust_file,
            disposable_trust_sha256=args.disposable_trust_sha256,
            env_token_helper=args.env_token_helper,
        )
    except CertConstraintError as exc:
        sys.stderr.write(f"error: CertConstraintError: {exc}\n")
        return 2
    except Exception as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 2
    return 0


def _cmd_normalize_origin(args: argparse.Namespace) -> int:
    try:
        canon, _, _ = normalize_gateway_origin(args.origin)
    except ValueError as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 2
    sys.stdout.write(canon + "\n")
    return 0


def _cmd_pr_review_path(args: argparse.Namespace) -> int:
    try:
        dir_fd, _, canon = prreview_open_parent(args.receipt)
        os.close(dir_fd)
    except Exception as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 2
    sys.stdout.write(canon + "\n")
    return 0


def _cmd_pr_review_reserve_gen(args: argparse.Namespace) -> int:
    try:
        inode_token, canon = prreview_reserve_gen(args.receipt, args.generation)
    except Exception as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 2
    sys.stdout.write(f"{inode_token}\n{canon}\n")
    return 0


def _cmd_pr_review_verify_gen(args: argparse.Namespace) -> int:
    try:
        canon = prreview_verify_gen(args.receipt, args.generation)
    except Exception as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 2
    sys.stdout.write(canon + "\n")
    return 0


def _cmd_pr_review_cleanup_gen(args: argparse.Namespace) -> int:
    try:
        prreview_cleanup_gen(args.receipt, args.inode)
    except Exception as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 1
    return 0


def _cmd_pr_review_retire_gen(args: argparse.Namespace) -> int:
    try:
        retired = prreview_retire_gen(args.receipt)
    except Exception as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 1
    sys.stdout.write(retired + "\n")
    return 0


def _build_arg_parser() -> argparse.ArgumentParser:
    ap = argparse.ArgumentParser(
        description="Drydock remote MCP stdio bridge and trust helper",
        allow_abbrev=False,
    )
    sub = ap.add_subparsers(dest="subcommand", required=True)

    p_bridge = sub.add_parser("bridge", help="Run fixed-origin MCP stdio bridge", allow_abbrev=False)
    _add_common_trust_args(p_bridge)
    p_bridge.add_argument("--ttl", type=int, default=3600)
    p_bridge.add_argument("--scratch-home", default=None)
    p_bridge.add_argument("--system-path", default=None)
    p_bridge.add_argument("--acceptance-id", default=None)
    p_bridge.add_argument("--connect-host", default=None, help="Test-only TCP connect override preserving TLS SNI")
    p_bridge.add_argument("--http-timeout", type=float, default=HTTP_TIMEOUT_SECS)
    p_bridge.add_argument("--helper-timeout", type=float, default=HELPER_DEADLINE_SECS)
    p_bridge.add_argument("--kill-grace", type=float, default=KILL_GRACE_SECS)
    p_bridge.set_defaults(func=_cmd_bridge)

    p_res = sub.add_parser("resolve-trust", help="Resolve and verify enrolled remote/disposable trust", allow_abbrev=False)
    _add_common_trust_args(p_res)
    p_res.add_argument("--copy-ca-to", default=None)
    p_res.set_defaults(func=_cmd_resolve_trust)

    p_ver = sub.add_parser("verify-trust", help="Re-verify live trust generation, CA, and helper", allow_abbrev=False)
    _add_common_trust_args(p_ver)
    p_ver.add_argument("--expected-generation", type=int, required=True)
    p_ver.add_argument("--expected-ca-sha256", required=True)
    p_ver.add_argument("--expected-helper-path", required=True)
    p_ver.add_argument("--expected-helper-sha256", required=True)
    p_ver.set_defaults(func=_cmd_verify_trust)

    p_norm = sub.add_parser("normalize-origin", help="Canonicalize a bare HTTPS gateway origin", allow_abbrev=False)
    p_norm.add_argument("--origin", required=True)
    p_norm.set_defaults(func=_cmd_normalize_origin)

    p_path = sub.add_parser("pr-review-path", help="Normalize and validate a pr-review receipt path", allow_abbrev=False)
    p_path.add_argument("--receipt", required=True)
    p_path.set_defaults(func=_cmd_pr_review_path)

    p_rsv = sub.add_parser("pr-review-reserve-gen", help="Atomically reserve <receipt>.gen under directory flock", allow_abbrev=False)
    p_rsv.add_argument("--receipt", required=True)
    p_rsv.add_argument("--generation", type=int, required=True)
    p_rsv.set_defaults(func=_cmd_pr_review_reserve_gen)

    p_vgen = sub.add_parser("pr-review-verify-gen", help="Verify <receipt>.gen matches active generation", allow_abbrev=False)
    p_vgen.add_argument("--receipt", required=True)
    p_vgen.add_argument("--generation", type=int, required=True)
    p_vgen.set_defaults(func=_cmd_pr_review_verify_gen)

    p_cgen = sub.add_parser("pr-review-cleanup-gen", help="Conditionally remove unused <receipt>.gen if receipt absent", allow_abbrev=False)
    p_cgen.add_argument("--receipt", required=True)
    p_cgen.add_argument("--inode", required=True)
    p_cgen.set_defaults(func=_cmd_pr_review_cleanup_gen)

    p_ret = sub.add_parser("pr-review-retire-gen", help="Manually retire an orphan <receipt>.gen sidecar", allow_abbrev=False)
    p_ret.add_argument("--receipt", required=True)
    p_ret.set_defaults(func=_cmd_pr_review_retire_gen)

    return ap


def main(argv: Optional[List[str]] = None) -> int:
    ap = _build_arg_parser()
    args = ap.parse_args(argv)
    return int(args.func(args))


if __name__ == "__main__":
    raise SystemExit(main())
