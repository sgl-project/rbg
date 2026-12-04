# GLM-5.3 B300 PD 分离推理部署示例

[English](README.md) | 简体中文

[disagg.yaml](disagg.yaml) 使用 SGLang 在 NVIDIA B300 上部署 `RadixArk/GLM-5.3-NVFP4`，Prefill 与 Decode 分别运行在不同节点，前面是开源的 [sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router)。
引擎参数参考 [SGLang GLM-5.3 cookbook](https://docs.sglang.io/cookbook/autoregressive/GLM/GLM-5.3) 中 B300 / NVFP4 / PD 分离的配置。

| 角色 | 部署方式 | 规模 | 并行配置 |
| --- | --- | --- | --- |
| `prefill` | `standalonePattern` | 1 个 Pod，8 张 B300 | PP4 x TP2，层切分 `18,20,20,20` |
| `decode` | `standalonePattern` | 1 个 Pod，8 张 B300 | TP8 + EAGLE MTP（3 步，top-k 1，4 个 draft token） |
| `router` | `standalonePattern` | 1 个 Pod，不申请 GPU | `lmsysorg/sgl-router:v0.1.0`，端口 `8000` |

## 拓扑

- `prefill`：单个 8 卡节点，4 级流水线并行，每级 TP2。`SGLANG_PP_LAYER_PARTITION=18,20,20,20` 对 78 层做不均匀切分，使第一级之后的每一级都从重新计算 top-k 的 DSA 层开始。Prefill 使用 32k chunk、64k 最大 prefill batch 和 breakable prefill CUDA graph，不开启 EAGLE。
- `decode`：单个 8 卡节点，TP8 + EAGLE MTP 3/1/4，最多 128 个运行中请求，另预留 16 个 slot 接收 KV 传输。
- `router`：依赖 Prefill 和 Decode 就绪后启动。通过 `--worker-urls` 列出两个后端，并读取各 worker 的 `/server_info` 区分 prefill / decode 角色、获取 prefill 的 bootstrap 端口（`8998`）。`--stale-request-timeout-secs 3600` 避免长推理流在默认 600 秒时被截断。

Prefill 与 Decode 之间通过 Mooncake 走 RDMA 传输 KV Cache。KV Cache 数据类型自动选择（Blackwell 上 DSA 为 `fp8_e4m3`），无需 `--kv-cache-dtype`。

## 使用前准备

- 安装支持 `workloads.x-k8s.io/v1alpha2` 的 RBG。
- 两个 B300 节点（每个 8 卡），已部署 NVIDIA device plugin 和 RDMA device plugin。将 `rdma/hca` 替换为集群 RDMA 插件实际提供的资源名（如 `rdma/hca_shared_devices_all`）。部分集群还需要设置 `runtimeClassName: nvidia`。
- 在 PVC `model-pvc` 中准备模型目录 `GLM-5.3-NVFP4/`（挂载到 `/models`），例如：

  ```bash
  huggingface-cli download RadixArk/GLM-5.3-NVFP4 --local-dir /path/to/pvc/GLM-5.3-NVFP4
  ```

- Mooncake 会自动识别 InfiniBand HCA。如果选错设备或 KV 传输连不上，在两个引擎中取消 `--disaggregation-ib-device` 的注释并填写实际网卡。
- `lmsysorg/sglang:latest` 是 cookbook 中 B300 使用的镜像，生产环境请固定 tag 或 digest。

## 部署与访问

```bash
NAMESPACE=glm
kubectl create namespace "$NAMESPACE"
kubectl apply -n "$NAMESPACE" -f disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=glm-pd -o wide
```

所有 Pod Ready 后：

```bash
kubectl port-forward -n "$NAMESPACE" pod/glm-pd-router-0 8000:8000
curl http://127.0.0.1:8000/v1/models
curl http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model": "GLM-5.3", "messages": [{"role": "user", "content": "Hello"}], "max_tokens": 64}'
```

## 说明

- Router 显式列出了后端地址。修改 RBG 名称、角色名称或副本数时需同步更新 `--worker-urls`；也可以改用 `--service-discovery` 加 `--prefill-selector` / `--decode-selector`（此时 router 需要一个有 `endpointslices` `get`/`list`/`watch` 权限的 ServiceAccount）。
- `--no-tokenizer` 让 router 只做 PD 分发，与 cookbook 一致。如需 `cache_aware` 策略，去掉该参数并传 `--tokenizer-path RadixArk/GLM-5.3-NVFP4`（从 Hugging Face 下载）或本地 `tokenizer.json`。
- 扩容时调大 `prefill` 或 `decode` 的 `replicas`；使用显式地址时，需同时把新 Pod 地址加到 router 参数中。
