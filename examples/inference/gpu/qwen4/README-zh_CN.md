# Qwen4-35B-A3B-FP8 NVIDIA GPU 推理部署示例

[English](README.md) | 简体中文

本目录使用 SGLang 部署 `Qwen/Qwen4-35B-A3B-FP8`，提供两种形态：

- [agg.yaml](agg.yaml)：单 Pod 聚合部署（TP2），prefill 和 decode 由同一进程完成。单节点 2 卡即可运行，建议从此入手。
- [disagg.yaml](disagg.yaml)：prefill 与 decode 分离部署，前置开源 [sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router)。

两者均使用 `lmsysorg/sglang:qwen4` 镜像，其中的 transformers/SGLang 提供 Qwen4 首日支持。较旧的 SGLang 镜像无法解析 `model_type: qwen4_moe`。

| 清单 | 角色 | 部署方式 | 规模 | 并行配置 |
| --- | --- | --- | --- | --- |
| `agg.yaml` | `engine`（单角色） | `standalonePattern` | 1 个 Pod，2 张 GPU | TP2 |
| `disagg.yaml` | `prefill` | `standalonePattern` | 1 个 Pod，2 张 GPU | TP2 |
| `disagg.yaml` | `decode` | `standalonePattern` | 1 个 Pod，2 张 GPU | TP2 |
| `disagg.yaml` | `router` | `standalonePattern` | 1 个 Pod，不申请 GPU | `lmsysorg/sgl-router:v0.1.0`，端口 `8000` |

## 拓扑

- `agg.yaml`：单 Pod 2 卡运行 `python3 -m sglang.launch_server --tp-size 2`。服务监听 Pod IP 的 `8000` 端口，因此探测请用 Pod IP 或角色 Service，而不是从其他容器内访问 `localhost`。
- `disagg.yaml`：prefill 与 decode 为两个 Standalone 角色，各占 2 卡。KV Cache 通过 Mooncake 走 RDMA 传输（`--disaggregation-transfer-backend mooncake`）；两侧引擎通过 `MOONCAKE_LOCAL_HOSTNAME` 上报 Pod IP，并设置 `MOONCAKE_PROTOCOL=rdma`。
- `router`：依赖 prefill 和 decode 就绪后启动（`dependencies: ["prefill", "decode"]`）。通过 `--worker-urls` 列出两侧后端，并读取各 worker 的 `/server_info` 区分 prefill/decode、获取 prefill 的 bootstrap 端口（`8998`）。`--stale-request-timeout-secs 3600` 避免长推理流在默认 600 秒时被截断。

两侧引擎通用参数：`--context-length 32768`、`--mem-fraction-static 0.85`、`--reasoning-parser auto`（自动识别 Qwen4 parser）、`--tool-call-parser qwen`、`--enable-metrics`，并设置 `HF_HUB_OFFLINE=1` 禁止运行时从 Hugging Face 下载。

## 使用前准备

- 安装支持 `workloads.x-k8s.io/v1alpha2` 的 RBG。
- `agg.yaml` 至少 1 个节点有 2 张空闲 GPU（`disagg.yaml` 需要 4 张：每侧 2 张）。FP8 权重约 57 GB，72 GB 级显卡单卡即可容纳；TP2 会把大部分显存预算留给 KV cache。如必须 TP1，请降低 `--mem-fraction-static` 或显式设置 `--max-total-tokens`，否则权重就会耗尽静态显存预算。
- 在 PVC `model-pvc` 中准备模型目录 `Qwen/Qwen4-35B-A3B-FP8/main`（只读挂载到 `/models`），目标节点均可读取，例如：

  ```bash
  huggingface-cli download Qwen/Qwen4-35B-A3B-FP8 --local-dir /path/to/pvc/Qwen/Qwen4-35B-A3B-FP8/main
  ```

- 集群需能拉取 `lmsysorg/sglang:qwen4` 与 `lmsysorg/sgl-router:v0.1.0`。若集群无法访问 Docker Hub，请将两个镜像 mirror 到私有仓库并更新 image 引用。
- `dshm` 卷为 NCCL 预留 16 Gi 共享内存。

## 部署与访问

```bash
NAMESPACE=qwen
kubectl create namespace "$NAMESPACE"
kubectl apply -n "$NAMESPACE" -f agg.yaml     # 或 disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=qwen4-35b-a3b-fp8 -o wide
```

所有 Pod Ready 后：

```bash
kubectl port-forward -n "$NAMESPACE" pod/qwen4-35b-a3b-fp8-inference-0 8000:8000   # 聚合模式
kubectl port-forward -n "$NAMESPACE" pod/qwen4-35b-a3b-fp8-router-0 8000:8000     # PD 分离模式
curl http://127.0.0.1:8000/v1/models
curl http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model": "qwen4-35b-a3b-fp8", "messages": [{"role": "user", "content": "Hello"}], "max_tokens": 256}'
```

## 说明

- Qwen4 是推理模型：先输出 `reasoning_content` 再给出 `content`，且 reasoning token 计入 `max_tokens`。`max_tokens=64` 可能被 reasoning 全部耗尽，返回空 `content` 和 `finish_reason: length`；建议至少留几百 token。
- `disagg.yaml` 的 router 显式列出了后端地址。修改 RBG 名称、角色名称或副本数时需同步更新 `--worker-urls`；也可以改用 `--service-discovery` 加 `--prefill-selector` / `--decode-selector`（此时 router 需要一个有 `endpointslices` `get`/`list`/`watch` 权限的 ServiceAccount）。
- `--no-tokenizer` 让 router 只做 PD 分发。如需 `cache_aware` 策略，去掉该参数并传 `--tokenizer-path Qwen/Qwen4-35B-A3B-FP8`（从 Hugging Face 下载）或本地 `tokenizer.json`。
- 当前 PD 是最小拓扑（1+1 Pod），主要用于验证分离链路。做吞吐基准测试时请扩容 `prefill` 或 `decode` 的 `replicas`（并把新 Pod 地址加进 router 的 `--worker-urls`），避免 decode 成为单实例瓶颈。
