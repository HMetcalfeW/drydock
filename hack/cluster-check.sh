#!/bin/bash -p
# Read-only cluster preflight check (make cluster-check).
# Verifies cluster reachability (/readyz), Kubernetes server version (>= KUBERNETES_VERSION),
# Linux node readiness and architecture, required core API groups, and reports the status of
# drydock's namespaces, where the release has a snapshot store whether cluster DNS has the store's line, the
# default StorageClass, the network policy setting and the labelled worker nodes,
# without mutating the cluster or printing credentials. Off kind it also reports a server that passes the
# minimum and is below KUBERNETES_PATCHED_VERSION.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256" "$@"

if [ "$#" -ne 0 ]; then
  log "usage: cluster-check.sh"
  exit 2
fi

KUBECTL="$(trusted_tool kubectl)"
JQ="$(trusted_tool jq)"
use_cluster_kubeconfig

# snapshot_dns: the answer of the "snapshot dns" line. It is a report and never fails the check: a cluster
# without a store needs no line, and one that may not be asked is "unknown".
snapshot_dns() {
  local store answer="$SCRATCH_HOME/coredns-next.json" state
  store="$("$KUBECTL" -n kagent get deployment drydock-snapshots --ignore-not-found -o name 2>/dev/null)" || {
    echo "unknown (cannot look for the snapshot store in kagent)"
    return 0
  }
  [ -n "$store" ] || {
    echo "not needed (no snapshot store)"
    return 0
  }
  if ! read_snapshot_dns "$answer" || ! state="$("$JQ" -r .state "$answer")"; then
    echo "unknown (cannot read ConfigMap kube-system/coredns)"
    return 0
  fi
  case "$state" in
    present) echo "present" ;;
    other) echo "unexpected (another line of kube-system/coredns names $SNAPSHOT_DNS_NAME)" ;;
    *) echo "missing (the .:53 block of kube-system/coredns needs, after ready: $SNAPSHOT_DNS_LINE)" ;;
  esac
}

# default_storage_class: the answer of the "storage class" line, a report like snapshot_dns. The name and the
# provisioner go to a terminal, so they are printed only when they hold no character such a name cannot have.
default_storage_class() {
  local classes answer unknown="unknown (could not list StorageClasses)"
  classes="$("$KUBECTL" get storageclass -o json --request-timeout=10s 2>/dev/null)" || {
    echo "$unknown"
    return 0
  }
  # shellcheck disable=SC2016 # a jq program, not shell expansions
  answer="$(printf '%s' "$classes" | "$JQ" -r '
    def only($outside): type == "string" and length > 0 and (test($outside) | not);
    if (.items | type) != "array" then error("no items") else . end
    | [.items[] | select(.metadata.annotations["storageclass.kubernetes.io/is-default-class"] == "true")]
    | if length == 0 then "none (no StorageClass is marked default; a volume claim with no class stays Pending)"
      elif length > 1 then "several (\(length) StorageClasses are marked default)"
      elif .[0] | (.metadata.name | only("[^a-z0-9.-]")) and (.provisioner | only("[^A-Za-z0-9._/-]"))
      then "default \(.[0].metadata.name) (\(.[0].provisioner))"
      else "default (not shown: its name or provisioner has a character that such a name cannot have)"
      end' 2>/dev/null)" || answer=""
  echo "${answer:-$unknown}"
}

# network_policy: the answer of the "network policy" line, from the first known agent among the DaemonSets of
# kube-system. aws-node is looked for last: most EKS clusters run it, so another agent beside it can enforce the
# policies while aws-node's own setting is off. It reads a setting or a name and does not test that a policy blocks
# traffic.
network_policy() {
  local sets agent setting unknown="unknown (could not list DaemonSets in kube-system)"
  sets="$("$KUBECTL" -n kube-system get daemonsets -o json --request-timeout=10s 2>/dev/null)" || {
    echo "$unknown"
    return 0
  }
  # shellcheck disable=SC2016 # a jq program, not shell expansions
  agent="$(printf '%s' "$sets" | "$JQ" -r '
    if (.items | type) != "array" then error("no items") else . end
    | [.items[].metadata.name] as $names
    | first(("calico-node", "cilium", "kindnet", "aws-node") | select(. as $agent | any($names[]; . == $agent)))
      // "none"' 2>/dev/null)" || agent=""
  case "$agent" in
    aws-node)
      setting="$("$KUBECTL" -n kube-system get configmap amazon-vpc-cni -o json --request-timeout=10s 2>/dev/null |
        "$JQ" -r '.data["enable-network-policy-controller"]' 2>/dev/null)" || setting=""
      case "$setting" in
        true) echo "on (aws-node, by its own setting; not proven)" ;;
        false) echo "off (aws-node runs with network policy disabled)" ;;
        *) echo "unknown (aws-node gives no network policy setting)" ;;
      esac
      ;;
    calico-node | cilium | kindnet) echo "on ($agent; not proven)" ;;
    none) echo "unknown (no known policy agent in kube-system)" ;;
    *) echo "$unknown" ;;
  esac
}

