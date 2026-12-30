#!/usr/bin/python3 -I
"""Run one native PR review through a temporary edge on the owner's local kind.

It hands a credential to programs, so it runs them the way the secret-path shell scripts do (hack/lib.sh):
no variable of the caller's environment reaches a child; kubectl, helm and kind are the .bin binaries
install/binaries.sha256 verifies; docker, openssl, git and go come from fixed system directories, never
from .bin or the caller's PATH; kubectl talks to the cluster through a kubeconfig rebuilt from the
verified `kind get kubeconfig`; children get a scratch HOME. go builds with GOFLAGS empty, no workspace, no
go env file and no toolchain switch, after a check that the packages it compiles hold only files git
tracks. charts/drydock must hold only files git tracks too, checked before anything is rendered, built or
applied. The temporary owner token goes to the review client on its standard input, never in an
environment, an argument list or a file, and the client trusts the temporary CA through
DRYDOCK_GATEWAY_CA only.
"""

import argparse
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from typing import NamedTuple


ROOT = Path(__file__).resolve().parent.parent
# The directories of hack/lib.sh: SYSTEM_PATH, DOCKER_DIRS and GO_DIRS, and docker_plugin_dirs.
SYSTEM_DIRS = ("/usr/bin", "/bin", "/usr/sbin", "/sbin")
DOCKER_DIRS = ("/usr/local/bin", "/opt/homebrew/bin")
GO_DIRS = ("/usr/local/go/bin", "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin")
DOCKER_PLUGIN_DIRS = ("/Applications/Docker.app/Contents/Resources/cli-plugins", "/usr/local/lib/docker/cli-plugins",
                      "/usr/libexec/docker/cli-plugins", "/usr/lib/docker/cli-plugins",
                      "/opt/homebrew/lib/docker/cli-plugins")
CLUSTER = "drydock"
KUBECONFIG_FIELDS = {
    "server": re.compile(r"^\s*server:\s+(https://127\.0\.0\.1:[0-9]{1,5})\s*$"),
    "ca": re.compile(r"^\s*certificate-authority-data:\s+([A-Za-z0-9+/=]+)\s*$"),
    "cert": re.compile(r"^\s*client-certificate-data:\s+([A-Za-z0-9+/=]+)\s*$"),
    "key": re.compile(r"^\s*client-key-data:\s+([A-Za-z0-9+/=]+)\s*$"),
}
GIT_SAFE = ("-c", "core.attributesFile=/dev/null", "-c", "core.excludesFile=/dev/null", "-c", "core.hooksPath=/dev/null",
            "-c", "core.fsmonitor=false")
BUILT_PACKAGES = ("./cmd/pr-review", "./cmd/orchestration-filter")
NS = "kagent"
INFERENCE = "drydock-inference"
OPUS = "claude-opus-5-6"
GATEWAY_BASE = "http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1"
ROUTES = {"/agents/kagent/review", "/mcp"}
RUN_ID = re.compile(r"drydock-acceptance-[0-9a-f]{32}\Z")
OWNER_LABEL = "drydock.dev/local-review-run"
OWNER_FIELDS = r'jsonpath={.metadata.uid}{"\t"}{.metadata.labels.drydock\.dev/local-review-run}'
RESOURCE_UID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\Z")
EDGE_TEMPLATES = ("filter.yaml", "gateway.yaml", "route.yaml", "networkpolicy-gateway.yaml")
# The kinds the edge templates render, with how many of each: the filter's and the gateway's deny-all
# ingress NetworkPolicy are two.
EDGE_OBJECTS = {
    "ServiceAccount": 1, "ClusterRole": 1, "ClusterRoleBinding": 1, "NetworkPolicy": 2,
    "Deployment": 1, "Service": 1, "AgentgatewayParameters": 1, "Gateway": 1, "HTTPRoute": 1,
}
RESOURCES = {
    "ServiceAccount": "serviceaccounts", "Secret": "secrets", "ClusterRole": "clusterroles",
    "ClusterRoleBinding": "clusterrolebindings", "NetworkPolicy": "networkpolicies",
    "Deployment": "deployments", "Service": "services", "AgentgatewayParameters": "agentgatewayparameters",
    "Gateway": "gateways", "HTTPRoute": "httproutes", "Agent": "agents", "AgentTemplate": "agenttemplates", "Harness": "harnesses",
    "ModelConfig": "modelconfigs",
}


class ReviewError(RuntimeError):
    pass


def run(argv, what, *, stdin=None, env=None, timeout=30, check=True, discard_stdout=False):
    try:
        result = subprocess.run(argv, input=stdin, text=True, env=env, timeout=timeout,
                                stdout=subprocess.DEVNULL if discard_stdout else subprocess.PIPE,
                                stderr=subprocess.PIPE)
    except subprocess.TimeoutExpired as exc:
        raise ReviewError(f"{what} timed out") from exc
    except OSError as exc:
        hint = os.strerror(exc.errno).lower() if exc.errno else "OS error"
        raise ReviewError(f"{what} could not start ({hint})") from exc
    if check and result.returncode:
        diagnostics = result.stderr.lower()
        hints = ("operation not permitted", "notfound", "alreadyexists", "forbidden", "connection refused", "x509")
        hint = next((name for name in hints if name in diagnostics), f"exit {result.returncode}")
        raise ReviewError(f"{what} failed ({hint})")
    return result


