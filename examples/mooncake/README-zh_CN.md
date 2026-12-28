# 使用 RBG 部署 Mooncake Store

[English](README.md) | 简体中文

本示例在一个 `RoleBasedGroup` 中部署 1 个 Mooncake Master 和 3 个 Mooncake Store 副本，演示如何给 Store 注入一个运行时 sidecar，并让它在实例就绪后验证存储段、在实例更新或缩容前排空。Store 使用 TCP，每个副本配置 `2gb` 的全局存储段，不需要 GPU 或 RDMA 设备。本示例不部署推理服务。

## 前置条件

- 集群已[安装 RBG](../../doc/install.md)，且控制器和 CRD 支持 `workloads.x-k8s.io/v1alpha2`、`engineRuntimes[].targetContainers` 和 [KEP-527](../../keps/527-roleinstance-lifecycle/README.zh-CN.md) 定义的角色级生命周期钩子。仅支持 `v1alpha2` 不够：本仓库当前的基础 CRD 尚未包含 `spec.roles[].lifecycle`。
- 当前 `kubectl` 上下文指向目标集群，且你有权限创建本示例的命名空间资源和集群级 `ClusterEngineRuntimeProfile`。
- 集群能拉取 `kvcacheai/mooncake:0.3.14` 和 [运行时配置](03-runtime-profile.yaml)中的 `mooncake-runtime` 镜像。如果需要切换仓库，请在部署前替换为集群可拉取的兼容镜像。

部署前可检查集群中的 CRD 是否声明了该字段。如果找不到字段，需要先换用实现了该功能的控制器和配套 CRD。

```bash
kubectl explain rolebasedgroup.spec.roles.lifecycle --api-version=workloads.x-k8s.io/v1alpha2
```

## 清单说明

| 文件 | 用途 |
| --- | --- |
| [01-rbac.yaml](01-rbac.yaml) | 创建 `mooncake-runtime` ServiceAccount，授予其在同一命名空间内读取和修补 RoleInstance 的权限。 |
| [02-events.yaml](02-events.yaml) | 配置运行时回调：启动时等待 Master 就绪，收到生命周期信号后检查存储段或排空 Store。 |
| [03-runtime-profile.yaml](03-runtime-profile.yaml) | 创建集群级运行时配置，定义 `mooncake-runtime` sidecar 并挂载事件配置。 |
| [04-mooncake-service.yaml](04-mooncake-service.yaml) | 部署 Master 和 Store。Store 等待 Master 就绪后启动，且只有 Store Pod 注入运行时 sidecar。 |

## ClusterEngineRuntimeProfile 注入了什么

