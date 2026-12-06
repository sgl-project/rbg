# KEP-653：调度增强：Koordinator 后端与网络拓扑感知调度

[English](README.md) | 简体中文

<!-- toc -->
- [KEP-653：调度增强：Koordinator 后端与网络拓扑感知调度](#kep-653调度增强koordinator-后端与网络拓扑感知调度)
  - [发布签核清单](#发布签核清单)
  - [摘要](#摘要)
  - [动机](#动机)
    - [背景](#背景)
      - [当前调度集成](#当前调度集成)
      - [Koordinator 现状](#koordinator-现状)
      - [网络拓扑现状](#网络拓扑现状)
    - [目标](#目标)
    - [非目标](#非目标)
  - [方案](#方案)
    - [用户故事（可选）](#用户故事可选)
      - [故事 1：Koordinator 集群上的 Gang 调度](#故事-1koordinator-集群上的-gang-调度)
      - [故事 2：基于 RDMA 的 PD 分离推理](#故事-2基于-rdma-的-pd-分离推理)
      - [故事 3：尽力而为的局部性](#故事-3尽力而为的局部性)
    - [备注、约束与注意事项（可选）](#备注约束与注意事项可选)
    - [风险与缓解](#风险与缓解)
  - [设计细节](#设计细节)
    - [总览](#总览)
    - [第一部分：Koordinator 后端](#第一部分koordinator-后端)
      - [后端选择](#后端选择)
      - [PodGroup 形态](#podgroup-形态)
      - [字段映射](#字段映射)
      - [按角色最小副本](#按角色最小副本)
      - [PodGroup 生命周期](#podgroup-生命周期)
      - [Go 类型](#go-类型)
      - [与 scheduler-plugins 后端的关系](#与-scheduler-plugins-后端的关系)
    - [第二部分：网络拓扑感知调度](#第二部分网络拓扑感知调度)
      - [API](#api)
      - [准入校验](#准入校验)
      - [能力矩阵](#能力矩阵)
      - [Volcano 转换](#volcano-转换)
      - [Koordinator 转换](#koordinator-转换)
    - [控制器流程](#控制器流程)
    - [失败处理与状态](#失败处理与状态)
    - [渲染与升级安全](#渲染与升级安全)
    - [Chart、清单与 RBAC](#chart清单与-rbac)
    - [Alpha 期间待验证事项](#alpha-期间待验证事项)
    - [测试计划](#测试计划)
      - [前置测试更新](#前置测试更新)
      - [单元测试](#单元测试)
      - [集成测试](#集成测试)
      - [e2e 测试](#e2e-测试)
    - [毕业标准](#毕业标准)
      - [Alpha](#alpha)
      - [Beta](#beta)
      - [GA](#ga)
    - [升级 / 降级策略](#升级--降级策略)
    - [版本偏差策略](#版本偏差策略)
  - [生产就绪评审问卷](#生产就绪评审问卷)
    - [功能启用与回滚](#功能启用与回滚)
    - [发布、升级与回滚规划](#发布升级与回滚规划)
    - [监控要求](#监控要求)
    - [依赖](#依赖)
    - [可扩展性](#可扩展性)
    - [故障排查](#故障排查)
  - [实现历史](#实现历史)
  - [缺点](#缺点)
  - [备选方案](#备选方案)
  - [所需基础设施（可选）](#所需基础设施可选)
<!-- /toc -->

## 发布签核清单

标记 `(R)` 的条目必须在本增强纳入某个发布之前完成。

- [ ] (R) 发布里程碑中的增强 issue 链接到本 KEP
      （[#653](https://github.com/sgl-project/rbg/issues/653)，"Scheduling Enhancement"）。
- [ ] (R) KEP approver 已批准 KEP 状态为 `implementable`。
- [ ] (R) 设计细节已记录。
- [ ] (R) 测试计划已就位。
- [ ] (R) 毕业标准已就位。
- [ ] (R) 生产就绪评审已完成。
- [ ] (R) 生产就绪评审已批准。
- [ ] 实现历史已更新。
- [ ] 面向用户的文档已编写。
- [ ] 配套文档已编写。

## 摘要

本 KEP 落地 v0.10.0 路线图（[#653](https://github.com/sgl-project/rbg/issues/653)）
中的 "Scheduling Enhancement" 一项，分两部分：

1. **Koordinator 后端。** 新增第三个 `GangScheduler` 实现，通过
   `--scheduler-name=koordinator` 选用。它创建 koord-scheduler 真正读取的
   PodGroup（`scheduling.sigs.k8s.io/v1alpha1`），每个 gang 覆盖的角色一个，
   并把它们捆绑成一个 Koordinator GangGroup。支持 all-or-nothing gang；对单 Pod
   的角色实例，还支持按角色最小副本。
2. **网络拓扑感知调度。** 在 `CoordinatedPolicy` 中新增与后端无关的
   `scheduling.networkTopology` 策略。它约束 gang 在集群网络层级（如 spine、
   block、NVLink 域）中的落点，分两种作用域：整个 gang（`group`）和每个角色实例
   （`instance`），每种都可以是 `Required` 或 `Preferred`。控制器把它翻译为
   Volcano PodGroup 的 `networkTopology` 字段，以及 Koordinator 的
   `gang.scheduling.koordinator.sh/network-topology-spec` 注解。

两部分都需要显式开启。对两者都没用到的 RoleBasedGroup，控制器升级不带来任何变化：
Pod 模板不变，revision hash 不变，PodGroup 也不变。

## 动机

### 背景

#### 当前调度集成

| 方面 | `main` 上的现状 |
|---|---|
| 后端抽象 | `pkg/scheduler/gang_scheduler.go` 中的 `GangScheduler`，含 `ReconcilePodGroup` 和 `InjectPodSchedulingFields` |
| 后端 | `scheduler-plugins`（`pkg/scheduler/k8s-scheduler-plugin/`，PodGroup 为 `scheduling.x-k8s.io/v1alpha1`）和 `volcano`（`pkg/scheduler/volcano/`，PodGroup 为 `scheduling.volcano.sh/v1beta1`） |
| 后端选择 | 进程级 flag `--scheduler-name`（`cmd/rbgs/main.go`），默认 `scheduler-plugins`；Helm 为 `controller.features.gangScheduling.schedulerName` |
| API | `CoordinatedPolicy.spec.policies[].strategy.scheduling.gang`（`api/workloads/v1alpha2/coordinatedpolicy_types.go`）；旧注解 `rbg.workloads.x-k8s.io/group-gang-scheduling` |
| 策略解析 | `pkg/scheduler/common/gang_strategy.go` 中的 `common.ResolveGangStrategy` / `common.MergeGangStrategies` |
| 准入 | `api/workloads/v1alpha2/coordinatedpolicy_validation.go` 中的 `ValidateCoordinatedPolicyGang`，只接收一个能力位（`perRoleGangMinimumsSupported`，仅 Volcano 为 true） |
| 失败呈现 | `IncompatibleGangConfigError` → `GangConfigured=False` / reason `IncompatibleGangConfig`，事件只在状态变化时发出，`RequeueAfter: 5m`（`internal/controller/workloads/rolebasedgroup_controller.go`） |

KEP-430 描述了这套设计。本 KEP 在其上扩展，并沿用它的规则：后端按进程选择；策略在
准入阶段做自包含校验；跨对象规则在 reconcile 阶段校验。

#### Koordinator 现状

RBG 目前没有 Koordinator 后端。`scheduler-plugins` 后端会设置
`pod-group.scheduling.sigs.k8s.io/name`，`doc/reference/variables.md` 称它由
Koordinator 读取，但这并不能让 `koord-scheduler` 跑通 gang：

- RBG 创建的是 `podgroups.scheduling.x-k8s.io`，而 `koord-scheduler` 读取的是
  `podgroups.scheduling.sigs.k8s.io`，并通过标签 `pod-group.scheduling.sigs.k8s.io`
  匹配 Pod。
- 在只装了 Koordinator 的集群上，reconcile 会因缺少 `podgroups.scheduling.x-k8s.io`
  失败，不会创建任何 Pod。
- 即使补装该 CRD，RBG 打的标签也会走 Koordinator 的 Pod 注解 gang 路径，而 Pod 上没有
  最小成员数，`koord-scheduler` 会在 `PreEnqueue` 阶段以 `gang has not init` 拒绝
  Pod，Pod 一直 Pending 且没有任何事件。

Koordinator 是 AI 负载常用的调度器，提供 GangGroup、作业级抢占、网络拓扑感知放置、
GPU/RDMA 联合分配和 ElasticQuota。Koordinator 集群上的 RBG 用户目前完全用不了 RBG
的 gang 调度。

#### 网络拓扑现状

RBG 有两个与放置相关的能力，都不建模多层网络：

| 能力 | 机制 | 局限 |
|---|---|---|
| 独占拓扑（`rbg.workloads.x-k8s.io/group-exclusive-topology`） | 在单个 `topologyKey` 上的必选 Pod 亲和加反亲和，渲染进 Pod 模板（`pkg/reconciler/pod_reconciler.go` 的 `setExclusiveAffinities`） | 只有一层；总是必选；总是 1:1 独占（其他 group 不能进入该域）；Pod 级调度器逐个检查 Pod，无法选出能装下整组的域（装箱） |
| 原地调度（KEP-351） | 指向原节点的节点亲和（`pkg/reconciler/roleinstance/sync/node_binding.go`） | 只到节点级，解决的是复用，不是局部性 |

LLM 推理有两类不同的局部性需求：

1. **角色实例内部。** 多节点张量并行或流水线并行实例（`leaderWorkerPattern`、
   `customComponentsPattern`）每个 token 都要交换激活值，其 Pod 应位于最紧的域：
   同一 NVLink 域、同一 leaf 交换机或同一 block。
2. **跨角色。** PD 分离部署中，prefill 实例通过 RDMA（例如借助 Mooncake）向
   decode 实例传 KV cache。两个角色应位于同一 spine 下，而每个实例仍可落在其下任意
   block。

要做对这件事，调度器必须看到整个 gang，并选出能容纳全部 Pod 的域，也就是要用
gang 感知调度器自己的拓扑模型：Volcano 的 HyperNode，或 Koordinator 的
`ClusterNetworkTopology`。靠给每个 Pod 渲染亲和规则做不到。

### 目标

1. 新增 `koordinator` gang 调度后端，PodGroup 生命周期保证与现有后端一致：创建、
   更新、删除、收养同 spec 的孤儿对象、拒绝外来 PodGroup。
2. 在 Koordinator 上支持 all-or-nothing gang；在 Koordinator 能安全执行的前提下支持
   按角色最小副本。
3. 在 `CoordinatedPolicy` 中新增与后端无关的网络拓扑策略，含 `group` 和 `instance`
   两种作用域，每种可为 `Required` 或 `Preferred`。
4. 翻译到 Volcano（group 与 instance 作用域）和 Koordinator（Alpha 只支持 group）。
5. 在准入阶段拒绝不支持的组合；准入看不到的情况保留运行时兜底，复用 `GangConfigured`。
6. 升级时对既有对象零改动。

### 非目标

1. 实现调度器，或发现拓扑（给节点打标签、编写 HyperNode 或
   `ClusterNetworkTopology`）。管理员可用 NVIDIA topograph、Volcano HyperNode 自动
   发现等工具完成。
2. 修改 `scheduler-plugins` 后端：它的标签、它的 PodGroup 组，以及它在任何集群上的
   行为。
3. 为 `scheduler-plugins` 后端提供网络拓扑。它的 PodGroup 没有拓扑 API。
4. 封装 Koordinator 的其他能力：ElasticQuota、Koord-Queue、NUMA
   （`scheduling.koordinator.sh/numa-topology-spec`）、设备拓扑
   （`scheduling.koordinator.sh/device-allocate-hint`）或预留。用户在角色模板中设置，
   RBG 原样透传。
5. 把不同 RoleBasedGroup 放进同一个域（例如一个 RoleBasedGroupSet 的全部成员）。
6. 拓扑约束变化时迁移已在运行的 Pod。
7. 为每个 RoleBasedGroup 单独选择后端。后端仍是进程级配置。
8. Kubernetes 原生 `Workload` / `PodGroup` API。它可以在后续 KEP 中成为另一个后端。
9. 任何 `v1alpha1` 变更。

## 方案

### 用户故事（可选）

#### 故事 1：Koordinator 集群上的 Gang 调度

平台团队运行 koord-scheduler，并以 `--scheduler-name=koordinator` 部署 RBG。已有的
CoordinatedPolicy 无需修改：

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: inference-demo          # same name as the RoleBasedGroup
spec:
  policies:
    - name: gang
      roles: ["prefill", "decode"]
      strategy:
        scheduling:
          gang: {}
```

控制器在 `scheduling.sigs.k8s.io` 中创建 `inference-demo-prefill` 和
`inference-demo-decode` 两个 PodGroup，把它们链成一个 GangGroup，并给所有角色设置
`schedulerName: koord-scheduler`。koord-scheduler 只有在两个 gang 都满足后才会绑定
prefill 和 decode 的 Pod。

#### 故事 2：基于 RDMA 的 PD 分离推理

prefill 和 decode 都是 size 为 2 的 `leaderWorkerPattern` 角色。每个实例的两个 Pod
需要在同一 block（同一 leaf、NVLink 域）；整个部署需要在同一 spine，保证 RDMA KV
cache 传输不经过核心层：

```yaml
spec:
  policies:
    - name: pd
      roles: ["prefill", "decode"]
      strategy:
        scheduling:
          gang: {}
          networkTopology:
            group:
              level: spine          # Required by default
            instance:
              level: block
```

在 Volcano 上，它变成 PodGroup 的 `networkTopology`，外加每个角色一条带自身
`networkTopology` 的 `subGroupPolicy`（见 [Volcano 转换](#volcano-转换)）。在
Koordinator 上，Alpha 支持 `group` 部分；`instance` 部分在准入阶段被拒绝（见
[能力矩阵](#能力矩阵)）。

#### 故事 3：尽力而为的局部性

团队希望在容量允许时让调度器把整个 gang 尽量紧凑地放进同一个拓扑域，但宁可跨域先启动也不
愿一直等待：

```yaml
networkTopology:
  group:
    level: spine
    mode: Preferred
```

它映射为 Volcano 的 `mode: soft` 或 Koordinator 的 `PreferGather`。在两个调度器上，
`Preferred` 的语义都是从最底层拓扑域往上做一般性的尽力紧凑放置（在 Volcano 上用于
`instance` 作用域时受上层 `group` 的 `Required` 域限制）；`level` 会原样写入后端的拓扑规
格，但 Volcano v1.14 与 Koordinator v1.8 当前都不将其作为特定层级的偏好边界。

### 备注、约束与注意事项（可选）

- **层级名称由后端定义。** RBG 不定义 `spine`、`block` 这类词表。`level` 原样传给
  后端，所以为某个集群拓扑模型写的策略必须使用该模型的名称。把负载迁到使用另一后端
  的集群时，可能需要改层级名。
- **拓扑需要 gang。** 两个后端都把拓扑挂在 PodGroup 上，所以带 `networkTopology`
  的规则必须同时声明 `gang`。
- **阻塞式角色依赖不能跨越同一个 gang 内的角色。** 当角色 B 声明 `dependencies: [A]`
  时，`reconcileRoles` 会等待 A 完全 Ready 后才创建 B 的工作负载，而同时覆盖 A 和 B 的
  gang 又会让调度器在 B 的 Pod 创建出来之前挂起 A 的调度。reconcile 会拒绝同时覆盖
  `dependencies` 依赖边两端的 gang 配置，返回 `IncompatibleGangConfigError`。
- **group 作用域覆盖整个 gang。** 每个后端都只有一个 gang 级拓扑位置，所以声明
  `group` 的规则必须列出所有 gang 覆盖的角色，且最多只能有一条规则声明它。
- **首次成组放置 vs. 全生命周期域保持。** 编辑策略时，已运行的 Pod 始终保持原位。对于后
  续的故障补建（替换 Pod）和角色扩容：
  - **Volcano（`>= 1.14.4`）** 会根据运行中 Pod 所在的节点恢复已分配的 HyperNode 子树
    （`recoverAllocatedHyperNode`），并把 `Required` 约束下后续补建和扩容的 Pod 限制在
    同一拓扑域内；若原拓扑域已满，即使其他域有空闲容量，补建的 Pod 也会保持 Pending。
  - **Koordinator（`v1.8`）** 默认使用 `once-satisfied`（gang 首次满足后，后续 Pod 在
    `BeforePreFilter` 中建立拓扑调度上下文之前直接返回），且其上游拓扑求解器目前明确限
    定“没有已绑定成员 Pod”。因此在 Koordinator 上，`Required` 保证的是**首次成组放置**
    落在同一拓扑域内，不保证后续单 Pod 故障补建或扩容仍落回原拓扑域。
- **Koordinator 上按角色最小副本与拓扑在 Alpha 不能组合。** 首先，Koordinator PodGroup
  统计的是 Pod 数而非角色实例数，因此 Alpha 在 Koordinator 上只对 `subGroupSize == 1`
  的角色接受 `minReplicas`（见 [按角色最小副本](#按角色最小副本)）。其次，Koordinator
  v1.8 的拓扑求解器按全部 Pending Pod（`len(allPendingPods)`）而非 `spec.minMember` 计算
  `DesiredOfferSlot`，当拓扑域容量只够 `minReplicas` 而不够完整 `replicas` 时会整组拒
  绝。因此 Alpha 在 reconcile 阶段拒绝 Koordinator 上同时启用 `networkTopology` 与有效
  `minReplicas < replicas` 的配置。
- **`Preferred` 是一般性的紧凑放置，不绑定特定层级。** 尽管 API 中保持 `level` 为必填以维
  持统一的 schema 并原样透传给后端字段，无论是 Koordinator v1.8（`GetMustGatherLayer` 忽略
  `PreferGather` 的层级名）还是 Volcano v1.14（`convertSoftToHardTopology` 将软约束替换为
  集群顶层 HyperNode 或父级硬约束层），在 `Preferred` 模式下都不会按 `level` 限定偏好边
  界，两者均从最底层可用拓扑域往上紧凑放置。
- **后端前置条件由管理员负责。** Volcano（`highestTierName` 在作业级和子组级同时生效需
  `>= 1.14.4`）需要安装 HyperNode CRD 并开启 `network-topology-aware` 插件。
  Koordinator 需要 `--enable-network-topology-manager=true`、在 `koord-scheduler` 的
  `Coscheduling` 插件参数中**显式配置 `awareNetworkTopology: true`**（Koordinator v1.7
  和 v1.8 中该参数默认值均为 `false`），以及名为 `default` 的
  `ClusterNetworkTopology` CR。

### 风险与缓解

| 风险 | 缓解 |
|---|---|
| 升级导致既有负载滚动或清除存量 PodGroup 拓扑约束 | 用户不设置，新字段就不出现；Pod 模板永远不包含拓扑；Volcano 上非 RBG 写入的存量 `spec.networkTopology` 在升级后保持不变（见 [Volcano 转换](#volcano-转换)与 [渲染与升级安全](#渲染与升级安全)） |
| 静默降级：无法满足的约束被丢弃，Pod 随意落点 | 准入拒绝后端无法表达的组合；reconcile 时缺 CRD、缺 schema 字段或 `Required` 的 `level` 在集群拓扑对象中不存在时返回 `IncompatibleGangConfigError`，置 `GangConfigured=False` 并在创建任何 Pod 前暂停角色创建 |
| 层级名写错（例如把 `spine` 写成 `spnie`） | Volcano v1.14 在 `HyperNodeTierNameMap` 中找不到 `highestTierName` 时只打 Warning 日志，`highestTierAllowed` 保持为 nil，使 `IsHardTopologyMode()` 返回 `false` 并静默退化为跨拓扑域随意绑定 Pod。为在 Alpha 阻断该风险，控制器在 `ReconcilePodGroup` 阶段读取集群的 `HyperNode` CR（Volcano）或 `ClusterNetworkTopology` `default` CR（Koordinator）校验 `Required` 的 `level` 是否存在；不存在时报告 `GangConfigured=False`（绑定 Pod 数为 0） |
| Koordinator 按角色最小副本下出现残缺实例 | 对实例 Pod 数大于 1（`subGroupSize > 1`）的角色，在 reconcile 时拒绝 |
| Koordinator 开启网络拓扑时忽略 `minReplicas` | Koordinator v1.8 拓扑求解器按全部 Pending Pod（`len(allPendingPods)`）而非 `spec.minMember` 计算 `DesiredOfferSlot`；在 reconcile 时拒绝 Koordinator 上同时配置 `networkTopology` 与有效 `minReplicas < replicas` |
| gang 调度与阻塞式 `role.dependencies` 死锁，或在线切换调度后端滚动互等死锁 | reconcile 拒绝同时覆盖 `role.dependencies` 依赖边两端的 gang；避免滚动互等死锁的后端切换迁移步骤见 [渲染与升级安全](#渲染与升级安全) |
| 与 CRD 默认值打架导致的更新循环（Volcano 把 `networkTopology.mode` 默认为 `hard`） | 控制器总是显式写出 `mode`，使存储对象与期望对象一致 |
| Koordinator 下每个 RoleBasedGroup 有多个 PodGroup | 确定性命名、归属检查，以及按标签和 controller 引用清理过期对象 |
| koord-scheduler 未运行或名称不符 | 唯一的耦合点是配置的 `schedulerName`；没有同名调度器时，Pod 保持 Pending 且没有任何事件，排查方法见 [故障排查](#故障排查)；名称可通过 `--scheduler-profile-name` 配置 |

## 设计细节

### 总览

```mermaid
graph TD
    CP["CoordinatedPolicy<br/>scheduling.gang<br/>scheduling.networkTopology"] --> R["ResolveGangStrategy<br/>(roles, minReplicas,<br/>group / instance topology)"]
    A["legacy annotation<br/>group-gang-scheduling"] --> R
    R --> GS{"GangScheduler<br/>--scheduler-name"}
    GS -->|scheduler-plugins| SP["PodGroup scheduling.x-k8s.io<br/>(topology rejected)"]
    GS -->|volcano| VC["PodGroup scheduling.volcano.sh<br/>spec.networkTopology<br/>subGroupPolicy[].networkTopology"]
    GS -->|koordinator| KO["PodGroup scheduling.sigs.k8s.io per role<br/>GangGroup annotation<br/>network-topology-spec annotation"]
```

`GangScheduler` 接口签名不变，拓扑信息放在解析后的 `common.GangStrategy` 里传递：

```go
type GangStrategy struct {
    Roles       sets.Set[string]
    MinReplicas map[string]int32

    // GroupTopology is the group-scope constraint, nil when unset.
    GroupTopology *workloadsv1alpha2.NetworkTopologyConstraint
    // InstanceTopology maps a gang-covered role to its instance-scope
    // constraint. Roles without one are absent.
    InstanceTopology map[string]*workloadsv1alpha2.NetworkTopologyConstraint
}
```

`InjectPodSchedulingFields` 忽略拓扑字段，所以拓扑永远不会进入 Pod 模板。

### 第一部分：Koordinator 后端

#### 后端选择

- `pkg/scheduler/gang_scheduler.go`：新增
  `KoordinatorSchedulerPlugin SchedulerPluginType = "koordinator"`，并在
  `NewGangScheduler` 中加一个分支。
- 新包 `pkg/scheduler/koordinator/` 实现 `GangScheduler`。
- `--scheduler-profile-name` 对该后端有了含义：它设置 `pod.spec.schedulerName`，为空
  时默认 `koord-scheduler`，即 Koordinator chart 部署的调度器名。与 Volcano 一样，
  `schedulerName` 对所有角色注入，保证由同一个调度器放置整组。这个默认值之所以能无条件
  生效，是因为后端是新增的，没有存量对象依赖该 flag 的旧含义。

#### PodGroup 形态

后端为**每个 gang 覆盖的角色创建一个 PodGroup**，并在每个 PodGroup 的
`gang.scheduling.koordinator.sh/groups` 注解中列出全部 PodGroup，使它们成为一个
GangGroup：组内每个 gang 都满足之前，koord-scheduler 不会绑定任何 Pod。

all-or-nothing gang 也用这种形态，此时每个角色的最小值就是它的全部 Pod 数，等价于一个
minMember 为总和的 PodGroup。由于两种模式形态相同，用户增删 `minReplicas` 时，Pod 上
的 PodGroup 标签保持不变，修改策略永远不会动到 Pod 模板。

故事 1 在 Koordinator 上的结果（以 `decode` 角色为 6 个 Pod 为例，`prefill` 角色同样生成
对应的 `inference-demo-prefill` PodGroup）：

```yaml
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: inference-demo-decode
  namespace: default
  labels:
    rbg.workloads.x-k8s.io/group-name: inference-demo
    rbg.workloads.x-k8s.io/role-name: decode
  annotations:
    gang.scheduling.koordinator.sh/groups: '["default/inference-demo-decode","default/inference-demo-prefill"]'
    gang.scheduling.koordinator.sh/total-number: "6"
  ownerReferences:
    - apiVersion: workloads.x-k8s.io/v1alpha2
      kind: RoleBasedGroup
      name: inference-demo
      controller: true
spec:
  minMember: 6
  scheduleTimeoutSeconds: 60
```

被覆盖角色的 Pod 会得到：

```yaml
metadata:
  labels:
    pod-group.scheduling.sigs.k8s.io: inference-demo-decode
spec:
  schedulerName: koord-scheduler
```

`pod-group.scheduling.sigs.k8s.io` 就是 Koordinator 的 `v1alpha1.PodGroupLabel`。有了
它，koord-scheduler 从 PodGroup 对象而不是 Pod 注解读取 gang 配置。所以 Pod 模板只带
PodGroup 名，副本数、最小值和拓扑的变化都只写到 PodGroup 上。

**命名。** PodGroup 名（同时也是标签值）为 `<rbg>-<role>`。超过 63 个字符（标签值上限）
时，取截断前缀加 `-` 和完整 `<rbg>-<role>` 的 8 位哈希，由同一个辅助函数
（`koordinator.PodGroupName`）计算。两个 RBG 仍可能得到同名（`a` + `b-c` 与
`a-b` + `c`），这时现有的 controller UID 检查会拒绝外来 PodGroup 并报错，两者绝不会
静默共享一个 gang。

#### 字段映射

| 目标 | 来源 | 说明 |
|---|---|---|
| `spec.minMember` | 角色有最小值时为 `MinReplicas[role] × subGroupSize`，否则为 `replicas × subGroupSize` | `subGroupSize` 来自 `ComputeSubGroupSize` |
| `spec.scheduleTimeoutSeconds` | RBG 注解 `rbg.workloads.x-k8s.io/group-gang-scheduling-timeout`，默认 60 | 与 scheduler-plugins 后端一致；koord-scheduler 将其作为 gang 等待时间读取（`GetWaitTimeDuration`） |
| 注解 `gang.scheduling.koordinator.sh/groups` | 所有被覆盖角色的 PodGroup，格式 `<namespace>/<name>`，排序 | 控制器拥有 |
| 注解 `gang.scheduling.koordinator.sh/total-number` | `replicas × subGroupSize` | 控制器拥有；让 Strict 模式知道应等待多少子成员 |
| 注解 `gang.scheduling.koordinator.sh/network-topology-spec` | group 拓扑，见 [Koordinator 转换](#koordinator-转换) | 控制器拥有，仅在配置时设置 |
| 其他注解 | 前缀为 `gang.scheduling.koordinator.sh/` 的 RBG 注解，例如 `mode` 或 `match-policy` | 创建时继承，与现有后端一致（`common.InheritPodGroupAnnotations`）；控制器拥有的键始终优先 |

控制器拥有的注解和 `spec` 每次 reconcile 都同步；继承的注解沿用现有的"只在创建时写入"
行为。

#### 按角色最小副本

对有最小值的角色，`minMember` 是 Pod 数。Volcano 会按
`rbg.workloads.x-k8s.io/role-instance-name`（`matchLabelKeys`）给 Pod 分区，按完整子组
计数；Koordinator PodGroup 没有对应能力。因此对 `subGroupSize > 1` 的角色，按 Pod 数的
最小值可能由多个实例的碎片凑成：size 为 2、最小 2 个实例时，两个实例各 2 个 Pod 与四个
实例各 1 个 Pod 计数相同。后者那些实例无法提供服务，却占着加速卡。

所以 Alpha：

- 对 `koordinator` 告诉 webhook "支持按角色最小副本"（能力位为 true），这样不会在
  RoleBasedGroup 尚未存在时就拒绝策略；
- 在 reconcile 阶段（此时已知 `subGroupSize`）检查 `minReplicas` 中的每个角色都满足
  `subGroupSize == 1`，否则返回 `IncompatibleGangConfigError`，消息中写明角色名。

all-or-nothing 角色不受子组碎片问题影响，因为全部 Pod 数必然对应完整实例。但在
Koordinator v1.8 上启用 `networkTopology` 时，上游拓扑求解器按全部 Pending Pod
（`len(allPendingPods)`）而非 `spec.minMember` 计算所需拓扑槽位数（`DesiredOfferSlot`），
导致有效 `minReplicas` 小于期望 `replicas` 的角色在域内剩余容量仅够 `minReplicas` 时无
法按最小数放行。因此在 reconcile 阶段，Koordinator 后端同时也会拒绝 `networkTopology` 与
有效 `minReplicas < replicas` 的组合。支持多 Pod 角色以及在拓扑感知下组合
`minReplicas < replicas`，需要为每个角色实例建一个 PodGroup 或由 Koordinator 上游求解器
支持按最小数求解，属于 [Beta](#beta) 工作。

#### PodGroup 生命周期

- **启用 gang。** 先创建或更新所有期望的 PodGroup，再删除过期的。过期 PodGroup 指带有
  标签 `rbg.workloads.x-k8s.io/group-name=<rbg>`、由该 RBG 控制、但不再期望的对象。
  在这个窗口期内，GangGroup 中尚不存在的成员会让 koord-scheduler 挂起整组
  （`memberGangs ... has not init`），这是安全方向。
- **关闭 gang，或角色不再被覆盖。** 删除该 RBG 控制的 PodGroup，绝不删除不归它控制的。
- **收养与冲突。** 与现有后端一致：收养同名孤儿，拒绝由其他 UID 控制的 PodGroup。
- **写入方式。** 与其他后端一样使用 typed `Get` 和 `Create`/`Update`，配合
  `RetryOnConflict`。这些对象没有第二个写入方。
- **Watch。** 在 `SetupWithManager` 调用 `Complete(r)` 之后再调用 `builder.Owns()` 只会
  往 `blder.ownsInput` 追加配置，已运行的 controller 不会因此建立 watch
  （`controller-runtime/pkg/builder/controller.go`）。因此改为：
  1. `SetupWithManager` 按当前激活的 `--scheduler-name` 门控初始 `Owns(&PodGroup{})` 注
     册（启动时只探测并监听当前所选后端的 PodGroup CRD，装了 Koordinator 但运行其他后端
     的集群不会多出额外 informer），并在 reconciler 上保存 `runtimeController.Build(r)`
     返回的 `controller.Controller` 实例。
  2. 若所选后端的 PodGroup CRD 在控制器启动后才安装，`ReconcilePodGroup` 通过保存的
     `controller.Controller` 直接调用 `ctrl.Watch(source.Kind(...))` 配合
     `handler.EnqueueRequestForOwner(..., handler.OnlyControllerOwner())` 注册运行时
     watch，并用 `watchedWorkload` 去重。
- **删除 RBG。** 与现在一样，通过 controller owner reference 进行垃圾回收。

#### Go 类型

后端在 `pkg/scheduler/koordinator/apis/v1alpha1` 中定义 Koordinator PodGroup 的最小
typed 镜像：`PodGroup` 和 `PodGroupList`，包含 `minMember`、`minResources`、
`scheduleTimeoutSeconds` 和 `status`，生成 deepcopy，并注册到
`scheduling.sigs.k8s.io/v1alpha1`。

- 不能复用上游 `sigs.k8s.io/scheduler-plugins` 的类型：一个 Go 类型注册到两个组，会让
  controller-runtime client 产生歧义。
- 不值得 vendor `github.com/koordinator-sh/koordinator`：`apis` 不是独立 module，而
  root module 会引入 `k8s.io/kubernetes`。

#### 与 scheduler-plugins 后端的关系

`scheduler-plugins` 后端不做任何改动。删除或重命名它的标签，会改变每个现有 gang 调度
角色的 Pod 模板。只改文档：`doc/reference/variables.md` 不再把
`pod-group.scheduling.sigs.k8s.io/name` 描述为可用的 Koordinator 集成，改为指向
`--scheduler-name=koordinator`。ACK 的调度器是另一款产品，本 KEP 不对其行为下结论。

### 第二部分：网络拓扑感知调度

#### API

新字段只加在 v1alpha2 上。`CoordinatedPolicy` 没有 v1alpha1 版本。

```go
// SchedulingCoordinationStrategy defines scheduling coordination for roles.
type SchedulingCoordinationStrategy struct {
    // +optional
    Gang *GangSchedulingStrategy `json:"gang,omitempty"`

    // NetworkTopology constrains where the gang's pods may be placed in the
    // cluster's network topology. It requires gang in the same rule, and the
    // backend selected by --scheduler-name must support it.
    // +optional
    NetworkTopology *NetworkTopologyStrategy `json:"networkTopology,omitempty"`
}

// NetworkTopologyStrategy holds network topology constraints by scope.
// At least one scope must be set.
type NetworkTopologyStrategy struct {
    // Group places every pod of every gang-covered role into one domain at
    // the given level. At most one rule in a CoordinatedPolicy may set it,
    // and that rule must list every gang-covered role.
    // +optional
    Group *NetworkTopologyConstraint `json:"group,omitempty"`

    // Instance places the pods of each role instance of this rule's
    // gang-covered roles into one domain at the given level. Different
    // instances may use different domains. A role may receive an instance
    // constraint from at most one rule.
    // +optional
    Instance *NetworkTopologyConstraint `json:"instance,omitempty"`
}

// NetworkTopologyConstraint is a single topology constraint.
type NetworkTopologyConstraint struct {
    // Level names the topology level the pods must not span beyond, as the
    // backend's topology model names it: a Volcano tier name, or a
    // Koordinator ClusterNetworkTopology topologyLayer.
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:MaxLength=253
    // +required
    Level string `json:"level"`

    // Mode is Required or Preferred. Unset means Required.
    // +kubebuilder:validation:Enum=Required;Preferred
    // +optional
    Mode NetworkTopologyMode `json:"mode,omitempty"`
}

type NetworkTopologyMode string

const (
    NetworkTopologyModeRequired  NetworkTopologyMode = "Required"
    NetworkTopologyModePreferred NetworkTopologyMode = "Preferred"
)

// GetMode returns the mode, defaulting to Required.
func (c *NetworkTopologyConstraint) GetMode() NetworkTopologyMode
```

形态上的选择遵循 `.agents/skills/rbg-conventions`：

- `NetworkTopology` 是现有 `scheduling` 结构下的 `*T`，未设置时被 `omitempty` 省略，
  存量策略的序列化结果不变。
- `level` 设为 `+required`，因为拓扑层级名称由各集群自己的拓扑模型定义（如 `spine`、
  `block`、`spineLayer`、`volcano.sh/hypernode` 等），不存在通用默认值；`mode` 设为
  `+optional`，因为硬约束（`Required`）是最常见的默认场景。`mode` 不设 schema 默认值，
  其默认值（`Required`）放在 `GetMode()` 中：对全新结构体，schema 默认值本来也允许，但
  getter 能保留"未设置"的可见性，并与 `GangSchedulingStrategy` 一致。
- `MinLength`、`MaxLength` 和 `Enum` 都是普通 OpenAPI 校验，不用 CEL：这些字段位于无界
  的 `spec.policies` 数组中，CEL 成本估算器已经因为 `minReplicas` 拒绝过类似规则。

#### 准入校验

`ValidateCoordinatedPolicyGang` 更名为 `ValidateCoordinatedPolicyScheduling`，并新增以下
自包含规则：

| 规则 | 原因 |
|---|---|
| `networkTopology` 要求同一规则中有 `gang` | 拓扑挂在 PodGroup 上 |
| `networkTopology` 至少设置 `group` 和 `instance` 之一 | 空策略看起来生效，实际什么也不做 |
| 最多一条规则设置 `group` | 每个后端只有一个 gang 级拓扑位置 |
| 设置 `group` 的规则必须列出策略中所有 gang 覆盖的角色 | 否则约束会作用到该规则未列出的角色上 |
| 一个角色最多从一条规则获得 `instance` | 同一实例有两个层级时含义不清 |
| 后端能力，见 [能力矩阵](#能力矩阵) | 在创建任何对象之前，拒绝后端无法表达的配置 |

目前经 `bootstrapWebhookCerts` 和 `CoordinatedPolicy.SetupWebhookWithManager` 传递的单个
`perRoleGangMinimumsSupported bool` 改为结构体：

```go
type SchedulingCapabilities struct {
    PerRoleGangMinimums     bool
    GroupNetworkTopology    bool
    InstanceNetworkTopology bool
}
```

`cmd/rbgs/main.go` 根据 `--scheduler-name` 填充它。控制器在 reconcile 时再跑一遍同样的
校验，所以在 `--enable-webhooks=none` 下写入的策略也能安全失败，表现为
`IncompatibleGangConfig`。

这些规则都是新增的，只约束新字段，不会有存量对象违反。

#### 能力矩阵

| 能力 | scheduler-plugins | volcano（`>= 1.14.4`） | koordinator（`v1.8`） |
|---|---|---|---|
| all-or-nothing gang | ✓ | ✓ | ✓（GangGroup） |
| 单独使用按角色最小副本（`minReplicas`） | ✗ 准入拒绝 | ✓ CRD 有 `subGroupPolicy` 时（reconcile 探测） | ✓ 仅 `subGroupSize == 1`（reconcile 检查） |
| `networkTopology.group`（`Required` — 首次成组放置） | ✗ 准入拒绝 | ✓ CRD 有 `spec.networkTopology` 且存在 `spec.tierName == level` 的 `HyperNode` 时（reconcile 检查） | ✓ `ClusterNetworkTopology` `default` 中定义了 `topologyLayer == level` 时（reconcile 检查；需在 `koord-scheduler` 中开启 `awareNetworkTopology: true`） |
| `networkTopology.group`（`Required` — 故障补 Pod 与扩容仍锁在原拓扑域） | ✗ | ✓ 通过 `AllocatedHyperNode` 恢复锁定 | ✗ 不保证（默认 `once-satisfied` 跳过拓扑上下文；求解器假定无已绑定成员） |
| `networkTopology` 与 `minReplicas < replicas` 组合 | ✗ 准入拒绝 | ✓ | ✗ Alpha 在 reconcile 阶段拒绝（`PlacePods` 按全部 Pending Pod 计算 `DesiredOfferSlot`，不读 `minMember`） |
| `networkTopology.group`（`Preferred`） | ✗ 准入拒绝 | ✓ 一般性的尽力紧凑放置（`mode: soft`，不区分具体 tier） | ✓ 一般性的尽力紧凑放置（`PreferGather`，不区分具体 layer） |
| `networkTopology.instance` | ✗ 准入拒绝 | ✓ CRD 有 `subGroupPolicy[].networkTopology` 且 `Required` 的 `level` 存在于 `HyperNode` CR 时（reconcile 检查）；仅限 RoleInstanceSet 角色 | ✗ Alpha 准入拒绝 |
| 同一 gang 覆盖的角色之间配置阻塞式 `role.dependencies` | ✗ reconcile 拒绝 | ✗ reconcile 拒绝 | ✗ reconcile 拒绝 |

Volcano 的能力探测扩展现有带 TTL 缓存的 CRD schema 探测（`supportsSubGroupPolicy`），
而不是依赖版本号，并在 reconcile 阶段针对后端集群拓扑对象（Volcano 的 `HyperNode`、
Koordinator 的 `ClusterNetworkTopology` `default`）校验 `Required` 的 `level` 是否存在。
vendor 中的 `volcano.sh/apis` v1.14.4 已包含 `PodGroupSpec.NetworkTopology` 和
`SubGroupPolicySpec.NetworkTopology`，无需升级依赖。

#### Volcano 转换

| RBG | Volcano PodGroup |
|---|---|
| `group.level` | `spec.networkTopology.highestTierName` |
| `instance.level` | `spec.subGroupPolicy[<role>].networkTopology.highestTierName` |
| `Required` / `Preferred` | `mode: hard` / `mode: soft`，总是显式写出 |

故事 2 在 Volcano 上的结果（prefill、decode 各 4 副本，size 为 2）：

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: pd-demo
  annotations:
    rbg.workloads.x-k8s.io/managed-network-topology: "true"
spec:
  minMember: 16
  networkTopology:
    mode: hard
    highestTierName: spine
  subGroupPolicy:
    - name: prefill
      subGroupSize: 2
      minSubGroups: 4
      labelSelector:
        matchLabels:
          rbg.workloads.x-k8s.io/group-name: pd-demo
          rbg.workloads.x-k8s.io/role-name: prefill
      matchLabelKeys: ["rbg.workloads.x-k8s.io/role-instance-name"]
      networkTopology:
        mode: hard
        highestTierName: block
    - name: decode
      # same shape
```

目前 Volcano 后端只在 `minReplicas` 非空时构建 `subGroupPolicy`。设置了 `instance` 但没有
最小值时，它通过 `buildGangSpec` 构建与现在 all-or-nothing 角色相同的条目
（`minSubGroups = replicas`），再加上 `networkTopology`。没有拓扑的 PodGroup 构建方式
与现在完全相同。

**升级安全的 `spec.networkTopology` 托管逻辑。** 已发布的旧 Volcano 后端从不触碰
`podGroup.Spec.NetworkTopology`，现网存量 Volcano PodGroup 上可能已有运维侧或外部
webhook 配置的 `spec.networkTopology`。若无条件把 `podGroup.Spec.NetworkTopology` 与期望
值 `nil` 比较并回写，升级后首次 reconcile 就会清掉存量约束。因此 `createOrUpdate` 通过注
解 `rbg.workloads.x-k8s.io/managed-network-topology: "true"` 区分该字段是否由 RBG 托管：

- 当 `GroupTopology != nil` 时：写入 `podGroup.Spec.NetworkTopology`，并设置注解
  `rbg.workloads.x-k8s.io/managed-network-topology: "true"`。
- 当 `GroupTopology == nil` 且 PodGroup 带有
  `rbg.workloads.x-k8s.io/managed-network-topology: "true"`（用户删除了先前由 RBG 写入
  的拓扑策略）时：将 `podGroup.Spec.NetworkTopology` 清空为 `nil` 并移除该标记注解。
- 当 `GroupTopology == nil` 且 PodGroup 不带该标记注解（RBG 从未在此 PodGroup 上托管过
  `spec.networkTopology`）时：保持 `podGroup.Spec.NetworkTopology` 原值不动，也不写入标记
  注解。

#### Koordinator 转换

| RBG | Koordinator |
|---|---|
| `group.level` | `gang.scheduling.koordinator.sh/network-topology-spec` 中的 `gatherStrategy[0].layer` |
| `Required` / `Preferred` | `MustGather` / `PreferGather` |

故事 2（`group` 部分）在 Koordinator 上的结果（prefill、decode 各 4 副本，size 为 2；
GangGroup 中每个角色的 PodGroup 都带上相同的 `gang.scheduling.koordinator.sh/network-topology-spec`
注解）：

```yaml
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: pd-demo-prefill
  namespace: default
  labels:
    rbg.workloads.x-k8s.io/group-name: pd-demo
    rbg.workloads.x-k8s.io/role-name: prefill
  annotations:
    gang.scheduling.koordinator.sh/groups: '["default/pd-demo-decode","default/pd-demo-prefill"]'
    gang.scheduling.koordinator.sh/total-number: "8"
    gang.scheduling.koordinator.sh/network-topology-spec: '{"gatherStrategy":[{"layer":"spine","strategy":"MustGather"}]}'
spec:
  minMember: 8
  scheduleTimeoutSeconds: 60
---
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: pd-demo-decode
  # same annotations and spec (role-name: decode)
```

该值由一个本地结构体序列化得到，字段名沿用 Koordinator 的 JSON 字段名（`gatherStrategy`、
`layer`、`strategy`、`podCountMultiple`，来自 `apis/extension/network_topology.go`），
因此每次 reconcile 产出的字节都稳定。

Alpha 拒绝 `instance`。Koordinator 中最接近的手段是 `podCountMultiple` 配合每个 Pod 的
`network-topology-index` 注解。该注解需要 RoleInstance 控制器在创建 Pod 时逐个打上，
而且必须先证明它能实现整实例放置（见 [Beta](#beta)）。

### 控制器流程

```
RBG Reconcile
  ├─ ResolveGangStrategy(ctx, rbg)                          (existing step)
  │    ├─ merge gang rules → Roles, MinReplicas             (existing)
  │    ├─ collect networkTopology → GroupTopology,
  │    │   InstanceTopology                                  (new)
  │    ├─ re-run the admission rules for the active backend  (new; catches --enable-webhooks=none)
  │    └─ reject gang covering both ends of role.dependencies (new; prevents cold-start deadlock)
  ├─ gangScheduler.ReconcilePodGroup(ctx, rbg, strategy, …)
  │    ├─ scheduler-plugins: unchanged; topology non-nil → IncompatibleGangConfigError
  │    ├─ volcano: probe CRD features → validate Required level in HyperNodes →
  │    │   build spec (+networkTopology & managed marker) → create/update
  │    └─ koordinator: probe CRDs → validate Required level in ClusterNetworkTopology →
  │         check minReplicas sizes & reject topology + (minReplicas < replicas) →
  │         build per-role PodGroups (+groups, total-number, topology) → create/update → delete stale
  ├─ setGangConfiguredCondition / handleIncompatibleGangConfig   (existing)
  └─ reconcileRoles → InjectPodSchedulingFields                 (topology ignored)
```

### 失败处理与状态

所有新增配置失败都走 KEP-430 已有的路径：`IncompatibleGangConfigError` 设置
`GangConfigured=False`、reason 为 `IncompatibleGangConfig`（在 `Progressing` 中分类为
`IncompatibleGangConfig` 或 `SchedulerUnsupported`），只在状态变化时发出一次 warning 事
件，暂停角色创建和更新（被删除角色的清理照常进行），5 分钟后重新入队。新增的消息如下：

| 情形 | 消息中写明 |
|---|---|
| 在 `scheduler-plugins` 上请求拓扑（webhook 被绕过） | 后端与字段 |
| Volcano CRD 缺 `networkTopology` / `subGroupPolicy[].networkTopology`，或缺 HyperNode CRD | 缺失的字段或 CRD |
| 缺 Koordinator `ClusterNetworkTopology` CRD 或 `default` CR | CRD 或 `default` CR |
| `Required` 的拓扑 `level` 在集群 `HyperNode`（`spec.tierName`）或 `ClusterNetworkTopology` `default`（`topologyLayer`）中不存在 | 后端、`level` 与当前可用层级名 |
| Koordinator 上对 `subGroupSize > 1` 的角色设置 `minReplicas` | 角色与 size |
| Koordinator 上同时配置 `networkTopology` 与有效 `minReplicas < replicas` | 角色、`minReplicas` 与 `replicas` |
| 同一 gang 覆盖的角色之间存在 `role.dependencies` 依赖边 | 被依赖角色与依赖角色 |
| 对非 RoleInstanceSet 角色设置 `instance`（Volcano） | 角色 |
| 违反准入规则（webhook 被绕过） | 规则 |

暂停角色创建是有意为之：缺少拓扑约束创建出来的 Pod 会被随意放置并占住加速卡，这违背了
用户要求约束的初衷。

**同步改造 `rolebasedgroup_progressing.go` 中的 `observeGangWaiting`。** 现有
`observeGangWaiting`（`internal/controller/workloads/rolebasedgroup_progressing.go:507`）
只查询 `scheduling.volcano.sh/v1beta1` 和 `scheduling.x-k8s.io/v1alpha1` 两个旧 GVK，并
固定按 `rbg.Name` 读取单个对象。采用 `<rbg>-<role>` 后，它既观察不到 Koordinator 成员，
又可能在切换后端时读到遗留的旧组。因此需将其更新为：

1. **只查询当前激活后端的 GVK**（`--scheduler-name`）。
2. 对 Volcano 和 `scheduler-plugins` 查询 `rbg.Name`；对 Koordinator 遍历查询当前 gang
   覆盖且期望副本数 `> 0` 的每个角色的 `<rbg>-<role>` PodGroup
   （`koordinator.PodGroupName`），并校验 controller owner UID（`podGroupControlledByRBG`）。
3. 准确适配 Koordinator `PodGroup.status.phase` 状态机：在 `koord-scheduler`
   （`pkg/scheduler/plugins/coscheduling/controller/podgroup.go`）中，一旦角色的 Pending
   Pod 创建齐全（`len(pods) >= spec.minMember`），即使 `status.scheduled == 0 < spec.minMember`
   （尚未有任何 Pod 绑定到节点），Phase 也会从 `Pending` 推进到 `PreScheduling` 再到
   `Scheduling`（直到 `status.scheduled >= spec.minMember` 才变为 `Scheduled` /
   `Running`）。因此对 `scheduling.sigs.k8s.io/v1alpha1`，当 `status.phase` 为 `""`、
   `"Pending"`、`"PreScheduling"`，或 `status.phase == "Scheduling"` 且
   `status.scheduled < spec.minMember` 时，均判定为正在等待；任一期望成员 PodGroup 处于等
   待状态时，RBG 报告 `WaitingForGang`。

### 渲染与升级安全

| 对象 | 未使用新能力的 RBG | 使用新能力的 RBG |
|---|---|---|
| RoleInstanceSet / Pod 模板 | 不变 | 拓扑不改变它们；koordinator 后端注入 `schedulerName` 和自己的 PodGroup 标签，与现有后端的做法相同 |
| revision hash | 不变 | 拓扑不改变它，因为拓扑从不进入模板 |
| Volcano PodGroup | spec 与 metadata 字节级不变（非 RBG 托管的存量 `spec.networkTopology` 原样保留，`subGroupPolicy` 与现在相同） | 增加 `networkTopology` 字段和 `rbg.workloads.x-k8s.io/managed-network-topology: "true"` 注解 |
| scheduler-plugins PodGroup | 不变 | 不适用（会被拒绝） |
| Service、ConfigMap | 不变 | 不变 |

**在已有运行中 gang 负载的集群上切换 `--scheduler-name`。** 切换 `--scheduler-name` 会
改变渲染出的 `RoleInstanceSet` 模板中的 `pod.spec.schedulerName` 与 PodGroup 标签/注解。
由于 Kubernetes 中现有 Pod 的 `spec.schedulerName` 不可变，`RoleInstanceSet` 会按
`maxUnavailable` 滚动替换 Pod。若 4 副本角色逐个滚动替换（`maxUnavailable: 1`）而新
PodGroup 要求 `minMember: 4`，第一个新 Pod 会在新后端的 PodGroup 中等待凑齐 4 个新成员，
其余 3 个旧 Pod 仍属于旧后端；滚动策略又在等待第一个新 Pod Ready 才继续，从而形成互等死
锁。运维人员可根据是否允许服务中断选择以下两种迁移路径：

1. **零中断滚动迁移（适用于单 Pod 实例角色，全程不断流）：**
   - 先在 `CoordinatedPolicy` 中把各 gang 角色的 `minReplicas` 临时设为 `1`（或
     `<= maxUnavailable`），使新后端 PodGroup 的 `minMember` 降到单个滚动批次即可满足。
   - 修改 `--scheduler-name`（Helm `controller.features.gangScheduling.schedulerName`）并
     重启控制器，让 `RoleInstanceSet` 逐个滚动替换 Pod，期间其余副本正常在线提供服务。
   - 待所有 Pod 均已在新的调度器上运行后，移除 `CoordinatedPolicy` 中临时的
     `minReplicas`（或恢复为目标值）。由于增删 `minReplicas` 只更新
     `PodGroup.spec.minMember` 而绝不改动 Pod 模板，已运行的 Pod 不会重启；最后清理旧后端
     遗留的 PodGroup。
2. **维护窗口内整组替换（有短暂中断，适用于切换瞬间就必须全组一次性做拓扑共置或
   Koordinator 上 `subGroupSize > 1` 的场景）：**
   - 切换 `--scheduler-name` 时将角色的 `maxUnavailable` 设为 `100%`（或重建 RBG），让全
     组 Pod 一次性重建并由新后端成组调度；待旧版本 Pod 全部消失后清理旧后端遗留的
     PodGroup。

本次不考虑修改全局参数scheduler-name后的无损自动迁移，对于调度后端迁移场景较少，且会引入不必要的复杂度。

### Chart、清单与 RBAC

- 在 `internal/controller/workloads/rolebasedgroup_controller.go` 中新增 RBAC marker：
  - `groups=scheduling.sigs.k8s.io,resources=podgroups,verbs=get;list;watch;create;update;patch;delete`
  - `groups=topology.volcano.sh,resources=hypernodes,verbs=get;list;watch`
  - `groups=scheduling.koordinator.sh,resources=clusternetworktopologies,verbs=get;list;watch`
  重新生成 `config/rbac/role.yaml`，并同步更新
  `deploy/helm/rbgs/templates/rbac/clusterrole.yaml` 和 `deploy/kubectl/manifests.yaml`
  （若配置了命名空间受限的缓存，`HyperNode` 与 `ClusterNetworkTopology` 属于集群级资源，
  需遵循 `.agents/skills/rbg-conventions/references/controller-patterns.md` 豁免
  `metadata.namespace` 字段选择器）。
- Helm `controller.features.gangScheduling.schedulerName` 的说明加上 `koordinator`，
  `controller.features.gangScheduling.schedulerProfileName` 的说明写明该后端默认
  `koord-scheduler`。chart 默认值不变。
- 更新 `--scheduler-name` 和 `--scheduler-profile-name` 的帮助文本。
- 为 CoordinatedPolicy CRD 运行 `make manifests generate`，chart 中的 CRD 同步更新。

### Alpha 期间待验证事项

下面几点来自阅读代码或文档。每一点都要在 Alpha 期间用真实调度器验证，并把结果更新到本
KEP 中，之后 Alpha 才算完成：

1. ~~在 koord-scheduler 上，现有 `scheduler-plugins` 后端会让 Pod 以 `gang has not init`
   保持 Pending。~~ 已于 2026-12-05 验证，见 [Koordinator 现状](#koordinator-现状)。
2. 所有成员都取全部数量的 GangGroup，行为等价于一个 `minMember` 为总和的 PodGroup，
   包括 Strict 模式下的调度周期重置。
3. GangGroup 中尚不存在的成员会挂起整组。
4. koord-scheduler 要求 GangGroup 内每个成员的 `network-topology-spec` 相同
   （Koordinator 文档）。
5. ~~哪个 Volcano 版本引入了 `highestTierName` 所用的 tier 名，以及拼错 tier 名时的行
   为。~~ 已于 2026-12-06 对照 Volcano 源码核实：`v1.14.0` 在 `buildAllocateContext` 前
   未能把 `highestTierName` 同步到深拷贝的 `SubJobInfo.networkTopology` 上，`v1.14.4` 通
   过 `Session.adjustNetworkTopologySpec()` 修复了该问题；`v1.14.0` 与 `v1.14.4` 在
   `HyperNodeTierNameMap` 中找不到 `highestTierName` 时均只打印 Warning 并退化为
   `IsHardTopologyMode() == false`，因此控制器在 Alpha 阶段直接校验 `HyperNode` 的
   `spec.tierName` 是否存在。仍需在真实集群上验证 Volcano 接受对已有 PodGroup 的
   `spec.networkTopology` 更新。
6. Volcano CRD 的默认值（`mode: hard`、`subGroupSize: 1`、`minSubGroups: 0`）与显式写入
   的字段之间不会引发更新循环。

### 测试计划

#### 前置测试更新

无。现有 gang 测试保持不动，且必须不加修改地继续通过，这本身是升级证明的一部分。

#### 单元测试

- `pkg/scheduler/koordinator`：all-or-nothing 与按角色策略下的 PodGroup 集合；
  `minMember` / `total-number` / `groups` 取值；名称截断与哈希；`subGroupSize > 1`
  的拒绝；`networkTopology` 与有效 `minReplicas < replicas` 组合的拒绝；
  `ClusterNetworkTopology` `level` 存在性校验；过期 PodGroup 的删除顺序；收养；拒绝外来
  UID；控制器拥有的注解优先于继承注解；`schedulerName` 默认值。
- `pkg/scheduler/volcano`：PodGroup 级和子组级的 `networkTopology`；`mode` 映射；
  `HyperNode` `spec.tierName` 存在性校验；无 `minReplicas` 时为 `instance` 构建子组；未设
  置拓扑时 PodGroup spec 字节级不变；不存在 `rbg.workloads.x-k8s.io/managed-network-topology`
  注解时保留外部预先设置的存量 `spec.networkTopology`；用户移除先前由 RBG 托管的拓扑策略时
  清空 `spec.networkTopology` 并移除标记注解。
- `pkg/scheduler/common`：跨规则的拓扑解析与合并，以及拒绝同一 gang 内存在
  `role.dependencies` 依赖边的配置。
- `internal/controller/workloads`：`observeGangWaiting` 按当前激活后端过滤、读取
  `<rbg>-<role>` Koordinator PodGroup（涵盖 `PreScheduling` 以及
  `scheduled < minMember` 时的 `Scheduling` 阶段），并忽略非当前后端遗留的 PodGroup。
- `api/workloads/v1alpha2`：每条准入规则、各后端的能力矩阵，以及 `GetMode()`。

#### 集成测试

- 参照 `TestRoleInstanceSetReconciler_RestartPolicyUpgrade` 编写 envtest 升级守护：由已
  发布控制器为各现有后端上的 gang RBG 产出的 fixture，其 RoleInstanceSet 模板、revision
  hash 和 PodGroup spec 保持不变（包含带有外部预设 `spec.networkTopology` 的 Volcano
  PodGroup fixture）。
- 设置了 `networkTopology` 的 CoordinatedPolicy 按矩阵在各后端被拒绝；未设置的策略与以前
  一样被接受。
- 在只装 CRD 的 envtest（装 Koordinator PodGroup 和 `ClusterNetworkTopology` CRD，不装
  调度器）中测试 Koordinator 后端：创建、扩缩容、增删 `minReplicas`、把角色移出覆盖范围、
  关闭 gang；只删除其中一个 `<rbg>-<role>` 成员 PodGroup，验证运行时 watch 能触发 RBG
  reconcile 并自行重建该对象。
- 缺 CRD 和未知 `level` 的情形产生 `GangConfigured=False`（绑定 Pod 数为 0）和一次事件，
  CRD 或拓扑层级出现后恢复。

#### e2e 测试

- 新增在 kind 中安装 Koordinator v1.8（在 `koord-scheduler` 配置中开启
  `awareNetworkTopology: true`）的 CI 环节：all-or-nothing gang 一起放行；容量不足时全部
  Pod 保持 Pending 且 RBG 报告 `WaitingForGang`；删除单个 `<rbg>-<role>` PodGroup 能被立
  即重建；standalone 角色上的按角色最小副本。
- 在 Volcano（`>= 1.14.4`）和 Koordinator（`v1.8`）上用节点标签模拟两个 spine、四个
  block 的拓扑环节：
  - `Required` 首次成组放置让 gang 保持在一个 spine 内；无法满足的 `Required` 让全部 Pod
    保持 Pending。
  - 层级名拼写错误（集群拓扑正常定义为 `spine`，策略写成 `spnie`）：RBG 报告
    `GangConfigured=False`，实际绑定的 Pod 数为 0。
  - 首次放行后故障补 Pod（Volcano `Required(spine)`）：gang 首次落在 `spine-0` 且
    `spine-0` 已满、另一 `spine-1` 有空闲容量时，删除一个 Pod 后补建的新 Pod 保持 Pending，
    不会落到 `spine-1`。
  - `minReplicas < replicas` 与 `Required(spine)` 组合（`replicas=4`、`minReplicas=2`，
    `spine-0` 容量仅够 2 个 Pod）：Volcano 在 `spine-0` 上放行 2 个 Pod 并让其余 2 个保持
    Pending；Koordinator 拒绝该组合并报告 `GangConfigured=False`。
  - `Preferred` 在容量充足时聚入同一拓扑域，单个域容量不足时跨域启动。
  - Volcano `instance` 让每个实例保持在一个 block 内。
- 合并前，运行时改动还要用 `.agents/skills/rbg-conventions/scripts/` 中的 kubectl 检查在
  远端集群上验证，包括跨二进制替换的 `rbg-snapshot.sh` / `rbg-compare.sh`。

### 毕业标准

#### Alpha

- Koordinator 后端：all-or-nothing gang、单 Pod 实例的按角色最小副本（未启用拓扑时）、运行
  时 watch 注册与 `observeGangWaiting` 状态聚合、完整生命周期、chart 与 RBAC。
- `networkTopology` API：Volcano 与 Koordinator 支持 `group`，Volcano 支持 `instance`，
  并在 Alpha 的 reconcile 阶段针对 `HyperNode` 和 `ClusterNetworkTopology` 校验 `Required`
  的 `level` 是否存在。
- 准入规则、能力矩阵、运行时兜底（包含拒绝同 gang 内的 `role.dependencies` 以及
  Koordinator 上拓扑与 `minReplicas < replicas` 的组合）。
- [Alpha 期间待验证事项](#alpha-期间待验证事项)中的每一项都已解决，本 KEP 已同步更新。
- 单元测试、envtest 升级守护、Koordinator 与拓扑 e2e 环节。
- 中英文用户文档，以及修正后的 `doc/reference/variables.md`。

#### Beta

- Koordinator `instance` 作用域（通过 `podCountMultiple` 加每 Pod 索引，或每实例一个
  gang）、多 Pod 角色的按角色最小副本，以及在 Koordinator 上组合 `minReplicas < replicas`
  与网络拓扑，各自有 e2e 证据支撑。
- 待 Koordinator 上游求解器支持已绑定成员后，在 Koordinator 上补齐替换和扩容的全生命周期域
  约束保证。
- 两个后端的拓扑 e2e 环节进入 CI。
- 至少一个发布周期的 Alpha 使用，期间没有设计变更。

#### GA

- 在 Beta 阶段经历两个发布周期，没有 API 变更。
- 能力矩阵中每个格子都有 conformance 风格的 e2e 覆盖。

### 升级 / 降级策略

- **升级。** 在用户设置 `networkTopology` 或运维人员选择 `koordinator` 之前，什么都不变。
  CoordinatedPolicy CRD 只增加可选字段。存量 Volcano PodGroup 上非 RBG 写入的外部
  `spec.networkTopology` 会被原样保留，因为控制器仅在存在
  `rbg.workloads.x-k8s.io/managed-network-topology: "true"` 注解时才会清空
  `spec.networkTopology`。
- **使用了 `networkTopology` 时降级。** 旧控制器解码策略时会丢弃未知字段。它的 Volcano
  更新路径会重写 `subGroupPolicy`，从而去掉子组拓扑，但从不触碰 `spec.networkTopology`，
  所以 group 约束会残留在 PodGroup 上。降级前先从策略中移除 `networkTopology`，等新控制器
  reconcile 完成；否则需手动清除 `spec.networkTopology`。
- **使用了 `--scheduler-name=koordinator` 时降级。** 旧控制器遇到这个值会拒绝启动
  （`NewGangScheduler` 返回错误），需遵循 [渲染与升级安全](#渲染与升级安全) 中的迁移步骤先
  把 flag 改回去。Koordinator PodGroup 仍归各自的 RBG 所有，随 RBG 一起被垃圾回收；待旧版
  本 Pod 全部替换后，可按标签（`rbg.workloads.x-k8s.io/group-name`）提前删除。

### 版本偏差策略

- webhook 和控制器在同一个二进制里，始终共享同一个能力结构体。
- 比控制器旧的 CRD 会在写入时裁掉 `networkTopology`，用户看到的是字段消失，而不是一个被
  静默忽略的约束。chart 和 CRD upgrader 会随控制器一起发布 CRD。
- 后端版本偏差（Volcano 或 Koordinator 太旧，缺少某项能力）在 reconcile 时通过 CRD 探测
  发现，并报告为 `GangConfigured=False`。

## 生产就绪评审问卷

### 功能启用与回滚

**如何在运行中的集群里启用或关闭该功能？**
Koordinator 后端：设置 `--scheduler-name=koordinator`（Helm
`controller.features.gangScheduling.schedulerName`）并重启控制器。网络拓扑：在
CoordinatedPolicy 中设置或移除 `scheduling.networkTopology`。没有 feature gate：两者都需
显式开启，后端与现在一样是启动时的选择。

**启用该功能会改变任何默认行为吗？**
不会。默认值（`scheduler-plugins`、无拓扑）不变。

**启用后能否关闭？**
能。移除 `networkTopology` 后，下一次 reconcile 会更新 PodGroup。把后端从 `koordinator`
切走，需遵循 [渲染与升级安全](#渲染与升级安全) 中的迁移步骤。

**关闭后再次启用会怎样？**
PodGroup 按当前 spec 重建，两次之间不保留任何状态。

**是否有启用和关闭的测试？**
有：集成测试会增删 `networkTopology`，并在 Koordinator 后端上切换 gang 覆盖范围。

### 发布、升级与回滚规划

**发布或回滚会如何失败？会影响运行中的负载吗？**
拓扑变化从不触碰运行中的 Pod。配置错误只会暂停受影响 RBG 的角色创建与更新，这是现有的
gang 行为。降级可能遗留 Volcano group 约束（见 [升级 / 降级策略](#升级--降级策略)）。

**哪些信号应触发回滚？**
原本健康的 RBG 出现 reason 为 `IncompatibleGangConfig` 的 `GangConfigured=False`，或者
gang 调度角色的 Pending Pod 增多。

**升级和回滚是否经过测试？**
在 Alpha 中完成：envtest hash 守护、用 `rbg-snapshot.sh` / `rbg-compare.sh` 做二进制替换
检查，以及在远端集群上手动降级。

**发布是否废弃或移除任何东西？**
否。`doc/reference/variables.md` 中关于 Koordinator 的说法是修正，不是废弃。

### 监控要求

**运维人员如何判断该功能是否在使用？**
`kubectl get coordinatedpolicies -A -o json | jq '..|.networkTopology? // empty'`、控制器的
`--scheduler-name`，以及是否存在带 `rbg.workloads.x-k8s.io/group-name` 标签的
`podgroups.scheduling.sigs.k8s.io` 对象。

**用户如何判断该功能是否在正常工作？**
RBG 上为 `GangConfigured=True`；查看调度器写入的 PodGroup 状态（`kubectl get
podgroups.scheduling.sigs.k8s.io` 或 `podgroups.scheduling.volcano.sh`）；把 Pod 的落点
与节点上的拓扑标签对照。

**合理的 SLO 和 SLI 是什么？**
放置质量由调度器负责。RBG 负责的部分是：一次 reconcile 内 PodGroup 与 spec 一致，可通过
`GangConfigured` 和现有的 reconcile 指标观测。

**是否缺少指标？**
Alpha 不新增指标。如果运维人员需要，Beta 可以按 reason 统计 `GangConfigured=False`。

### 依赖

**该功能是否依赖集群中运行的特定服务？**
是，依赖所选调度器：koord-scheduler（网络拓扑需 Koordinator ≥ 1.7，以 1.8 测试，且需在
`Coscheduling` 插件参数中显式开启 `awareNetworkTopology: true`）或 Volcano（作业级与子组
级 `highestTierName` 需 ≥ 1.14.4，通过 CRD schema 探测与 `HyperNode` 检查），以及管理员维
护的拓扑对象（HyperNode 或 `ClusterNetworkTopology`）。

### 可扩展性

**启用该功能会增加 API 调用吗？**
Koordinator 后端：每个被覆盖角色一个 PodGroup，而不是每个 RBG 一个。首次 reconcile 有
N 次创建，之后只在 spec 变化时更新；另外每次 reconcile 有一次带标签过滤的 list 用于查找
过期 PodGroup，由 informer 缓存提供。CRD 探测像现有探测一样被缓存。启用 `networkTopology`
时，控制器从 informer 缓存读取 `HyperNode` 或 `ClusterNetworkTopology` 以校验 `level`。

**启用该功能会引入新的 API 类型吗？**
不新增 RBG kind。它给 CoordinatedPolicy 增加字段，并使用 Koordinator 已有的 PodGroup
类型。

**启用该功能会增加云厂商调用吗？**
不会。

**启用该功能会增加现有 API 对象的大小或数量吗？**
CoordinatedPolicy 多几个字段；Volcano PodGroup 多几个字段；Koordinator 每个被覆盖角色
多一个 PodGroup。

**启用该功能会增加现有操作的延迟吗？**
对 RBG 不会。调度延迟取决于后端的拓扑算法。

**启用该功能会增加资源占用吗？**
多一个 PodGroup informer（仅针对当前激活后端注册）；安装拓扑 CRD 时，多一个 `HyperNode`
（Volcano）或 `ClusterNetworkTopology`（Koordinator）informer。

**启用该功能会耗尽节点资源吗？**
不会。

### 故障排查

**API server 或 etcd 不可用时，该功能表现如何？**
与控制器其余部分相同：reconcile 失败并重试。跨重启不缓存任何东西。

**还有哪些已知失败模式？**

| 现象 | 可能原因 | 检查 |
|---|---|---|
| `GangConfigured=False`，消息中写明某个 CRD、字段或拓扑 `level` | 后端版本太旧、拓扑 CRD 未安装，或 `level` 与集群中任何 `HyperNode.spec.tierName` / `ClusterNetworkTopology` `topologyLayer` 都不匹配 | `kubectl get crd hypernodes.topology.volcano.sh clusternetworktopologies.scheduling.koordinator.sh`、`kubectl get hypernodes`、`kubectl get clusternetworktopology default -o yaml` |
| `GangConfigured=False`，消息中写明 `minReplicas` 与 `networkTopology` 或 `dependencies` 冲突 | 使用了不支持的组合（Koordinator 上同时启用拓扑与 `minReplicas < replicas`，或同一 gang 内角色存在阻塞式 `role.dependencies`） | 调整 `minReplicas` / `networkTopology` 或移除 gang 内部角色间的 `dependencies` |
| Pod Pending，koord-scheduler 报 `no candidate topology nodes can accommodate job` | 节点缺拓扑标签，或单个域内容量不足 | `kubectl get clusternetworktopology default -o yaml`（`status.detailStatus`），以及 koord-scheduler 日志 |
| Koordinator 上拓扑约束未生效 | `koord-scheduler` 配置中 `Coscheduling` 插件参数 `awareNetworkTopology` 仍为默认值 `false` | 检查 `koord-scheduler` ConfigMap / 插件参数并显式设置 `awareNetworkTopology: true` |
| Volcano 上 Pod Pending，并带网络拓扑相关消息 | HyperNode 没有覆盖这些节点，或该层级任意单个域内容量不足 | `kubectl get hypernodes` |
| Pod Pending 且没有任何事件 | koord-scheduler 在 `PreEnqueue` 拒绝了它们，这不会产生 Pod 事件（gang 尚未凑齐或未初始化）；或者 `schedulerName` 指向一个未运行的调度器 | `kubectl -n koordinator-system logs deploy/koord-scheduler \| grep "PreEnqueue failed"`，并对照 `--scheduler-profile-name` 与实际部署的调度器名 |
| Koordinator Pod 带有 `gang.scheduling.koordinator.sh/timeout=true` 注解 | 超过 gang 等待时间，koord-scheduler 永远不会再重试这些 Pod | 删除这些 Pod，RoleInstance 控制器会重建它们 |

**SLO 未达成时应怎么做？**
先按上表排查，再看调度器自己的诊断信息（Koordinator 可用 Coscheduling 调试端点
`/apis/v1/plugins/Coscheduling/gang/<namespace>/<name>`）。

## 实现历史

- 2026-12-05：为 v0.10.0 路线图（[#653](https://github.com/sgl-project/rbg/issues/653)）
  创建 KEP（`provisional`）。
- 2026-12-05：在集群上复现了现有后端无法在 koord-scheduler 上实现 gang 调度（见
  [Koordinator 现状](#koordinator-现状)）。
- 2026-12-06：对照 Volcano v1.14.0/v1.14.4 与 Koordinator v1.8.0 源码核实后，更新能力矩
  阵、Alpha 阶段 `level` 存在性校验、运行时 watch 与 `observeGangWaiting` 状态聚合、
  Volcano 存量升级保护，以及后端切换迁移步骤与同 gang 角色依赖校验。

## 缺点

1. 层级名与后端绑定，拓扑策略的可移植性不如固定词表。
2. Koordinator 后端每个 RBG 会创建多个 PodGroup，比一个 PodGroup 更难阅读。
3. Koordinator 与 Volcano 的能力并不对等。能力矩阵和准入错误让差异可见，但用户仍需了解
   这些差异。

## 备选方案

1. **让 scheduler-plugins 后端兼容 Koordinator。** 这意味着在另一个组再建一个 PodGroup，
   并改变已有 Pod 的标签。这会改动所有现有 gang 负载的模板，还会把两个调度器的契约混在
   一个后端里。
2. **不建 PodGroup，用 Pod 注解声明 Koordinator gang。** 这样 `min-available`、
   `total-number` 和 `groups` 都会进入 Pod 模板：角色扩缩容会改变每个 Pod 模板，修改策略
   也会变成更新 Pod。
3. **每个 RBG 一个 Koordinator PodGroup。** 无法表达按角色最小副本；以后改成每角色一个
   PodGroup 时，Pod 标签值会变。
4. **vendor Koordinator 的 Go module。** 它会引入 `k8s.io/kubernetes`，并把 RBG 绑到
   Koordinator 的 Kubernetes 版本上。维护几个本地类型成本更低。
5. **把拓扑放进 RBG 或角色 spec。** KEP-430 已把调度协同放在 CoordinatedPolicy 中，拆开
   会让同一关注点分散到两个对象里。
6. **扩展独占拓扑或渲染 Pod 亲和。** 仍然只有一层，无法对整个 gang 装箱，并且会改动 Pod
   模板、触发滚动更新。
7. **Kueue 拓扑感知调度（TAS）。** 它工作在准入阶段，依赖 Kueue 自己的 Workload 对象，
   需要 RBG 目前没有的 Kueue 集成。将来可以作为一个后端。
8. **固定层级词表（`Rack`、`Block`、`Spine`）加映射配置。** 会多出一个配置面，而且仍然
   需要按集群做映射。以后可以叠加在透传形式之上，不会破坏现有用法。

## 所需基础设施（可选）

- 一个在 kind 中（通过 Helm）安装 Koordinator v1.8 的 CI e2e 环节，与
  `.github/workflows/e2e-test.yml` 中现有的 scheduler-plugins 和 Volcano 环节并列。
  在 kind 中 koordlet 会 CrashLoop（`inotify_add_watch /host-cgroup/kubepods.slice:
  no such file or directory`），导致 `helm install --wait` 超时。koord-scheduler 和
  koord-manager 不依赖它即可运行并完成 gang 调度，所以该环节不能等待 koordlet
  DaemonSet 就绪。
- 拓扑 e2e fixture：模拟 spine/block 布局的节点标签、Volcano 用的 HyperNode，以及
  Koordinator 用的 `ClusterNetworkTopology`。