class Host(NamedTuple):
    """The programs and environments of one run (see the module docstring)."""
    kubectl: list
    helm: Path
    kind: Path
    docker: Path
    openssl: Path
    git: Path
    go: Path
    env: dict
    go_env: dict
    client_env: dict


def platform_key():
    system, machine = os.uname().sysname, os.uname().machine
    keys = {("Darwin", "arm64"): "darwin-arm64", ("Linux", "x86_64"): "linux-amd64", ("Linux", "amd64"): "linux-amd64",
            ("Linux", "aarch64"): "linux-arm64", ("Linux", "arm64"): "linux-arm64"}
    if (system, machine) not in keys:
        raise ReviewError(f"unsupported platform: {system} {machine}")
    return keys[(system, machine)]


def trusted_tool(bindir, name):
    """.bin/NAME when its sha256 is the one this checkout's install/binaries.sha256 tracks (lib.sh trusted_tool)."""
    key = f"{platform_key()}/{name}"
    # The line is "<binary sha256>  <platform>/<name>  <release asset sha256>", as awk '$2 == key' reads it.
    rows = [line.split() for line in (ROOT / "install" / "binaries.sha256").read_text(encoding="ascii").splitlines()]
    want = [row[0] for row in rows if len(row) >= 2 and not row[0].startswith("#") and row[1] == key]
    if len(want) != 1:
        raise ReviewError(f"install/binaries.sha256 has no hash for {key}; run make tools")
    tool = bindir / name
    try:
        info = tool.lstat()
    except OSError:
        info = None
    if info is None or not stat.S_ISREG(info.st_mode) or not os.access(tool, os.X_OK):
        raise ReviewError(f"{name} is missing from .bin or is not a plain executable file; run make tools")
    if hashlib.sha256(tool.read_bytes()).hexdigest() != want[0]:
        raise ReviewError(f"{name} in .bin is not the verified binary (sha256 differs from install/binaries.sha256); "
                          "run make tools")
    return tool


def fixed_tool(name, directories):
    """The first executable NAME in DIRECTORIES, fixed system ones: never .bin or the caller's PATH."""
    for directory in directories:
        candidate = Path(directory) / name
        if candidate.is_file() and os.access(candidate, os.X_OK):
            return candidate
    raise ReviewError(f"{name} not found in {':'.join(directories)}")


def owned_by_user_or_root(path):
    return path.stat().st_uid in {0, os.getuid()}


def docker_settings(real_home, home):
    """DOCKER_HOST and DOCKER_CONFIG as lib.sh use_docker_host sets them: Docker Desktop's or the system socket,
    owned by this user or root, and a scratch configuration with only the buildx plugin linked."""
    for socket in (real_home / ".docker/run/docker.sock", Path("/var/run/docker.sock")):
        try:
            usable = stat.S_ISSOCK(socket.stat().st_mode) and owned_by_user_or_root(socket)
        except OSError:
            usable = False
        if not usable:
            continue
        config = home / "docker"
        (config / "cli-plugins").mkdir(parents=True)
        for directory in DOCKER_PLUGIN_DIRS:
            plugin = Path(directory) / "docker-buildx"
            if plugin.is_file() and os.access(plugin, os.X_OK) and owned_by_user_or_root(plugin):
                (config / "cli-plugins" / "docker-buildx").symlink_to(plugin)
                break
        return {"DOCKER_HOST": f"unix://{socket}", "DOCKER_CONFIG": str(config)}
    raise ReviewError("no supported Docker socket: only Docker Desktop's ~/.docker/run/docker.sock and "
                      "/var/run/docker.sock, owned by you or root, are used")


def cluster_kubeconfig(kind, env, home):
    """A kubeconfig written from a fixed template around four values of the verified `kind get kubeconfig`
    (lib.sh use_cluster_kubeconfig): the server must be https://127.0.0.1:PORT; each value must occur once."""
    raw = run([str(kind), "get", "kubeconfig", "--name", CLUSTER], f"read the kubeconfig of kind-{CLUSTER}",
              env=env).stdout
    found = {name: [] for name in KUBECONFIG_FIELDS}
    for line in raw.splitlines():
        for name, pattern in KUBECONFIG_FIELDS.items():
            match = pattern.match(line)
            if match:
                found[name].append(match[1])
                break
    if any(len(values) != 1 for values in found.values()):
        raise ReviewError(f"the kubeconfig of kind-{CLUSTER} must hold exactly one https://127.0.0.1:PORT server, "
                          "certificate authority, client certificate and client key")
    values = {name: values[0] for name, values in found.items()}
    directory = home / "kube"
    directory.mkdir(mode=0o700)
    config = directory / "config"
    config.write_text(
        f"apiVersion: v1\nkind: Config\nclusters:\n- name: {CLUSTER}\n  cluster:\n    server: {values['server']}\n"
        f"    certificate-authority-data: {values['ca']}\nusers:\n- name: {CLUSTER}\n  user:\n"
        f"    client-certificate-data: {values['cert']}\n    client-key-data: {values['key']}\n"
        f"contexts:\n- name: {CLUSTER}\n  context:\n    cluster: {CLUSTER}\n    user: {CLUSTER}\n"
        f"current-context: {CLUSTER}\n", encoding="ascii")
    return config


