#!/usr/bin/env python3
"""Comprehensive stdlib unittest suite for hack/orchestrator-bridge.py.

Runs under /usr/bin/python3 -I -B -W always -m unittest discover -s hack -p '*_test.py' -v.
"""
from __future__ import annotations

import base64
import fcntl
import hashlib
import http.server
import importlib.util
import ipaddress
import json
import os
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from typing import Any, Dict, List, Optional, Tuple

HACK_DIR = os.path.dirname(os.path.abspath(__file__))
BRIDGE_PATH = os.path.join(HACK_DIR, "orchestrator-bridge.py")
PYTHON = "/usr/bin/python3"
CURL = "/usr/bin/curl"
OPENSSL = "/usr/bin/openssl"

TEST_DOMAIN = "example.test"
TEST_HOST = f"drydock.{TEST_DOMAIN}"
TEST_OTHER_HOST = f"other.{TEST_DOMAIN}"
TEST_EVIL_DOT_HOST = f"evil{TEST_DOMAIN}"
TEST_IPV4_NET = "198.51.100.0/255.255.255.0"
TEST_IPV4_ALLOWED = "198.51.100.10"
TEST_IPV4_FORBIDDEN = "203.0.113.10"
VALID_ACCEPTANCE_ID = "drydock-acceptance-0123456789abcdef0123456789abcdef"


def _load_bridge_module() -> Any:
    spec = importlib.util.spec_from_file_location("orchestrator_bridge", BRIDGE_PATH)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    sys.modules["orchestrator_bridge"] = mod
    spec.loader.exec_module(mod)
    return mod


bridge_mod = _load_bridge_module()


def read_text(path: str) -> str:
    with open(path, "r", encoding="utf-8") as f:
        return f.read()


def read_bytes(path: str) -> bytes:
    with open(path, "rb") as f:
        return f.read()


def write_text(path: str, content: str, mode: int = 0o600) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)
    os.chmod(path, mode)


def sha256_file(path: str) -> str:
    return hashlib.sha256(read_bytes(path)).hexdigest()


def pem_to_der(path: str) -> bytes:
    lines = [ln.strip() for ln in read_text(path).splitlines() if ln.strip() and not ln.startswith("-----")]
    return base64.b64decode("".join(lines))


def run_cmd(cmd: List[str], *, check: bool = True) -> subprocess.CompletedProcess:
    p = subprocess.run(cmd, capture_output=True, text=True)
    if check and p.returncode != 0:
        raise RuntimeError(f"cmd failed ({p.returncode}): {cmd}\nstdout={p.stdout}\nstderr={p.stderr}")
    return p


def make_jwt(exp: Any, *, sub: str = "system:serviceaccount:kagent:drydock-orchestrator") -> str:
    hdr = base64.urlsafe_b64encode(b'{"alg":"RS256","typ":"JWT"}').decode("ascii").rstrip("=")
    pay_bytes = json.dumps({"sub": sub, "exp": exp}, separators=(",", ":")).encode("utf-8")
    pay = base64.urlsafe_b64encode(pay_bytes).decode("ascii").rstrip("=")
    sig = base64.urlsafe_b64encode(b"synthetic-sig-not-a-secret").decode("ascii").rstrip("=")
    return f"{hdr}.{pay}.{sig}"


def der_tlv(tag: int, val: bytes) -> bytes:
    n = len(val)
    if n < 0x80:
        lb = bytes([n])
    else:
        raw = n.to_bytes((n.bit_length() + 7) // 8, "big")
        lb = bytes([0x80 | len(raw)]) + raw
    return bytes([tag]) + lb + val


def generate_pki(pki_dir: str) -> Dict[str, str]:
    """Generate a 1-tier Offline Name-Constrained Edge Root CA plus positive & negative fixtures."""
    paths: Dict[str, str] = {}

    def make_ca(name: str, v3_ca_lines: List[str]) -> Tuple[str, str]:
        k = os.path.join(pki_dir, f"{name}.key")
        c = os.path.join(pki_dir, f"{name}.crt")
        cnf = os.path.join(pki_dir, f"{name}.cnf")
        write_text(
            cnf,
            "[req]\ndistinguished_name=dn\nx509_extensions=v3_ca\nprompt=no\n"
            f"[dn]\nCN=berth-{name}\n[v3_ca]\n" + "\n".join(v3_ca_lines) + "\n",
        )
        run_cmd([OPENSSL, "ecparam", "-name", "prime256v1", "-genkey", "-noout", "-out", k])
        run_cmd([OPENSSL, "req", "-x509", "-new", "-key", k, "-sha256", "-days", "30", "-config", cnf, "-out", c])
        os.chmod(c, 0o600)
        os.chmod(k, 0o600)
        paths[f"{name}_crt"] = c
        paths[f"{name}_key"] = k
        return c, k

    valid_ca_exts = [
        "basicConstraints=critical,CA:TRUE,pathlen:0",
        "keyUsage=critical,keyCertSign,cRLSign",
        "subjectKeyIdentifier=hash",
        f"nameConstraints=critical,permitted;DNS:{TEST_DOMAIN},permitted;IP:{TEST_IPV4_NET}",
    ]
    ca_crt, ca_key = make_ca("ca", valid_ca_exts)
    wca_crt, wca_key = make_ca("wrong_ca", valid_ca_exts)

    ca_pem = read_text(ca_crt)
    wca_pem = read_text(wca_crt)

    for fname, body in (
        ("multi_ca", ca_pem + "\n" + wca_pem),
        ("smuggled_x509_ca", ca_pem + "\n" + wca_pem.replace("CERTIFICATE-----", "X509 CERTIFICATE-----")),
        ("smuggled_trusted_ca", ca_pem + "\n" + wca_pem.replace("CERTIFICATE-----", "TRUSTED CERTIFICATE-----")),
        ("garbage_line_ca", "# trailing comment not allowed\n" + ca_pem),
    ):
        p = os.path.join(pki_dir, f"{fname}.crt")
        write_text(p, body, mode=0o600)
        paths[f"{fname}_crt"] = p

    make_ca("excluded_ca", [
        "basicConstraints=critical,CA:TRUE,pathlen:0",
        "keyUsage=critical,keyCertSign",
        f"nameConstraints=critical,permitted;DNS:{TEST_DOMAIN},excluded;DNS:bad.{TEST_DOMAIN}",
    ])
    make_ca("no_bc_ca", [
        "keyUsage=critical,keyCertSign",
        f"nameConstraints=critical,permitted;DNS:{TEST_DOMAIN}",
    ])
    make_ca("noncrit_bc_ca", [
        "basicConstraints=CA:TRUE,pathlen:0",
        "keyUsage=critical,keyCertSign",
        f"nameConstraints=critical,permitted;DNS:{TEST_DOMAIN}",
    ])
    make_ca("pathlen1_ca", [
        "basicConstraints=critical,CA:TRUE,pathlen:1",
        "keyUsage=critical,keyCertSign",
        f"nameConstraints=critical,permitted;DNS:{TEST_DOMAIN}",
    ])
    make_ca("no_pathlen_ca", [
        "basicConstraints=critical,CA:TRUE",
        "keyUsage=critical,keyCertSign",
        f"nameConstraints=critical,permitted;DNS:{TEST_DOMAIN}",
    ])
    make_ca("no_nc_ca", [
        "basicConstraints=critical,CA:TRUE,pathlen:0",
        "keyUsage=critical,keyCertSign",
    ])
    make_ca("noncrit_nc_ca", [
        "basicConstraints=critical,CA:TRUE,pathlen:0",
        "keyUsage=critical,keyCertSign",
        f"nameConstraints=permitted;DNS:{TEST_DOMAIN}",
    ])
    make_ca("slash0_ca", [
        "basicConstraints=critical,CA:TRUE,pathlen:0",
        "keyUsage=critical,keyCertSign",
        f"nameConstraints=critical,permitted;DNS:{TEST_DOMAIN},permitted;IP:0.0.0.0/0.0.0.0",
    ])

    def issue_leaf(
        name: str,
        cn: str,
        san: Optional[str],
        signer_crt: str = ca_crt,
        signer_key: str = ca_key,
    ) -> Tuple[str, str]:
        l_key = os.path.join(pki_dir, f"{name}.key")
        l_csr = os.path.join(pki_dir, f"{name}.csr")
        l_crt = os.path.join(pki_dir, f"{name}.crt")
        l_ext = os.path.join(pki_dir, f"{name}.ext")
        ext_lines = [
            "basicConstraints=critical,CA:FALSE",
            "keyUsage=critical,digitalSignature",
            "extendedKeyUsage=serverAuth",
        ]
        if san is not None:
            ext_lines.append(f"subjectAltName={san}")
        write_text(l_ext, "\n".join(ext_lines) + "\n")
        run_cmd([OPENSSL, "ecparam", "-name", "prime256v1", "-genkey", "-noout", "-out", l_key])
        run_cmd([OPENSSL, "req", "-new", "-key", l_key, "-subj", f"/CN={cn}", "-out", l_csr])
        run_cmd([
            OPENSSL, "x509", "-req", "-in", l_csr, "-CA", signer_crt, "-CAkey", signer_key,
            "-CAcreateserial", "-out", l_crt, "-days", "7", "-sha256", "-extfile", l_ext,
        ])
        paths[f"{name}_crt"] = l_crt
        paths[f"{name}_key"] = l_key
        return l_crt, l_key

    issue_leaf("valid", TEST_HOST, f"DNS:{TEST_HOST}")
    issue_leaf("valid_with_ip", TEST_HOST, f"DNS:{TEST_HOST},IP:{TEST_IPV4_ALLOWED}")
    issue_leaf("valid_ip_cn", TEST_IPV4_ALLOWED, f"DNS:{TEST_HOST}")
    issue_leaf("dual_dns", TEST_HOST, f"DNS:{TEST_HOST},DNS:forbidden.invalid")
    issue_leaf("dot_boundary", TEST_EVIL_DOT_HOST, f"DNS:{TEST_EVIL_DOT_HOST}")
    issue_leaf("dual_ip", TEST_HOST, f"DNS:{TEST_HOST},IP:{TEST_IPV4_FORBIDDEN}")
    issue_leaf("ipv6_san", TEST_HOST, f"DNS:{TEST_HOST},IP:2001:db8::1")
    issue_leaf("uri_san", TEST_HOST, f"DNS:{TEST_HOST},URI:https://{TEST_HOST}")
    issue_leaf("no_san", TEST_HOST, None)
    issue_leaf("bad_dns_cn", "evil.invalid", f"DNS:{TEST_HOST}")
    issue_leaf("bad_ip_cn", TEST_IPV4_FORBIDDEN, f"DNS:{TEST_HOST}")
    issue_leaf("wrong_root", TEST_HOST, f"DNS:{TEST_HOST}", signer_crt=wca_crt, signer_key=wca_key)
    issue_leaf("wrong_host", TEST_OTHER_HOST, f"DNS:{TEST_OTHER_HOST}")
    return paths


class RecordingHTTPSServer:
    """Configurable local TLS HTTP server recording requests & simulating fault modes."""

    def __init__(self, certfile: str, keyfile: str) -> None:
        self.requests: List[Dict[str, Any]] = []
        self.mode: str = "ok"
        self._401_remaining = 0
        self.body_started = threading.Event()
        self.lock = threading.Lock()
        outer = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt: str, *args: Any) -> None:
                pass

            def _send_simple(
                self,
                status: int,
                body: bytes,
                *,
                ctype: Optional[str] = "application/json",
                edge: Optional[str] = "agentgateway",
                www_auth: Optional[str] = None,
            ) -> None:
                self.send_response(status)
                if edge is not None:
                    self.send_header("X-Drydock-Edge", edge)
                if ctype is not None:
                    self.send_header("Content-Type", ctype)
                if www_auth is not None:
                    self.send_header("WWW-Authenticate", www_auth)
                self.send_header("Content-Length", str(len(body)))
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(body)

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                raw = self.rfile.read(length) if length > 0 else b""
                with outer.lock:
                    outer.requests.append({
                        "path": self.path,
                        "headers": {k.lower(): v for k, v in self.headers.items()},
                        "body": raw.decode("utf-8", errors="replace"),
                    })
                    mode = outer.mode
                    if mode in ("401_once", "401_once_lower_params") and outer._401_remaining > 0:
                        outer._401_remaining -= 1
                        mode = "force_401_lower" if mode == "401_once_lower_params" else "force_401"

                req_obj = json.loads(raw.decode("utf-8")) if raw else {}
                req_id = req_obj.get("id")

                if mode == "force_401":
                    self._send_simple(401, b"unauthorized", ctype="text/plain", www_auth="Bearer")
                elif mode == "force_401_lower":
                    self._send_simple(401, b"unauthorized", ctype="text/plain", www_auth='bearer realm="drydock"')
                elif mode == "bare_401":
                    self._send_simple(401, b"unauthorized", ctype="text/plain", www_auth=None)
                elif mode == "basic_401":
                    self._send_simple(401, b"unauthorized", ctype="text/plain", www_auth='Basic realm="x"')
                elif mode == "prefix_trick_401":
                    self._send_simple(401, b"unauthorized", ctype="text/plain", www_auth="BearerToken")
                elif mode == "no_edge_401":
                    self._send_simple(401, b"unauthorized", ctype="text/plain", edge=None, www_auth="Bearer")
                elif mode == "double_401":
                    self._send_simple(401, b"still unauthorized", ctype="text/plain", www_auth="Bearer")
                elif mode == "text_502":
                    self._send_simple(502, b"SECRET_UPSTREAM_BODY\nsecond line", ctype="text/plain")
                elif mode == "missing_edge_200":
                    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "result": {}}).encode("utf-8")
                    self._send_simple(200, body, edge=None)
                elif mode == "wrong_edge_200":
                    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "result": {}}).encode("utf-8")
                    self._send_simple(200, body, edge="other-proxy")
                elif mode == "wrong_ctype_200":
                    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "result": {}}).encode("utf-8")
                    self._send_simple(200, body, ctype="text/event-stream")
                elif mode == "request_shaped":
                    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": "evil/call", "params": {}}).encode("utf-8")
                    self._send_simple(200, body)
                elif mode == "id_type_mismatch":
                    wrong_id = str(req_id) if isinstance(req_id, int) else 999
                    body = json.dumps({"jsonrpc": "2.0", "id": wrong_id, "result": {}}).encode("utf-8")
                    self._send_simple(200, body)
                elif mode == "dual_result_error":
                    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "result": {}, "error": {"code": -1, "message": "x"}}).encode("utf-8")
                    self._send_simple(200, body)
                elif mode == "neither_result_error":
                    body = json.dumps({"jsonrpc": "2.0", "id": req_id}).encode("utf-8")
                    self._send_simple(200, body)
                elif mode == "malformed_error":
                    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "error": {"code": True, "message": "x"}}).encode("utf-8")
                    self._send_simple(200, body)
                elif mode == "nan_json":
                    body = f'{{"jsonrpc":"2.0","id":{json.dumps(req_id)},"result":{{"v":NaN}}}}'.encode("utf-8")
                    self._send_simple(200, body)
                elif mode == "oversized_chunked":
                    self.send_response(200)
                    self.send_header("X-Drydock-Edge", "agentgateway")
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Transfer-Encoding", "chunked")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    chunk = b"A" * 65536
                    hdr = f"{len(chunk):x}\r\n".encode("ascii")
                    try:
                        for _ in range(140):
                            self.wfile.write(hdr + chunk + b"\r\n")
                            self.wfile.flush()
                        self.wfile.write(b"0\r\n\r\n")
                    except OSError:
                        pass
                elif mode == "slow_drip":
                    self.send_response(200)
                    self.send_header("X-Drydock-Edge", "agentgateway")
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Transfer-Encoding", "chunked")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    try:
                        for _ in range(40):
                            self.wfile.write(b"1\r\n \r\n")
                            self.wfile.flush()
                            time.sleep(0.18)
                    except OSError:
                        pass
                elif mode == "slow_drip_headers":
                    try:
                        self.wfile.write(b"HTTP/1.1 200 OK\r\n")
                        self.wfile.flush()
                        for idx in range(30):
                            time.sleep(0.15)
                            self.wfile.write(f"X-Pad-{idx}: value\r\n".encode("ascii"))
                            self.wfile.flush()
                        self.wfile.write(
                            b"X-Drydock-Edge: agentgateway\r\nContent-Type: application/json\r\n"
                            b"Content-Length: 2\r\nConnection: close\r\n\r\n{}"
                        )
                        self.wfile.flush()
                    except OSError:
                        pass
                elif mode == "stall_body":
                    self.send_response(200)
                    self.send_header("X-Drydock-Edge", "agentgateway")
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    try:
                        self.wfile.write(b'{"jsonrpc":"2.0","id":')
                        self.wfile.flush()
                        outer.body_started.set()
                        time.sleep(30.0)
                    except OSError:
                        pass
                elif mode == "truncated_content_length":
                    body = json.dumps({
                        "jsonrpc": "2.0",
                        "id": req_id,
                        "result": {"content": [{"type": "text", "text": "truncated-valid-json"}], "isError": False},
                    }).encode("utf-8")
                    self.send_response(200)
                    self.send_header("X-Drydock-Edge", "agentgateway")
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body) + 50))
                    self.send_header("Connection", "close")
                    self.end_headers()
                    try:
                        self.wfile.write(body)
                        self.wfile.flush()
                    except OSError:
                        pass
                elif mode == "stall_content_length":
                    self.send_response(200)
                    self.send_header("X-Drydock-Edge", "agentgateway")
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", "200")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    try:
                        self.wfile.write(b'{"jsonrpc":"2.0","id":')
                        self.wfile.flush()
                        time.sleep(30.0)
                    except OSError:
                        pass
                else:
                    body = json.dumps({
                        "jsonrpc": "2.0",
                        "id": req_id,
                        "result": {"content": [{"type": "text", "text": "ok"}], "isError": False},
                    }).encode("utf-8")
                    self._send_simple(200, body, ctype="application/json; charset=utf-8")

        self.httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(certfile=certfile, keyfile=keyfile)
        self.httpd.socket = ctx.wrap_socket(self.httpd.socket, server_side=True)
        self.port = self.httpd.server_address[1]
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    def close(self) -> None:
        self.httpd.shutdown()
        self.httpd.server_close()


