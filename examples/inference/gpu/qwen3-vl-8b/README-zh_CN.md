# 在 NVIDIA GPU 上部署 Qwen3-VL-8B

[English](README.md) | 简体中文

[agg.yaml](agg.yaml) 使用 SGLang 部署 `Qwen/Qwen3-VL-8B-Instruct-FP8`。同一个 Pod 完成预填充和解码。

| 清单 | 角色 | 模式 | 规模 | 并行方式 |
| --- | --- | --- | --- | --- |
| `agg.yaml` | `inference` | `standalonePattern` | 1 Pod, 1 GPU | TP1 |

## 前置条件

- 集群已安装支持 `workloads.x-k8s.io/v1alpha2` 的 RBG，且能拉取 `lmsysorg/sglang:v0.5.20`。
- 节点需有 8 核 CPU、16 GiB 内存和一张支持 FP8 的 NVIDIA GPU 可供调度。参考配置使用 72 GB 显存。如果显存不足，可调低 `--context-length`（默认值为 `128000`）。
- 在目标命名空间中准备 PVC `model-pvc`，将模型下载到该卷的 `Qwen/Qwen3-VL-8B-Instruct-FP8/main` 目录。Pod 将该卷只读挂载到 `/models`。假设卷在下载机器上挂载到 `/path/to/pvc`，执行以下命令。

  ```bash
  hf download Qwen/Qwen3-VL-8B-Instruct-FP8 --local-dir /path/to/pvc/Qwen/Qwen3-VL-8B-Instruct-FP8/main
  ```

## 部署与访问

在示例目录下执行以下命令，将 `qwen` 替换为 PVC 所在的命名空间。

```bash
NAMESPACE=qwen
kubectl apply -n "$NAMESPACE" -f agg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=qwen3-vl-8b -o wide
```

Pod 就绪后，在同一终端启动端口转发。

```bash
kubectl port-forward -n "$NAMESPACE" pod/qwen3-vl-8b-inference-0 8000:8000
```

另开终端，准备一张本地 JPEG 图片 `image.jpg`。以下请求使用 `jq` 将图片嵌入请求体，无需推理 Pod 访问外部图片地址。

```bash
curl http://127.0.0.1:8000/v1/models
base64 < image.jpg | tr -d '\r\n' | jq -Rs '{
  model: "qwen3-vl-8b",
  messages: [{role: "user", content: [
    {type: "image_url", image_url: {url: ("data:image/jpeg;base64," + .)}},
    {type: "text", text: "Describe this image."}
  ]}],
  max_tokens: 256
}' | curl http://127.0.0.1:8000/v1/chat/completions \
  -H 'Content-Type: application/json' --data-binary @-
```
