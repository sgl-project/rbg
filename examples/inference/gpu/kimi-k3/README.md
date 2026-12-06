# Kimi-K3 PD Disaggregated Inference on B300

English | [简体中文](README-zh_CN.md)

[disagg.yaml](disagg.yaml) deploys `moonshotai/Kimi-K3` with SGLang on NVIDIA B300 GPUs, with a two-node pipeline-parallel Prefill, a single-node Decode and an open-source [sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router) in front.
Engine flags follow the [SGLang Kimi-K3 cookbook](https://docs.sglang.io/cookbook/autoregressive/Moonshotai/Kimi-K3) for Blackwell.

| Role | Pattern | Scale | Parallelism |
| --- | --- | --- | --- |
| `prefill` | `leaderWorkerPattern` (size 2) | 2 Pods, 16x B300 | PP4 x TP4 |
| `decode` | `standalonePattern` | 1 Pod, 8x B300 | TP8 + DCP8 |
| `router` | `standalonePattern` | 1 Pod, no GPU | `lmsysorg/sgl-router:v0.1.0`, port `8000` |

## Topology

- `prefill`: one instance spans two 8-GPU nodes (leader + worker). The 16 GPUs run 4 pipeline stages with TP4 each, so long prompts are split across stages instead of being bound by one node. The Pods join through `RBG_LWP_LEADER_ADDRESS`, `RBG_LWP_GROUP_SIZE` and `RBG_LWP_WORKER_INDEX`. Prefill uses 16k chunks and a 16k max prefill batch. Only the leader serves HTTP and the PD bootstrap port, and `sharedServiceSelection: LeaderOnly` keeps the worker out of the role Service.
- `decode`: one 8-GPU node with TP8 and decode context parallelism DCP8 (the B300 layout in the cookbook), up to 72 running requests plus 16 extra pre-allocation slots for incoming KV transfers.
- `router`: starts after Prefill and Decode are ready. It lists the prefill leader and the decode Pod with `--worker-urls` and reads each worker's `/server_info` to tell the roles apart and find the prefill bootstrap port (`8998`). `--stale-request-timeout-secs 3600` keeps long reasoning streams from being cut at the 600 s default.

KV cache moves from Prefill to Decode over RDMA with Mooncake. Both roles use `--kv-cache-dtype fp8_e4m3`; under PD the dtype must match on both sides. Attention and MoE backends are left unset so SGLang auto-selects them on Blackwell, as the cookbook recommends.

`--mamba-full-memory-ratio` (1.72 on prefill, 1.24 on decode) splits memory between the linear-attention state pool and the full-attention KV pool. Tune it for your average request length with the cookbook's memory calculator.

## Prerequisites

- RBG with `workloads.x-k8s.io/v1alpha2` installed.
- Three B300 nodes (8 GPUs each) with the NVIDIA device plugin and an RDMA device plugin. Replace `rdma/hca` with the resource name your RDMA plugin exposes (for example `rdma/hca_shared_devices_all`). Your runtime may also need `runtimeClassName: nvidia`. Some fabrics also need NCCL / Mooncake IB settings such as `NCCL_IB_HCA` or a partition key; add them to the `sglang-base` env.
- Model weights in PVC `model-pvc` at `Kimi-K3/` (mounted at `/models`), readable from all three nodes, for example:

  ```bash
  huggingface-cli download moonshotai/Kimi-K3 --local-dir /path/to/pvc/Kimi-K3
  ```

- Mooncake auto-detects the InfiniBand HCAs. If it picks the wrong devices or KV transfer fails to connect, uncomment `--disaggregation-ib-device` in both engines and list your NICs.
- `lmsysorg/sglang:latest` is the image the cookbook uses on NVIDIA. Pin a tag or digest for production.

## Deploy and Access

```bash
NAMESPACE=kimi
kubectl create namespace "$NAMESPACE"
kubectl apply -n "$NAMESPACE" -f disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=kimi-k3-pd -o wide
```

After all Pods are Ready:

```bash
kubectl port-forward -n "$NAMESPACE" pod/kimi-k3-pd-router-0 8000:8000
curl http://127.0.0.1:8000/v1/models
curl http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model": "moonshotai/Kimi-K3", "messages": [{"role": "user", "content": "Hello"}], "max_tokens": 64, "temperature": 1.0, "top_p": 0.95}'
```

## Notes

- The router lists backend addresses explicitly. Update `--worker-urls` when changing the RBG name, role names or replica counts, or switch to `--service-discovery` with `--prefill-selector` / `--decode-selector` (the router then needs a ServiceAccount that can `get`/`list`/`watch` `endpointslices`).
- `--no-tokenizer` keeps the router a plain PD dispatcher, as in the cookbook. To use the `cache_aware` policy, drop it and pass `--tokenizer-path moonshotai/Kimi-K3` (downloaded from Hugging Face) or a local `tokenizer.json`.
- A Prefill Pod restart recreates the whole two-Pod instance (`RecreateRoleInstanceOnPodRestart`), because a pipeline-parallel group cannot rejoin with a single new rank.
- To scale, raise `replicas` of `prefill` or `decode`; with explicit URLs, add the new leader addresses to the router as well.
