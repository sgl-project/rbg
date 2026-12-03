# GLM-5.2 推理部署示例

[English](README.md) | 简体中文

本目录提供两个基于 SGLang 和 RBG 的 GLM-5.2 部署示例，均使用 `GLM-5.2-MXFP4-FP8` 模型和 PPU 资源。

| 示例 | 部署方式 | 默认规模 | 请求入口 |
| --- | --- | --- | --- |
| [agg.yaml](agg.yaml) | Prefill / Decode 混部 | 1 个推理 Pod，共 8 张 PPU | SGLang，端口 `8999` |
| [disagg.yaml](disagg.yaml) | Prefill / Decode 分离 | 1 个 Prefill Pod + 2 个 Decode Pod，共 24 张 PPU；另有 1 个 Router Pod | SGLang Router，端口 `8000` |

## agg：单实例混部

[agg.yaml](agg.yaml) 创建名为 `glm` 的 RoleBasedGroup，仅包含一个 `sglang` 角色，使用 `standalonePattern` 部署。
Prefill（处理输入）和 Decode（逐 token 生成）由同一个 SGLang 实例完成，无需独立 Router。

- 单个 Pod 申请 8 张 PPU，使用 8 路张量并行（`--tp-size 8`）。
- 开启 DSA attention、FP8 KV Cache 和 EAGLE 推测解码，并为 Prefill 配置 8 路上下文并行。
- 适合作为单实例部署和推理验证的起点。

## disagg：PD 分离部署

[disagg.yaml](disagg.yaml) 创建名为 `glm-pd` 的 RoleBasedGroup，将推理拆分为三个角色：

- `prefill`：使用 `standalonePattern`，每个 Pod 申请 8 张 PPU，配置 8 路张量并行和 8 路上下文并行，负责输入处理。
- `decode`：使用 `leaderWorkerPattern`，`size: 2` 表示一个 Leader Pod 和一个 Worker Pod；每个 Pod 申请 8 张 PPU，实例合计 16 张，配置 `TP=16`、`EP=16` 和 `DP=16`，负责 token 生成。角色共享 Service 仅选择 Leader。
- `router`：1 个不申请 PPU 的 SGLang Router Pod，依赖 Prefill 和 Decode 就绪后启动，以 `cache_aware` 策略分发请求。

Prefill 与 Decode 通过 Mooncake 传输 KV Cache，Prefill 的 bootstrap 端口为 `8998`。
两类推理角色通过 `roleTemplates` 复用镜像、资源和挂载配置，Decode 使用 RBG 注入的 `RBG_LWP_*` 环境变量配置分布式通信。

## 使用前准备

这些 YAML 包含特定运行环境的配置，使用前需按实际集群调整：

- 安装支持 `workloads.x-k8s.io/v1alpha2` 的 RBG，并准备满足 CPU、内存和 PPU 申请量的节点。将清单中的 `example.com/ppu` 占位资源名替换为集群 device plugin 实际提供的资源名。
- 确保能够拉取示例中的镜像，并在 PVC `model-pvc` 准备模型目录 `models/GLM-5.2-MXFP4-FP8`。
- 按环境调整模型及缓存路径、节点容忍、网络接口和资源配置。分离部署还需要 `rdma/hca` 资源和可用的 RDMA 网络，并核对 `--disaggregation-ib-device` 中的设备名。
- `disagg.yaml` 的 Router 显式列出了后端地址；修改 RBG 名称、角色名称或副本数时，需同步更新 Router 参数。