class SwitchableTLSServer:
    """TCP server toggling between stalled TLS handshakes and valid TLS HTTP 200."""

    def __init__(self, certfile: str, keyfile: str) -> None:
        self.stall_tls = False
        self.accepted = threading.Event()
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(16)
        self.port = self.sock.getsockname()[1]
        self._ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        self._ctx.load_cert_chain(certfile=certfile, keyfile=keyfile)
        self._stop = False
        self._clients: List[socket.socket] = []
        self._t = threading.Thread(target=self._loop, daemon=True)
        self._t.start()

    def _serve_ok_conn(self, raw_c: socket.socket) -> None:
        tls_c: Optional[ssl.SSLSocket] = None
        try:
            tls_c = self._ctx.wrap_socket(raw_c, server_side=True)
            data = b""
            while b"\r\n\r\n" not in data:
                chunk = tls_c.recv(4096)
                if not chunk:
                    return
                data += chunk
            head, rest = data.split(b"\r\n\r\n", 1)
            clen = 0
            for line in head.decode("ascii", errors="ignore").splitlines()[1:]:
                if line.lower().startswith("content-length:"):
                    clen = int(line.split(":", 1)[1].strip())
            while len(rest) < clen:
                chunk = tls_c.recv(4096)
                if not chunk:
                    break
                rest += chunk
            req_obj = json.loads(rest.decode("utf-8")) if rest else {}
            body = json.dumps({
                "jsonrpc": "2.0",
                "id": req_obj.get("id"),
                "result": {"content": [{"type": "text", "text": "recovered"}], "isError": False},
            }).encode("utf-8")
            resp = (
                b"HTTP/1.1 200 OK\r\n"
                b"X-Drydock-Edge: agentgateway\r\n"
                b"Content-Type: application/json\r\n"
                + f"Content-Length: {len(body)}\r\n".encode("ascii")
                + b"Connection: close\r\n\r\n"
                + body
            )
            tls_c.sendall(resp)
        except OSError:
            pass
        finally:
            if tls_c is not None:
                try:
                    tls_c.close()
                except OSError:
                    pass
            try:
                raw_c.close()
            except OSError:
                pass

    def _loop(self) -> None:
        self.sock.settimeout(0.1)
        while not self._stop:
            try:
                c, _ = self.sock.accept()
            except socket.timeout:
                continue
            except OSError:
                break
            self.accepted.set()
            if self.stall_tls:
                self._clients.append(c)
            else:
                threading.Thread(target=self._serve_ok_conn, args=(c,), daemon=True).start()

    def close(self) -> None:
        self._stop = True
        try:
            self.sock.close()
        except OSError:
            pass
        for c in self._clients:
            try:
                c.close()
            except OSError:
                pass


def write_helper_script(path: str, log_file: str, *, mode_file: str, env_file: Optional[str] = None) -> None:
    env_dump = f"/usr/bin/env > {env_file!r}\n" if env_file else ""
    script = f"""#!/bin/sh
set -eu
{env_dump}echo "CALL $*" >> {log_file!r}
mode="$(cat {mode_file!r} 2>/dev/null || echo ok)"
if [ "$mode" = "block" ]; then
  /bin/sleep 60 &
  echo "$!" > "{mode_file}.grandchild.pid"
  wait
fi
if [ "$mode" = "block_ignore_term" ]; then
  trap '' TERM
  /bin/sh -c 'trap "" TERM; exec /bin/sleep 60' &
  echo "$!" > "{mode_file}.grandchild.pid"
  wait
fi
if [ "$mode" = "leader_dies_gc_ignores_term" ]; then
  /bin/sh -c 'trap "" TERM; exec /bin/sleep 60' </dev/null >/dev/null 2>&1 &
  echo "$!" > "{mode_file}.grandchild.pid"
  /bin/sleep 60
fi
if [ "$mode" = "detach_child_ok" ]; then
  /bin/sleep 60 </dev/null >/dev/null 2>&1 &
  echo "$!" > "{mode_file}.grandchild.pid"
fi
if [ "$mode" = "slow_ok" ]; then
  /bin/sleep 0.6
fi
if [ "$mode" = "fail_secret" ]; then
  echo "LEAK_PATH=/private/secret/key failed" >&2
  exit 1
fi
if [ "$mode" = "bad_bearer" ]; then
  echo "bad bearer with spaces"
  exit 0
fi
if [ "$mode" = "huge_output" ]; then
  exec {PYTHON} -I -B -c 'print("A" * 32768)'
fi
if [ "$mode" = "short_exp" ]; then
  exec {PYTHON} -I -B -c '
import base64, json, time
hdr = base64.urlsafe_b64encode(b"{{\\"alg\\":\\"RS256\\"}}").decode().rstrip("=")
pay = base64.urlsafe_b64encode(json.dumps({{"sub":"s","exp": int(time.time()) + 10}}, separators=(",",":")).encode()).decode().rstrip("=")
print(f"{{hdr}}.{{pay}}.sig")
'
fi
exec {PYTHON} -I -B -c '
import base64, json, time
hdr = base64.urlsafe_b64encode(b"{{\\"alg\\":\\"RS256\\"}}").decode().rstrip("=")
pay = base64.urlsafe_b64encode(json.dumps({{"sub":"drydock-orchestrator","exp": int(time.time()) + 1800}}, separators=(",",":")).encode()).decode().rstrip("=")
print(f"{{hdr}}.{{pay}}.sig")
'
"""
    write_text(path, script, mode=0o700)


