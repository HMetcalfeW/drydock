"""Build the isolated reviewer Harness using an existing local subscription setup."""

import hashlib
import ipaddress
import os
from pathlib import Path
import re
import subprocess


SUBSCRIPTION = "claude-subscription"
IMAGE_REPOSITORY = "drydock/claude-review"
API = "api.kagent.dev/v1alpha3"
ORIGIN = "https://api.anthropic.com"
WORKER_POOL = "kagent-default"
SNAPSHOT_LOCATION = "s3://ate-snapshots/kagent/"
PLACEHOLDER = {"name": "CLAUDE_CODE_OAUTH_TOKEN", "value": "kagent-credential-injected"}
DIGEST = r"sha256:[a-f0-9]{64}"

# Read just the stock fields needed here. Compare the environment value in the
# projection so a modified live value does not enter this process's output.
HARNESS_PROJECTION = (
    "{{.spec.workload.image}}\n"
    "{{.spec.substrate.workerPoolRef.name}}\n"
    "{{.spec.substrate.snapshotPolicy.location}}\n"
    '{{range .spec.env}}{{if eq .name "CLAUDE_CODE_OAUTH_TOKEN"}}'
    '{{if eq .value "kagent-credential-injected"}}placeholder{{else}}invalid{{end}}\n'
    "{{end}}{{end}}"
)
REGISTRY_PROJECTION = (
    '{{.State.Running}}\n'
    '{{with index .NetworkSettings.Networks "kind"}}{{.IPAddress}}{{end}}\n'
    '{{range index .NetworkSettings.Ports "5000/tcp"}}{{.HostIp}}:{{.HostPort}}\n{{end}}'
)
EGRESS_PROJECTION = (
    '{{if eq (len .spec.destinations) 1}}{{with index .spec.destinations 0}}'
    '{{if eq .origin "https://api.anthropic.com"}}{{with .authentication}}'
    '{{if and (eq .header "Authorization") (eq .prefix "Bearer ")}}'
    '{{with .secretKeyRef}}{{if and (eq .name "claude-oauth-token") (eq .key "token")}}stock'
    '{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}'
)


def _run(command: list[str], operation: str, env: dict, timeout: int = 30) -> str:
    # env is the runner's explicit environment (local-review-kind.py prepare_host), never os.environ.
    try:
        result = subprocess.run(
            command, text=True, stdin=subprocess.DEVNULL, capture_output=True, timeout=timeout, check=True, env=env
        )
    except (OSError, subprocess.SubprocessError):
        raise RuntimeError(f"{operation} failed") from None
    return result.stdout.strip()


def _registry(env: dict, docker: str) -> tuple[str, str]:
    # The runner points docker at a local socket it chose (DOCKER_HOST) with a scratch configuration, so no
    # context or config.json of the caller's is read.
    if not env.get("DOCKER_HOST", "").startswith("unix:///"):
        raise RuntimeError("review requires a local Docker socket")
    inspect = _run(
        [docker, "inspect", "--type=container", "--format", REGISTRY_PROJECTION, "drydock-registry"],
        "inspect local subscription registry", env,
    )
    fields = inspect.splitlines()
    binding = re.fullmatch(r"127\.0\.0\.1:([0-9]{1,5})", fields[2]) if len(fields) == 3 else None
    if fields[:1] != ["true"] or not binding or not 0 < int(binding[1]) <= 65535:
        raise RuntimeError("subscription registry must be running with just a loopback binding")
    try:
        ip = ipaddress.IPv4Address(fields[1])
    except ipaddress.AddressValueError:
        raise RuntimeError("subscription registry needs an IPv4 address on the kind network") from None
    return f"{ip}:5000", binding[0]


def prepare(repo_root: Path, kubectl: list[str], namespace: str, name: str, *, env: dict,
            docker) -> tuple[dict, dict]:
    """Return the reviewer Harness and Opus ModelConfig for the caller to create.

    env is the explicit environment every command runs with and docker the absolute path of the docker
    CLI, both from the runner."""
    if namespace != "kagent" or not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,61}[a-z0-9]", name):
        raise RuntimeError("review requires a dedicated name in namespace kagent")
    if name == SUBSCRIPTION:
        raise RuntimeError("review requires a dedicated Harness name")
    if not docker or not os.path.isabs(str(docker)):
        raise RuntimeError("review requires the docker CLI by its absolute path")
    docker = str(docker)
    get = [*kubectl, "-n", namespace, "get"]
    stock = _run(
        [*get, "harnesses.api.kagent.dev", SUBSCRIPTION, "-o", "go-template=" + HARNESS_PROJECTION],
        "read installed subscription Harness", env,
    ).splitlines()
    if len(stock) != 4 or stock[1:] != [WORKER_POOL, SNAPSHOT_LOCATION, "placeholder"]:
        raise RuntimeError("installed subscription Harness does not match the stock configuration")
    egress = _run(
        [*get, "egresspolicies.api.kagent.dev", SUBSCRIPTION, "-o", "go-template=" + EGRESS_PROJECTION],
        "read installed subscription EgressPolicy", env,
    )
    if egress != "stock":
        raise RuntimeError("installed subscription EgressPolicy does not match the stock authentication route")
    registry, loopback = _registry(env, docker)
    if not re.fullmatch(re.escape(f"{registry}/drydock/claude-subscription@") + DIGEST, stock[0]):
        raise RuntimeError("subscription Harness must use the running local kind registry")

    context = repo_root / "images" / "claude-review"
    fingerprint = hashlib.sha256()
    try:
        for filename in ("Dockerfile", "claude-wrapper.sh"):
            fingerprint.update(hashlib.sha256((context / filename).read_bytes()).digest())
    except OSError:
        raise RuntimeError("could not read subscription review image sources") from None
    target = f"{loopback}/{IMAGE_REPOSITORY}:{fingerprint.hexdigest()}"
    _run(
        [
            docker, "build", "--provenance=false", "--sbom=false", "-q",
            "-t", target, str(context),
        ],
        "build subscription review image", env,
        timeout=300,
    )
    pushed = _run([docker, "push", target], "publish subscription review image", env, timeout=300)
    match = re.search(rf"\bdigest: ({DIGEST})\b", pushed)
    if not match:
        raise RuntimeError("could not read the published review image digest")

    metadata = {"name": name, "namespace": namespace}
    harness = {
        "apiVersion": API,
        "kind": "Harness",
        "metadata": metadata,
        "spec": {
            "claude": {},
            "workload": {"image": f"{registry}/{IMAGE_REPOSITORY}@{match[1]}"},
            "env": [PLACEHOLDER.copy()],
            "substrate": {
                "workerPoolRef": {"name": WORKER_POOL},
                "snapshotPolicy": {"location": SNAPSHOT_LOCATION},
            },
        },
    }
    model = {
        "apiVersion": API,
        "kind": "ModelConfig",
        "metadata": metadata.copy(),
        "spec": {"provider": "Anthropic", "model": "claude-opus-5-5", "actorJwt": {"audiences": [ORIGIN]}},
    }
    return harness, model