def prepare_host(install_root, scratch, tmpdir=None):
    """Verifies the tools and builds the environments of one run. Reads nothing of os.environ."""
    root = install_root.resolve()
    bindir = root / ".bin"
    kubectl, helm, kind = (trusted_tool(bindir, name) for name in ("kubectl", "helm", "kind"))
    real_home = Path(pwd.getpwuid(os.getuid()).pw_dir)
    home = scratch / "home"
    home.mkdir(mode=0o700)
    system_path = ":".join(SYSTEM_DIRS)
    base = {"PATH": system_path, "HOME": str(home), "LANG": "C", "LC_ALL": "C", "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_CONFIG_GLOBAL": "/dev/null", "KUBERC": "off"}
    if tmpdir:
        base["TMPDIR"] = tmpdir
    env = {**base, "PATH": ":".join((*SYSTEM_DIRS, *DOCKER_DIRS)), "KUBECTL_KUBERC": "false",
           "KIND_EXPERIMENTAL_PROVIDER": "docker", **docker_settings(real_home, home)}
    config = cluster_kubeconfig(kind, env, home)
    env["KUBECONFIG"] = str(config)
    cache = real_home / ("Library/Caches/go-build" if sys.platform == "darwin" else ".cache/go-build")
    go_env = {**base, "GOFLAGS": "", "GOWORK": "off", "GOENV": "off", "GOTOOLCHAIN": "local", "CGO_ENABLED": "0",
              "GOCACHE": str(cache), "GOPATH": str(real_home / "go"), "GOMODCACHE": str(real_home / "go/pkg/mod")}
    return Host(kubectl=[str(kubectl), "--kubeconfig", str(config), "--request-timeout=15s"], helm=helm, kind=kind,
                docker=fixed_tool("docker", (*SYSTEM_DIRS, *DOCKER_DIRS)), openssl=fixed_tool("openssl", SYSTEM_DIRS),
                git=fixed_tool("git", SYSTEM_DIRS), go=fixed_tool("go", GO_DIRS), env=env, go_env=go_env,
                client_env=base)


def check_chart_files(host):
    """Refuses a file git does not track, ignored or not, in charts/drydock: helm would render it. Tracked
    files that were modified are allowed. charts and charts/drydock must not be links: helm follows one, and
    git lists nothing below it (lib.sh check_chart_files)."""
    for name in ("charts", "charts/drydock"):
        if (ROOT / name).is_symlink():
            raise ReviewError(f"{name} is a link; helm would follow it and render files git does not track. "
                              "Replace it with a directory.")
    listed = run([str(host.git), *GIT_SAFE, "-C", str(ROOT), f"--work-tree={ROOT}", "ls-files", "-o", "-z", "--",
                  "charts/drydock"], "list the files of charts/drydock git does not track",
                 env=host.go_env).stdout.split("\0")
    untracked = [name for name in listed if name]
    if untracked:
        extra = "\n".join(untracked[:20])
        raise ReviewError("charts/drydock holds files git does not track (untracked or ignored); helm would render "
                          f"them. Remove them or commit them:\n{extra}")


def check_build_files(host, packages, extra=()):
    """Refuses a file git does not track, ignored or not, in a package directory go compiles for PACKAGES,
    in go.mod or go.sum, or among EXTRA (lib.sh check_build_files)."""
    listed = run([str(host.go), "-C", str(ROOT), "list", "-mod=readonly", "-deps",
                  "-f", "{{if not .Standard}}{{.Dir}}{{end}}", *packages], "list the packages go would build",
                 env=host.go_env, timeout=120).stdout
    paths = sorted({str(Path(line).relative_to(ROOT)) for line in listed.splitlines()
                    if line and Path(line).is_relative_to(ROOT)})
    if not paths:
        raise ReviewError("go listed no package of this repository")
    untracked = run([str(host.git), *GIT_SAFE, "-C", str(ROOT), f"--work-tree={ROOT}", "ls-files", "-o", "-z", "--",
                     "go.mod", "go.sum", *extra, *paths], "list the files git does not track",
                    env=host.go_env).stdout.split("\0")
    untracked = [name for name in untracked if name]
    if untracked:
        raise ReviewError("the packages go would build hold files git does not track (untracked or ignored); "
                          f"remove them or commit them: {', '.join(untracked[:20])}")


def get(kubectl, resource, namespace, env, optional=False):
    flags = ["--ignore-not-found"] if optional else []
    result = run([*kubectl, "-n", namespace, "get", resource, "-o", "json", *flags],
                 f"read {resource}", env=env).stdout.strip()
    return json.loads(result) if result else None