def write_remote_trust(
    real_home: str,
    entries: Dict[str, Dict[str, Any]],
) -> str:
    trust_dir = os.path.join(real_home, ".config", "drydock")
    os.makedirs(trust_dir, exist_ok=True)
    os.chmod(trust_dir, 0o700)
    trust_path = os.path.join(trust_dir, "remote-trust.json")
    write_text(trust_path, json.dumps(entries, indent=2) + "\n", mode=0o600)
    return trust_path


def make_trust_entry(ca_path: str, helper_path: str, generation: int = 1, **extra: Any) -> Dict[str, Any]:
    entry: Dict[str, Any] = {
        "ca_path": ca_path,
        "ca_sha256": sha256_file(ca_path),
        "token_helper_path": helper_path,
        "token_helper_sha256": sha256_file(helper_path),
        "generation": generation,
    }
    entry.update(extra)
    return entry


class BridgeHarness:
    def __init__(
        self,
        *,
        origin: str,
        root: str,
        real_home: str,
        scratch_home: Optional[str] = None,
        platform: str = "kind",
        ttl: int = 1800,
        disposable_trust_file: Optional[str] = None,
        disposable_trust_sha256: Optional[str] = None,
        acceptance_id: Optional[str] = None,
        http_timeout: Optional[float] = None,
        helper_timeout: Optional[float] = None,
        kill_grace: Optional[float] = None,
        extra_env: Optional[Dict[str, str]] = None,
    ) -> None:
        cmd = [
            PYTHON, "-I", "-B", "-W", "always", BRIDGE_PATH,
            "bridge",
            "--origin", origin,
            "--root", root,
            "--real-home", real_home,
            "--platform", platform,
            "--ttl", str(ttl),
            "--connect-host", "127.0.0.1",
        ]
        if scratch_home is not None:
            cmd.extend(["--scratch-home", scratch_home])
        if disposable_trust_file is not None:
            cmd.extend(["--disposable-trust-file", disposable_trust_file])
        if disposable_trust_sha256 is not None:
            cmd.extend(["--disposable-trust-sha256", disposable_trust_sha256])
        if acceptance_id is not None:
            cmd.extend(["--acceptance-id", acceptance_id])
        if http_timeout is not None:
            cmd.extend(["--http-timeout", str(http_timeout)])
        if helper_timeout is not None:
            cmd.extend(["--helper-timeout", str(helper_timeout)])
        if kill_grace is not None:
            cmd.extend(["--kill-grace", str(kill_grace)])
        env = dict(os.environ)
        if extra_env:
            env.update(extra_env)
        self.proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
        )
        self._stderr_lock = threading.Lock()
        self._stderr_chunks: List[bytes] = []
        self._stderr_thread = threading.Thread(target=self._drain_stderr, daemon=True)
        self._stderr_thread.start()

    def _drain_stderr(self) -> None:
        assert self.proc.stderr is not None
        while True:
            chunk = self.proc.stderr.read(4096)
            if not chunk:
                break
            with self._stderr_lock:
                self._stderr_chunks.append(chunk)

    def send(self, obj: Any) -> None:
        assert self.proc.stdin is not None
        self.proc.stdin.write((json.dumps(obj, separators=(",", ":")) + "\n").encode("utf-8"))
        self.proc.stdin.flush()

    def send_raw(self, raw: bytes) -> None:
        assert self.proc.stdin is not None
        self.proc.stdin.write(raw)
        self.proc.stdin.flush()

    def recv(self, timeout: float = 5.0) -> Dict[str, Any]:
        assert self.proc.stdout is not None
        res: List[bytes] = []

        def _r() -> None:
            res.append(self.proc.stdout.readline())

        t = threading.Thread(target=_r, daemon=True)
        t.start()
        t.join(timeout)
        if t.is_alive() or not res or not res[0]:
            raise TimeoutError(f"timed out reading bridge stdout (stderr={self.peek_stderr()!r})")
        return json.loads(res[0].decode("utf-8"))

    def peek_stderr(self) -> str:
        with self._stderr_lock:
            return b"".join(self._stderr_chunks).decode("utf-8", errors="replace")

    def fd_count(self) -> Optional[int]:
        proc_fd = f"/proc/{self.proc.pid}/fd"
        if os.path.isdir(proc_fd):
            try:
                return len(os.listdir(proc_fd))
            except OSError:
                return None
        lsof = shutil.which("lsof") or ("/usr/sbin/lsof" if os.path.exists("/usr/sbin/lsof") else None)
        if not lsof:
            return None
        p = subprocess.run([lsof, "-n", "-P", "-p", str(self.proc.pid)], capture_output=True, text=True)
        if p.returncode != 0:
            return None
        return len(p.stdout.splitlines())

    def close(self, *, close_stdin: bool = True, timeout: float = 5.0) -> Tuple[int, str]:
        if close_stdin and self.proc.stdin is not None:
            try:
                self.proc.stdin.close()
            except OSError:
                pass
        rc = self.proc.wait(timeout=timeout)
        self._stderr_thread.join(timeout=2.0)
        err = self.peek_stderr()
        for stream in (self.proc.stdin, self.proc.stdout, self.proc.stderr):
            if stream is not None:
                try:
                    stream.close()
                except OSError:
                    pass
        assert "ResourceWarning" not in err, f"ResourceWarning in bridge stderr:\n{err}"
        assert "Warning:" not in err, f"Warning in bridge stderr:\n{err}"
        return rc, err


