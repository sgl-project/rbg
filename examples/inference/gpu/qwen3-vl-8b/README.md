# Qwen3-VL-8B Inference on NVIDIA GPUs

English | [简体中文](README-zh_CN.md)

[agg.yaml](agg.yaml) serves `Qwen/Qwen3-VL-8B-Instruct-FP8` with SGLang. One Pod handles both prefill and decode.

| Manifest | Role | Pattern | Scale | Parallelism |
| --- | --- | --- | --- | --- |
| `agg.yaml` | `inference` | `standalonePattern` | 1 Pod, 1 GPU | TP1 |

## Prerequisites

- Install RBG with `workloads.x-k8s.io/v1alpha2` support and ensure the cluster can pull `lmsysorg/sglang:v0.5.20`.
- The Pod requests 8 CPUs, 16 GiB of memory and one FP8-capable NVIDIA GPU. The reference GPU has 72 GB of memory. If GPU memory is tight, reduce `--context-length` from `128000`.
- Prepare `model-pvc` in the target namespace. The Pod mounts it read-only at `/models`. On a machine with the volume mounted at `/path/to/pvc`, download the weights into the expected directory.

  ```bash
  hf download Qwen/Qwen3-VL-8B-Instruct-FP8 --local-dir /path/to/pvc/Qwen/Qwen3-VL-8B-Instruct-FP8/main
  ```

## Deploy and Access

Run these commands from this directory, replacing `qwen` with the namespace that contains the PVC.

```bash
NAMESPACE=qwen
kubectl apply -n "$NAMESPACE" -f agg.yaml
kubectl get pods -n "$NAMESPACE" -l rbg.workloads.x-k8s.io/group-name=qwen3-vl-8b -o wide
```

Once the Pod is Ready, start port forwarding in the same terminal.

```bash
kubectl port-forward -n "$NAMESPACE" pod/qwen3-vl-8b-inference-0 8000:8000
```

In another terminal, use a local JPEG named `image.jpg`. The request uses `jq` to embed the image so the Pod does not need to fetch it from a URL.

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