def require_live_opus(kubectl, env):
    model = get(kubectl, f"modelconfigs.api.kagent.dev/{OPUS}", NS, env)["spec"]
    if (model.get("model"), model.get("provider"), model.get("openAI", {}).get("baseUrl")) != (
        OPUS, "OpenAI", GATEWAY_BASE,
    ):
        raise ReviewError("the existing Opus ModelConfig must use the installed inference gateway")
    backend = get(kubectl, f"agentgatewaymodels.agentgateway.dev/{OPUS}", INFERENCE, env)
    spec = backend["spec"]
    parent = {"group": "gateway.networking.k8s.io", "kind": "Gateway",
              "name": "inference-gateway", "sectionName": "http"}
    if spec.get("provider") not in {"Anthropic", "Bedrock"} or spec.get("baseURL") or spec.get("parentRefs") != [parent]:
        raise ReviewError("the active Opus route must be a live Anthropic or Bedrock inference-gateway backend")
    run([*kubectl, "-n", NS, "get", "harnesses.api.kagent.dev/kagent-default", "-o", "name"],
        "check the existing kagent-default Harness", env=env)
    return spec["provider"]


class CreateAttempt(NamedTuple):
    path: str
    lookup: tuple[str, ...]
    uid: str = ""


def creation_target(obj):
    group, slash, _ = obj["apiVersion"].partition("/")
    api = f"/apis/{obj['apiVersion']}" if slash else f"/api/{group}"
    meta = obj["metadata"]
    if not re.fullmatch(r"[a-z0-9][a-z0-9.-]{0,252}", meta["name"]):
        raise ReviewError("the fixture object has an invalid Kubernetes name")
    namespaced = obj["kind"] not in {"ClusterRole", "ClusterRoleBinding"}
    if (namespaced and meta.get("namespace") != NS) or (not namespaced and meta.get("namespace")):
        raise ReviewError("the fixture object has an unexpected Kubernetes namespace")
    namespace = f"/namespaces/{meta['namespace']}" if namespaced else ""
    resource = RESOURCES[obj["kind"]]
    target = f"{resource}.{group}" if slash else resource
    namespace_args = ("-n", meta["namespace"]) if namespaced else ()
    return CreateAttempt(f"{api}{namespace}/{resource}/{meta['name']}",
                         (*namespace_args, "get", target, meta["name"]))


class OwnedResources:
    def __init__(self, kubectl, run_id, env):
        self.kubectl, self.run_id, self.env = kubectl, run_id, env
        self.attempts = []

    def create(self, obj):
        attempt = creation_target(obj)
        obj["metadata"].setdefault("labels", {})[OWNER_LABEL] = self.run_id
        self.attempts.append(attempt)
        uid = run([*self.kubectl, "create", "-f", "-", "-o", "jsonpath={.metadata.uid}"],
                  f"create {attempt.path}", stdin=json.dumps(obj), env=self.env).stdout.strip()
        if not RESOURCE_UID.fullmatch(uid):
            raise ReviewError(f"{attempt.path} did not return an ownership UID")
        self.attempts[-1] = attempt._replace(uid=uid)

    def cleanup_uid(self, attempt):
        # A CREATE that lost its response can still become visible after an initial GET.
        reads = 1 if attempt.uid else 3
        for index in range(reads):
            output = run([*self.kubectl, *attempt.lookup, "--ignore-not-found", "-o", OWNER_FIELDS],
                         "read cleanup ownership metadata", env=self.env).stdout.strip("\r\n")
            if output:
                uid, _, label = output.partition("\t")
                if not RESOURCE_UID.fullmatch(uid):
                    raise ReviewError("ownership metadata did not contain a valid UID")
                if label != self.run_id or (attempt.uid and uid != attempt.uid):
                    raise ReviewError("unowned or replaced object left alone")
                return uid
            if index + 1 < reads:
                time.sleep(0.25)
        if not attempt.uid:
            raise ReviewError("creation outcome is uncertain")
        return None

    def cleanup(self):
        failed = []
        for attempt in reversed(self.attempts):
            try:
                uid = self.cleanup_uid(attempt)
                if uid is None:
                    continue
                options = {"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": {"uid": uid}}
                result = run([*self.kubectl, "delete", "--raw", attempt.path, "-f", "-"], "delete temporary object",
                             stdin=json.dumps(options), env=self.env, check=False, discard_stdout=True)
                if result.returncode:
                    raise ReviewError("UID-conditional deletion failed")
            except ReviewError as exc:
                failed.append(f"{attempt.path} ({exc})")
        if failed:
            print(f"review cleanup requires inspection ({self.run_id}): {', '.join(failed)}", file=sys.stderr)
        return not failed


def object_list(data):
    decoder = json.JSONDecoder()
    remaining = data.lstrip()
    docs = []
    while remaining:
        doc, end = decoder.raw_decode(remaining)
        docs.extend(doc["items"] if doc.get("kind") == "List" else [doc])
        remaining = remaining[end:].lstrip()
    return docs


def render(helm, kubectl, values, templates, env):
    render_args = [arg for template in templates for arg in ("--show-only", f"templates/{template}")]
    manifest = run([str(helm), "template", "drydock", str(ROOT / "charts" / "drydock"), "-n", INFERENCE,
                    *values, *render_args], "render local fixture manifests", env=env).stdout
    objects = run([*kubectl, "create", "--dry-run=client", "--validate=false", "-f", "-", "-o", "json"],
                  "decode local fixture manifests", stdin=manifest, env=env).stdout
    return object_list(objects)


def rename(value, names):
    if isinstance(value, dict):
        return {key: rename(item, names) for key, item in value.items()}
    if isinstance(value, list):
        return [rename(item, names) for item in value]
    return names.get(value, value) if isinstance(value, str) else value


