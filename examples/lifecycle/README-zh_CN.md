# 用 RoleInstance 生命周期钩子管理 SGLang Worker

[English](README.md) | 简体中文

一个 `RoleBasedGroup` 部署一个 SGLang Router 和一个运行 Qwen2.5-0.5B-Instruct 的 Engine。更新时，Patio sidecar 先请求 Router 移除旧 Worker，等新 Pod 就绪后再请求注册新 Worker。示例只有一个 Worker，更新期间服务会中断。

## 准备工作

- [安装 RBG](../../doc/install.md)，确保控制器和 CRD 支持 [KEP-527](../../keps/527-roleinstance-lifecycle/README.md)。需要创建命名空间和集群级运行时配置的权限。
- 准备一张 NVIDIA GPU，确保集群可以拉取清单中的镜像并从 Hugging Face 下载模型。
- 部署前，将 [03-runtime-profile.yaml](03-runtime-profile.yaml) 中的 `registry.example.com/patio:a12ef92` 替换为集群能拉取的 [Patio 镜像](https://github.com/rolebasedgroup/inference-engine-runtime/tree/a12ef925f6b34d40eee1df55a005a7de8dd9ddde)，需支持文件信号和 SGLang 回调。可在该版本源码根目录执行以下命令构建并推送，先将 `REGISTRY` 设为你的镜像仓库路径。

```bash
docker build -t "${REGISTRY:?}/patio:a12ef92" .
docker push "${REGISTRY:?}/patio:a12ef92"
```

## 清单与信号流程

| 文件 | 用途 |
| --- | --- |
| [01-rbac.yaml](01-rbac.yaml) | 允许 Engine Pod 的服务账号读取和修补本命名空间的 RoleInstance。 |
| [02-events.yaml](02-events.yaml) | 将信号值映射到 Patio 回调。 |
| [03-runtime-profile.yaml](03-runtime-profile.yaml) | 定义 Patio sidecar，挂载事件配置和 Downward API 标签文件。 |
| [04-rbg.yaml](04-rbg.yaml) | 先启动 Router，仅为 Engine 引用运行时配置并设置钩子。 |

控制器在 RoleInstance 上写入 `patio.workloads.x-k8s.io/router` 标签，并同步到 Pod。Patio 从 `/etc/patio-labels/pod-labels` 读取信号，用 `LIFECYCLE_RI_NAME` 找到对应的 RoleInstance 并核对标签。回调成功后，Patio 通过 Kubernetes API 清除 RoleInstance 上的信号。

| 钩子 | 信号与回调 | 控制器行为 |
| --- | --- | --- |
| `postReady` | `onboard` → `router_onboard` | Engine 就绪后异步注册，Ready 不代表已注册。 |
| `preUpdate` | `offboard` → `router_offboard` | 等待信号清除后才替换旧 Pod。 |
| `preDelete` | `offboard` → `router_offboard` | 缩容时等待信号清除后才删除 Pod。 |

Router 异步处理注册和移除请求。Patio 清除信号时，Worker 列表可能尚未更新。请通过 `/workers` 确认结果。

## 部署与验证

在 RBG 仓库根目录执行。确认集群中没有同名的 `lifecycle-demo-runtime` 配置。

```bash
kubectl explain rolebasedgroup.spec.roles.lifecycle --api-version=workloads.x-k8s.io/v1alpha2
kubectl create namespace lifecycle-demo
kubectl -n lifecycle-demo apply -f examples/lifecycle/01-rbac.yaml -f examples/lifecycle/02-events.yaml
kubectl apply -f examples/lifecycle/03-runtime-profile.yaml
kubectl -n lifecycle-demo apply -f examples/lifecycle/04-rbg.yaml
kubectl -n lifecycle-demo get roleinstances,pods -o wide
```

Router 应为 `1/1`，Engine 为 `2/2`。在另一个终端保持端口转发运行。

```bash
kubectl -n lifecycle-demo port-forward pod/lifecycle-demo-router-0 8000:8000
```

重复查询，直到出现一个地址为 `http://<Engine Pod IP>:30000` 的健康 Worker。然后保持窗口运行，观察信号。

```bash
curl -fsS http://localhost:8000/workers
kubectl -n lifecycle-demo get roleinstances -w -L patio.workloads.x-k8s.io/router
```

### 触发滚动更新

在另一个终端给 Engine 容器添加环境变量，触发 `RecreatePod` 更新。

```bash
kubectl -n lifecycle-demo patch rolebasedgroup lifecycle-demo --type=json -p='[
  {"op":"test","path":"/spec/roles/1/name","value":"engine"},
  {"op":"add","path":"/spec/roles/1/standalonePattern/template/spec/containers/0/env","value":[{"name":"DEMO_REVISION","value":"2"}]}
]'
kubectl -n lifecycle-demo get pods -o wide
curl -fsS http://localhost:8000/workers
```

更新期间重复执行最后两条命令。旧 Worker 下线后列表暂时为空，新 Pod 就绪并完成注册后恢复为一个 Worker。若信号持续不消失，检查 Patio 日志和标签文件。kubelet 刷新文件可能需要几十秒。

```bash
kubectl -n lifecycle-demo logs lifecycle-demo-engine-0 -c patio-runtime --tail=50
kubectl -n lifecycle-demo exec lifecycle-demo-engine-0 -c patio-runtime -- cat /etc/patio-labels/pod-labels
```

## 缩容与清理

等 `/workers` 显示新 Worker 健康后，再将 Engine 缩容至零，保留 Router 和 RBAC 供 `preDelete` 使用。

```bash
kubectl -n lifecycle-demo patch rolebasedgroup lifecycle-demo --type=json -p='[
  {"op":"test","path":"/spec/roles/1/name","value":"engine"},
  {"op":"replace","path":"/spec/roles/1/replicas","value":0}
]'
kubectl -n lifecycle-demo get roleinstances,pods
curl -fsS http://localhost:8000/workers
```

确认只剩 Router 且 Worker 列表为空，再删除示例专用命名空间。仅在没有其他工作负载引用时删除集群级配置。

```bash
kubectl delete namespace lifecycle-demo
kubectl delete -f examples/lifecycle/03-runtime-profile.yaml
```
