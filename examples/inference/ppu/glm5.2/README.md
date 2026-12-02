# GLM-5.2 Inference Deployment Examples

English | [简体中文](README-zh_CN.md)

This directory contains two GLM-5.2 deployment examples using SGLang and RBG. Both use the `GLM-5.2-MXFP4-FP8` model and PPU resources.

| Example | Deployment mode | Default scale | Request entry point |
| --- | --- | --- | --- |
| [agg.yaml](agg.yaml) | Aggregated Prefill / Decode | 1 inference Pod, 8 PPUs in total | SGLang, port `8999` |
| [disagg.yaml](disagg.yaml) | Disaggregated Prefill / Decode | 1 Prefill Pod + 2 Decode Pods, 24 PPUs in total; plus 1 Router Pod | SGLang Router, port `8000` |

## agg: Single-Instance Aggregated Deployment

[agg.yaml](agg.yaml) creates a RoleBasedGroup named `glm` with a single `sglang` role using `standalonePattern`.
The same SGLang instance handles both Prefill (input processing) and Decode (token-by-token generation), without a separate Router.

- The Pod requests 8 PPUs and uses 8-way tensor parallelism (`--tp-size 8`).
- Enables DSA attention, FP8 KV Cache, and EAGLE speculative decoding, with 8-way context parallelism for Prefill.
- A starting point for single-instance deployment and inference validation.

## disagg: PD Disaggregated Deployment

[disagg.yaml](disagg.yaml) creates a RoleBasedGroup named `glm-pd`, splitting inference into three roles:

- `prefill`: Each Pod requests 8 PPUs and uses 8-way tensor parallelism and 8-way context parallelism to process inputs.
- `decode`: With `size: 2`, the instance consists of one Leader Pod and one Worker Pod. Each Pod requests 8 PPUs, for 16 PPUs per instance, with `TP=16`, `EP=16`, and `DP=16` for token generation. The role's shared Service selects only the Leader.
- `router`: 1 SGLang Router Pod with no PPU request. It starts after Prefill and Decode are ready and dispatches requests using the `cache_aware` policy.

Prefill and Decode transfer KV Cache through Mooncake. The Prefill bootstrap port is `8998`.
Both inference roles reuse image, resource, and volume mount settings through `roleTemplates`. Decode uses the `RBG_LWP_*` environment variables injected by RBG to configure distributed communication.

## Prerequisites and Configuration

These YAML files contain environment-specific settings. Adjust them for your cluster before use:

- Install RBG with support for `workloads.x-k8s.io/v1alpha2` and prepare nodes that satisfy the CPU, memory, and PPU requests. Replace the `example.com/ppu` placeholder in the manifests with the resource name exposed by your cluster's device plugin.
- Ensure the example images are accessible and prepare the model directory `models/GLM-5.2-MXFP4-FP8` in pvc `model-pvc`.
- Adjust model and cache paths, node tolerations, network interfaces, and resource settings for your environment. The disaggregated deployment also requires `rdma/hca` resources and a working RDMA network. Verify the device names in `--disaggregation-ib-device`.
- The Router in `disagg.yaml` explicitly lists backend addresses. Update the Router arguments when changing the RBG name, role names, or replica counts.
