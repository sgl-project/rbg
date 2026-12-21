# RoleBasedGroup (RBG) 中文文档 🚀

[English](./README.md) | 简体中文

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](https://github.com/sgl-project/rbg/blob/main/LICENSE)
[![GitHub release](https://img.shields.io/github/release/sgl-project/rbg.svg)](https://github.com/sgl-project/rbg/releases)
[![Go Report Card](https://goreportcard.com/badge/github.com/sgl-project/rbg)](https://goreportcard.com/report/github.com/sgl-project/rbg)
[![DingTalk](https://img.shields.io/badge/DingTalk-Join%20Group-0089FF?logo=dingtalk&logoColor=white)](https://qr.dingtalk.com/action/joingroup?code=v1,k1,N8bfi1VlGU1QhfnwoF8kR4m7urpRZQuSvoMDTWz+tVxuRVJIwrSsXmL8oFqU5ajJ&_dt_no_comment=1&origin=11)

> 🎯 一个 Kubernetes API，用于编排分布式、有状态的 AI 推理工作负载，支持**多角色协同**和**内置服务发现**。

**🌐 官方网站**: [rolebasedgroup.github.io](https://rolebasedgroup.github.io)

---

## 🏗️ 架构图

![RBG 架构图](doc/rbg-structure.png)

---

## 📰 最新动态

| 日期 | 版本 | 亮点 |
|:----:|:----:|:-----|
| 2026-06-11 | [v0.7.0](https://github.com/sgl-project/rbg/releases/tag/v0.7.0) | `v1alpha2` API 正式发布、转换 webhook、CLI 多节点 LLM 服务、Pod 端口分配器、协同策略、gang 调度 |
| 2026-02-18 | [v0.6.0](https://github.com/sgl-project/rbg/releases/tag/v0.6.0) | 协同伸缩、有状态 InstanceSet |
| 2025-12-03 | [v0.5.0](https://github.com/sgl-project/rbg/releases/tag/v0.5.0) | 原生 InstanceSet、原地更新、Mooncake 集成 |
| 2025-09-23 | [v0.4.0](https://github.com/sgl-project/rbg/releases/tag/v0.4.0) | RBGS 伸缩、Volcano podgroup 支持 |

---

## 🤔 为什么需要 RBG？

传统的 Kubernetes 原语（StatefulSet / Deployment）难以支持 LLM 推理服务：

| 挑战 | 描述 |
|:----:|:-----|
| 多角色拓扑 | gateway → router → prefill → decode |
| 性能敏感 | GPU/网络拓扑至关重要 |
| 原子操作 | 跨角色的部署、升级、扩缩容、故障恢复 |

**RBG** 将推理服务视为一个**基于角色的组**——具备拓扑结构、有状态、可协同的多角色有机体，作为整体单元管理。

---

## 🎯 核心概念

| 概念 | 描述 |
|:-----|:-----|
| **角色 (Role)** | 基础调度与发布单元。每个角色（prefill、decode）拥有独立的配置、生命周期和策略。 |
| **角色组 (RoleBasedGroup)** | 多个角色构成的一个逻辑服务（例如一次 LLM 推理部署）。 |
| **角色实例 (RoleInstance)** | Pod 集合，生命周期紧密绑定。支持原地更新，控制 Pod 组的升级与状态。 |
| **协同策略 (CoordinatedPolicy)** | 独立 CRD，用于跨角色协同操作。控制滚动更新与伸缩期间的 `maxSkew` 和 `progression`。 |

---

## ✨ 核心特性 — SCOPE

| 能力 | 描述 |
|:-----|:-----|
| **稳定 (Stable)** | 唯一 RoleID 注入，拓扑感知确定性运维 |
| **协同 (Coordination)** | 跨角色策略引擎：部署配对、协同升级、联动恢复 |
| **编排 (Orchestration)** | 角色依赖、精确启动顺序、拓扑自感知服务发现 |
| **性能 (Performance)** | 硬件亲和性调度：GPU-NVLink → PCIe → RDMA → VPC |
| **可扩展 (Extensible)** | 声明式 API 与插件机制，适配未来架构 |

---

## 🚀 快速开始

### 📦 安装

从 [GitHub Releases](https://github.com/sgl-project/rbg/releases) 安装（最新版本）：

```shell
VERSION=$(curl -sL https://api.github.com/repos/sgl-project/rbg/releases/latest | grep '"tag_name"' | sed -E 's/.*"v([^"]+)".*/\1/')
helm upgrade --install rbgs https://github.com/sgl-project/rbg/releases/download/v$VERSION/rbgs-$VERSION.tgz \
            --namespace rbgs-system --create-namespace --wait
```

详细安装说明请参考 [安装指南](doc/install.md)。

#### 已弃用的 workload 类型

`v0.10.0` 移除 `v1alpha1` API 与弃用的 workload 类型。控制器只服务
`workloads.x-k8s.io/v1alpha2` API 面，所有 role 必须使用
`workloads.x-k8s.io/v1alpha2/RoleInstanceSet`。从 v0.9 或更早版本升级的
集群上，残留的 v1alpha1-only Instance/InstanceSet CRD 在 operator 手工
删除之前仍会 serve `v1alpha1`（见迁移指南）。

升级前请先完成迁移指南：控制器只 reconcile v0.10 API 面，不会检查集群
是如何到达当前状态的。

`--enable-deprecated-workload-types` 已删除：控制器启动会拒绝未知参数，升级前
请更新命令行。Chart 不再声明 `controller.deprecatedWorkloadTypes`；Helm 会忽略
未知 values。控制器不再持有旧 workload 的 RBAC，也不再 reconcile 或清理这些
workload；可选的 Pod label 迁移 hook 复用控制器的 ServiceAccount，只扫描并标记带
legacy RBG label 的 Pod，不需要额外授权。

请阅读[手工 v1alpha1 到 v1alpha2 迁移指南](doc/zh/migration-v1alpha1-to-v1alpha2.md)，其中包含 role 盘点、逐 role rollout、RoleBasedGroupSet 顺序、回滚、InstanceSet 清理和存储版本迁移。

### 🎮 快速示例

部署一个基础 RoleBasedGroup，包含两个角色和启动依赖：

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
      dependencies: ["frontend"]  # backend 在 frontend 就绪后启动
      standalonePattern:
        template:
          spec:
            containers:
              - name: nginx
                image: nginx:1.14.1
                ports:
                  - containerPort: 8080
```

### 部署模式

| 模式 | 用途 | 描述 |
|:-----|:-----|:-----|
| **standalonePattern** | 单机部署 | 单 pod 每实例 |
| **leaderWorkerPattern** | 多机分布式部署 | Leader + workers 用于张量并行 |

### RoleTemplates

使用可复用模板减少配置重复：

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
          patch:  # 角色特定覆盖配置
            spec:
              containers:
                - name: nginx
                  resources:
                    requests:
                      memory: "128Mi"
```

---

## 🖥️ CLI 工具

kubectl-rbg 是管理 RBG 资源和 LLM 部署的 CLI 工具。

### 安装

```shell
# 从源码构建
make build-cli
chmod +x bin/kubectl-rbg
sudo mv bin/kubectl-rbg /usr/local/bin/
```

---

## 🧠 推理示例

### Prefill/Decode 解耦部署

`examples/inference/` 目录下的 SGLang PD 解耦示例：

| 示例 | 模式 | 说明 |
|:-----|:-----|:-----|
| [pd-disagg-standalone.yaml](examples/inference/pd-disagg-standalone.yaml) | standalonePattern | 单 pod 每角色，适用于单 GPU 实例 |
| [pd-disagg-leader-worker.yaml](examples/inference/pd-disagg-leader-worker.yaml) | leaderWorkerPattern | decode 角色 Multi-GPU 张量并行 |

### 聚合推理

SGLang 聚合推理示例：

| 示例 | 模式 | 说明 |
|:-----|:-----|:-----|
| [agg-standalone.yaml](examples/inference/agg-standalone.yaml) | standalonePattern | 单 GPU 聚合推理 |
| [agg-leader-worker.yaml](examples/inference/agg-leader-worker.yaml) | leaderWorkerPattern | 多 GPU 张量并行 |

---

## 🔗 生态集成

RBG 集成生态组件用于生产级 LLM 推理：

### NVIDIA Dynamo

[NVIDIA Dynamo](https://github.com/ai-dynamo/dynamo) 是开源的数据中心级推理栈，作为推理引擎（如 vLLM、SGLang）之上的编排层，协调多节点 AI 工作负载：

| 示例 | 说明 |
|:-----|:-----|
| [dynamo/pd-disagg.yaml](examples/inference/ecosystem/dynamo/pd-disagg.yaml) | Dynamo SGLang 运行时 PD 解耦部署 |
| [dynamo/pd-disagg-multi-nodes.yaml](examples/inference/ecosystem/dynamo/pd-disagg-multi-nodes.yaml) | 多节点 PD 解耦部署 |
| [dynamo/agg.yaml](examples/inference/ecosystem/dynamo/agg.yaml) | Dynamo 聚合推理 |
| [dynamo/agg-multi-nodes.yaml](examples/inference/ecosystem/dynamo/agg-multi-nodes.yaml) | 多节点聚合推理 |

### Mooncake

[Mooncake](https://github.com/kvcache-ai/Mooncake) 采用解耦架构用于 LLM 推理服务，为分布式推理提供 KV 缓存传输与复用：

| 示例 | 说明 |
|:-----|:-----|
| [mooncake-store/pd-disagg-kvcache-reuse-with-mooncake.yaml](examples/inference/ecosystem/mooncake/mooncake-store/pd-disagg-kvcache-reuse-with-mooncake.yaml) | PD 解耦 KV 缓存复用 |
| [mooncake-store/agg-kvcache-reuse-with-mooncake.yaml](examples/inference/ecosystem/mooncake/mooncake-store/agg-kvcache-reuse-with-mooncake.yaml) | 聚合推理 KV 缓存复用 |
| [mooncake-transfer-engine/sgl-pd-disagg-with-mooncake-te.yaml](examples/inference/ecosystem/mooncake/mooncake-transfer-engine/sgl-pd-disagg-with-mooncake-te.yaml) | SGLang PD 解耦传输引擎 |
| [mooncake-transfer-engine/vllm-pd-disagg-with-mooncake-te.yaml](examples/inference/ecosystem/mooncake/mooncake-transfer-engine/vllm-pd-disagg-with-mooncake-te.yaml) | vLLM PD 解耦传输引擎 |

---

## 📂 示例目录

### 🧱 基础示例 (`examples/basic/`)

| 路径 | 说明 |
|:-----|:-----|
| `rbg/base.yaml` | 基础 RoleBasedGroup 配置，演示角色依赖 |
| `rbg/dependency/` | 角色依赖配置示例 |
| `rbg/patterns/` | 部署模式：standalone、leader-worker、custom-components |
| `rbg/scheduling/` | Gang 调度：Volcano、scheduler-plugins |
| `rbg/update-strategy/` | 滚动更新，支持分区控制 |
| `rbg/restart-policy/` | 重启策略配置 |
| `rbg/scaling/` | 伸缩适配器，支持 HPA 集成 |
| `rbg/role-template/` | RoleTemplates 模板复用配置 |
| `coordinated-policy/` | 协同滚动更新与伸缩策略 |
| `engine-runtime/` | 引擎运行时配置 |

### 🧠 推理示例 (`examples/inference/`)

| 路径 | 说明 |
|:-----|:-----|
| `agg-standalone.yaml` | 聚合 SGLang 部署（standalone 模式） |
| `agg-leader-worker.yaml` | 聚合部署（leader-worker 模式） |
| `pd-disagg-standalone.yaml` | Prefill/Decode 解耦（standalone） |
| `pd-disagg-leader-worker.yaml` | Prefill/Decode 解耦（leader-worker） |
| `ecosystem/` | NATS、etcd、Dynamo、Mooncake 集成 |
| `ecosystem/dynamo/` | NVIDIA Dynamo 运行时示例 |
| `ecosystem/mooncake/` | Mooncake KV cache 传输引擎 |

---

## 📚 文档

| 来源 | 链接 |
|:-----|:-----|
| **官方文档** | [rolebasedgroup.github.io](https://rolebasedgroup.github.io) |
| **本地文档** | [doc/TOC.md](doc/TOC.md) |

### 版本兼容性

| RBG 版本 | Kubernetes | LeaderWorkerSet |
|:---------|:----------:|:---------------:|
| v0.7.0 | >=v1.22.x | 不依赖 |
| v0.6.0 | >=v1.28.x | >=v0.7.0 |
| v0.5.0 | >=v1.28.x | >=v0.6.0 |
| v0.4.0 | >=v1.28.x | >=v0.7.0 |

### 支持的升级路径

升级到 v0.10.0 支持的来源版本是 **v0.9.0，并已完成
[v1alpha1 到 v1alpha2 迁移指南](doc/migration-v1alpha1-to-v1alpha2.md)**。安装于 v0.7.0 或
v0.8.0 且已完成迁移的集群可以直接升级；尚未完成的集群，包括 v0.6.0 及更早版本（其中没有
`RoleInstanceSet`），请先升级到 v0.9.0，再升级到 v0.10.0。

下面每一条升级路径都先满足一个前提：目标版本需要 Kubernetes 1.28 或更高版本（见 `doc/install.md`），
控制面低于该版本时请先升级，因为上表中的版本是各发行版本自身的最低要求，不是本版本的要求。

仍在使用 chart 扁平 values 结构（v0.8.0-alpha.2 及更早版本）的安装，在升级前还需要迁移 values
文件。Helm 会忽略它不认识的键，仍在顶层设置 `image.repository`、`imagePullSecrets`、
`portAllocator.enabled` 或 `schedulerName` 的 values 文件会静默地按 chart 默认值运行。正式发布的
v0.8.0 chart 已经改用 `controller.*` 和 `global.imagePullSecrets`，因此这只会影响从 v0.7.0 或更早
版本开始的升级路径，新旧对照表见
[chart README](deploy/helm/rbgs/README.md#breaking-change-values-regrouped-in-chart-v080)。

#### 离开 v0.6.0 或 v0.7.0 之前

- 检查来自 v0.6.0 的集群遗留的工作负载清单。该版本的 Deployment 带有
  `rolebasedgroup.workloads.x-k8s.io/name` 标签，而 v0.9.0 的 Deployment 缓存和
  `CleanupOrphanedWorkloads` 按 `rbg.workloads.x-k8s.io/group-name` 选择，迁移指南里的 Pod 选择器
  也使用较新的标签。请逐个检查工作负载的标签和 owner reference，并在继续升级到 v0.10.0 之前确认旧的
  底层工作负载已经消失，否则它的角色改为 RoleInstanceSet 之后，旧对象可能逃出清单和清理。
- 对使用独占拓扑的角色确认替换的 Pod 能够被调度。v0.6.0 用
  `rolebasedgroup.workloads.x-k8s.io/group-unique-key` 生成选择器，v0.7.0 用
  `rbg.workloads.x-k8s.io/group-unique-hash`；两者都会在这一跳迁移为 group-uid 键并重建这些 Pod，
  包括正在运行的 Pod，而如果某个组与同一命名空间中的另一个 RBG 共用拓扑域，替换的 Pod 可能一直处于
  Pending，单副本角色会因此不可用。这种自动替换只覆盖 RoleInstanceSet 角色：v1alpha1 的 InstanceSet
  角色在 v0.9.0 中没有对应的控制器，需要按迁移指南手工交接。参见
  [独占拓扑对既有工作负载的说明](doc/features/exclusive-topology.md#existing-workloads)。

#### 离开 v0.7.0 之前

- 对每个依赖 worker 地址的 `RoleInstanceSet` `leaderWorkerPattern` 角色设置
  `sharedServiceSelection: All`。从 v0.8.0 起，未设置该字段会解析为 `LeaderOnly`，worker Pod 的 IP
  将从共享 Service 的 DNS 记录和 EndpointSlice 中移除，而 Pod 仍在运行，也就是说端点在这一跳就会
  消失。参见 [KEP-260 升级注意事项](keps/260-leaderonly-service/README.md#upgrade-considerations)。
- 为 Pod 重建安排窗口。集群仍在 v0.7.0 时设置 `All` 不会改变 worker 模板，因为该版本即使在 `All`
  下也不会为 worker 组件渲染 `serviceName`；这些角色的 worker Pod 会在这一跳被重建。设置了
  `rollingUpdate.type: RecreatePod`，或使用旧写法 `Recreate`（两个目标版本都会把它规范化为
  `RecreatePod`）的角色还会失去 leader，只运行一个实例且没有 surge 的角色在 Pod 重建期间没有
  leader。在 v0.9.0 控制器上，这意味着整个 RoleInstance 被删除并重建；直接升级到 v0.10.0 则保留
  RoleInstance，只重建其成员 Pod，除非该角色保留了旧的 `spec.lifecycle`，或改变了组件名、组件数量、
  角色类型或端口配置。即使满足这些条件，`maxSurge` 大于零的无状态角色保证也更弱：滚动期间的缩容可能
  删除原有的 RoleInstance，窗口大小也要把这一点算进去。

#### 离开 v0.8.0 之前

- 对使用独占拓扑的角色确认调度。这一跳仍会迁移 `group-unique-hash` 选择器并重建这些 Pod，风险与上
  一条相同。共享 Service 的选择器在这里已经是 `LeaderOnly`，worker 端点已在上一跳消失。

#### 离开 v0.9.0 之前

- 在这一跳完成 [v1alpha1 到 v1alpha2 迁移指南](doc/migration-v1alpha1-to-v1alpha2.md)，包括删除两个只
  提供 v1alpha1 的 CRD。它必须在这里完成而不是更早：指南要求 v0.9.0 已经在运行，而提前删除这些 CRD
  会连同迁移仍需读取的旧 `InstanceSet` 对象一起删除。
- 自行管理控制器启动参数的安装，还需要在启动 v0.10.0 之前去掉
  `--enable-deprecated-workload-types`：新版本会拒绝未知参数，命令行里仍然带着它就无法启动。参见
  [已弃用的 workload 类型](#已弃用的-workload-类型)。
- 除此之外没有别的。这一跳写入的是当前选择器，不改变任何工作负载模板。

升级测试套件（`make test-e2e-upgrade`）可以选择 v0.7.0、v0.8.0 或 v0.9.0 作为来源版本，
通过 `RBGS_FROM_GIT_TAG` 指定。v0.7.0 这一跳会触发两项多跳改写：KEP-260 共享 Service
选择器默认值、group-unique-hash 改为 group-uid。v0.8.0 这一跳只触发后一项，因为 v0.8.0 已经
把共享 Service 的选择解析为 LeaderOnly，但仍然用 group-unique-hash 生成独占拓扑的选择器。
这两跳都不期望 set 子对象的 discovery ConfigMap 改变格式：在 KEP-576 注解出现之前创建的
RoleBasedGroupSet 子对象会保留其 v1alpha1 内容格式，这正是该 KEP 对既有未标注对象的要求。
这里保证的是格式，以及阶段 3 检查的成员关系，而不是内容本身：其他 fixture 可以在保持旧格式的
同时改变内容，例如 `fxLwp` 只有一个副本、两个组件，旧版本 builder 只生成一个地址，而当前版本
为每个组件生成一个地址。这也不是针对 ConfigMap 对象本身：当前控制器会补上旧版本没有写入的
`group-name` 标签，因此升级过程中其元数据可能变化。阶段 3 检查两个 set 子对象中每个有状态角色
的成员数量，阶段 4 只对 `fxSet` 执行扩容，并检查其 ConfigMap 继续跟随模板且格式未发生变化。
v0.9.0 这一跳不触发其中任何一项：它是生产升级路径，用于验证升级后不会移动任何工作负载
（仅回填 has-scaling-adapter 标签）。

请在一个可丢弃、且没有既有 RBG 安装的集群上运行：测试套件会自行安装和卸载 chart，并在清理阶段
删除 RBG 的 CRD，因此集群中依赖这些 CRD 的其他内容不会被保留。

测试套件不能替代迁移指南中的前置条件。阶段 2 会刻意保留只提供 v1alpha1 的 CRD，先验证
cutoff 校验会拒绝升级，然后关闭该校验，让兼容性测试得以继续；而迁移指南要求删除这些 CRD，
未完成该步骤的集群不是升级对象。各跳验证的是 v1alpha2 RoleInstanceSet 工作负载及其对象在
升级过程中的稳定性，这也是已完成迁移的集群实际运行的内容。

---

## 🌐 生态项目

[rolebasedgroup](https://github.com/rolebasedgroup) GitHub 组织托管了一系列配套项目，为 RBG 提供自动伸缩、CLI 工具、AI Agent 集成和文档支持：

| 项目 | 说明 |
|:-----|:-----|
| [**rbg-planner**](https://github.com/rolebasedgroup/rbg-planner) | 引擎无关的 SLA 驱动 LLM 推理自动伸缩器。通过可插拔指标适配器支持 SGLang、vLLM、NVIDIA Dynamo，基于 ARIMA 负载预测和自动 SLA 画像，扩缩 prefill/decode 角色以满足 TTFT/ITL 延迟目标。 |
| [**inference-engine-runtime**](https://github.com/rolebasedgroup/inference-engine-runtime) | Python 推理引擎 Sidecar 运行时。为 SGLang 和 vLLM 引擎提供 LoRA 适配器管理、统一 Prometheus 指标及分布式拓扑管理。 |
| [**inference-ext-cli**](https://github.com/rolebasedgroup/inference-ext-cli) | RBG CLI 扩展（`llmctl`），用于 LLM 推理工作负载管理。提供服务/模型管理、基准测试编排、自动参数搜索（Optuna）、收敛分析及实验可视化 Web 面板。 |
| [**rbg-agent-guide**](https://github.com/rolebasedgroup/rbg-agent-guide) | RBG 运维 AI Agent 技能指南。为 AI 编程助手（如 Claude Code）提供部署技能，帮助用户通过 RBG CRD 和 CLI 将 LLM 模型部署到 Kubernetes。 |
| [**rolebasedgroup.github.io**](https://github.com/rolebasedgroup/rolebasedgroup.github.io) | RBG 官方文档网站，基于 Docusaurus 构建，部署于 [rolebasedgroup.github.io](https://rolebasedgroup.github.io)。 |

---

## 🤝 参与贡献

欢迎通过 Issue 和 PR 参与贡献！详见 [贡献指南](CONTRIBUTING.md)。

```shell
# 校验版权头
make copyright-check

# 自动补全版权头
make copyright-fix
```

---

## 💬 社区

| 渠道 | 链接 |
|:-----|:-----|
| **钉钉** | [加入 RBG 社区群](https://qr.dingtalk.com/action/joingroup?code=v1,k1,N8bfi1VlGU1QhfnwoF8kR4m7urpRZQuSvoMDTWz+tVxuRVJIwrSsXmL8oFqU5ajJ&_dt_no_comment=1&origin=11) |
| **Slack** | [#rbg 频道](https://sgl-fru7574.slack.com/archives/C098X0LQZV5) |
| **Issues** | [GitHub Issues](https://github.com/sgl-project/rbg/issues) |
| **Discussions** | [社区讨论](https://github.com/sgl-project/rbg/discussions) |

### 📜 行为准则

本项目遵循 [Kubernetes 行为准则](doc/code-of-conduct.md)。

---

## 🙏 致谢

RBG 受 [LeaderWorkerSet (LWS)](https://github.com/kubernetes-sigs/lws) 启发并复用了部分代码。