def edge_objects(helm, kubectl, stem, port, image, env):
    gateway, filter_name = f"{stem}-edge", f"{stem}-filter"
    config = (f"orchestration.hostname=localhost,orchestration.tlsSecretRef={stem}-tls,"
              f"orchestration.filterImage={image},orchestration.allowedAgents[0]=review,"
              f"orchestration.allowedSubjects[0]=system:serviceaccount:{NS}:{stem}-owner")
    objects = render(helm, kubectl,
                     ["--set-string", config, "--set", f"orchestration.enabled=true,orchestration.publicPort={port}"],
                     [f"orchestration/{name}" for name in EDGE_TEMPLATES], env)
    kinds = {}
    for obj in objects:
        kinds[obj["kind"]] = kinds.get(obj["kind"], 0) + 1
    if kinds != EDGE_OBJECTS:
        raise ReviewError("the chart did not render the expected private edge resources")
    names = {"orchestration": gateway, "orchestration-filter": filter_name,
             "orchestration-gateway": f"{stem}-gateway", "drydock-orchestration-tokenreview": f"{stem}-tokenreview"}
    affinity = {"app.kubernetes.io/name": filter_name}
    policy = {
        "apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
        "metadata": {"namespace": NS, "name": f"{stem}-controller"},
        "spec": {
            "podSelector": {"matchLabels": {"app.kubernetes.io/name": "kagent",
                                            "app.kubernetes.io/component": "controller"}},
            "policyTypes": ["Ingress"],
            "ingress": [{"from": [{"podSelector": {"matchLabels": affinity}}],
                         "ports": [{"protocol": "TCP", "port": 8083}]}],
        },
    }
    return [policy, *(rename(obj, names) for obj in objects)]


def build_filter(host, scratch):
    """Builds the filter image from the files go compiles for cmd/orchestration-filter, which
    check_build_files found tracked, and loads it into kind."""
    env = host.env
    context = scratch / "filter-context"
    sources = [Path("go.mod"), Path("go.sum"), Path("images/orchestration-filter/Dockerfile")]
    for directory in ("cmd/orchestration-filter", "internal/orchestration"):
        sources.extend(path.relative_to(ROOT) for path in (ROOT / directory).glob("*.go")
                       if not path.name.endswith("_test.go"))
    digest = hashlib.sha256()
    for source in sorted(sources):
        original = ROOT / source
        if original.resolve() != original or not original.is_file():
            raise ReviewError(f"filter source must be a regular checkout file: {source}")
        dest = context / source
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(original, dest)
        digest.update(source.as_posix().encode("utf-8") + b"\0" + hashlib.sha256(dest.read_bytes()).digest())
    image = f"drydock/orchestration-filter:local-{digest.hexdigest()[:24]}"
    run([str(host.docker), "build", "-f", str(context / "images/orchestration-filter/Dockerfile"),
         "-t", image, str(context)], "build filter image", env=env, timeout=600)
    run([str(host.kind), "load", "docker-image", image, "--name", CLUSTER],
        "load filter image into kind-drydock", env=env, timeout=180)
    return image


def make_tls(kubectl, openssl, scratch, stem, env):
    ca_config, leaf_config = scratch / "ca.cnf", scratch / "leaf.cnf"
    req = "[req]\ndistinguished_name=dn\nprompt=no\n[dn]\n"
    ca_config.write_text(req + "CN=drydock-local-review-ca\n"
                         "[ca]\nbasicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign\n"
                         "subjectKeyIdentifier=hash\n", encoding="ascii")
    leaf_config.write_text(req + "CN=localhost\n"
                           "[leaf]\nsubjectAltName=DNS:localhost\nbasicConstraints=critical,CA:FALSE\n"
                           "extendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\n", encoding="ascii")
    ca, ca_key, leaf, leaf_key, csr = (scratch / name for name in
                                      ("ca.pem", "ca.key", "leaf.pem", "leaf.key", "leaf.csr"))
    openssl = str(openssl)
    run([openssl, "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-config", str(ca_config),
         "-extensions", "ca", "-keyout", str(ca_key), "-out", str(ca)],
        "create local TLS CA", env=env)
    run([openssl, "req", "-new", "-newkey", "rsa:2048", "-nodes", "-config", str(leaf_config),
         "-keyout", str(leaf_key), "-out", str(csr)], "create localhost TLS request", env=env)
    run([openssl, "x509", "-req", "-in", str(csr), "-CA", str(ca), "-CAkey", str(ca_key),
         "-set_serial", "1", "-days", "1", "-extfile", str(leaf_config), "-extensions", "leaf", "-out", str(leaf)],
        "sign localhost TLS certificate", env=env)
    ca_key.unlink()
    result = run([*kubectl, "-n", NS, "create", "secret", "tls", f"{stem}-tls", "--cert", str(leaf),
                  "--key", str(leaf_key), "--dry-run=client", "-o", "json"],
                 "prepare temporary TLS Secret", env=env)
    leaf_key.unlink()
    return ca, json.loads(result.stdout)


