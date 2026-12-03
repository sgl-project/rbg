# GLM-5.3 PD Disaggregated Inference on B300

English | [简体中文](README-zh_CN.md)

[disagg.yaml](disagg.yaml) deploys `RadixArk/GLM-5.3-NVFP4` with SGLang on NVIDIA B300 GPUs, with Prefill and Decode on separate nodes and an open-source [sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router) in front.
Engine flags follow the [SGLang GLM-5.3 cookbook](https://docs.sglang.io/cookbook/autoregressive/GLM/GLM-5.3) for B300 / NVFP4 / PD disaggregation.

| Role | Pattern | Scale | Parallelism |
| --- | --- | --- | --- |
| `prefill` | `standalonePattern` | 1 Pod, 8x B300 | PP4 x TP2, layer split `18,20,20,20` |
| `decode` | `standalonePattern` | 1 Pod, 8x B300 | TP8 + EAGLE MTP (3 steps, top-k 1, 4 draft tokens) |
| `router` | `standalonePattern` | 1 Pod, no GPU | `lmsysorg/sgl-router:v0.1.0`, port `8000` |

## Topology

- `prefill`: one 8-GPU node runs pipeline parallelism over 4 stages, each stage with TP2. `SGLANG_PP_LAYER_PARTITION=18,20,20,20` splits the 78 layers unevenly so that every stage after the first starts on a DSA layer that computes fresh top-k indices. Prefill uses 32k chunks, a 64k max prefill batch and breakable prefill CUDA graphs. EAGLE stays off on prefill.
- `decode`: one 8-GPU node with TP8 and EAGLE MTP 3/1/4, up to 128 running requests plus 16 extra pre-allocation slots for incoming KV transfers.
- `router`: starts after Prefill and Decode are ready. It lists both backends with `--worker-urls` and reads each worker's `/server_info` to tell the prefill and decode roles apart and to find the prefill bootstrap port (`8998`). `--stale-request-timeout-secs 3600` keeps long reasoning streams from being cut at the 600 s default.

KV cache moves from Prefill to Decode over RDMA with Mooncake. The KV cache dtype is auto-selected (`fp8_e4m3` for DSA on Blackwell), so no `--kv-cache-dtype` flag is needed.

## Prerequisites

- RBG with `workloads.x-k8s.io/v1alpha2` installed.
- Two B300 nodes (8 GPUs each) with the NVIDIA device plugin and an RDMA device plugin. Replace `rdma/hca` with the resource name your RDMA plugin exposes (for example `rdma/hca_shared_devices_all`). Your runtime may also need `runtimeClassName: nvidia`.
- Model weights in PVC `model-pvc` at `GLM-5.3-NVFP4/` (mounted at `/models`), for example:

  ```bash
  huggingface-cli download RadixArk/GLM-5.3-NVFP4 --local-dir /path/to/pvc/GLM-5.3-NVFP4
  ```

- Mooncake auto-detects the InfiniBand HCAs. If it picks the wrong devices or KV transfer fails to connect, uncomment `--disaggregation-ib-device` in both engines and list your NICs.
- `lmsysorg/sglang:latest` is the image the cookbook uses for B300. Pin a tag or digest for production.

## Deploy and Access

```bash
NAMESPACE=glm
kubectl create namespace "$NAMESPACE"
kubectl apply -n "$NAMESPACE" -f disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=glm-pd -o wide
```

After all Pods are Ready:

```bash
kubectl port-forward -n "$NAMESPACE" pod/glm-pd-router-0 8000:8000
curl http://127.0.0.1:8000/v1/models
curl http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model": "GLM-5.3", "messages": [{"role": "user", "content": "Hello"}], "max_tokens": 64}'
```

## Notes

- The router lists backend addresses explicitly. Update `--worker-urls` when changing the RBG name, role names or replica counts, or switch to `--service-discovery` with `--prefill-selector` / `--decode-selector` (the router then needs a ServiceAccount that can `get`/`list`/`watch` `endpointslices`).
- `--no-tokenizer` keeps the router a plain PD dispatcher, as in the cookbook. To use the `cache_aware` policy, drop it and pass `--tokenizer-path RadixArk/GLM-5.3-NVFP4` (downloaded from Hugging Face) or a local `tokenizer.json`.
- To scale, raise `replicas` of `prefill` or `decode`; with explicit URLs, add the new Pod addresses to the router as well.
