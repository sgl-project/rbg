# KEP-541 面向 PD 分离推理的 Prefill/Decode 运行时角色切换

[English](README.md) | 简体中文

<!-- toc -->

- [发布签核清单](#发布签核清单)
- [摘要](#摘要)
- [动机](#动机)
    - [目标](#目标)
    - [非目标](#非目标)
- [提案](#提案)
    - [用户故事](#用户故事)
    - [说明、限制与注意事项](#说明限制与注意事项)
    - [风险与缓解措施](#风险与缓解措施)
- [设计细节](#设计细节)
    - [契约](#契约)
    - [声明运行时使用的键](#声明运行时使用的键)
    - [为什么外部写入的值能保留下来](#为什么外部写入的值能保留下来)
    - [切换流程](#切换流程)
        - [路由成员如何更新](#路由成员如何更新)
    - [切换执行器的部署位置](#切换执行器的部署位置)
    - [测试计划](#测试计划)
        - [测试的前置调整](#测试的前置调整)
        - [单元测试](#单元测试)
        - [集成测试](#集成测试)
        - [端到端测试](#端到端测试)
    - [阶段晋级标准](#阶段晋级标准)
        - [Alpha](#alpha)
        - [Beta](#beta)
        - [GA](#ga)
        - [弃用](#弃用)
    - [升级与降级策略](#升级与降级策略)
    - [版本偏差策略](#版本偏差策略)
- [生产就绪性评审问卷](#生产就绪性评审问卷)
    - [启用与回退特性](#启用与回退特性)
    - [发布、升级与回退规划](#发布升级与回退规划)
    - [监控要求](#监控要求)
    - [依赖项](#依赖项)
    - [可扩展性](#可扩展性)
    - [故障排查](#故障排查)
- [实施历史](#实施历史)
- [缺点](#缺点)
- [备选方案](#备选方案)
    - [请求如何送达，谁写回 RI](#请求如何送达谁写回-ri)
    - [首版 router 与接入协议](#首版-router-与接入协议)
    - [由 RI 控制器维护专用 readinessGate](#由-ri-控制器维护专用-readinessgate)
    - [首期是否纳入注解修复](#首期是否纳入注解修复)
    - [执行器落点与跨仓分工](#执行器落点与跨仓分工)
    - [标签键与启用入口](#标签键与启用入口)
    - [首个实测部署与后续支持边界](#首个实测部署与后续支持边界)
- [所需基础设施](#所需基础设施)

<!-- /toc -->

## 发布签核清单

带有 (R) 的项目必须在*将此增强项列入某个里程碑或发布版本之前*完成。

- [ ] (R) 增强项 issue 已纳入发布里程碑，并链接到 KEP 目录（不是最初提交 KEP 的 PR）
- [ ] (R) KEP 审批人已同意将 KEP 状态设为 `implementable`
- [ ] (R) 已充分记录设计细节
- [ ] (R) 已制定测试计划
- [ ] (R) 已制定阶段晋级标准
- [ ] (R) 已完成生产就绪评审
- [ ] (R) 生产就绪评审已获批准
- [ ] “实施历史”一节已按当前里程碑更新
- [ ] 已编写面向用户的文档
- [ ] 已备齐支撑材料，包括补充设计文档、讨论链接、相关 PR 或 issue 以及发布说明等

## 摘要

SGLang `v0.5.23` 在支持的配置上允许已加载模型的引擎在 Prefill 和 Decode 之间切换。RBG 继续用 `rbg.workloads.x-k8s.io/role-name` 管理拓扑身份，`pdmix-pool` 中的 Pod 则可以在保持自身 UID 和归属的情况下改变服务角色。[SGLang v0.5.23][sglang-release] · [#541 原始需求][issue-541]

本 KEP 在 #596 中描述 RBG 与推理 runtime 的端到端切换设计，分批实施。首期沿用现有 RBG API 和 CRD，提议修复原地更新删除最后一个模板注解时的整表误删，并交付元数据回归和无 GPU 的 v1alpha2 示例。首期依据现有原生 RoleInstance 路径，可以在 RBG 内独立验收。[diw-zw 的联合设计建议][review-co-design] · [提案作者的公开回复][scope-reply]

联合设计的首个拟联调组合为 SGLang Router 与 EndpointSlice 发现。上层以 RI 请求注解发起切换，Patio 通过容器 `readinessProbe` 主动摘流，核验停派和排空后执行引擎切换。RI 控制器根据已核验的引擎结果发布新角色，Patio 确认旧端点撤出后恢复接流。以各实际派流入口的目标池成员及请求记录确认完成。[切换流程](#切换流程) · [首版 router 与接入协议](#首版-router-与接入协议)

## 动机

适合某种工作负载的预填充与解码容量比例会随请求构成变化。提示词长而回答短时，需要更多预填充容量。提示词短而生成内容长时，需要更多解码容量。目前，要调整这个比例，就得销毁引擎实例，再用不同的 `--disaggregation-mode` 重新启动，随之重新加载权重、重新分配 KV 池，并承担一次完整的冷启动开销。

SGLang 消除了这项开销。token KV 池与角色无关，预填充和解码分配相同的 KV 内存结构。切换时仅需销毁并重建少量角色专属的分离模式数据结构，随后重新分派调度器事件循环。上游报告显示，连续切换角色 100 次后，权重、KV 缓存、CUDA Graph、GPU 空闲显存和线程数指标均保持平稳。

这项契约基于 RBG 预发布版 `v0.9.0-alpha.5` 的两处实现。[RBG v0.9.0-alpha.5][rbg-release]

1. RoleInstance 创建 Pod 时从组件模板获取标签与注解。稳态调谐不会把模板元数据重新应用到存量 Pod 上。[创建逻辑][instance-core]
2. 原地更新比较**新旧 ControllerRevision 中的模板元数据**来生成补丁，再将补丁应用到最新读取的 Pod（[`inplace_update_defaults.go`][pod-inplace-defaults]）。

原 issue 希望用测试和文档固定这两项行为。已有 envtest 原型覆盖了部分路径；删除最后一个模板注解的复现，也说明仅比较版本差异仍不足以保证其他注解得到保留。

### 目标

1. 给出 `sgl-router` EndpointSlice 模式下从切换请求到目标池实际接流的端到端设计，定义 RI、Pod、Patio、引擎和 Router 的职责及可观察的安全条件。
2. 在原生 RoleInstance 路径上用回归测试固定外部自管键的元数据契约，并提议逐键删除明确移除的模板注解。
3. 提供可复现的无 GPU v1alpha2 示例，演示 Standalone 模板初值、同一 UID 上的外部自管键和重建后的结果。

### 非目标

1. 首期沿用现有 RBG API 和 CRD。联合切换的启用、接流探针和写回权限在联调设计中评估。
2. 由上层决定何时切换和选择哪个实例。请求排空、KV 传输和引擎切换继续归 runtime 和引擎处理。
3. 工作负载的生命周期、调度和拓扑身份保持现有语义。首期验收以 RBG 本地回归与文档示例为准，真实引擎与路由在后续联调。

## 提案

采用 #541 的四角色拓扑。固定角色继续提供基础容量，运行时切换只改变 `pdmix-pool` 中目标实例的服务身份。

| 角色 | 含义 |
| --- | --- |
| `prefill` | 固定执行预填充的工作负载 |
| `decode` | 固定执行解码的工作负载 |
| `router` | 路由及流量入口 |
| `pdmix-pool` | 可切换角色的引擎池 |

首期验证 RBG 的元数据契约。联合设计从 RI 请求注解开始，以 readiness 控制接流资格，以 Pod 服务角色标签选择 P/D Service，最后由 `sgl-router` 的实际派流确认完成。[元数据契约](#契约) · [测试计划](#测试计划) · [切换流程](#切换流程) · [组件职责](#切换执行器的部署位置)

### 用户故事

#### 故事 1

作为推理平台的运维人员，我希望能调整运行中部署的 P:D 比例，无需冷启动引擎。这样，即使请求中提示词和生成内容的长度分布发生变化，也能避免重新加载权重和容量短时下滑。

#### 故事 2

作为 runtime 开发者，我希望知道从哪里取得本次切换目标、何时可以发布服务角色，以及在执行中断后如何恢复同一次操作。

#### 故事 3

作为 RBG 维护者，我希望一旦有人引入针对存量 Pod 的偏差纠正逻辑，测试就会失败，避免一项看似合理的变更悄然破坏所有依赖运行时切换的部署。

### 说明、限制与注意事项

#### `spec.roles[].labels` 的传播范围

当前 RBG 将 `spec.roles[].labels` 写到 RoleInstanceSet。默认 Stateful 路径创建 RI 时复制这些标签。Pod 创建时使用组件模板的元数据与实例身份键。给存量 RI 改标签目前没有持续投影到存量 Pod 的契约。首期示例在 Pod 模板中设置初值，联合设计中的服务角色传播是新增的控制器行为。[RoleInstanceSet 标签][ris-labels] · [新 RI 创建][ri-labels] · [Pod 创建][instance-core]

#### 接流就绪状态与服务角色

Patio 的就绪探针表示该实例能否接收新请求。Kubernetes 支持容器用独立的就绪探针在维护期间主动暂停接流。服务角色标签表示应由哪个 P/D Service 选择该 Pod。摘流时保留旧标签，等探针使 Pod 不就绪后，再核验旧池实际停派。恢复接流前，核验引擎健康和实时角色，发布新标签，并确认旧 Service 的 EndpointSlice 已撤出该 Pod UID。[Kubernetes 主动退出服务][k8s-readiness-maintenance] · [切换流程](#切换流程) · [EndpointSlice 就绪条件][k8s-slice-ready]

#### Patio 注入与工作负载更新

`spec.roles[].engineRuntimes[].profileName` 引用 `ClusterEngineRuntimeProfile`，用于在部署时注入 Patio 容器和 Downward API 卷。`ClusterEngineRuntimeProfile.spec.updateStrategy` 已弃用，控制器从未用它触发滚动更新。需要变更已被引用的 profile 时，发布新 profile 并按工作负载策略迁移引用。参与切换的新 Pod 在核对实例身份、引擎状态与服务角色前由 Patio 返回 `/ready=503`。[运行时配置与变更边界][profile-doc] · [v1alpha2 注入示例][engine-runtime-example]

#### 缩容时无法识别哪些 Pod 正在提供哪类服务

默认 Stateful 路径下，缩减角色副本会让 RoleInstanceSet 优先删除高序号的整个 RoleInstance。[`newComponentPodGroup`][instance-core] 处理的是同一个 RoleInstance 内的组件 Pod。两处都不会根据服务角色调整缩容顺序。[实例缩容逻辑][stateful-scale]

例如，将 `pdmix-pool` 从 8 个连续编号的实例缩到 6 个，序号 6 和 7 的实例会先被移除。若最后两个 Prefill 恰好在这两个实例上，剩余池会失去 Prefill 容量。缩容前，运维人员或外部控制面应核对待删除实例的实时角色、剩余容量以及需要预先撤回的流量。

#### 哪些系统标签会影响 Pod 的存续

`controller-revision-hash` 由 RBG 维护。更新后找不到匹配的 ControllerRevision 可能触发 Pod 重建。`rbg.workloads.x-k8s.io/component-id` 在原生 RI 路径用于识别组件，无法解析的值会使 Pod 进入删除路径。首期元数据契约按键的实际归属限定范围。[键归属评审][review-keys] · [组件身份解析][instance-utils] · [实例调谐][instance-scale]

#### 上游后端和并行策略的限制

联合验证限定为同构 P/D，使用同一 Pod UID 和持续运行的引擎进程，保持 TP、DP、EP 和模型拓扑。需使用包含运行时切换接口且启用 `--enable-pd-role-switch` 的 SGLang 构建。KV 传输后端须声明 `supports_role_switch` 并实现清理钩子。上游报告的端到端结果使用 MoRI、TP 8 的 MoE 配置和 AMD MI355X、MI300X。EP、DP attention、all-to-all 及其他后端或硬件组合须按部署验证。MoRI 的 all-to-all 分发缓冲区按启动角色分配。[SGLang 上游验证][sglang-pr]

### 风险与缓解措施

| 风险 | 缓解措施 |
| --- | --- |
| 原地更新覆盖外部自管键 | 回归覆盖立即写入、宽限期后的写入和仅推进 revision。删除最后一个模板注解时验证逐键移除，并检查更新完成。 |
| 新传播行为影响既有工作负载 | 只为参与切换的实例投影约定的切换请求、服务角色键及操作标识。验证升级前后的未参与对象保持相同的模板、revision 和 Pod UID。 |
| 入口仍派新请求，或仍有请求和 KV 在途 | 分别确认入口停派和引擎排空，再调用引擎。 |
| 旧操作、进程重启或 Pod 重建后发布了陈旧角色 | 绑定操作编号、RI UID、Pod UID 和进程身份。恢复时重读当前角色、健康和路由成员。 |
| 多个 EndpointSlice 或 Router 收敛时机不同 | 停派按所有实际派流入口确认。恢复就绪前核对新标签和旧 Service 的全部 EndpointSlice，恢复后核对同一 UID 只在目标池接流。 |
| 缩容移除某一角色的最后一个实例 | 核对 Stateful 缩容目标 RI 的实际服务角色和池内剩余容量。 |

## 设计细节

### 契约

**首期外部自管键。** 本契约适用于原生 RoleInstance 路径中由用户或外部组件负责、且 RBG 不管理的自定义标签和注解。控制器维护的 `controller-revision-hash` 和 `rbg.workloads.x-k8s.io/` 下的系统键由 RBG 更新。[键归属评审][review-keys]

| 事件 | 可依赖的行为 |
| --- | --- |
| 创建 Pod，或同名 Pod 以新 UID 重建 | 从当时的模板初始化。只存在于旧 Pod 的外部值不会继承。 |
| 同一 UID 经历调谐或受支持的原地更新，模板里的对应键未变 | 保留存量 Pod 上的外部值。两版模板均未声明该键时也适用。 |
| 新模板显式新增、修改或删除某键 | 对该键应用模板差异，保留其他未变化的外部键。 |

**后续服务角色。** 对参与切换的实例，由 RI 控制器独占约定 Pod 服务角色键的写入，并将当前操作及获准发布的服务角色传播到匹配 UID 的存量 Pod。传播只更新约定的 Pod 元数据，保留组件模板、revision、拓扑身份和其他自管键。新 Pod 以新 UID 开始，旧操作对该 UID 失效。RBG 继续负责拓扑与生命周期，Patio 执行切换，Router 通过 EndpointSlice 维护成员。[联合设计评审][review-co-design] · [请求与 RI 写回选项](#请求如何送达谁写回-ri)

### 声明运行时使用的键

以下无 GPU 的 Standalone 示例验证首期外部自管键契约。初始标签位于 Pod 模板的 `metadata.labels`。示例中的键名供练习，联合设计中的键名与启用方式仍在评审。[标签键与启用入口](#标签键与启用入口)

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: sglang-pd
spec:
  roles:
    - name: pdmix-pool
      replicas: 1
      standalonePattern:
        template:
          metadata:
            labels:
              # Workload identity used by the Service selector.
              app: sglang-pd
              # Example user-managed label for the first slice.
              inference.workload.x-k8s.io/pd-role: decode
          spec:
            containers:
              - name: example
                image: registry.k8s.io/pause:3.10
```

```yaml
apiVersion: v1
kind: Service
metadata:
  name: pd-prefill
spec:
  selector:
    app: sglang-pd
    inference.workload.x-k8s.io/pd-role: prefill
  ports:
    - port: 8000
      targetPort: 8000
```

在同一个验证命名空间创建这两个对象，并在该命名空间执行以下命令。用 `kubectl get pod <pod-name> -o jsonpath='{.metadata.uid}'` 获取 Pod UID，用 `kubectl get endpointslices -l kubernetes.io/service-name=pd-prefill -o go-template='{{range .items}}{{range .endpoints}}{{with .targetRef}}{{with .uid}}{{println .}}{{end}}{{end}}{{end}}{{end}}'` 查看 Prefill Service 的端点 UID。

1. **模板初值。** 等池内 Pod 就绪后，记录名称和 UID。确认 `pd-role=decode`，且 `pd-prefill` 的 EndpointSlice 不包含该 UID。
2. **存量 Pod 标签。** 用 `kubectl label pod <pod-name> inference.workload.x-k8s.io/pd-role=prefill --overwrite` 修改标签。等调谐与发现收敛，确认标签为 `prefill`，Pod UID 保持不变，且 `pd-prefill` 的 EndpointSlice 包含这个 UID。
3. **重建。** 删除该测试 Pod 并等待 RBG 补建。确认替换 Pod 的 UID 不同，标签从模板恢复为 `decode`。等替换 Pod 就绪且 EndpointSlice 收敛后，确认 `pd-prefill` 的 EndpointSlice 不再包含旧 UID，也不包含新 UID。

这个示例验证标签保留、重建初始化与 Service 选择条件。Pod 运行的是 `pause` 容器。

使用固定地址或经 Service VIP 寻址的部署需单独验证实际派流路径和 PD bootstrap 配对。[固定示例][pd-standalone] · [服务发现评审][review-discovery]

### 为什么外部写入的值能保留下来

RI 创建 Pod 时从组件模板取初值。原地更新根据**新旧 ControllerRevision** 的模板差异生成元数据补丁，再将补丁应用到最新读取的 Pod。立即更新、宽限期后的第二次写入和 `onlyUpdateRevision` 都有并发冲突重试。回归测试同时改变镜像和明确的模板键，用两者均生效证明 Pod 元数据写入路径经过测试。[Pod 创建][instance-core] · [补丁生成][pod-inplace-defaults] · [写入路径核查][review-cheyang]

**首期拟修复的注解缺陷。** 开发期间的本地 envtest 复现了在更换镜像、删除最后一个模板注解时生成 `{"metadata":{"annotations":null}}`，导致外部注解和原地更新状态一起消失。拟在补丁生成时只列出旧模板移除的键，例如 `{"metadata":{"annotations":{"example.com/template":null}}}`。RBG `v0.9.0-alpha.5` 仍使用同一补丁生成路径。逐键补丁的合并语义已核对，发布版 envtest 复现及修复回归仍待完成。升级前保存的延迟补丁仍按已有内容执行。[补丁生成][pod-inplace-defaults] · [宽限期写入][pod-inplace]

### 切换流程

以下以 `pdmix-pool` 中的单 Pod Standalone RI 为例。目标 Pod 起初提供 Prefill，两个角色池还有其他可用成员。首轮用 `sgl-router` 的 EndpointSlice 发现进行联合验证，全程追踪同一 Pod UID、同一引擎进程和本次操作编号。Prefill 和 Decode 使用同构配置，切换期间保留 TP、DP、EP 和模型拓扑。示例采用 Patio 的 HTTP `readinessProbe`，Patio 限权写回 RI。注解、标签及结果阶段均为示例，正式接口待评审。[联合设计评审][review-co-design] · [请求与 RI 写回选项](#请求如何送达谁写回-ri)

```mermaid
sequenceDiagram
    participant Requester as 上层请求提交方
    participant RI as RoleInstance
    participant RBG as RI 控制器
    participant Patio
    participant Pod as 目标 Pod 与 kubelet
    participant Discovery as Service 与 EndpointSlice
    participant Router as sgl-router
    participant Engine as SGLang

    Requester->>RI: 提交目标 Decode、操作编号及目标身份
    RI-->>RBG: 控制器读取请求
    RBG->>Pod: 校验身份并投影本次请求注解
    Pod-->>Patio: Downward API 卷提供请求
    Note over Patio,Engine: 绑定当前引擎进程，核验实时角色为 Prefill
    Patio->>Patio: 关闭进程内接流开关
    Pod->>Patio: kubelet 探测 GET /ready
    Patio-->>Pod: HTTP 503
    Pod-->>Discovery: Pod Ready=False，仍带 prefill 标签
    Discovery-->>Router: 旧池失去该 UID 的可就绪端点
    Patio->>Discovery: 核对旧 Service 的所有切片均无该 UID 的就绪端点
    Patio->>Router: 核对所有实际派流入口
    Router-->>Patio: 旧池停止向目标派新请求
    Note over Patio,Engine: 独立确认在途请求、队列及 KV 传输排空
    Patio->>Engine: POST /pd_role_switch，目标 Decode
    Patio->>Engine: 核验引擎健康与 GET /model_info
    Engine-->>Patio: 同一引擎进程健康，实时角色为 Decode
    Patio->>RI: 条件写入 EngineVerified，记录实时角色 decode
    RI-->>RBG: 控制器读取发布结果
    RBG->>Pod: 向同一 UID 的 Pod 投影 decode 标签
    Note over Patio: /ready 继续返回 503
    Pod-->>Patio: Downward API role 文件显示 decode
    Patio->>Discovery: 核对旧 Service 的所有切片已撤出该 UID
    Patio->>Router: 再核对各旧入口仍停派
    Patio->>Engine: 复核同一进程的健康与实时角色
    Patio->>Patio: 恢复进程内接流开关
    Pod->>Patio: kubelet 探测 GET /ready
    Patio-->>Pod: HTTP 200
    Pod-->>Discovery: Pod Ready=True
    Discovery-->>Router: 目标 Service 发布可就绪端点
    Patio->>Router: 验证同一 UID 只在目标池接流
    Patio->>RI: 确认目标 Pod 处理了一个 Decode 请求后条件写入 Completed
```

1. **提交并投影请求。** 获授权的上层 `PATCH` 目标 `RoleInstance.metadata.annotations["inference.workload.x-k8s.io/role-switch-request"]`，写入 `operationId`、`targetRole: decode`、`riUID` 和 `podUID`。实例注解更新保持 revision 的模板输入，重试沿用同一编号，服务端拒绝覆盖活动操作。RI 控制器校验两个 UID 和 Pod 归属，再将请求写入目标 `Pod.metadata.annotations` 的同名键，由 Downward API 投影到 `/var/run/rbg/switch/request`。Patio 重读投影，核对 RI 当前请求和本 Pod UID，绑定当前引擎进程，并从 `GET /model_info` 核实当前角色为 Prefill。[RI 监听][ri-watch] · [Revision 输入][ri-revision] · [Downward API 卷][downward-volume]
2. **通过 Patio 探针摘流并排空。** 在创建 Pod 时配置 Patio 容器的 `readinessProbe.httpGet`，指向 `path: /ready` 和 `port: 9091`。切换时 Patio 将进程内接流开关（如 `acceptingTraffic`）设为 `false`，让 `/ready` 返回 `503`，并保留 `prefill` 标签。kubelet 将 Patio 容器的 `ready` 更新为 `false`，据此更新 Pod 的 `ContainersReady` 和 `Ready`。两个 P/D Service 均设置 `spec.publishNotReadyAddresses=false`。Patio 通过只读权限或受信任的观察方核对旧 Service 的全部 EndpointSlice，按 `endpoints[].targetRef.uid` 确认该 UID 已撤出或对应端点的 `conditions.ready=false`，再确认所有实际 Router 已停止向它派新请求。停派后独立确认在途请求、等待队列和 KV 传输已排空。[Kubernetes 探针][k8s-readiness-probe] · [EndpointSlice 就绪条件][k8s-slice-ready] · [摘流评审][review-drain]
3. **切换并核验引擎。** SGLang 以 `--enable-pd-role-switch` 启动。Patio 从同一 Pod 访问引擎管理地址，调用 `POST /pd_role_switch`，请求 JSON 设置 `new_role: decode`，首次捕获 Decode CUDA graph 时带 `decode_cuda_graph_memory_gb`。记录响应的 `success` 和 `safe_to_restore`。引擎仍忙时继续摘流，调用超时后先核对当前进程和实时角色，再决定是否重试。随后独立确认同一进程的 `GET /health_generate` 返回 `200`，且 `GET /model_info` 返回 `disaggregation_mode: decode`。Patio 的 `/ready` 在此阶段继续返回 `503`。[v0.5.23 HTTP 切换接口][engine-switch-http] · [引擎切换][engine-switch] · [引擎健康][engine-health] · [实时角色][engine-live]
4. **发布新角色，由 Patio 恢复就绪。** Patio 条件更新自身 `RoleInstance.metadata.annotations["inference.workload.x-k8s.io/role-switch-result"]`，写入 `observedRole: decode`、`phase: EngineVerified`，关联本次操作、RI、Pod 和引擎进程。RI 控制器核对结果后独占写入同 UID Pod 的 `metadata.labels["inference.workload.x-k8s.io/pd-role"]`，将值改为 `decode`。Patio 经 `/var/run/rbg/switch/role` 读到新标签，确认旧 Service 的所有 EndpointSlice 已移除该 UID、旧入口仍停派，并复核当前操作及同一进程的健康和实时角色。满足这些条件后，Patio 将进程内接流开关设为 `true`，使 `/ready` 返回 `200`。RI 结果写入使用 `metadata.resourceVersion` 或等效条件保护并发，冲突时重读并复核当前阶段。[RI 写回选项](#请求如何送达谁写回-ri)
5. **验证新池实际派流并记录完成。** `/ready` 恢复 `200` 后，等待 kubelet 算出 `Pod Ready=True`，目标 EndpointSlice 发布同 UID 的 `ready=true` 端点。再从每个实际 Router 的成员和请求记录核对同一 `{namespace}/{podUID}` 只在 Decode 池可接流。发送验证请求，用请求 ID 关联 Router 派流记录及同一 Pod 的引擎日志，确认该 Pod 确实执行 Decode。随后有条件地将 RI 原结果注解的 `phase` 更新为 `Completed`。反向演练使用新的 `operationId`，核对旧 Decode 池停派、实际生效的 Prefill bootstrap port，以及同一 Pod 上的 Prefill 派流和 KV 传输。

**恢复。** Patio 启动或重启时 `/ready` 默认返回 `503`。依据持久化的 RI 请求、结果和投影的角色标签，重查本次操作、Pod UID、引擎进程、健康、实时角色和旧入口。若同一进程已健康地处于目标角色，从结果写回或发布阶段接续，按第 4 步复核后恢复就绪。引擎进程或 Pod UID 更换会使旧结果失效。状态不明、引擎不健康或必要入口无法核验时保持摘流。若恢复旧角色，先确认引擎允许恢复且旧角色健康，再确认该角色的标签生效及其他角色的端点撤出。放行后按第 5 步核验派流，发现角色池不一致时重新返回 `503`。[引擎拒绝与恢复语义][review-cheyang]

#### 路由成员如何更新

P/D 两个 Service 分别按 Pod 服务角色标签选择成员，并设置 `publishNotReadyAddresses=false`。RBG 自动生成的拓扑 headless Service 使用 `true`，此发现路径使用独立的 P/D Service。Router 的 `--prefill-selector` 和 `--decode-selector` 匹配 EndpointSlice 自身的标签。部署须保证 Service 与 EndpointSlice 的标签满足相应 Router selector。P/D Service 的正式归属待确认。[RBG 拓扑 Service][rbg-topology-service] · [部署指南][sgl-rbg-guide] · [EndpointSlice 分类][sgl-slice-classify] · [EndpointSlice 就绪条件][k8s-slice-ready]

SGLang `v0.5.23` 标签下的 `sgl-router` 源码会跳过 `ready=false` 的端点，并按 Pod UID 合并多个 EndpointSlice 的成员。核验摘流时需要查看所有相关切片和实际 Router，确认旧成员撤回且新派流停止。在旧切片撤回 UID、恢复就绪并发现新成员后，核查实际角色池。成员重新加入或缺少 Prefill bootstrap port 时可能重新探测，`/server_info` 的启动角色可能覆盖发现结果。[就绪筛选][sgl-slice-ready] · [成员合并][sgl-slice-union] · [重新探测][sgl-router-discovery] · [端口重试][sgl-port-retry]

<<[UNRESOLVED 首版路由支持]>>

[SGLang #53570 复现记录][router-live-role-issue] · [SGLang PR #54097][router-live-role-fix]

进入 `implementable` 前须完成下述 Kubernetes 复测，确定首版支持的 Router 发布版和制品，并明确读取实时角色和有效 Prefill 端口所需的上游修复或可验证的替代流程。目标部署的真实双向流量另行验收。[端到端测试](#端到端测试) · [首版 router 与接入协议](#首版-router-与接入协议) · [路由评审][review-cheyang]

<<[/UNRESOLVED]>>

### 切换执行器的部署位置

| 组件 | 联合设计职责 |
| --- | --- |
| 上层请求提交方 | 指定目标实例、目标角色和操作编号。经授权在 RI 写入请求注解。 |
| RBG 的 RI 控制器 | 管理拓扑与生命周期，向匹配 UID 的 Pod 投影请求和获准发布的角色。独占写入约定的 Pod 服务角色键。 |
| Patio | 通过 Downward API 读取并核验本次请求，通过自己的 readiness 探针摘流和恢复接流。确认实际停派及排空，调用并核验引擎切换，按操作写回或报告结果，处理重试与恢复。 |
| kubelet | 执行 Patio 的容器就绪探针，并据此更新容器就绪状态和 Pod `Ready`。 |
| SGLang 与 Router | SGLang 执行切换并报告实时角色和健康。Router 通过 EndpointSlice 发现维护成员，各实际派流入口提供撤回和入池的验证依据。 |

仅为显式启用切换的 Pod 配置 Patio 探针。通过 `ClusterEngineRuntimeProfile` 注入时，`readinessProbe` 和 `livenessProbe` 配在 `spec.containers` 的 Patio 容器定义中。`/ready` 是 Patio 拟新增的接流探针，`/health` 用于 liveness，引擎管理接口在摘流期间仍须可达。Patio 控制循环负责核验状态并更新进程内接流开关，探针只读取该开关。新 Pod 在初始标签与健康引擎的实时角色匹配、且没有未处置的活动操作后才首次开放接流。Patio 无需写 `pods/status`。RBG `v0.9.0-alpha.5` 的默认策略会根据 `ContainersReady` 判定实例运行就绪，可能影响同 RI 的其他 Pod，故本例限定为单 Pod。[Runtime profile 容器定义][profile-containers] · [Patio 主干健康接口][patio-health-route] · [RBG 实例就绪联动][ri-readiness-lifecycle]

<<[UNRESOLVED 请求授权与 RI 写入接口]>>
请求入口的最终授权方式、结果写入接口、标签键名、启用入口和观察权限待评审。首轮优先验证 Patio 限权写自身 RI 的约定结果键。若现有接口不能满足限权、拒绝过期操作和重启恢复，评估由控制面核验 Patio 报告后写 RI。[请求与 RI 写回选项](#请求如何送达谁写回-ri) · [标签键与启用入口](#标签键与启用入口)
<<[/UNRESOLVED]>>

### 测试计划

- [x] 我们理解，在提交实现此增强所需的改动前，相关组件的负责人可能会要求更新现有测试，以确保代码足够可靠。

##### 测试的前置调整

首期使用 `test/envtest/testutil` 启动 etcd、kube-apiserver 和 RBG 控制器。envtest 中由测试模拟 kubelet 上报容器状态及新的 `ImageID`，并等待 `InPlaceUpdateReady=True`。历史原型使用默认的立即更新策略，且未接入准入 webhook。原型验证的是控制器写入存量 Pod 的行为，现有 RBG 变更型 webhook 的目标为 RBG 自定义资源。[源码核查][review-cheyang]

##### 单元测试

- 对比新旧 revision 的模板元数据，验证未变键不进入补丁，新增、修改或删除只影响相应的键。仅改镜像时断言 `MetaDataPatch == nil`，另用实际更改模板注解的场景验证元数据写入路径。
- 针对最后一个模板注解被移除的情况，分别验证新模板省略注解和使用空映射。应用补丁后，只有模板所移除的键消失，外部自管注解与原地更新状态注解都保留。

##### 集成测试

**已有证据。** 开发期间的 envtest 原型覆盖调谐、外部注解保留和立即原地更新。在更新镜像和模板注解的用例中，将补丁生成时的旧模板元数据替换为空 `ObjectMeta`，外部标签断言随即失败。此变异只覆盖该用例。开发期间也复现了同一 Pod UID 上删除最后一个模板注解导致的整表清空，并用补丁库验证逐键删除的合并行为。上述测试待在 RBG `v0.9.0-alpha.5` 复跑。

**待补的首期回归。** 扩容后验证原 UID 和外部自管键保留、新副本取得模板初值。删除并补建同名 Pod 后验证新 UID 及模板初值，旧 Pod 的外部注解不继承。更新镜像和模板注解时核对两者都在同一 UID 上生效，等待模拟的 kubelet 状态推进，再核对外部键。另测宽限期后的第二次写入、`onlyUpdateRevision` 和最后一个模板注解被删除的场景。逐键修复要覆盖立即更新和新生成的延迟更新，并检查更新过程中的状态注解及完成后的外部键。

**待验证的 RI 传播。** 验证重复调谐、并发原地更新、过期操作和同名 Pod 换 UID。只允许向身份匹配的当前 Pod 投影本次操作的发布值，保留其他自管键。对尚未启用联合功能的既有工作负载，对照控制器升级前后的渲染模板、RoleInstanceSet revision、Pod revision hash 与 UID，确认升级不会触发工作负载滚动。

##### 端到端测试

**Kubernetes 路由回归待复测。** 在包含 #54097 修复的 `sgl-router` 构建上用同一套假引擎重跑 #53570，记录实际 Router 制品和 Kubernetes 版本。以 `v0.1.0` 发布镜像的结果为对照，用最终成员日志、`sgl_router_workers` 指标和解析的端口核对以下两条路径。[复现步骤][router-live-role-issue] · [修复 PR][router-live-role-fix]

- **摘流后重入。** 以 Prefill 启动覆盖 Prefill → Decode → Prefill，并以 Decode 启动覆盖 Decode → Prefill。每次先确认旧成员撤出，再恢复就绪。同一 Pod UID 收敛后只出现在目标角色池。切到 Prefill 时，解析的 bootstrap port 须与 worker 的监听端口一致。
- **持续就绪时重探测。** 手工维护 EndpointSlice，保持 `ready=true` 并模拟 Decode → Prefill。观察缺少 bootstrap port 触发的重探测，确认同一 UID 留在 Prefill 池，解析的端口与 worker 的监听端口一致，并在后续探测中保持正确。

随后在有 kubelet 的集群使用固定制品的 `sgl-router` 和可观测的假引擎联调 Patio。验证 Patio 初始或重启时 `/ready=503`，直到核对当前操作和实例后才恢复。切换期间验证 kubelet 根据探针更新 Pod `Ready`，存活探针继续成功。只有新标签已生效且旧 Service 的全部切片均不再含该 UID，`/ready` 才可恢复 `200`。覆盖控制器和 Patio 重启、旧回执、同名新 UID、进程更换和实际入口失联。验证 P/D Service 与 EndpointSlice selector、`ready=false` 的筛选，以及多切片和多个实际入口的收敛。[路由成员更新](#路由成员如何更新) · [路由评审][review-cheyang]

在选定的发布组合上，以支持角色切换的引擎和 KV 后端在 GPU 环境完成同一 Pod UID、同一进程的 Prefill → Decode → Prefill。逐段核对实际停派、在途请求及 KV 排空、引擎健康与实时角色、标签发布、旧 EndpointSlice 撤出、就绪恢复、实际入池和请求 ID 对应的推理结果。切回 Prefill 时核对 bootstrap port 和真实 KV 传输。覆盖引擎仍忙或切换失败、调用超时、Patio 在写回前重启及实际入口失联。这是后续联合验收，首期已有证据来自本地元数据验证。[切换流程](#切换流程) · [上游引擎验证][sglang-pr]

### 阶段晋级标准

#### Alpha

- 维护者认可 RBG 侧的元数据契约并确认首期范围，包括所提注解修复是否一并交付。
- 回归测试在 CI 运行，覆盖立即更新、宽限期后的第二次写入和仅推进 revision 三处写入，并证明各用例能发现外部值被覆盖。
- 交付契约文档和 v1alpha2 示例，读者可以设置 Pod 模板初值，修改存量 Pod 的自定义键，并核对重建后的初值。

#### Beta

- 由社区选定的执行器实现摘流、排空、切换、重新发布和失败恢复，并具备所需权限。
- 在选定的 `sgl-router` 发布组合和支持的后端上通过双向切换测试，确认 Pod 服务角色标签、EndpointSlice 就绪状态、实时引擎角色及实际路由池一致。
- 已记录并测试运行期间修改模板值这一边界情形。
- 已记录缩容与角色切换的相互影响，并明确如何在缩容时维持角色配比。

#### GA

- 至少两个独立部署在一个完整的 RBG 发布周期中使用运行时切换。证据包括 RBG 升级前后池中的 Pod 都按发布的 `prefill` 或 `decode` 角色接流，且 [#541][issue-541] 没有收到标签被恢复原值的事件报告。
- 在受支持的后端上持续运行，复现切回原角色的稳定性。CI 至少一次复现上游连续切换 100 次的结果。
- 所选执行器已公开切换成功率和切换耗时指标，并且至少一家运维方将它们用于告警，使下文的 SLI 得到实际观测。

#### 弃用

首期涉及现有 API、CRD 和原地更新流程，目前未计划弃用字段或接口。

### 升级与降级策略

首期沿用现有 API 和 CRD。逐键删除修复拟作用于修复版本新生成的元数据补丁，覆盖立即执行和新排队的延迟更新。升级前已排队的宽限期计划仍按保存的补丁执行，旧的整表删除记录缺少原模板键集合。降级到旧版后，控制器会按旧规则生成新补丁。已经丢失的外部值由其所有者从原来源重新写入。

对于后续 RI 传播设计，升级应保留未启用工作负载的模板、revision 和 Pod UID。参与切换的 Pod 随适用的 Patio 制品和探针配置部署。停用或降级前，先停止接单并收尾在途操作，再按工作负载发布策略更新执行器及对应探针配置。验证替换 Pod 的引擎角色、容器就绪和实际路由成员。

### 版本偏差策略

首期修复适用于 RBG 现有 API 和 CRD，补丁兼容边界见[升级与降级策略](#升级与降级策略)。联合方案需按实际组合核对 RBG、runtime、引擎、KV 后端和 router 的版本与能力。

- 执行切换以 SGLang `v0.5.23` 为已核对的引擎发布基线，启用 `--enable-pd-role-switch`，且 KV 传输后端具备 `supports_role_switch` 能力。不支持切换时不启动操作。撤回后遇到接口失败或切换结果不明，保持摘流并核实实际状态。[SGLang v0.5.23 切换接口][engine-switch]
- RBG 与选定的执行器须使用兼容的操作记录和服务标签传播语义。恢复时须能根据操作编号、Pod UID 和当前进程判断已完成阶段。完整切换所需的字段或 API 变更随接口方案确定。
- SGLang `v0.5.23` 标签用于核对引擎接口与 Router 源码。首个支持的 Router 制品和版本另行确定，验收覆盖该发布组合的 EndpointSlice 就绪筛选、成员重入、Prefill bootstrap port 重探测及双向派流。[发现模式评审][review-discovery] · [重新探测源码][sgl-router-discovery]

## 生产就绪性评审问卷

### 启用与回退特性

拟议的注解修复随控制器版本生效。联合切换的启用方式待评审。停用时先收尾切换，再随工作负载更新 Patio 和探针配置。重新启用时按新 Pod UID 核验引擎角色和标签，恢复探针后确认实际路由成员。[组件职责与启用方式](#切换执行器的部署位置) · [升级与降级策略](#升级与降级策略)

### 发布、升级与回退规划

首期回退信号包括同一 Pod UID 上外部注解或更新状态注解丢失，以及原地更新长时间无法完成。升级前已排队的补丁仍按原内容执行。完整升级与回退路径待验证。[升级与降级策略](#升级与降级策略) · [测试计划](#测试计划)

### 监控要求

用 Pod UID 和操作编号关联 Pod 标签、Patio `/ready`、Pod `Ready`、P/D Service 的 EndpointSlice、Router 实际成员、`/model_info` 的实时角色及请求 ID。拟观测切换成功率、各阶段耗时、停派后未重新入池的实例数，以及引擎角色与路由池不一致的持续时间。延迟与超时目标按选定部署实测后确定。[切换完成条件](#切换流程)

### 依赖项

联合切换使用 Kubernetes API 和 kubelet 投影请求及服务角色，依赖 Patio、支持切换的 SGLang 和 KV 后端，以及通过 EndpointSlice 发现成员的 `sgl-router`。目标发布组合需解决 Router 重入与缺 Prefill 端口时的角色及端口解析，并用双向流量验证。[版本偏差策略](#版本偏差策略) · [路由支持边界](#路由成员如何更新)

### 可扩展性

首期沿用现有更新路径。联合切换增加 RI 写入、Pod 元数据更新和引擎与 router 调用。调用量、延迟和资源开销待按实际接入模式测量。

### 故障排查

按操作编号与 Pod UID 依次核对 Patio `/ready` 和 Pod `Ready`，再检查旧 EndpointSlice 就绪状态、各入口是否停派、引擎排空和实时角色、新标签、旧 Service 对应 UID 是否撤出，以及目标池是否接流。控制面或实际入口状态无法核实时，保持摘流并先核对活动操作及当前进程。元数据丢失时检查新旧 ControllerRevision 和实际补丁。[切换与恢复](#切换流程) · [元数据更新路径](#为什么外部写入的值能保留下来)

## 实施历史

- 2026-11-17，提交 `provisional` 的 KEP 与首期回归计划。[原始需求][issue-541]
- 2026-11-22，公开稿补充外部自管键与实际摘流条件，并提出最后一个模板注解的逐键删除修复。[元数据评审][review-keys] · [路由评审][review-cheyang]
- 2026-11-25，中文工作稿根据评审与提案作者的回复补充 RI、Patio 和 router 的端到端设计。完整切换的请求载体、写入职责和支持组合仍待确认。[联合设计评审][review-co-design] · [提案范围确认][scope-reply]
- 2026 年 11 月 25 日双周会后，提案改用 EndpointSlice 发现作为首轮联调场景，并更新接流就绪、发布顺序和组件职责。

## 缺点

- 完整切换需要多个异步组件协同。切换期间目标实例暂时离开服务池，Router 失联或引擎重建失败时可能延长这一窗口。
- RBG、Patio、SGLang 和 router 可以独立升级，各支持组合需要单独验证版本和成员协议。
- RI 持续传播、操作持久化和重启恢复需要新增行为。权限、控制面交接和对既有工作负载的影响按最终选定的接口验收。

## 备选方案

### 请求如何送达，谁写回 RI

首轮以 RI 请求注解承载操作编号、目标角色、RI UID 和目标 Pod UID。RI 控制器向匹配 Pod 投影，Patio 从 Downward API 卷读取。执行进度绑定当前引擎进程。Patio 的就绪探针控制实例能否接受新请求，标签表示获准发布的角色。直接 HTTP/RPC 发起作为后续备选。[组件职责](#切换执行器的部署位置)

| RI 写入分工 | 取舍与恢复方式 |
| --- | --- |
| **优先验证 Patio 限权写自身 RI** | Patio 核对操作和进程后条件更新约定结果键，重启后重读同一 RI 接续。验证单实例身份、跨 RI 禁写、同对象键级限制、过期或新 UID 写回拒绝及并发冲突。原生 RBAC 的 `resourceNames` 可限制对象名，键级限制须由准入校验或等效机制解决。[Kubernetes RBAC][rbac-resource-names] · [Patio 主干回执提案][patio-lifecycle] |
| 控制面核验后代写 RI | Patio 通过认证通道报告引擎结果。控制面持久记录报告，校验活动操作、UID 和引擎进程后写 RI。Patio 重启后查询已接受的进度，或用同一操作编号补报。[RBG 控制面的 RI 权限][ri-rbac] |

两案均由 RI 控制器把获准的新角色投影到匹配的 Pod。若引擎已到目标角色、RI 仍记录原发布值，应维持不就绪，核对当前操作和同一引擎进程，再补写结果。先验证现有 metadata 的授权、条件更新及恢复能力，按验证结果确定是否需要独立接口或类型化字段。[切换与恢复](#切换流程)

### 首版 router 与接入协议

优先联调 `sgl-router` 的 EndpointSlice 发现。采用 P/D 两个 Service，分别按 Pod 服务角色标签筛选成员。Router 通过配置匹配 EndpointSlice 标签，并以就绪端点维护成员。前置条件、成员撤回和重新入池协议见「切换流程」。固定地址配置可作为现有拓扑的对照。[部署指南][sgl-rbg-guide] · [切换流程](#切换流程) · [固定地址示例][pd-standalone]

进入 `implementable` 前，明确首个支持的 Router 发布组合，并验证成员重入和缺 Prefill bootstrap port 的重新探测。继续评估 Router 读取引擎实时角色与有效端口的上游方案，或证明替代流程可以在两个方向正确入池。[路由评审][review-cheyang] · [发现评审][review-discovery]

### 由 RI 控制器维护专用 readinessGate

如果 RBG 需要独立强制摘流，或多 Pod RI 需要把目标 Pod 的接流资格与各容器的 `ContainersReady` 分开，可在参与切换的 Pod 模板预置专用 `spec.readinessGates`，由 RI 控制器独占更新对应 Pod condition。控制器必须定义初始放行、重启恢复和外部状态报告失效时的处理。Pod `Ready` 仍由 kubelet 计算，切换仍须验证 Router 实际停派和排空。[Kubernetes Pod readiness][k8s-readiness-gate] · [RBG Pod status 权限][rbg-pod-status] · [RBG RI 阶段判定][ri-phase-readiness]

### 首期是否纳入注解修复

两案都可独立交付 RBG 元数据回归与无 GPU 的 v1alpha2 示例，沿用现有 API 和 CRD。建议同时交付逐键删除修复，使元数据契约覆盖删除最后一个模板注解的场景。若修复单独跟进，首期文档须写明整表删除的例外，对应的修复和回归另行交付。[元数据缺陷与拟议修复](#为什么外部写入的值能保留下来) · [测试计划](#测试计划)

### 执行器落点与跨仓分工

- **Patio sidecar。** 首轮拟由同 Pod 的 Patio 从卷读取请求、核验停派及排空、执行引擎切换，并按选定的授权方案写回或报告结果，支持重启后恢复。
- **平台侧外部执行器。** 若平台已有实际流量与成员观测，并能访问目标引擎，可集中管理切换。须验证认证和引擎访问、摘流与排空判据、成员确认和重启恢复。[原始需求][issue-541]

两案都由 RI 控制器向匹配 Pod 投影，RI 写入分工按前述方案单独选择。另有三种对照。RBG 直接调用引擎会把引擎协议和恢复逻辑耦合到控制器。重建 Pod 可作为替换路径，代价是重新加载权重和分配 KV 池。固定角色适合保留基础容量，需要动态调配时仍须支持同一已加载实例换角色。[联合设计评审][review-co-design] · [固定地址示例][pd-standalone]

### 标签键与启用入口

RBG 约定固定键可减少部署配置，已依赖其他键的选择器需要迁移。允许工作负载作者指定一个键可沿用已有选择器，前提是 RI 控制器、Patio 和依赖标签的 router 共用经过校验的键。两案都可独立选择按角色显式启用。启用入口可评估现有配置或新增字段，升级时须验证未启用对象的模板、revision 和 Pod UID 保持一致。[原始需求][issue-541] · [契约](#契约)

### 首个实测部署与后续支持边界

首套联合实测按选定的 router、版本和接入方式安排，以同一 Pod UID 的 Prefill → Decode → Prefill 及可追溯请求作为验收。可用假引擎提前验证路由协议。SGLang `v0.5.23` 的 `prepare_only` 可评估为辅助预检，使用与当前角色不同的目标并带上正式切换的参数。同角色请求可能在空闲检查之前返回，停派、在途请求和 KV 排空须独立确认。另需验证同一 Pod UID 内的引擎进程身份。若纳入多 Pod RI，须明确每个成员的 UID 绑定、撤回、发布及整组完成条件。[端到端测试](#端到端测试) · [引擎预检与空闲检查][engine-switch]

## 所需基础设施

- **首期 RBG。** 用现有补丁级测试和 envtest 固定元数据契约，若纳入注解修复则一并验证。交付无 GPU 的 v1alpha2 示例。里程碑由维护者确认。
- **后续联合验证。** 完整双向验收需要带 kubelet 的集群、选定版本的 router、具备切换能力的 SGLang 与 KV 后端，以及 GPU 和可追溯的实际推理流量。可用假引擎提前验证标签投影和路由成员变化。[测试计划](#测试计划)

[rbg-release]: https://github.com/sgl-project/rbg/releases/tag/v0.9.0-alpha.5
[sglang-release]: https://github.com/sgl-project/sglang/releases/tag/v0.5.23
[issue-541]: https://github.com/sgl-project/rbg/issues/541
[sglang-pr]: https://github.com/sgl-project/sglang/pull/28403
[instance-scale]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/sync/instance_scale.go
[pod-inplace-defaults]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/inplace/pod/inplaceupdate/inplace_update_defaults.go
[engine-runtime-example]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/examples/basic/engine-runtime/engine-runtime-profile.yaml
[instance-core]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/core/instance_core.go
[instance-utils]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/utils/instance_utils.go
[pod-inplace]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/inplace/pod/inplaceupdate/inplace_update.go
[pd-standalone]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/examples/inference/pd-disagg-standalone.yaml
[review-cheyang]: https://github.com/sgl-project/rbg/pull/596#pullrequestreview-5950426443
[review-discovery]: https://github.com/sgl-project/rbg/pull/596#discussion_r4608875131
[review-drain]: https://github.com/sgl-project/rbg/pull/596#discussion_r4599348128
[review-keys]: https://github.com/sgl-project/rbg/pull/596#discussion_r4599348121
[stateful-scale]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstanceset/statefulmode/stateful_instance_set_control.go#L493-L525
[review-co-design]: https://github.com/sgl-project/rbg/pull/596#issuecomment-7100569013
[scope-reply]: https://github.com/sgl-project/rbg/pull/596#issuecomment-7138032847
[ris-labels]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstanceset_reconciler.go#L344-L353
[ri-labels]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstanceset/statefulmode/stateful_instance_set_utils.go#L146-L170
[profile-doc]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/doc/features/engine-runtime.md#profile-mutability
[profile-containers]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/api/workloads/v1alpha2/clusterengineruntimeprofile_types.go#L30-L37
[engine-switch]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/disaggregation/role_switch.py#L43-L146
[engine-switch-http]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py#L1635-L1649
[engine-health]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py#L721-L785
[engine-live]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py#L803-L887
[sgl-router-discovery]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/workers/manager.rs#L526-L566
[sgl-rbg-guide]: https://github.com/sgl-project/sglang/blob/v0.5.23/docs/docs/references/multi_node_deployment/rbg_pd/deepseekv32_pd.mdx?plain=1#L485-L515
[ri-rbac]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/config/rbac/role.yaml#L161-L179
[ri-watch]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/internal/controller/workloads/roleinstance_controller.go#L67-L72
[ri-revision]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/revision/instance_revision.go#L147-L164
[rbac-resource-names]: https://v1-34.docs.kubernetes.io/docs/reference/access-authn-authz/rbac/#referring-to-resources
[patio-lifecycle]: https://github.com/rolebasedgroup/inference-engine-runtime/blob/main/proposals/0014-event-handling-and-callback-mechanism/README.zh-CN.md#L261-L270
[patio-health-route]: https://github.com/rolebasedgroup/inference-engine-runtime/blob/main/src/patio/api/server_router.py#L29-L33
[rbg-pod-status]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/internal/controller/workloads/rolebasedgroup_controller.go#L149-L150
[rbg-topology-service]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/svc_reconciler.go#L103-L121
[ri-phase-readiness]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/instance_reconciler.go#L430-L455
[ri-readiness-lifecycle]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/instance_status.go#L620-L640
[sgl-slice-classify]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/discovery/k8s.rs#L23-L49
[sgl-slice-ready]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/discovery/k8s.rs#L90-L173
[sgl-slice-union]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/discovery/k8s.rs#L209-L264
[sgl-port-retry]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/workers/manager.rs#L247-L267
[router-live-role-issue]: https://github.com/sgl-project/sglang/issues/53570
[router-live-role-fix]: https://github.com/sgl-project/sglang/pull/54097
[k8s-slice-ready]: https://v1-34.docs.kubernetes.io/docs/concepts/services-networking/endpoint-slices/#ready
[k8s-readiness-probe]: https://v1-34.docs.kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#define-readiness-probes
[k8s-readiness-maintenance]: https://v1-34.docs.kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#when-should-you-use-a-readiness-probe
[k8s-readiness-gate]: https://v1-34.docs.kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-readiness-gate
[downward-volume]: https://v1-34.docs.kubernetes.io/docs/tasks/inject-data-application/downward-api-volume-expose-pod-information/#store-pod-fields