def holds(stored, wanted):
    """Whether stored has every value wanted sets. The API server adds defaults to what it stores."""
    if isinstance(wanted, dict):
        return isinstance(stored, dict) and all(key in stored and holds(stored[key], item) for key, item in wanted.items())
    return stored == wanted


def ensure_level_model(kubectl, owned, objects, name, env):
    """The review persona states a reasoning-effort level, so its template references the ModelConfig the chart
    renders for Opus at that level. An installed one may hold any output limit, which is the operator's choice.
    A release without the persona holds none: the rendered one is created, with the limit of the live ModelConfig
    without the level, or the rendered limit when that one does not exist either."""
    wanted = [obj for obj in objects if obj["kind"] == "ModelConfig" and obj["metadata"]["name"] == name]
    if len(wanted) != 1:
        raise ReviewError(f"the chart did not render the ModelConfig {name} the review AgentTemplate references")
    openai = wanted[0]["spec"]["openAI"]
    rendered = openai.pop("maxTokens", None)
    existing = get(kubectl, f"modelconfigs.api.kagent.dev/{name}", NS, env, optional=True)
    if existing is None:
        plain = get(kubectl, f"modelconfigs.api.kagent.dev/{name.rsplit('.', 1)[0]}", NS, env, optional=True)
        limit = rendered if plain is None else plain["spec"].get("openAI", {}).get("maxTokens")
        if limit is not None:
            openai["maxTokens"] = limit
        owned.create(wanted[0])
    elif not holds(existing["spec"], wanted[0]["spec"]):
        raise ReviewError(f"the existing ModelConfig {name} does not match the chart's")


def ensure_reviewer(helm, kubectl, owned, provider, stem, env, docker=None):
    overlay = ROOT / "charts/drydock/personas/review.yaml"
    objects = render(helm, kubectl, ["-f", str(overlay)], ["kagent/agents.yaml", "kagent/modelconfigs.yaml"], env)
    review, definition = (
        [obj for obj in objects if obj["kind"] == kind and obj["metadata"]["name"] == "review"]
        for kind in ("Agent", "AgentTemplate"))
    if len(review) != 1 or len(definition) != 1:
        raise ReviewError("the chart did not render exactly one review Agent and one review AgentTemplate")
    review, definition = review[0], definition[0]
    if review["spec"].get("template") != {"ref": {"name": "review"}}:
        raise ReviewError("the chart's review Agent must reference the review AgentTemplate")
    existing = get(kubectl, "agents.api.kagent.dev/review", NS, env, optional=True)
    existing_definition = get(kubectl, "agenttemplates.api.kagent.dev/review", NS, env, optional=True)
    if provider == "subscription":
        if existing is not None or existing_definition is not None:
            raise ReviewError("subscription review needs the review Agent and AgentTemplate names to be available")
        # -I keeps the script's directory off sys.path; the module is this checkout's.
        if str(Path(__file__).resolve().parent) not in sys.path:
            sys.path.insert(0, str(Path(__file__).resolve().parent))
        from local_review_subscription import prepare

        name = f"{stem}-harness"
        for obj in prepare(ROOT, kubectl, NS, name, env=env, docker=docker):
            owned.create(obj)
        review["spec"]["harnessRef"] = {"name": name}
        review["spec"]["egressPolicyRefs"] = [{"name": "claude-subscription"}]
        definition["spec"]["modelConfig"] = {"name": name}
    if existing is None and existing_definition is not None:
        raise ReviewError("the review AgentTemplate exists without the review Agent")
    if existing is not None and (existing_definition is None or existing["spec"] != review["spec"]
                                 or existing_definition["spec"] != definition["spec"]):
        raise ReviewError("the existing review Agent and AgentTemplate do not match the chart's")
    model = definition["spec"]["modelConfig"]["name"]
    if provider != "subscription" and model != OPUS:
        ensure_level_model(kubectl, owned, objects, model, env)
    if existing is None:
        # The template first: cleanup runs in reverse, so the Agent is deleted before the template it references.
        owned.create(definition)
        owned.create(review)
    required = ("Ready", "EgressPoliciesApplied") if provider == "subscription" else ("Ready",)
    for condition in required:
        run([*kubectl, "-n", NS, "wait", f"--for=condition={condition}", "agents.api.kagent.dev/review",
             "--timeout=10m", "--request-timeout=0"], f"wait for the review Agent condition {condition}",
            env=env, timeout=620)


def conditions_ready(conditions, generation, required):
    actual = {condition["type"] for condition in conditions if condition.get("status") == "True"
              and condition.get("observedGeneration") == generation}
    return required <= actual


def wait_for_edge(kubectl, gateway, filter_name, env):
    run([*kubectl, "-n", NS, "rollout", "status", f"deployment/{filter_name}",
         "--timeout=3m", "--request-timeout=0"], "wait for the orchestration filter", env=env, timeout=200)
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        edge = get(kubectl, f"gateways.gateway.networking.k8s.io/{gateway}", NS, env)
        route = get(kubectl, f"httproutes.gateway.networking.k8s.io/{gateway}", NS, env)
        if conditions_ready(edge.get("status", {}).get("conditions", []), edge["metadata"]["generation"],
                            {"Accepted", "Programmed"}) and any(
            parent.get("parentRef", {}).get("name") == gateway
            and parent["parentRef"].get("sectionName") == "https"
            and conditions_ready(parent.get("conditions", []), route["metadata"]["generation"],
                                 {"Accepted", "ResolvedRefs"})
            for parent in route.get("status", {}).get("parents", [])
        ):
            service = get(kubectl, f"service/{gateway}", NS, env)["spec"]
            if service["type"] != "ClusterIP" or service.get("externalIPs") or not any(
                port["port"] == 443 for port in service["ports"]
            ):
                raise ReviewError("the temporary Gateway Service must be private on port 443")
            return
        time.sleep(2)
    raise ReviewError("the temporary Gateway and route did not become ready")