# worker_nodes: the answer of the "worker nodes" line: how many nodes carry the label ate.dev/sandboxClass and how
# many of those are Ready. The label alone does not keep worker pods on those nodes: that takes a nodeSelector for
# it on the WorkerPool.
worker_nodes() {
  local nodes answer unknown="unknown (could not list nodes)"
  nodes="$("$KUBECTL" get nodes -l ate.dev/sandboxClass -o json --request-timeout=10s 2>/dev/null)" || {
    echo "$unknown"
    return 0
  }
  answer="$(printf '%s' "$nodes" | "$JQ" -r '
    if (.items | type) != "array" then error("no items") else .items end
    | if length == 0 then "none (no node carries the label ate.dev/sandboxClass)"
      else "\(length) labelled ate.dev/sandboxClass, \([.[]
        | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length) Ready"
      end' 2>/dev/null)" || answer=""
  echo "${answer:-$unknown}"
}

rc=0
readyz="$("$KUBECTL" get --raw=/readyz 2>/dev/null)" || rc=$?
[ "$rc" -eq 0 ] || die "cluster /readyz check failed (kubectl exited $rc)"
readyz_trimmed="$(printf '%s' "$readyz" | tr -d '[:space:]')"
[ "$readyz_trimmed" = ok ] || die "cluster /readyz returned unexpected status, expected 'ok'"

rc=0
version_json="$("$KUBECTL" version -o json 2>/dev/null)" || rc=$?
[ "$rc" -eq 0 ] || die "failed to query Kubernetes server version (kubectl exited $rc)"
rc=0
nodes_json="$("$KUBECTL" get nodes -o json 2>/dev/null)" || rc=$?
[ "$rc" -eq 0 ] || die "failed to list Kubernetes nodes (kubectl exited $rc)"
rc=0
apis_json="$("$KUBECTL" get --raw=/apis 2>/dev/null)" || rc=$?
[ "$rc" -eq 0 ] || die "failed to query Kubernetes API groups (kubectl exited $rc)"
rc=0
ns_json="$("$KUBECTL" get namespaces -o json 2>/dev/null)" || rc=$?
[ "$rc" -eq 0 ] || die "failed to list Kubernetes namespaces (kubectl exited $rc)"

ver_file="$SCRATCH_HOME/version.json"
nodes_file="$SCRATCH_HOME/nodes.json"
apis_file="$SCRATCH_HOME/apis.json"
ns_file="$SCRATCH_HOME/namespaces.json"
printf '%s\n' "$version_json" >"$ver_file"
printf '%s\n' "$nodes_json" >"$nodes_file"
printf '%s\n' "$apis_json" >"$apis_file"
printf '%s\n' "$ns_json" >"$ns_file"

/usr/bin/python3 -I -B - "${DRYDOCK_PLATFORM:-kind}" "$KUBECONFIG" "$KUBERNETES_VERSION" "$KUBERNETES_PATCHED_VERSION" \
  "$ver_file" "$nodes_file" "$apis_file" "$ns_file" <<'PY'
import json
import re
import sys
import urllib.parse


def fail(msg):
    sys.stderr.write(f"cluster-check.sh: error: {msg}\n")
    sys.exit(1)


def parse_semver(raw, label):
    if not isinstance(raw, str):
        fail(f"invalid {label}: {raw!r}")
    m = re.match(r"^v?([0-9]+)\.([0-9]+)\.([0-9]+)", raw.strip())
    if not m:
        fail(f"cannot parse {label} {raw!r} as major.minor.patch")
    return tuple(int(x) for x in m.groups())


def extract_server_display(kc_path):
    server = ""
    with open(kc_path, "r", encoding="utf-8") as fh:
        for line in fh:
            m = re.match(r"^\s*server:\s*(\S+)\s*$", line)
            if m:
                server = m.group(1)
                break
    if not server:
        fail("projected kubeconfig is missing server URL")
    parsed = urllib.parse.urlsplit(server)
    if parsed.scheme.lower() != "https" or not parsed.hostname:
        fail("projected kubeconfig server is not a valid https URL")
    host = f"[{parsed.hostname}]" if ":" in parsed.hostname else parsed.hostname
    return f"https://{host}:{parsed.port}" if parsed.port is not None else f"https://{host}"


