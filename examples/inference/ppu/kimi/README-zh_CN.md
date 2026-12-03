# Kimi-K3 推理部署示例

[English](README.md) | 简体中文

本目录使用 RBG 和 SGLang-for-SAIL 在真武 M890 PPU 上部署 Kimi-K3，默认配置面向 MXFP4-W4A16。

| 示例 | RBG 名称 | 部署规模 | 请求入口 |
| --- | --- | --- | --- |
| [agg.yaml](agg.yaml) | `kimi` | 1 个混部实例，2 节点、16 张 PPU | SGLang Leader，端口 `30000` |
| [disagg.yaml](disagg.yaml) | `kimi-pd` | 1 个 Prefill 实例 + 1 个 Decode 实例，6 节点、48 张 PPU；另有 1 个 Router Pod | SGLang Router，端口 `7000` |

## 并行配置与卡数

每个推理 Pod 申请 8 张 PPU。当每节点可分配 8 张 PPU 时，资源申请量会使这些 Pod 分布到不同节点；清单未配置 Pod 反亲和。`leaderWorkerPattern.size` 包含 Leader Pod。

| 配置 | 每实例节点数 | 总 PPU 数 | TP | EP | DP | PP | FlyTiger 对应章节 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 混部 | 2 | 16 | 16 | 16 | 未设置 | 未设置 | 1.2.2.1，非 PD 短序列 Prefill |
| PD Prefill | 2 | 16 | 16 | 未设置 | 未设置 | 1 | 1.2.4，PD E2E |
| PD Decode | 4 | 32 | 32 | 32 | 4 | 未设置 | 1.2.4，PD E2E |

“未设置”表示官方命令没有显式指定，示例保留固定版本运行时的默认值。特别是 PD Prefill **不沿用**混部配置的 EP16。Decode 的 DP4 是运行时并行参数，不是 4 个 RBG 实例，也不能用 TP32 乘以 DP4 计算卡数。

### 混部部署

`agg.yaml` 采用 FlyTiger 第 1.2.2.1 节的非 PD TP16/EP16 配置。虽然参考章节测试的是 Prefill 性能，但服务本身同时处理输入和 token 生成；它没有开启 `--disaggregation-mode`，不需要 Router，也不加载 DSpark 草稿模型。

TP16/EP16 双机配置保留 `DEEPEP_NUM_MAX_ICN_PEERS=16`，这是 FlyTiger 为避免跨节点 DeepEP dispatch 超时给出的要求。该配置不复制到 PD 角色中。

### PD 分离部署

`disagg.yaml` 对应 FlyTiger 第 1.2.4 节的完整 PD 部署，不是把两个非 PD 性能测试配置直接拼接：

- `prefill`：1 个 Leader + 1 个 Worker，TP16/PP1，`--max-running-requests 96`、`--mem-fraction-static 0.98`、`--chunked-prefill-size 4096`。
- `decode`：1 个 Leader + 3 个 Worker，TP32/EP32/DP4，开启 DP attention 和 DP LM head，`--max-running-requests 128`、`--mem-fraction-static 0.88`。
- 两侧加载同一份 DSpark 草稿模型，并保持 `--speculative-algorithm DSPARK`、`--speculative-draft-attention-backend fa3`、`--speculative-dspark-block-size 7` 一致。
- `--enable-linear-replayssm-spec` **仅在 Decode 侧启用**。DSpark 要求 PP1，不能把 PD Prefill 换成文档中非 PD 的 TP4/PP4 长序列配置，也不能只在一侧启用 DSpark。
- Router 独立部署为一个 Pod，使用官方的 `--pd-disaggregation --mini-lb` 命令连接两侧 Leader 地址。客户端请求发送到 Router，不直接发送到 Prefill 或 Decode。

官方文档没有显式指定 PD 传输后端和 bootstrap 端口，本示例保留运行时默认值，不套用 GLM 示例的设置。`20000` 是分布式初始化端口，不是 bootstrap 端口。Decode 的 `--moe-a2a-backend deepep` 配置的是 MoE 通信，不是 PD 传输后端。

