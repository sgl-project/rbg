# Qwen4-35B-A3B-FP8 Inference on NVIDIA GPUs

English | [简体中文](README-zh_CN.md)

This directory deploys `Qwen/Qwen4-35B-A3B-FP8` with SGLang in two shapes:

- [agg.yaml](agg.yaml): one aggregated Pod (TP2) that handles both prefill and decode. Start here for a single node with 2 GPUs.
- [disagg.yaml](disagg.yaml): prefill and decode on separate Pods with an open-source [sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router) in front.

Both use the `lmsysorg/sglang:qwen4` image, whose transformers/SGLang stack ships day-0 Qwen4 support. Older SGLang images fail to parse `model_type: qwen4_moe`.

| Manifest | Role | Pattern | Scale | Parallelism |
| --- | --- | --- | --- | --- |
| `agg.yaml` | `inference` | `standalonePattern` | 1 Pod, 2x GPU | TP2 |
| `disagg.yaml` | `prefill` | `standalonePattern` | 1 Pod, 2x GPU | TP2 |
| `disagg.yaml` | `decode` | `standalonePattern` | 1 Pod, 2x GPU | TP2 |
| `disagg.yaml` | `router` | `standalonePattern` | 1 Pod, no GPU | `lmsysorg/sgl-router:v0.1.0`, port `8000` |

## Topology

- `agg.yaml`: one Pod with 2 GPUs runs `python3 -m sglang.launch_server` with `--tp-size 2`. The server listens on the Pod IP at port `8000`, so probe the Pod IP or the role Service, not `localhost` from inside another container.
- `disagg.yaml`: prefill and decode are two Standalone roles, each with 2 GPUs. The KV cache moves over RDMA with Mooncake (`--disaggregation-transfer-backend mooncake`); both engines advertise their Pod IP through `MOONCAKE_LOCAL_HOSTNAME` and set `MOONCAKE_PROTOCOL=rdma`.
- `router`: starts after Prefill and Decode are ready (`dependencies: ["prefill", "decode"]`). It lists both backends with `--worker-urls` and reads each worker's `/server_info` to tell the prefill and decode roles apart and to find the prefill bootstrap port (`8998`). `--stale-request-timeout-secs 3600` keeps long reasoning streams from being cut at the 600 s default.

Common engine flags: `--context-length 32768`, `--mem-fraction-static 0.85`, `--reasoning-parser auto` (auto-detects the Qwen4 parser), `--tool-call-parser qwen`, `--enable-metrics`, and `HF_HUB_OFFLINE=1` so no Hugging Face download is attempted.

## Prerequisites

- RBG with `workloads.x-k8s.io/v1alpha2` installed.
- One node with at least 2 free GPUs for `agg.yaml` (4 for `disagg.yaml`: 2 per side). The FP8 weights are about 57 GB, so 72 GB-class GPUs fit them on a single card; TP2 leaves most of the memory budget for the KV cache. If you must run TP1, lower `--mem-fraction-static` or set `--max-total-tokens` explicitly, because weights alone consume most of the static budget.
- Model weights in PVC `model-pvc` at `Qwen/Qwen4-35B-A3B-FP8/main` (mounted read-only at `/models`), readable from the target nodes, for example:

  ```bash
  huggingface-cli download Qwen/Qwen4-35B-A3B-FP8 --local-dir /path/to/pvc/Qwen/Qwen4-35B-A3B-FP8/main
  ```

- `lmsysorg/sglang:qwen4` and `lmsysorg/sgl-router:v0.1.0` must be pullable from the cluster. If the cluster cannot reach Docker Hub, mirror both to a private registry and update the image references.
- The `dshm` volume reserves 16 Gi of shared memory for NCCL.

## Deploy and Access

```bash
NAMESPACE=qwen
kubectl create namespace "$NAMESPACE"
kubectl apply -n "$NAMESPACE" -f agg.yaml     # or disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=qwen4-35b-a3b-fp8 -o wide
```

After all Pods are Ready:

```bash
kubectl port-forward -n "$NAMESPACE" pod/qwen4-35b-a3b-fp8-inference-0 8000:8000   # aggregated
kubectl port-forward -n "$NAMESPACE" pod/qwen4-35b-a3b-fp8-router-0 8000:8000     # disaggregated
curl http://127.0.0.1:8000/v1/models
curl http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model": "qwen4-35b-a3b-fp8", "messages": [{"role": "user", "content": "Hello"}], "max_tokens": 256}'
```

## Notes

- Qwen4 is a reasoning model: the answer arrives in `content` after a `reasoning_content` phase, and reasoning tokens count against `max_tokens`. A `max_tokens` of 64 can be consumed by reasoning alone and return an empty `content` with `finish_reason: length`; budget at least a few hundred tokens.
- The router in `disagg.yaml` lists backend addresses explicitly. Update `--worker-urls` when changing the RBG name, role names or replica counts, or switch to `--service-discovery` with `--prefill-selector` / `--decode-selector` (the router then needs a ServiceAccount that can `get`/`list`/`watch` `endpointslices`).
- `--no-tokenizer` keeps the router a plain PD dispatcher. To use the `cache_aware` policy, drop it and pass `--tokenizer-path Qwen/Qwen4-35B-A3B-FP8` (downloaded from Hugging Face) or a local `tokenizer.json`.
- The minimum PD topology here (1+1 Pods) validates the disaggregated path. For throughput benchmarks, scale `replicas` of `prefill` or `decode` — and add the new Pod addresses to the router's `--worker-urls` — so decode is no longer a single instance.