def load_json(path, label):
    try:
        with open(path, "r", encoding="utf-8") as fh:
            return json.load(fh)
    except Exception as exc:
        fail(f"invalid {label} JSON: {exc}")


platform_name, kc_path, min_k8s, patched_k8s, ver_path, nodes_path, apis_path, ns_path = sys.argv[1:9]
server_display = extract_server_display(kc_path)

ver_doc = load_json(ver_path, "server version")
sv = ver_doc.get("serverVersion") if isinstance(ver_doc, dict) else None
if not isinstance(sv, dict):
    fail("kubectl version output is missing serverVersion")
git_ver = sv.get("gitVersion", "")
got_ver = parse_semver(git_ver, "serverVersion.gitVersion")
want_ver = parse_semver(min_k8s, "KUBERNETES_VERSION")
patched_ver = parse_semver(patched_k8s, "KUBERNETES_PATCHED_VERSION")
if got_ver < want_ver:
    fail(f"Kubernetes server version {git_ver} is older than required minimum v{min_k8s}")

nodes_doc = load_json(nodes_path, "nodes")
items = nodes_doc.get("items") if isinstance(nodes_doc, dict) else None
if not isinstance(items, list) or len(items) == 0:
    fail("cluster reports zero nodes")

ready_count = 0
ready_linux_supported = 0
arches = []
for node in items:
    if not isinstance(node, dict):
        continue
    status = node.get("status") or {}
    conds = status.get("conditions") or []
    is_ready = any(
        isinstance(c, dict) and c.get("type") == "Ready" and c.get("status") == "True"
        for c in conds
    )
    info = status.get("nodeInfo") or {}
    os_name = str(info.get("operatingSystem", "")).lower()
    arch = str(info.get("architecture", "")).lower()
    if os_name and arch:
        label = f"{os_name}/{arch}"
        if label not in arches:
            arches.append(label)
    if is_ready:
        ready_count += 1
        if os_name == "linux" and arch in ("arm64", "amd64"):
            ready_linux_supported += 1

if ready_linux_supported == 0:
    fail(
        f"no Ready Linux (arm64/amd64) node found ({ready_count}/{len(items)} ready; platforms: {', '.join(arches) or 'unknown'})"
    )

apis_doc = load_json(apis_path, "API groups")
groups_list = apis_doc.get("groups") if isinstance(apis_doc, dict) else None
if not isinstance(groups_list, list):
    fail("unexpected /apis response (missing groups list)")
available_groups = {
    g.get("name") for g in groups_list if isinstance(g, dict) and isinstance(g.get("name"), str)
}
required_groups = ("apps", "networking.k8s.io", "rbac.authorization.k8s.io", "apiextensions.k8s.io")
missing_groups = [g for g in required_groups if g not in available_groups]
if missing_groups:
    fail(f"cluster is missing required API groups: {', '.join(missing_groups)}")

ns_doc = load_json(ns_path, "namespaces")
ns_items = ns_doc.get("items") if isinstance(ns_doc, dict) else None
if not isinstance(ns_items, list):
    fail("unexpected namespaces response (missing items list)")
present_ns = {
    (n.get("metadata") or {}).get("name")
    for n in ns_items
    if isinstance(n, dict)
}
required_ns = ("kagent", "agentgateway-system", "drydock-inference")
ns_summary = " ".join(f"{name}={'present' if name in present_ns else 'absent'}" for name in required_ns)

print(f"platform: {platform_name}")
print(f"server: {server_display}")
print("readyz: ok")
print(f"kubernetes: {git_ver} (min v{min_k8s})")
# A report, never a failure: a managed platform may not offer the patched release yet. kind runs the tracked node image.
if platform_name != "kind" and got_ver < patched_ver:
    print(
        f"kubernetes patches: {git_ver} is below the patched release v{patched_k8s}; "
        "move to a platform version that includes the fixes when one is available"
    )
print(f"nodes: {ready_count}/{len(items)} ready ({', '.join(arches)})")
print(f"namespaces: {ns_summary}")
PY

printf 'snapshot dns: %s\n' "$(snapshot_dns)"
printf 'storage class: %s\n' "$(default_storage_class)"
printf 'network policy: %s\n' "$(network_policy)"
printf 'worker nodes: %s\n' "$(worker_nodes)"
