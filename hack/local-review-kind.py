#!/usr/bin/env python3
"""Run one native PR review through a temporary edge on the owner's local kind."""

import argparse
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from typing import NamedTuple


ROOT = Path(__file__).resolve().parent.parent
NS = "kagent"
INFERENCE = "drydock-inference"
OPUS = "claude-opus-5-5"
GATEWAY_BASE = "http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1"
ROUTES = {"/agents/kagent/review", "/mcp"}
RUN_ID = re.compile(r"drydock-acceptance-[0-9a-f]{32}\Z")
OWNER_LABEL = "drydock.dev/local-review-run"
OWNER_FIELDS = r'jsonpath={.metadata.uid}{"\t"}{.metadata.labels.drydock\.dev/local-review-run}'
RESOURCE_UID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\Z")
EDGE_TEMPLATES = ("filter.yaml", "gateway.yaml", "route.yaml")
EDGE_OBJECTS = {
    "ServiceAccount", "ClusterRole", "ClusterRoleBinding", "NetworkPolicy",
    "Deployment", "Service", "AgentgatewayParameters", "Gateway", "HTTPRoute",
}
RESOURCES = {
    "ServiceAccount": "serviceaccounts", "Secret": "secrets", "ClusterRole": "clusterroles",
    "ClusterRoleBinding": "clusterrolebindings", "NetworkPolicy": "networkpolicies",
    "Deployment": "deployments", "Service": "services", "AgentgatewayParameters": "agentgatewayparameters",
    "Gateway": "gateways", "HTTPRoute": "httproutes", "Agent": "agents", "Harness": "harnesses",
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


def local_kubectl(install, bindir, kubeconfig, env):
    root = install.resolve()
    if bindir.resolve() != root / ".bin" or kubeconfig.resolve() != root / ".kube" / "config":
        raise ReviewError("supply the installed checkout's .bin and .kube/config")
    if not kubeconfig.is_file():
        raise ReviewError("the installed checkout has no repo-local kubeconfig")
    for tool in ("kubectl", "helm", "kind"):
        if not os.access(bindir / tool, os.X_OK):
            raise ReviewError(f"the installed checkout is missing .bin/{tool}")
    if env.get("DOCKER_HOST"):
        raise ReviewError("select a local Docker context through the Docker CLI")
    context = run(["docker", "context", "show"], "inspect Docker context", env=env).stdout.strip()
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}", context):
        raise ReviewError("Docker returned an invalid context name")
    host = run(["docker", "context", "inspect", context, "--format", "{{.Endpoints.docker.Host}}"],
               "inspect local Docker transport", env=env).stdout.strip()
    if not host.startswith("unix:///"):
        raise ReviewError("the Docker context must use a local Unix socket")
    endpoint = run(["docker", "port", "drydock-control-plane", "6443/tcp"],
                   "locate local kind API", env=env).stdout.strip()
    if not re.fullmatch(r"127\.0\.0\.1:[0-9]{1,5}", endpoint):
        raise ReviewError("the existing kind-drydock API must be exposed on IPv4 loopback")
    return [str(bindir / "kubectl"), "--kubeconfig", str(kubeconfig), "--context", "kind-drydock",
            "--server", f"https://{endpoint}", "--insecure-skip-tls-verify=false", "--request-timeout=15s"]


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
    if {obj["kind"] for obj in objects} != EDGE_OBJECTS or len(objects) != len(EDGE_OBJECTS):
        raise ReviewError("the chart did not render the expected private edge resources")
    names = {"orchestration": gateway, "orchestration-filter": filter_name,
             "drydock-orchestration-tokenreview": f"{stem}-tokenreview"}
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


def build_filter(bindir, scratch, env):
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
    run(["docker", "build", "-f", str(context / "images/orchestration-filter/Dockerfile"),
         "-t", image, str(context)], "build filter image", env=env, timeout=600)
    run([str(bindir / "kind"), "load", "docker-image", image, "--name", "drydock"],
        "load filter image into kind-drydock", env=env, timeout=180)
    return image


def make_tls(kubectl, scratch, stem, env):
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
    run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-config", str(ca_config),
         "-extensions", "ca", "-keyout", str(ca_key), "-out", str(ca)],
        "create local TLS CA", env=env)
    run(["openssl", "req", "-new", "-newkey", "rsa:2048", "-nodes", "-config", str(leaf_config),
         "-keyout", str(leaf_key), "-out", str(csr)], "create localhost TLS request", env=env)
    run(["openssl", "x509", "-req", "-in", str(csr), "-CA", str(ca), "-CAkey", str(ca_key),
         "-set_serial", "1", "-days", "1", "-extfile", str(leaf_config), "-extensions", "leaf", "-out", str(leaf)],
        "sign localhost TLS certificate", env=env)
    ca_key.unlink()
    result = run([*kubectl, "-n", NS, "create", "secret", "tls", f"{stem}-tls", "--cert", str(leaf),
                  "--key", str(leaf_key), "--dry-run=client", "-o", "json"],
                 "prepare temporary TLS Secret", env=env)
    leaf_key.unlink()
    return ca, json.loads(result.stdout)