## 环境准备与配置

部署前请确认：

- 已安装支持 `workloads.x-k8s.io/v1alpha2` 的 RBG。混部准备 2 个 M890 节点，PD 分离准备 6 个，每节点提供 8 张可用的 PPU。将清单中的 `example.com/ppu` 占位资源名替换为集群 device plugin 实际提供的资源名。集群包含多种加速卡时，需按环境补充节点选择条件。
- 节点能够拉取固定版本的 FlyTiger SGLang 0.5.17 镜像。Router 使用同一镜像中的 `sglang_router` 模块，与官方运行环境保持一致。
- 部署命名空间中已创建 `model-pvc`，存储支持参与节点同时读写挂载，容器挂载路径为 `/mnt/data`。
- 主模型位于 `/mnt/data/moonshotai-kimi-k3/main`，或已修改 `MODEL_PATH`。PD 分离还需准备匹配的 DSpark 草稿权重，并修改 `DSPARK_PATH`，默认路径为 `/mnt/data/Kimi-K3-DSpark`。官方文档未提供草稿权重下载地址，YAML 不负责下载权重。
- `/mnt/data/validate-cache` 可写。DeepGEMM 缓存按 Pod 名分目录，避免不同角色和 rank 共用一个缓存目录；每个推理 Pod 另挂载 64 GiB 内存型 `/dev/shm`。
- 已确认跨节点通信及设备访问正常。按集群调整 `eth0`、节点容忍和 PD 的 IB 设备列表 `mlx5_bond_0,mlx5_bond_1,mlx5_bond_2,mlx5_bond_3`。PD 清单为每个推理 Pod 申请 `rdma/hca: 1`，这是 Kubernetes device plugin 的资源映射；集群以其他方式提供 RDMA 时需相应修改。网络策略须允许分布式及 PD 通信，包括运行时选择的端口。

CPU、内存配置是示例值，不是 FlyTiger 给出的最低要求：每个推理 Pod 申请 160 CPU、900 GiB 内存，上限为 240 CPU、1200 GiB。Router 申请 8 CPU、32 GiB 内存，上限为 16 CPU、64 GiB。请按实际环境调整。

RBG 编排使用 `RBG_LWP_LEADER_ADDRESS`、`RBG_LWP_GROUP_SIZE`、`RBG_LWP_WORKER_INDEX` 替代固定主机 IP 和 rank。推理角色的共享 Service 仅选择 Leader，HTTP 就绪探针也仅配置在 Leader 上。推理实例使用 `RecreateRoleInstanceOnPodRestart`，Pod 重启可能触发整个实例重建。清单未设置 hostPort 或固定命名空间。

## 部署与访问

在当前目录执行以下命令，使用已存在且包含 `model-pvc` 的命名空间。按需选择一个示例；apply 整个目录会同时部署两种示例，并占用两者所需资源。

部署混部示例：

```bash
export NAMESPACE=your-namespace
kubectl apply -n "$NAMESPACE" -f agg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=kimi -o wide
```

Leader 就绪后转发端口：

```bash
kubectl port-forward -n "$NAMESPACE" pod/kimi-sglang-0-0 30000:30000
```

部署 PD 示例：

```bash
export NAMESPACE=your-namespace
kubectl apply -n "$NAMESPACE" -f disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=kimi-pd -o wide
```

Prefill、Decode 和 Router 就绪后转发 Router 端口：

```bash
kubectl port-forward -n "$NAMESPACE" pod/kimi-pd-router-0 7000:7000
```

在另一个终端查询所选入口的模型列表：

```bash
curl http://127.0.0.1:30000/v1/models
```

PD 部署将端口改为 `7000`，后续推理请求使用返回的模型 ID。这些清单是部署示例，硬件推理及端到端 PD 行为仍需在实际环境中验证。

修改 PD RBG 或角色名称时，需同步修改 Router 中显式配置的 Leader 地址。调整 Prefill 或 Decode 副本数后，也需更新 Router 后端列表，本示例不自动发现新增实例。