def wait_for_tunnel(process, log, port):
    message = f"Forwarding from 127.0.0.1:{port} -> 443"
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline and process.poll() is None:
        if message in log.read_text(encoding="utf-8").splitlines():
            return
        time.sleep(0.2)
    raise ReviewError(f"the temporary localhost tunnel did not bind port {port}")


@contextmanager
def gateway_tunnel(kubectl, gateway, scratch, port, env):
    log = scratch / "tunnel.log"
    with log.open("w", encoding="utf-8") as out:
        process = subprocess.Popen(
            [*kubectl, "-n", NS, "port-forward", "--request-timeout=0", "--address=127.0.0.1",
             f"svc/{gateway}", f"{port}:443"], stdout=out, stderr=subprocess.STDOUT, env=env,
        )
        try:
            wait_for_tunnel(process, log, port)
            yield
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


def run_review(binary, args, env, token):
    """Runs the client for each step; the bearer is on its standard input, nowhere else."""
    receipt = str(args.receipt)
    bearer = token + "\n"
    submit = ["submit", "--repo", str(args.repo), "--base", args.base, "--head", args.head,
              "--criteria", str(args.criteria), "--receipt", receipt, "--", *args.paths]
    try:
        run([str(binary), *submit], "submit review", stdin=bearer, env=env, timeout=90, check=False)
    except ReviewError:
        if not args.receipt.is_file():
            raise
    if not args.receipt.is_file():
        raise ReviewError("review submission did not create a receipt")
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        try:
            result = run([str(binary), "get", "--receipt", receipt], "retrieve original review", stdin=bearer,
                         env=env, timeout=min(60, max(1, deadline - time.monotonic())), check=False)
        except ReviewError:
            result = None
        saved = json.loads(args.receipt.read_text(encoding="utf-8"))
        if result and result.returncode == 0 and saved.get("state") == "TASK_STATE_COMPLETED" and saved.get("result"):
            run([str(binary), "verify-mcp", "--receipt", receipt], "verify the completed review through MCP",
                stdin=bearer, env=env, timeout=60)
            return saved
        if saved.get("state") == "TASK_STATE_COMPLETED" and saved.get("result"):
            time.sleep(2)
            continue
        if saved.get("state", "").startswith("TASK_STATE_") and saved["state"] not in {
            "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING",
        }:
            raise ReviewError("the original review ended without a validated result")
        time.sleep(2)
    raise ReviewError("the original review did not resolve within the retrieval deadline")


def logged_paths(output, run_id):
    if not RUN_ID.fullmatch(run_id):
        raise ReviewError("invalid Gateway evidence correlation ID")
    paths = set()
    for line in output.splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(event, dict):
            fields = event.get("fields", event)
            if isinstance(fields, dict) and fields.get("drydock_acceptance_id") == run_id \
                    and fields.get("http.status") == 200 and fields.get("drydock_path") in ROUTES:
                paths.add(fields["drydock_path"])
    return paths


def verify_logs(kubectl, gateway, run_id, env):
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        logs = run([*kubectl, "-n", NS, "logs", "-l", f"gateway.networking.k8s.io/gateway-name={gateway}",
                    "--tail=-1"], "read the dedicated Gateway access logs", env=env, check=False)
        if logs.returncode == 0 and logged_paths(logs.stdout, run_id) == ROUTES:
            return
        time.sleep(1)
    raise ReviewError("dedicated Gateway logs did not correlate both successful protocol paths")


