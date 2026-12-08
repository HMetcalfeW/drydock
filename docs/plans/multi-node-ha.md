# Multi-node, highly available drydock on one LAN cluster

Status: design, not built. Written 2026-12-08 by the architect for review. Nothing in this plan
exists yet; where it names a script, a value, a target or a check, that is a proposal.

Read with: `AGENTS.md`,
`docs/architecture.md`, `docs/m1.md` and `docs/plans/m2-design.md` (the approved M2 design, whose
conventions this plan follows). Every package follows AGENTS.md: no AI attribution, no secrets,
nothing temporary in the tree.

Decision markers: `Hunter decided` (a stated requirement), `architect decided: <why>`, and
`needs Hunter` (section 10). Claim status: **Confirmed** (source read or seen live),
**Refuted**, **Plausible** (not verifiable without changing a cluster; each has a numbered check
V# in section 6).

Sources. Upstream source is cited as `<repo>@<tag>:path:line`: `substrate@v1.0.1`, `kagent@v1.0.1`,
`agentgateway@v1.8.1`, read from clones of those tags; nothing was built or run from them.
drydock sources are cited as `main:path:line` (the `main` this branch is based on, merge
`8f2b4b8`) or `e81b983:path:line` (the unmerged orchestration work on `feat/ticket-triage`, which
contains PR #14's commits `591ad38` and `30104c0`). "Live" means read-only `kubectl get` and
`describe` against the M1 kind cluster on 2026-12-08 (kagent 1.0.1, Substrate 1.0.1, Kubernetes
1.37.0, arm64). Kubernetes and distribution behaviour that is not in these sources is marked
Plausible and has a V-check.

## 1. Goal

Hunter decided: drydock runs on one Kubernetes cluster built from three machines that each contribute a Linux VM
as a node, on a private LAN, with:

- no single point of failure for state: losing any one node loses no committed state (sessions,
  task history, snapshots, cluster objects);
- a graceful drain of the part-time node: running tasks finish, idle sessions move, and nothing is
  lost when that node leaves;
- an orchestrator (Claude Code) on another machine on the LAN that reaches the existing
  orchestration gateway over HTTPS with a short-lived, caller-specific bearer, without holding
  cluster-admin credentials;
- a Kubernetes-native install: the same installer and chart run on any conformant cluster that
  passes a published, machine-checked list of requirements, not only on kind.

Reference topology (synthetic; no hostnames or addresses enter the tree):

| Node | Architecture | Memory | Availability | Disk | Role in this design |
|---|---|---|---|---|---|
| A | arm64 | 16 GB | always on | small (256 GB host) | control-plane server and datastore voter; storage replica; small worker pool |
| B | arm64 | 24 GB | part-time (the owner's development laptop) | as configured | agent only, tainted for sandboxes; worker pool; holds no state |
| C | amd64 | 64 GB | always on | large | control-plane server and datastore voter; storage replica; large worker pool |

The figures are the host machines'. VM sizes are the operator's choice; worker capacity is set per
node from the VM size (section 5.5).

**The "Kubernetes-native" requirement, sharpened (architect decided, confirm in NH5):** drydock
installs onto any cluster that passes `make cluster-check` (section 5.3) with the same kagent
installer, gateway charts and drydock chart it uses on kind; creating that cluster (distribution,
CNI, storage, load balancer) is the operator's and is a swap point. kind stays the CI and laptop
path. It does not mean drydock must become an operator with its own CRDs; that is a separate
decision (NH4).

## 2. Non-goals

- Multi-cluster, federation, or cross-cluster failover (M4 or later in `docs/plans/m2-design.md`
  section 11).
- Multi-tenancy: several owners or teams sharing the cluster (M4).
- Local model inference on the nodes. Inference stays behind the inference gateway to the
  configured providers.
- Any cloud deployment or cloud storage. Everything here is on the LAN.
- An external, separately operated database (M3 in `docs/plans/m2-design.md` section 9). This plan
  keeps the installer's bundled PostgreSQL and makes its volume survive a node loss (D4).
- Automatic control-plane failover with two always-on machines. It is not achievable (Q4); a third
  always-on voter is NH2.
- Live migration of a running turn from one node to another. Substrate does not move running
  actors (Q2); the drain waits for turns to finish.
- Exposure beyond the LAN (internet ingress, enterprise identity providers). The orchestration
  plan's "enterprise ingress" stays out of scope (`e81b983:docs/plans/agentgateway-orchestration.md:18`).
- Building the M2 CLI. This plan works on the `make` path; M2 absorbs it (section 3).
- VM provisioning automation for the hosts (UTM, Hyper-V and the like). The plan states host
  requirements and a runbook; it does not script the hypervisors.

## 3. Placement, dependencies and milestones

| Milestone in `m2-design.md` | What it holds | Relation to this plan |
|---|---|---|
| Prerequisites before M2 wave 1 | controller auth, chart, subscription, Bedrock | This plan proposes a new prerequisite track, "HA", after PR #14 (NH5) |
| M2 core | Go CLI, `cluster.type: existing`, `doctor`, gateway `ClusterIP` (Q5), k3d portability (m2-design V12) | HA-WP1 pulls the inference-gateway `ClusterIP` fix forward; HA-WP2's `cluster-check` is the shell precursor that `drydock doctor` absorbs; HA-WP4's drain script becomes a CLI command |
| M3 | external database, controller reconsidered | Not pulled forward: replicated storage under the bundled database (D4) instead; a drain controller is NH4 |
| M4 and later | multi-cluster, multi-tenant | Non-goal |

Dependencies:

1. **PR #14 (orchestration gateway) merges to `main`.** HA-WP3 extends its templates
   (`e81b983:charts/drydock/templates/orchestration/`), its NetworkPolicy and its security tests;
   HA-WP1 needs the `AgentgatewayParameters` schema it adds (`e81b983:hack/crd-schemas.sh:17`).
   Every package except HA-WP5 starts only after it merges.
2. **M2 wave 1 has not started.** M2's WP4 owns `charts/**`; this track edits the chart in three
   sequential packages and must land first, or be re-cut into M2 (NH5).

## 4. Answers from source

### Q1. Does a snapshot taken on arm64 restore on amd64?

**MEMORY snapshots are bound to the architecture. Confirmed.** A snapshot is stamped with its
worker's compatibility attributes, which include `architecture` (the worker's `GOARCH`) and the
sandbox bundle hash (`substrate@v1.0.1:cmd/atelet/worker_sandbox_versions.go:306-307`,
`internal/hardware/hardware.go:29-41`). A worker can restore it only if every attribute matches,
with CPU features as a subset (`internal/hardware/hardware.go:122-173`;
`api/ateapi/v1/ateapi.proto:2540-2549`). The architecture doc says MEMORY state "is also tied to the
`sandboxRuntime` version it was captured under" (`docs/concepts/architecture.md:543`).

**kagent never takes or restores MEMORY snapshots. Confirmed.** Every ActorTemplate kagent creates
prefers `SNAPSHOT_FIDELITY_VOLUMES` with golden snapshots enabled
(`kagent@v1.0.1:go/core/internal/substrate/actor_template.go:128-133`), its quiesce path rejects any
other fidelity (`go/core/internal/service/session/workflow.go:84-87`), and the design says so:
"Suspension requires a durable VOLUMES snapshot; ROOTFS and MEMORY snapshots are rejected"
(`docs/architecture/runtime-and-lifecycle.md:359-361`).

**A VOLUMES resume carries no architecture constraint in the scheduler. Confirmed.**
`requiredSnapshotRuntime` returns nil unless the snapshot is MEMORY
(`substrate@v1.0.1:cmd/ateapi/internal/controlapi/workflow_resume.go:605-613`), so the scheduling
constraints for a kagent actor are only the sandbox class, the worker selector and a pinned node
(`workflow_resume.go:567-586`; `cmd/ateapi/internal/scheduling/scheduling.go:227-261`). A VOLUMES
restore boots new processes from the template image (`docs/reference/api-guide.md:693-697`), and the
image is pulled for the worker's own platform (`internal/imagecache/imagecache.go:263`).

**That a VOLUMES bundle written on arm64 restores on amd64 is Plausible, V1.** The bundle is the
`/data` DurableDir written by `runsc fscheckpoint` (`docs/concepts/architecture.md:345`); nothing in
the source marks it architecture-specific, and the kagent Go ADK keeps its session store in SQLite
under `/data` (`kagent@v1.0.1:docs/architecture/runtime-and-lifecycle.md:370-376`), whose file
format is portable. Every image must also exist for both platforms (V2).

**Design consequence.** One set of worker pools spans both architectures and every agent may run
on any node (D6). If V1 or V2 fails, the fallback is per-architecture Harnesses: two pool sets
(`drydock-arm64` on A and B, `drydock-amd64` on C), each with its own Harness, and every Agent pinned
to one of them. Its cost: an agent's capacity is limited to its architecture's nodes (arm64 agents
lose C's 64 GB), and a session never moves between architectures.

### Q2. What happens to running actors when a worker pod is evicted or its node drained or lost?

**Substrate does not suspend them. Confirmed.** On `SIGTERM` the worker stops taking actors and
signals each actor's main process; the actor has 30 minutes to be suspended by "whatever drives the
actor"; "Substrate does not suspend the actor for you"; an actor still running is killed and becomes
`ACTOR_STATE_CRASHED`, losing everything since its last snapshot
(`substrate@v1.0.1:docs/reference/api-guide.md:699-719`; `docs/guides/upgrade.md:181`). The worker
pod's grace period is hard-coded at 3600 s (`cmd/atecontroller/internal/controllers/workerpool_apply.go:41-43`;
live: worker pod `terminationGracePeriodSeconds: 3600`). The worker is marked `DRAINING` as soon as
its pod has a deletion timestamp (`cmd/atecontroller/internal/workersync/syncer.go:276-282`), and a
resume that finds its assigned worker `DRAINING` crashes the actor (`workflow_resume.go:340-356`).

**kagent's runtimes do not honour that contract. Confirmed for the kagent (Go ADK) runtime;
Plausible for the claude harness, V6.** The Go ADK server shuts down on `SIGTERM` with a 5 s default
timeout (`kagent@v1.0.1:go/adk/pkg/a2a/server/server.go:257-290`, `go/adk/pkg/app/app.go:27`; the
runtime's entry point sets `ShutdownTimeout: 5 * time.Second` explicitly, `go/adk/cmd/main.go:218`), so
the process exits, and "a process that has exited cannot be suspended"
(`substrate@v1.0.1:docs/reference/api-guide.md:715`).

**Idle sessions are safe. Confirmed.** After each turn kagent suspends the actor itself
("automatic quiescence") with synchronous durability, so the VOLUMES snapshot is uploaded before the
suspend returns (`kagent@v1.0.1:docs/architecture/runtime-and-lifecycle.md:184-210, 243-249`;
`go/core/internal/substrate/client.go:216-224`). A suspended actor stays pinned to its node for the
detach delay, but when that node's workers cannot take it, the resume detaches it and schedules it
elsewhere; when the node's atelet is unreachable it still detaches if the snapshot is durable, which
kagent's are (`substrate@v1.0.1:cmd/ateapi/internal/controlapi/workflow_resume.go:96-114`,
`workflow_resume_detach.go:37-87`).

**Recovery from a crash is manual. Confirmed.** `RevertSession` returns a crashed session to its
last durable snapshot, fails the interrupted turn, and "nothing retries it in the background"
(`kagent@v1.0.1:docs/lifecycle-retries.md:42-57`).

**What drydock needs, and where it lives.** A drain that waits for running turns to finish while no
new actor lands on the leaving node. Kubernetes `cordon` does not do that: Substrate places actors
on registered `ACTIVE` workers and ignores node schedulability (`scheduling.go:227-261`). Substrate
has a usable lever: a worker's labels follow its WorkerPool's metadata labels on every pool update
(`cmd/atecontroller/internal/workersync/syncer.go:161-163, 332, 366-368`), placement requires those
labels to match the template's selector (`scheduling.go:256-260`), and pool metadata labels are not
part of the worker pod template, so changing them does not roll the workers
(`cmd/atecontroller/internal/controllers/workerpool_apply.go:111-121`). Removing the placement labels
from the leaving node's pool is therefore a Substrate-level cordon (D7; live behaviour V5). The
drain is a script now (`hack/node.sh`, HA-WP4) and a CLI command in M2.

**Revisiting "no drydock controller" (m2-design Q4). architect decided: still no controller in this
plan.** The Kubernetes-native requirement is met by installing onto conformant clusters; it does not
need a reconciler. What a controller would add here is reacting to a plain `kubectl drain` issued by
someone, or something (a distribution's upgrade controller), that does not know about drydock. The
better fix for that is upstream: kagent runtimes that keep serving after `SIGTERM` until the turn
ends, so kagent's own quiescence suspends them within Substrate's 30 minutes. The question is NH4.

### Q3. How does Substrate place actors, and does it see sandbox load?

**Placement. Confirmed.** For each resume, `ate-api-server` filters workers that are registered,
`ACTIVE`, of the snapshot's sandbox class, on a pinned node if any, runtime-compatible, and whose
labels match the template and actor selectors; it then samples two at random and takes the less
loaded, where load is the higher of actor-slot use and CPU or memory use against the worker's
reported capacity (`substrate@v1.0.1:cmd/ateapi/internal/scheduling/scheduling.go:119-199, 235-261`).
kagent's selector is the two labels `kagent.dev/worker-pool-name` and
`kagent.dev/worker-pool-namespace`, set to the Harness's pool
(`kagent@v1.0.1:go/core/internal/substrate/actor_template.go:28-29, 221-229`); kagent's own comment
notes that Substrate matches these labels "across the entire fleet".

**Capacity comes from the worker container's limits. Confirmed.** The worker reads `limits.cpu` and
`limits.memory` through the downward API at start (`cmd/atecontroller/internal/controllers/workerpool_apply.go:213-223`;
`internal/ateworker/register/register.go:91-121`), and each actor books its declared limits (kagent
default 1 CPU, 1 GiB) plus runtime overhead (`scheduling.go:275-293`).

**Substrate's guide is stale on limitless workers. Confirmed.** The guide says a worker with no
CPU or memory limit reports zero, which the scheduler treats as unconstrained
(`docs/reference/api-guide.md:95`). The v1.0.1 code says the opposite: a missing limit is reported as
zero, "which the control plane reads as none" (`internal/ateworker/register/register.go:93-96`), a
zero in a worker's capacity is a dimension "it cannot supply at all"
(`internal/resources/compute.go:24-25`), and `checkRoom` skips the resource test only for an actor
that wants nothing, otherwise requiring `Covers(Free(capacity, used), want)`
(`cmd/ateapi/internal/scheduling/scheduling.go:321-339`). kagent actors declare nonzero limits, yet
today's limitless kind worker accepts them, so it must be reporting what the Kubernetes downward API
substitutes for an unset limit: the node's allocatable CPU and memory. V3 confirms this read-only.
Either way the number is the whole node, not the worker's share of it.

**The Kubernetes scheduler sees nothing of the sandboxes. Confirmed live.** The only worker pod is
`qosClass: BestEffort` with empty resources (live), so it requests nothing, the
scheduler packs other pods onto its node regardless of how many actors run there, and under memory
pressure the kubelet evicts BestEffort pods first, which crashes every actor in it. With one pool
of one replica on one kind node this did not matter. On three nodes it does: D6 gives every worker
explicit requests and limits sized to its node.

### Q4. High availability for each stateful piece

**Cluster datastore.** etcd needs a majority of voters. Two always-on hosts can give durability
but not availability:

| Voters | Survives loss of | Note |
|---|---|---|
| C only | nothing | Control plane down when C is down; state only in C's snapshots |
| A and C | nothing automatically; no committed write is lost | Raft commits need both voters, so the survivor holds every committed write; a returning voter heals the cluster; only a voter gone for good needs a manual single-member reset (V8, D3) |
| A, B and C | one node while B is up; nothing while B is off | B is off part of the time; with B off, availability is worse than one voter on C, and a sleeping voter flaps |
| A, C and a third always-on voter | any one node | Automatic failover; needs a third always-on device (NH2) |

architect decided: servers (voters) on A and C; B is an agent. Reason: it is the smallest topology
with no single point of failure for state, and B can never hurt quorum. The Plausible part is the
distribution's reset procedure, V8.

**PostgreSQL. Confirmed.** kagent and Substrate share one database, the installer's bundled
PostgreSQL: a single-replica Deployment with strategy `Recreate` on a 500Mi RWO claim with no class
(`kagent@v1.0.1:go/core/pkg/install/bundled_postgres.yaml:50-72`; `helm/README.md:195-202`; live:
`kagent/kagent-postgresql`, 1 replica, `Recreate`). An external database is supported with
`kagent install --skip-database-setup` and connection Secrets for both charts (`helm/README.md:186,
234-280`); m2-design places it in M3.

**Snapshot object store. Confirmed.** RustFS is a single-replica Deployment on a 1Gi RWO claim
(`substrate@v1.0.1:charts/substrate/templates/rustfs.yaml:55-62`, `charts/substrate/values.yaml:47-52`;
live: `RollingUpdate` strategy). External S3-compatible storage is supported with
`rustfs.enabled=false`, `ateApi.snapshotLocation` and object-store plugin settings
(`charts/substrate/values.yaml:70-72, 102-121`). kagent's golden snapshots are tags with their own
copy in object storage (`docs/reference/api-guide.md:674-684`), and kagent's session snapshots are
uploaded before suspend returns (Q2), so object storage holds all actor state that outlives a turn.

**Replicated storage versus replicated services.** Both remove the single point of failure:

| | Replicated storage (block replicas under the existing pods) | Replicated services (database and object store that replicate themselves) |
|---|---|---|
| Example | Longhorn, two replicas on A and C, as the default StorageClass | CloudNativePG with two instances; a replicated S3 store such as Garage |
| Installer change | none: bundled PostgreSQL and RustFS keep their claims | `--skip-database-setup`, connection Secrets, `rustfs.enabled=false`, S3 settings |
| Failover | pod rescheduled and volume re-attached on the survivor: minutes (V9) | database switchover in seconds; object store keeps serving |
| New components | one (storage system, node prerequisites such as iSCSI) | two operators or services, each with its own upgrade path |
| Milestone | fits now | pulls M3's external database forward |

architect decided, pending NH3: replicated storage. Reason: smallest change that meets "no single
point of failure with state", keeps the installer path that CI tests, and leaves M3's external
database as the upgrade path. The storage system is a cluster requirement (section 5.3), not a
drydock component.

**Single-replica controllers. Confirmed unless marked.**

| Component | Replicas today | Can it run more? | Plan |
|---|---|---|---|
| kagent-controller | 1 (`kagent@v1.0.1:helm/kagent/values.yaml:251`) | Yes: leader election is on by default (`go/core/pkg/config/defaults.go:41`); session quiescence runs on every replica, coordinated by PostgreSQL claims (`go/core/internal/service/session/quiescence.go:19`; `docs/architecture/runtime-and-lifecycle.md:203-205`) | 2 replicas, spread, PDB `maxUnavailable: 1` through kagent values (V10) |
| ate-api-server, ate-idp-server | 2 (`charts/substrate/templates/ate-api-server.yaml:68`, `ate-idp-server.yaml:30`) | Already; workflow writers hold leases (`workflow_resume.go:367-370`) | keep |
| ate-controller | 1, hard-coded (`charts/substrate/templates/ate-controller.yaml:74`) | Not from values; no leader election found under `cmd/atecontroller` (Plausible) | reschedule; upstream ask |
| atenet-router, atenet-egress | 1, hard-coded (`atenet-router.yaml:176`, `atenet-egress.yaml:127`) | Not from values | reschedule; while down, actor ingress or egress stops; upstream ask |
| k8s-credential-provider, podcertificate-controller | 1 (`k8s-credential-provider.yaml:58`; live) | Not from values | reschedule |
| agentgateway controller | 1 (live) | Plausible from its chart | reschedule |
| inference-gateway and orchestration data planes, orchestration-filter | 1 (live; `e81b983:charts/drydock/templates/orchestration/filter.yaml:59-60`) | Yes: drydock owns them; `AgentgatewayParameters` has Deployment and PDB overlays (`agentgateway@v1.8.1:controller/api/v1alpha1/agentgateway/agentgateway_parameters_types.go:360-395`) | 2 replicas, spread across A and C |
| kagent-postgresql, rustfs | 1 | Not without the external path | replicated volume (D4) |

Rescheduling after a node loss takes the node-monitor grace period plus the default 300 s
unreachable toleration (Plausible from Kubernetes defaults). D5 lowers the cluster-wide default
tolerations so single replicas move in about a minute (V9 measures).

### Q5. Requirements a cluster must meet, and how each is checked

The full table is section 5.3. Each row is checked by `make cluster-check` (HA-WP2) on any cluster,
with the RKE2 and k3s specifics alongside. From source: Kubernetes 1.37 serves the PodCertificate
and ClusterTrustBundle APIs as `certificates.k8s.io/v1` (`docs/plans/m2-design.md` Q3, live
`api-resources`); drydock's own chart addresses its Services as `*.svc.cluster.local`
(`main:charts/drydock/templates/_helpers.tpl:5`, `main:charts/drydock/templates/inference/models.yaml:27`),
and kagent's installer reads the API server's OIDC discovery and special-cases an issuer ending in
`.cluster.local` (`kagent@v1.0.1:go/core/pkg/install/substrate_init.go:385-406`, line 387). The
`cluster.local` in `spiffe://cluster.local/...` (`kagent@v1.0.1:go/core/pkg/install/plan.go:239`) and
Substrate's `AteletTrustDomain` (`substrate@v1.0.1:internal/installdefaults/installdefaults.go:41-48`)
is the SPIFFE trust domain of pod certificates, a constant that does not depend on the cluster's DNS
domain; worker and atelet pods need Pod Security level
`privileged` (m2-design section 9), and the installer sets no Pod Security labels (live: neither
`kagent` nor `ate-system` carries a `pod-security.kubernetes.io/*` label). Distribution behaviour
is V11, V13 and V14.

### Q6. The inference gateway must not get a LAN address

**Confirmed gap.** The inference Gateway has no `infrastructure.parametersRef`
(`main:charts/drydock/templates/inference/gateway.yaml:5-23`), so agentgateway creates a
`LoadBalancer` Service (`main:docs/m1.md:30`: type `LoadBalancer`, `8080:31900/TCP`). On a cluster
with a service load balancer it would receive a LAN address, and on any multi-node cluster its
NodePort listens on every node. The fix is the one m2-design Q5 specified and the orchestration
gateway already uses: an `AgentgatewayParameters` with `service.spec.type: ClusterIP`, referenced by
the Gateway (`e81b983:charts/drydock/templates/orchestration/gateway.yaml:9-17, 39-44`). D1 and
HA-WP1, failing tests first.

### Q7. LAN exposure of the orchestration gateway

**In PR #14 (e81b983), private by design. Confirmed.** The orchestration Service is `ClusterIP`
(`e81b983:charts/drydock/templates/orchestration/gateway.yaml:15-17`), its pods admit no ingress
(`e81b983:charts/drydock/templates/orchestration/networkpolicy-gateway.yaml:10-15`), and callers reach
it only through `kubectl port-forward` (`e81b983:hack/orchestration-kind.sh:143`). The chart's
invariant rejects any `ipBlock` in any NetworkPolicy (`e81b983:charts/charts_test.go:734-743`), and
AGENTS.md requires a failing test in `test/e2e/security_test.go` before any NetworkPolicy is widened
(`e81b983:AGENTS.md:75-76`). Caller tokens are minted with `kubectl create token` by whoever holds
that right (`e81b983:hack/orchestration-kind.sh:213-214`), and AGENTS.md keeps token minting with
operators (`e81b983:AGENTS.md:77-80`).

**Design (D8, D9).** An opt-in LAN exposure: a `LoadBalancer` Service on a fixed LAN address with
`externalTrafficPolicy: Local`, a NetworkPolicy that admits TCP 443 only from configured LAN CIDRs,
TLS from a private CA for an exact private hostname, and operator-minted, caller-specific tokens of
bounded lifetime. The filter's TokenReview and allow-lists (`e81b983:docs/architecture.md:182-190`)
are unchanged. NetworkPolicy semantics for external sources differ by CNI and kube-proxy mode: V12.

### Q8. amd64 has never run the e2e

**Confirmed** (`main:docs/architecture.md:205`; CI runs only on `ubuntu-24.04-arm`,
`main:.github/workflows/ci.yml:18, 49`). The plan proves amd64 in three steps: the existing e2e on an
x64 runner in CI (HA-WP6, V20); the multi-node kind e2e on x64 (HA-WP4); and, by hand on the LAN
cluster, a task on C's workers and a session that moves between A and C (V1, V11). m2-design's k3d
job (m2-design V12) remains M2's second-distribution check.

### Q9. Nodes that are VMs on macOS and Windows hosts

Answered in section 5.8 and the risks: bridged addressing with reserved leases, wired links for
the voters, clock discipline in every guest, VM start at host boot, host sleep disabled on A and C,
and the drain before B's host sleeps. The behaviour after a host sleep is V15.

## 5. Design

### 5.1 Shape

```
LAN (example 192.0.2.0/24)
  orchestrator host ---- HTTPS drydock.example.org:443 (private CA) + caller bearer (operator-minted)
        |
        v  VIP 192.0.2.10 (Service type LoadBalancer, externalTrafficPolicy Local)
=================================== one Kubernetes cluster ===================================
 node A (arm64, server)          node C (amd64, server)           node B (arm64, agent, part-time)
  etcd voter                      etcd voter                       taint ate.dev/sandboxClass=gvisor:NoSchedule
  storage replica                 storage replica                  no state, no system pods
  WorkerPool drydock-a            WorkerPool drydock (C)           WorkerPool drydock-b
  system pods (spread)            system pods (spread)             atelet + workers only
 kagent: controller x2 | orchestration gateway x2 -> filter x2 (TokenReview) -> controller
 ate-system: api-server x2, controller x1, router x1, egress x1, RustFS x1 (replicated volume)
 kagent-postgresql x1 (replicated volume)
 drydock-inference: inference-gateway x2, ClusterIP only, no NodePort, no LAN address
```

### 5.2 Decisions

**D1. The inference gateway is cluster-only, first (architect decided).** An
`AgentgatewayParameters` named `inference-gateway` with `service.spec.type: ClusterIP`, referenced by
`Gateway.spec.infrastructure.parametersRef`; the same object later carries the Deployment and PDB
overlays of D5. A chart invariant fails if any rendered Gateway lacks such a reference or any Service
overlay names another type, except the orchestration gateway under D8. Reason: it is a security gap
on every multi-node cluster, it is independent of the rest, and m2-design already decided the fix.

**D2. The distribution is a swap point (architect decided; the choice is NH1).** drydock states
requirements and checks them (5.3); it does not create non-kind clusters. Recommendation: RKE2
v1.37 (releases exist; arm64 and x86_64 are listed), with embedded etcd, Canal (which enforces
NetworkPolicy), and its CIS profile. Mixed architectures in one RKE2 cluster are not documented
either way: V11. k3s via k3d stays the CI second distribution (m2-design V12).

**D3. Control plane: two voters, A and C; B is an agent (architect decided; a third voter is NH2).**
The API endpoint is a fixed registration address, a VIP on A or C (kube-vip in ARP mode, which also
serves D8's Service address; architect decided: one component for both, swap point). The runbook
documents and V8 drills the single-member reset after losing a voter for good. A reboot or a
temporary outage of A or C heals itself when the node returns, so the reset is only for a peer
confirmed gone for good (its disk lost, or the operator has decided it will not return and will
rejoin it as a fresh member); resetting while the peer may come back risks two diverged copies of
the cluster state. A forced new cluster can also apply entries the survivor had appended but not
committed: no committed write is lost, but a write whose client saw a failure may appear. etcd snapshots stay at the
distribution's default schedule on each server.

**D4. State survives a node loss through replicated volumes (architect decided; NH3).** The
cluster's default StorageClass must keep at least two synchronous replicas on different always-on
nodes. Recommendation: Longhorn with `numberOfReplicas: 2`, replicas allowed only on A and C. The
bundled PostgreSQL and RustFS keep their claims unchanged; `rustfs.storageSize` rises from 1Gi to a
measured size (V21) through `install/values/substrate.yaml`. Known issue to verify: RustFS uses
`RollingUpdate` with an RWO volume, which can stall a rollout across nodes (V9).

**D5. No drydock-owned single replica on the LAN cluster; upstream single replicas reschedule fast
(architect decided).** drydock-owned stateless pods take their replica count from one closed value,
`availability.replicas` (1 or 2, default 1), with a hostname topology spread and a PDB
`maxUnavailable: 1` when it is 2: the inference gateway and orchestration gateway (Deployment and PDB
overlays) and the orchestration filter. The LAN cluster's private values set 2; kind keeps 1,
because a second gateway data plane alone requests 100m CPU (`main:docs/m1.md:71-73`) and the
2-vCPU runner has about 325m to spare (`main:docs/m1.md:54-56`). A sizing value, not a feature
switch. kagent-controller runs two replicas through `install/values/kagent.yaml`
(`controller.replicas`, `controller.pdb`, `controller.topologySpreadConstraints`;
`kagent@v1.0.1:helm/kagent/values.yaml:251-298`), on kind too, since those values are shared and the
cost is 25m CPU and 128Mi. On the cluster side the requirements ask for a
default not-ready and unreachable toleration of 30 s on the API server (on RKE2,
`kube-apiserver-arg`), so upstream single replicas move in about a minute. On kind none of this
changes placement (one node).

**D6. Per-node worker pools with honest capacity (architect decided).** The drydock chart renders
one WorkerPool per worker node, named `drydock` (exactly one pool must have that name) and
`drydock-<suffix>`, each with:

- metadata labels `kagent.dev/worker-pool-name: drydock` and `kagent.dev/worker-pool-namespace: kagent`
  on every pool, so the one Harness `drydock` (workerPoolRef `drydock`, which kagent requires to
  exist, `kagent@v1.0.1:go/core/internal/controller/reconciler.go:170-178`) selects workers in all
  of them (V4);
- `template.nodeSelector` on a drydock node label, so each pool lives on its node;
- `template.resources` with explicit requests and limits per node (requests equal to limits on the
  LAN cluster, small requests on kind), so the Kubernetes scheduler reserves room and Substrate's
  capacity is the node's share;
- workers tolerate the `ate.dev/sandboxClass` taint automatically
  (`substrate@v1.0.1:cmd/atecontroller/internal/controllers/workerpool_apply.go:536-545`), and so does
  atelet (`charts/substrate/templates/atelet.yaml:144-147`).

The drydock Harness and Agents replace `kagent-default` in the chart; `substrateWorkerPool.replicas`
becomes 0 in `install/values/kagent.yaml`, so kagent's own pool runs no worker. On kind the default
values give one pool, `drydock`, with no node selector and one replica, so kind behaves as today.
Per-node values (node labels, sizes) live in the private values file
(`$DRYDOCK_VALUES`, outside the repository), as the Bedrock values do.

The placement labels are functional selectors, not decoration; the AGENTS.md chart rule "Add no
labels or annotations to templated objects" gains this one stated exception (HA-WP4). If V4
fails, the fallback is a single `drydock` pool with one replica per worker node, `nodeAffinity` over
the worker-node label and uniform limits, losing per-node sizing and guaranteed spread.

**D7. Drain and return of a node are scripted, declarative and bounded (architect decided).**
`hack/node.sh drain <pool>`:

1. resolve the pool's nodes from the release values; refuse an unknown pool before any change;
2. `kubectl cordon` those nodes;
3. `helm upgrade --reset-then-reuse-values --set workers.pools.<pool>.accepting=false`: the chart
   renders the pool without placement labels, so Substrate stops placing on it (V5) while running
   actors continue;
4. poll the pool's workers (selected by pool name, since their placement labels are gone) with the
   pinned `kubectl ate get workers -o json --kubeconfig "$KUBECONFIG"` (never the default
   `~/.kube/config`) until each has zero
   allocated actors, up to `NODE_DRAIN_TIMEOUT` (default 30 minutes, Substrate's own budget); on
   timeout exit non-zero, list the actors still running (names only), and leave the node cordoned
   and the pool non-accepting with nothing evicted;
5. `kubectl drain --ignore-daemonsets --delete-emptydir-data` the nodes; with no actors the workers
   exit at once (V19);
6. print that the node can be stopped.

`hack/node.sh return <pool>` reverses it: uncordon, `accepting=true`, wait until the workers are
`ACTIVE`. Suspended sessions pinned to the drained node move on their next resume (Q2). The
operator runs `drain` before B's host sleeps or shuts down; a plain `kubectl drain` remains unsafe
for running turns until upstream fixes Q2 (NH4). `kubectl-ate` joins the pinned tools (HA-WP2; its
release binaries carry sha256 files, `substrate@v1.0.1:docs/dev/releasing.md:96`).

**D8. LAN exposure of the orchestration gateway (architect decided; transport choices NH7 to NH9).**
New closed values under `orchestration.exposure`: `type` (`ClusterIP` default, or `LoadBalancer`),
and with `LoadBalancer` the required `address` (one IP, rendered as the Service's `loadBalancerIP`;
V12 checks kube-vip honours it) and `sourceCIDRs` (one to four CIDRs, no `/0`, IPv4 prefix at least
/16, IPv6 at least /48). Rendered: Service overlay `type: LoadBalancer`,
`externalTrafficPolicy: Local`; NetworkPolicy `orchestration-gateway` with one rule, TCP 443 from
those `ipBlock`s; gateway and filter replicas from D5's `availability.replicas`. The chart invariant changes
from "no `ipBlock` anywhere" to "`ipBlock` only in `orchestration-gateway`, only TCP 443, only the
configured CIDRs, never `/0`". On kind and by default nothing changes. The Gateway listener
hostname, the advertised `publicPort` and the filter are as delivered by PR #14.

**D9. Caller bearer: operator-minted, caller-specific, short-lived (architect decided; NH8).** Each
caller has its own ServiceAccount listed in `orchestration.allowedSubjects`. The operator mints a
token for it with audience `kagent-invocation` and a bounded duration (default 8 h; the runbook
also sets the API server's maximum service-account token lifetime) and hands it over through a
silent read on the caller's terminal, as `docs/orchestrator.md` already instructs callers to read it
(`e81b983:docs/orchestrator.md:17-26`). Callers hold no kubeconfig. This keeps the AGENTS.md rule
that token minting stays with operators.

**D10. TLS for the private hostname (architect decided; NH7).** The chart keeps taking an existing
Secret by name (`orchestration.tlsSecretRef`); no chart change. The runbook issues a server
certificate for the exact hostname from a private CA the operator keeps off the cluster, 90-day
lifetime, with the CA certificate installed on each caller host. Name resolution is a LAN DNS
record or a hosts entry for the VIP. Renewal is a documented command; the cluster check (R12)
reads the served certificate's expiry from a TLS handshake, never from the Secret, and warns under
14 days.

**D11. Existing-cluster install path on `make` (architect decided).** `make platform` runs
`cluster-check`, creates `kagent` and `ate-system` with Pod Security `enforce=privileged` labels by
server-side apply, then the existing install, gateway and profile steps; it never creates or loads
into a cluster. The existing-cluster kubeconfig is placed by the operator at `<repo>/.kube/config`
(mode 0600, gitignored), which every script already uses (`main:hack/lib.sh:11`,
`main:Makefile:10`); nothing reads `~/.kube/config`. drydock's own images (mock, filter,
subscription wrapper) must be pullable, digest-pinned and multi-architecture on this path
(`main:charts/drydock/templates/inference/mock-llm.yaml:21-22` uses `imagePullPolicy: Never` for
kind); the registry is NH9. Deferred, architect decided: no package in this plan owns
`charts/drydock/templates/inference/mock-llm.yaml` or the image references of the filter and the
subscription wrapper; a follow-up package, cut once NH9 picks the registry, makes them pullable by
digest. Until then the mock profile and `make e2e` run only on kind, and the LAN cluster runs the
`anthropic` or `bedrock` profile.

### 5.3 Cluster requirements and checks

`make cluster-check` runs these read-only checks and exits non-zero on the first class of failure,
naming it. "dry-run" means `--dry-run=server`, which admits without persisting.

| # | Requirement | Check | RKE2 | k3s (k3d in CI) |
|---|---|---|---|---|
| R1 | Kubernetes >= 1.37 | `kubectl version -o json` server minor | v1.37.x release (V11) | k3s v1.37 image |
| R2 | PodCertificate and ClusterTrustBundle served in `certificates.k8s.io/v1` | `kubectl api-resources --api-group=certificates.k8s.io -o name` | default on 1.37 (V11) | same |
| R3 | Exactly one default StorageClass; on the LAN cluster it replicates (D4) | `kubectl get storageclass -o json`, the default-class annotation; replica count is provider-specific and is the operator's attestation in the runbook | Longhorn installed by the operator | `local-path` (single node, CI only) |
| R4 | Cluster domain `cluster.local`, because drydock's chart writes `*.svc.cluster.local` URLs (`main:charts/drydock/templates/_helpers.tpl:5`, `inference/models.yaml:27`) | every node's `kubectl get --raw /api/v1/nodes/<n>/proxy/configz` has `clusterDomain: cluster.local` | default (V14) | default |
| R5 | API server OIDC discovery reachable | `kubectl get --raw /.well-known/openid-configuration` | default (V14) | default |
| R6 | Pod Security `privileged` admitted in `kagent` and `ate-system` | after D11 labels the namespaces: dry-run a pod shaped like a worker (root, `SYS_ADMIN`, `NET_ADMIN`, unconfined seccomp, hostPath `/var/lib/ate`) in each | CIS profile defaults to restricted; namespace labels or the admission config exemption (V13) | admitted |
| R7 | NetworkPolicy enforced | identify the CNI from its pods and report; the proof is `TestNetworkPoliciesIsolateTheStack` in the e2e | Canal enforces (V12) | k3s network policy controller |
| R8 | Linux nodes, `kubernetes.io/arch` in {amd64, arm64} | node labels; prints the count per architecture | V11 | x64 |
| R9 | Fast eviction (D5) | API server flags are not readable through the API; runbook attestation only | `kube-apiserver-arg` | not required in CI |
| R10 | After install: no Service in `drydock-inference` of type `LoadBalancer` or `NodePort` | `kubectl get svc -n drydock-inference -o json` | as installed | as installed |
| R11 | Worker nodes labelled for D6 and the part-time node tainted | node labels and taints match the release values | `node-label`, `node-taint` in the server or agent config | n/a |
| R12 | With LAN exposure: the gateway's certificate matches the hostname and has more than 14 days left (warning) | a TLS handshake to `orchestration.exposure.address` with the hostname as SNI, from a Go helper under `hack/clustercheck`; the TLS Secret is never read | as configured | n/a |

### 5.4 State and failure behaviour (two voters, replicated volumes)

| Event | Control plane | Sessions and tasks | Recovery |
|---|---|---|---|
| B drained and stopped (planned) | unaffected | running turns finish first; idle sessions move on next resume | `hack/node.sh return` |
| B lost without drain | unaffected | turns running on B crash after its pod is gone; idle sessions move (durable) | `RevertSession` per crashed session (V7) |
| A or C lost | API stops (no quorum); pods keep running, nothing new schedules, TokenReview fails so orchestration is refused | turns on the survivor's workers finish unless the lost node held the egress or router pod; no committed state lost | if the node returns (reboot, outage): nothing, the cluster heals; only if it is gone for good: single-member reset on the survivor (V8), then PostgreSQL, RustFS and single replicas move (V9). A write reported as failed may appear after the reset |
| Disk of A full | storage replica degraded, volumes keep serving from C | none if C is up | free space or rebalance |

With a third voter (NH2) the "A or C lost" row becomes automatic after the toleration window.

### 5.5 Worker sizing

Per node, the pool's memory limit is the VM's allocatable memory minus the platform's requests on
that node minus 1 GiB headroom; CPU likewise. Each running task books 1 CPU and 1 GiB plus runtime
overhead (Q3), so a pool with 8 GiB holds about seven concurrent tasks. B's pool is sized so the
owner's own work on that host keeps room; its VM size is the real limit. The private values file
holds the numbers; V21 measures the platform requests per node on the real cluster.

### 5.6 The part-time node

B is an RKE2 agent with the taint `ate.dev/sandboxClass=gvisor:NoSchedule` and a drydock node
label. Only atelet, the CNI and node agents, and B's workers land there, so a stop of B never
touches a stateful or system pod. The storage system places no replica on B (D4). The owner runs
`make node-drain POOL=drydock-b` before sleep or shutdown and `make node-return POOL=drydock-b`
after; an optional host hook that runs these is out of scope.

### 5.7 LAN orchestration, end to end

Operator, once: configure `orchestration.enabled`, the hostname, the TLS Secret (D10), the allowed
subjects and agents (as PR #14), and `orchestration.exposure` (D8). Operator, per caller session:
mint the caller's token (D9). Caller: set `DRYDOCK_GATEWAY_URL=https://drydock.example.org`, read
the token silently, add the hostname to `NO_PROXY`, trust the private CA, register MCP as
`docs/orchestrator.md` describes. Nothing in this flow gives the caller Kubernetes credentials.

### 5.8 VM hosts

| Risk | What the plan does |
|---|---|
| Bridged addressing: VMs need stable LAN addresses; Wi-Fi bridging is unreliable on some hypervisors | Runbook: bridged or external-switch networking on wired links for A and C, DHCP reservations for all three VMs, node IPs and the VIP outside the DHCP pool. R11 and V11 confirm node addresses are stable across a host reboot |
| Clock jumps after host sleep or VM pause | Runbook: chrony in every guest with `makestep` on large offsets, hypervisor time sync where it exists; A and C hosts never sleep. B is drained first, holds no voter, and its clock is checked on return (V15) |
| Host reboots (OS updates) | Runbook: maintenance windows for host updates; drain the node before; A and C are rebooted one at a time, waiting for the other voter and storage replicas to be healthy (with two voters, a reboot of A or C stops the API for its duration: D3) |
| VM start at host boot | Runbook: the VM starts headless at host boot without a user login (launchd on macOS, the hypervisor's automatic start on Windows) |
| Host sleep or power saving on A and C | Runbook: sleep disabled, wake on LAN where available |
| etcd on slow virtual disks | Runbook: SSD-backed VM disks for A and C; V8 records etcd fsync latency |
| Host disk on A is small | Runbook: disk budget for images, etcd, the storage replica and RustFS (V21) |

### 5.9 Footprint

M1 measured 1675m CPU and 3026Mi memory requests on one kind node (`main:docs/m1.md:46-56`). On the
LAN cluster add, per server, the distribution's control plane and etcd, and cluster-wide the
storage system, kube-vip, a second kagent-controller replica (128Mi), and second replicas of the
two gateways and the filter. These are not measured; V21 records requests, resident memory and disk
per node on the real cluster before sizing D6's pools.

## 6. Verification checks

Run by the orchestrator, never by a builder (builders change no cluster). Each states what decides
which way.

| # | Check (exact experiment) | Decides |
|---|---|---|
| V1 | Multi-arch session: with only A's pool accepting (`hack/node.sh drain` the others), create a session on `sample` and finish one turn; wait until its actor is `SUSPENDED` with a durable VOLUMES snapshot (`kubectl ate get actor -o yaml`); drain A's pool, return C's; continue the same session. Repeat C to A. Also start a new session on C right after creating an Agent whose golden snapshot was taken on A | Both turns complete, the actor's worker is on the other architecture and the session history has both turns: D6 stands. A crash or a restore error: per-architecture Harnesses (Q1 fallback) |
| V2 | `docker buildx imagetools inspect` on every image of every pod in the cluster and every Harness image, plus drydock's own images | Every image lists `linux/amd64` and `linux/arm64`: D6 stands. Otherwise pin that component to its architecture; a single-arch harness image means the Q1 fallback |
| V3 | Confirmation, read-only: on the current kind cluster, `kubectl ate get workers` for `kagent-default` and `kubectl get node -o jsonpath='{.status.allocatable}'` | Expected: the worker's CPU and MEMORY equal node allocatable, confirming Q3 (the guide is stale). If they show zero or `-` while the worker still accepts actors, Q3's reading of `checkRoom` is wrong and D6's sizing is re-examined before HA-WP4 starts |
| V4 | Multi-node kind (HA-WP4 e2e) and the LAN cluster: three pools with the shared labels; run six concurrent tasks on `sample`; list actors' workers | Actors land on workers of all pools: D6 stands. Otherwise the D6 fallback |
| V5 | With a long task running on pool `drydock-b`: set `accepting=false`; start ten new tasks; check none lands on `drydock-b`, the running task completes and suspends, and a session last suspended on B resumes elsewhere | All three hold: D7 step 3 stands. If relabelling crashes a running actor, step 3 is dropped and the drain only waits, accepting new placements on B until the timeout |
| V6 | With a long task running on B, `kubectl drain` B directly (no script), for the kagent and the claude harness | Expected: actor `CRASHED`, session `FAILED`/`RuntimeCrashed`, `RevertSession` returns it to `READY`, the next turn works. If a harness suspends cleanly instead, record it; NH4 cost falls |
| V7 | Power off B's VM (no drain) once with a session suspended on B and once with a task running there | Suspended: resumes on A or C. Running: crashes once B's pod is gone; recovery time and `RevertSession` recorded |
| V8 | Part 1: stop C's VM, confirm writes fail, start it again, and confirm the cluster heals with no reset. Part 2, for a peer gone for good: stop C's VM, treat it as lost (it is not restarted with its old data), run the distribution's single-member reset on A (RKE2 `--cluster-reset`). Confirm the API, a session created before the stop, and its task history. Rejoin C as a fresh server with its old datastore removed. Record each wall-clock step and etcd fsync latency, and any write that failed on the client before the reset but is present after it | Minutes and no data loss: two voters stand. Data loss or a procedure that cannot be done safely: a third voter (NH2) becomes a requirement |
| V9 | After V8 (or with a third voter): delete the node object of the failed server or apply `node.kubernetes.io/out-of-service`; time until PostgreSQL and RustFS are Ready on the survivor with their data; `kubectl rollout restart deploy/rustfs` on the healthy cluster | Failover minutes recorded; a RustFS rollout that hangs on `Multi-Attach` becomes a documented "scale to 0, then 1" procedure and an upstream ask |
| V10 | Two kagent-controller replicas: run the orchestration acceptance suite; delete one replica during a streaming task | Tasks complete or fail with a typed error; quiescence still suspends each finished turn once |
| V11 | RKE2 v1.37 with an arm64 server, an amd64 server and an arm64 agent: all system pods Ready on all nodes; `make cluster-check` green; atelet Ready on all three | Mixed-architecture RKE2 works: NH1 recommendation stands; otherwise propose k3s or Talos in NH1 |
| V12 | LAN exposure on Canal with kube-vip: from a LAN host inside `sourceCIDRs`, HTTPS to the VIP returns 401 without a token and 200 with one; from a host outside, and from an ordinary pod via the Service, the VIP and each node's NodePort, the connection fails; `loadBalancerIP` is honoured | All hold: D8 stands. Any in-cluster path admitted: add `allocateLoadBalancerNodePorts: false` and re-test; still admitted: D8 is rejected for this CNI |
| V13 | RKE2 CIS profile: dry-run the worker-shaped pod in `kagent` and `ate-system` with and without the namespace labels | Admitted with labels: D11 stands. Rejected: add the namespaces to RKE2's admission exemptions in the runbook |
| V14 | RKE2: R4 and R5 on every node, and the installer's OIDC discovery | Pass, or record the RKE2 setting that makes them pass |
| V15 | Sleep B's host for 30 minutes after a drain, wake it, return the pool: measure the guest clock offset until chrony converges, kubelet lease, atelet reconnection, a new task on B | Converges within a minute and the task completes: runbook stands. Otherwise B returns only after a VM restart |
| V16 | Caller token minted with an 8 h duration: accepted; expired: refused; wrong audience: refused; a caller with no kubeconfig completes MCP and A2A through the VIP | Matches D9 |
| V17 | `hack/crd-schemas.sh` can fetch the Substrate CRD chart at `SUBSTRATE_VERSION` and emit `ate.dev/WorkerPool` | Builder of HA-WP4 confirms the OCI reference; if none, the WorkerPool schema is generated from `install/kagent-export` |
| V18 | A digest-pinned multi-arch image in the chosen registry is pulled by kubelet (mock, filter) and by atelet (subscription harness) on both architectures | Registry choice (NH9) works |
| V19 | Drain of a pool with zero actors: time from eviction to worker pod gone | Seconds: D7 step 5 stands; minutes: the drain waits and says so |
| V20 | The e2e on `ubuntu-24.04` (x64) in CI: `make up`, `make e2e`, the orchestration fixture | Green: amd64 single-node is proven |
| V21 | On the LAN cluster after install: requests, resident memory and disk per node, before and after one and three concurrent tasks; RustFS growth per session | Sets D6 sizes and `rustfs.storageSize` |

## 7. Work packages

Every package builds on PR #14 merged to `main` (section 3). Builders run no cluster-changing
command against a shared kubeconfig; live checks run in CI or by the orchestrator. Go follows the
AGENTS.md: table tests with `t.Run`, `require` and `assert`, coverage reported, 85%
total. Every package's acceptance includes `make lint` and `make test`; chart packages also review
the golden diff line by line (AGENTS.md "Helm chart"). New scripts source `hack/lib.sh`, are bash
3.2 compatible, `shellcheck` clean and `shfmt -i 2 -ci`. Packages in one wave own disjoint files.

### Wave 1 (four builders)

**HA-WP1. Inference gateway is cluster-only (security; failing tests first).**
Files: `charts/drydock/templates/inference/gateway.yaml`, `charts/charts_test.go`,
`charts/testdata/golden/**`, `test/e2e/security_test.go`, `docs/architecture.md` (the "Known gaps"
entries for the inference Service).
Spec: D1. Add `AgentgatewayParameters` `inference-gateway` (`service.spec.type: ClusterIP` only; HA-WP3 adds
the D5 overlays) and the Gateway's `parametersRef`. Extend the security invariant: every Gateway references parameters whose Service
type is `ClusterIP` unless it is the orchestration gateway.
Tests, written and seen failing before the template change:
- `TestInvariants` case and `TestInvariantsDetectViolations` cases: a Gateway without
  `parametersRef`, and one whose overlay says `LoadBalancer`, are both reported (negative); the
  default, anthropic, bedrock and orchestration renders pass (positive).
- `test/e2e/security_test.go` `TestInferenceGatewayHasNoExternalAddress`: Service type `ClusterIP`,
  no `nodePort`, no `status.loadBalancer.ingress` (fails on today's `LoadBalancer`); the existing
  task e2e through the gateway stays green (positive).
Acceptance: `make lint`, `make test`; CI `e2e` job green with the new test.
Depends on: PR #14.

**HA-WP2. Cluster check, pinned `kubectl-ate`, existing-cluster install path.**
Files: `hack/cluster-check.sh`, `hack/cluster_check_test.go`, `hack/clustercheck/**` (the R12 TLS
helper and its tests), `hack/platform.sh`, `hack/tools.sh`,
`install/versions.env`, `install/checksums.txt`, `hack/check-versions.sh`, `Makefile`,
`docs/cluster-requirements.md` (new).
Spec: D11 and section 5.3, R1 to R12. `make cluster-check` runs `hack/cluster-check.sh`; `make
platform` runs `hack/platform.sh`, which runs the check, applies the two namespaces with their Pod
Security labels, then the install, gateway and profile steps with `DRYDOCK_PLATFORM=existing`
exported. `kubectl-ate` at
`SUBSTRATE_VERSION`, sha256-verified, thirteenth tool (the AGENTS.md tool list changes in HA-WP7).
`docs/cluster-requirements.md` states each requirement, its check, and the RKE2 and k3s settings
(synthetic values only).
Tests: one table case per requirement with a fake `kubectl` on `PATH` returning a conformant
cluster (positive, exit 0) and a failing variant for each of R1 to R8 and R10 to R12 (negative: exit
non-zero, the requirement named, later checks still reported); the Pod Security dry-run uses
`--dry-run=server` (argv asserted); no check writes (argv asserted: no `apply`, `create` without
`--dry-run`, `delete`, `label`, `patch`). `hack/platform.sh` with fakes: stops before any change when
the check fails (negative); never calls `kind`, `terraform` or `kind load` (argv asserted); applies
exactly the two namespaces with `pod-security.kubernetes.io/enforce: privileged` (positive). `hack/tools.sh --verify-all` covers the new checksum.
Acceptance: `go test ./hack -run ClusterCheck`, `hack/tools.sh --verify-all`, `make lint`,
`make test`; CI runs `make cluster-check` after `make up` once HA-WP4 wires it.
Depends on: PR #14 (Makefile).

**HA-WP5. Mock delay control (test support).**
Files: `internal/mockllm/**`, `cmd/mock-llm/**`.
Spec: `POST /control` with `{"model":"<id>","delay_ms":N,"requests":K}` makes the next K replies
for that model wait N ms (capped at 15 minutes), on both streaming and non-streaming chat
completions and the Bedrock route; `/stats` unchanged. This is the first slice of m2-design WP3's
`/control`; that package extends it.
Tests: delay applied and counted down (positive); unknown model, negative or over-cap delay,
malformed body all rejected with 400 and no state change (negative); a delayed request is
cancelled when the client goes away.
Acceptance: `go test -race -cover ./internal/mockllm/... ./cmd/mock-llm/...`, `make build`,
`make image`.
Depends on: nothing.

**HA-WP6. amd64 e2e in CI.**
Files: `.github/workflows/ci.yml`.
Spec: the `e2e` job as a matrix over `ubuntu-24.04-arm` and `ubuntu-24.04` with the same steps,
including PR #14's orchestration fixture. Actions stay pinned by commit SHA. HA-WP4, which owns this
file later, adds `make cluster-check` after `make up` and the `e2e-multinode` job.
Tests: the job itself; the e2e's own negatives now run on both architectures.
Acceptance: `make lint` (actionlint); both matrix legs green in CI (V20).
Depends on: PR #14.

### Wave 2 (one builder)

**HA-WP3. LAN exposure of the orchestration gateway (security; failing tests first).**
Files: `charts/drydock/templates/orchestration/{gateway,networkpolicy-gateway,filter}.yaml`,
`charts/drydock/templates/inference/gateway.yaml`, `charts/drydock/values.yaml`, `charts/drydock/values.schema.json`, `charts/charts_test.go`,
`charts/testdata/overlay/orchestration-lan.yaml`, `charts/testdata/golden/**`,
`test/e2e/security_test.go`, `hack/orchestration-kind.sh`, `docs/orchestrator.md`.
Spec: D8; D5's `availability.replicas` for the inference gateway, the orchestration gateway and
the filter (goldens for 1 and 2, a negative for 3); D9 and D10 in `docs/orchestrator.md` (the
operator mints, the caller reads silently; the private CA; `NO_PROXY`).
Tests, the security ones written and seen failing first:
- e2e on kind (inside the CI-only fixture): a client container on the kind Docker network,
  inside `sourceCIDRs`, reaches `https://<node IP>:<nodePort>` for the configured hostname and gets
  401 without a bearer and a completed task with one (positive; fails before the change, since the
  Service is `ClusterIP` and ingress is empty).
- e2e negatives: an ordinary pod in another namespace cannot connect to the gateway pod IP, the
  Service, or any node's NodePort; a second client container whose address is outside
  `sourceCIDRs` cannot connect; a client inside the CIDRs with a token of another audience, an
  expired token, or an unlisted subject is refused by the filter; the controller stays unreachable
  from everything but the filter (`TestOrchestrationControllerPolicy` unchanged and green).
- chart: `LoadBalancer` without `address` or `sourceCIDRs` fails; `0.0.0.0/0`, `::/0`, `/8` and a
  malformed CIDR are rejected; `ClusterIP` with `sourceCIDRs` is rejected; an unknown key is
  rejected; the invariant now rejects `ipBlock` in any other policy, on any other port, or with
  CIDRs not in values (each a `TestInvariantsDetectViolations` case); the default and the PR #14
  orchestration golden are unchanged.
Acceptance: `make lint`, `make test`; CI `e2e` with the orchestration fixture green.
Depends on: HA-WP1 (chart files, security tests).

### Wave 3 (one builder)

**HA-WP4. Per-node worker pools, drain and return, multi-node e2e.**
Files: `charts/drydock/templates/workers/{workerpools,harness}.yaml` (new),
`charts/drydock/templates/kagent/agents.yaml`, `charts/drydock/templates/subscription/harness.yaml`,
`charts/drydock/values.yaml`, `charts/drydock/values.schema.json`, `charts/charts_test.go`,
`charts/testdata/golden/**`, `charts/testdata/overlay/workers-multinode.yaml`, `hack/crd-schemas.sh`,
`install/crd-schemas/ate.dev/**`, `install/values/kagent.yaml`, `install/values/substrate.yaml` (D4's
`rustfs.storageSize`, set from V21), `install/kagent-export/**`
(regenerated with `hack/drift.sh --update`), `hack/node.sh`, `hack/node_test.go`, `hack/profile.sh`,
`hack/hack_test.go`, `Makefile`,
`test/e2e/multinode_test.go`, `test/multinode/kind-config.yaml`, `hack/e2e-multinode.sh`,
`.github/workflows/ci.yml` (job `e2e-multinode`, and `make cluster-check` after `make up` in `e2e`), `AGENTS.md` (the chart rule's placement-label
exception only), and every reference to `kagent-default` that the new `drydock` Harness makes stale:
`test/e2e/testdata/agents/claude-haiku-5-5.yaml` and `claude-sonnet-5-5.yaml` (line 13 of each on
`main`), the two `docs/architecture.md` rows (`main:docs/architecture.md:53,137`), and from PR #14
`test/e2e/orchestrator_test.go` (`e81b983:test/e2e/orchestrator_test.go:169`),
`hack/local_review_subscription.py` (`e81b983:hack/local_review_subscription.py:15`) and
`hack/local-review-kind.py` (`e81b983:hack/local-review-kind.py:112`). The builder re-runs
`rg -n kagent-default` on the merged tree and owns every hit outside `install/kagent-export/**`.
Spec: D6, D7, D5 for kagent-controller. Under `make platform` (which exports a marker HA-WP2
defines), `hack/profile.sh` passes the private values file for every profile, with the existing
outside-the-repository guard; on kind it passes it only for `bedrock`, as today. Values `workers.pools.<name>`: `nodeSelector` (string map,
at most four keys), `replicas` (0 to 4), `requests` and `limits` (`cpu`, `memory` only),
`accepting` (default true); exactly one pool named `drydock`; schema closed. The multi-node kind
cluster: three nodes (one control plane, two workers labelled for pools `drydock` and
`drydock-b`, the second tainted as B is), created by `hack/e2e-multinode.sh` with the pinned
`kind` and `test/multinode/kind-config.yaml`, refusing to run unless `CI=true`, under its own cluster
name in the repository kubeconfig (architect decided: `terraform/kind` keeps its single-node D1 shape, and M2
removes Terraform from the kind path).
Tests:
- chart: one golden for kind defaults (one pool, `drydock` Harness, agents on it), one for the
  multi-node overlay; `accepting: false` drops exactly the two placement labels and nothing else;
  negatives for no pool named `drydock`, a fifth `nodeSelector` key, a non-quantity, `replicas: 5`, an unknown key,
  user labels.
- `hack/node_test.go` with fake `kubectl`, `kubectl-ate` and `helm`: argv order cordon, upgrade,
  poll, drain (positive); unknown pool exits 2 and runs nothing; timeout exits 3 with the node
  still cordoned, no `drain` issued, the actor names listed and no prompt or token in output;
  `return` uncordons, sets `accepting=true` and waits for `ACTIVE`; a failing `helm` stops before
  any eviction.
- `hack/hack_test.go` for `hack/profile.sh`: with `DRYDOCK_PLATFORM=existing` the private file is
  passed for `anthropic` (positive); on kind it is not passed for `mock` or `anthropic` (negative); a
  private file inside the repository is refused under both (negative).
- e2e-multinode (CI, x64): with a 3-minute mock delay, a task on `drydock-b`; `make node-drain
  POOL=drydock-b` waits, the task completes, the drain finishes; the next turn of that session runs
  on the other pool (V4, V5 positive). Negative: `NODE_DRAIN_TIMEOUT=1m` with a 3-minute task exits
  3, the worker pod is still running and the task still completes. Regression for V6: a direct
  `kubectl drain` during a delayed task leaves the session `FAILED`/`RuntimeCrashed` and
  `RevertSession` restores `READY` (this test is expected to change when upstream fixes Q2).
  The single-node e2e stays green on the new pool and Harness.
Acceptance: `make lint`, `make test`, `make drift`, `go test ./hack -run Node`; CI `e2e` and
`e2e-multinode` green.
Depends on: HA-WP3 (chart files), HA-WP2 (`kubectl-ate`, Makefile), HA-WP5 (delay), HA-WP6
(`ci.yml`).

### Wave 4 (one builder, then the orchestrator)

**HA-WP7. Runbook and documentation.**
Files: `docs/multi-node.md` (new), `docs/architecture.md` (a "Multi-node clusters" section and the
swap-point rows for distribution, storage and load balancer), `AGENTS.md` ("Where the project is",
the gates' tool count, the new Make targets), `README.md` (one paragraph and a link).
Spec: sections 5.3 to 5.8 as an operator runbook with synthetic values only (`example.org`,
`192.0.2.0/24`): node preparation and VM host settings, RKE2 server and agent configuration, kube-vip,
storage system, `make platform`, TLS, token minting, drain and return, recovery after losing a voter
(V8), after losing B (V7), and the upstream asks. No hostname, address, account or credential of a
real deployment.
Tests: `make lint` (gitleaks; the AWS guards); a review against the "Do not document unbuilt
features" rule.
Acceptance: `make lint`, `make test`.
Depends on: HA-WP1 to HA-WP6.

**Then, by the orchestrator:** V3 on kind before HA-WP4 starts; on the LAN cluster V1, V2, V5 to
V16, V18, V19 and V21, recorded in a
`docs/multi-node.md` "Verification" table as `docs/m1.md` does.

## 8. Test plan

**Unit and chart** (in each package, positive and negative): listed per package.

**Every output path:**

| Path | Covered by |
|---|---|
| Single-node kind, arm64 | CI `e2e` (existing), plus HA-WP1 and HA-WP3 tests |
| Single-node kind, amd64 | CI `e2e` matrix leg (HA-WP6, V20) |
| Multi-node kind, x64, two worker pools, tainted node | CI `e2e-multinode` (HA-WP4) |
| Mixed-architecture LAN cluster (RKE2) | by hand: `make cluster-check`, `make platform` with the `anthropic` or `bedrock` profile, V1, V11; `make e2e` there waits for the NH9 follow-up (D11) |
| Orchestration exposure: port-forward (PR #14) | CI orchestration fixture, unchanged |
| Orchestration exposure: LAN `LoadBalancer` | CI (NodePort path on kind, HA-WP3) and by hand through the VIP (V12, V16) |
| Inference gateway Service | chart invariant and e2e on every path above (HA-WP1) |
| Worker pools: kind default, per-node values, `accepting: false` | chart goldens (HA-WP4); e2e-multinode |
| Drain outcomes: completes, times out, direct `kubectl drain` | `hack/node_test.go` and e2e-multinode |
| Node loss: part-time node, voter | by hand: V7, V8, V9 |
| Harnesses: kagent, claude | e2e and e2e-multinode for kagent; the claude harness needs the Messages wire format, which the mock serves only after m2-design WP3, so V6 for claude runs by hand against a live provider under a small cap or is recorded as unverified |
| Cluster check | `hack/cluster_check_test.go`; `make cluster-check` green on kind in CI and on RKE2 by hand |

**Security, failing first (AGENTS.md "Controller authentication"):** HA-WP1's invariant and
`TestInferenceGatewayHasNoExternalAddress`; HA-WP3's LAN reachability test and its negatives. Each
builder records the failing run before the change in the handoff.

**Gates:** `make tools`, `make lint`, `make test`, `make build`, `make image`, `make drift`, then
`make up`, `make e2e`, `make down` on CI, plus the new jobs.

## 9. Risks

| Risk | Effect | Mitigation |
|---|---|---|
| A VOLUMES bundle is not portable across architectures (V1) | Sessions break when they move between A or B and C | Per-architecture Harness fallback (Q1); V1 before HA-WP4 merges |
| Two voters: losing A or C stops the API | No dispatch (TokenReview fails) until a manual reset | Drilled reset (V8); third voter is NH2 |
| kagent runtimes exit on `SIGTERM` (Q2) | A plain `kubectl drain`, an upgrade controller, or B lost mid-turn crashes running turns | Drain script; `RevertSession` documented; upstream ask to kagent; NH4 |
| Shared placement labels across pools are an unadvertised use (D6) | A kagent or Substrate change breaks placement | V4 in CI on every PR; upstream ask: a Harness selecting several pools |
| Substrate cordon by relabel is inferred from source (D7) | New actors could still land on a leaving node | V5 in CI (e2e-multinode); fallback is wait-only |
| Upstream single replicas (router, egress, controller, podcert, credential provider) | About a minute of stalled tasks after a node loss | Fast eviction (D5); upstream ask for replica values |
| RustFS `RollingUpdate` with an RWO volume | A rollout stalls across nodes | V9; procedure; upstream ask |
| Replicated storage adds a system with its own failure modes | Volume degraded or stuck attachments | Runbook; out-of-service taint path (V9); external database in M3 |
| NetworkPolicy semantics for external sources vary by CNI | LAN exposure admits an in-cluster path | V12 negative tests; D8 rejected for a CNI that fails them |
| `loadBalancerIP` is deprecated in Kubernetes | A future kube-vip or Kubernetes drops it | V12; switch to the load balancer's own address annotation then, with a chart-rule decision |
| Private CA and manual renewal | Expired certificate stops orchestration | 90-day certificates, cluster-check warning at 14 days |
| Operator-minted tokens | Friction for the owner on each session | 8 h default; NH8 lists the alternatives |
| VM hosts: sleep, clock, reboots, bridging | Node flaps, TLS or token errors, etcd latency | Section 5.8; B holds no state or voter; V15 |
| Small disk on A | Storage replica or image cache fills it | V21 budget; replica placement can exclude A if needed (then storage needs a third node) |
| Images not multi-architecture or not pullable on the LAN | Pods fail on one architecture | V2, V18, NH9 |
| This track and M2 both edit `charts/**` | Conflicting chart work | Sequence: this track lands before M2 wave 1, or is re-cut into M2 (NH5) |
| Distribution choice changes later | Runbook rework | Distribution is a swap point; the check is distribution-neutral |

Upstream asks, to file once Hunter agrees: kagent runtimes keep serving after `SIGTERM` until the
turn ends (Q2); a Harness that selects several WorkerPools (D6); Substrate chart values for the
replicas of ate-controller, atenet-router and atenet-egress, and a RustFS `Recreate` strategy.

## 10. Needs Hunter

| # | Decision | Recommendation | Cost of the recommendation |
|---|---|---|---|
| NH1 | Distribution | RKE2 v1.37 with embedded etcd, Canal and the CIS profile, subject to V11. Alternatives: k3s (lighter, same checks), Talos (immutable, API-managed) | Heavier than k3s per server; CIS profile needs the Pod Security handling of V13; mixed architecture unproven until V11 |
| NH2 | A third always-on voter | Not now: two voters (A and C) with the drilled reset; add a small always-on device as an etcd-only server if V8's recovery is unacceptable | Losing A or C stops dispatch until a manual reset (minutes, measured in V8) |
| NH3 | Storage approach | Replicated volumes (Longhorn, two replicas on A and C) under the bundled PostgreSQL and RustFS; CloudNativePG and a replicated S3 store stay the M3 path | One more system on the cluster, iSCSI on nodes, double disk use on A, failover in minutes not seconds |
| NH4 | Is a drydock controller now in scope? | No. Script-driven drain now; upstream fix to kagent's `SIGTERM` handling; reconsider a drain coordinator in M3 | A drain not run through drydock (manual or by an upgrade controller) crashes running turns, recovered with `RevertSession` |
| NH5 | Milestone placement and the reading of "Kubernetes-native" | A prerequisite track "HA" after PR #14 and before M2 wave 1, waves as section 7; "Kubernetes-native" as stated in section 1 | M2 wave 1 starts later by these seven packages; M2 then absorbs `cluster-check` into `doctor` and `node.sh` into the CLI |
| NH6 | LAN load balancer | kube-vip in ARP mode for the API VIP and the orchestration Service | One more component; ARP mode needs all nodes on one L2 segment |
| NH7 | TLS for the private hostname | A private CA kept off the cluster, 90-day server certificates, manual renewal; cert-manager later if renewals hurt | CA trust installed on every caller host; renewal every 90 days |
| NH8 | How a caller gets a bearer | Operator-minted, caller-specific tokens, default 8 h (D9). Alternatives: callers self-mint with a scoped kubeconfig (conflicts with the current AGENTS.md rule), or an OIDC provider (later) | The owner mints a token at the start of each working session |
| NH9 | Where drydock's own images come from on the LAN cluster | A private GHCR package until the repository is public, pulled with a Secret created out of band; a LAN registry is the alternative | A pull credential in the cluster; atelet's pull path for the subscription image needs V18 |

## 11. Architect decided (summary; reasons are with each decision)

- Reading of "Kubernetes-native" (section 1), pending NH5.
- D1: inference gateway `ClusterIP` first, with failing tests.
- D2: distribution as a swap point with a machine-checked requirements list.
- D3: two voters on A and C, B an agent, pending NH2.
- D4: replicated volumes under the bundled database and object store, pending NH3.
- D5: `availability.replicas` (2 on the LAN cluster, 1 on kind) for drydock-owned stateless pods,
  two kagent-controller replicas everywhere; fast eviction on the cluster; upstream single replicas
  reschedule.
- D6: per-node WorkerPools with shared placement labels, one `drydock` Harness, explicit
  requests and limits; kagent's pool at zero replicas.
- D7: scripted drain with a Substrate cordon by relabel and a bounded wait; no controller (NH4).
- D8: opt-in LAN exposure with `externalTrafficPolicy: Local` and CIDR-limited ingress on 443.
- D9: operator-minted caller tokens; D10: private CA through the existing `tlsSecretRef`.
- D11: `make platform` for existing clusters; repo-local kubeconfig; Pod Security labels by drydock.
- The multi-node kind cluster for CI is created by a CI-only script, not by `terraform/kind`.
