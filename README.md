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

#### Deprecated workload types

The `v1alpha1` API and the `Deployment` / `StatefulSet` / `LeaderWorkerSet` workload types are on
their way out, superseded by `v1alpha2` and `RoleInstanceSet`. The v1alpha1 `InstanceSet` selector is
deprecated too, but it has had no reconciler since v0.7.0. The chart value
`controller.deprecatedWorkloadTypes.enabled` (controller flag
`--enable-deprecated-workload-types`) selects which of the two worlds the controller serves:

| Value | Behaviour |
|:------|:----------|
| `true` (chart default) | Compatibility mode: both `v1alpha1` and `v1alpha2` control logic stay active. Roles that already use a deprecated workload type keep reconciling (except the v1alpha1 `InstanceSet`), while **new** uses are rejected (including switching between deprecated types) — migrate those roles to `RoleInstanceSet`. |
| `false` | Strict mode: the controller refuses the deprecated workload types outright — no RBAC is granted for them, none of them are watched, and the validating webhook rejects every create and update whose roles use one. |

Every `v1alpha1` request returns a deprecation warning; `v1alpha1` will be removed in `0.10.0`.

Choose by whether the cluster still has deprecated roles:

- **New installation**: use `false`. This is the recommended starting point; only `RoleInstanceSet` is accepted, with the constraint enforced by the controller rather than by convention.
- **Upgraded cluster with migration complete**: use `false` — no deprecated roles remain, reconciliation has finished, and old RBG-owned workloads are deleted.
- **Upgraded cluster with deprecated roles**: keep `true` until those roles are migrated to `RoleInstanceSet`, reconciliation completes, and the old RBG-owned workloads are deleted; then switch to `false`. While `true`, the controller keeps RBAC, watches, and orphan cleanup for `Deployment`, `StatefulSet`, and `LeaderWorkerSet` so those remaining roles stay reconcilable.

See the [manual v1alpha1-to-v1alpha2 migration guide](doc/migration-v1alpha1-to-v1alpha2.md) for role inventory, per-role rollout, RoleBasedGroupSet ordering, rollback, InstanceSet cleanup, and storage-version migration.

> **v1alpha1 defaults to a deprecated workload type.** The `v1alpha1` schema defaults
> `spec.roles[].workload` to `apps/v1 StatefulSet`, so a new `v1alpha1` object that never mentions
> `workload` is rejected **in both modes**. To submit `v1alpha1`, set
> `workload: {apiVersion: workloads.x-k8s.io/v1alpha2, kind: RoleInstanceSet}` on every role; prefer
> submitting the object as `v1alpha2`, where `RoleInstanceSet` is already the default.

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
cluster older than v0.9.0 upgrades to v0.9.0 first and then to v0.10.0.

The upgrade suite (`make test-e2e-upgrade`) can install v0.7.0, v0.8.0 or v0.9.0 as the
from-release; set `RBGS_FROM_GIT_TAG` to pick the hop. The v0.7.0 leg exercises all three
multi-hop rewrites: the KEP-260 shared Service selector default, the KEP-576 discovery
ConfigMap rewrite, and group-unique-hash to group-uid. The v0.8.0 leg exercises the last two
only, because v0.8.0 already resolves the shared Service selection to LeaderOnly but still
writes the discovery ConfigMap the old way and still derives the exclusive-topology selector
from group-unique-hash. The v0.9.0 leg exercises none of them: it is the production hop and
asserts that the upgrade moves nothing on a cluster that has completed the migration.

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