def execute(args, scratch, tmpdir=None):
    host = prepare_host(args.install_root, scratch, tmpdir)
    check_chart_files(host)
    kubectl, env = host.kubectl, host.env
    policy = get(kubectl, "networkpolicy/kagent-controller", NS, env)["spec"]
    if (policy.get("podSelector") != {"matchLabels": {"app.kubernetes.io/name": "kagent",
                                                      "app.kubernetes.io/component": "controller"}}
            or "Ingress" not in policy.get("policyTypes", [])):
        raise ReviewError("the installed controller ingress policy does not match drydock")
    provider = require_live_opus(kubectl, env) if args.provider == "standard" else "Claude Code subscription"
    nonce = secrets.token_hex(16)
    run_id, stem = f"drydock-acceptance-{nonce}", f"review-{nonce[:16]}"
    gateway, filter_name = f"{stem}-edge", f"{stem}-filter"
    helm = host.helm
    binary = scratch / "pr-review"
    check_build_files(host, BUILT_PACKAGES, extra=("images/orchestration-filter/Dockerfile",))
    run([str(host.go), "-C", str(ROOT), "build", "-mod=readonly", "-o", str(binary), "./cmd/pr-review"],
        "build the native review client", env=host.go_env, timeout=180)
    image = build_filter(host, scratch)
    owned = OwnedResources(kubectl, run_id, env)
    try:
        ensure_reviewer(helm, kubectl, owned, args.provider, stem, env, docker=host.docker)
        ca, secret = make_tls(kubectl, host.openssl, scratch, stem, env)
        owned.create(secret)
        account = f"{stem}-owner"
        owned.create({"apiVersion": "v1", "kind": "ServiceAccount",
                      "metadata": {"namespace": NS, "name": account}, "automountServiceAccountToken": False})
        for obj in edge_objects(helm, kubectl, stem, args.port, image, env):
            owned.create(obj)
        wait_for_edge(kubectl, gateway, filter_name, env)
        with gateway_tunnel(kubectl, gateway, scratch, args.port, env):
            if args.provider == "standard" and require_live_opus(kubectl, env) != provider:
                raise ReviewError("the live Opus provider changed during review setup")
            token = run([*kubectl, "-n", NS, "create", "token", account, "--audience=kagent-invocation",
                         "--duration=20m"], "mint the temporary owner credential", env=env).stdout.strip()
            if not re.fullmatch(r"[A-Za-z0-9_.-]{1,8192}", token):
                raise ReviewError("the owner TokenRequest did not return a bearer")
            client_env = {**host.client_env, "DRYDOCK_GATEWAY_URL": f"https://localhost:{args.port}",
                          "DRYDOCK_GATEWAY_ACCEPTANCE_ID": run_id, "DRYDOCK_GATEWAY_CA": str(ca)}
            saved = run_review(binary, args, client_env, token)
            token = ""
            verify_logs(kubectl, gateway, run_id, env)
    finally:
        cleaned = owned.cleanup()
    if not cleaned:
        raise ReviewError("the review succeeded but temporary resource cleanup needs inspection")
    print(json.dumps({"base": args.base, "head": args.head, "receipt": str(args.receipt),
                      "task_id": saved["task_id"], "context_id": saved["context_id"], "model": OPUS,
                      "provider": provider, "state": saved["state"], "findings": len(saved["result"]["findings"]),
                      "gateway_acceptance_id": run_id, "http_200_paths": sorted(ROUTES)}, indent=2))


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--install-root", type=Path, default=ROOT,
                        help="the checkout whose verified .bin tools run (default: this one)")
    parser.add_argument("--provider", choices=("standard", "subscription"), required=True)
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--base", required=True)
    parser.add_argument("--head", required=True)
    parser.add_argument("--criteria", type=Path, required=True)
    parser.add_argument("--receipt", type=Path, required=True)
    parser.add_argument("--port", type=int, default=18443)
    parser.add_argument("--timeout", type=int, default=480)
    parser.add_argument("paths", nargs="+")
    args = parser.parse_args(argv)
    if args.receipt.is_symlink():
        parser.error("receipt must not be a symlink")
    args.install_root = args.install_root.resolve()
    args.repo, args.criteria, args.receipt = args.repo.resolve(), args.criteria.resolve(), args.receipt.resolve()
    if not all(re.fullmatch(r"(?:[0-9a-f]{40}|[0-9a-f]{64})", sha) for sha in (args.base, args.head)):
        parser.error("base and head must be exact lowercase Git commit IDs")
    if not 1024 <= args.port <= 65535 or not 1 <= args.timeout <= 600:
        parser.error("port must be 1024–65535 and retrieval timeout must be 1–600 seconds")
    if (args.receipt.exists() or not args.receipt.parent.is_dir() or args.receipt.parent.stat().st_mode & 0o077
            or any(args.receipt.is_relative_to(root) for root in (ROOT, args.repo, args.install_root))):
        parser.error("receipt must be a new file in an existing private directory outside the checkouts")
    if not args.repo.is_dir() or not args.criteria.is_file():
        parser.error("supply an existing review checkout and criteria file")
    for supplied in (args.receipt, args.criteria, *(Path(path) for path in args.paths)):
        if supplied.name.endswith(".env") or supplied.name.startswith(".env."):
            parser.error("environment files cannot be used as review inputs or receipts")
    return args


def interrupt(_signal, _frame):
    raise KeyboardInterrupt


def main(argv=None):
    args = parse_args(argv)
    # The one value of the caller's environment used: where temporary files go. Every child gets an
    # environment built here (prepare_host), never os.environ.
    tmpdir = os.environ.get("TMPDIR", "")
    tmpdir = tmpdir if tmpdir.startswith("/") and Path(tmpdir).is_dir() else None
    signal.signal(signal.SIGTERM, interrupt)
    os.umask(0o077)
    try:
        with tempfile.TemporaryDirectory(prefix="drydock-local-review-", dir=tmpdir) as scratch:
            execute(args, Path(scratch).resolve(), tmpdir)
    except (RuntimeError, ValueError, OSError, KeyboardInterrupt) as exc:
        message = str(exc) if isinstance(exc, (ReviewError, RuntimeError)) else "local review interrupted or failed"
        print(f"local-review: {message}", file=sys.stderr)
        if args.receipt.is_file():
            print(f"receipt retained: {args.receipt}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