def wait_pid_dead(pid: int, timeout: float = 3.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return True
        time.sleep(0.05)
    return False


class OrchestratorBridgeTest(unittest.TestCase):
    pki: Dict[str, str]
    tmp_ctx: tempfile.TemporaryDirectory
    tmp: str
    fake_root: str
    real_home: str
    scratch_home: str

    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp_ctx = tempfile.TemporaryDirectory(prefix="drydock-bridge-test-")
        cls.tmp = os.path.realpath(cls.tmp_ctx.name)
        cls.pki = generate_pki(os.path.join(cls.tmp, "pki"))
        cls.fake_root = os.path.join(cls.tmp, "repo-root")
        os.makedirs(os.path.join(cls.fake_root, "hack"), mode=0o755, exist_ok=True)
        os.chmod(os.path.join(cls.fake_root, "hack"), 0o755)
        cls.real_home = os.path.join(cls.tmp, "real-home")
        os.makedirs(cls.real_home, mode=0o700, exist_ok=True)
        cls.scratch_home = os.path.join(cls.tmp, "scratch-home")
        os.makedirs(cls.scratch_home, mode=0o700, exist_ok=True)

    @classmethod
    def tearDownClass(cls) -> None:
        cls.tmp_ctx.cleanup()

    def test_01_origin_normalization_strips_443_and_rejects_bad(self) -> None:
        b = bridge_mod
        self.assertEqual(b.normalize_gateway_origin("HTTPS://Gateway.Example.Test:00443/"), ("https://gateway.example.test", "gateway.example.test", 443))
        self.assertEqual(b.normalize_gateway_origin("https://drydock.example.test:443"), ("https://drydock.example.test", "drydock.example.test", 443))
        self.assertEqual(b.normalize_gateway_origin("https://drydock.example.test:8443/"), ("https://drydock.example.test:8443", "drydock.example.test", 8443))
        self.assertEqual(b.normalize_gateway_origin("https://[2001:db8::1]:8443"), ("https://[2001:db8::1]:8443", "2001:db8::1", 8443))
        self.assertEqual(b.normalize_gateway_origin("https://[::ffff:192.0.2.7]:443"), ("https://[::ffff:192.0.2.7]", "::ffff:192.0.2.7", 443))
        for bad in (
            f"http://{TEST_HOST}:8443",
            f"https://{TEST_HOST}:0",
            f"https://{TEST_HOST}:65536",
            f"https://{TEST_HOST}:",
            f"https://{TEST_HOST}:8443/mcp",
            f"https://{TEST_HOST}:8443?x=1",
            f"https://{TEST_HOST}:8443#frag",
            f"https://user:pass@{TEST_HOST}:8443",
            f"https://@{TEST_HOST}:8443",
            "https://[fe80::1%25eth0]",
            f"https://{TEST_HOST}:8443;touch",
        ):
            with self.assertRaises(ValueError, msg=bad):
                b.normalize_gateway_origin(bad)

    def test_02_der_rfc5280_jwt_and_connect(self) -> None:
        b = bridge_mod
        pki = self.pki

        for bad_der, label in [
            (b"\x04\x81\x05hello", "long-form < 128"),
            (b"\x04\x82\x00\x80" + b"a" * 128, "leading zero length"),
        ]:
            with self.assertRaises(b.CertConstraintError, msg=label):
                b._read_der_tlv(bad_der, 0)
        with self.assertRaises(b.CertConstraintError):
            b._decode_nonneg_int(b"\x00\x01")

        valid_ext = der_tlv(0x30, der_tlv(0x06, b"\x55\x1d\x11") + der_tlv(0x04, b"x"))
        with self.assertRaises(b.CertConstraintError):
            b._parse_extensions(der_tlv(0x30, valid_ext) + b"\x00")
        ext_entry_extra = der_tlv(0x30, der_tlv(0x06, b"\x55\x1d\x11") + der_tlv(0x01, b"\xff") + der_tlv(0x04, b"x") + der_tlv(0x05, b""))
        with self.assertRaises(b.CertConstraintError):
            b._parse_extensions(der_tlv(0x30, ext_entry_extra))

        self.assertEqual(b._decode_oid(b"\x55\x1d\x13"), "2.5.29.19")
        self.assertEqual(b._decode_oid(b"\x78\x01"), "2.40.1")
        self.assertEqual(b._decode_oid(b"\x88\x37\x03"), "2.999.3")
        with self.assertRaises(b.CertConstraintError):
            b._decode_oid(b"\x55\x80\x01")

        self.assertEqual(
            b._parse_ipv4_constraint(bytes([198, 51, 100, 0, 255, 255, 255, 0])),
            ipaddress.IPv4Network("198.51.100.0/24"),
        )
        for bad_ip_raw in (
            bytes([0, 0, 0, 0, 0, 0, 0, 0]),
            bytes([198, 0, 100, 0, 255, 0, 255, 0]),
            bytes([198, 51, 100, 1, 255, 255, 255, 0]),
        ):
            with self.assertRaises(b.CertConstraintError):
                b._parse_ipv4_constraint(bad_ip_raw)

        self.assertTrue(b._dns_matches_constraint(f"a.{TEST_DOMAIN}", f".{TEST_DOMAIN}"))
        self.assertFalse(b._dns_matches_constraint(TEST_DOMAIN, f".{TEST_DOMAIN}"))
        self.assertFalse(b._dns_matches_constraint(TEST_EVIL_DOT_HOST, f".{TEST_DOMAIN}"))
        self.assertTrue(b._dns_matches_constraint(TEST_DOMAIN, TEST_DOMAIN))
        self.assertTrue(b._dns_matches_constraint(TEST_HOST, TEST_DOMAIN))
        self.assertFalse(b._dns_matches_constraint(TEST_EVIL_DOT_HOST, TEST_DOMAIN))
        for bad_dns in (
            f"a\x00.{TEST_DOMAIN}", f"a\x01.{TEST_DOMAIN}", f"a .{TEST_DOMAIN}",
            f"a..{TEST_DOMAIN}", f"-a.{TEST_DOMAIN}", f"a-.{TEST_DOMAIN}",
            f"a.{TEST_DOMAIN}.", f"a.{TEST_DOMAIN}\n", f".{TEST_DOMAIN}", f"*.{TEST_DOMAIN}",
        ):
            self.assertFalse(b._dns_matches_constraint(bad_dns, TEST_DOMAIN))

        # Strict JSON rejects duplicates & NaN; dumps escapes U+2028/U+0085
        with self.assertRaises(ValueError):
            b.strict_json_loads('{"a":1,"a":2}')
        with self.assertRaises(ValueError):
            b.strict_json_loads('{"a":NaN}')
        dumped = b.strict_json_dumps({"text": "a\u2028b\u0085c"})
        self.assertNotIn("\u2028", dumped)
        self.assertIn("\\u2028", dumped)

        # Explicit DirectoryString decoding
        cn_oid = der_tlv(0x06, b"\x55\x04\x03")
        for tag, raw, expected in [
            (0x0C, "utf8.example.test".encode("utf-8"), "utf8.example.test"),
            (0x13, b"print.example.test", "print.example.test"),
            (0x16, b"ia5.example.test", "ia5.example.test"),
            (0x14, b"t61.example.test", "t61.example.test"),
            (0x1E, "bmp.example.test".encode("utf-16-be"), "bmp.example.test"),
            (0x1C, "uni.example.test".encode("utf-32-be"), "uni.example.test"),
        ]:
            subj = der_tlv(0x31, der_tlv(0x30, cn_oid + der_tlv(tag, raw)))
            self.assertEqual(b._extract_subject_cns(subj), [expected])
        with self.assertRaises(b.CertConstraintError):
            b._extract_subject_cns(der_tlv(0x31, der_tlv(0x30, cn_oid + der_tlv(0x04, b"bad.example.test"))))

        # SingleRootConstraints CA + Leaf + cadata (strictly from in-memory bytes, no TOCTOU re-open)
        self.assertFalse(hasattr(b.SingleRootConstraints, "from_ca_pem_file"))
        constraints = b.SingleRootConstraints.from_ca_pem_bytes(read_bytes(pki["ca_crt"]))
        ctx = ssl.create_default_context(ssl.Purpose.SERVER_AUTH, cadata=constraints.ca_der)
        self.assertEqual(ctx.cert_store_stats(), {"x509": 1, "crl": 0, "x509_ca": 1})
        constraints.verify_leaf_der(pem_to_der(pki["valid_crt"]))
        constraints.verify_leaf_der(pem_to_der(pki["valid_with_ip_crt"]))
        constraints.verify_leaf_der(pem_to_der(pki["valid_ip_cn_crt"]))
        for bad_ca in (
            "multi_ca_crt", "smuggled_x509_ca_crt", "smuggled_trusted_ca_crt", "garbage_line_ca_crt",
            "excluded_ca_crt", "no_bc_ca_crt", "noncrit_bc_ca_crt", "pathlen1_ca_crt",
            "no_pathlen_ca_crt", "no_nc_ca_crt", "noncrit_nc_ca_crt", "slash0_ca_crt",
        ):
            with self.assertRaises(b.CertConstraintError, msg=bad_ca):
                b.SingleRootConstraints.from_ca_pem_bytes(read_bytes(pki[bad_ca]))
        for bad_leaf in (
            "dual_dns_crt", "dot_boundary_crt", "dual_ip_crt", "ipv6_san_crt",
            "uri_san_crt", "no_san_crt", "bad_dns_cn_crt", "bad_ip_cn_crt",
        ):
            with self.assertRaises(b.CertConstraintError, msg=bad_leaf):
                constraints.verify_leaf_der(pem_to_der(pki[bad_leaf]))

        # JWT unpadded Base64URL + monotonic/wall TTL cap
        self.assertEqual(b.TOKEN_REFRESH_MARGIN_SECS, 120.0)
        exp_val = int(time.time()) + 1234
        self.assertEqual(b.decode_jwt_exp(make_jwt(exp_val, sub="a")), float(exp_val))
        self.assertEqual(b.decode_jwt_exp(make_jwt(exp_val, sub="ab")), float(exp_val))
        self.assertIsNone(b.decode_jwt_exp("opaque-non-jwt-token"))

        # Cancellable connect + EMFILE close
        ctrl = b.ActiveCallControl()
        self.assertTrue(ctrl.enqueue_call(79) and ctrl.begin_call(79))
        conn3 = b.ConstrainedHTTPSConnection(
            TEST_HOST, 443, context=ctx, constraints=constraints,
            control=ctrl, req_id=79, deadline=time.monotonic() + 30.0,
        )
        created_socks: List[socket.socket] = []
        orig_socket_cls = b.socket.socket
        orig_dup = b.os.dup
        try:
            def _track_socket(*args: Any, **kwargs: Any) -> socket.socket:
                s = orig_socket_cls(*args, **kwargs)
                created_socks.append(s)
                return s

            def _fail_dup(_fd: int) -> int:
                raise OSError(24, "Too many open files")

            b.socket.socket = _track_socket  # type: ignore[assignment]
            b.os.dup = _fail_dup
            with self.assertRaises(OSError):
                conn3._cancellable_connect_one(socket.AF_INET, socket.SOCK_STREAM, 0, ("127.0.0.1", 1))
            self.assertEqual(len(created_socks), 1)
            self.assertEqual(created_socks[0].fileno(), -1)
        finally:
            b.socket.socket = orig_socket_cls  # type: ignore[assignment]
            b.os.dup = orig_dup
            ctrl.end_call(79)

    def test_03_trust_resolution_remote_and_disposable(self) -> None:
        b = bridge_mod
        with tempfile.TemporaryDirectory(prefix="trust-test-") as td:
            td = os.path.realpath(td)
            repo = os.path.join(td, "repo")
            os.makedirs(os.path.join(repo, "hack"), mode=0o755, exist_ok=True)
            os.chmod(os.path.join(repo, "hack"), 0o755)
            os.makedirs(os.path.join(repo, ".git"), mode=0o700, exist_ok=True)
            home = os.path.join(td, "home")
            os.makedirs(home, mode=0o700, exist_ok=True)

            # Token helper may reside inside a git repo!
            helper_in_repo = os.path.join(repo, "hack", "my-helper.sh")
            write_text(helper_in_repo, "#!/bin/sh\necho tok\n", mode=0o755)
            ca_out = os.path.join(td, "edge-ca.pem")
            shutil.copyfile(self.pki["ca_crt"], ca_out)
            os.chmod(ca_out, 0o600)

            origin = f"https://{TEST_HOST}:8443"
            trust_path = write_remote_trust(home, {origin: make_trust_entry(ca_out, helper_in_repo, generation=3)})

            # Positive: resolve-trust + copy-ca-to + alternate-path DRYDOCK_GATEWAY_CA (byte SHA match!)
            alt_ca = os.path.join(td, "alt-ca-copy.pem")
            shutil.copyfile(ca_out, alt_ca)
            os.chmod(alt_ca, 0o600)
            copied_ca = os.path.join(td, "copied.pem")
            res = b.resolve_remote_trust(
                platform="kind",
                root=repo,
                real_home=home,
                raw_origin=f"HTTPS://{TEST_HOST.upper()}:8443/",
                env_token_helper=helper_in_repo,
                env_gateway_ca=alt_ca,
                copy_ca_to=copied_ca,
            )
            self.assertEqual(res.origin, origin)
            self.assertEqual(res.generation, 3)
            self.assertEqual(res.ca_path, copied_ca)
            self.assertEqual(os.stat(copied_ca).st_mode & 0o777, 0o600)

            # Negative: duplicate keys, unknown key, bool generation, disabled, wrong mode, symlink, inside git
            bad_docs = [
                '{"https://drydock.example.test:8443":' + json.dumps(make_trust_entry(ca_out, helper_in_repo)) + ',"https://drydock.example.test:8443":' + json.dumps(make_trust_entry(ca_out, helper_in_repo)) + "}",
                json.dumps({origin: make_trust_entry(ca_out, helper_in_repo, extra_key="nope")}),
                json.dumps({origin: make_trust_entry(ca_out, helper_in_repo, generation=True)}),
                json.dumps({origin: make_trust_entry(ca_out, helper_in_repo, generation=0)}),
                json.dumps({origin: make_trust_entry(ca_out, helper_in_repo, disabled="yes")}),
                json.dumps({origin: make_trust_entry(ca_out, helper_in_repo, disabled=True)}),
                json.dumps({
                    "https://drydock.example.test": make_trust_entry(ca_out, helper_in_repo),
                    "https://DRYDOCK.EXAMPLE.TEST:443/": make_trust_entry(ca_out, helper_in_repo),
                }),
            ]
            for raw_doc in bad_docs:
                write_text(trust_path, raw_doc, mode=0o600)
                with self.assertRaises(b.TrustError, msg=raw_doc[:80]):
                    b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin)

            # Restore valid trust, test CA mode != 0600, CA inside repo, helper group-writable, helper symlink
            write_remote_trust(home, {origin: make_trust_entry(ca_out, helper_in_repo, generation=3)})
            os.chmod(ca_out, 0o644)
            with self.assertRaises(b.TrustError):
                b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin)
            os.chmod(ca_out, 0o600)

            ca_in_repo = os.path.join(repo, "ca.pem")
            shutil.copyfile(ca_out, ca_in_repo)
            os.chmod(ca_in_repo, 0o600)
            write_remote_trust(home, {origin: make_trust_entry(ca_in_repo, helper_in_repo)})
            with self.assertRaises(b.TrustError):
                b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin)

            write_remote_trust(home, {origin: make_trust_entry(ca_out, helper_in_repo)})
            os.chmod(helper_in_repo, 0o775)
            with self.assertRaises(b.TrustError):
                b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin)
            os.chmod(helper_in_repo, 0o755)

            # Helper inside a group-writable (0775) or world-writable (0777) parent dir is rejected
            bad_parent = os.path.join(td, "writable-parent")
            os.makedirs(bad_parent, mode=0o700, exist_ok=True)
            helper_bad_dir = os.path.join(bad_parent, "helper.sh")
            write_text(helper_bad_dir, "#!/bin/sh\necho tok\n", mode=0o700)
            write_remote_trust(home, {origin: make_trust_entry(ca_out, helper_bad_dir)})
            for bad_mode in (0o775, 0o777):
                os.chmod(bad_parent, bad_mode)
                try:
                    with self.assertRaises(b.TrustError, msg=oct(bad_mode)) as p_err:
                        b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin)
                    self.assertIn("parent directory", str(p_err.exception))
                finally:
                    os.chmod(bad_parent, 0o700)

            # Non-sticky group-writable (0775) or world-writable (0777) grandparent dir rejected even when parent is 0700
            bad_grandparent = os.path.join(td, "writable-grandparent")
            strict_child = os.path.join(bad_grandparent, "strict-parent")
            os.makedirs(strict_child, mode=0o700, exist_ok=True)
            os.chmod(bad_grandparent, 0o700)
            os.chmod(strict_child, 0o700)
            helper_gp = os.path.join(strict_child, "helper.sh")
            write_text(helper_gp, "#!/bin/sh\necho tok\n", mode=0o700)
            write_remote_trust(home, {origin: make_trust_entry(ca_out, helper_gp)})
            for bad_mode in (0o775, 0o777):
                os.chmod(bad_grandparent, bad_mode)
                try:
                    with self.assertRaises(b.TrustError, msg=f"grandparent {oct(bad_mode)}") as gp_err:
                        b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin)
                    self.assertIn("parent directory", str(gp_err.exception))
                finally:
                    os.chmod(bad_grandparent, 0o700)

            # User-owned symlink in ancestor path is rejected even when target dir is 0700
            if os.getuid() != 0:
                real_anc = os.path.join(td, "real-anc")
                real_sub = os.path.join(real_anc, "sub")
                os.makedirs(real_sub, mode=0o700, exist_ok=True)
                os.chmod(real_anc, 0o700)
                os.chmod(real_sub, 0o700)
                sym_anc = os.path.join(td, "user-sym-anc")
                os.symlink(real_anc, sym_anc)
                helper_via_sym = os.path.join(sym_anc, "sub", "helper.sh")
                write_text(os.path.join(real_sub, "helper.sh"), "#!/bin/sh\necho tok\n", mode=0o700)
                write_remote_trust(home, {origin: make_trust_entry(ca_out, helper_via_sym)})
                with self.assertRaises(b.TrustError) as sym_err:
                    b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin)
                self.assertIn("symbolic link", str(sym_err.exception))

            # resolve-trust enforces SingleRootConstraints and does NOT write --copy-ca-to for bad CAs
            for bad_ca_key in ("multi_ca_crt", "no_pathlen_ca_crt", "no_nc_ca_crt"):
                bad_ca_copy = os.path.join(td, f"enrolled-{bad_ca_key}.pem")
                shutil.copyfile(self.pki[bad_ca_key], bad_ca_copy)
                os.chmod(bad_ca_copy, 0o600)
                write_remote_trust(home, {origin: make_trust_entry(bad_ca_copy, helper_in_repo)})
                dest_ca = os.path.join(td, f"must-not-exist-{bad_ca_key}.pem")
                with self.assertRaises(b.CertConstraintError, msg=bad_ca_key):
                    b.resolve_remote_trust(
                        platform="kind",
                        root=repo,
                        real_home=home,
                        raw_origin=origin,
                        copy_ca_to=dest_ca,
                    )
                self.assertFalse(os.path.lexists(dest_ca), f"copy_ca_to must not be created on {bad_ca_key}")
                cli_res = subprocess.run(
                    [
                        PYTHON, "-I", "-B", "-W", "always", BRIDGE_PATH, "resolve-trust",
                        "--origin", origin, "--root", repo, "--real-home", home,
                        "--copy-ca-to", dest_ca,
                    ],
                    capture_output=True, text=True,
                )
                self.assertEqual(cli_res.returncode, 2, msg=f"{bad_ca_key}: {cli_res.stderr}")
                self.assertIn("CertConstraintError", cli_res.stderr)
                self.assertFalse(os.path.lexists(dest_ca), f"CLI resolve-trust must not write --copy-ca-to on {bad_ca_key}")

            write_remote_trust(home, {origin: make_trust_entry(ca_out, helper_in_repo)})

            # Caller DRYDOCK_GATEWAY_CA with bad mode or wrong bytes fails
            os.chmod(alt_ca, 0o644)
            with self.assertRaises(b.TrustError):
                b.resolve_remote_trust(platform="kind", root=repo, real_home=home, raw_origin=origin, env_gateway_ca=alt_ca)
            os.chmod(alt_ca, 0o600)

            # Disposable mode: verifies SHA-256 BEFORE JSON parse AND enforces exact realpath of disposable-token-helper.sh
            disp_helper = os.path.join(repo, "hack", "disposable-token-helper.sh")
            write_text(disp_helper, "#!/bin/sh\necho tok\n", mode=0o755)
            disp_file = os.path.join(td, "disp-trust.json")
            disp_doc = {
                "api_server": "https://127.0.0.1:6443",
                "api_ca_sha256": "a" * 64,
                "kubeconfig_path": os.path.join(td, "kc"),
                "cluster_uid": "disp-uid-1",
                "gateway_url": "https://disposable.example.test:8443",
                "ca_path": ca_out,
                "ca_sha256": sha256_file(ca_out),
                "token_helper_path": disp_helper,
                "token_helper_sha256": sha256_file(disp_helper),
                "generation": 2,
            }
            write_text(disp_file, json.dumps(disp_doc) + "\n", mode=0o600)
            disp_sha = sha256_file(disp_file)
            res_d = b.resolve_remote_trust(
                platform="disposable",
                root=repo,
                real_home=home,
                raw_origin="https://disposable.example.test:8443",
                disposable_trust_file=disp_file,
                disposable_trust_sha256=disp_sha,
            )
            self.assertEqual(res_d.generation, 2)

            # Corrupt JSON with bad SHA fails on SHA BEFORE JSON parse
            write_text(disp_file, "{not json", mode=0o600)
            with self.assertRaises(b.TrustError) as ctx_err:
                b.resolve_remote_trust(
                    platform="disposable",
                    root=repo,
                    real_home=home,
                    raw_origin="https://disposable.example.test:8443",
                    disposable_trust_file=disp_file,
                    disposable_trust_sha256=disp_sha,
                )
            self.assertIn("sha256 mismatch", str(ctx_err.exception))

            # Decoy helper with validly recomputed trust SHA is still rejected!
            disp_doc["token_helper_path"] = helper_in_repo
            disp_doc["token_helper_sha256"] = sha256_file(helper_in_repo)
            write_text(disp_file, json.dumps(disp_doc) + "\n", mode=0o600)
            with self.assertRaises(b.TrustError) as ctx_err2:
                b.resolve_remote_trust(
                    platform="disposable",
                    root=repo,
                    real_home=home,
                    raw_origin="https://disposable.example.test:8443",
                    disposable_trust_file=disp_file,
                    disposable_trust_sha256=sha256_file(disp_file),
                )
            self.assertIn("disposable-token-helper.sh", str(ctx_err2.exception))

    def test_04_pr_review_path_and_atomic_gen_lifecycle(self) -> None:
        b = bridge_mod
        with tempfile.TemporaryDirectory(prefix="prgen-test-") as td:
            real_td = os.path.realpath(td)
            receipt_dir = os.path.join(real_td, "run1")
            os.makedirs(receipt_dir, mode=0o700)
            receipt = os.path.join(receipt_dir, "review receipt.json")

            # Reject sensitive paths, .., symlinks, trailing slash
            for bad in (
                "",
                os.path.join(receipt_dir, "..", "x.json"),
                os.path.join(receipt_dir, ".git", "receipt.json"),
                os.path.join(receipt_dir, "secret.pem"),
                os.path.join(receipt_dir, "foo.env"),
                os.path.join(receipt_dir, ".config", "gh", "r.json"),
                receipt + "/",
            ):
                with self.assertRaises(b.PRReviewPathError, msg=bad):
                    b.prreview_open_parent(bad)

            sym_dir = os.path.join(real_td, "sym-dir")
            os.symlink(receipt_dir, sym_dir)
            with self.assertRaises(b.PRReviewPathError):
                b.prreview_open_parent(os.path.join(sym_dir, "r.json"))

            # Repeated leading slashes collapse identically to Go filepath.Abs (including //tmp/... on macOS)
            for prefixed in ("/" + receipt, "///" + receipt):
                dfd, base, canon_sl = b.prreview_open_parent(prefixed)
                os.close(dfd)
                self.assertEqual(base, "review receipt.json")
                self.assertEqual(canon_sl, receipt)
            with tempfile.TemporaryDirectory(prefix="prgen-slash-", dir="/tmp") as tmp_sub:
                tmp_sub_name = os.path.basename(tmp_sub)
                dfd, base, canon_tmp = b.prreview_open_parent(f"//tmp/{tmp_sub_name}/r.json")
                os.close(dfd)
                self.assertEqual(base, "r.json")
                self.assertEqual(canon_tmp, os.path.join(os.path.realpath(tmp_sub), "r.json"))

            # Atomic reserve -> verify -> cleanup when receipt absent
            inode_tok, canon = b.prreview_reserve_gen(receipt, 7)
            self.assertEqual(canon, receipt)
            gen_file = receipt + ".gen"
            self.assertEqual(os.stat(gen_file).st_mode & 0o777, 0o600)
            self.assertEqual(read_text(gen_file), "generation=7\n")

            # Duplicate reserve fails closed
            with self.assertRaises(b.PRReviewPathError):
                b.prreview_reserve_gen(receipt, 7)

            # Verify generation match / mismatch / bad mode
            self.assertEqual(b.prreview_verify_gen(receipt, 7), receipt)
            with self.assertRaises(b.PRReviewPathError):
                b.prreview_verify_gen(receipt, 8)
            os.chmod(gen_file, 0o644)
            with self.assertRaises(b.PRReviewPathError):
                b.prreview_verify_gen(receipt, 7)
            os.chmod(gen_file, 0o600)

            # Stale inode cleanup does NOT unlink live sidecar!
            self.assertFalse(b.prreview_cleanup_gen(receipt, "0:0"))
            self.assertTrue(os.path.exists(gen_file))

            # Held dir flock prevents both cleanup and manual retire
            lock_fd = os.open(receipt_dir, os.O_RDONLY | os.O_DIRECTORY)
            try:
                fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                self.assertFalse(b.prreview_cleanup_gen(receipt, inode_tok))
                with self.assertRaises(b.PRReviewPathError):
                    b.prreview_retire_gen(receipt)
            finally:
                os.close(lock_fd)

            # Matching inode cleanup removes sidecar when receipt absent
            self.assertTrue(b.prreview_cleanup_gen(receipt, inode_tok))
            self.assertFalse(os.path.exists(gen_file))

            # Reserve again, create receipt -> cleanup and retire MUST preserve .gen!
            inode2, _ = b.prreview_reserve_gen(receipt, 9)
            write_text(receipt, "{}\n", mode=0o600)
            self.assertFalse(b.prreview_cleanup_gen(receipt, inode2))
            self.assertTrue(os.path.exists(gen_file))
            with self.assertRaises(b.PRReviewPathError):
                b.prreview_retire_gen(receipt)
            self.assertTrue(os.path.exists(gen_file))

            # Remove receipt -> manual orphan retire succeeds!
            os.unlink(receipt)
            retired = b.prreview_retire_gen(receipt)
            self.assertEqual(retired, gen_file)
            self.assertFalse(os.path.exists(gen_file))

    def test_05_startup_rejections_and_zero_bearer_on_bad_leaves(self) -> None:
        helper = os.path.join(self.tmp, "h_der.sh")
        log_f = os.path.join(self.tmp, "h_der.log")
        mode_f = os.path.join(self.tmp, "h_der.mode")
        write_helper_script(helper, log_f, mode_file=mode_f)
        origin = f"https://{TEST_HOST}:8443"

        for bad_ca_key in (
            "multi_ca_crt", "smuggled_x509_ca_crt", "smuggled_trusted_ca_crt", "garbage_line_ca_crt",
            "excluded_ca_crt", "no_bc_ca_crt", "noncrit_bc_ca_crt", "pathlen1_ca_crt",
            "no_pathlen_ca_crt", "no_nc_ca_crt", "noncrit_nc_ca_crt", "slash0_ca_crt",
        ):
            write_remote_trust(self.real_home, {origin: make_trust_entry(self.pki[bad_ca_key], helper)})
            p = subprocess.run(
                [PYTHON, "-I", "-B", "-W", "always", BRIDGE_PATH, "bridge",
                 "--origin", origin, "--root", self.fake_root, "--real-home", self.real_home, "--ttl", "1800"],
                input="", capture_output=True, text=True,
            )
            self.assertEqual(p.returncode, 2, f"expected rc=2 on {bad_ca_key}: {p.stderr}")
            self.assertIn("CertConstraintError", p.stderr)

        # CLI validation rejections (including allow_abbrev=False rejecting abbreviated flags)
        write_remote_trust(self.real_home, {origin: make_trust_entry(self.pki["ca_crt"], helper)})
        for extra in (
            ["--ttl", "599"],
            ["--ttl", "3601"],
            ["--acceptance-id", "acc-test-42"],
            ["--acceptance-id", "drydock-acceptance-0123456789ABCDEF0123456789ABCDEF"],
            ["--http-time", "5"],
        ):
            p = subprocess.run(
                [PYTHON, "-I", "-B", "-W", "always", BRIDGE_PATH, "bridge",
                 "--origin", origin, "--root", self.fake_root, "--real-home", self.real_home] + extra,
                input="", capture_output=True, text=True,
            )
            self.assertEqual(p.returncode, 2, f"CLI {extra}: {p.stderr}")

        # Live pre-request zero-bearer-sent across all 10 negative leaf fixtures
        bad_leaves = [
            ("dual_dns", TEST_HOST, self.pki["dual_dns_crt"], self.pki["dual_dns_key"]),
            ("dot_boundary", TEST_EVIL_DOT_HOST, self.pki["dot_boundary_crt"], self.pki["dot_boundary_key"]),
            ("dual_ip", TEST_HOST, self.pki["dual_ip_crt"], self.pki["dual_ip_key"]),
            ("ipv6_san", TEST_HOST, self.pki["ipv6_san_crt"], self.pki["ipv6_san_key"]),
            ("uri_san", TEST_HOST, self.pki["uri_san_crt"], self.pki["uri_san_key"]),
            ("no_san", TEST_HOST, self.pki["no_san_crt"], self.pki["no_san_key"]),
            ("bad_dns_cn", TEST_HOST, self.pki["bad_dns_cn_crt"], self.pki["bad_dns_cn_key"]),
            ("bad_ip_cn", TEST_HOST, self.pki["bad_ip_cn_crt"], self.pki["bad_ip_cn_key"]),
            ("wrong_root", TEST_HOST, self.pki["wrong_root_crt"], self.pki["wrong_root_key"]),
            ("wrong_host", TEST_HOST, self.pki["wrong_host_crt"], self.pki["wrong_host_key"]),
        ]
        for name, host, crt, key in bad_leaves:
            if os.path.exists(log_f):
                os.remove(log_f)
            srv = RecordingHTTPSServer(crt, key)
            try:
                srv_origin = f"https://{host}:{srv.port}"
                write_remote_trust(self.real_home, {srv_origin: make_trust_entry(self.pki["ca_crt"], helper)})
                bh = BridgeHarness(origin=srv_origin, root=self.fake_root, real_home=self.real_home, scratch_home=self.scratch_home)
                bh.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
                self.assertIn("result", bh.recv())
                bh.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                resp = bh.recv()
                self.assertEqual(resp["id"], 2)
                self.assertEqual(resp["error"], {"code": -32000, "message": "certificate validation failed"}, msg=name)
                self.assertEqual(len(srv.requests), 0, f"bearer leaked on {name}")
                rc, _ = bh.close()
                self.assertEqual(rc, 0)
            finally:
                srv.close()

    def test_06_protocol_7tools_edge_auth_helper_env_and_live_trust(self) -> None:
        helper = os.path.join(self.tmp, "h_proto.sh")
        log_f = os.path.join(self.tmp, "h_proto.log")
        mode_f = os.path.join(self.tmp, "h_proto.mode")
        env_f = os.path.join(self.tmp, "h_proto.env")
        write_helper_script(helper, log_f, mode_file=mode_f, env_file=env_f)

        srv = RecordingHTTPSServer(self.pki["valid_crt"], self.pki["valid_key"])
        try:
            origin = f"https://{TEST_HOST}:{srv.port}"
            write_remote_trust(self.real_home, {origin: make_trust_entry(self.pki["ca_crt"], helper, generation=1)})
            bh = BridgeHarness(
                origin=origin,
                root=self.fake_root,
                real_home=self.real_home,
                scratch_home=self.scratch_home,
                acceptance_id=VALID_ACCEPTANCE_ID,
                extra_env={"DRYDOCK_TEST_POISON": "do-not-leak", "BASH_ENV": "/tmp/poison", "HOME": "/tmp/fakehome"},
            )

            # Pre-init, parse errors, NaN, invalid UTF-8, batch, bool/null id, empty method
            bh.send({"jsonrpc": "2.0", "id": 0, "method": "tools/call", "params": {"name": "list_agents"}})
            self.assertEqual(bh.recv()["error"]["code"], -32600)
            bh.send_raw(b"{not valid json\n")
            self.assertEqual(bh.recv()["error"]["code"], -32700)
            bh.send_raw(b'{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":NaN}}\n')
            self.assertEqual(bh.recv()["error"]["code"], -32700)
            bh.send_raw(b"\xff\xfe\xfd\n")
            self.assertEqual(bh.recv()["error"]["code"], -32700)
            bh.send([{"jsonrpc": "2.0", "id": 1, "method": "ping"}])
            self.assertEqual(bh.recv()["error"]["code"], -32600)
            bh.send({"jsonrpc": "2.0", "id": True, "method": "ping"})
            self.assertEqual(bh.recv()["error"]["code"], -32600)
            bh.send({"jsonrpc": "2.0", "id": None, "method": "ping"})
            self.assertEqual(bh.recv()["error"]["code"], -32600)
            bh.send({"jsonrpc": "2.0", "id": 5, "method": ""})
            self.assertEqual(bh.recv()["error"]["code"], -32600)

            # Protocol negotiation & zero-touch 7-tool tools/list
            bh.send({"jsonrpc": "2.0", "id": "init-old", "method": "initialize", "params": {"protocolVersion": "2025-06-18"}})
            self.assertEqual(bh.recv()["result"]["protocolVersion"], "2025-06-18")
            bh.send({"jsonrpc": "2.0", "id": "init-new", "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertEqual(bh.recv()["result"]["protocolVersion"], "2025-11-25")
            bh.send({"jsonrpc": "2.0", "method": "notifications/initialized"})
            bh.send({"jsonrpc": "2.0", "id": 0, "method": "ping"})
            self.assertEqual(bh.recv(), {"jsonrpc": "2.0", "id": 0, "result": {}})
            bh.send({"jsonrpc": "2.0", "id": 10, "method": "tools/list"})
            tools_resp = bh.recv()
            tool_names = [t["name"] for t in tools_resp["result"]["tools"]]
            self.assertEqual(
                tool_names,
                ["find_invocation", "get_task", "invoke_agent", "list_agents", "list_sessions", "list_tasks", "prepare_invoke"],
            )
            bh.send({"jsonrpc": "2.0", "id": 11, "method": "server/discover"})
            self.assertEqual(bh.recv()["error"]["code"], -32601)
            self.assertFalse(os.path.exists(log_f))
            self.assertEqual(len(srv.requests), 0)

            # Call #1 + minimal helper env check
            bh.send({"jsonrpc": "2.0", "id": 20, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            self.assertIn("result", bh.recv())
            h = srv.requests[-1]["headers"]
            self.assertEqual(h["content-type"], "application/json")
            self.assertNotIn("content-encoding", h)
            self.assertEqual(h["accept"], "application/json, text/event-stream")
            self.assertEqual(h["mcp-protocol-version"], "2025-11-25")
            self.assertEqual(h["connection"].lower(), "close")
            self.assertEqual(h["x-drydock-acceptance-id"], VALID_ACCEPTANCE_ID)
            self.assertTrue(h["authorization"].startswith("Bearer "))

            helper_env = dict(line.split("=", 1) for line in read_text(env_f).splitlines() if "=" in line)
            self.assertEqual(helper_env.get("DRYDOCK_GATEWAY_URL"), origin)
            self.assertEqual(helper_env.get("DRYDOCK_REAL_HOME"), self.real_home)
            self.assertEqual(helper_env.get("HOME"), self.scratch_home)
            self.assertEqual(helper_env.get("LANG"), "C")
            self.assertEqual(helper_env.get("LC_ALL"), "C")
            for forbidden in ("DRYDOCK_TEST_POISON", "BASH_ENV", "DRYDOCK_DISPOSABLE_TRUST_FILE", "DRYDOCK_PLATFORM"):
                self.assertNotIn(forbidden, helper_env)

            # Edge header & strict 401 gating
            for mode, exp_code, exp_msg in [
                ("missing_edge_200", -32000, "upstream edge header invalid"),
                ("wrong_edge_200", -32000, "upstream edge header invalid"),
                ("wrong_ctype_200", -32603, "upstream response invalid: content-type"),
                ("bare_401", -32000, "authentication failed"),
                ("basic_401", -32000, "authentication failed"),
                ("prefix_trick_401", -32000, "authentication failed"),
                ("no_edge_401", -32000, "upstream edge header invalid"),
                ("text_502", -32000, "upstream HTTP 502"),
            ]:
                calls_before = len(read_text(log_f).splitlines())
                srv.mode = mode
                bh.send({"jsonrpc": "2.0", "id": f"m-{mode}", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                r = bh.recv()
                self.assertEqual(r["error"], {"code": exp_code, "message": exp_msg}, msg=mode)
                self.assertNotIn("SECRET_UPSTREAM_BODY", json.dumps(r))
                self.assertEqual(len(read_text(log_f).splitlines()), calls_before)

            # Gated 401 single retry for read-only tools (including prepare_invoke) + double-401 non-loop
            for mode in ("401_once", "401_once_lower_params"):
                calls_before = len(read_text(log_f).splitlines())
                srv.mode = mode
                srv._401_remaining = 1
                bh.send({"jsonrpc": "2.0", "id": f"m-{mode}", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                self.assertIn("result", bh.recv())
                self.assertEqual(len(read_text(log_f).splitlines()), calls_before + 1)

            calls_before_prep = len(read_text(log_f).splitlines())
            reqs_before_prep = len(srv.requests)
            srv.mode = "401_once"
            srv._401_remaining = 1
            bh.send({
                "jsonrpc": "2.0",
                "id": "m-prepare-invoke-401",
                "method": "tools/call",
                "params": {"name": "prepare_invoke", "arguments": {"message": "hi"}},
            })
            self.assertIn("result", bh.recv())
            self.assertEqual(len(read_text(log_f).splitlines()), calls_before_prep + 1)
            self.assertEqual(len(srv.requests), reqs_before_prep + 2)

            calls_before = len(read_text(log_f).splitlines())
            reqs_before = len(srv.requests)
            srv.mode = "double_401"
            bh.send({"jsonrpc": "2.0", "id": "m-double-401", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            self.assertEqual(bh.recv()["error"], {"code": -32000, "message": "authentication failed"})
            self.assertEqual(len(read_text(log_f).splitlines()), calls_before + 1)
            self.assertEqual(len(srv.requests), reqs_before + 2)

            # invoke_agent and unknown tool names MUST NOT auto-resubmit on gated 401:
            # exactly 1 upstream request, and cached token cleared
            for non_retry_tool, args in (
                ("invoke_agent", {"message": "hi"}),
                ("unknown_future_tool", {}),
            ):
                srv.mode = "ok"
                bh.send({"jsonrpc": "2.0", "id": f"m-prime-{non_retry_tool}", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                self.assertIn("result", bh.recv())
                calls_before_nr = len(read_text(log_f).splitlines())
                reqs_before_nr = len(srv.requests)
                srv.mode = "401_once"
                srv._401_remaining = 1
                bh.send({
                    "jsonrpc": "2.0",
                    "id": f"m-{non_retry_tool}-401",
                    "method": "tools/call",
                    "params": {"name": non_retry_tool, "arguments": args},
                })
                nr_resp = bh.recv()
                self.assertEqual(nr_resp["id"], f"m-{non_retry_tool}-401")
                self.assertEqual(nr_resp["error"], {"code": -32000, "message": "authentication failed"})
                self.assertEqual(len(srv.requests), reqs_before_nr + 1, f"{non_retry_tool} must never auto-resubmit on 401")
                self.assertEqual(len(read_text(log_f).splitlines()), calls_before_nr)
                # Next explicit call mints a fresh token because the 401 cleared the cache
                srv.mode = "ok"
                bh.send({"jsonrpc": "2.0", "id": f"m-after-{non_retry_tool}-401", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                self.assertIn("result", bh.recv())
                self.assertEqual(len(read_text(log_f).splitlines()), calls_before_nr + 1)

            # Upstream JSON-RPC validation + truncated Content-Length + >8 MiB chunked cap
            for mode, exp_code, exp_msg in [
                ("request_shaped", -32603, "upstream response invalid: contains method"),
                ("id_type_mismatch", -32603, "upstream response invalid: id mismatch"),
                ("dual_result_error", -32603, "upstream response invalid: result/error shape"),
                ("neither_result_error", -32603, "upstream response invalid: result/error shape"),
                ("malformed_error", -32603, "upstream response invalid: malformed error"),
                ("nan_json", -32603, "upstream response invalid: malformed json"),
                ("truncated_content_length", -32000, "upstream connection failed"),
                ("oversized_chunked", -32000, "upstream response too large"),
            ]:
                srv.mode = mode
                bh.send({"jsonrpc": "2.0", "id": 30, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                r = bh.recv(timeout=10.0)
                self.assertEqual(r["error"], {"code": exp_code, "message": exp_msg}, msg=mode)

            # Proactive refresh on short_exp + concurrent ping while slow_ok helper runs
            write_text(mode_f, "short_exp")
            srv.mode = "401_once"
            srv._401_remaining = 1
            bh.send({"jsonrpc": "2.0", "id": 40, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            self.assertIn("result", bh.recv())
            calls_after_short = len(read_text(log_f).splitlines())
            reqs_after_short = len(srv.requests)

            srv.mode = "ok"
            write_text(mode_f, "slow_ok")
            t0 = time.monotonic()
            bh.send({"jsonrpc": "2.0", "id": 41, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            bh.send({"jsonrpc": "2.0", "id": "ping-slow", "method": "ping"})
            pr = bh.recv(timeout=2.0)
            self.assertEqual(pr, {"jsonrpc": "2.0", "id": "ping-slow", "result": {}})
            self.assertLess(time.monotonic() - t0, 0.45)
            self.assertEqual(bh.recv(timeout=3.0)["id"], 41)
            self.assertEqual(len(read_text(log_f).splitlines()), calls_after_short + 1)
            self.assertEqual(len(srv.requests), reqs_after_short + 1)

            # Helper fault modes
            for hmode, exp_msg in [
                ("fail_secret", "token helper failed"),
                ("bad_bearer", "token helper returned invalid bearer"),
                ("huge_output", "token helper output too large"),
            ]:
                write_text(mode_f, hmode)
                bh_f = BridgeHarness(origin=origin, root=self.fake_root, real_home=self.real_home, scratch_home=self.scratch_home)
                bh_f.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
                self.assertIn("result", bh_f.recv())
                bh_f.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                rf = bh_f.recv()
                self.assertEqual(rf["error"], {"code": -32000, "message": exp_msg})
                self.assertNotIn("LEAK_PATH", json.dumps(rf))
                rc_f, _ = bh_f.close()
                self.assertEqual(rc_f, 0)

            # Live trust generation advance, disabled enrollment, and post-startup CA swap abort cleanly (exit 3, 0 reqs)
            for label, mutated in [
                ("generation advance", make_trust_entry(self.pki["ca_crt"], helper, generation=2)),
                ("disabled enrollment", make_trust_entry(self.pki["ca_crt"], helper, generation=1, disabled=True)),
            ]:
                write_text(mode_f, "ok")
                write_remote_trust(self.real_home, {origin: make_trust_entry(self.pki["ca_crt"], helper, generation=1)})
                bh_g = BridgeHarness(origin=origin, root=self.fake_root, real_home=self.real_home, scratch_home=self.scratch_home)
                bh_g.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
                self.assertIn("result", bh_g.recv())
                bh_g.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                self.assertIn("result", bh_g.recv())
                reqs_before_mut = len(srv.requests)
                write_remote_trust(self.real_home, {origin: mutated})
                bh_g.send({"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                rg = bh_g.recv(timeout=3.0)
                self.assertEqual(rg["id"], 3)
                self.assertEqual(rg["error"]["code"], -32000, msg=label)
                self.assertEqual(len(srv.requests), reqs_before_mut)
                rc_g, _ = bh_g.close(close_stdin=False, timeout=5.0)
                self.assertEqual(rc_g, 3, msg=label)

            # Post-startup CA file swap on disk (both digest-only swap and bad-CA+trust-sha swap)
            for swap_label, update_trust_sha in (
                ("ca swap on disk", False),
                ("ca swap to bad constraints with updated sha", True),
            ):
                swapped_ca = os.path.join(self.tmp, f"swap-ca-{int(update_trust_sha)}.pem")
                shutil.copyfile(self.pki["ca_crt"], swapped_ca)
                os.chmod(swapped_ca, 0o600)
                write_text(mode_f, "ok")
                write_remote_trust(self.real_home, {origin: make_trust_entry(swapped_ca, helper, generation=1)})
                bh_ca = BridgeHarness(origin=origin, root=self.fake_root, real_home=self.real_home, scratch_home=self.scratch_home)
                bh_ca.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
                self.assertIn("result", bh_ca.recv())
                bh_ca.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                self.assertIn("result", bh_ca.recv())
                reqs_before_swap = len(srv.requests)
                shutil.copyfile(self.pki["no_nc_ca_crt"], swapped_ca)
                os.chmod(swapped_ca, 0o600)
                if update_trust_sha:
                    write_remote_trust(self.real_home, {origin: make_trust_entry(swapped_ca, helper, generation=1)})
                bh_ca.send({"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                r_ca = bh_ca.recv(timeout=3.0)
                self.assertEqual(r_ca["id"], 3)
                self.assertEqual(r_ca["error"], {"code": -32000, "message": "trust verification failed"}, msg=swap_label)
                self.assertEqual(len(srv.requests), reqs_before_swap)
                rc_ca, _ = bh_ca.close(close_stdin=False, timeout=5.0)
                self.assertEqual(rc_ca, 3, msg=swap_label)

            rc, _ = bh.close()
            self.assertEqual(rc, 0)
        finally:
            srv.close()

    def test_07_cancellation_pgid_deadlines_and_fds(self) -> None:
        helper = os.path.join(self.tmp, "h_cancel.sh")
        log_f = os.path.join(self.tmp, "h_cancel.log")
        mode_f = os.path.join(self.tmp, "h_cancel.mode")
        gc_pid_file = mode_f + ".grandchild.pid"
        write_helper_script(helper, log_f, mode_file=mode_f)

        srv = RecordingHTTPSServer(self.pki["valid_crt"], self.pki["valid_key"])
        try:
            origin = f"https://{TEST_HOST}:{srv.port}"
            write_remote_trust(self.real_home, {origin: make_trust_entry(self.pki["ca_crt"], helper, generation=1)})

            bh = BridgeHarness(
                origin=origin, root=self.fake_root, real_home=self.real_home,
                scratch_home=self.scratch_home, http_timeout=1.0, kill_grace=0.55,
            )
            bh.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh.recv())

            if os.path.exists(gc_pid_file):
                os.remove(gc_pid_file)
            write_text(mode_f, "block_ignore_term")
            bh.send({"jsonrpc": "2.0", "id": 100, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            bh.send({"jsonrpc": "2.0", "id": 101, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})

            dl = time.monotonic() + 5.0
            while not os.path.exists(gc_pid_file) and time.monotonic() < dl:
                time.sleep(0.03)
            self.assertTrue(os.path.exists(gc_pid_file))
            gc_pid = int(read_text(gc_pid_file).strip())

            t0 = time.monotonic()
            bh.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": 101}})
            bh.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": 100}})
            bh.send({"jsonrpc": "2.0", "id": "ping-during-grace", "method": "ping"})
            pr = bh.recv(timeout=1.5)
            self.assertEqual(pr, {"jsonrpc": "2.0", "id": "ping-during-grace", "result": {}})
            self.assertLess(time.monotonic() - t0, 0.45)
            self.assertTrue(wait_pid_dead(gc_pid, timeout=3.0))
            self.assertEqual(len(srv.requests), 0)

            write_text(mode_f, "ok")
            bh.send({"jsonrpc": "2.0", "id": 102, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r102 = bh.recv(timeout=5.0)
            self.assertEqual(r102["id"], 102)
            self.assertIn("result", r102)
            fd_before = bh.fd_count()

            # Slow-drip body, slow-drip headers, and watchdog-stalled Content-Length response
            srv.mode = "slow_drip"
            bh.send({"jsonrpc": "2.0", "id": 150, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r_drip = bh.recv(timeout=4.0)
            self.assertEqual(r_drip["error"], {"code": -32000, "message": "upstream request timed out"})

            srv.mode = "slow_drip_headers"
            bh.send({"jsonrpc": "2.0", "id": 151, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r_hdr = bh.recv(timeout=4.0)
            self.assertEqual(r_hdr["error"], {"code": -32000, "message": "upstream request timed out"})

            srv.mode = "stall_content_length"
            bh.send({"jsonrpc": "2.0", "id": 152, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r_cl = bh.recv(timeout=4.0)
            self.assertEqual(r_cl["error"], {"code": -32000, "message": "upstream request timed out"})

            # Partial-body HTTPS cancel + recovery + exact FD equality
            srv.mode = "stall_body"
            srv.body_started.clear()
            bh.send({"jsonrpc": "2.0", "id": 200, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            self.assertTrue(srv.body_started.wait(timeout=5.0))
            bh.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": 200}})
            srv.mode = "ok"
            bh.send({"jsonrpc": "2.0", "id": 201, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r201 = bh.recv(timeout=5.0)
            self.assertEqual(r201["id"], 201)
            self.assertIn("result", r201)
            fd_after = bh.fd_count()
            if fd_before is not None and fd_after is not None:
                self.assertEqual(fd_after, fd_before)
            rc, _ = bh.close()
            self.assertEqual(rc, 0)

            # Double-SIGTERM during blocked SIGTERM-ignoring helper kills PGID
            if os.path.exists(gc_pid_file):
                os.remove(gc_pid_file)
            write_text(mode_f, "block_ignore_term")
            bh_sig = BridgeHarness(
                origin=origin, root=self.fake_root, real_home=self.real_home,
                scratch_home=self.scratch_home, kill_grace=0.35,
            )
            bh_sig.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh_sig.recv())
            bh_sig.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            dl = time.monotonic() + 5.0
            while not os.path.exists(gc_pid_file) and time.monotonic() < dl:
                time.sleep(0.03)
            gc_sig_pid = int(read_text(gc_pid_file).strip())
            bh_sig.proc.send_signal(signal.SIGTERM)
            time.sleep(0.08)
            bh_sig.proc.send_signal(signal.SIGTERM)
            rc_sig, _ = bh_sig.close(close_stdin=False, timeout=5.0)
            self.assertEqual(rc_sig, 128 + signal.SIGTERM)
            self.assertTrue(wait_pid_dead(gc_sig_pid, timeout=2.0))

            # helper_timeout on mode="block": SIGTERM terminates cleanly BEFORE kill_grace elapses
            if os.path.exists(gc_pid_file):
                os.remove(gc_pid_file)
            write_text(mode_f, "block")
            bh_to = BridgeHarness(
                origin=origin, root=self.fake_root, real_home=self.real_home,
                scratch_home=self.scratch_home, helper_timeout=0.25, kill_grace=2.0,
            )
            bh_to.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh_to.recv())
            t_block = time.monotonic()
            bh_to.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            dl = time.monotonic() + 5.0
            while not os.path.exists(gc_pid_file) and time.monotonic() < dl:
                time.sleep(0.02)
            self.assertTrue(os.path.exists(gc_pid_file))
            gc_block_pid = int(read_text(gc_pid_file).strip())
            r_to = bh_to.recv(timeout=5.0)
            elapsed_block = time.monotonic() - t_block
            self.assertEqual(r_to["error"], {"code": -32000, "message": "token helper timed out"})
            self.assertLess(elapsed_block, 1.8, "SIGTERM should reap block helper before kill_grace expires")
            self.assertTrue(wait_pid_dead(gc_block_pid, timeout=2.0))
            rc_to, _ = bh_to.close()
            self.assertEqual(rc_to, 0)

            # Detached background child spawned by normally-exiting helper is reaped cleanly
            if os.path.exists(gc_pid_file):
                os.remove(gc_pid_file)
            write_text(mode_f, "detach_child_ok")
            bh_det = BridgeHarness(
                origin=origin, root=self.fake_root, real_home=self.real_home,
                scratch_home=self.scratch_home, kill_grace=0.35,
            )
            bh_det.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh_det.recv())
            bh_det.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r_det = bh_det.recv(timeout=5.0)
            self.assertIn("result", r_det)
            self.assertTrue(os.path.exists(gc_pid_file))
            det_pid = int(read_text(gc_pid_file).strip())
            self.assertTrue(wait_pid_dead(det_pid, timeout=2.0))
            rc_det, _ = bh_det.close()
            self.assertEqual(rc_det, 0)

            # helper_timeout on mode="leader_dies_gc_ignores_term": waits full kill_grace, then SIGKILLs stubborn grandchild
            if os.path.exists(gc_pid_file):
                os.remove(gc_pid_file)
            write_text(mode_f, "leader_dies_gc_ignores_term")
            bh_gc = BridgeHarness(
                origin=origin, root=self.fake_root, real_home=self.real_home,
                scratch_home=self.scratch_home, helper_timeout=0.25, kill_grace=0.35,
            )
            bh_gc.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh_gc.recv())
            t_gc = time.monotonic()
            bh_gc.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            dl = time.monotonic() + 5.0
            while not os.path.exists(gc_pid_file) and time.monotonic() < dl:
                time.sleep(0.02)
            self.assertTrue(os.path.exists(gc_pid_file))
            gc_stubborn_pid = int(read_text(gc_pid_file).strip())
            r_gc = bh_gc.recv(timeout=5.0)
            elapsed_gc = time.monotonic() - t_gc
            self.assertEqual(r_gc["error"], {"code": -32000, "message": "token helper timed out"})
            self.assertGreaterEqual(elapsed_gc, 0.55, "must wait kill_grace after SIGTERM before SIGKILL")
            self.assertTrue(wait_pid_dead(gc_stubborn_pid, timeout=2.0))
            rc_gc, _ = bh_gc.close()
            self.assertEqual(rc_gc, 0)

            # Bounded pending calls queue (MAX_PENDING_CALLS=64): 65th returns -32000 without enqueuing
            write_text(mode_f, "ok")
            srv.mode = "stall_body"
            srv.body_started.clear()
            bh_q = BridgeHarness(
                origin=origin, root=self.fake_root, real_home=self.real_home,
                scratch_home=self.scratch_home, http_timeout=10.0,
            )
            bh_q.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh_q.recv())
            bh_q.send({"jsonrpc": "2.0", "id": "q-0", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            self.assertTrue(srv.body_started.wait(timeout=5.0))
            for q_idx in range(1, bridge_mod.MAX_PENDING_CALLS):
                bh_q.send({"jsonrpc": "2.0", "id": f"q-{q_idx}", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            bh_q.send({"jsonrpc": "2.0", "id": "q-overflow", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r_ov = bh_q.recv(timeout=3.0)
            self.assertEqual(r_ov["id"], "q-overflow")
            self.assertEqual(r_ov["error"], {"code": -32000, "message": "too many pending requests"})
            rc_q, _ = bh_q.close()
            self.assertEqual(rc_q, 0)

            # Bounded stdin line buffer (MAX_STDIN_LINE_BYTES): > 1 MiB without newline fails closed (exit 2)
            srv.mode = "ok"
            bh_big = BridgeHarness(
                origin=origin, root=self.fake_root, real_home=self.real_home,
                scratch_home=self.scratch_home,
            )
            bh_big.send_raw(b"{" + b" " * (bridge_mod.MAX_STDIN_LINE_BYTES + 1024))
            r_big = bh_big.recv(timeout=3.0)
            self.assertEqual(r_big["error"], {"code": -32600, "message": "request line too large"})
            rc_big, _ = bh_big.close(close_stdin=False, timeout=5.0)
            self.assertEqual(rc_big, 2)
        finally:
            srv.close()

        # Stalled TLS handshake cancel x3 + fresh tools/call recovery
        sw = SwitchableTLSServer(self.pki["valid_crt"], self.pki["valid_key"])
        try:
            origin2 = f"https://{TEST_HOST}:{sw.port}"
            write_remote_trust(self.real_home, {origin2: make_trust_entry(self.pki["ca_crt"], helper, generation=1)})
            write_text(mode_f, "ok")
            bh2 = BridgeHarness(origin=origin2, root=self.fake_root, real_home=self.real_home, scratch_home=self.scratch_home)
            bh2.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh2.recv())
            bh2.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r2 = bh2.recv(timeout=5.0)
            self.assertEqual(r2["id"], 2)
            self.assertIn("result", r2)
            fd0 = bh2.fd_count()

            sw.stall_tls = True
            for idx in range(3):
                sw.accepted.clear()
                req_id = 300 + idx
                bh2.send({"jsonrpc": "2.0", "id": req_id, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
                self.assertTrue(sw.accepted.wait(timeout=5.0))
                bh2.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": req_id}})
                bh2.send({"jsonrpc": "2.0", "id": f"p-{idx}", "method": "ping"})
                self.assertEqual(bh2.recv(timeout=2.0)["id"], f"p-{idx}")

            sw.stall_tls = False
            bh2.send({"jsonrpc": "2.0", "id": 399, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r_rec = bh2.recv(timeout=5.0)
            self.assertEqual(r_rec["id"], 399)
            self.assertEqual(r_rec["result"]["content"][0]["text"], "recovered")
            fd1 = bh2.fd_count()
            if fd0 is not None and fd1 is not None:
                self.assertEqual(fd1, fd0)
            rc2, _ = bh2.close()
            self.assertEqual(rc2, 0)
        finally:
            sw.close()

    def test_08_disposable_mode_bridge_and_helper_env(self) -> None:
        disp_helper = os.path.join(self.fake_root, "hack", "disposable-token-helper.sh")
        log_f = os.path.join(self.tmp, "h_disp.log")
        mode_f = os.path.join(self.tmp, "h_disp.mode")
        env_f = os.path.join(self.tmp, "h_disp.env")
        write_helper_script(disp_helper, log_f, mode_file=mode_f, env_file=env_f)

        srv = RecordingHTTPSServer(self.pki["valid_crt"], self.pki["valid_key"])
        try:
            origin = f"https://{TEST_HOST}:{srv.port}"
            disp_trust = os.path.join(self.tmp, "disposable-bridge-trust.json")
            disp_doc = make_trust_entry(self.pki["ca_crt"], disp_helper, generation=3)
            disp_doc["gateway_url"] = origin
            write_text(disp_trust, json.dumps(disp_doc) + "\n", mode=0o600)
            disp_sha = sha256_file(disp_trust)
            bh = BridgeHarness(
                origin=origin,
                root=self.fake_root,
                real_home=self.real_home,
                scratch_home=self.scratch_home,
                platform="disposable",
                disposable_trust_file=disp_trust,
                disposable_trust_sha256=disp_sha,
            )
            bh.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25"}})
            self.assertIn("result", bh.recv())
            bh.send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
            r = bh.recv()
            self.assertEqual(r["id"], 2)
            self.assertIn("result", r)
            helper_env = dict(line.split("=", 1) for line in read_text(env_f).splitlines() if "=" in line)
            self.assertEqual(helper_env.get("DRYDOCK_PLATFORM"), "disposable")
            self.assertEqual(helper_env.get("DRYDOCK_DISPOSABLE_TRUST_FILE"), disp_trust)
            self.assertEqual(helper_env.get("DRYDOCK_DISPOSABLE_TRUST_SHA256"), disp_sha)
            self.assertEqual(helper_env.get("DRYDOCK_GATEWAY_URL"), origin)
            rc, _ = bh.close()
            self.assertEqual(rc, 0)

            # Mutating disposable trust file invalidates SHA-256 on startup & live recheck
            disp_doc2 = make_trust_entry(self.pki["ca_crt"], disp_helper, generation=4)
            disp_doc2["gateway_url"] = origin
            write_text(disp_trust, json.dumps(disp_doc2) + "\n", mode=0o600)
            p = subprocess.run(
                [PYTHON, "-I", "-B", "-W", "always", BRIDGE_PATH, "bridge",
                 "--origin", origin, "--root", self.fake_root, "--real-home", self.real_home,
                 "--platform", "disposable", "--disposable-trust-file", disp_trust,
                 "--disposable-trust-sha256", disp_sha],
                input="", capture_output=True, text=True,
            )
            self.assertEqual(p.returncode, 2)
            self.assertIn("sha256", p.stderr.lower())
        finally:
            srv.close()


if __name__ == "__main__":
    unittest.main()
