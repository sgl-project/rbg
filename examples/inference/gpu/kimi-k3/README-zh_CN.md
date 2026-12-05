# Kimi-K3 B300 PD 分离推理部署示例

[English](README.md) | 简体中文

[disagg.yaml](disagg.yaml) 使用 SGLang 在 NVIDIA B300 上部署 `moonshotai/Kimi-K3`：Prefill 为两节点流水线并行，Decode 为单节点，前面是开源的 [sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router)。
引擎参数参考 [SGLang Kimi-K3 cookbook](https://docs.sglang.io/cookbook/autoregressive/Moonshotai/Kimi-K3) 中 Blackwell 的配置。

| 角色 | 部署方式 | 规模 | 并行配置 |
| --- | --- | --- | --- |
| `prefill` | `leaderWorkerPattern`（size 2） | 2 个 Pod，16 张 B300 | PP4 x TP4 |
| `decode` | `standalonePattern` | 1 个 Pod，8 张 B300 | TP8 + DCP8 |
| `router` | `standalonePattern` | 1 个 Pod，不申请 GPU | `lmsysorg/sgl-router:v0.1.0`，端口 `8000` |

## 拓扑

- `prefill`：一个实例跨两个 8 卡节点（leader + worker），16 张卡组成 4 级流水线，每级 TP4，长 prompt 分摊到各级，不受单节点限制。Pod 之间通过 `RBG_LWP_LEADER_ADDRESS`、`RBG_LWP_GROUP_SIZE`、`RBG_LWP_WORKER_INDEX` 组网。Prefill 使用 16k chunk 和 16k 最大 prefill batch。只有 leader 提供 HTTP 和 PD bootstrap 端口，`sharedServiceSelection: LeaderOnly` 让 worker 不进入角色 Service。
- `decode`：单个 8 卡节点，TP8 + decode context parallel DCP8（cookbook 中 B300 的布局），最多 72 个运行中请求，另预留 16 个 slot 接收 KV 传输。
- `router`：依赖 Prefill 和 Decode 就绪后启动。通过 `--worker-urls` 列出 prefill leader 和 decode Pod，并读取各 worker 的 `/server_info` 区分角色、获取 prefill 的 bootstrap 端口（`8998`）。`--stale-request-timeout-secs 3600` 避免长推理流在默认 600 秒时被截断。

Prefill 与 Decode 之间通过 Mooncake 走 RDMA 传输 KV Cache。两侧都使用 `--kv-cache-dtype fp8_e4m3`，PD 分离时两侧数据类型必须一致。Attention 和 MoE backend 不显式指定，按 cookbook 建议由 SGLang 在 Blackwell 上自动选择。

`--mamba-full-memory-ratio`（prefill 1.72，decode 1.24）决定线性注意力状态池与全注意力 KV 池之间的显存分配，请按实际平均请求长度用 cookbook 中的显存计算器调整。

## 使用前准备

- 安装支持 `workloads.x-k8s.io/v1alpha2` 的 RBG。
- 三个 B300 节点（每个 8 卡），已部署 NVIDIA device plugin 和 RDMA device plugin。将 `rdma/hca` 替换为集群 RDMA 插件实际提供的资源名（如 `rdma/hca_shared_devices_all`）。部分集群还需要设置 `runtimeClassName: nvidia`。部分网络还需要 `NCCL_IB_HCA`、partition key 等 NCCL / Mooncake IB 配置，加到 `sglang-base` 的 env 中即可。
- 在 PVC `model-pvc` 中准备模型目录 `Kimi-K3/`（挂载到 `/models`），三个节点都需能读取，例如：

  ```bash
  huggingface-cli download moonshotai/Kimi-K3 --local-dir /path/to/pvc/Kimi-K3
  ```

- Mooncake 会自动识别 InfiniBand HCA。如果选错设备或 KV 传输连不上，在两个引擎中取消 `--disaggregation-ib-device` 的注释并填写实际网卡。
- `lmsysorg/sglang:latest` 是 cookbook 中 NVIDIA 使用的镜像，生产环境请固定 tag 或 digest。

## 部署与访问

```bash
NAMESPACE=kimi
kubectl create namespace "$NAMESPACE"
kubectl apply -n "$NAMESPACE" -f disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=kimi-k3-pd -o wide
```

所有 Pod Ready 后：

```bash
kubectl port-forward -n "$NAMESPACE" pod/kimi-k3-pd-router-0 8000:8000
curl http://127.0.0.1:8000/v1/models
curl http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model": "moonshotai/Kimi-K3", "messages": [{"role": "user", "content": "Hello"}], "max_tokens": 64, "temperature": 1.0, "top_p": 0.95}'
```

## 说明

- Router 显式列出了后端地址。修改 RBG 名称、角色名称或副本数时需同步更新 `--worker-urls`；也可以改用 `--service-discovery` 加 `--prefill-selector` / `--decode-selector`（此时 router 需要一个有 `endpointslices` `get`/`list`/`watch` 权限的 ServiceAccount）。
- `--no-tokenizer` 让 router 只做 PD 分发，与 cookbook 一致。如需 `cache_aware` 策略，去掉该参数并传 `--tokenizer-path moonshotai/Kimi-K3`（从 Hugging Face 下载）或本地 `tokenizer.json`。
- Prefill 任一 Pod 重启会重建整个两 Pod 实例（`RecreateRoleInstanceOnPodRestart`），因为流水线并行组无法让单个新 rank 重新加入。
- 扩容时调大 `prefill` 或 `decode` 的 `replicas`；使用显式地址时，需同时把新 leader 地址加到 router 参数中。