def ensure_reviewer(helm, kubectl, owned, provider, stem, env):
    overlay = ROOT / "charts/drydock/personas/review.yaml"
    objects = render(helm, kubectl, ["-f", str(overlay)], ["kagent/agents.yaml"], env)
    reviewers = [obj for obj in objects if obj["kind"] == "Agent" and obj["metadata"]["name"] == "review"]
    if len(reviewers) != 1:
        raise ReviewError("the chart did not render exactly one review Agent")
    review = reviewers[0]
    existing = get(kubectl, "agents.api.kagent.dev/review", NS, env, optional=True)
    if provider == "subscription":
        if existing is not None:
            raise ReviewError("subscription review needs the review Agent name to be available")
        from local_review_subscription import prepare

        name = f"{stem}-harness"
        for obj in prepare(ROOT, kubectl, NS, name):
            owned.create(obj)
        review["spec"]["harnessRef"] = {"name": name}
        review["spec"]["egressPolicyRefs"] = [{"name": "claude-subscription"}]
        review["spec"]["template"]["inline"]["modelConfig"] = {"name": name}
    if existing is None:
        owned.create(review)
    elif existing["spec"] != review["spec"]:
        raise ReviewError("the existing review Agent does not match the tool-free chart Agent")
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


def run_review(binary, args, env):
    receipt = str(args.receipt)
    submit = ["submit", "--repo", str(args.repo), "--base", args.base, "--head", args.head,
              "--criteria", str(args.criteria), "--receipt", receipt, "--", *args.paths]
    try:
        run([str(binary), *submit], "submit review", env=env, timeout=90, check=False)
    except ReviewError:
        if not args.receipt.is_file():
            raise
    if not args.receipt.is_file():
        raise ReviewError("review submission did not create a receipt")
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        try:
            result = run([str(binary), "get", "--receipt", receipt], "retrieve original review",
                         env=env, timeout=min(60, max(1, deadline - time.monotonic())), check=False)
        except ReviewError:
            result = None
        saved = json.loads(args.receipt.read_text(encoding="utf-8"))
        if result and result.returncode == 0 and saved.get("state") == "TASK_STATE_COMPLETED" and saved.get("result"):
            run([str(binary), "verify-mcp", "--receipt", receipt], "verify the completed review through MCP",
                env=env, timeout=60)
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


def execute(args, scratch, env):
    kubectl = local_kubectl(args.install_root, args.bin_dir, args.kubeconfig, env)
    policy = get(kubectl, "networkpolicy/kagent-controller", NS, env)["spec"]
    if (policy.get("podSelector") != {"matchLabels": {"app.kubernetes.io/name": "kagent",
                                                      "app.kubernetes.io/component": "controller"}}
            or "Ingress" not in policy.get("policyTypes", [])):
        raise ReviewError("the installed controller ingress policy does not match drydock")
    provider = require_live_opus(kubectl, env) if args.provider == "standard" else "Claude Code subscription"
    nonce = secrets.token_hex(16)
    run_id, stem = f"drydock-acceptance-{nonce}", f"review-{nonce[:16]}"
    gateway, filter_name = f"{stem}-edge", f"{stem}-filter"
    helm = args.bin_dir / "helm"
    binary = scratch / "pr-review"
    run(["go", "-C", str(ROOT), "build", "-o", str(binary), "./cmd/pr-review"],
        "build the native review client", env=env, timeout=180)
    image = build_filter(args.bin_dir, scratch, env)
    owned = OwnedResources(kubectl, run_id, env)
    try:
        ensure_reviewer(helm, kubectl, owned, args.provider, stem, env)
        ca, secret = make_tls(kubectl, scratch, stem, env)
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
            client_env = {**env, "DRYDOCK_GATEWAY_URL": f"https://localhost:{args.port}",
                          "DRYDOCK_GATEWAY_TOKEN": token, "DRYDOCK_GATEWAY_ACCEPTANCE_ID": run_id,
                          "SSL_CERT_FILE": str(ca)}
            saved = run_review(binary, args, client_env)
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
    parser.add_argument("--install-root", type=Path, default=ROOT)
    parser.add_argument("--bin-dir", type=Path)
    parser.add_argument("--kubeconfig", type=Path)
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
    args.bin_dir = (args.bin_dir or args.install_root / ".bin").absolute()
    args.kubeconfig = (args.kubeconfig or args.install_root / ".kube/config").absolute()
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
    env = dict(os.environ)
    for key in ("DRYDOCK_GATEWAY_TOKEN", "DRYDOCK_GATEWAY_URL", "DRYDOCK_GATEWAY_ACCEPTANCE_ID"):
        env.pop(key, None)
    env.update(KIND_EXPERIMENTAL_PROVIDER="docker", KUBECTL_KUBERC="false")
    signal.signal(signal.SIGTERM, interrupt)
    os.umask(0o077)
    try:
        with tempfile.TemporaryDirectory(prefix="drydock-local-review-") as scratch:
            execute(args, Path(scratch), env)
    except (RuntimeError, ValueError, OSError, KeyboardInterrupt) as exc:
        message = str(exc) if isinstance(exc, (ReviewError, RuntimeError)) else "local review interrupted or failed"
        print(f"local-review: {message}", file=sys.stderr)
        if args.receipt.is_file():
            print(f"receipt retained: {args.receipt}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
