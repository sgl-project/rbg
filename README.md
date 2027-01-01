# RoleBasedGroup (RBG) 🚀

English | [简体中文](./README-zh_CN.md)

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](https://github.com/sgl-project/rbg/blob/main/LICENSE)
[![GitHub release](https://img.shields.io/github/release/sgl-project/rbg.svg)](https://github.com/sgl-project/rbg/releases)
[![Go Report Card](https://goreportcard.com/badge/github.com/sgl-project/rbg)](https://goreportcard.com/report/github.com/sgl-project/rbg)
[![DingTalk](https://img.shields.io/badge/DingTalk-Join%20Group-0089FF?logo=dingtalk&logoColor=white)](https://qr.dingtalk.com/action/joingroup?code=v1,k1,N8bfi1VlGU1QhfnwoF8kR4m7urpRZQuSvoMDTWz+tVxuRVJIwrSsXmL8oFqU5ajJ&_dt_no_comment=1&origin=11)

> 🎯 A Kubernetes API for orchestrating distributed, stateful AI inference workloads with **multi-role collaboration** and **built-in service discovery**.

**🌐 Official Website**: [rolebasedgroup.github.io](https://rolebasedgroup.github.io)

---

## 🏗️ Architecture

![RBG Architecture](doc/rbg-structure.png)

---

## 📰 Latest News

| Date | Release | Highlights |
|:----:|:-------:|:-----------|
| 2026-06-11 | [v0.7.0](https://github.com/sgl-project/rbg/releases/tag/v0.7.0) | `v1alpha2` API stable release, conversion webhooks, CLI multi-node LLM serving, pod port allocator, coordinated policies, gang scheduling |
| 2026-02-18 | [v0.6.0](https://github.com/sgl-project/rbg/releases/tag/v0.6.0) | Coordinated scaling, stateful InstanceSet |
| 2025-12-03 | [v0.5.0](https://github.com/sgl-project/rbg/releases/tag/v0.5.0) | Native InstanceSet, in-place updates, Mooncake integration |
| 2025-09-23 | [v0.4.0](https://github.com/sgl-project/rbg/releases/tag/v0.4.0) | RBGS scaling, Volcano podgroup support |

---

## 🤔 Why RBG?

Traditional Kubernetes primitives (StatefulSets / Deployments) struggle with LLM inference services that:

| Challenge | Description |
|:---------:|:------------|
| Multi-role topologies | gateway → router → prefill → decode |
| Performance-sensitive | GPU/network topology matters |
| Atomic operations | deploy, upgrade, scale, failover across roles |

**RBG** treats an inference service as a **role-based group** — a topologized, stateful, coordinated multi-role organism managed as a single unit.

---

## 🎯 Key Concepts

| Concept | Description |
|:--------|:------------|
| **Role** | Basic scheduling and rollout unit. Each role (prefill, decode) has its own spec, lifecycle and policies. |
| **RoleBasedGroup** | A group of roles forming one logical service (e.g., one LLM inference deployment). |
| **RoleInstance** | A collection of Pods with tightly bound lifecycle. Supports in-place updates and controls upgrades/status for the Pod group. |
| **CoordinatedPolicy** | A separate CRD for coordinating operations across roles. Controls `maxSkew` and `progression` during rolling updates and scaling. |

---

## ✨ Key Features — SCOPE

| Capability | Description |
|:-----------|:------------|
| **Stable** | Topology-aware deterministic operations with unique RoleID injection |
| **Coordination** | Cross-role policy engine: deployment pairing, coordinated upgrades, linked recovery |
| **Orchestration** | Role dependencies, precise startup sequences, topology self-aware service discovery |
| **Performance** | Hardware affinity scheduling: GPU-NVLink → PCIe → RDMA → VPC |
| **Extensible** | Declarative APIs and plugin mechanisms for future architectures |

---

## 🚀 Getting Started

### 📦 Installation

Install from [GitHub Releases](https://github.com/sgl-project/rbg/releases) (latest version):

```shell
VERSION=$(curl -sL https://api.github.com/repos/sgl-project/rbg/releases/latest | grep '"tag_name"' | sed -E 's/.*"v([^"]+)".*/\1/')
helm upgrade --install rbgs https://github.com/sgl-project/rbg/releases/download/v$VERSION/rbgs-$VERSION.tgz \
            --namespace rbgs-system --create-namespace --wait
```

For detailed instructions, see [Installation Guide](doc/install.md).

[Upgrade the RoleInstanceSet CRD first](doc/install.md#shared-headless-service-upgrade). The first normal reconciliation of each role adds `spec.sharedHeadlessService`, increasing the set's generation once without changing its instance revision.

Existing `RecreatePod` users should [upgrade CRDs before the controller](doc/install.md#upgrade-note-for-existing-recreatepod-users). The upgrade alone does not trigger a rollout. Subsequent eligible updates preserve the RoleInstance UID.

#### Deprecated workload types

`v0.10.0` removes the `v1alpha1` API and the deprecated workload types. Only
the `workloads.x-k8s.io/v1alpha2` API surface is served, and every role must
use `workloads.x-k8s.io/v1alpha2/RoleInstanceSet`. On clusters upgraded from
v0.9 or earlier, the stale v1alpha1-only Instance/InstanceSet CRDs may still
serve `v1alpha1` until the operator removes them manually (see the migration
guide).

Complete the migration guide before upgrading: the controller only reconciles the
v0.10 API surface and does not inspect how the cluster arrived at it.

`--enable-deprecated-workload-types` is removed: the manager rejects unknown
flags, so update command lines before upgrading. The former
`controller.deprecatedWorkloadTypes` Helm value is no longer declared; Helm
ignores unknown values. The controller no longer reads, reconciles, or cleans up
Deployment, StatefulSet, or LeaderWorkerSet backings. The opt-in pod-label-migration
hook shares the controller ServiceAccount, scans and marks only legacy-labeled Pods,
and requires no additional RBAC.

See the [manual v1alpha1-to-v1alpha2 migration guide](doc/migration-v1alpha1-to-v1alpha2.md) for role inventory, per-role rollout, RoleBasedGroupSet ordering, rollback, InstanceSet cleanup, and storage-version migration.

### 🎮 Quick Start

Deploy a basic RoleBasedGroup with two roles and startup dependencies:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: nginx-cluster
spec:
  roles:
    - name: frontend
      replicas: 1
      standalonePattern:
        template:
          spec:
            containers:
              - name: nginx
                image: nginx:1.14.1
                ports:
                  - containerPort: 80

    - name: backend
      replicas: 3
      dependencies: ["frontend"]  # backend starts after frontend is ready
      standalonePattern:
        template:
          spec:
            containers:
              - name: nginx
                image: nginx:1.14.1
                ports:
                  - containerPort: 8080
```

If a role fails to reconcile, the controller skips its direct and indirect dependents for that pass, even if the previous workload still reports Ready. Independent roles can still progress under their coordination policies. For example, if `backend` depends only on `frontend`, a failure in a separate `metrics` role does not block `backend` once `frontend` is ready.

### Deployment Patterns

| Pattern | Used For | Description |
|:--------|:---------|:------------|
| **standalonePattern** | Single-node deployment | Single pod per instance |
| **leaderWorkerPattern** | Multi-node distributed deployment | Leader + workers for tensor parallelism |

### RoleTemplates

Reduce configuration duplication with reusable templates:

```yaml
spec:
  roleTemplates:
    - name: base-template
      template:
        spec:
          containers:
            - name: nginx
              image: nginx:1.14.1

  roles:
    - name: frontend
      replicas: 2
      standalonePattern:
        templateRef:
          name: base-template

    - name: backend
      replicas: 3
      standalonePattern:
        templateRef:
          name: base-template
          patch:  # role-specific overrides
            spec:
              containers:
                - name: nginx
                  resources:
                    requests:
                      memory: "128Mi"
```

---

### Role versions

Set one annotation on each Role's base Pod template, for example under
`spec.roles[].standalonePattern.template.metadata.annotations`.

- `rbg.workloads.x-k8s.io/role-version: "v2"` sets an explicit version.
- `rbg.workloads.x-k8s.io/role-version-source: "image-tag:model"` reads the
  explicit image tag of container `model`. Use `image-tag` for a single
  container or `annotation:<key>` to read another template annotation.

RBG resolves the version after template patches and before sidecar injection.
All components of a Role must agree. Missing or ambiguous sources block that
Role's render. Pods receive only the resolved `rbg.workloads.x-k8s.io/role-version`
annotation. Omitting both keys preserves existing behavior.

When upgrading only the Prefill image, change Decode's version explicitly if
it should move with Prefill. Adding, changing or removing a version follows
the Role's rolling update strategy and any applicable `CoordinatedPolicy`.
In-place updates can change the annotation without replacing the Pod.
Service selectors cannot match annotations.

## 🖥️ CLI Tool

kubectl-rbg is a CLI tool for managing RBG resources and LLM deployments.

### Installation

```shell
# Build from source
make build-cli
chmod +x bin/kubectl-rbg
sudo mv bin/kubectl-rbg /usr/local/bin/
```

---

## 🧠 Inference Examples

### Prefill/Decode Disaggregated

SGLang PD-disaggregated examples in `examples/inference/`:

| Example | Pattern | Description |
|:--------|:--------|:------------|
| [pd-disagg-standalone.yaml](examples/inference/pd-disagg-standalone.yaml) | standalonePattern | Single pod per role, suitable for single-GPU instances |
| [pd-disagg-leader-worker.yaml](examples/inference/pd-disagg-leader-worker.yaml) | leaderWorkerPattern | Multi-GPU tensor parallelism for decode role |

### Aggregated Inference

SGLang aggregated examples:

| Example | Pattern | Description |
|:--------|:--------|:------------|
| [agg-standalone.yaml](examples/inference/agg-standalone.yaml) | standalonePattern | Single-GPU aggregated inference |
| [agg-leader-worker.yaml](examples/inference/agg-leader-worker.yaml) | leaderWorkerPattern | Multi-GPU tensor parallelism |

---

## 🔗 Ecosystem Integration

RBG integrates with ecosystem components for production LLM inference:

### NVIDIA Dynamo

[NVIDIA Dynamo](https://github.com/ai-dynamo/dynamo) is an open-source, datacenter-scale inference stack that orchestrates multi-node AI workloads above inference engines like vLLM and SGLang:

| Example | Description |
|:--------|:------------|
| [dynamo/pd-disagg.yaml](examples/inference/ecosystem/dynamo/pd-disagg.yaml) | PD-disaggregated with Dynamo SGLang runtime |
| [dynamo/pd-disagg-multi-nodes.yaml](examples/inference/ecosystem/dynamo/pd-disagg-multi-nodes.yaml) | Multi-node PD-disaggregated |
| [dynamo/agg.yaml](examples/inference/ecosystem/dynamo/agg.yaml) | Aggregated inference with Dynamo |
| [dynamo/agg-multi-nodes.yaml](examples/inference/ecosystem/dynamo/agg-multi-nodes.yaml) | Multi-node aggregated |

### Mooncake

[Mooncake](https://github.com/kvcache-ai/Mooncake) is a disaggregated architecture for LLM serving, providing KV cache transfer and reuse across distributed inference:

| Example | Description |
|:--------|:------------|
| [mooncake-store/pd-disagg-kvcache-reuse-with-mooncake.yaml](examples/inference/ecosystem/mooncake/mooncake-store/pd-disagg-kvcache-reuse-with-mooncake.yaml) | PD-disaggregated with KV cache reuse |
| [mooncake-store/agg-kvcache-reuse-with-mooncake.yaml](examples/inference/ecosystem/mooncake/mooncake-store/agg-kvcache-reuse-with-mooncake.yaml) | Aggregated with KV cache reuse |
| [mooncake-transfer-engine/sgl-pd-disagg-with-mooncake-te.yaml](examples/inference/ecosystem/mooncake/mooncake-transfer-engine/sgl-pd-disagg-with-mooncake-te.yaml) | SGLang PD-disaggregated with transfer engine |
| [mooncake-transfer-engine/vllm-pd-disagg-with-mooncake-te.yaml](examples/inference/ecosystem/mooncake/mooncake-transfer-engine/vllm-pd-disagg-with-mooncake-te.yaml) | vLLM PD-disaggregated with transfer engine |

---

## 📂 Examples Directory

### 🧱 Basic Examples (`examples/basic/`)

| Path | Description |
|:-----|:------------|
| `rbg/base.yaml` | Basic RoleBasedGroup with role dependencies |
| `rbg/dependency/` | Role dependency configurations |
| `rbg/patterns/` | Deployment patterns: standalone, leader-worker, custom-components |
| `rbg/scheduling/` | Gang scheduling: Volcano, scheduler-plugins |
| `rbg/update-strategy/` | Rolling update with partition support |
| `rbg/restart-policy/` | Restart policy configurations |
| `rbg/scaling/` | Scaling adapter with HPA integration |
| `rbg/role-template/` | RoleTemplates for reducing duplication |
| `coordinated-policy/` | Coordinated rollout and scaling policies |
| `engine-runtime/` | Engine runtime profile configurations |

### 🧠 Inference Examples (`examples/inference/`)

| Path | Description |
|:-----|:------------|
| `agg-standalone.yaml` | Aggregated SGLang (standalone pattern) |
| `agg-leader-worker.yaml` | Aggregated (leader-worker pattern) |
| `pd-disagg-standalone.yaml` | Prefill/Decode disaggregated (standalone) |
| `pd-disagg-leader-worker.yaml` | Prefill/Decode disaggregated (leader-worker) |
| `ecosystem/` | NATS, etcd, Dynamo, Mooncake integration |
| `ecosystem/dynamo/` | NVIDIA Dynamo runtime examples |
| `ecosystem/mooncake/` | Mooncake KV cache transfer engine |

---

## 📚 Documentation

| Source | Link |
|:-------|:-----|
| **Official Docs** | [rolebasedgroup.github.io](https://rolebasedgroup.github.io) |
| **Local Docs** | [doc/TOC.md](doc/TOC.md) |

[RoleInstance lifecycle hooks](doc/features/patterns.md#roleinstance-lifecycle-hooks) are opt-in. Upgrading without enabling hooks leaves existing workload templates and revisions unchanged.

### Version Compatibility

| RBG Version | Kubernetes | LeaderWorkerSet |
|:------------|:----------:|:---------------:|
| v0.7.0 | >=v1.22.x | Not Required |
| v0.6.0 | >=v1.28.x | >=v0.7.0 |
| v0.5.0 | >=v1.28.x | >=v0.6.0 |
| v0.4.0 | >=v1.28.x | >=v0.7.0 |

### Supported Upgrade Paths

The supported source for a v0.10.0 upgrade is **v0.9.0, with the
[v1alpha1-to-v1alpha2 migration guide](doc/migration-v1alpha1-to-v1alpha2.md) completed**. A
cluster that installed v0.7.0 or v0.8.0 and has already completed the migration upgrades directly.
A cluster that has not, including anything from v0.6.0 or earlier, which has no
`RoleInstanceSet`, upgrades to v0.9.0 first and then to v0.10.0.

| Prerequisite | Applies when leaving | Reference |
|:--|:--|:--|
| Check each role’s shared Service name against the expected `s-<group>-<role>` name. A legacy binding such as `demo-worker` instead of `s-demo-worker` can cause Pod replacement or block the set update. Check discovery addresses before removing any old Service. | Any release before v0.10.0 | [Shared headless Service upgrade](doc/install.md#shared-headless-service-upgrade) |
| Inventory the legacy workloads. Deployments and StatefulSets from v0.6.0 carry `rolebasedgroup.workloads.x-k8s.io/name`, which the v0.9.0 inventory and `CleanupOrphanedWorkloads` do not select, so record each workload's labels and owner references. Deleting them now does not stick: the v0.6.0 controller owns them and re-creates a missing one while its role is still declared. | v0.6.0 | [migration guide](doc/migration-v1alpha1-to-v1alpha2.md#1-inventory-the-affected-roles) |
| Verify the legacy workloads are gone, after the per-role handoff has moved those roles to a RoleInstanceSet and before v0.10.0. | v0.6.0, checked at v0.9.0 | [migration guide](doc/migration-v1alpha1-to-v1alpha2.md#deployment-statefulset-and-leaderworkerset-roles) |
| Set `sharedServiceSelection: All` on every `RoleInstanceSet` `leaderWorkerPattern` role whose worker addresses you resolve. From v0.8.0 an unset field resolves to `LeaderOnly`, so the worker Pod IPs leave the shared Service; a role that sets `All` explicitly keeps them. | v0.7.0, on any path that reaches v0.8.0 or later | [KEP-260](keps/260-leaderonly-service/README.md#upgrade-considerations) |
| Move a values file off the flat layout. Helm ignores keys it does not know, and the released v0.8.0 chart reads `controller.*` and `global.imagePullSecrets`, so a flat file, v0.8.0-alpha.2 or earlier, runs with the chart defaults. | v0.7.0 and earlier, whenever the path crosses chart v0.8.0 | [chart values](deploy/helm/rbgs/README.md#breaking-change-values-regrouped-in-chart-v080) |
| Plan a window for the Pod replacement that follows. The worker Pods of those roles are replaced, and a role on `RecreatePod`, or on the legacy `Recreate` spelling, also rebuilds its leader, so a single instance without surge has no leader meanwhile. The controller upgrade starts no rollout by itself: the rendered template change does, on the first reconcile after it. | v0.7.0, on any path that reaches v0.8.0 or later | [KEP-260](keps/260-leaderonly-service/README.md#upgrade-considerations) |
| Plan for a gang to lose its leader too. When a gang-scheduled role cannot update a Pod in place, the controller deletes every Pod of that instance, the leader included (`pkg/reconciler/roleinstance/sync/instance_scale.go`), so `InPlaceIfPossible` does not protect it; on a path from v0.7.0 with `sharedServiceSelection: All` the new worker `serviceName` is what makes the update in-place-impossible, so a single-instance role has no leader until the gang returns. | v0.7.0, on any path that reaches v0.8.0 or later | [KEP-260](keps/260-leaderonly-service/README.md#upgrade-considerations) |
| Check placement for a role that uses exclusive topology. v0.6.0 generates the selector from `group-unique-key` and v0.7.0 and v0.8.0 from `group-unique-hash`, so a path from any of them replaces those Pods, and a group sharing its topology domain with another RBG in the same namespace can leave a replacement Pending. A v0.6.0 `InstanceSet` role has no reconciler in v0.9.0, so its Pods only move through the migration guide's per-role handoff. | v0.6.0, v0.7.0, v0.8.0 | [exclusive topology](doc/features/exclusive-topology.md#existing-workloads) |
| Complete the migration guide, including removing the two v1alpha1-only CRDs, and drop `--enable-deprecated-workload-types` from any manager command line. The CRD removal has to wait for this hop: the guide needs v0.9.0 running, and deleting them earlier removes the `InstanceSet` objects the handoff still reads. | v0.9.0 | [migration guide](doc/migration-v1alpha1-to-v1alpha2.md), [deprecated workload types](#deprecated-workload-types) |

Two things are not about a single hop. The target release needs Kubernetes 1.28 or later, as
`doc/install.md` states, so an older control plane is upgraded first; the compatibility table above
lists the minimum for the release it names, not for this one. And what a hop preserves depends on
the role's `rolloutStrategy` and on which fields the revision changes, not on the change alone:
[`doc/features/update-strategy.md`](doc/features/update-strategy.md) lists the changes each
strategy applies in place and the ones that force a replacement. The worker `serviceName` change in
the table above is one of the latter, which is why the gang row warns that a single-instance role
has no leader meanwhile. A stateless role with `maxSurge` above zero can still lose an original
RoleInstance to a scale-in during a rollout.

The upgrade suite (`make test-e2e-upgrade`) can install v0.7.0, v0.8.0 or v0.9.0 as the
from-release; set `RBGS_FROM_GIT_TAG` to pick the hop. The v0.7.0 leg exercises both multi-hop
rewrites: the KEP-260 shared Service selector default and group-unique-hash to group-uid. The
v0.8.0 leg exercises the second only, because v0.8.0 already resolves the shared Service
selection to LeaderOnly but still derives the exclusive-topology selector from group-unique-hash.
Neither of those legs expects the discovery ConfigMap of a set child to change format: a
RoleBasedGroupSet child created before the KEP-576 annotation existed keeps its v1alpha1 content
format, which is what the KEP requires of an existing unannotated object. The guarantee is the
format and the membership phase 3 checks, not the bytes: another fixture can change content while
keeping the legacy format, as `fxLwp` does, because the older builders emit one address for its
single replica where the current one emits a component address per component. It is not about the
ConfigMap object either: the current controller adds the `group-name` label the older releases did
not write, so the metadata may change during the upgrade. Phase 3 checks the member count of every
stateful role of both set children, and phase 4 scales one of them -- `fxSet` -- and checks that
its ConfigMap keeps following the template without the format changing.

The v0.9.0 fixtures already use the expected shared Service names. On the first upgrade,
the controller adds `RoleInstanceSet.spec.sharedHeadlessService` to each set, increasing its
generation once without replacing Pods. It also backfills the `has-scaling-adapter` label
on the group with an enabled scaling adapter.

v0.9.0 selects Warmup nodes by the `kubernetes.io/hostname` label. The upgraded controller
interprets `nodeNames` as Node names. The test uses `Node_1`, a valid label value that fails
DNS-1123 subdomain validation. The controller reports `InvalidWarmupSpec` and deletes the
Warmup Pod. A value like `worker-1` passes validation and targets the Node named `worker-1`.

Run it against a disposable cluster with no existing RBG install: the suite installs and
uninstalls the chart itself, and its teardown deletes the RBG CRDs, so anything else in the
cluster that depends on them is not preserved.

The suite is not a substitute for the migration guide's prerequisite. Phase 2 keeps the
v1alpha1-only CRDs in place on purpose, verifies that the cutoff gate refuses the upgrade while
they are there, and then disables that gate so the compatibility run can proceed; the guide
requires those CRDs to be removed, and a cluster that has not done it is not an upgrade target.
What the legs cover is the stability of the v1alpha2 RoleInstanceSet workloads and their
objects across the hop, which is what a migrated cluster also runs.

---

## 🌐 Ecosystem Projects

The [rolebasedgroup](https://github.com/rolebasedgroup) GitHub organization hosts companion projects that extend RBG with autoscaling, CLI tooling, AI agent integration, and documentation:

| Project | Description |
|:--------|:------------|
| [**rbg-planner**](https://github.com/rolebasedgroup/rbg-planner) | Engine-agnostic, SLA-driven autoscaler for LLM inference on Kubernetes. Supports SGLang, vLLM, NVIDIA Dynamo via pluggable metrics adapters. Uses ARIMA-based load prediction and automatic SLA profiling to scale prefill/decode roles to meet TTFT/ITL latency targets. |
| [**inference-engine-runtime**](https://github.com/rolebasedgroup/inference-engine-runtime) | Python-based sidecar runtime for AI inference engines. Provides LoRA adapter management, unified Prometheus metrics, and distributed topology management for SGLang and vLLM engines. |
| [**inference-ext-cli**](https://github.com/rolebasedgroup/inference-ext-cli) | RBG CLI extension (`llmctl`) for LLM inference workload management. Provides service/model management, benchmark orchestration, automated parameter search (Optuna), convergence analysis, and web dashboards for experiment visualization. |
| [**rbg-agent-guide**](https://github.com/rolebasedgroup/rbg-agent-guide) | AI agent skill guides for RBG operations. Provides deployment skills for AI coding assistants (e.g., Claude Code) to help users deploy LLM models to Kubernetes using RBG CRD and CLI. |
| [**rolebasedgroup.github.io**](https://github.com/rolebasedgroup/rolebasedgroup.github.io) | Official RBG documentation website built with Docusaurus, deployed at [rolebasedgroup.github.io](https://rolebasedgroup.github.io). |

---

## 🤝 Contributing

We welcome contributions! See [CONTRIBUTING.md](CONTRIBUTING.md) for guidelines.

```shell
# Verify copyright headers
make copyright-check

# Add missing headers
make copyright-fix
```

---

## 💬 Community

| Channel | Link |
|:--------|:-----|
| **DingTalk** | [Join the RBG group](https://qr.dingtalk.com/action/joingroup?code=v1,k1,N8bfi1VlGU1QhfnwoF8kR4m7urpRZQuSvoMDTWz+tVxuRVJIwrSsXmL8oFqU5ajJ&_dt_no_comment=1&origin=11) |
| **Slack** | [#rbg channel](https://sgl-fru7574.slack.com/archives/C098X0LQZV5) |
| **Issues** | [GitHub Issues](https://github.com/sgl-project/rbg/issues) |
| **Discussions** | [Community Discussions](https://github.com/sgl-project/rbg/discussions) |

### 📜 Code of Conduct

This project follows the [Kubernetes Code of Conduct](doc/code-of-conduct.md).

---

## 🙏 Acknowledgment

RBG is inspired by and reuses code from [LeaderWorkerSet (LWS)](https://github.com/kubernetes-sigs/lws).