`ClusterEngineRuntimeProfile` 是一份可复用的 Pod 配置，不会自行运行容器。[运行时清单](03-runtime-profile.yaml)定义了 `mooncake-runtime-v0-1-0`，其中包含 `mooncake-runtime` sidecar 和事件配置卷。[RBG 清单](04-mooncake-service.yaml)只有 `mooncake-store` 通过 `engineRuntimes` 引用它，因而每个 Store Pod 有 `mooncake` 和 `mooncake-runtime` 两个容器，Master 不注入。Store 主容器仍然运行 `mooncake_store_service`；sidecar 由 [mooncake-runtime 项目](https://github.com/rolebasedgroup/mooncake-runtime)提供，该项目实现了 `store_drain`（排空）和 `segment_verify_ready`（存储段验证）等回调。

- **回调配置**：profile 将 Store 所在命名空间的 `mooncake-runtime-events` ConfigMap 只读挂载到 sidecar 的 `/etc/mooncake`，回调通过 `/etc/mooncake/events.yaml` 配置。profile 是集群级资源，ConfigMap 不是。
- **实例标识**：Downward API 将 Pod IP 注入 `POD_IP`，并将 Pod 上的 RoleInstance 名称标签注入 `LIFECYCLE_RI_NAME`，使 sidecar 能定位本 Pod 所属的 RoleInstance。Store Pod 使用 [RBAC 清单](01-rbac.yaml)中的 `mooncake-runtime` ServiceAccount，由它读取 RoleInstance 并清除处理完的信号标签。
- **Master 地址**：Store 的 `engineRuntimes` 把 `component` 指向 `mooncake-store`，注入后再通过 `targetContainers[].extraPatches` 向 `mooncake-runtime` 的 `/env/-` 追加 `MOONCAKE_MASTER_ADMIN_URL=http://s-mooncake-service-mooncake-master:9003`。地址由 RBG 提供，不必写进集群级 profile，也不会改写 Store 主容器的 RPC 和元数据地址。

详见 [Engine Runtime 文档](../../doc/features/engine-runtime.md)。

## Store 生命周期如何工作

Master 和 Store 的启动顺序由 `dependencies: [mooncake-master]` 控制。`master_wait_ready` 是 sidecar 自己的启动回调，不是 RBG 的生命周期钩子。`lifecycle` 中的钩子作用于整个 Store RoleInstance，也不是容器的 `postStart` 或 `preStop`。

| 钩子 | 何时触发 | RoleInstance 信号与回调 | 控制器是否等待 |
| --- | --- | --- | --- |
| `postReady` | 实例创建、更新或恢复完成并达到工作负载 Ready 后 | `mooncake.runtime/segment=verify` → `segment_verify_ready`，检查 Store 的存储段 | 不等待。Pod Ready 不代表验证已经完成。 |
| `preUpdate` | 滚动更新要替换该实例的 Pod 前 | `mooncake.runtime/store=drain` → `store_drain`，排空旧 Store | 等待排空信号解除，再替换 Pod。 |
| `preDelete` | 缩容要删除该实例前 | `mooncake.runtime/store=drain` → `store_drain`，排空待删除的 Store | 等待排空信号解除，再删除 Pod。 |

控制器在 RoleInstance 上设置 `signalLabels`，sidecar 按 [事件清单](02-events.yaml)执行对应的 Mooncake 回调，执行成功后从 RoleInstance 清除信号。控制器不调用 Mooncake Admin API，也不读取回调结果；对 `preUpdate` 和 `preDelete`，只要信号仍然匹配，控制器就继续等待。因此排空卡住时，应先查看 sidecar 日志和对应 RoleInstance 的标签，而不是先删 Pod 或手工清除标签。

Store 的滚动策略是 `RecreatePod`，`maxUnavailable: 1`、`maxSurge: 0`。正常更新时，可以按这个顺序排查单个 Store：旧 Pod 排空 → 控制器替换 Pod → 新 Pod 就绪 → sidecar 异步验证存储段。

## 部署

在仓库根目录执行以下命令。示例使用新建的 `mooncake-demo` 命名空间；运行时配置是集群级资源，单独应用。

```bash
kubectl create namespace mooncake-demo
kubectl -n mooncake-demo apply -f examples/mooncake/01-rbac.yaml -f examples/mooncake/02-events.yaml
kubectl apply -f examples/mooncake/03-runtime-profile.yaml
kubectl -n mooncake-demo apply -f examples/mooncake/04-mooncake-service.yaml
```

## 验证

```bash
kubectl -n mooncake-demo get rolebasedgroup mooncake-service
kubectl -n mooncake-demo get roleinstances,pods -l rbg.workloads.x-k8s.io/group-name=mooncake-service
kubectl -n mooncake-demo get service s-mooncake-service-mooncake-master
```

预期 1 个 Master Pod 的 `READY` 列为 `1/1`，3 个 Store Pod 的 `READY` 列均为 `2/2`。就绪探针只检查端口是否可用；要确认 Store 已注册，请检查 Master 日志中的存储池容量和 Store sidecar 的存储段检查结果：

```bash
kubectl -n mooncake-demo logs -l rbg.workloads.x-k8s.io/role-name=mooncake-master -c mooncake --tail=50
kubectl -n mooncake-demo logs -l rbg.workloads.x-k8s.io/role-name=mooncake-store -c mooncake-runtime --tail=50
```

同一命名空间内的客户端使用以下 Master 服务地址：

| 用途 | 地址 |
| --- | --- |
| RPC | `s-mooncake-service-mooncake-master:50051` |
| HTTP 元数据 | `http://s-mooncake-service-mooncake-master:8080/metadata` |
| Admin（运行时 sidecar 使用） | `http://s-mooncake-service-mooncake-master:9003` |

### 观察生命周期信号

在另一个终端监听 Store 的 RoleInstance 标签：

```bash
kubectl -n mooncake-demo get roleinstances --watch \
  -l rbg.workloads.x-k8s.io/group-name=mooncake-service,rbg.workloads.x-k8s.io/role-name=mooncake-store \
  -L mooncake.runtime/store,mooncake.runtime/segment
```

在专用的示例环境中，使用 `kubectl -n mooncake-demo edit rolebasedgroup mooncake-service` 修改 `mooncake-store` 的 `standalonePattern.template.metadata.annotations`（例如添加 `example.rbg/rollout-check: "1"`），即可触发 Pod 重建式滚动更新。观察旧 Pod 被替换前的 `drain` 和新 Pod 就绪后的 `verify`；标签可能很快被清除，可结合前面的 sidecar 日志确认。按下一节将 Store 缩容到 `0` 时，可用同一条命令观察 `preDelete` 发出的 `drain`。

## 清理

先运行 `kubectl -n mooncake-demo edit rolebasedgroup mooncake-service`，将 `mooncake-store` 的 `replicas` 改为 `0`。这样 Store 执行 `preDelete` 排空时，Master、事件配置和 RBAC 仍然可用。

```bash
kubectl -n mooncake-demo get roleinstances,pods -l rbg.workloads.x-k8s.io/role-name=mooncake-store
```

确认 Store 的 RoleInstance 和 Pod 全部删除后，再清理其余资源：

```bash
kubectl -n mooncake-demo delete rolebasedgroup mooncake-service
kubectl -n mooncake-demo delete -f examples/mooncake/02-events.yaml -f examples/mooncake/01-rbac.yaml
```

确认集群内没有其他工作负载引用该运行时配置后，执行 `kubectl delete -f examples/mooncake/03-runtime-profile.yaml`。如果 `mooncake-demo` 是本次专用的命名空间，也可执行 `kubectl delete namespace mooncake-demo`。
