# Kimi-K3 Inference Deployment Examples

English | [简体中文](README-zh_CN.md)

These examples deploy Kimi-K3 with RBG and SGLang-for-SAIL on Zhenwu M890 PPUs. The defaults target MXFP4-W4A16.

| Example | RBG name | Deployment | Request entry point |
| --- | --- | --- | --- |
| [agg.yaml](agg.yaml) | `kimi` | 1 aggregated instance, 2 nodes, 16 PPUs | SGLang Leader, port `30000` |
| [disagg.yaml](disagg.yaml) | `kimi-pd` | 1 Prefill instance + 1 Decode instance, 6 nodes, 48 PPUs; plus 1 Router Pod | SGLang Router, port `7000` |

## Parallelism and Card Counts

Each inference Pod requests 8 PPUs. With 8 allocatable PPUs per node, the resource requests place these Pods on separate nodes; the manifests do not configure Pod anti-affinity. `leaderWorkerPattern.size` includes the Leader Pod.

| Configuration | Nodes per instance | Total PPUs | TP | EP | DP | PP | FlyTiger section |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Aggregated | 2 | 16 | 16 | 16 | Not set | Not set | 1.2.2.1, non-PD short-sequence Prefill |
| PD Prefill | 2 | 16 | 16 | Not set | Not set | 1 | 1.2.4, PD E2E |
| PD Decode | 4 | 32 | 32 | 32 | 4 | Not set | 1.2.4, PD E2E |

“Not set” means the guide does not explicitly supply that option and the example leaves it to the pinned runtime. In particular, PD Prefill does **not** inherit EP16 from the aggregated example. DP4 on Decode is a runtime parallelism setting, not four RBG instances; do not multiply TP32 by DP4 to calculate card requirements.

### Aggregated Deployment

`agg.yaml` follows the non-PD TP16/EP16 configuration in FlyTiger section 1.2.2.1. Although the reference case benchmarks Prefill, the server handles both input processing and token generation. It does not enable `--disaggregation-mode`, require a Router, or load a DSpark draft model.

The TP16/EP16 two-node configuration retains `DEEPEP_NUM_MAX_ICN_PEERS=16`, as required by FlyTiger to avoid inter-node DeepEP dispatch timeouts. This setting is not copied into the PD roles.

### PD Disaggregated Deployment

`disagg.yaml` follows FlyTiger section 1.2.4 rather than combining the separate non-PD benchmark cases:

- `prefill`: one Leader and one Worker, TP16/PP1, `--max-running-requests 96`, `--mem-fraction-static 0.98`, and `--chunked-prefill-size 4096`.
- `decode`: one Leader and three Workers, TP32/EP32/DP4, DP attention and DP LM head enabled, `--max-running-requests 128`, and `--mem-fraction-static 0.88`.
- Both roles load the same DSpark draft model with `--speculative-algorithm DSPARK`, `--speculative-draft-attention-backend fa3`, and `--speculative-dspark-block-size 7`.
- `--enable-linear-replayssm-spec` is enabled **only on Decode**. DSpark requires PP1; do not replace PD Prefill with the guide's non-PD TP4/PP4 long-sequence configuration, or enable DSpark on only one side.
- A separate Router Pod uses the guide's `--pd-disaggregation --mini-lb` command and connects to the two Leader Pod addresses. Send client requests to the Router, not directly to Prefill or Decode.

The guide does not explicitly set a PD transfer backend or bootstrap port. This example preserves those runtime defaults rather than importing the GLM example's settings. Port `20000` is for distributed initialization, not the bootstrap port. `--moe-a2a-backend deepep` on Decode configures MoE communication, not the PD transfer backend.

## Prerequisites and Environment Settings

Before deployment:

- Install RBG with `workloads.x-k8s.io/v1alpha2` support. Prepare 2 M890 nodes for `agg.yaml`, or 6 for `disagg.yaml`, with 8 available PPUs per node. Replace the `example.com/ppu` placeholder in the manifests with the resource name exposed by your cluster's device plugin. Configure node selectors if the cluster contains multiple accelerator types.
- Make the pinned FlyTiger SGLang 0.5.17 image accessible to the nodes. The Router uses the same image and its `sglang_router` module, matching the guide's environment.
- Create `model-pvc` in your deployment namespace, with storage that supports concurrent read/write mounts across the participating nodes. The examples mount it at `/mnt/data`.
- Place the main model at `/mnt/data/moonshotai-kimi-k3/main`, or update `MODEL_PATH`. For PD deployment, also prepare the matching DSpark draft weights and update `DSPARK_PATH` (default `/mnt/data/Kimi-K3-DSpark`). The guide does not provide a draft-weight download URL; the YAML does not download weights.
- Allow writes to `/mnt/data/validate-cache`. DeepGEMM caches are separated by Pod name to avoid sharing one cache directory across roles and ranks. Each inference Pod also mounts a 64 GiB memory-backed `/dev/shm`.
- Verify cross-node communication and device access. Adjust `eth0`, node tolerations, and the PD IB device list `mlx5_bond_0,mlx5_bond_1,mlx5_bond_2,mlx5_bond_3` for your cluster. The PD manifest requests `rdma/hca: 1` per inference Pod as a Kubernetes device-plugin mapping; change it if your cluster exposes RDMA differently. Ensure network policies allow distributed and PD communication, including runtime-selected ports.

CPU and memory settings are example values, not FlyTiger minimum requirements: each inference Pod requests 160 CPUs and 900 GiB memory, with limits of 240 CPUs and 1200 GiB. The Router requests 8 CPUs and 32 GiB, with limits of 16 CPUs and 64 GiB. Tune these settings for your environment.

The RBG adaptation uses `RBG_LWP_LEADER_ADDRESS`, `RBG_LWP_GROUP_SIZE`, and `RBG_LWP_WORKER_INDEX` instead of fixed host IPs and ranks. For inference roles, shared Services select only Leaders, and HTTP readiness probes are applied only to Leaders. Inference instances use `RecreateRoleInstanceOnPodRestart`: a Pod restart can recreate its entire instance. The manifests do not set host ports or a fixed namespace.

## Deploy and Access

Run the following commands from this directory, using an existing namespace containing `model-pvc`. Choose one example; applying the whole directory deploys both examples and consumes their combined resources.

For the aggregated example:

```bash
export NAMESPACE=your-namespace
kubectl apply -n "$NAMESPACE" -f agg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=kimi -o wide
```

Once the Leader is ready, forward its port:

```bash
kubectl port-forward -n "$NAMESPACE" pod/kimi-sglang-0-0 30000:30000
```

For the PD example:

```bash
export NAMESPACE=your-namespace
kubectl apply -n "$NAMESPACE" -f disagg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=kimi-pd -o wide
```

Once Prefill, Decode, and Router are ready, forward the Router port:

```bash
kubectl port-forward -n "$NAMESPACE" pod/kimi-pd-router-0 7000:7000
```

In another terminal, query the model list through the selected endpoint:

```bash
curl http://127.0.0.1:30000/v1/models
```

Use port `7000` for PD deployment. Use the returned model ID for subsequent inference requests. The manifests are deployment examples; hardware inference and end-to-end PD behavior still need validation in your environment.

If you rename the PD RBG or its roles, update the Router's explicit Leader addresses. Scaling Prefill or Decode replicas requires updating the Router's backend list; discovery is not automatic in this example.
